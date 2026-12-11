package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const openCodeConfigEnv = "OPENCODE_CONFIG_CONTENT"

// MergeOpenCodeInstructions returns an OPENCODE_CONFIG_CONTENT assignment that
// appends instructionPath without discarding other runtime configuration fields.
func MergeOpenCodeInstructions(baseEnv []string, instructionPath string) (string, error) {
	config := map[string]any{}
	raw := ""
	for _, entry := range baseEnv {
		key, value, ok := strings.Cut(entry, "=")
		if ok && envKeyEqual(key, openCodeConfigEnv) {
			raw = strings.TrimSpace(value)
		}
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			return "", fmt.Errorf("parse %s: %w", openCodeConfigEnv, err)
		}
		if config == nil {
			config = map[string]any{}
		}
	}
	var instructions []string
	if existing, ok := config["instructions"]; ok && existing != nil {
		items, ok := existing.([]any)
		if !ok {
			return "", fmt.Errorf("%s.instructions must be an array", openCodeConfigEnv)
		}
		for _, item := range items {
			text, ok := item.(string)
			if !ok {
				return "", fmt.Errorf("%s.instructions entries must be strings", openCodeConfigEnv)
			}
			instructions = append(instructions, text)
		}
	}
	if !slices.Contains(instructions, instructionPath) {
		instructions = append(instructions, instructionPath)
	}
	config["instructions"] = instructions
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	return openCodeConfigEnv + "=" + string(encoded), nil
}

var opencodeSessionID = regexp.MustCompile(`^ses_[a-zA-Z0-9]+$`)

// Use the configured CLI's public, read-only export. The export itself is
// never stored, sent to the client or used to replace session/load.
func opencodeSession(p Program, cwd, id string) LocalSession {
	if !opencodeSessionID.MatchString(id) {
		return LocalSession{}
	}
	return LocalSession{Measure: func(ctx context.Context, t TurnRef, output uint64) Measurement {
		buf, err := readDetails(ctx, cwd, p.Path, "session", "export", id)
		if err != nil {
			return Measurement{}
		}
		return opencodeMeasurement(buf, id, t, output)
	}}
}

type opencodeMessage struct {
	Type, Text string
	Model      struct{ ID, ProviderID string }
	Tokens     struct{ Output *uint64 }
	Time       struct{ Created, FirstToken, Streamed, Completed int64 }
}

// Each assistant step has its own streaming interval. Do not count first
// token latency, tools or gaps between calls. All steps must reconcile with
// the output count reported for that prompt.
func opencodeMeasurement(buf []byte, id string, t TurnRef, output uint64) Measurement {
	var data struct {
		Info struct {
			ID   string
			Cost *float64
		}
		Messages []opencodeMessage
	}
	if json.Unmarshal(buf, &data) != nil || data.Info.ID != id {
		return Measurement{}
	}
	index := -1
	for i, m := range data.Messages {
		if m.Type == "user" && t.matches(m.Text, time.UnixMilli(m.Time.Created), time.Millisecond) {
			if index >= 0 {
				return Measurement{}
			}
			index = i
		}
	}
	if index < 0 {
		return Measurement{}
	}
	var result Measurement
	steps := data.Messages[index+1:]
	for i, m := range steps {
		if m.Type == "user" {
			steps = steps[:i]
			break
		}
	}
	if index+1+len(steps) == len(data.Messages) && data.Info.Cost != nil && *data.Info.Cost >= 0 {
		result.SessionUSD = data.Info.Cost
	}
	prev := data.Messages[index].Time.Created
	var requests []RequestTiming
	var duration time.Duration
	remaining := output
	for _, m := range steps {
		if m.Type != "assistant" {
			continue
		}
		stamp := m.Time
		if stamp.Created < prev || stamp.FirstToken < stamp.Created || stamp.Streamed <= stamp.FirstToken ||
			stamp.Completed < stamp.Streamed || stamp.Completed > t.Ended.UnixMilli() ||
			m.Model.ProviderID+"/"+m.Model.ID != t.Model || m.Tokens.Output == nil || *m.Tokens.Output > remaining {
			return result
		}
		remaining -= *m.Tokens.Output
		elapsed := time.Duration(stamp.Streamed-stamp.FirstToken) * time.Millisecond
		requests = append(requests, RequestTiming{Output: *m.Tokens.Output, Generation: elapsed})
		duration += elapsed
		prev = stamp.Completed
	}
	if remaining == 0 && output > 0 && duration > 0 {
		result.Generation, result.Requests = duration, requests
	}
	return result
}
