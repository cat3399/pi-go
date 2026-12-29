package main

import (
	"context"
	"sync/atomic"

	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/surface/web"
)

type shareConnection struct{ state, message string }

// One run per execution configuration. Callbacks belong to this run only,
// so a late disconnect cannot change the status of its replacement.
type shareRun struct {
	cancel   context.CancelFunc
	done     chan struct{}
	status   atomic.Pointer[shareConnection]
	metadata chan env.WorkerMetadata
}

func (r *shareRun) stop() {
	if r != nil {
		r.cancel()
		<-r.done
	}
}

// Only the newest label needs delivery, including during reconnect backoff.
func (r *shareRun) describe(c ShareConfig) {
	select {
	case <-r.metadata:
	default:
	}
	r.metadata <- env.WorkerMetadata{Name: c.Name, Description: c.Description}
}

func startWorker(parent context.Context, store shareStore, c ShareConfig, previous *shareRun, notify func()) *shareRun {
	ctx, cancel := context.WithCancel(parent)
	r := &shareRun{cancel: cancel, done: make(chan struct{}), metadata: make(chan env.WorkerMetadata, 1)}
	set := func(state, message string) {
		r.status.Store(&shareConnection{state, message})
		notify()
	}
	set("connecting", "")
	go func() {
		defer close(r.done)
		defer cancel()
		if previous != nil {
			<-previous.done
		}
		if ctx.Err() != nil {
			return
		}
		if err := env.ValidateWorkerPaths(ctx, c.CWD, c.Roots, c.ShellPath); err != nil {
			set("error", err.Error())
			return
		}
		token, err := store.token(c)
		if err != nil {
			set("error", err.Error())
			return
		}
		url, err := web.WorkerWebSocketURL(c.Endpoint)
		if err != nil {
			set("error", err.Error())
			return
		}
		err = env.RunWorkerClient(ctx, env.WorkerClientOptions{
			HubURL: url, Token: token, HTTPClient: web.WorkerHTTPClient(),
			ID: c.ID, Name: c.Name, Description: c.Description, MetadataUpdates: r.metadata,
			DefaultCWD: c.CWD, AllowedRoots: c.Roots, ShellPath: c.ShellPath,
			OnConnected: func() { set("online", "") },
			OnDisconnected: func(error) {
				if ctx.Err() == nil {
					set("reconnecting", "")
				}
			},
		})
		if ctx.Err() == nil && err != nil {
			set("error", "服务器拒绝了配对，请检查服务器地址或重新配对")
		}
	}()
	return r
}
