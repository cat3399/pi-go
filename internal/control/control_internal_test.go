package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cat3399/pi-go/internal/agent"
)

func TestEnvExecOutputBufferSpillCapUTF8AndGiantSingleLine(t *testing.T) {
	artifactDir := filepath.Join(t.TempDir(), "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Hard spill cap (e.g. 1024 bytes) caps disk artifact cleanly while keeping
	// tail display and exact Core artifact continuation hint.
	buf := newEnvExecOutputBuffer(50, 512, 1024, artifactDir)
	// Multi-byte UTF-8 rune ("世" = 0xe4 0xb8 0x96) split across chunks.
	var streamed strings.Builder
	streamed.WriteString(buf.append([]byte("hello \xe4\xb8")))
	streamed.WriteString(buf.append([]byte("\x96\n")))
	for i := 0; i < 60; i++ {
		streamed.WriteString(buf.append([]byte("line-payload-0123456789abcdefghijklmnopqrstuvwxyz\n")))
	}
	streamed.WriteString(buf.finish())

	if !strings.HasPrefix(streamed.String(), "hello 世\n") {
		t.Fatalf("split UTF-8 rune corrupted: %q", streamed.String()[:min(32, len(streamed.String()))])
	}
	if !buf.Capped() || buf.Path() == "" {
		t.Fatal("expected streaming archive before finalization")
	}
	if info, err := os.Stat(buf.Path()); err != nil || info.Size() != 1024 {
		t.Fatalf("spill file before close: %v %v", info, err)
	}

	out := buf.finalize()
	if len(out) > 512 {
		t.Fatalf("finalized output exceeded maxBytes 512: got %d", len(out))
	}
	if !strings.Contains(out, "spill cap") || !strings.Contains(out, "Partial output archived on Core as pi-control-") {
		t.Fatalf("finalized output missing cap notice or Core artifact hint:\n%s", out)
	}
	entries, err := os.ReadDir(artifactDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 spilled artifact, got %d (err=%v)", len(entries), err)
	}
	diskData, err := os.ReadFile(filepath.Join(artifactDir, entries[0].Name()))
	if err != nil || len(diskData) != 1024 {
		t.Fatalf("artifact disk size = %d (err=%v), want 1024", len(diskData), err)
	}

	// 2. Giant single line (> maxRollingBytes) ending with '\n' must NOT yield empty tail.
	giantArtifactDir := filepath.Join(t.TempDir(), "giant-artifacts")
	if err := os.MkdirAll(giantArtifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	giant := newEnvExecOutputBuffer(20, 512, 64*1024, giantArtifactDir)
	giant.append([]byte(strings.Repeat("X", 2048) + "TAIL_MARKER\n"))
	giant.finish()
	giantOut := giant.finalize()
	if !strings.Contains(giantOut, "TAIL_MARKER") {
		t.Fatalf("giant single line with trailing newline lost tail:\n%s", giantOut)
	}
	if !strings.Contains(giantOut, "Showing last ") || !strings.Contains(giantOut, "Full output archived on Core as pi-control-") {
		t.Fatalf("giant single line footer unexpected:\n%s", giantOut)
	}
	if len(giantOut) > 512 {
		t.Fatalf("giant single line output exceeded maxBytes 512: got %d", len(giantOut))
	}
}

type fakeWithSourceSwitcher struct {
	gotEnvID  string
	gotCWD    string
	gotSource string
}

func (f *fakeWithSourceSwitcher) SwitchEnvironmentWithSource(_ context.Context, envID, cwd, source string) (agent.EnvironmentChangeResult, error) {
	f.gotEnvID = envID
	f.gotCWD = cwd
	f.gotSource = source
	return agent.EnvironmentChangeResult{State: "accepted", EnvironmentID: envID, CWD: cwd}, nil
}

type fakeBasicSwitcher struct {
	gotEnvID string
	gotCWD   string
}

func (f *fakeBasicSwitcher) SwitchEnvironment(_ context.Context, envID, cwd string) (agent.EnvironmentChangeResult, error) {
	f.gotEnvID = envID
	f.gotCWD = cwd
	return agent.EnvironmentChangeResult{State: "completed", EnvironmentID: envID, CWD: cwd}, nil
}

func TestSwitchSessionEnvironmentSourcePreference(t *testing.T) {
	ctx := context.Background()

	withSource := &fakeWithSourceSwitcher{}
	res, err := switchSessionEnvironment(ctx, withSource, "gpu-1", "/work")
	if err != nil || res.State != "accepted" || withSource.gotEnvID != "gpu-1" || withSource.gotCWD != "/work" || withSource.gotSource != "agent" {
		t.Fatalf("withSource = (%+v, %v), state=%+v", res, err, withSource)
	}

	basic := &fakeBasicSwitcher{}
	res2, err := switchSessionEnvironment(ctx, basic, "ssh-1", "/srv")
	if err != nil || res2.State != "completed" || basic.gotEnvID != "ssh-1" || basic.gotCWD != "/srv" {
		t.Fatalf("basic = (%+v, %v), state=%+v", res2, err, basic)
	}
}
