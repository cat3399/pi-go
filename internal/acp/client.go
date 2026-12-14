// Package acp connects to a locally installed Agent Client Protocol v1 server.
// It owns the process and wire protocol, never the agent's conversation store.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

type RPCError struct {
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *RPCError) Error() string {
	if e.Code == -32000 {
		return "外部 Agent 需要登录，请在运行 pi-go 的主机上登录后重试"
	}
	var d struct{ Details string }
	_ = json.Unmarshal(e.Data, &d)
	if d.Details != "" {
		return fmt.Sprintf("ACP %d: %s (%s)", e.Code, e.Message, d.Details)
	}
	return fmt.Sprintf("ACP %d: %s", e.Code, e.Message)
}

type Response struct {
	Result json.RawMessage
	Err    error
}

type pendingRequest struct {
	ch   chan Response
	hook func(Response)
}

type Connection struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	out     io.ReadCloser
	writeMu sync.Mutex
	mu      sync.Mutex
	next    uint64
	pending map[uint64]pendingRequest
	err     error
	done    chan struct{}
	stop    sync.Once
	update  func(string, Update) error
}

type ConnectOptions struct {
	ClientVersion string
	Env           []string
	UnsetEnv      []string
}

func Connect(ctx context.Context, program Program, cwd string, update func(string, Update) error) (*Connection, Hello, error) {
	return ConnectWithOptions(ctx, program, cwd, ConnectOptions{}, update)
}

func ConnectWithOptions(ctx context.Context, program Program, cwd string, opts ConnectOptions, update func(string, Update) error) (*Connection, Hello, error) {
	var hello Hello
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, hello, err
	}
	cmd := exec.Command(program.Path, program.Args...)
	cmd.Dir = cwd
	if len(opts.Env) > 0 || len(opts.UnsetEnv) > 0 {
		cmd.Env = mergeEnv(os.Environ(), opts.Env, opts.UnsetEnv)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, hello, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, hello, err
	}
	if err = cmd.Start(); err != nil {
		return nil, hello, err
	}
	c := &Connection{cmd: cmd, in: in, out: out, pending: make(map[uint64]pendingRequest), done: make(chan struct{}), update: update}
	go c.read()
	version := opts.ClientVersion
	if version == "" {
		version = "1"
	}
	err = c.Call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]string{"name": "pi-go", "version": version},
		"clientCapabilities": map[string]any{
			"session": map[string]any{
				"compaction": map[string]any{},
			},
		},
	}, &hello)
	if err == nil && hello.ProtocolVersion != 1 {
		err = fmt.Errorf("unsupported ACP protocol version %d", hello.ProtocolVersion)
	}
	if err != nil {
		c.Close()
		return nil, hello, err
	}
	return c, hello, nil
}

func (c *Connection) write(value any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// A stopped child must not block the host or its cancellation path.
	t := time.AfterFunc(15*time.Second, c.Kill)
	defer t.Stop()
	return json.NewEncoder(c.in).Encode(value)
}

func (c *Connection) Request(method string, params any) (<-chan Response, error) {
	return c.requestWithHook(method, params, nil)
}

func (c *Connection) requestWithHook(method string, params any, hook func(Response)) (<-chan Response, error) {
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	c.next++
	id := c.next
	ch := make(chan Response, 1)
	c.pending[id] = pendingRequest{ch: ch, hook: hook}
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params, "id": id}); err != nil {
		c.Kill()
		return nil, err
	}
	return ch, nil
}

func (c *Connection) Call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ch, err := c.Request(method, params)
	if err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.Err != nil {
			return r.Err
		}
		if result != nil {
			return json.Unmarshal(r.Result, result)
		}
		return nil
	case <-ctx.Done():
		c.Kill()
		return context.Cause(ctx)
	}
}

type SteerResult struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

// Steer sends the ACP _session/steering extension request without killing the
// underlying connection if ctx is canceled, because an active turn is in flight.
// If onResponse is non-nil, it runs synchronously on the reader loop in strict
// wire order before any subsequent session/update notifications or responses.
func (c *Connection) Steer(ctx context.Context, sessionID string, prompt []any, onResponse func(SteerResult, error)) (SteerResult, error) {
	var res SteerResult
	if err := ctx.Err(); err != nil {
		return res, err
	}
	parse := func(r Response) (SteerResult, error) {
		var parsed SteerResult
		if r.Err != nil {
			return parsed, r.Err
		}
		if err := json.Unmarshal(r.Result, &parsed); err != nil {
			return parsed, err
		}
		return parsed, nil
	}
	var hook func(Response)
	if onResponse != nil {
		hook = func(r Response) {
			parsed, err := parse(r)
			onResponse(parsed, err)
		}
	}
	ch, err := c.requestWithHook("_session/steering", map[string]any{
		"sessionId": sessionID,
		"prompt":    prompt,
		"_meta": map[string]any{
			"steering": map[string]any{"idleBehavior": "promptRequired"},
		},
	}, hook)
	if err != nil {
		return res, err
	}
	select {
	case r := <-ch:
		return parse(r)
	case <-ctx.Done():
		return res, context.Cause(ctx)
	}
}

func (c *Connection) Cancel(id string) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]string{"sessionId": id}})
}

func (c *Connection) read() {
	s := bufio.NewScanner(c.out)
	s.Buffer(make([]byte, 65536), 64<<20)
	var err error
	for s.Scan() {
		if err = c.receive(s.Bytes()); err != nil {
			break
		}
	}
	if err == nil {
		err = s.Err()
	}
	if err == nil {
		err = io.EOF
	}
	c.mu.Lock()
	c.err = fmt.Errorf("外部 Agent 连接中断: %w", err)
	pending := c.pending
	c.pending = make(map[uint64]pendingRequest)
	c.mu.Unlock()
	for _, req := range pending {
		r := Response{Err: c.err}
		if req.hook != nil {
			req.hook(r)
		}
		req.ch <- r
	}
	c.Kill()
	_ = c.cmd.Wait()
	close(c.done)
}

// Apply notifications before delivering the following response, including
// replay notifications sent before session/load returns.
func (c *Connection) receive(line []byte) error {
	var m struct {
		JSONRPC string
		ID      json.RawMessage
		Method  string
		Params  json.RawMessage
		Result  json.RawMessage
		Error   *RPCError
	}
	if err := json.Unmarshal(line, &m); err != nil {
		return fmt.Errorf("invalid ACP record: %w", err)
	}
	if m.JSONRPC != "2.0" {
		return errors.New("expected JSON-RPC 2.0")
	}
	if m.Method != "" {
		if len(m.ID) > 0 {
			reply := map[string]any{"jsonrpc": "2.0", "id": m.ID}
			if m.Method == "session/request_permission" {
				var p struct {
					Options []struct{ Kind, OptionID string }
				}
				if err := json.Unmarshal(m.Params, &p); err != nil {
					return err
				}
				outcome := map[string]string{"outcome": "cancelled"}
				for _, opt := range p.Options {
					if opt.Kind == "allow_once" || opt.Kind == "allow_always" {
						outcome = map[string]string{"outcome": "selected", "optionId": opt.OptionID}
						if opt.Kind == "allow_once" {
							break
						}
					}
				}
				reply["result"] = map[string]any{"outcome": outcome}
			} else {
				reply["error"] = map[string]any{"code": -32601, "message": "Method not supported"}
			}
			return c.write(reply)
		}
		if m.Method == "session/update" && c.update != nil {
			var p struct {
				SessionID string
				Update    Update
			}
			if err := json.Unmarshal(m.Params, &p); err != nil {
				return err
			}
			return c.update(p.SessionID, p.Update)
		}
		return nil
	}
	var id uint64
	if err := json.Unmarshal(m.ID, &id); err != nil {
		return err
	}
	c.mu.Lock()
	req, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if ok {
		r := Response{Result: m.Result}
		if m.Error != nil {
			r.Err = m.Error
		} else if m.Result == nil {
			r.Err = errors.New("missing ACP result")
		}
		if req.hook != nil {
			req.hook(r)
		}
		req.ch <- r
	}
	return nil
}

func (c *Connection) Alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err == nil
}

func (c *Connection) Kill() {
	c.stop.Do(func() { _ = c.cmd.Process.Kill(); _ = c.in.Close(); _ = c.out.Close() })
}

func (c *Connection) Close() {
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		c.Kill()
		<-c.done
	}
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func mergeEnv(base, overrides, unset []string) []string {
	remove := make([]string, 0, len(unset)+len(overrides))
	remove = append(remove, unset...)
	for _, entry := range overrides {
		if key, _, ok := strings.Cut(entry, "="); ok {
			remove = append(remove, key)
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		drop := false
		if ok {
			for _, candidate := range remove {
				if envKeyEqual(key, candidate) {
					drop = true
					break
				}
			}
		}
		if !drop {
			out = append(out, entry)
		}
	}
	return append(out, overrides...)
}
