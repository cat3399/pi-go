package acp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/llm"
	"google.golang.org/protobuf/encoding/protowire"
)

// AGY's conversation DB contains the original toolCallId and timing per
// model request. These are version-dependent fields, not part of ACP. The
// desktop-context sidecar's collect_requests documents the timing fields.
type agyDB struct{ id, path string }

// Never copy the conversation or open it for writing. If a writer is using
// WAL, let SQLite read its committed snapshot. A closed WAL-mode database
// can require immutable mode when no journal files are present.
func (db agyDB) query(ctx context.Context, sql string) (string, bool) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil || !filepath.IsAbs(cli) {
		return "", false
	}
	before, err := os.Stat(db.path)
	if err != nil || !before.Mode().IsRegular() {
		return "", false
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(db.path), RawQuery: "mode=ro"}
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	walAbsent := func() bool { _, err := os.Stat(db.path + "-wal"); return os.IsNotExist(err) }
	immutable := walAbsent()
	if immutable {
		u.RawQuery += "&immutable=1"
	}
	buf, err := readDetails(ctx, "", cli, "-batch", "-init", os.DevNull, "-readonly", "-noheader", "-list", u.String(), sql)
	if err != nil {
		return "", false
	}
	if immutable {
		after, err := os.Stat(db.path)
		if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size() || !walAbsent() {
			return "", false
		}
	}
	return strings.TrimSpace(string(buf)), true
}

func (db agyDB) search(ctx context.Context, ref SearchRef) (string, bool) {
	if ref.CallID == "" || len(ref.CallID) > 512 {
		return "", false
	}
	sql := "SELECT hex(step_payload) FROM steps WHERE step_type=132 AND status=3 AND instr(metadata,X'" + hex.EncodeToString([]byte(ref.CallID)) + "')>0 LIMIT 2"
	result, ok := db.query(ctx, sql)
	if !ok {
		return "", false
	}
	// Only one exact call can be used. A miss in an available DB must not
	// fall back to a query match in a different call.
	data, err := hex.DecodeString(result)
	if err != nil {
		return "", true
	}
	return db.searchStep(data, ref), true
}

func (db agyDB) searchStep(data []byte, ref SearchRef) string {
	step := parseAGY(data)
	md := step.msg(5)
	call := md.msg(4)
	var args struct{ Query string }
	if step.number(1) != 132 || step.number(4) != 3 || md.msg(20).text(4) != db.id ||
		call.text(1) != ref.CallID || call.text(2) != "search_web" ||
		json.Unmarshal(call.bytes(3), &args) != nil || args.Query == "" || args.Query != ref.Query {
		return ""
	}
	return agySummary(step.msg(140).msg(2).text(1), ref.Query)
}

// Query only the newest user step, response indices and their generation
// metadata in one snapshot. One extra record detects duplicate requests.
const latestAGY = `WITH
 u AS (SELECT idx,step_payload FROM steps WHERE step_type=14 ORDER BY idx DESC LIMIT 1),
 p AS (SELECT idx,status FROM steps WHERE step_type=15 AND idx>(SELECT idx FROM u))
SELECT 'u',idx,hex(step_payload) FROM u
UNION ALL SELECT 'p',idx,status FROM p
UNION ALL SELECT 'g',idx,hex(data) FROM (
 SELECT idx,data FROM gen_metadata ORDER BY idx DESC LIMIT (SELECT count(*)+1 FROM p)
)`

func (db agyDB) measure(ctx context.Context, t TurnRef, output uint64) Measurement {
	if output == 0 {
		return Measurement{}
	}
	rows, ok := db.query(ctx, latestAGY)
	if !ok {
		return Measurement{}
	}
	return db.measureRows(rows, t, output)
}

func (db agyDB) measureRows(rows string, t TurnRef, output uint64) Measurement {
	user := -1
	var indices []int
	requests := map[int]RequestTiming{}
	remaining := output
	var total time.Duration
	for row := range strings.SplitSeq(rows, "\n") {
		fields := strings.SplitN(strings.TrimSpace(row), "|", 3)
		if len(fields) != 3 {
			return Measurement{}
		}
		idx, err := strconv.Atoi(fields[1])
		if err != nil || idx < 0 {
			return Measurement{}
		}
		if fields[0] == "p" {
			if fields[2] != "3" || idx <= user {
				return Measurement{}
			}
			indices = append(indices, idx)
			continue
		}
		data, err := hex.DecodeString(fields[2])
		if err != nil {
			return Measurement{}
		}
		m := parseAGY(data)
		switch fields[0] {
		case "u":
			md := m.msg(5)
			ts := md.msg(1)
			start := time.Unix(int64(ts.number(1)), int64(ts.number(2)))
			if !ts.validTime() || user >= 0 || m.number(1) != 14 || m.number(4) != 3 || md.msg(20).text(4) != db.id ||
				!t.matches(m.msg(19).text(2), start, time.Microsecond) {
				return Measurement{}
			}
			user = idx
		case "g":
			chat := m.msg(1)
			prev, err := strconv.Atoi(chat.key("last_step_index"))
			if err != nil || user < 0 {
				return Measurement{}
			}
			if prev < user {
				continue
			}
			// last_step_index is the last input step before the response.
			dur := chat.msg(12)
			secs, nanos := dur.number(1), dur.number(2)
			count := chat.msg(4).number(3)
			if chat.key("cascade_id") != db.id || (chat.text(19) != t.Model && m.msg(3).text(28) != t.Model) ||
				!dur.validTime() || secs > 86400 || count == 0 || count > remaining {
				return Measurement{}
			}
			d := time.Duration(secs)*time.Second + time.Duration(nanos)
			if _, exists := requests[prev+1]; exists || d <= 0 || d > t.Ended.Sub(t.Started)-total {
				return Measurement{}
			}
			requests[prev+1] = RequestTiming{Output: count, Generation: d, Usage: agyRequestUsage(chat.msg(4))}
			remaining -= count
			total += d
		default:
			return Measurement{}
		}
	}
	if remaining != 0 || total <= 0 || len(requests) != len(indices) {
		return Measurement{}
	}
	sort.Ints(indices)
	result := Measurement{Generation: total}
	for _, idx := range indices {
		r, ok := requests[idx]
		if !ok {
			return Measurement{}
		}
		result.Requests = append(result.Requests, r)
	}
	return result
}

// Query USER_INPUT (14) and CHECKPOINT (23) rows only when at least one
// checkpoint exists, keeping the common non-compacted path nearly zero-cost.
// Status 3 is DONE; status 5 is archived/cleared (metadata & tokens remain
// in SQLite while summary text is enriched from transcript_full.jsonl).
const compactionsAGY = `SELECT idx,step_type,status,hex(step_payload)
FROM steps
WHERE step_type IN (14,23) AND status IN (3,5)
  AND EXISTS (SELECT 1 FROM steps WHERE step_type=23 AND status IN (3,5))
ORDER BY idx`

func (db agyDB) compactions(ctx context.Context) ([]CompactionRecord, bool) {
	rows, ok := db.query(ctx, compactionsAGY)
	if !ok {
		return nil, false
	}
	if rows == "" {
		return nil, true
	}
	return db.compactionRows(rows)
}

func (db agyDB) compactionRows(rows string) ([]CompactionRecord, bool) {
	collector := newAGYCompactionCollector()
	for row := range strings.SplitSeq(rows, "\n") {
		row = strings.TrimSpace(row)
		if row == "" {
			continue
		}
		fields := strings.SplitN(row, "|", 4)
		if len(fields) != 4 {
			return nil, false
		}
		idx, err := strconv.Atoi(fields[0])
		if err != nil || idx < 0 {
			return nil, false
		}
		stepType, err := strconv.Atoi(fields[1])
		if err != nil || (stepType != 14 && stepType != 23) {
			return nil, false
		}
		status, err := strconv.Atoi(fields[2])
		if err != nil || (status != 3 && status != 5) {
			return nil, false
		}
		data, err := hex.DecodeString(fields[3])
		if err != nil {
			return nil, false
		}
		m := parseAGY(data)
		if m == nil {
			return nil, false
		}
		md := m.msg(5)
		if m.number(1) != uint64(stepType) || md.msg(20).text(4) != db.id {
			return nil, false
		}
		switch stepType {
		case 14:
			collector.addUser(idx, m.msg(19).text(2))
		case 23:
			var created, completed time.Time
			if ts := md.msg(1); ts != nil && ts.validTime() && ts.number(1) > 0 {
				created = time.Unix(int64(ts.number(1)), int64(ts.number(2))).UTC()
			}
			if ts := md.msg(8); ts != nil && ts.validTime() && ts.number(1) > 0 {
				completed = time.Unix(int64(ts.number(1)), int64(ts.number(2))).UTC()
			}
			collector.addCheckpoint(idx, created, completed, agyCheckpointTokens(md.msg(9)), m.msg(30).text(5))
		}
	}
	return collector.records, true
}

func agyCheckpointTokens(m agyMessage) uint64 {
	if !m.validVarints(2, 5) {
		return 0
	}
	in, cache := m.number(2), m.number(5)
	if in > math.MaxUint64-cache {
		return 0
	}
	return in + cache
}

// Generation metadata stores non-cached input (2), output including thinking
// (3), and cache reads (5). These are the same per-request counts exported in
// transcript_full.jsonl. Protobuf omits zero scalars. Unknown or malformed
// breakdowns must not become a fabricated usage value; the application also
// reconciles all requests against the ACP turn receipt before exposing them.
func agyRequestUsage(m agyMessage) *llm.Usage {
	if len(m[3]) != 1 || !m.validVarints(2, 3, 5) {
		return nil
	}
	u, err := llm.NewUsage(llm.UsageSpec{Input: m.number(2), Output: m.number(3), CacheRead: m.number(5)})
	if err != nil {
		return nil
	}
	return &u
}

// Unknown protobuf fields are skipped. Preserve repeated KV entries, but
// never interpret an ambiguous scalar as an identity or timing.
type agyField struct {
	kind protowire.Type
	data []byte
	n    uint64
}
type agyMessage map[protowire.Number][]agyField

func parseAGY(data []byte) agyMessage {
	m := make(agyMessage)
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 || !num.IsValid() {
			return nil
		}
		data = data[n:]
		v := agyField{kind: typ}
		switch typ {
		case protowire.BytesType:
			v.data, n = protowire.ConsumeBytes(data)
		case protowire.VarintType:
			v.n, n = protowire.ConsumeVarint(data)
		case protowire.Fixed32Type, protowire.Fixed64Type:
			n = protowire.ConsumeFieldValue(num, typ, data)
		default:
			return nil
		}
		if n < 0 || len(m[num]) >= 4096 || len(m) > 4096 {
			return nil
		}
		m[num] = append(m[num], v)
		data = data[n:]
	}
	return m
}

func (m agyMessage) bytes(n protowire.Number) []byte {
	if len(m[n]) != 1 {
		return nil
	}
	return m[n][0].data
}
func (m agyMessage) msg(n protowire.Number) agyMessage { return parseAGY(m.bytes(n)) }
func (m agyMessage) text(n protowire.Number) string    { return string(m.bytes(n)) }
func (m agyMessage) number(n protowire.Number) uint64 {
	if len(m[n]) != 1 {
		return 0
	}
	return m[n][0].n
}
func (m agyMessage) validVarints(nums ...protowire.Number) bool {
	if m == nil {
		return false
	}
	for _, n := range nums {
		fields := m[n]
		if len(fields) > 1 || len(fields) == 1 && fields[0].kind != protowire.VarintType {
			return false
		}
	}
	return true
}

func (m agyMessage) validTime() bool {
	return m.validVarints(1, 2) && m.number(1) <= 253402300799 && m.number(2) < 1e9
}

func (m agyMessage) key(k string) string {
	var value string
	for _, v := range m[20] {
		kv := parseAGY(v.data)
		if kv.text(1) == k {
			if value != "" {
				return ""
			}
			value = kv.text(2)
		}
	}
	return value
}
