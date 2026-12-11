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
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/session"
)

const contextHandoffInstruction = `Use bash to run "${PI_EXECUTABLE}" session context new --handoff-stdin and supply the handoff on stdin (for example, with a quoted heredoc). Include current progress, relevant files and the next direction. This saves the handoff and switches windows after the current tool batch; continue the same task afterward.`

type sessionControlRequest struct {
	SessionID string                     `json:"sessionId"`
	Action    string                     `json:"action"`
	Query     session.HistoryViewQuery   `json:"query,omitempty"`
	Change    agent.ContextChangeRequest `json:"change,omitempty"`
}

type sessionLiveInfo struct {
	SessionID     string              `json:"sessionId"`
	Backend       string              `json:"backend,omitempty"`
	Provider      string              `json:"provider,omitempty"`
	Model         string              `json:"model,omitempty"`
	ThinkingLevel string              `json:"thinkingLevel,omitempty"`
	CWD           string              `json:"cwd"`
	SessionName   string              `json:"sessionName,omitempty"`
	Phase         string              `json:"phase,omitempty"`
	MessageCount  int                 `json:"messageCount"`
	ContextUsage  *agent.ContextUsage `json:"contextUsage,omitempty"`
	Capabilities  *acp.Capabilities   `json:"capabilities,omitempty"`
}

func liveInfoFromState(state application.State) sessionLiveInfo {
	info := sessionLiveInfo{
		SessionID:     state.SessionID,
		ThinkingLevel: string(state.ThinkingLevel),
		CWD:           state.CWD,
		Phase:         state.Phase.String(),
		MessageCount:  state.MessageCount,
		ContextUsage:  state.ContextUsage,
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
	server := &http.Server{Handler: sessionControlHandler(target, token), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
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
		if r.Method != http.MethodPost || r.URL.Path != "/session" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "session access denied", http.StatusUnauthorized)
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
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
		if request.SessionID != access.SessionID() {
			http.Error(w, "session ID does not match this endpoint", http.StatusConflict)
			return
		}
		var response sessionControlResponse
		var err error
		switch request.Action {
		case "info":
			info := access.Info()
			response.Info = &info
			if state, stateErr := access.LiveState(); stateErr == nil {
				live := liveInfoFromState(state)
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
