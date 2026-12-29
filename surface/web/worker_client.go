package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	WorkerWebSocketPath = "/api/v1/environments/worker-ws"
	workerRevokePath    = "/api/v1/environments/worker-revoke"
)

// HTTP(S) identifies a server base, including any deployment prefix. An
// explicit WS(S) address names the socket itself.
func WorkerWebSocketURL(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("invalid worker server address")
	}
	switch u.Scheme {
	case "http", "https":
		if u.RawQuery != "" || u.ForceQuery {
			return "", errors.New("worker server address cannot contain a query")
		}
		u.Scheme = "ws" + strings.TrimPrefix(u.Scheme, "http")
		u = u.JoinPath(WorkerWebSocketPath)
	case "ws", "wss":
		if u.Path == "" || u.Path == "/" {
			u.Path = WorkerWebSocketPath
		}
	default:
		return "", errors.New("expected http, https, ws or wss")
	}
	return u.String(), nil
}

// Device credentials must never follow redirects to a different server.
func WorkerHTTPClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func RevokeWorker(ctx context.Context, endpoint, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+workerRevokePath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := WorkerHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("无法连接服务器撤销令牌，请稍后重试 (%w)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("服务器未确认撤销令牌 (HTTP %d)", resp.StatusCode)
	}
	return nil
}
