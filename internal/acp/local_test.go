package acp

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testTurn() TurnRef {
	return TurnRef{InputHash: fmt.Sprintf("%x", sha256.Sum256([]byte("ask"))), Started: time.UnixMilli(1010), Ended: time.UnixMilli(4000), Model: "team/a"}
}

const transcript = `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"1970-01-01T00:00:01Z","content":"<USER_REQUEST>\nask\n</USER_REQUEST>\n<ADDITIONAL_METADATA>private</ADDITIONAL_METADATA>"}
{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"1970-01-01T00:00:02Z","tool_calls":[{"name":"search_web","args":{"query":"Go"}}]}
{"step_index":2,"type":"GENERIC","source":"MODEL","status":"DONE","created_at":"1970-01-01T00:00:03Z","content":"Created At: ...\nCompleted At: ...\nThe search for \"Go\" returned the following summary:\n[Source](https://go.dev/)"}
`

func TestSearchReadsOnlyTheBoundTranscript(t *testing.T) {
	id := "abcde123-bb49-4dc5-935a-293cfb712c58"
	base := t.TempDir()
	local := antigravitySession(Program{Args: []string{"acp", "--gemini-dir", base, "--app-data-dir=custom"}}, id)
	ref := SearchRef{Turn: testTurn(), Query: "Go"}
	if local.SearchOutput(t.Context(), ref) != "" {
		t.Fatal("missing transcript")
	}
	dir := filepath.Join(base, "custom", "brain", id, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "transcript_full.jsonl"), []byte(transcript), 0600); err != nil {
		t.Fatal(err)
	}
	if text := local.SearchOutput(t.Context(), ref); text != "[Source](https://go.dev/)" {
		t.Fatalf("unexpected output %q", text)
	}
	if antigravitySession(Program{}, "../"+id).SearchOutput != nil || opencodeSession(Program{}, "", "--all").Measure != nil {
		t.Fatal("unrecognized id")
	}
}

func TestSearchSkipsAmbiguityAndUnrecognizedFormats(t *testing.T) {
	ref := SearchRef{Turn: testTurn(), Query: "Go"}
	lines := strings.Split(transcript, "\n")
	repeated := strings.NewReplacer(`"step_index":1`, `"step_index":3`, `"step_index":2`, `"step_index":4`, "00:00:02Z", "00:00:03Z").Replace(lines[1] + "\n" + lines[2])
	for name, s := range map[string]string{
		"changed query":    strings.Replace(transcript, `"Go"`, `"Rust"`, 1),
		"different result": strings.Replace(transcript, `\"Go\"`, `\"Other\"`, 1),
		"other turn":       strings.Replace(transcript, "ask", "again", 1),
		"unrelated data":   strings.Replace(transcript, "returned the following summary", "private", 1),
		"outside turn":     strings.Replace(transcript, "00:00:03Z", "00:00:05Z", 1),
		"duplicate user":   transcript + strings.Replace(lines[0], `"step_index":0`, `"step_index":3`, 1),
		"duplicate search": transcript + repeated,
		"parallel calls":   strings.Replace(transcript, `"tool_calls":[`, `"tool_calls":[{"name":"read"},`, 1),
		"gap":              strings.Replace(transcript, `"step_index":2`, `"step_index":3`, 1),
		"partial":          transcript + "{",
	} {
		t.Run(name, func(t *testing.T) {
			if agySearchOutput(t.Context(), strings.NewReader(s), ref) != "" {
				t.Fatal("unexpected result")
			}
		})
	}
}

const exportSample = `{"info":{"id":"ses_1","cost":0},"messages":[
{"type":"user","text":"ask","time":{"created":1020}},
{"type":"assistant","model":{"id":"a","providerID":"team"},"tokens":{"output":15},"time":{"created":1021,"firstToken":1200,"streamed":1500,"completed":2600}},
{"type":"assistant","model":{"id":"a","providerID":"team"},"tokens":{"output":25},"time":{"created":2700,"firstToken":3100,"streamed":3600,"completed":3650}},
{"type":"idle"}]}`

func TestMeasurementRequiresMatchingPromptAndEveryStep(t *testing.T) {
	measure := func(s string) Measurement { return opencodeMeasurement([]byte(s), "ses_1", testTurn(), 40) }
	m := measure(exportSample)
	if m.Generation != 800*time.Millisecond || m.SessionUSD == nil || *m.SessionUSD != 0 {
		t.Fatal(m)
	}
	for _, s := range []string{
		strings.Replace(exportSample, `"firstToken":3100`, `"other":3100`, 1),
		strings.Replace(exportSample, `"output":15`, `"output":16`, 1),
		strings.Replace(exportSample, `"created":2700`, `"created":1300`, 1),
		strings.Replace(exportSample, `"streamed":1500`, `"streamed":1200`, 1),
		strings.Replace(exportSample, `"completed":3650`, `"completed":4001`, 1),
		strings.Replace(exportSample, `"team"`, `"wrong"`, 1),
	} {
		if measure(s).Generation != 0 {
			t.Fatal("used incomplete timing")
		}
	}
	for _, s := range []string{
		strings.Replace(exportSample, `"ses_1"`, `"ses_2"`, 1),
		strings.Replace(exportSample, `"ask"`, `"again"`, 1),
		strings.Replace(exportSample, `{"type":"idle"}`, `{"type":"user","text":"ask","time":{"created":3700}}`, 1),
		"not JSON",
	} {
		if v := measure(s); v.Generation != 0 || v.SessionUSD != nil || len(v.Requests) != 0 {
			t.Fatal("wrong turn")
		}
	}
	m = measure(strings.Replace(exportSample, `{"type":"idle"}`, `{"type":"user","time":{"created":4010}}`, 1))
	if m.Generation != 800*time.Millisecond || m.SessionUSD != nil {
		t.Fatal("future cost attributed to older prompt")
	}
}
