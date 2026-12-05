package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var agyConversationID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

func antigravitySession(p Program, id string) LocalSession {
	if !agyConversationID.MatchString(id) {
		return LocalSession{}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return LocalSession{}
	}
	gemini, app := ".gemini", "antigravity-cli"
	for i := 0; i < len(p.Args); i++ {
		key, value, ok := strings.Cut(p.Args[i], "=")
		var target *string
		switch key {
		case "--gemini-dir", "--gemini_dir":
			target = &gemini
		case "--app-data-dir", "--app_data_dir":
			target = &app
		default:
			continue
		}
		if !ok && i+1 < len(p.Args) {
			i++
			value = p.Args[i]
		}
		if value == "" {
			return LocalSession{}
		}
		*target = value
	}
	if !filepath.IsAbs(gemini) {
		gemini = filepath.Join(home, gemini)
	}
	if !filepath.IsAbs(app) {
		app = filepath.Join(gemini, app)
	}
	root := filepath.Join(app, "brain", id)
	db := agyDB{id: id, path: filepath.Join(app, "conversations", id+".db")}
	return LocalSession{Measure: db.measure, SearchOutput: func(ctx context.Context, ref SearchRef) string {
		if text, ok := db.search(ctx, ref); ok {
			return text
		}
		// A transcript without a call ID can only resolve a unique search.
		if ref.Ambiguous || ref.Turn.InputHash == "" || ctx.Err() != nil {
			return ""
		}
		dir, err := os.OpenRoot(root)
		if err != nil {
			return ""
		}
		defer dir.Close()
		name := filepath.Join(".system_generated", "logs", "transcript_full.jsonl")
		info, err := dir.Stat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 32<<20 {
			return ""
		}
		f, err := dir.Open(name)
		if err != nil {
			return ""
		}
		defer f.Close()
		return agySearchOutput(ctx, io.LimitReader(f, info.Size()), ref)
	}}
}

type agyStep struct {
	Index                         *int `json:"step_index"`
	Type, Source, Status, Content string
	Created                       time.Time `json:"created_at"`
	Calls                         []struct {
		Name string
		Args json.RawMessage
	} `json:"tool_calls"`
}

// The plain-text transcript has no toolCallId. Require a unique user turn,
// a single search with this exact query, an adjacent named search summary
// and a consistent time window. Never treat an arbitrary GENERIC step as output.
func agySearchOutput(ctx context.Context, r io.Reader, ref SearchRef) string {
	if ref.Query == "" {
		return ""
	}
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 8192), 4<<20)
	matches, calls, next := 0, 0, 0
	var active, expect bool
	var previous time.Time
	var summary string
	for scan.Scan() {
		if ctx.Err() != nil {
			return ""
		}
		var step agyStep
		if json.Unmarshal(scan.Bytes(), &step) != nil || step.Index == nil || *step.Index != next {
			return ""
		}
		next++
		if step.Type == "USER_INPUT" {
			text, ok := strings.CutPrefix(step.Content, "<USER_REQUEST>\n")
			user, _, closed := strings.Cut(text, "\n</USER_REQUEST>")
			active = ok && closed && step.Source == "USER_EXPLICIT" && step.Status == "DONE" && ref.Turn.matches(user, step.Created, time.Second)
			if active {
				matches++
				previous = step.Created
			}
			expect = false
			continue
		}
		if !active {
			continue
		}
		if step.Created.Before(previous) || step.Created.After(ref.Turn.Ended) {
			return ""
		}
		previous = step.Created
		if expect {
			if step.Type != "GENERIC" || step.Source != "MODEL" || step.Status != "DONE" {
				return ""
			}
			summary = agySummary(step.Content, ref.Query)
			expect = false
		}
		if step.Type != "PLANNER_RESPONSE" {
			continue
		}
		for _, call := range step.Calls {
			if call.Name != "search_web" {
				continue
			}
			var args struct{ Query string }
			if json.Unmarshal(call.Args, &args) != nil || args.Query == "" {
				return ""
			}
			if args.Query != ref.Query {
				continue
			}
			if len(step.Calls) != 1 || step.Source != "MODEL" || step.Status != "DONE" {
				return ""
			}
			calls++
			expect = true
		}
	}
	if scan.Err() != nil || matches != 1 || calls != 1 || expect {
		return ""
	}
	return summary
}

func agySummary(s, query string) string {
	for strings.HasPrefix(s, "Created At: ") || strings.HasPrefix(s, "Completed At: ") {
		_, s, _ = strings.Cut(s, "\n")
	}
	text, ok := strings.CutPrefix(s, `The search for "`+query+`" returned the following summary:`)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}
