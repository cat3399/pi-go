package session

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/agentmsg"
	"github.com/cat3399/pi-go/internal/llm"
)

func encodeMessage(message llm.ConversationMessage, _ AppendOptions) (json.RawMessage, error) {
	switch message := message.(type) {
	case llm.UserTextMessage:
		if blocks := message.Content(); len(blocks) == 1 {
			if _, signed := blocks[0].TextSignature(); !signed {
				content, err := json.Marshal(blocks[0].Text())
				if err != nil {
					return nil, err
				}
				encoded := append([]byte(nil), `{"role":"user","content":`...)
				encoded = append(encoded, content...)
				encoded = append(encoded, `,"timestamp":`...)
				encoded = strconv.AppendInt(encoded, message.Timestamp().UnixMilli(), 10)
				return append(encoded, '}'), nil
			}
		}
		content, err := encodeTextBlocks(message.Content())
		if err != nil {
			return nil, err
		}
		encoded := append([]byte(nil), `{"role":"user","content":`...)
		encoded = appendJSONArray(encoded, content)
		encoded = append(encoded, `,"timestamp":`...)
		encoded = strconv.AppendInt(encoded, message.Timestamp().UnixMilli(), 10)
		return append(encoded, '}'), nil
	case llm.UserContentMessage:
		content, err := encodeUserContentBlocks(message.Content())
		if err != nil {
			return nil, err
		}
		encoded := append([]byte(nil), `{"role":"user","content":`...)
		encoded = appendJSONArray(encoded, content)
		encoded = append(encoded, `,"timestamp":`...)
		encoded = strconv.AppendInt(encoded, message.Timestamp().UnixMilli(), 10)
		return append(encoded, '}'), nil
	case llm.AssistantTextMessage:
		identity := assistantProvenanceFromMessage(message)
		response, ok := message.ResponseMetadata()
		var responsePointer *llm.AssistantResponseMetadata
		if ok {
			responsePointer = &response
		}
		return encodeAssistant(message.Blocks(), message.FinishReason(), message.Usage(), "", message.Timestamp().UnixMilli(), identity, responsePointer, message.Diagnostics())
	case llm.AssistantToolUseMessage:
		identity := assistantProvenanceFromMessage(message)
		response, ok := message.ResponseMetadata()
		if !ok {
			response = llm.AssistantResponseMetadata{}
		}
		var responsePointer *llm.AssistantResponseMetadata
		if ok {
			responsePointer = &response
		}
		return encodeAssistant(message.Blocks(), message.FinishReason(), message.Usage(), "", message.Timestamp().UnixMilli(), identity, responsePointer, message.Diagnostics())
	case llm.AssistantRichMessage:
		identity := assistantProvenanceFromMessage(message)
		response, ok := message.ResponseMetadata()
		if !ok {
			response = llm.AssistantResponseMetadata{}
		}
		var responsePointer *llm.AssistantResponseMetadata
		if ok {
			responsePointer = &response
		}
		return encodeAssistant(message.Blocks(), message.FinishReason(), message.Usage(), "", message.Timestamp().UnixMilli(), identity, responsePointer, message.Diagnostics())
	case llm.AssistantFailureMessage:
		identity := assistantProvenanceFromMessage(message)
		response, ok := message.ResponseMetadata()
		var responsePointer *llm.AssistantResponseMetadata
		if ok {
			responsePointer = &response
		}
		return encodeAssistant(message.Blocks(), message.FinishReason(), message.Usage(), message.ErrorMessage(), message.Timestamp().UnixMilli(), identity, responsePointer, message.Diagnostics())
	case llm.ToolResultMessage:
		content, err := encodeTextBlocks(message.Content())
		if err != nil {
			return nil, err
		}
		encoded := append([]byte(nil), `{"role":"toolResult","toolCallId":`...)
		encoded, err = appendJSONValue(encoded, message.ToolCallID())
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"toolName":`...)
		encoded, err = appendJSONValue(encoded, message.ToolName())
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"content":`...)
		encoded = appendJSONArray(encoded, content)
		encoded = append(encoded, `,"isError":`...)
		encoded = strconv.AppendBool(encoded, message.IsError())
		encoded = append(encoded, `,"timestamp":`...)
		encoded = strconv.AppendInt(encoded, message.Timestamp().UnixMilli(), 10)
		if details := message.Details(); len(details) != 0 {
			encoded = append(encoded, `,"details":`...)
			encoded = append(encoded, details...)
		}
		encoded, err = appendToolResultMetadata(encoded, message.Usage, message.AddedToolNames, message.HasAddedToolNames())
		if err != nil {
			return nil, err
		}
		return append(encoded, '}'), nil
	case llm.ToolResultContentMessage:
		content, err := encodeToolResultContentBlocks(message.Content())
		if err != nil {
			return nil, err
		}
		encoded := append([]byte(nil), `{"role":"toolResult","toolCallId":`...)
		encoded, err = appendJSONValue(encoded, message.ToolCallID())
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"toolName":`...)
		encoded, err = appendJSONValue(encoded, message.ToolName())
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"content":`...)
		encoded = appendJSONArray(encoded, content)
		encoded = append(encoded, `,"isError":`...)
		encoded = strconv.AppendBool(encoded, message.IsError())
		encoded = append(encoded, `,"timestamp":`...)
		encoded = strconv.AppendInt(encoded, message.Timestamp().UnixMilli(), 10)
		if details := message.Details(); len(details) != 0 {
			encoded = append(encoded, `,"details":`...)
			encoded = append(encoded, details...)
		}
		encoded, err = appendToolResultMetadata(encoded, message.Usage, message.AddedToolNames, message.HasAddedToolNames())
		if err != nil {
			return nil, err
		}
		return append(encoded, '}'), nil
	default:
		return nil, fmt.Errorf("invalid conversation message %T", message)
	}
}

func encodeAgentMessage(message agentmsg.Message) (json.RawMessage, error) {
	switch value := message.(type) {
	case agentmsg.BashExecution:
		object := map[string]any{"role": "bashExecution", "command": value.Command, "output": value.Output, "cancelled": value.Cancelled, "truncated": value.Truncated, "timestamp": value.Timestamp().UnixMilli()}
		if value.ExitCode != nil {
			object["exitCode"] = *value.ExitCode
		}
		if value.FullOutputPath != "" {
			object["fullOutputPath"] = value.FullOutputPath
		}
		if value.ExcludeFromContext {
			object["excludeFromContext"] = true
		}
		return json.Marshal(object)
	case agentmsg.Custom:
		object := map[string]any{"role": "custom", "customType": value.CustomType(), "display": value.Display(), "timestamp": value.Timestamp().UnixMilli()}
		if text, ok := value.StringContent(); ok {
			object["content"] = text
		} else {
			content, err := encodeUserContentBlocks(value.Content())
			if err != nil {
				return nil, err
			}
			object["content"] = content
		}
		if details := value.Details(); len(details) != 0 {
			object["details"] = json.RawMessage(details)
		}
		return json.Marshal(object)
	case agentmsg.OpaqueMessage:
		if data := value.Data(); len(data) != 0 && json.Valid(data) {
			return append(json.RawMessage(nil), data...), nil
		}
		return nil, fmt.Errorf("opaque agent message has no durable JSON")
	default:
		return nil, fmt.Errorf("unsupported durable agent message %T", message)
	}
}

func appendToolResultMetadata(encoded []byte, usageFn func() (llm.Usage, bool), namesFn func() []string, hasNames bool) ([]byte, error) {
	if usage, ok := usageFn(); ok {
		usageJSON, err := encodePortableUsage(usage)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"usage":`...)
		encoded = append(encoded, usageJSON...)
	}
	if names := namesFn(); hasNames {
		namesJSON, err := json.Marshal(names)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"addedToolNames":`...)
		encoded = append(encoded, namesJSON...)
	}
	return encoded, nil
}

func encodePortableUsage(usage llm.Usage) (json.RawMessage, error) {
	encoded := append([]byte(nil), `{"input":`...)
	encoded = strconv.AppendUint(encoded, usage.Input(), 10)
	encoded = append(encoded, `,"output":`...)
	encoded = strconv.AppendUint(encoded, usage.Output(), 10)
	encoded = append(encoded, `,"cacheRead":`...)
	encoded = strconv.AppendUint(encoded, usage.CacheRead(), 10)
	encoded = append(encoded, `,"cacheWrite":`...)
	encoded = strconv.AppendUint(encoded, usage.CacheWrite(), 10)
	if reasoning, ok := usage.Reasoning(); ok {
		encoded = append(encoded, `,"reasoning":`...)
		encoded = strconv.AppendUint(encoded, reasoning, 10)
	}
	if cacheWrite1h, ok := usage.CacheWrite1h(); ok {
		encoded = append(encoded, `,"cacheWrite1h":`...)
		encoded = strconv.AppendUint(encoded, cacheWrite1h, 10)
	}
	if generationMs, ok := usage.GenerationMs(); ok {
		encoded = append(encoded, `,"generationMs":`...)
		encoded = strconv.AppendUint(encoded, generationMs, 10)
	}
	encoded = append(encoded, `,"totalTokens":`...)
	encoded = strconv.AppendUint(encoded, usage.TotalTokens(), 10)
	cost := usage.Cost()
	costJSON, err := json.Marshal(struct {
		Input      float64 `json:"input"`
		Output     float64 `json:"output"`
		CacheRead  float64 `json:"cacheRead"`
		CacheWrite float64 `json:"cacheWrite"`
		Total      float64 `json:"total"`
	}{cost.Input, cost.Output, cost.CacheRead, cost.CacheWrite, cost.Total})
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"cost":`...)
	encoded = append(encoded, costJSON...)
	return append(encoded, '}'), nil
}

type llmAssistantProvenanceCarrier interface {
	AssistantProvenance() llm.AssistantProvenance
	Usage() llm.Usage
}

func assistantProvenanceFromMessage(message llmAssistantProvenanceCarrier) AssistantProvenance {
	provenance := message.AssistantProvenance()
	return AssistantProvenance{
		Provider: provenance.Provider,
		API:      provenance.API,
		Model:    provenance.Model,
		Cost:     UsageCostFromLLM(message.Usage().Cost()),
	}
}

func encodeAssistant(
	blocks []llm.AssistantBlock,
	finish llm.FinishReason,
	usage llm.Usage,
	errorMessage string,
	timestamp int64,
	identity AssistantProvenance, response *llm.AssistantResponseMetadata, diagnostics []llm.AssistantDiagnostic,
) (json.RawMessage, error) {
	if err := validateAssistantProvenance(identity); err != nil {
		return nil, err
	}
	content := make([]json.RawMessage, 0, len(blocks))
	for _, block := range blocks {
		switch block := block.(type) {
		case llm.TextBlock:
			wire := textBlockWire{Type: "text", Text: block.Text()}
			if signature, ok := block.TextSignature(); ok {
				wire.TextSignature = signature
			}
			raw, err := json.Marshal(wire)
			if err != nil {
				return nil, err
			}
			content = append(content, raw)
		case llm.ToolCallBlock:
			raw, err := encodeToolCallBlock(block)
			if err != nil {
				return nil, err
			}
			content = append(content, raw)
		case llm.ThinkingBlock:
			wire := thinkingBlockWire{Type: "thinking", Thinking: block.Thinking(), Redacted: block.Redacted()}
			wire.ThinkingSignature, _ = block.ThinkingSignature()
			raw, err := json.Marshal(wire)
			if err != nil {
				return nil, err
			}
			content = append(content, raw)
		default:
			return nil, fmt.Errorf("unsupported assistant block %T", block)
		}
	}
	usageJSON, err := json.Marshal(encodeUsage(usage, identity.Cost))
	if err != nil {
		return nil, err
	}
	encoded := append([]byte(nil), `{"role":"assistant","content":`...)
	encoded = appendJSONArray(encoded, content)
	for _, field := range []struct {
		name  string
		value string
	}{
		{name: "api", value: identity.API},
		{name: "provider", value: identity.Provider},
		{name: "model", value: identity.Model},
	} {
		encoded = append(encoded, ',')
		encoded, err = appendJSONValue(encoded, field.name)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, ':')
		encoded, err = appendJSONValue(encoded, field.value)
		if err != nil {
			return nil, err
		}
	}
	encoded = append(encoded, `,"usage":`...)
	encoded = append(encoded, usageJSON...)
	encoded = append(encoded, `,"stopReason":`...)
	encoded, err = appendJSONValue(encoded, finish.String())
	if err != nil {
		return nil, err
	}
	if errorMessage != "" {
		encoded = append(encoded, `,"errorMessage":`...)
		encoded, err = appendJSONValue(encoded, errorMessage)
		if err != nil {
			return nil, err
		}
	}
	if response != nil && (response.ResponseID != "" || response.ResponseModel != "" || response.RawStopReason != "") {
		if response.ResponseID != "" {
			encoded = append(encoded, `,"responseId":`...)
			encoded, err = appendJSONValue(encoded, response.ResponseID)
			if err != nil {
				return nil, err
			}
		}
		if response.ResponseModel != "" {
			encoded = append(encoded, `,"responseModel":`...)
			encoded, err = appendJSONValue(encoded, response.ResponseModel)
			if err != nil {
				return nil, err
			}
		}
		if response.RawStopReason != "" {
			encoded = append(encoded, `,"rawStopReason":`...)
			encoded, err = appendJSONValue(encoded, response.RawStopReason)
			if err != nil {
				return nil, err
			}
		}
	}
	if diagnostics != nil {
		diagnosticsJSON, err := encodeAssistantDiagnostics(diagnostics)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"diagnostics":`...)
		encoded = append(encoded, diagnosticsJSON...)
	}
	encoded = append(encoded, `,"timestamp":`...)
	encoded = strconv.AppendInt(encoded, timestamp, 10)
	return append(encoded, '}'), nil
}

func encodeAssistantDiagnostics(values []llm.AssistantDiagnostic) (json.RawMessage, error) {
	result := make([]map[string]any, 0, len(values))
	for _, diagnostic := range values {
		object := map[string]any{
			"type": diagnostic.Type(), "timestamp": diagnostic.Timestamp().UnixMilli(),
		}
		if info, ok := diagnostic.ErrorInfo(); ok {
			errorObject := map[string]any{"message": info.Message}
			if info.Name != "" {
				errorObject["name"] = info.Name
			}
			if info.Stack != "" {
				errorObject["stack"] = info.Stack
			}
			if len(info.Code) != 0 {
				errorObject["code"] = json.RawMessage(info.Code)
			}
			object["error"] = errorObject
		}
		if details := diagnostic.Details(); len(details) != 0 {
			object["details"] = json.RawMessage(details)
		}
		result = append(result, object)
	}
	return json.Marshal(result)
}

func encodeTextBlocks(blocks []llm.TextBlock) ([]json.RawMessage, error) {
	content := make([]json.RawMessage, 0, len(blocks))
	for _, block := range blocks {
		wire := textBlockWire{Type: "text", Text: block.Text()}
		if signature, ok := block.TextSignature(); ok {
			wire.TextSignature = signature
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			return nil, err
		}
		content = append(content, raw)
	}
	return content, nil
}
func encodeUserContentBlocks(blocks []llm.UserContentBlock) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(blocks))
	for _, block := range blocks {
		switch block := block.(type) {
		case llm.TextBlock:
			raw, err := json.Marshal(textBlockWire{Type: "text", Text: block.Text()})
			if err != nil {
				return nil, err
			}
			out = append(out, raw)
		case llm.ImageBlock:
			raw, err := encodeImageBlock(block)
			if err != nil {
				return nil, err
			}
			out = append(out, raw)
		default:
			return nil, fmt.Errorf("unsupported user block %T", block)
		}
	}
	return out, nil
}
func encodeToolResultContentBlocks(blocks []llm.ToolResultContentBlock) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(blocks))
	for _, block := range blocks {
		switch block := block.(type) {
		case llm.TextBlock:
			raw, err := json.Marshal(textBlockWire{Type: "text", Text: block.Text()})
			if err != nil {
				return nil, err
			}
			out = append(out, raw)
		case llm.ImageBlock:
			raw, err := encodeImageBlock(block)
			if err != nil {
				return nil, err
			}
			out = append(out, raw)
		default:
			return nil, fmt.Errorf("unsupported tool result block %T", block)
		}
	}
	return out, nil
}
func encodeImageBlock(block llm.ImageBlock) (json.RawMessage, error) {
	wire := imageBlockWire{Type: "image", MimeType: block.MediaType()}
	if block.Source() == llm.ImageSourceData {
		wire.Data = base64.StdEncoding.EncodeToString(block.Data())
	} else {
		wire.URL = block.URL()
	}
	return json.Marshal(wire)
}
func encodeToolCallBlock(block llm.ToolCallBlock) (json.RawMessage, error) {
	arguments := block.ArgumentsJSON()
	if !json.Valid(arguments) {
		return nil, fmt.Errorf("invalid tool arguments JSON")
	}
	compactArguments, err := compactJSON(arguments)
	if err != nil {
		return nil, fmt.Errorf("compact tool arguments JSON: %w", err)
	}
	encoded := append([]byte(nil), `{"type":"toolCall","id":`...)
	encoded, err = appendJSONValue(encoded, block.ID())
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"name":`...)
	encoded, err = appendJSONValue(encoded, block.Name())
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"arguments":`...)
	encoded = append(encoded, compactArguments...)
	if signature, ok := block.ThoughtSignature(); ok {
		encoded = append(encoded, `,"thoughtSignature":`...)
		encoded, err = appendJSONValue(encoded, signature)
		if err != nil {
			return nil, err
		}
	}
	return append(encoded, '}'), nil
}

func encodeMessageEntry(
	id string,
	parentID string,
	hasParent bool,
	timestamp time.Time,
	message json.RawMessage,
) (json.RawMessage, error) {
	if !json.Valid(message) {
		return nil, fmt.Errorf("invalid encoded message JSON")
	}
	encoded := append([]byte(nil), `{"type":"message","id":`...)
	var err error
	encoded, err = appendJSONValue(encoded, id)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"parentId":`...)
	if hasParent {
		encoded, err = appendJSONValue(encoded, parentID)
		if err != nil {
			return nil, err
		}
	} else {
		encoded = append(encoded, "null"...)
	}
	encoded = append(encoded, `,"timestamp":`...)
	encoded, err = appendJSONValue(encoded, formatISOTime(timestamp))
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"message":`...)
	encoded = append(encoded, message...)
	return append(encoded, '}'), nil
}

func encodeCompactionEntry(
	id string,
	parentID string,
	timestamp time.Time,
	payload CompactionPayload,
) (json.RawMessage, error) {
	record := payload.Record
	if err := validateOpaqueID(id, "entry id"); err != nil {
		return nil, err
	}
	if err := validateOpaqueID(parentID, "compaction parent id"); err != nil {
		return nil, err
	}
	if err := validateOpaqueID(record.FirstKeptEntryID, "compaction first kept entry id"); err != nil {
		return nil, err
	}
	if !utf8.ValidString(record.Summary) || strings.TrimSpace(record.Summary) == "" {
		return nil, fmt.Errorf("compaction summary must be non-empty valid UTF-8")
	}
	encoded := append([]byte(nil), `{"type":"compaction","id":`...)
	var err error
	encoded, err = appendJSONValue(encoded, id)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"parentId":`...)
	encoded, err = appendJSONValue(encoded, parentID)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"timestamp":`...)
	encoded, err = appendJSONValue(encoded, formatISOTime(timestamp))
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"summary":`...)
	encoded, err = appendJSONValue(encoded, record.Summary)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"firstKeptEntryId":`...)
	encoded, err = appendJSONValue(encoded, record.FirstKeptEntryID)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"tokensBefore":`...)
	encoded = strconv.AppendUint(encoded, record.TokensBefore, 10)
	if record.Usage != nil {
		usage, err := encodeCompactionUsage(*record.Usage)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, `,"usage":`...)
		encoded = append(encoded, usage...)
	}
	if len(payload.Details) != 0 {
		if !json.Valid(payload.Details) {
			return nil, fmt.Errorf("compaction details must be valid JSON")
		}
		encoded = append(encoded, `,"details":`...)
		encoded = append(encoded, payload.Details...)
	}
	if payload.HasFromHook {
		encoded = append(encoded, `,"fromHook":`...)
		encoded = strconv.AppendBool(encoded, payload.FromHook)
	}
	return append(encoded, '}'), nil
}

func encodeCompactionUsage(value CompactionUsage) (json.RawMessage, error) {
	if err := validateUsageCost(value.Cost); err != nil {
		return nil, err
	}
	usage := value.Usage
	encoded := append([]byte(nil), `{"input":`...)
	encoded = strconv.AppendUint(encoded, usage.Input(), 10)
	encoded = append(encoded, `,"output":`...)
	encoded = strconv.AppendUint(encoded, usage.Output(), 10)
	encoded = append(encoded, `,"cacheRead":`...)
	encoded = strconv.AppendUint(encoded, usage.CacheRead(), 10)
	encoded = append(encoded, `,"cacheWrite":`...)
	encoded = strconv.AppendUint(encoded, usage.CacheWrite(), 10)
	if reasoning, ok := usage.Reasoning(); ok {
		encoded = append(encoded, `,"reasoning":`...)
		encoded = strconv.AppendUint(encoded, reasoning, 10)
	}
	if cacheWrite1h, ok := usage.CacheWrite1h(); ok {
		encoded = append(encoded, `,"cacheWrite1h":`...)
		encoded = strconv.AppendUint(encoded, cacheWrite1h, 10)
	}
	if generationMs, ok := usage.GenerationMs(); ok {
		encoded = append(encoded, `,"generationMs":`...)
		encoded = strconv.AppendUint(encoded, generationMs, 10)
	}
	encoded = append(encoded, `,"totalTokens":`...)
	encoded = strconv.AppendUint(encoded, usage.TotalTokens(), 10)
	cost, err := json.Marshal(value.Cost)
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, `,"cost":`...)
	encoded = append(encoded, cost...)
	return append(encoded, '}'), nil
}

// encodePayloadEntry is the durable half of the v3 non-message entry union.
// Standard LLM messages continue through encodeMessage, which derives complete
// assistant provenance and usage directly from the immutable message value.
func encodePayloadEntry(id, parentID string, hasParent bool, timestamp time.Time, payload EntryPayload) (json.RawMessage, error) {
	base := map[string]any{"id": id, "parentId": any(nil), "timestamp": formatISOTime(timestamp)}
	if hasParent {
		base["parentId"] = parentID
	}
	switch value := payload.(type) {
	case ThinkingLevelChangePayload:
		base["type"] = "thinking_level_change"
		base["thinkingLevel"] = value.ThinkingLevel
	case ModelChangePayload:
		base["type"] = "model_change"
		base["provider"] = value.Provider
		if strings.TrimSpace(value.Provider) == "" || strings.TrimSpace(value.ModelID) == "" {
			return nil, fmt.Errorf("invalid model change")
		}
		base["modelId"] = value.ModelID
	case BranchSummaryPayload:
		base["type"] = "branch_summary"
		base["fromId"] = value.FromID
		base["summary"] = value.Summary
		if len(value.Details) != 0 {
			base["details"] = json.RawMessage(value.Details)
		}
		if value.Usage != nil {
			usage, err := encodeCompactionUsage(*value.Usage)
			if err != nil {
				return nil, err
			}
			base["usage"] = usage
		}
		if value.HasFromHook {
			base["fromHook"] = value.FromHook
		}
	case CustomPayload:
		base["type"] = "custom"
		base["customType"] = value.CustomType
		if len(value.Data) != 0 {
			base["data"] = json.RawMessage(value.Data)
		}
	case CustomMessagePayload:
		base["type"] = "custom_message"
		base["customType"] = value.Message.CustomType()
		base["display"] = value.Message.Display()
		if details := value.Message.Details(); len(details) != 0 {
			base["details"] = json.RawMessage(details)
		}
		if text, ok := value.Message.StringContent(); ok {
			base["content"] = text
		} else {
			content, err := encodeUserContentBlocks(value.Message.Content())
			if err != nil {
				return nil, err
			}
			base["content"] = content
		}
	case LabelPayload:
		base["type"] = "label"
		base["targetId"] = value.TargetID
		if value.Label != nil {
			base["label"] = *value.Label
		}
	case SessionInfoPayload:
		base["type"] = "session_info"
		if value.Name != nil {
			base["name"] = *value.Name
		}
	case CompactionPayload:
		base["type"] = "compaction"
		base["summary"] = value.Record.Summary
		base["firstKeptEntryId"] = value.Record.FirstKeptEntryID
		base["tokensBefore"] = value.Record.TokensBefore
		if len(value.Details) != 0 {
			base["details"] = json.RawMessage(value.Details)
		}
		if value.Record.Usage != nil {
			usage, err := encodeCompactionUsage(*value.Record.Usage)
			if err != nil {
				return nil, err
			}
			base["usage"] = usage
		}
		if value.HasFromHook {
			base["fromHook"] = value.FromHook
		}
	default:
		return nil, fmt.Errorf("unsupported session payload %T", payload)
	}
	return json.Marshal(base)
}

func appendJSONArray(destination []byte, values []json.RawMessage) []byte {
	destination = append(destination, '[')
	for index, value := range values {
		if index > 0 {
			destination = append(destination, ',')
		}
		destination = append(destination, value...)
	}
	return append(destination, ']')
}

func appendJSONValue(destination []byte, value any) ([]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return append(destination, encoded...), nil
}

func compactJSON(value []byte) ([]byte, error) {
	var compact bytes.Buffer
	compact.Grow(len(value))
	if err := json.Compact(&compact, value); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

func validateAssistantProvenance(identity AssistantProvenance) error {
	for _, field := range []struct {
		name  string
		value string
	}{{"api", identity.API}, {"provider", identity.Provider}, {"model", identity.Model}} {
		if !utf8.ValidString(field.value) || strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%w: assistant %s must be non-empty valid UTF-8", ErrInvalidEntry, field.name)
		}
	}
	return validateUsageCost(identity.Cost)
}

func encodeUsage(usage llm.Usage, cost UsageCost) usageWire {
	wire := usageWire{
		Input:       usage.Input(),
		Output:      usage.Output(),
		CacheRead:   usage.CacheRead(),
		CacheWrite:  usage.CacheWrite(),
		TotalTokens: usage.TotalTokens(),
		Cost:        cost,
	}
	if value, ok := usage.Reasoning(); ok {
		wire.Reasoning = &value
	}
	if value, ok := usage.CacheWrite1h(); ok {
		wire.CacheWrite1h = &value
	}
	if value, ok := usage.GenerationMs(); ok {
		wire.GenerationMs = &value
	}
	return wire
}

func validateUsageCost(cost UsageCost) error {
	for _, field := range []struct {
		name  string
		value json.Number
	}{
		{"input", cost.Input},
		{"output", cost.Output},
		{"cacheRead", cost.CacheRead},
		{"cacheWrite", cost.CacheWrite},
		{"total", cost.Total},
	} {
		text := field.value.String()
		value, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsInf(value, 0) || math.IsNaN(value) || value < 0 {
			return fmt.Errorf("%w: assistant usage cost %s is not a finite non-negative JSON number", ErrInvalidEntry, field.name)
		}
		if _, err := json.Marshal(field.value); err != nil {
			return fmt.Errorf("%w: assistant usage cost %s: %v", ErrInvalidEntry, field.name, err)
		}
	}
	return nil
}

type textBlockWire struct {
	Type          string `json:"type"`
	Text          string `json:"text"`
	TextSignature string `json:"textSignature,omitempty"`
}
type thinkingBlockWire struct {
	Type              string `json:"type"`
	Thinking          string `json:"thinking"`
	ThinkingSignature string `json:"thinkingSignature,omitempty"`
	Redacted          bool   `json:"redacted,omitempty"`
}
type imageBlockWire struct {
	Type     string `json:"type"`
	Data     string `json:"data,omitempty"`
	URL      string `json:"url,omitempty"`
	MimeType string `json:"mimeType"`
}

type usageWire struct {
	Input        uint64    `json:"input"`
	Output       uint64    `json:"output"`
	CacheRead    uint64    `json:"cacheRead"`
	CacheWrite   uint64    `json:"cacheWrite"`
	Reasoning    *uint64   `json:"reasoning,omitempty"`
	CacheWrite1h *uint64   `json:"cacheWrite1h,omitempty"`
	GenerationMs *uint64   `json:"generationMs,omitempty"`
	TotalTokens  uint64    `json:"totalTokens"`
	Cost         UsageCost `json:"cost"`
}
