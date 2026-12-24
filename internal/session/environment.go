package session

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
)

// EnvironmentChangeType uses pi's lossless custom-entry envelope to record a
// branch-local transition to another execution environment or working
// directory. Older readers preserve it as opaque custom data.
const EnvironmentChangeType = "pi-go.environment-change.v1"

// EnvironmentChange is the typed payload stored in an EnvironmentChangeType
// custom entry.
type EnvironmentChange struct {
	EnvironmentID string `json:"environmentId"`
	CWD           string `json:"cwd"`
	PathStyle     string `json:"pathStyle,omitempty"`
	Source        string `json:"source,omitempty"`
}

// ValidateEnvironmentChange checks structural validity of an environment
// transition payload.
func ValidateEnvironmentChange(change EnvironmentChange) error {
	if !utf8.ValidString(change.EnvironmentID) || strings.TrimSpace(change.EnvironmentID) == "" {
		return fmt.Errorf("%w: environment change environmentId must be non-empty valid UTF-8", ErrInvalidEntry)
	}
	if err := env.ValidateID(strings.TrimSpace(change.EnvironmentID)); err != nil {
		return fmt.Errorf("%w: invalid environment change environmentId: %v", ErrInvalidEntry, err)
	}
	if !utf8.ValidString(change.CWD) || strings.TrimSpace(change.CWD) == "" || strings.IndexByte(change.CWD, 0) >= 0 {
		return fmt.Errorf("%w: environment change cwd must be non-empty valid UTF-8", ErrInvalidEntry)
	}
	if change.PathStyle != "" &&
		change.PathStyle != string(env.PathStylePOSIX) &&
		change.PathStyle != string(env.PathStyleWindows) {
		return fmt.Errorf("%w: unsupported environment change pathStyle %q", ErrInvalidEntry, change.PathStyle)
	}
	if change.Source != "" {
		if !utf8.ValidString(change.Source) {
			return fmt.Errorf("%w: environment change source must be valid UTF-8", ErrInvalidEntry)
		}
		for _, r := range change.Source {
			if unicode.IsControl(r) {
				return fmt.Errorf("%w: environment change source must not contain control characters", ErrInvalidEntry)
			}
		}
	}
	return nil
}

// EnvironmentChange decodes a valid EnvironmentChangeType custom entry.
func (e Entry) EnvironmentChange() (EnvironmentChange, bool) {
	payload, ok := e.payload.(CustomPayload)
	if !ok || payload.CustomType != EnvironmentChangeType {
		return EnvironmentChange{}, false
	}
	var value EnvironmentChange
	if json.Unmarshal(payload.Data, &value) != nil || ValidateEnvironmentChange(value) != nil {
		return EnvironmentChange{}, false
	}
	value.EnvironmentID = env.NormalizeID(value.EnvironmentID)
	return value, true
}

// EnvironmentID returns the session header's primary environment identifier,
// defaulting to env.LocalID ("local").
func (m *SessionManager) EnvironmentID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.envIDLocked()
}

// Execution is the selected branch's target and the session-wide execution
// suspension. Following another branch cannot acknowledge a disconnect.
type Execution struct {
	Target       env.Target
	Changed      bool
	Interruption string
}

const EnvironmentInterruptedType = "pi-go.environment-interrupted.v1"

type environmentInterruption struct {
	SessionID     string `json:"sessionId"`
	EnvironmentID string `json:"environmentId"`
	Reason        string `json:"reason"`
}

func (m *SessionManager) Execution() Execution {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.store == nil {
		return Execution{Target: env.Target{EnvironmentID: env.NormalizeID(m.envID), CWD: m.cwd, PathStyle: m.pathStyle}}
	}
	m.store.mu.RLock()
	defer m.store.mu.RUnlock()
	return m.executionLocked(m.store, m.store.leaf)
}

func (m *SessionManager) ActiveEnvironment() (string, string, env.PathStyle) {
	t := m.Execution().Target
	return t.EnvironmentID, t.CWD, t.PathStyle
}

// Both locks are held by the caller. Inspect indexes only, never copy message
// bodies just to find the most recent environment record.
func (m *SessionManager) executionLocked(s *Session, leaf int) Execution {
	e := Execution{Target: env.Target{EnvironmentID: s.header.EnvironmentID(), CWD: m.cwd, PathStyle: m.pathStyle}}
	if e.Target.CWD == "" {
		e.Target.CWD = s.header.WorkingDir()
	}
	for left := len(s.entries); left > 0 && leaf >= 0; left-- {
		entry := s.entries[leaf]
		if change, ok := entry.EnvironmentChange(); ok {
			e.Target = env.Target{EnvironmentID: change.EnvironmentID, CWD: change.CWD, PathStyle: env.PathStyle(change.PathStyle)}
			e.Changed = true
			break
		}
		if !entry.hasParent {
			break
		}
		parent, ok := s.byID[entry.parentID]
		if !ok {
			break
		}
		leaf = parent
	}
	if e.Target.PathStyle == "" {
		e.Target.PathStyle = inferSessionPathStyle(e.Target.EnvironmentID, e.Target.CWD)
	}
	for i := len(s.entries) - 1; i >= 0; i-- {
		p, ok := s.entries[i].payload.(CustomPayload)
		if !ok {
			continue
		}
		if p.CustomType == EnvironmentChangeType {
			if _, valid := s.entries[i].EnvironmentChange(); valid {
				break
			}
		}
		if p.CustomType == EnvironmentInterruptedType {
			var v environmentInterruption
			if json.Unmarshal(p.Data, &v) != nil || v.SessionID == s.header.ID() {
				e.Interruption = v.Reason
				if e.Interruption == "" {
					e.Interruption = "execution environment disconnected"
				}
				break
			}
		}
	}
	return e
}

func (m *SessionManager) InterruptEnvironment(ctx context.Context, id, reason string) (Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.notifyReadChangeLocked()
	if m.store == nil {
		return Entry{}, ErrClosed
	}
	return m.checkpointLocked(ctx, interruptionPayload(m.store.Header().ID(), id, reason))
}

func interruptionPayload(sessionID, id, reason string) func(string) (EntryPayload, error) {
	return func(string) (EntryPayload, error) {
		data, err := json.Marshal(environmentInterruption{SessionID: sessionID, EnvironmentID: id, Reason: reason})
		return CustomPayload{CustomType: EnvironmentInterruptedType, Data: data}, err
	}
}

// AppendEnvironmentChange validates and appends an EnvironmentChangeType custom
// entry onto the active branch and returns the new entry ID.
func (m *SessionManager) AppendEnvironmentChange(envID, cwd string, pathStyle env.PathStyle) (string, error) {
	entry, err := m.AppendEnvironmentChangeContext(context.Background(), envID, cwd, pathStyle)
	if err != nil {
		return "", err
	}
	return entry.ID(), nil
}

// AppendEnvironmentChangeContext validates and appends an EnvironmentChangeType
// custom entry with context cancellation support.
func (m *SessionManager) AppendEnvironmentChangeContext(ctx context.Context, envID, cwd string, pathStyle env.PathStyle) (Entry, error) {
	return m.AppendEnvironmentChangeWithSource(ctx, envID, cwd, pathStyle, "")
}

// AppendEnvironmentChangeWithSource validates and appends an EnvironmentChangeType
// custom entry recording an optional origin source (e.g. "user", "agent", "fork").
func (m *SessionManager) AppendEnvironmentChangeWithSource(ctx context.Context, envID, cwd string, pathStyle env.PathStyle, source string) (Entry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
		return Entry{}, fmt.Errorf("%w: %w", ErrInvalidEntry, err)
	}
	normalizedID, _, err := normalizeHeaderEnvID(envID)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrInvalidEntry, err)
	}
	if pathStyle != "" && pathStyle != env.PathStylePOSIX && pathStyle != env.PathStyleWindows {
		return Entry{}, fmt.Errorf("%w: unsupported path style %q", ErrInvalidEntry, pathStyle)
	}
	resolvedCwd, err := resolveWorkingDirForEnv(normalizedID, pathStyle, cwd)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrInvalidEntry, err)
	}
	change := EnvironmentChange{
		EnvironmentID: normalizedID,
		CWD:           resolvedCwd,
		PathStyle:     string(pathStyle),
		Source:        source,
	}
	if err := ValidateEnvironmentChange(change); err != nil {
		return Entry{}, err
	}
	data, err := json.Marshal(change)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: encode environment change: %v", ErrInvalidEntry, err)
	}
	return m.appendPayload(ctx, CustomPayload{CustomType: EnvironmentChangeType, Data: data})
}

// ActiveEnvironment returns the active environment projected from the read
// index's current branch, validating that the underlying JSONL has not changed.
func (r *ReadIndex) ActiveEnvironment() (string, string, env.PathStyle, error) {
	type activeEnv struct {
		id    string
		cwd   string
		style env.PathStyle
	}
	value, err := readIndexed(r, func(manager *SessionManager) (activeEnv, error) {
		id, cwd, style := manager.ActiveEnvironment()
		return activeEnv{id: id, cwd: cwd, style: style}, nil
	})
	if err != nil {
		return "", "", "", err
	}
	return value.id, value.cwd, value.style, nil
}

// ForkFileTo reads sourceFile directly from Core's disk (never requiring the
// source environment to be online or opening a Runtime), extracts the branch
// path up to leafID (or the source's active leaf if leafID is empty), and
// creates a new persistent session anchored at (targetEnvID, targetCwd) with
// ParentSession set to sourceFile.
//
// If the copied history contains an EnvironmentChange entry pointing to a
// different environment or working directory, ForkFileTo appends a trailing
// EnvironmentChange entry anchored at (targetEnvID, targetCwd, targetPathStyle)
// so reopening the forked session resolves cleanly to the target environment.
func ForkFileTo(
	sourceFile, leafID, targetEnvID, targetCwd string,
	targetPathStyle env.PathStyle,
	sessionDir string,
	options ManagerOptions,
) (*SessionManager, error) {
	sourcePath, err := resolveSessionPath(sourceFile)
	if err != nil {
		return nil, err
	}
	normEnvID, _, err := normalizeHeaderEnvID(targetEnvID)
	if err != nil {
		return nil, err
	}
	if targetPathStyle != "" && targetPathStyle != env.PathStylePOSIX && targetPathStyle != env.PathStyleWindows {
		return nil, fmt.Errorf("%w: unsupported path style %q", ErrInvalidSession, targetPathStyle)
	}
	resolvedCwd, err := resolveWorkingDirForEnv(normEnvID, targetPathStyle, targetCwd)
	if err != nil {
		return nil, err
	}
	dir, err := resolveManagerSessionDirForEnv(normEnvID, targetPathStyle, resolvedCwd, sessionDir, true)
	if err != nil {
		return nil, err
	}

	runtime := normalizeRuntime(options.Now, options.NewEntryID)
	source, err := loadVolatileSessionSnapshot(sourcePath, runtime)
	if err != nil {
		return nil, err
	}
	defer source.Close()

	var path []Entry
	if leafID != "" {
		path, err = source.PathTo(leafID)
		if err != nil {
			return nil, err
		}
	} else {
		path = source.BranchPath()
	}

	resolvedLabels := resolvedManagerLabels(source.Entries())
	retained := make([]Entry, 0, len(path)+len(resolvedLabels)+1)
	parentID := ""
	hasParent := false
	for _, entry := range path {
		if _, label := entry.Payload().(LabelPayload); label {
			continue
		}
		reparented, reparentErr := reparentManagerEntry(entry, parentID, hasParent)
		if reparentErr != nil {
			return nil, reparentErr
		}
		retained = append(retained, reparented)
		parentID, hasParent = reparented.ID(), true
	}

	retainedIDs := make(map[string]struct{}, len(retained)+len(resolvedLabels)+1)
	for _, entry := range retained {
		retainedIDs[entry.ID()] = struct{}{}
	}
	for _, label := range resolvedLabels {
		if _, keep := retainedIDs[label.targetID]; !keep {
			continue
		}
		id, idErr := nextManagerEntryID(runtime, retainedIDs)
		if idErr != nil {
			return nil, idErr
		}
		labelCopy := label.label
		raw, encErr := encodePayloadEntry(id, parentID, hasParent, label.timestamp, LabelPayload{TargetID: label.targetID, Label: &labelCopy})
		if encErr != nil {
			return nil, encErr
		}
		labelEntry, decErr := decodeEntry(raw)
		if decErr != nil {
			return nil, decErr
		}
		retained = append(retained, labelEntry)
		retainedIDs[id] = struct{}{}
		parentID, hasParent = id, true
	}

	newOpts := options.NewSession
	newOpts.ParentSession = sourcePath
	newOpts.EnvironmentID = normEnvID
	newOpts.PathStyle = targetPathStyle
	header, err := newManagerHeader(resolvedCwd, newOpts, runtime)
	if err != nil {
		return nil, err
	}

	// If copied history contained any EnvironmentChange entry, ensure the new
	// branch ends anchored at (normEnvID, resolvedCwd, targetPathStyle) so
	// reopening cannot revert to an older/dead source environment.
	needsAnchor := false
	for i := len(retained) - 1; i >= 0; i-- {
		if change, ok := retained[i].EnvironmentChange(); ok {
			styleMismatch := targetPathStyle != "" && change.PathStyle != string(targetPathStyle) &&
				!(normEnvID == env.LocalID && change.PathStyle == "")
			if change.EnvironmentID != normEnvID || change.CWD != resolvedCwd || styleMismatch {
				needsAnchor = true
			}
			break
		}
	}
	if needsAnchor {
		id, idErr := nextManagerEntryID(runtime, retainedIDs)
		if idErr != nil {
			return nil, idErr
		}
		anchor := EnvironmentChange{
			EnvironmentID: normEnvID,
			CWD:           resolvedCwd,
			PathStyle:     string(targetPathStyle),
			Source:        "fork",
		}
		data, marshalErr := json.Marshal(anchor)
		if marshalErr != nil {
			return nil, fmt.Errorf("%w: encode fork environment anchor: %v", ErrInvalidEntry, marshalErr)
		}
		raw, encErr := encodePayloadEntry(id, parentID, hasParent, header.Timestamp(), CustomPayload{
			CustomType: EnvironmentChangeType,
			Data:       data,
		})
		if encErr != nil {
			return nil, encErr
		}
		anchorEntry, decErr := decodeEntry(raw)
		if decErr != nil {
			return nil, decErr
		}
		retained = append(retained, anchorEntry)
	}

	newFile := filepath.Join(dir, managerSessionFilename(header.Timestamp(), header.ID()))
	if filepath.Clean(newFile) == filepath.Clean(sourcePath) {
		return nil, ErrSourceEqualsTarget
	}
	durable, err := createSessionSnapshot(newFile, header, retained, runtime)
	if err != nil {
		return nil, err
	}
	return &SessionManager{
		cwd:         resolvedCwd,
		envID:       normEnvID,
		pathStyle:   targetPathStyle,
		sessionDir:  dir,
		sessionFile: newFile,
		persist:     true,
		flushed:     true,
		runtime:     runtime,
		store:       durable,
	}, nil
}
