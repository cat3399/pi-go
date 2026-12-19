package surfacewire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	protocolv1 "github.com/cat3399/pi-go/internal/protocol/v1"
	"github.com/cat3399/pi-go/internal/provider"
)

var ErrInvalidRequest = errors.New("invalid surface request")

func invalidRequest(err error) error {
	return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
}

// ApplicationSnapshot is the cursor-consistent application projection shared
// by HTTP/SSE and native GUI IPC. It contains no surface-owned state.
type ApplicationSnapshot struct {
	Revision          uint64        `json:"revision"`
	Cursor            string        `json:"cursor"`
	AgentDir          string        `json:"agentDir"`
	DefaultCWD        string        `json:"defaultCwd"`
	Environments      []env.Info    `json:"environments,omitempty"`
	Projects          []ProjectInfo `json:"projects"`
	Sessions          []SessionInfo `json:"sessions"`
	RunningSessionIDs []string      `json:"runningSessionIds"`
}

func Snapshot(api application.API) (ApplicationSnapshot, error) {
	if api == nil {
		return ApplicationSnapshot{}, errors.New("application API is required")
	}
	value, err := api.Snapshot()
	if err != nil {
		return ApplicationSnapshot{}, err
	}
	sessions := make([]SessionInfo, 0, len(value.Sessions))
	for _, info := range value.Sessions {
		sessions = append(sessions, SessionInfoFromApplication(info))
	}
	return ApplicationSnapshot{
		Revision: value.Revision, Cursor: EncodeEventCursor(value.Cursor), AgentDir: value.AgentDir, DefaultCWD: value.DefaultCWD,
		Environments: value.Environments,
		Projects:     projectsFromApplication(value.Projects), Sessions: sessions, RunningSessionIDs: value.RunningSessionIDs,
	}, nil
}

type ProjectInfo struct {
	EnvironmentID string `json:"environmentId"`
	Path          string `json:"path"`
	Modified      string `json:"modified"`
	SessionCount  int    `json:"sessionCount"`
}

type CreateSessionRequest struct {
	Backend       string                  `json:"backend,omitempty"`
	EnvironmentID string                  `json:"environmentId,omitempty"`
	CWD           string                  `json:"cwd"`
	Provider      string                  `json:"provider,omitempty"`
	ModelID       string                  `json:"modelId,omitempty"`
	ToolNames     *[]string               `json:"toolNames,omitempty"`
	ThinkingLevel *provider.ThinkingLevel `json:"thinkingLevel,omitempty"`
}

type CreateSessionResult struct {
	SessionID     string                 `json:"sessionId"`
	EnvironmentID string                 `json:"environmentId,omitempty"`
	Revision      uint64                 `json:"revision"`
	Model         *SelectedModel         `json:"model"`
	ThinkingLevel provider.ThinkingLevel `json:"thinkingLevel"`
}

type DirectoryEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type DirectoryView struct {
	Path        string           `json:"path"`
	ParentPath  *string          `json:"parentPath"`
	Directories []DirectoryEntry `json:"directories"`
	Drives      []DirectoryEntry `json:"drives,omitempty"`
}

type FileEntry struct {
	Name     string `json:"name"`
	IsDir    bool   `json:"isDir"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

type FileList struct {
	Path    string      `json:"path"`
	Entries []FileEntry `json:"entries"`
}

func BrowseDirectories(ctx context.Context, api application.API, requested string) (DirectoryView, error) {
	return BrowseDirectoriesInEnv(ctx, api, env.LocalID, requested)
}

func BrowseDirectoriesInEnv(ctx context.Context, api application.API, envID, requested string) (DirectoryView, error) {
	if api == nil {
		return DirectoryView{}, errors.New("application API is required")
	}
	var (
		result application.DirectoryBrowseResult
		err    error
	)
	if env.NormalizeID(envID) == env.LocalID {
		result, err = api.BrowseDirectories(ctx, requested)
	} else {
		result, err = api.BrowseDirectoriesInEnv(ctx, envID, requested)
	}
	if err != nil {
		return DirectoryView{}, err
	}
	view := DirectoryView{
		Path: result.Path, ParentPath: result.ParentPath,
		Directories: make([]DirectoryEntry, 0, len(result.Directories)),
	}
	for _, entry := range result.Directories {
		view.Directories = append(view.Directories, DirectoryEntry{Name: entry.Name, Path: entry.Path})
	}
	if result.Drives != nil {
		view.Drives = make([]DirectoryEntry, 0, len(result.Drives))
		for _, entry := range result.Drives {
			view.Drives = append(view.Drives, DirectoryEntry{Name: entry.Name, Path: entry.Path})
		}
	}
	return view, nil
}

func ListFiles(ctx context.Context, api application.API, requested string) (FileList, error) {
	return ListFilesInEnv(ctx, api, env.LocalID, requested)
}

func ListFilesInEnv(ctx context.Context, api application.API, envID, requested string) (FileList, error) {
	if api == nil {
		return FileList{}, errors.New("application API is required")
	}
	var (
		result application.FileList
		err    error
	)
	if env.NormalizeID(envID) == env.LocalID {
		result, err = api.ListFiles(ctx, requested)
	} else {
		result, err = api.ListFilesInEnv(ctx, envID, requested)
	}
	if err != nil {
		return FileList{}, err
	}
	view := FileList{
		Path: result.Path, Entries: make([]FileEntry, 0, len(result.Entries)),
	}
	for _, entry := range result.Entries {
		view.Entries = append(view.Entries, FileEntry{
			Name: entry.Name, IsDir: entry.IsDir, Size: entry.Size, Modified: entry.Modified,
		})
	}
	return view, nil
}

func CreateSession(ctx context.Context, api application.API, input CreateSessionRequest) (CreateSessionResult, error) {
	if api == nil {
		return CreateSessionResult{}, errors.New("application API is required")
	}
	input.EnvironmentID = strings.TrimSpace(input.EnvironmentID)
	input.CWD = strings.TrimSpace(input.CWD)
	input.Provider = strings.TrimSpace(input.Provider)
	input.ModelID = strings.TrimSpace(input.ModelID)
	if input.CWD == "" {
		return CreateSessionResult{}, invalidRequest(errors.New("cwd is required"))
	}
	if input.EnvironmentID != "" {
		if err := env.ValidateID(input.EnvironmentID); err != nil {
			return CreateSessionResult{}, invalidRequest(err)
		}
	}
	resolved := input.CWD
	if env.NormalizeID(input.EnvironmentID) == env.LocalID {
		var err error
		resolved, err = NormalizeUserCWD(input.CWD)
		if err != nil {
			return CreateSessionResult{}, invalidRequest(err)
		}
	}
	if input.Backend == "" && (input.Provider == "") != (input.ModelID == "") {
		return CreateSessionResult{}, invalidRequest(errors.New("provider and modelId must be provided together"))
	}
	if input.ToolNames != nil && *input.ToolNames == nil {
		return CreateSessionResult{}, invalidRequest(errors.New("toolNames must be an array of strings"))
	}
	if input.ThinkingLevel != nil && !input.ThinkingLevel.Valid() {
		return CreateSessionResult{}, invalidRequest(fmt.Errorf("invalid thinking level: %s", *input.ThinkingLevel))
	}
	toolNames := []string(nil)
	if input.ToolNames != nil {
		toolNames = append(toolNames, (*input.ToolNames)...)
	}
	state, err := api.NewSession(ctx, application.NewSessionOptions{
		Backend: input.Backend, EnvironmentID: input.EnvironmentID, CWD: resolved, Provider: input.Provider, ModelID: input.ModelID,
		ToolNames: toolNames, HasToolNames: input.ToolNames != nil, ThinkingLevel: input.ThinkingLevel,
	})
	if err != nil {
		return CreateSessionResult{}, err
	}
	return CreateSessionResult{
		SessionID: state.SessionID, EnvironmentID: env.NormalizeID(state.EnvironmentID), Revision: api.CurrentRevision(),
		Model: StateModel(state), ThinkingLevel: state.ThinkingLevel,
	}, nil
}

func NormalizeUserCWD(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "~" || strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if value == "~" {
			value = home
		} else {
			value = filepath.Join(home, value[2:])
		}
	}
	return application.ValidateCWD(value)
}

func ListProjects(api application.API) ([]ProjectInfo, error) {
	if api == nil {
		return nil, errors.New("application API is required")
	}
	values, err := api.ListProjects()
	if err != nil {
		return nil, err
	}
	return projectsFromApplication(values), nil
}

func projectsFromApplication(values []application.ProjectInfo) []ProjectInfo {
	result := make([]ProjectInfo, 0, len(values))
	for _, value := range values {
		result = append(result, ProjectInfo{
			EnvironmentID: env.NormalizeID(value.EnvironmentID),
			Path:          value.Path, Modified: formatWebTime(value.Modified), SessionCount: value.SessionCount,
		})
	}
	return result
}

func AddProject(ctx context.Context, api application.API, requested string) (ProjectInfo, error) {
	return AddProjectInEnv(ctx, api, env.LocalID, requested)
}

func AddProjectInEnv(ctx context.Context, api application.API, envID, requested string) (ProjectInfo, error) {
	if api == nil {
		return ProjectInfo{}, errors.New("application API is required")
	}
	trimmedEnv := strings.TrimSpace(envID)
	if trimmedEnv != "" {
		if err := env.ValidateID(trimmedEnv); err != nil {
			return ProjectInfo{}, invalidRequest(err)
		}
	}
	var (
		project application.ProjectInfo
		err     error
	)
	if env.NormalizeID(trimmedEnv) == env.LocalID {
		path, normErr := NormalizeUserCWD(requested)
		if normErr != nil {
			return ProjectInfo{}, invalidRequest(normErr)
		}
		project, err = api.AddProject(ctx, path)
	} else {
		requested = strings.TrimSpace(requested)
		if requested == "" {
			return ProjectInfo{}, invalidRequest(errors.New("project path is required"))
		}
		project, err = api.AddProjectInEnv(ctx, trimmedEnv, requested)
	}
	if err != nil {
		return ProjectInfo{}, err
	}
	return ProjectInfo{
		EnvironmentID: env.NormalizeID(project.EnvironmentID),
		Path:          project.Path, Modified: formatWebTime(project.Modified), SessionCount: project.SessionCount,
	}, nil
}

func RemoveProject(ctx context.Context, api application.API, requested string) error {
	return RemoveProjectInEnv(ctx, api, env.LocalID, requested)
}

func RemoveProjectInEnv(ctx context.Context, api application.API, envID, requested string) error {
	if api == nil {
		return errors.New("application API is required")
	}
	trimmedEnv := strings.TrimSpace(envID)
	if trimmedEnv != "" {
		if err := env.ValidateID(trimmedEnv); err != nil {
			return invalidRequest(err)
		}
	}
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return invalidRequest(errors.New("project path is required"))
	}
	if env.NormalizeID(trimmedEnv) == env.LocalID {
		return api.RemoveProject(ctx, requested)
	}
	return api.RemoveProjectInEnv(ctx, trimmedEnv, requested)
}

func RenameSession(ctx context.Context, api application.API, sessionID, name string) error {
	if api == nil {
		return errors.New("application API is required")
	}
	sessionID = strings.TrimSpace(sessionID)
	name = strings.TrimSpace(name)
	if sessionID == "" {
		return invalidRequest(errors.New("session id is required"))
	}
	if name == "" {
		return invalidRequest(errors.New("name cannot be empty"))
	}
	return api.RenameSession(ctx, sessionID, name)
}

func DeleteSession(ctx context.Context, api application.API, sessionID string) error {
	if api == nil {
		return errors.New("application API is required")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return invalidRequest(errors.New("session id is required"))
	}
	return api.DeleteSession(ctx, sessionID)
}

type CommandResponse struct {
	Data any `json:"data"`
}

func DispatchJSON(ctx context.Context, api application.API, sessionID string, payload []byte, source agent.InputSource) (CommandResponse, error) {
	if api == nil {
		return CommandResponse{}, errors.New("application API is required")
	}
	command, err := protocolv1.DecodeCommand(payload, source)
	if err != nil {
		return CommandResponse{}, invalidRequest(err)
	}
	result, err := api.Dispatch(ctx, sessionID, command)
	if err != nil {
		return CommandResponse{}, err
	}
	data, present, err := protocolv1.EncodeResult(result)
	if err != nil {
		return CommandResponse{}, err
	}
	if !present {
		data = nil
	}
	return CommandResponse{Data: data}, nil
}

type EventEnvelope struct {
	Sequence  uint64 `json:"sequence"`
	Cursor    string `json:"cursor,omitempty"`
	SessionID string `json:"sessionId"`
	Event     any    `json:"event"`
}

func EncodeEvent(event application.Event) (EventEnvelope, error) {
	encoded, err := protocolv1.EncodeEvent(event)
	if err != nil {
		return EventEnvelope{}, err
	}
	return EventEnvelope{Sequence: event.Sequence, Cursor: EncodeEventCursor(application.EventCursor{Epoch: event.Epoch, Sequence: event.Sequence}), SessionID: event.SessionID, Event: encoded}, nil
}

// DecodeCommandPayload validates that a Wails string argument is one JSON
// object before it reaches the canonical command decoder.
func DecodeCommandPayload(value string) ([]byte, error) {
	payload := []byte(strings.TrimSpace(value))
	if len(payload) == 0 {
		return nil, invalidRequest(errors.New("command payload is required"))
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(payload, &object); err != nil {
		return nil, invalidRequest(fmt.Errorf("invalid JSON: %w", err))
	}
	if object == nil {
		return nil, invalidRequest(errors.New("command payload must be an object"))
	}
	return payload, nil
}
