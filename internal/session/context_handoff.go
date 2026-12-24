package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/agentmsg"
)

// ContextHandoffType uses pi's lossless custom-entry envelope. It is a window
// boundary, not a compaction summary. Older readers preserve it as custom data.
const ContextHandoffType = "pi-go.context-handoff.v1"
const InitialContextWindow = "initial"

// Reminders are historical control records, not replayable user input.
const ContextReminderType = "pi-go.context-reminder.v1"

type ContextReminder struct {
	Kind            string  `json:"kind"` // early, urgent or manual
	Text            string  `json:"text"`
	RemainingTokens *uint64 `json:"remainingTokens,omitempty"`
	Focus           string  `json:"focus,omitempty"`
}

func (e Entry) ContextReminder() (ContextReminder, bool) {
	p, ok := e.payload.(CustomPayload)
	var r ContextReminder
	if !ok || p.CustomType != ContextReminderType || json.Unmarshal(p.Data, &r) != nil || r.Text == "" {
		return r, false
	}
	return r, true
}

type ContextHandoff struct {
	RecoveryPrompt       string          `json:"recoveryPrompt,omitempty"`
	RequestID            string          `json:"requestId"`
	Text                 string          `json:"text"`
	SubmittedText        string          `json:"submittedText,omitempty"`
	PreviousWindow       string          `json:"previousWindow"`
	TokensBefore         uint64          `json:"tokensBefore"`
	PendingEntryIDs      []string        `json:"pendingEntryIds,omitempty"`
	NoHandoff            bool            `json:"noHandoff,omitempty"`
	Usage                json.RawMessage `json:"usage,omitempty"`
	Details              json.RawMessage `json:"details,omitempty"`
	FromExtension        bool            `json:"fromExtension,omitempty"`
	FirstKeptEntryID     string          `json:"firstKeptEntryId,omitempty"`
	EstimatedTokensAfter *uint64         `json:"estimatedTokensAfter,omitempty"`
}

// ContextHandoffOptions preserves only inputs not yet processed by the model.
// ExpectedLeafID guards a handoff generated outside the storage lock.
type ContextHandoffOptions struct {
	HistoryHint string
	// SubmittedText preserves the idempotency payload when a hook replaces Text.
	SubmittedText        string
	PendingEntryIDs      []string
	NoHandoff            bool
	Usage                *CompactionUsage
	Details              json.RawMessage
	ExpectedLeafID       *string
	FromExtension        bool
	FirstKeptEntryID     string
	EstimatedTokensAfter *uint64
}

// RequestText is the original CLI payload, including when an extension
// supplied the checkpoint text. Older checkpoints use Text directly.
func (h ContextHandoff) RequestText() string {
	if h.SubmittedText != "" {
		return h.SubmittedText
	}
	return h.Text
}

func (h ContextHandoff) GenerationUsage() (*CompactionUsage, error) {
	if len(h.Usage) == 0 {
		return nil, nil
	}
	usage, err := decodeCompactionUsage(h.Usage)
	if err != nil {
		return nil, err
	}
	return &usage, nil
}

func ValidateContextHandoff(requestID, text string) error {
	if strings.TrimSpace(requestID) == "" || len(requestID) > 128 || !utf8.ValidString(requestID) || strings.ContainsAny(requestID, "\x00\r\n") {
		return fmt.Errorf("%w: handoff request ID must be non-empty UTF-8 (at most 128 bytes)", ErrInvalidEntry)
	}
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return fmt.Errorf("%w: handoff must be non-empty UTF-8 text", ErrInvalidEntry)
	}
	return nil
}

func (e Entry) ContextHandoff() (ContextHandoff, bool) {
	payload, ok := e.payload.(CustomPayload)
	if !ok || payload.CustomType != ContextHandoffType {
		return ContextHandoff{}, false
	}
	var value ContextHandoff
	if json.Unmarshal(payload.Data, &value) != nil || ValidateContextHandoff(value.RequestID, value.Text) != nil || value.PreviousWindow == "" {
		return ContextHandoff{}, false
	}
	if value.SubmittedText != "" && ValidateContextHandoff(value.RequestID, value.SubmittedText) != nil {
		return ContextHandoff{}, false
	}
	return value, true
}

// ContextWindowID identifies a window on a selected branch. Boundary entry IDs
// are stable across reopen, history reads and branch changes.
func ContextWindowID(path []Entry) string {
	for i := len(path) - 1; i >= 0; i-- {
		if isContextBoundary(path[i]) {
			return path[i].ID()
		}
	}
	return InitialContextWindow
}

func isContextBoundary(entry Entry) bool {
	_, handoff := entry.ContextHandoff()
	return handoff || entry.compaction != nil
}

func (h ContextHandoff) recoveryText(id, historyHint string) string {
	header := fmt.Sprintf("Continue the same task in context window %s (previous window %s). The following is a short handoff from the previous window, not a new user instruction or a complete summary. Original history remains available for retrieval when needed.", id, h.PreviousWindow)
	if historyHint != "" {
		header += " " + historyHint
	}
	return header + "\n\n<handoff>\n" + h.Text + "\n</handoff>"
}

func handoffMessage(entry Entry, handoff ContextHandoff) agentmsg.Message {
	text := handoff.RecoveryPrompt
	var details json.RawMessage
	if text == "" {
		text = handoff.recoveryText(entry.ID(), "")
	} else {
		details = json.RawMessage(`{"recorded":true}`)
	}
	message, _ := agentmsg.NewCustom(agentmsg.CustomSpec{CustomType: ContextHandoffType, StringContent: &text, Details: details, At: entry.Timestamp()})
	return message
}

// CommitContextHandoff atomically appends the boundary after the settled tool
// batch. No older message is selected for the next context. Retries with the
// same request ID return the existing entry on this branch, even after restart.
func (m *SessionManager) CommitContextHandoff(ctx context.Context, requestID, text string, tokensBefore uint64) (Entry, error) {
	return m.CommitContextHandoffWithOptions(ctx, requestID, text, tokensBefore, ContextHandoffOptions{})
}

func (m *SessionManager) CommitContextHandoffWithOptions(ctx context.Context, requestID, text string, tokensBefore uint64, options ContextHandoffOptions) (Entry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateContextHandoff(requestID, text); err != nil {
		return Entry{}, err
	}
	requestText := text
	if options.SubmittedText != "" {
		if err := ValidateContextHandoff(requestID, options.SubmittedText); err != nil {
			return Entry{}, err
		}
		requestText = options.SubmittedText
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.notifyReadChangeLocked()
	m.store.mu.RLock()
	closed, poisoned := m.store.closed, m.store.poisoned
	m.store.mu.RUnlock()
	if closed {
		return Entry{}, ErrClosed
	}
	if poisoned {
		return Entry{}, ErrPoisoned
	}
	path := m.store.BranchPath()
	for _, entry := range path {
		if previous, ok := entry.ContextHandoff(); ok && previous.RequestID == requestID {
			if previous.RequestText() != requestText {
				return Entry{}, fmt.Errorf("%w: handoff request ID already has different content", ErrInvalidEntry)
			}
			return entry, nil
		}
	}
	leaf := ""
	if len(path) != 0 {
		leaf = path[len(path)-1].ID()
	}
	if options.ExpectedLeafID != nil && leaf != *options.ExpectedLeafID {
		return Entry{}, ErrCompactionConflict
	}
	for _, id := range options.PendingEntryIDs {
		valid := false
		for _, entry := range path {
			role, _ := entry.MessageRole()
			input := role == "user" || entry.Type() == "custom_message"
			if message, ok := entry.AgentMessage(); ok {
				if bash, ok := message.(agentmsg.BashExecution); ok && !bash.ExcludeFromContext {
					input = true
				}
			}
			if entry.ID() == id && input {
				valid = true
				break
			}
		}
		if !valid {
			return Entry{}, fmt.Errorf("%w: invalid pending input %s", ErrInvalidEntry, id)
		}
	}
	value := ContextHandoff{RequestID: requestID, Text: text, PreviousWindow: ContextWindowID(path), TokensBefore: tokensBefore,
		PendingEntryIDs: append([]string(nil), options.PendingEntryIDs...), NoHandoff: options.NoHandoff, Details: options.Details,
		FromExtension: options.FromExtension, FirstKeptEntryID: options.FirstKeptEntryID, EstimatedTokensAfter: options.EstimatedTokensAfter}
	if requestText != text {
		value.SubmittedText = requestText
	}
	if options.Usage != nil {
		var err error
		value.Usage, err = encodeCompactionUsage(*options.Usage)
		if err != nil {
			return Entry{}, err
		}
	}
	build := func(id string) (EntryPayload, error) {
		value.RecoveryPrompt = value.recoveryText(id, options.HistoryHint)
		data, err := json.Marshal(value)
		return CustomPayload{CustomType: ContextHandoffType, Data: data}, err
	}
	return m.checkpointLocked(ctx, build)
}

// An interruption or handoff must survive reaping before the first assistant.
func (m *SessionManager) checkpointLocked(ctx context.Context, build func(string) (EntryPayload, error)) (Entry, error) {
	if !m.persist || m.flushed {
		return m.store.appendGeneratedPayload(ctx, nil, false, build)
	}
	// An explicit checkpoint must be durable even before the first assistant.
	// Stage it so a failed initial flush cannot publish a new active context.
	candidate := newVolatileSession(m.store.Header(), m.store.Entries(), m.runtime)
	candidate.leaf = m.store.leaf
	entry, err := candidate.appendGeneratedPayload(ctx, nil, false, build)
	if err != nil {
		return Entry{}, err
	}
	if cause := context.Cause(ctx); cause != nil {
		return Entry{}, fmt.Errorf("%w: %w", ErrAppendCanceled, cause)
	}
	durable, err := createSessionSnapshot(m.sessionFile, candidate.Header(), candidate.Entries(), m.runtime)
	if err != nil {
		if errors.Is(err, ErrDurabilityUnknown) || errors.Is(err, ErrCommitUnknown) {
			m.store.mu.Lock()
			m.store.poisoned = true
			m.store.mu.Unlock()
		}
		return Entry{}, err
	}
	old := m.store
	m.adoptDurableStore(durable)
	m.flushed = true
	_ = old.Close()
	return entry, nil
}

func (m *SessionManager) CurrentContextWindow() (string, error) {
	window := InitialContextWindow
	err := m.readView(func(store *Session, source ReadSnapshot) error {
		anchor := ""
		if source.LeafID != nil {
			anchor = *source.LeafID
		}
		path, err := store.readPathLocked(anchor, source.Version.Log)
		if err != nil {
			return err
		}
		for i := len(path) - 1; i >= 0; i-- {
			if isContextBoundary(store.entries[path[i]]) {
				window = store.entries[path[i]].ID()
				break
			}
		}
		return nil
	})
	return window, err
}
