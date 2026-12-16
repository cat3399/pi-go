package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

type agyProto []byte

func (p agyProto) n(field protowire.Number, n uint64) agyProto {
	return protowire.AppendVarint(protowire.AppendTag(p, field, protowire.VarintType), n)
}
func (p agyProto) b(field protowire.Number, v []byte) agyProto {
	return protowire.AppendBytes(protowire.AppendTag(p, field, protowire.BytesType), v)
}
func (p agyProto) s(field protowire.Number, v string) agyProto { return p.b(field, []byte(v)) }

func agyFixture(id string) (user, tool, req1, req2 agyProto) {
	var p agyProto
	scope := p.s(4, id)
	md := p.b(1, p.n(1, 1).n(2, 20000000)).b(20, scope)
	user = p.n(1, 14).n(4, 3).b(5, md).b(19, p.s(2, "ask"))
	call := p.s(1, "call-xyz").s(2, "search_web").s(3, `{"query":"Go"}`)
	text := p.s(1, `The search for "Go" returned the following summary: [source](https://go.dev/)`).s(6, "other data")
	tool = p.n(1, 132).n(4, 3).b(5, md.b(4, call)).b(140, p.b(2, text))
	request := func(idx string, count, ns uint64) agyProto {
		chat := p.b(4, p.n(2, 100+count).n(3, count).n(5, 200)).b(11, p.n(1, 1)).b(12, p.n(2, ns)).s(19, "team/a").
			b(20, p.s(1, "last_step_index").s(2, idx)).b(20, p.s(1, "cascade_id").s(2, id))
		return p.b(1, chat)
	}
	return user, tool, request("0", 16, 95340125), request("2", 24, 404659875)
}

func TestAntigravityTimedSteps(t *testing.T) {
	db := agyDB{id: "test"}
	u, step, g1, g2 := agyFixture(db.id)
	rows := fmt.Sprintf("u|0|%x\np|1|3\np|3|3\ng|1|%x\ng|0|%x", u, g2, g1)
	m := db.measureRows(rows, testTurn(), 40)
	if m.Generation != time.Second/2 || len(m.Requests) != 2 || m.Requests[0].Output != 16 || m.Requests[0].Generation != 95340125 {
		t.Fatal(m)
	}
	last := m.Requests[1].Usage
	if last == nil || last.Input() != 124 || last.CacheRead() != 200 || last.Output() != 24 || last.TotalTokens() != 348 {
		t.Fatalf("lost per-request usage or request order: %+v", m.Requests)
	}
	for _, bad := range []string{
		rows[:len(rows)-6],
		rows + fmt.Sprintf("\ng|2|%x", g1),
		strings.Replace(rows, "p|3|3", "p|4|3", 1),
		strings.Replace(rows, "p|3|3", "p|3|2", 1),
		strings.ReplaceAll(rows, hex.EncodeToString([]byte("test")), hex.EncodeToString([]byte("else"))),
		strings.ReplaceAll(rows, hex.EncodeToString([]byte("team/a")), hex.EncodeToString([]byte("team/b"))),
	} {
		if db.measureRows(bad, testTurn(), 40).Generation != 0 {
			t.Fatal("used ambiguous, unfinished or unrelated records")
		}
	}
	if db.measureRows(rows, testTurn(), 41).Generation != 0 {
		t.Fatal("mismatched output")
	}
	ref := SearchRef{CallID: "call-xyz", Query: "Go", Ambiguous: true}
	if got := db.searchStep(step, ref); got != "[source](https://go.dev/)" {
		t.Fatal(got)
	}
	for _, bad := range []SearchRef{{CallID: "call-wrong", Query: "Go"}, {CallID: "call-xyz", Query: "Other"}} {
		if db.searchStep(step, bad) != "" {
			t.Fatal("mismatched call")
		}
	}
}

func TestAntigravityRequestUsage(t *testing.T) {
	var p agyProto
	// Regression: the last request consumed 40,089 input tokens, not the
	// entire user turn's 221,841. Output raises context occupancy to 42,236.
	u := agyRequestUsage(parseAGY(p.n(2, 2988).n(3, 2147).n(5, 37101)))
	if u == nil || u.Input()+u.CacheRead() != 40089 || u.Output() != 2147 || u.TotalTokens() != 42236 {
		t.Fatal(u)
	}
	// Zero-valued protobuf scalars are omitted, not unknown.
	u = agyRequestUsage(parseAGY(p.n(3, 24)))
	if u == nil || u.Input() != 0 || u.CacheRead() != 0 || u.Output() != 24 {
		t.Fatal(u)
	}
	for _, bad := range []agyProto{
		nil, p.n(2, 100), p.n(3, 24).s(2, "100"), p.n(3, 24).s(5, "200"),
		p.n(3, 24).n(2, 100).n(2, 100), p.n(3, 24).n(5, math.MaxUint64),
	} {
		if agyRequestUsage(parseAGY(bad)) != nil {
			t.Fatalf("accepted malformed usage %x", bad)
		}
	}
}

func TestAntigravityReadOnlyDB(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("SQLite CLI unavailable")
	}
	db := agyDB{id: "test", path: filepath.Join(t.TempDir(), "空 格 #1.db")}
	u, tool, g1, g2 := agyFixture(db.id)
	stmt := fmt.Sprintf(`CREATE TABLE steps(idx,step_type,status,metadata,step_payload);
INSERT INTO steps VALUES(0,14,3,null,x'%x'), (1,15,3,null,null), (2,132,3,x'%x',x'%x'),(3,15,3,null,null);
CREATE TABLE gen_metadata(idx,data);
INSERT INTO gen_metadata VALUES(0,x'%x'),(1,x'%x');`, u, parseAGY(tool).bytes(5), tool, g1, g2)
	if err = exec.Command(cli, "-init", os.DevNull, db.path, stmt).Run(); err != nil {
		t.Fatal(err)
	}
	if v := db.measure(t.Context(), testTurn(), 40); v.Generation != time.Second/2 {
		t.Fatal(v)
	}
	if s, ok := db.search(t.Context(), SearchRef{CallID: "call-xyz", Query: "Go"}); !ok || s != "[source](https://go.dev/)" {
		t.Fatal(s, ok)
	}
	if _, ok := db.query(t.Context(), "CREATE TABLE extra(x)"); ok {
		t.Fatal("DB was writable")
	}
}

func TestAntigravityCompactionsDBAndTranscript(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("SQLite CLI unavailable")
	}
	id := "11111111-2222-3333-4444-555555555555"
	gemini := t.TempDir()
	appDir := filepath.Join(gemini, "antigravity-test")
	if err := os.MkdirAll(filepath.Join(appDir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(appDir, "brain", id, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var p agyProto
	makeUser := func(status uint64, sec uint64, text string) agyProto {
		md := p.b(1, p.n(1, sec).n(2, 0)).b(20, p.s(4, id))
		msg := p.n(1, 14).n(4, status).b(5, md)
		if text != "" {
			msg = msg.b(19, p.s(2, text))
		}
		return msg
	}
	makeCheckpoint := func(status, createdSec, completedSec, inputTok, cacheReadTok uint64, summary string) agyProto {
		md := p.b(1, p.n(1, createdSec).n(2, 0)).
			b(8, p.n(1, completedSec).n(2, 0)).
			b(9, p.n(2, inputTok).n(3, 500).n(5, cacheReadTok)).
			b(20, p.s(4, id))
		msg := p.n(1, 23).n(4, status).b(5, md)
		if summary != "" {
			msg = msg.b(30, p.s(5, summary))
		}
		return msg
	}

	// Step 0: cleared user; Step 1: cleared manual /compact; Step 2: cleared checkpoint;
	// Step 5: active auto user; Step 6: active auto checkpoint;
	// Step 10: active manual "/compact "; Step 11: active manual checkpoint.
	u0 := makeUser(5, 1700000000, "")
	u1 := makeUser(5, 1700000100, "")
	cp2 := makeCheckpoint(5, 1700000101, 1700000120, 2000, 500000, "")
	u5 := makeUser(3, 1700000200, "build the feature")
	cp6 := makeCheckpoint(3, 1700000250, 1700000270, 5000, 510000, "<summary>\n## Auto Summary\nKept active work.\n</summary>")
	u10 := makeUser(3, 1700000300, "/compact ")
	cp11 := makeCheckpoint(3, 1700000301, 1700000315, 8000, 300000, "<summary>\n## Manual Summary\nCompacted on demand.\n</summary>")

	dbPath := filepath.Join(appDir, "conversations", id+".db")
	stmt := fmt.Sprintf(`CREATE TABLE steps(idx,step_type,status,metadata,step_payload);
INSERT INTO steps VALUES
 (0,14,5,null,x'%x'),
 (1,14,5,null,x'%x'),
 (2,23,5,null,x'%x'),
 (5,14,3,null,x'%x'),
 (6,23,3,null,x'%x'),
 (10,14,3,null,x'%x'),
 (11,23,3,null,x'%x');`, u0, u1, cp2, u5, cp6, u10, cp11)
	if err := exec.Command(cli, "-init", os.DevNull, dbPath, stmt).Run(); err != nil {
		t.Fatal(err)
	}

	transcript := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T05:00:00Z","content":"<USER_REQUEST>\ninitial prompt\n</USER_REQUEST>"}`,
		`{"step_index":1,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T05:01:40Z","content":"<USER_REQUEST>\n/compact \n</USER_REQUEST>"}`,
		`{"step_index":2,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-11T05:01:41Z","input_tokens":2000,"cache_read_tokens":500000,"content":"# Resuming from a compaction\n\n<summary>\n## Cleared Manual Summary\nRecovered from transcript.\n</summary>\n\n# Conversation Logs"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-12-11T05:02:00Z","content":"ignored noise"}`,
		`{"step_index":5,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T05:03:20Z","content":"<USER_REQUEST>\nbuild the feature\n</USER_REQUEST>"}`,
		`{"step_index":6,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-11T05:04:10Z","input_tokens":5000,"cache_read_tokens":510000,"content":"<summary>\n## Auto Summary\nKept active work.\n</summary>"}`,
		`{"step_index":10,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-11T05:05:00Z","content":"<USER_REQUEST>\n/compact \n</USER_REQUEST>"}`,
		`{"step_index":11,"type":"CHECKPOINT","source":"SYSTEM","status":"DONE","created_at":"2026-12-11T05:05:01Z","input_tokens":8000,"cache_read_tokens":300000,"content":"<summary>\n## Manual Summary\nCompacted on demand.\n</summary>"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript_full.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	ls := Adapter{ID: "antigravity"}.LocalSession(Program{Args: []string{"acp", "--gemini-dir", gemini, "--app-data-dir", appDir}}, "", id)
	recs := ls.Compactions(t.Context())
	if len(recs) != 3 {
		t.Fatalf("compactions len = %d, want 3: %+v", len(recs), recs)
	}
	// Cleared checkpoint 2: enriched with transcript summary, manual flag, and anchors while preserving DB CompletedAt.
	if recs[0].ID != "step-2" || !recs[0].Manual || recs[0].TokensBefore != 502000 ||
		recs[0].Summary != "## Cleared Manual Summary\nRecovered from transcript." ||
		recs[0].CompletedAt.Unix() != 1700000120 ||
		recs[0].AnchorUserHash != HashNormalizedUserText("/compact") ||
		recs[0].NextUserHash != HashNormalizedUserText("build the feature") {
		t.Fatalf("unexpected cleared checkpoint[0]: %+v", recs[0])
	}
	// Active auto checkpoint 6.
	if recs[1].ID != "step-6" || recs[1].Manual || recs[1].TokensBefore != 515000 ||
		recs[1].Summary != "## Auto Summary\nKept active work." ||
		recs[1].AnchorUserHash != HashNormalizedUserText("build the feature") ||
		recs[1].NextUserHash != HashNormalizedUserText("/compact") {
		t.Fatalf("unexpected auto checkpoint[1]: %+v", recs[1])
	}
	// Active trailing manual checkpoint 11.
	if recs[2].ID != "step-11" || !recs[2].Manual || recs[2].TokensBefore != 308000 ||
		recs[2].Summary != "## Manual Summary\nCompacted on demand." ||
		recs[2].NextUserStep != -1 {
		t.Fatalf("unexpected manual checkpoint[2]: %+v", recs[2])
	}

	// Transcript-only fallback when DB does not exist.
	if err := os.Remove(dbPath); err != nil {
		t.Fatal(err)
	}
	fallback := ls.Compactions(t.Context())
	if len(fallback) != 3 || fallback[0].Summary != recs[0].Summary || fallback[2].TokensBefore != 308000 {
		t.Fatalf("unexpected transcript fallback: %+v", fallback)
	}
}

// Optional read-only smoke test against a real local Antigravity conversation.
// Set PI_TEST_AGY_CONVERSATION_ID (and optionally PI_TEST_AGY_APP_DATA_DIR).
func TestAntigravityCompactionsRealConversationReadOnly(t *testing.T) {
	id := os.Getenv("PI_TEST_AGY_CONVERSATION_ID")
	if id == "" {
		t.Skip("set PI_TEST_AGY_CONVERSATION_ID to run read-only check against a local conversation")
	}
	args := []string{"acp"}
	if appDir := os.Getenv("PI_TEST_AGY_APP_DATA_DIR"); appDir != "" {
		args = append(args, "--app-data-dir", appDir)
	}
	ls := Adapter{ID: "antigravity"}.LocalSession(Program{Args: args}, "", id)
	if ls.Compactions == nil {
		t.Fatalf("LocalSession.Compactions is nil for %q", id)
	}
	start := time.Now()
	recs := ls.Compactions(t.Context())
	elapsed := time.Since(start)
	t.Logf("read %d compaction checkpoints from %s in %v", len(recs), id, elapsed)
	if len(recs) == 0 {
		t.Fatalf("expected at least 1 compaction checkpoint in %s", id)
	}
	for i, r := range recs {
		head := r.Summary
		if len(head) > 80 {
			head = head[:80]
		}
		t.Logf("[%d] id=%s step=%d manual=%v tokensBefore=%d created=%s completed=%s anchorStep=%d anchorHash=%.8s nextStep=%d nextHash=%.8s summaryLen=%d head=%q",
			i, r.ID, r.StepIndex, r.Manual, r.TokensBefore,
			r.CreatedAt.Format(time.RFC3339), r.CompletedAt.Format(time.RFC3339),
			r.AnchorUserStep, r.AnchorUserHash, r.NextUserStep, r.NextUserHash,
			len(r.Summary), head)
		if r.Summary == "" {
			t.Errorf("checkpoint[%d] (%s) has empty summary", i, r.ID)
		}
		if r.TokensBefore == 0 {
			t.Errorf("checkpoint[%d] (%s) has zero tokensBefore", i, r.ID)
		}
	}
}

func TestAntigravityModelVariantAndCancelledAndImageAndCheckpoint(t *testing.T) {
	db := agyDB{id: "test"}
	var p agyProto
	scope := p.s(4, db.id)
	md := p.b(1, p.n(1, 1).n(2, 20000000)).b(20, scope)

	// 1. Model name with reasoning/variant suffix (-high, -xhigh, -r) matches base model;
	// unrelated variants (-2, other model) still fail.
	for _, model := range []string{"team/a-high", "team/a-xhigh", "team/a-r"} {
		chat := p.b(4, p.n(2, 100).n(3, 40).n(5, 200)).b(12, p.n(2, 500_000_000)).s(19, model).
			b(20, p.s(1, "last_step_index").s(2, "0")).b(20, p.s(1, "cascade_id").s(2, db.id))
		g := p.b(1, chat)
		u := p.n(1, 14).n(4, 3).b(5, md).b(19, p.s(2, "ask"))
		rows := fmt.Sprintf("u|0|%x\np|1|3\ng|0|%x", u, g)
		if m := db.measureRows(rows, testTurn(), 40); m.Generation != time.Second/2 || len(m.Requests) != 1 {
			t.Fatalf("model variant %q rejected: %+v", model, m)
		}
	}
	for _, bad := range []string{"team/a-2", "team/b-high", ""} {
		chat := p.b(4, p.n(2, 100).n(3, 40).n(5, 200)).b(12, p.n(2, 500_000_000)).s(19, bad).
			b(20, p.s(1, "last_step_index").s(2, "0")).b(20, p.s(1, "cascade_id").s(2, db.id))
		u := p.n(1, 14).n(4, 3).b(5, md).b(19, p.s(2, "ask"))
		rows := fmt.Sprintf("u|0|%x\np|1|3\ng|0|%x", u, p.b(1, chat))
		if m := db.measureRows(rows, testTurn(), 40); m.Generation != 0 {
			t.Fatalf("unrelated model %q accepted: %+v", bad, m)
		}
	}

	// 2. Cancelled PLANNER_RESPONSE (status=6) with gen_metadata and without gen_metadata.
	u, _, g1, g2 := agyFixture(db.id)
	rowsCancelWithMeta := fmt.Sprintf("u|0|%x\np|1|3\np|3|6\ng|1|%x\ng|0|%x", u, g2, g1)
	if m := db.measureRows(rowsCancelWithMeta, testTurn(), 40); m.Generation != time.Second/2 || len(m.Requests) != 2 {
		t.Fatalf("cancelled step with metadata rejected: %+v", m)
	}
	rowsCancelNoMeta := fmt.Sprintf("u|0|%x\np|1|3\np|3|6\ng|0|%x", u, g1)
	if m := db.measureRows(rowsCancelNoMeta, testTurn(), 16); m.Generation != 95340125 || len(m.Requests) != 1 {
		t.Fatalf("cancelled step without metadata rejected: %+v", m)
	}

	// 3. Image-bearing USER_INPUT (field 19.9 media entries) matches receipt inputHash.
	imgBytes := []byte("fake-jpeg-bytes")
	media := p.s(1, "image/jpeg").b(2, imgBytes)
	userWithImg := p.n(1, 14).n(4, 3).b(5, md).b(19, p.s(2, "describe").b(9, media))
	h := sha256.New()
	h.Write([]byte("describe"))
	h.Write([]byte{0})
	h.Write([]byte("image/jpeg"))
	h.Write(imgBytes)
	imgTurn := testTurn()
	imgTurn.InputHash = hex.EncodeToString(h.Sum(nil))
	rowsImg := fmt.Sprintf("u|0|%x\np|1|3\np|3|3\ng|1|%x\ng|0|%x", userWithImg, g2, g1)
	if m := db.measureRows(rowsImg, imgTurn, 40); m.Generation != time.Second/2 || len(m.Requests) != 2 {
		t.Fatalf("image user input rejected: %+v", m)
	}
	wrongImgTurn := imgTurn
	wrongImgTurn.InputHash = hex.EncodeToString(sha256.New().Sum(nil))
	if m := db.measureRows(rowsImg, wrongImgTurn, 40); m.Generation != 0 {
		t.Fatalf("mismatched image hash accepted: %+v", m)
	}
	// Resized/re-encoded image turn matches via TurnRef.TextHash even when DB image bytes differ.
	resizedTurn := wrongImgTurn
	textSum := sha256.Sum256([]byte("describe"))
	resizedTurn.TextHash = hex.EncodeToString(textSum[:])
	if m := db.measureRows(rowsImg, resizedTurn, 40); m.Generation != time.Second/2 || len(m.Requests) != 2 {
		t.Fatalf("resized image turn via TextHash rejected: %+v", m)
	}

	// 4. Compaction CHECKPOINT (step_type=23): both standalone /compact and mid-turn auto-compaction.
	cpMD := p.b(1, p.n(1, 1).n(2, 100_000_000)).
		b(8, p.n(1, 1).n(2, 300_000_000)).
		b(9, p.n(2, 500).n(3, 10).n(5, 4000)).
		b(20, scope)
	cpDone := p.n(1, 23).n(4, 3).b(5, cpMD)
	cpRunning := p.n(1, 23).n(4, 2).b(5, cpMD)
	rowsCompact := fmt.Sprintf("u|0|%x\nc|1|%x", u, cpDone)
	if m := db.measureRows(rowsCompact, testTurn(), 10); m.Generation != 200*time.Millisecond || len(m.Requests) != 1 || m.Requests[0].Usage == nil || m.Requests[0].Usage.CacheRead() != 4000 {
		t.Fatalf("standalone checkpoint rejected: %+v", m)
	}
	// Auto-compaction mid-turn: planner(1) -> checkpoint(2) -> planner(3); last request must remain planner(3).
	rowsAutoCompact := fmt.Sprintf("u|0|%x\np|1|3\np|3|3\nc|2|%x\ng|1|%x\ng|0|%x", u, cpDone, g2, g1)
	if m := db.measureRows(rowsAutoCompact, testTurn(), 50); m.Generation != 700*time.Millisecond || len(m.Requests) != 3 || m.Requests[1].Output != 10 || m.Requests[2].Output != 24 {
		t.Fatalf("auto-compaction turn rejected: %+v", m)
	}
	rowsRunningCP := fmt.Sprintf("u|0|%x\nc|1|%x", u, cpRunning)
	if m := db.measureRows(rowsRunningCP, testTurn(), 10); m.Generation != 0 {
		t.Fatalf("unfinished checkpoint accepted: %+v", m)
	}
}

func TestAntigravityMeasureFallsBackToSettledTurnWhileNewTurnRuns(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("SQLite CLI unavailable")
	}
	db := agyDB{id: "test", path: filepath.Join(t.TempDir(), "active.db")}
	u1, tool, g1, g2 := agyFixture(db.id)

	var p agyProto
	scope := p.s(4, db.id)
	// Newer in-progress turn started at t=10s (after testTurn ended at t=2s).
	md2 := p.b(1, p.n(1, 10).n(2, 0)).b(20, scope)
	u2 := p.n(1, 14).n(4, 3).b(5, md2).b(19, p.s(2, "next turn"))
	g3 := p.b(1, p.b(4, p.n(2, 50).n(3, 9).n(5, 100)).b(12, p.n(2, 100_000_000)).s(19, "team/a").
		b(20, p.s(1, "last_step_index").s(2, "4")).b(20, p.s(1, "cascade_id").s(2, db.id)))

	stmt := fmt.Sprintf(`CREATE TABLE steps(idx,step_type,status,metadata,step_payload);
INSERT INTO steps VALUES
 (0,14,3,null,x'%x'),
 (1,15,3,null,null),
 (2,132,3,x'%x',x'%x'),
 (3,15,3,null,null),
 (4,14,3,null,x'%x'),
 (5,15,2,null,null);
CREATE TABLE gen_metadata(idx,data);
INSERT INTO gen_metadata VALUES(0,x'%x'),(1,x'%x'),(2,x'%x');`,
		u1, parseAGY(tool).bytes(5), tool, u2, g1, g2, g3)
	if err = exec.Command(cli, "-init", os.DevNull, db.path, stmt).Run(); err != nil {
		t.Fatal(err)
	}
	m := db.measure(t.Context(), testTurn(), 40)
	if m.Generation != time.Second/2 || len(m.Requests) != 2 || m.Requests[0].Output != 16 || m.Requests[1].Output != 24 {
		t.Fatalf("failed to measure previous settled turn while newer turn is running: %+v", m)
	}
}

func TestAntigravityContextWindowBudget(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("SQLite CLI unavailable")
	}
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	gemini := t.TempDir()
	appDir := filepath.Join(gemini, "antigravity-budget-test")
	if err := os.MkdirAll(filepath.Join(appDir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(appDir, "conversations", id+".db")
	db := agyDB{id: id, path: dbPath}

	var p agyProto
	makeGenMeta := func(cascadeID, stepIdx, respModel, plannerModel string, output, ns, budget uint64) agyProto {
		chat := p.b(4, p.n(2, 1000).n(3, output).n(5, 2000)).
			b(12, p.n(2, ns)).
			b(20, p.s(1, "last_step_index").s(2, stepIdx)).
			b(20, p.s(1, "cascade_id").s(2, cascadeID))
		if respModel != "" {
			chat = chat.s(19, respModel)
		}
		if budget > 0 {
			chat = chat.b(9, p.b(10, p.n(1, 3000).n(4, budget)))
		}
		msg := p.b(1, chat)
		if plannerModel != "" {
			msg = msg.b(3, p.s(28, plannerModel))
		}
		return msg
	}
	makeExecMeta := func(plannerModel string, budget uint64) agyProto {
		cfg := p.b(1, p.s(28, plannerModel)).b(2, p.n(1, 50000).n(5, budget))
		return p.b(10, cfg)
	}

	// 1) measureRows populates Measurement.ContextWindow from latest matched request.
	scope := p.s(4, id)
	md := p.b(1, p.n(1, 1).n(2, 20000000)).b(20, scope)
	u := p.n(1, 14).n(4, 3).b(5, md).b(19, p.s(2, "ask"))
	g1 := makeGenMeta(id, "0", "gemini-4-neon-r", "", 16, 100_000_000, 512_000)
	g2 := makeGenMeta(id, "2", "gemini-4-neon-r", "gemini-4-neon-xhigh", 24, 400_000_000, 512_000)
	turn := testTurn()
	turn.Model = "gemini-4-neon"
	rows := fmt.Sprintf("u|0|%x\np|1|3\np|3|3\ng|1|%x\ng|0|%x", u, g2, g1)
	if m := db.measureRows(rows, turn, 40); m.Generation != time.Second/2 || m.ContextWindow != 512_000 {
		t.Fatalf("measureRows ContextWindow = %+v, want 512000", m)
	}

	// Negative / sign-extended protobuf int32 (-1) and non-varint budget must be rejected.
	badNeg := p.b(9, p.b(10, p.n(4, math.MaxUint64)))
	if got := agyContextBudget(parseAGY(badNeg)); got != 0 {
		t.Fatalf("accepted negative sign-extended budget: %d", got)
	}
	badType := p.b(9, p.b(10, p.s(4, "512000")))
	if got := agyContextBudget(parseAGY(badType)); got != 0 {
		t.Fatalf("accepted string-typed budget: %d", got)
	}

	// 2) Live LocalSession.ContextWindow reads gen_metadata and follows model switches.
	emGemini := makeExecMeta("gemini-4-neon-xhigh", 512_000)
	stmt := fmt.Sprintf(`CREATE TABLE trajectory_meta(trajectory_id TEXT, cascade_id TEXT);
INSERT INTO trajectory_meta VALUES('traj-1', '%s');
CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB);
INSERT INTO gen_metadata VALUES(0, x'%x'), (1, x'%x');
CREATE TABLE executor_metadata(idx INTEGER PRIMARY KEY, data BLOB);
INSERT INTO executor_metadata VALUES(0, x'%x');`, id, g1, g2, emGemini)
	if err := exec.Command(cli, "-init", os.DevNull, dbPath, stmt).Run(); err != nil {
		t.Fatal(err)
	}
	ls := Adapter{ID: "antigravity"}.LocalSession(Program{Args: []string{"acp", "--gemini-dir", gemini, "--app-data-dir", appDir}}, "", id)
	if ls.ContextWindow == nil {
		t.Fatal("LocalSession.ContextWindow is nil")
	}
	if got := ls.ContextWindow(t.Context(), "gemini-4-neon"); got != 512_000 {
		t.Fatalf("ContextWindow(gemini-4-neon) = %d, want 512000", got)
	}
	if got := ls.ContextWindow(t.Context(), "claude-opus-5-5"); got != 0 {
		t.Fatalf("mismatched model accepted budget = %d", got)
	}
	if got := ls.ContextWindow(t.Context(), ""); got != 0 {
		t.Fatalf("empty model accepted budget = %d", got)
	}

	// 3a) Mid-turn after switching to Claude: executor_metadata is already Claude (840k)
	// while gen_metadata still holds the previous Gemini turn (512k).
	emClaude := makeExecMeta("claude-opus-5-5-high", 840_000)
	if err := exec.Command(cli, "-init", os.DevNull, dbPath, fmt.Sprintf("INSERT INTO executor_metadata VALUES(1, x'%x');", emClaude)).Run(); err != nil {
		t.Fatal(err)
	}
	if got := ls.ContextWindow(t.Context(), "claude-opus-5-5"); got != 840_000 {
		t.Fatalf("mid-switch executor_metadata ContextWindow(claude-opus-5-5) = %d, want 840000", got)
	}

	// 3b) Once Claude gen_metadata commits, both latest rows are Claude; stale Gemini returns 0.
	gClaude := makeGenMeta(id, "4", "claude-opus-5-5-high", "claude-opus-5-5-high", 20, 200_000_000, 840_000)
	if err := exec.Command(cli, "-init", os.DevNull, dbPath, fmt.Sprintf("INSERT INTO gen_metadata VALUES(2, x'%x');", gClaude)).Run(); err != nil {
		t.Fatal(err)
	}
	if got := ls.ContextWindow(t.Context(), "claude-opus-5-5"); got != 840_000 {
		t.Fatalf("ContextWindow(claude-opus-5-5) = %d, want 840000", got)
	}
	if got := ls.ContextWindow(t.Context(), "gemini-4-neon"); got != 0 {
		t.Fatalf("stale model accepted new model's budget = %d", got)
	}

	// 4) Fallback to executor_metadata when latest gen_metadata has empty/cleared model (e.g. cancelled request).
	gEmptyModel := makeGenMeta(id, "6", "", "", 1, 100_000_000, 840_000)
	emSonnet := makeExecMeta("claude-sonnet-5-5-medium", 840_000)
	if err := exec.Command(cli, "-init", os.DevNull, dbPath,
		fmt.Sprintf("INSERT INTO gen_metadata VALUES(3, x'%x'); INSERT INTO executor_metadata VALUES(2, x'%x');", gEmptyModel, emSonnet)).Run(); err != nil {
		t.Fatal(err)
	}
	if got := ls.ContextWindow(t.Context(), "claude-sonnet-5-5"); got != 840_000 {
		t.Fatalf("executor_metadata fallback ContextWindow = %d, want 840000", got)
	}

	// 5) executor_metadata fallback must reject mismatched trajectory_meta.cascade_id.
	if err := exec.Command(cli, "-init", os.DevNull, dbPath, "UPDATE trajectory_meta SET cascade_id='other-id';").Run(); err != nil {
		t.Fatal(err)
	}
	if got := ls.ContextWindow(t.Context(), "claude-sonnet-5-5"); got != 0 {
		t.Fatalf("executor_metadata fallback accepted mismatched cascade_id = %d", got)
	}
}
