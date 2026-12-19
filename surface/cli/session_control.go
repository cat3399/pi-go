package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/session"
)

const contextHandoffInstruction = `Use bash to run "${PI_EXECUTABLE}" session context new --handoff-stdin and supply the handoff on stdin (for example, with a quoted heredoc). Include current progress, relevant files, the next direction, and the active/relevant execution environments and workspaces if remote work occurred. This saves the handoff and switches windows after the current tool batch; continue the same task afterward.`

type sessionControlRequest struct {
	SessionID string                     `json:"sessionId"`
	Action    string                     `json:"action"`
	Query     session.HistoryViewQuery   `json:"query,omitempty"`
	Change    agent.ContextChangeRequest `json:"change,omitempty"`
	Args      []string                   `json:"args,omitempty"`
	Stdin     string                     `json:"stdin,omitempty"`
}

type sessionControlExecRequest struct {
	SessionID string   `json:"sessionId,omitempty"`
	Args      []string `json:"args"`
	Stdin     string   `json:"stdin,omitempty"`
}

type sessionControlStreamEvent struct {
	Chunk  string `json:"chunk,omitempty"`
	Done   bool   `json:"done,omitempty"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

type sessionLiveInfo struct {
	SessionID           string              `json:"sessionId"`
	Backend             string              `json:"backend,omitempty"`
	Provider            string              `json:"provider,omitempty"`
	Model               string              `json:"model,omitempty"`
	ThinkingLevel       string              `json:"thinkingLevel,omitempty"`
	EnvironmentID       string              `json:"environmentId,omitempty"`
	CWD                 string              `json:"cwd"`
	ActiveEnvironmentID string              `json:"activeEnvironmentId,omitempty"`
	ActiveCWD           string              `json:"activeCwd,omitempty"`
	ActiveEnvOffline    bool                `json:"activeEnvOffline,omitempty"`
	SessionName         string              `json:"sessionName,omitempty"`
	Phase               string              `json:"phase,omitempty"`
	MessageCount        int                 `json:"messageCount"`
	ContextUsage        *agent.ContextUsage `json:"contextUsage,omitempty"`
	Capabilities        *acp.Capabilities   `json:"capabilities,omitempty"`
}

func liveInfoFromState(state application.State) sessionLiveInfo {
	envID := env.NormalizeID(state.EnvironmentID)
	activeEnvID := strings.TrimSpace(state.ActiveEnvironmentID)
	if activeEnvID == "" {
		activeEnvID = envID
	} else {
		activeEnvID = env.NormalizeID(activeEnvID)
	}
	activeCWD := state.ActiveCWD
	if activeCWD == "" {
		activeCWD = state.CWD
	}
	info := sessionLiveInfo{
		SessionID:           state.SessionID,
		ThinkingLevel:       string(state.ThinkingLevel),
		EnvironmentID:       envID,
		CWD:                 state.CWD,
		ActiveEnvironmentID: activeEnvID,
		ActiveCWD:           activeCWD,
		Phase:               state.Phase.String(),
		MessageCount:        state.MessageCount,
		ContextUsage:        state.ContextUsage,
	}
	if state.SessionName != nil {
		info.SessionName = *state.SessionName
	}
	if state.Backend != nil {
		caps := state.Backend.Capabilities
		info.Backend = state.Backend.ID
		info.Provider = state.Backend.ID
		info.Model = state.Backend.Model
		info.Capabilities = &caps
	} else if state.HasModel {
		info.Provider = state.Model.Provider()
		info.Model = state.Model.ID()
	}
	return info
}

type sessionControlResponse struct {
	Status  *agent.ContextStatus       `json:"status,omitempty"`
	Change  *agent.ContextChangeResult `json:"change,omitempty"`
	History *session.HistoryView       `json:"history,omitempty"`
	Info    *application.SessionInfo   `json:"info,omitempty"`
	Live    *sessionLiveInfo           `json:"live,omitempty"`
	Error   string                     `json:"error,omitempty"`
}

func startSessionControlListener(target application.SessionControlTarget) (string, string, *http.Server, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", "", nil, err
	}
	token := hex.EncodeToString(secret[:])
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, fmt.Errorf("start session CLI access: %w", err)
	}
	server := &http.Server{
		Handler:           sessionControlHandler(target, token),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       0,
		WriteTimeout:      0,
		IdleTimeout:       60 * time.Second,
	}
	go func() { _ = server.Serve(listener) }()
	return "http://" + listener.Addr().String() + "/session", token, server, nil
}

// AttachSession mounts a CLI-only wire protocol over the typed Application
// boundary. The loopback listener is capability-scoped to this session and is
// closed by the owning AgentSession on replacement or shutdown.
func AttachSession(current *agent.AgentSession, agentDir, docsDir string) error {
	endpoint, token, server, err := startSessionControlListener(application.BorrowSessionContext(current))
	if err != nil {
		return err
	}
	instructions := agent.ContextAccessInstructions{
		Handoff: contextHandoffInstruction,
		History: fmt.Sprintf("To look up original dialogue or tool results, see %s (原始历史与对话视图).", filepath.Join(docsDir, "context-management.md")),
	}
	if err := current.ConfigureContextAccess(instructions, map[string]string{
		"PI_SESSION_ENDPOINT":  endpoint,
		"PI_SESSION_TOKEN":     token,
		"PI_SESSION_AGENT_DIR": agentDir,
	}, server); err != nil {
		_ = server.Close()
		return err
	}
	return nil
}

// AttachExternalSession mounts the same capability-scoped loopback CLI listener
// for an external ACP session so shell invocations read live host state and
// in-memory replayed history without opening a second ACP subprocess.
func AttachExternalSession(target application.SessionControlTarget) (map[string]string, io.Closer, error) {
	endpoint, token, server, err := startSessionControlListener(target)
	if err != nil {
		return nil, nil, err
	}
	return map[string]string{
		"PI_SESSION_ENDPOINT": endpoint,
		"PI_SESSION_TOKEN":    token,
	}, server, nil
}

func sessionControlHandler(access application.SessionControlTarget, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != "/session" && r.URL.Path != "/control") {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "session access denied", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/control" {
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			var request sessionControlExecRequest
			if err := decoder.Decode(&request); err != nil {
				http.Error(w, "invalid control request", http.StatusBadRequest)
				return
			}
			var trailing any
			if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
				http.Error(w, "invalid trailing request", http.StatusBadRequest)
				return
			}
			if request.SessionID != "" && request.SessionID != access.SessionID() {
				http.Error(w, "session ID does not match this endpoint", http.StatusConflict)
				return
			}
			serveSessionControlStream(w, r, access, request.Args, request.Stdin)
			return
		}

		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var request sessionControlRequest
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "invalid session request", http.StatusBadRequest)
			return
		}
		var trailing any
		if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			http.Error(w, "invalid trailing request", http.StatusBadRequest)
			return
		}
		if request.Action == "control" {
			if request.SessionID != "" && request.SessionID != access.SessionID() {
				http.Error(w, "session ID does not match this endpoint", http.StatusConflict)
				return
			}
			serveSessionControlStream(w, r, access, request.Args, request.Stdin)
			return
		}
		if request.SessionID != access.SessionID() {
			http.Error(w, "session ID does not match this endpoint", http.StatusConflict)
			return
		}
		var response sessionControlResponse
		var err error
		switch request.Action {
		case "info":
			info := access.Info()
			info.EnvironmentID = env.NormalizeID(info.EnvironmentID)
			response.Info = &info
			if state, stateErr := access.LiveState(); stateErr == nil {
				live := liveInfoFromState(state)
				if executor, ok := access.(application.SessionControlExecutor); ok {
					if raw, ctrlErr := executor.ExecuteControl(r.Context(), []string{"session", "info", "--json"}, "", nil); ctrlErr == nil {
						var ctrlInfo struct {
							ActiveOffline bool `json:"activeOffline"`
						}
						if json.Unmarshal([]byte(raw), &ctrlInfo) == nil && ctrlInfo.ActiveOffline {
							live.ActiveEnvOffline = true
						}
					}
				}
				response.Live = &live
			} else {
				err = stateErr
			}
		case "history":
			value, readErr := access.ReadHistoryView(request.Query)
			response.History, err = &value, readErr
		case "status", "change":
			var command application.Command = application.ContextStatusCommand{}
			if request.Action == "change" {
				command = application.ContextChangeCommand{Request: request.Change}
			}
			var result application.CommandResult
			result, err = access.Dispatch(r.Context(), command)
			switch result := result.(type) {
			case application.ContextStatusResult:
				response.Status = &result.Status
			case application.ContextChangeResult:
				response.Change = &result.Result
			}
		default:
			err = fmt.Errorf("unknown session action %q", request.Action)
		}
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			response.Error = err.Error()
			w.WriteHeader(http.StatusBadRequest)
		}
		_ = json.NewEncoder(w).Encode(response)
	})
}

func serveSessionControlStream(w http.ResponseWriter, r *http.Request, access application.SessionControlTarget, args []string, stdin string) {
	executor, ok := access.(application.SessionControlExecutor)
	if !ok {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusNotImplemented)
		_ = json.NewEncoder(w).Encode(sessionControlStreamEvent{
			Done:  true,
			Error: "session target does not support control commands",
		})
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	var writeMu sync.Mutex
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	writeEvent := func(ev sessionControlStreamEvent) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = enc.Encode(ev)
		if flusher != nil {
			flusher.Flush()
		}
	}

	output, err := executor.ExecuteControl(r.Context(), args, stdin, func(chunk string) {
		if chunk == "" {
			return
		}
		writeEvent(sessionControlStreamEvent{Chunk: chunk})
	})
	final := sessionControlStreamEvent{Done: true, Output: output}
	if err != nil {
		final.Error = err.Error()
	}
	writeEvent(final)
}

func parseLoopbackSessionEndpoint(endpoint string) (*url.URL, error) {
	address, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || address.Scheme != "http" || address.User != nil || address.RawQuery != "" || address.Fragment != "" ||
		(address.Path != "/session" && address.Path != "/control") ||
		net.ParseIP(address.Hostname()) == nil || !net.ParseIP(address.Hostname()).IsLoopback() {
		return nil, fmt.Errorf("session endpoint must be a loopback HTTP /session endpoint")
	}
	return address, nil
}

func callSessionControlStream(
	ctx context.Context,
	endpoint, token, sessionID string,
	args []string,
	stdin string,
	onChunk func(string),
) (string, error) {
	address, err := parseLoopbackSessionEndpoint(endpoint)
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", fmt.Errorf("PI_SESSION_TOKEN is required for live session access")
	}
	controlURL := *address
	controlURL.Path = "/control"

	body, err := json.Marshal(sessionControlExecRequest{
		SessionID: sessionID,
		Args:      args,
		Stdin:     stdin,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, controlURL.String(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		Timeout:       0,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("connect to current session: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		var ev sessionControlStreamEvent
		if json.Unmarshal(raw, &ev) == nil && ev.Error != "" {
			return ev.Output, errors.New(ev.Error)
		}
		if msg := strings.TrimSpace(string(raw)); msg != "" {
			return "", fmt.Errorf("session control returned HTTP %d: %s", response.StatusCode, msg)
		}
		return "", fmt.Errorf("session control returned HTTP %d", response.StatusCode)
	}

	decoder := json.NewDecoder(response.Body)
	var (
		finalOutput string
		finalErr    string
		gotDone     bool
	)
	for {
		var ev sessionControlStreamEvent
		if err := decoder.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return finalOutput, fmt.Errorf("decode session control stream: %w", err)
		}
		if ev.Chunk != "" && onChunk != nil {
			onChunk(ev.Chunk)
		}
		if ev.Done {
			gotDone = true
			finalOutput = ev.Output
			finalErr = ev.Error
			break
		}
	}
	if !gotDone {
		return finalOutput, errors.New("session control stream ended unexpectedly")
	}
	if finalErr != "" {
		return finalOutput, errors.New(finalErr)
	}
	return finalOutput, nil
}

func callSessionControl(ctx context.Context, endpoint, token string, request sessionControlRequest) (sessionControlResponse, error) {
	address, err := url.Parse(endpoint)
	if err != nil || address.Scheme != "http" || address.User != nil || address.RawQuery != "" || address.Fragment != "" || address.Path != "/session" || net.ParseIP(address.Hostname()) == nil || !net.ParseIP(address.Hostname()).IsLoopback() {
		return sessionControlResponse{}, fmt.Errorf("session endpoint must be a loopback HTTP /session endpoint")
	}
	if token == "" {
		return sessionControlResponse{}, fmt.Errorf("PI_SESSION_TOKEN is required for live session access")
	}
	body, err := json.Marshal(request)
	if err != nil {
		return sessionControlResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address.String(), bytes.NewReader(body))
	if err != nil {
		return sessionControlResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return sessionControlResponse{}, fmt.Errorf("connect to current session: %w", err)
	}
	defer response.Body.Close()
	var result sessionControlResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return result, fmt.Errorf("session endpoint returned HTTP %d: %w", response.StatusCode, err)
	}
	if result.Error != "" {
		return result, errors.New(result.Error)
	}
	if response.StatusCode != http.StatusOK {
		return result, fmt.Errorf("session endpoint returned HTTP %d", response.StatusCode)
	}
	if request.Action == "history" && result.History == nil || request.Action == "status" && result.Status == nil || request.Action == "change" && result.Change == nil || request.Action == "info" && result.Info == nil {
		return result, fmt.Errorf("session endpoint omitted the %s result", request.Action)
	}
	return result, nil
}
