package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/acp"
	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/session"
	"github.com/cat3399/pi-go/internal/tool"
)

// The volatile history supplies the normal paged read API. It is rebuilt from
// session/load, never used as prompt context or persisted as a pi session.
type backendHistory struct {
	local           acp.LocalSession
	outputs         map[string]acp.SearchRef
	counts          agent.SessionStats
	receipts        []backendReceipt
	matchedReceipts int
	nextReceipt     int
	receipt         backendReceipt
	projectedAt     time.Time
	manager         *session.SessionManager
	remoteIDs       map[string]string
	provenance      llm.AssistantProvenance
	user            []llm.UserContentBlock
	userID          string
	parts           []*messagePart
	messageID       string
	tools           map[string]*backendTool
	toolOrder       []string
	lastText        string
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
	finished                          bool
	searchQuery, outputEntry          string
	deferred                          bool
}

func newBackendHistory(b backendBinding) (*backendHistory, error) {
	var seq uint64
	h := &backendHistory{provenance: llm.AssistantProvenance{Provider: b.Info.Backend, API: "acp", Model: "unknown"}, tools: map[string]*backendTool{}, remoteIDs: map[string]string{}}
	manager, err := session.InMemorySessionManagerWithOptions(b.Info.CWD, session.ManagerOptions{
		NewSession: session.NewSessionOptions{ID: b.Info.ID}, Now: h.now,
		NewEntryID: func() (string, error) { seq++; return fmt.Sprintf("m%x", seq), nil },
	})
	if err != nil {
		return nil, err
	}
	h.manager = manager
	return h, nil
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
	h.matchReplay()
	h.projectedAt = h.receipt.Started
	msg, msgErr := llm.NewUserContentMessage(h.user, h.now())
	err := h.appendWithRemoteID(msg, msgErr, h.userID)
	h.projectedAt = h.receipt.Ended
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

func (h *backendHistory) finish(usage llm.Usage) error {
	if err := h.flushUser(); err != nil {
		return err
	}
	for _, id := range h.toolOrder {
		t := h.tools[id]
		if !t.finished {
			t.status = "interrupted"
			if err := h.finishTool(id, t); err != nil {
				return err
			}
		}
	}
	h.indexOutputs()
	h.toolOrder = nil
	clear(h.tools)
	if !h.projectedAt.IsZero() {
		var err error
		usage, err = llm.NewUsage(h.receipt.Usage)
		if err != nil {
			return err
		}
	}
	err := h.flushAssistant(nil, usage)
	h.projectedAt = time.Time{}
	return err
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
		var c contentBlock
		if err := json.Unmarshal(u.Content, &c); err != nil {
			return err
		}
		if c.Type != "text" {
			c.Text = string(u.Content)
		}
		if c.Text == "" {
			return nil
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
		h.parts[len(h.parts)-1].text.WriteString(c.Text)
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
	details, err := json.Marshal(map[string]any{"activity": activity,
		"status": t.status, "kind": t.kind, "output": t.output, "locations": t.locations, "content": t.content})
	return content, details, err
}

func (h *backendHistory) finishTool(id string, t *backendTool) error {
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
	t.finished = true
	message, err := llm.NewToolResultContentMessageWithDetails(id, t.name, content, t.status != "completed", h.now(), details)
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
	r.Streaming = &agent.ReadMessage{ID: fmt.Sprintf("m%x", r.MessageCount+1), Message: message}
	return nil
}
