package acp

import (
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

func TestAntigravityLatestRequestRowsAndSearch(t *testing.T) {
	db := agyDB{id: "test"}
	_, step, g1, g2 := agyFixture(db.id)

	// Latest gen_metadata record returns exact per-request usage and generation timing.
	rows := fmt.Sprintf("g|1|%x", g2)
	got := db.latestRequestRows(rows)
	if got == nil || got.Output != 24 || got.Generation != 404659875 {
		t.Fatalf("unexpected latest request: %+v", got)
	}
	if got.Usage == nil || got.Usage.Input() != 124 || got.Usage.CacheRead() != 200 || got.Usage.Output() != 24 || got.Usage.TotalTokens() != 348 {
		t.Fatalf("lost per-request usage: %+v", got)
	}

	// Checkpoint step wins when its step index is newer than the latest gen_metadata (/compact),
	// while a newer gen_metadata wins after mid-turn auto-compaction.
	var p agyProto
	scope := p.s(4, db.id)
	cpMD := p.b(1, p.n(1, 1).n(2, 100_000_000)).
		b(8, p.n(1, 1).n(2, 300_000_000)).
		b(9, p.n(2, 500).n(3, 10).n(5, 4000)).
		b(20, scope)
	cpDone := p.n(1, 23).n(4, 3).b(5, cpMD)
	cpRunning := p.n(1, 23).n(4, 2).b(5, cpMD)

	// g2 has last_step_index="2" -> step 3; checkpoint at step 5 is newer -> checkpoint wins.
	if cp := db.latestRequestRows(fmt.Sprintf("g|1|%x\nc|5|%x", g2, cpDone)); cp == nil || cp.Output != 10 || cp.Generation != 200*time.Millisecond || cp.Usage == nil || cp.Usage.CacheRead() != 4000 {
		t.Fatalf("newer checkpoint did not win: %+v", cp)
	}
	// Checkpoint at step 2 is older than g2 (step 3) -> g2 wins.
	if req := db.latestRequestRows(fmt.Sprintf("g|1|%x\nc|2|%x", g2, cpDone)); req == nil || req.Output != 24 || req.Generation != 404659875 {
		t.Fatalf("newer gen_metadata did not win over older checkpoint: %+v", req)
	}
	// Standalone /compact checkpoint with no gen_metadata.
	if cp := db.latestRequestRows(fmt.Sprintf("c|1|%x", cpDone)); cp == nil || cp.Output != 10 {
		t.Fatalf("standalone checkpoint rejected: %+v", cp)
	}
	// Wrong cascade_id, unfinished checkpoint, malformed hex/rows, or zero duration are rejected.
	for _, bad := range []string{
		rows[:len(rows)-6],
		strings.ReplaceAll(rows, hex.EncodeToString([]byte("test")), hex.EncodeToString([]byte("else"))),
		fmt.Sprintf("c|1|%x", cpRunning),
		"x|0|00",
	} {
		if db.latestRequestRows(bad) != nil {
			t.Fatalf("accepted invalid record: %q", bad)
		}
	}
	// g1 also parses cleanly on its own (independent of model name suffixes or user input hashes).
	if req := db.latestRequestRows(fmt.Sprintf("g|0|%x", g1)); req == nil || req.Output != 16 || req.Generation != 95340125 {
		t.Fatalf("failed on g1: %+v", req)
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
	if v := db.latestRequest(t.Context()); v == nil || v.Output != 24 || v.Generation != 404659875 {
		t.Fatalf("latestRequest = %+v", v)
	}
	if s, ok := db.search(t.Context(), SearchRef{CallID: "call-xyz", Query: "Go"}); !ok || s != "[source](https://go.dev/)" {
		t.Fatal(s, ok)
	}
	if _, ok := db.query(t.Context(), "CREATE TABLE writable(x)"); ok {
		t.Fatal("opened conversation DB for writing")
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

	// 1) Model variant matching and direct gen_metadata budget parsing.
	for _, variant := range []string{"gemini-4-neon", "gemini-4-neon-r", "gemini-4-neon-high", "gemini-4-neon-xhigh"} {
		if !agyModelMatches(variant, "gemini-4-neon") {
			t.Fatalf("expected %q to match gemini-4-neon", variant)
		}
	}
	for _, unrelated := range []string{"gemini-4-neon-2", "claude-opus-5-5-high", ""} {
		if agyModelMatches(unrelated, "gemini-4-neon") {
			t.Fatalf("unrelated model %q matched gemini-4-neon", unrelated)
		}
	}
	g1 := makeGenMeta(id, "0", "gemini-4-neon-r", "", 16, 100_000_000, 512_000)
	g2 := makeGenMeta(id, "2", "gemini-4-neon-r", "gemini-4-neon-xhigh", 24, 400_000_000, 512_000)
	if got := db.genMetadataContextWindow(fmt.Sprintf("%x", g2), "gemini-4-neon"); got != 512_000 {
		t.Fatalf("genMetadataContextWindow = %d, want 512000", got)
	}
	if req := db.latestRequestRows(fmt.Sprintf("g|1|%x\ng|0|%x", g2, g1)); req == nil || req.Output != 24 || req.Generation != 400_000_000 {
		t.Fatalf("latestRequestRows = %+v, want g2", req)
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
	if ls.LatestRequest == nil {
		t.Fatal("LocalSession.LatestRequest is nil")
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
