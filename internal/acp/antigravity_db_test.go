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
