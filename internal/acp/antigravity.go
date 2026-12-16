package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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
	return LocalSession{
		LatestRequest: db.latestRequest,
		ContextWindow: db.contextWindow,
		Compactions: func(ctx context.Context) []CompactionRecord {
			if ctx.Err() != nil {
				return nil
			}
			dbRecords, dbOK := db.compactions(ctx)
			if dbOK && !agyNeedsTranscriptEnrichment(dbRecords) {
				return dbRecords
			}
			trRecords := agyTranscriptCompactions(ctx, root)
			if !dbOK {
				return trRecords
			}
			return mergeAGYCompactions(dbRecords, trRecords)
		},
		SearchOutput: func(ctx context.Context, ref SearchRef) string {
			if text, ok := db.search(ctx, ref); ok {
				return text
			}
			// A transcript without a call ID can only resolve a unique search.
			if ref.Ambiguous || ref.Turn.InputHash == "" || ctx.Err() != nil {
				return ""
			}
			var output string
			readAGYTranscript(root, "transcript_full.jsonl", 32<<20, func(r io.Reader) bool {
				output = agySearchOutput(ctx, r, ref)
				return true
			})
			return output
		},
	}
}

// readAGYTranscript opens a single log file under brain/<id>/.system_generated/logs
// via os.OpenRoot so all local JSONL fallbacks share identical path confinement
// and regular-file size checks.
func readAGYTranscript(root, base string, maxBytes int64, fn func(io.Reader) bool) bool {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer dir.Close()
	name := filepath.Join(".system_generated", "logs", base)
	info, err := dir.Stat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBytes {
		return false
	}
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	return fn(io.LimitReader(f, info.Size()))
}

type agyStep struct {
	Index                         *int `json:"step_index"`
	Type, Source, Status, Content string
	Created                       time.Time `json:"created_at"`
	InputTokens                   uint64    `json:"input_tokens"`
	CacheReadTokens               uint64    `json:"cache_read_tokens"`
	Calls                         []struct {
		Name string
		Args json.RawMessage
	} `json:"tool_calls"`
}

// agyCompactionCollector tracks USER_INPUT/CHECKPOINT ordering shared by both
// the SQLite protobuf reader and the JSONL transcript fallback.
type agyCompactionCollector struct {
	records      []CompactionRecord
	pendingNext  []int
	lastUserStep int
	lastUserText string
}

func newAGYCompactionCollector() agyCompactionCollector {
	return agyCompactionCollector{lastUserStep: -1}
}

func (c *agyCompactionCollector) addUser(idx int, text string) {
	hash := HashNormalizedUserText(text)
	for _, ri := range c.pendingNext {
		c.records[ri].NextUserStep = idx
		c.records[ri].NextUserHash = hash
	}
	c.pendingNext = c.pendingNext[:0]
	c.lastUserStep = idx
	c.lastUserText = text
}

func (c *agyCompactionCollector) addCheckpoint(idx int, created, completed time.Time, tokensBefore uint64, rawSummary string) {
	manual := c.lastUserStep >= 0 && c.lastUserStep == idx-1 && isAGYCompactText(c.lastUserText)
	c.records = append(c.records, CompactionRecord{
		ID:             fmt.Sprintf("step-%d", idx),
		StepIndex:      idx,
		CreatedAt:      created,
		CompletedAt:    completed,
		TokensBefore:   tokensBefore,
		Summary:        extractAGYCheckpointSummary(rawSummary),
		Manual:         manual,
		AnchorUserStep: c.lastUserStep,
		AnchorUserHash: HashNormalizedUserText(c.lastUserText),
		NextUserStep:   -1,
	})
	c.pendingNext = append(c.pendingNext, len(c.records)-1)
}

func isAGYCompactText(text string) bool {
	fields := strings.Fields(text)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/compact")
}

func extractAGYCheckpointSummary(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if start := strings.Index(raw, "<summary>"); start >= 0 {
		rest := raw[start+len("<summary>"):]
		if end := strings.LastIndex(rest, "</summary>"); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
		return strings.TrimSpace(rest)
	}
	return raw
}

func agyNeedsTranscriptEnrichment(records []CompactionRecord) bool {
	for _, r := range records {
		if r.Summary == "" {
			return true
		}
		if r.AnchorUserStep >= 0 && r.AnchorUserHash == "" {
			return true
		}
		if r.NextUserStep >= 0 && r.NextUserHash == "" {
			return true
		}
	}
	return false
}

func agyTranscriptCompactions(ctx context.Context, root string) []CompactionRecord {
	if ctx.Err() != nil {
		return nil
	}
	var records []CompactionRecord
	for _, base := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
		if readAGYTranscript(root, base, 256<<20, func(r io.Reader) bool {
			records = parseAGYTranscriptCompactions(ctx, r)
			return len(records) > 0
		}) {
			return records
		}
	}
	return nil
}

var (
	agyUserInputMarker  = []byte(`"USER_INPUT"`)
	agyCheckpointMarker = []byte(`"CHECKPOINT"`)
)

func parseAGYTranscriptCompactions(ctx context.Context, r io.Reader) []CompactionRecord {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	collector := newAGYCompactionCollector()
	lastIdx := -1
	for scan.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		line := scan.Bytes()
		if !bytes.Contains(line, agyUserInputMarker) && !bytes.Contains(line, agyCheckpointMarker) {
			continue
		}
		var step agyStep
		if json.Unmarshal(line, &step) != nil || step.Index == nil || *step.Index < 0 || *step.Index <= lastIdx {
			continue
		}
		lastIdx = *step.Index
		switch step.Type {
		case "USER_INPUT":
			if step.Source != "USER_EXPLICIT" || step.Status != "DONE" {
				continue
			}
			user, ok := extractAGYUserRequest(step.Content, false)
			if !ok {
				continue
			}
			collector.addUser(*step.Index, user)
		case "CHECKPOINT":
			if step.Status != "DONE" {
				continue
			}
			var tokensBefore uint64
			if step.InputTokens <= math.MaxUint64-step.CacheReadTokens {
				tokensBefore = step.InputTokens + step.CacheReadTokens
			}
			collector.addCheckpoint(*step.Index, step.Created, time.Time{}, tokensBefore, step.Content)
		}
	}
	if scan.Err() != nil {
		return nil
	}
	return collector.records
}

func extractAGYUserRequest(content string, strictPrefix bool) (string, bool) {
	if text, ok := strings.CutPrefix(content, "<USER_REQUEST>\n"); ok {
		if user, _, closed := strings.Cut(text, "\n</USER_REQUEST>"); closed {
			return user, true
		}
	}
	if strictPrefix {
		return "", false
	}
	if start := strings.Index(content, "<USER_REQUEST>"); start >= 0 {
		rest := content[start+len("<USER_REQUEST>"):]
		if end := strings.Index(rest, "</USER_REQUEST>"); end >= 0 {
			return strings.TrimPrefix(strings.TrimSuffix(rest[:end], "\n"), "\n"), true
		}
	}
	return "", false
}

func mergeAGYCompactions(dbRecords, transcriptRecords []CompactionRecord) []CompactionRecord {
	byStep := make(map[int]CompactionRecord, len(dbRecords)+len(transcriptRecords))
	for _, r := range dbRecords {
		byStep[r.StepIndex] = r
	}
	for _, tr := range transcriptRecords {
		existing, ok := byStep[tr.StepIndex]
		if !ok {
			byStep[tr.StepIndex] = tr
			continue
		}
		if existing.Summary == "" && tr.Summary != "" {
			existing.Summary = tr.Summary
		}
		if existing.TokensBefore == 0 && tr.TokensBefore > 0 {
			existing.TokensBefore = tr.TokensBefore
		}
		if existing.CreatedAt.IsZero() && !tr.CreatedAt.IsZero() {
			existing.CreatedAt = tr.CreatedAt
		}
		if existing.AnchorUserHash == "" && tr.AnchorUserHash != "" {
			existing.AnchorUserStep = tr.AnchorUserStep
			existing.AnchorUserHash = tr.AnchorUserHash
			if tr.Manual {
				existing.Manual = true
			}
		}
		if existing.NextUserHash == "" && tr.NextUserHash != "" {
			existing.NextUserStep = tr.NextUserStep
			existing.NextUserHash = tr.NextUserHash
		}
		byStep[tr.StepIndex] = existing
	}
	merged := make([]CompactionRecord, 0, len(byStep))
	for _, r := range byStep {
		merged = append(merged, r)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].StepIndex < merged[j].StepIndex })
	return merged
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
			user, ok := extractAGYUserRequest(step.Content, true)
			active = ok && step.Source == "USER_EXPLICIT" && step.Status == "DONE" && ref.Turn.matches(user, step.Created, time.Second)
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
