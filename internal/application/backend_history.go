package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/tool"
)

// The volatile history supplies the normal paged read API. It is rebuilt from
// session/load, never used as prompt context or persisted as a pi session.
type backendHistory struct {
	local              acp.LocalSession
	outputs            map[string]acp.SearchRef
	counts             agent.SessionStats
	receipts           []backendReceipt
	matchedReceipts    int
	nextReceipt        int
	receipt            backendReceipt
	projectedAt        time.Time
	manager            *session.SessionManager
	seq                uint64
	remoteIDs          map[string]string
	provenance         llm.AssistantProvenance
	user               []llm.UserContentBlock
	userID             string
	parts              []*messagePart
	messageID          string
	tools              map[string]*backendTool
	toolOrder          []string
	toolBatchCompleted bool
	lastText           string
	seenCompactions    map[string]struct{}
	pendingCompactions []acp.CompactionRecord
	nextCompaction     int
	replayUserCount    uint64
	replayLastUserHash string
	replayTurnMaxStep  int
	replayGlobalStep   int
}

type messagePart struct {
	thought bool
	text    strings.Builder
}

type contentBlock struct {
	Type, Text, MimeType, URI string
	Data                      []byte
}

type backendTool struct {
	name, kind, title, status         string
	input, output, locations, content json.RawMessage
	detached                          bool
	finished                          bool
	searchQuery, outputEntry          string
	deferred                          bool
}

func newBackendHistory(b backendBinding) (*backendHistory, error) {
	h := &backendHistory{
		provenance:      llm.AssistantProvenance{Provider: b.Info.Backend, API: "acp", Model: "unknown"},
		tools:           map[string]*backendTool{},
		remoteIDs:       map[string]string{},
		seenCompactions: map[string]struct{}{},
	}
	envID := env.NormalizeID(b.Info.EnvironmentID)
	var pathStyle env.PathStyle
	if envID != env.LocalID {
		if looksLikeWindowsPath(b.Info.CWD) {
			pathStyle = env.PathStyleWindows
		} else {
			pathStyle = env.PathStylePOSIX
		}
	}
	manager, err := session.InMemorySessionManagerWithOptions(b.Info.CWD, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: b.Info.ID, EnvironmentID: envID, PathStyle: pathStyle}, Now: h.now,
		NewEntryID: func() (string, error) { h.seq++; return fmt.Sprintf("m%x", h.seq), nil },
	})
	if err != nil {
		return nil, err
	}
	h.manager = manager
	return h, nil
}

const defaultExternalCompactionSummary = "外部 Agent 已完成上下文压缩。"

func (h *backendHistory) appendCompaction(id, summary string, tokensBefore uint64, manual bool, at time.Time) (bool, error) {
	if id != "" {
		if _, seen := h.seenCompactions[id]; seen {
			return false, nil
		}
	}
	text := strings.TrimSpace(summary)
	if text == "" {
		text = defaultExternalCompactionSummary
	}
	details := map[string]any{}
	if tokensBefore > 0 {
		details["tokensBefore"] = tokensBefore
	}
	if manual {
		details["kind"] = "manual"
	}
	var encodedDetails []byte
	if len(details) > 0 {
		var err error
		encodedDetails, err = json.Marshal(details)
		if err != nil {
			return false, err
		}
	}
	if at.IsZero() {
		at = h.now()
	}
	msg, err := agentmsg.NewCustomText("compaction", text, true, encodedDetails, at)
	if err != nil {
		return false, err
	}
	if _, err := h.manager.AppendCustomMessage(context.Background(), msg); err != nil {
		return false, err
	}
	if id != "" {
		h.seenCompactions[id] = struct{}{}
	}
	return true, nil
}

func (h *backendHistory) setReplayCompactions(records []acp.CompactionRecord) {
	h.pendingCompactions = append([]acp.CompactionRecord(nil), records...)
	h.nextCompaction = 0
}

func (h *backendHistory) emitReplayCompaction(cp acp.CompactionRecord) error {
	at := cp.CompletedAt
	if at.IsZero() {
		at = cp.CreatedAt
	}
	_, err := h.appendCompaction(cp.ID, cp.Summary, cp.TokensBefore, cp.Manual, at)
	return err
}

func userBlocksText(blocks []llm.UserContentBlock) string {
	var b strings.Builder
	for _, block := range blocks {
		if t, ok := block.(llm.TextBlock); ok {
			b.WriteString(t.Text())
		}
	}
	return b.String()
}

func parseAGYStepMessageID(messageID string) (int, bool) {
	rest, ok := strings.CutPrefix(messageID, "step-")
	if !ok || rest == "" {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func (h *backendHistory) flushCompactionsBeforeUser(nextUserHash string) error {
	if h.nextCompaction >= len(h.pendingCompactions) {
		return nil
	}
	// If the upcoming user message matches a pending checkpoint's following
	// user input, emit every pending checkpoint up through that match before
	// starting the new turn. This handles both normal turns (including manual
	// /compact) and leading checkpoints before pruned/archived early turns.
	if nextUserHash != "" {
		matchIdx := -1
		for i := h.nextCompaction; i < len(h.pendingCompactions); i++ {
			cp := h.pendingCompactions[i]
			if cp.NextUserHash != nextUserHash {
				continue
			}
			if h.replayTurnMaxStep > 0 && cp.AnchorUserStep >= 0 && h.replayTurnMaxStep < cp.AnchorUserStep {
				continue
			}
			if h.replayUserCount > 0 && h.replayGlobalStep > 0 && cp.StepIndex <= h.replayGlobalStep && cp.AnchorUserHash != h.replayLastUserHash {
				continue
			}
			matchIdx = i
			break
		}
		if matchIdx >= 0 {
			for h.nextCompaction <= matchIdx {
				if err := h.emitReplayCompaction(h.pendingCompactions[h.nextCompaction]); err != nil {
					return err
				}
				h.nextCompaction++
			}
			return nil
		}
	}
	// Fallback when the following user message did not match by hash: if the
	// previous replayed turn anchored the next pending checkpoint, flush it now.
	if h.replayUserCount > 0 && h.replayLastUserHash != "" {
		for h.nextCompaction < len(h.pendingCompactions) {
			cp := h.pendingCompactions[h.nextCompaction]
			if cp.AnchorUserHash != h.replayLastUserHash {
				break
			}
			if h.replayTurnMaxStep > 0 && cp.AnchorUserStep >= 0 && h.replayTurnMaxStep < cp.AnchorUserStep {
				break
			}
			if err := h.emitReplayCompaction(cp); err != nil {
				return err
			}
			h.nextCompaction++
		}
	}
	return nil
}

func (h *backendHistory) flushCompactionsBeforeStep(stepIdx int) error {
	if stepIdx > h.replayTurnMaxStep {
		h.replayTurnMaxStep = stepIdx
	}
	if stepIdx > h.replayGlobalStep {
		h.replayGlobalStep = stepIdx
	}
	if h.nextCompaction >= len(h.pendingCompactions) || h.hasBlockingTools() {
		return nil
	}
	for h.nextCompaction < len(h.pendingCompactions) && h.pendingCompactions[h.nextCompaction].StepIndex < stepIdx {
		if err := h.flushAssistant(nil, llm.Usage{}); err != nil {
			return err
		}
		if err := h.emitReplayCompaction(h.pendingCompactions[h.nextCompaction]); err != nil {
			return err
		}
		h.nextCompaction++
	}
	return nil
}

func (h *backendHistory) finishReplayCompactions() error {
	defer func() {
		for _, cp := range h.pendingCompactions {
			if cp.ID != "" {
				h.seenCompactions[cp.ID] = struct{}{}
			}
		}
		h.pendingCompactions = nil
	}()
	for h.nextCompaction < len(h.pendingCompactions) {
		cp := h.pendingCompactions[h.nextCompaction]
		eligible := cp.NextUserStep < 0 ||
			(h.replayLastUserHash != "" && cp.AnchorUserHash == h.replayLastUserHash && (h.replayTurnMaxStep == 0 || cp.AnchorUserStep < 0 || h.replayTurnMaxStep >= cp.AnchorUserStep)) ||
			(h.replayGlobalStep > 0 && cp.StepIndex < h.replayGlobalStep)
		if !eligible {
			break
		}
		if err := h.emitReplayCompaction(cp); err != nil {
			return err
		}
		h.nextCompaction++
	}
	return nil
}

func (h *backendHistory) appendWithRemoteID(m llm.ConversationMessage, err error, remoteID string) error {
	if err != nil {
		return err
	}
	entry, err := h.manager.AppendLLMMessage(context.Background(), m)
	if err == nil {
		if remoteID != "" {
			h.remoteIDs[entry.ID()] = remoteID
		}
		switch m.Role() {
		case llm.RoleUser:
			h.counts.UserMessages++
		case llm.RoleAssistant:
			h.counts.AssistantMessages++
			if _, ok := m.(llm.AssistantToolUseMessage); ok {
				h.counts.ToolCalls++
			}
		}
	}
	return err
}

func (h *backendHistory) append(m llm.ConversationMessage, err error) error {
	return h.appendWithRemoteID(m, err, "")
}

func (h *backendHistory) flushUser() error {
	if len(h.user) == 0 {
		return nil
	}
	userHash := acp.HashNormalizedUserText(userBlocksText(h.user))
	if err := h.flushCompactionsBeforeUser(userHash); err != nil {
		return err
	}
	h.matchReplay()
	h.projectedAt = h.receipt.Started
	msg, msgErr := llm.NewUserContentMessage(h.user, h.now())
	err := h.appendWithRemoteID(msg, msgErr, h.userID)
	h.projectedAt = h.receipt.Ended
	if err == nil {
		h.replayUserCount++
		h.replayLastUserHash = userHash
		h.replayTurnMaxStep = 0
	}
	h.user = nil
	h.userID = ""
	return err
}

func (h *backendHistory) blocks() ([]llm.AssistantBlock, error) {
	var blocks []llm.AssistantBlock
	for _, p := range h.parts {
		var b llm.AssistantBlock
		var err error
		if p.thought {
			b, err = llm.NewThinkingBlock(p.text.String())
		} else {
			b, err = llm.NewTextBlock(p.text.String())
		}
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, b)
	}
	return blocks, nil
}

func (h *backendHistory) flushAssistant(tool *llm.ToolCallBlock, usage llm.Usage) error {
	blocks, err := h.blocks()
	if err != nil {
		return err
	}
	if tool != nil {
		msg, msgErr := llm.NewAssistantToolUseMessage(append(blocks, *tool), usage, h.now(), h.provenance)
		err = h.appendWithRemoteID(msg, msgErr, h.messageID)
	} else if len(blocks) > 0 {
		msg, msgErr := llm.NewAssistantRichMessage(blocks, llm.FinishStop, usage, h.now(), h.provenance)
		err = h.appendWithRemoteID(msg, msgErr, h.messageID)
		var text strings.Builder
		for _, p := range h.parts {
			if !p.thought {
				text.WriteString(p.text.String())
			}
		}
		h.lastText = text.String()
	}
	h.parts = nil
	h.messageID = ""
	return err
}

func (h *backendHistory) hasRunningTools() bool {
	for _, id := range h.toolOrder {
		if !h.tools[id].finished {
			return true
		}
	}
	return false
}

// hasBlockingTools reports whether any unfinished tool is still expected to be
// synchronously blocking the active model turn (as opposed to an async or
// background tool that detached once the model loop moved on).
func (h *backendHistory) hasBlockingTools() bool {
	for _, id := range h.toolOrder {
		t := h.tools[id]
		if !t.finished && !t.detached {
			return true
		}
	}
	return false
}

func (h *backendHistory) detachRunningTools() {
	for _, id := range h.toolOrder {
		t := h.tools[id]
		if !t.finished {
			t.detached = true
		}
	}
}

func decodeChunkText(raw json.RawMessage) (string, error) {
	var c contentBlock
	if err := json.Unmarshal(raw, &c); err != nil {
		return "", err
	}
	if c.Type != "text" {
		c.Text = string(raw)
	}
	return c.Text, nil
}

func (h *backendHistory) finish(usage llm.Usage) error {
	return h.finishWithDetachedStatus(usage, "interrupted")
}

func (h *backendHistory) finishWithDetachedStatus(usage llm.Usage, detachedStatus string) error {
	if err := h.flushUser(); err != nil {
		return err
	}
	if detachedStatus == "" {
		detachedStatus = "interrupted"
	}
	if !h.projectedAt.IsZero() {
		var err error
		usage, err = llm.NewUsage(h.receipt.Usage)
		if err != nil {
			return err
		}
	}
	if err := h.flushAssistant(nil, usage); err != nil {
		h.projectedAt = time.Time{}
		return err
	}
	for _, id := range h.toolOrder {
		t := h.tools[id]
		if !t.finished {
			if t.detached {
				t.status = detachedStatus
			} else {
				t.status = "interrupted"
			}
			if err := h.finishTool(id, t); err != nil {
				h.projectedAt = time.Time{}
				return err
			}
		}
	}
	h.indexOutputs()
	h.toolOrder = nil
	h.toolBatchCompleted = false
	clear(h.tools)
	h.projectedAt = time.Time{}
	return nil
}

func (h *backendHistory) update(u acp.Update, replay bool) error {
	switch u.SessionUpdate {
	case "user_message_chunk":
		if !replay {
			return nil
		} // live input is already visible
		if len(h.user) == 0 || u.MessageID != "" && u.MessageID != h.userID {
			if err := h.finish(llm.Usage{}); err != nil {
				return err
			}
		}
		h.userID = u.MessageID
		var c contentBlock
		if err := json.Unmarshal(u.Content, &c); err != nil {
			return err
		}
		var block llm.UserContentBlock
		var err error
		switch c.Type {
		case "image":
			block, err = llm.NewImageDataBlock(c.MimeType, c.Data)
		case "text":
			block, err = llm.NewTextBlock(c.Text)
		default:
			block, err = llm.NewTextBlock(string(u.Content))
		}
		if err != nil {
			return err
		}
		h.user = append(h.user, block)
	case "agent_message_chunk", "agent_thought_chunk":
		if err := h.flushUser(); err != nil {
			return err
		}
		text, err := decodeChunkText(u.Content)
		if err != nil {
			return err
		}
		if text == "" {
			return nil
		}
		h.detachRunningTools()
		if replay {
			if stepIdx, ok := parseAGYStepMessageID(u.MessageID); ok {
				if err := h.flushCompactionsBeforeStep(stepIdx); err != nil {
					return err
				}
			}
		}
		if u.MessageID != "" && h.messageID != "" && u.MessageID != h.messageID {
			if err := h.flushAssistant(nil, llm.Usage{}); err != nil {
				return err
			}
		}
		if u.MessageID != "" {
			h.messageID = u.MessageID
		}
		thought := u.SessionUpdate == "agent_thought_chunk"
		if len(h.parts) == 0 || h.parts[len(h.parts)-1].thought != thought {
			h.parts = append(h.parts, &messagePart{thought: thought})
		}
		h.parts[len(h.parts)-1].text.WriteString(text)
	case "tool_call", "tool_call_update":
		if err := h.flushUser(); err != nil {
			return err
		}
		return h.updateTool(u)
	}
	return nil
}

func (h *backendHistory) updateTool(u acp.Update) error {
	id := u.ToolCallID
	if id == "" {
		return errors.New("ACP tool call is missing its id")
	}
	t := h.tools[id]
	fresh := t == nil
	if fresh {
		if h.toolBatchCompleted {
			h.detachRunningTools()
		}
		h.toolBatchCompleted = false
		name := u.Name
		if name == "" {
			name = u.Kind
		}
		if name == "" {
			name = "tool"
		}
		t = &backendTool{name: name, input: json.RawMessage("{}")}
		h.tools[id] = t
		h.toolOrder = append(h.toolOrder, id)
	}
	if t.finished {
		return nil
	}
	if u.Kind != "" {
		t.kind = u.Kind
	}
	if u.Title != "" {
		t.title = u.Title
	}
	if u.Status != "" {
		t.status = u.Status
	}
	if u.RawInput != nil {
		t.input = u.RawInput
		if len(t.input) > 0 && t.input[0] != '{' {
			t.input, _ = json.Marshal(map[string]json.RawMessage{"value": t.input})
		}
	}
	if u.RawOutput != nil {
		t.output = u.RawOutput
	}
	if u.Content != nil {
		t.content = u.Content
	}
	if u.Locations != nil {
		t.locations = u.Locations
	}
	if fresh {
		block, err := llm.NewToolCallBlock(id, t.name, t.input)
		if err != nil {
			return err
		}
		if err = h.flushAssistant(&block, llm.Usage{}); err != nil {
			return err
		}
	}
	if slices.Contains([]string{"completed", "failed", "cancelled"}, t.status) {
		return h.finishTool(id, t)
	}
	return nil
}

func (t *backendTool) result() ([]llm.ToolResultContentBlock, json.RawMessage, error) {
	var content []llm.ToolResultContentBlock
	var changes []tool.FileChange
	var records []struct {
		Path, OldText, NewText string
		Type                   string
		Content                contentBlock
	}
	if len(t.content) > 0 {
		if err := json.Unmarshal(t.content, &records); err != nil {
			return nil, nil, err
		}
	}
	for _, item := range records {
		if item.Type == "diff" {
			changes = append(changes, tool.FileChange{Path: item.Path, Patch: tool.FilePatch(item.Path, item.OldText, item.NewText)})
		}
		if item.Type != "content" {
			continue
		}
		b := item.Content
		switch b.Type {
		case "text":
			text, err := llm.NewTextBlock(b.Text)
			if err != nil {
				return nil, nil, err
			}
			content = append(content, text)
		case "image":
			image, err := llm.NewImageDataBlock(b.MimeType, b.Data)
			if err != nil {
				return nil, nil, err
			}
			content = append(content, image)
		}
	}
	if len(content) == 0 && len(changes) == 0 && !t.deferred && len(t.output) > 0 && string(t.output) != "null" && string(t.output) != "{}" {
		var out string
		if json.Unmarshal(t.output, &out) != nil {
			out = string(t.output)
		}
		text, err := llm.NewTextBlock(out)
		if err != nil {
			return nil, nil, err
		}
		content = append(content, text)
	}
	// Keep structured diffs, locations and arbitrary tool results even when
	// the host doesn't have a specialized renderer for the tool.
	activity := t.activity(changes)
	activity.DeferredOutput = t.deferred
	if activity.Operation == "web-search" && t.status == "completed" {
		activity.OutputFormat = "markdown"
	}
	detailsMap := map[string]any{"activity": activity,
		"status": t.status, "kind": t.kind, "output": t.output, "locations": t.locations, "content": t.content}
	if t.detached || t.status == "background" {
		detailsMap["background"] = true
	}
	details, err := json.Marshal(detailsMap)
	return content, details, err
}

func (h *backendHistory) finishTool(id string, t *backendTool) error {
	// Preserve strict chronological append order when an async/background tool
	// completes after buffered assistant thinking/text has already arrived.
	if len(h.parts) > 0 {
		if err := h.flushAssistant(nil, llm.Usage{}); err != nil {
			return err
		}
	}
	if h.local.SearchOutput != nil {
		a := t.activity(nil)
		if a.Operation == "web-search" && a.Query != "" {
			t.searchQuery = a.Query
			t.deferred = t.status == "completed" && emptyToolData(t.output) && emptyToolData(t.content)
		}
	}
	content, details, err := t.result()
	if err != nil {
		return err
	}
	if !t.detached {
		h.toolBatchCompleted = true
	}
	t.finished = true
	isError := t.status != "completed" && t.status != "background"
	message, err := llm.NewToolResultContentMessageWithDetails(id, t.name, content, isError, h.now(), details)
	if err != nil {
		return err
	}
	entry, err := h.manager.AppendLLMMessage(context.Background(), message)
	if err == nil {
		h.counts.ToolResults++
		if t.deferred {
			t.outputEntry = entry.ID()
		}
	}
	return err
}

func (h *backendHistory) live(r *agent.ReadSnapshot) error {
	for _, id := range h.toolOrder {
		t := h.tools[id]
		if t.finished {
			continue
		}
		content, details, err := t.result()
		if err != nil {
			return err
		}
		r.ToolsRunning = append(r.ToolsRunning, agent.ReadToolProgress{ToolCallID: id, ToolName: t.name, Arguments: t.input, Update: &agent.ToolUpdate{Content: content, Details: details}})
	}
	if len(h.parts) == 0 {
		return nil
	}
	blocks, err := h.blocks()
	if err != nil {
		return err
	}
	current, err := llm.NewAssistantRichMessage(blocks, llm.FinishStop, llm.Usage{}, time.Now(), h.provenance)
	if err != nil {
		return err
	}
	message, err := agentmsg.NewLLM(current)
	if err != nil {
		return err
	}
	r.Streaming = &agent.ReadMessage{ID: fmt.Sprintf("m%x", h.seq+1), Message: message}
	return nil
}
