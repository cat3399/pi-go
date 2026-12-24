package artifact

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoundedStreamDoesNotRetainSpilledChunks(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "artifacts"), "pi-control-")
	if err != nil {
		t.Fatal(err)
	}
	stream := NewStream(10, 256, store, 4096)
	defer stream.Close()
	data := bytes.Repeat([]byte("世界"), 4096)
	for i := 0; i < len(data); i += 7 {
		if _, err := stream.Append(data[i:min(i+7, len(data))]); err != nil {
			t.Fatal(err)
		}
		if stream.pending.Len() > 256+3 || len(stream.tail) > 1024 {
			t.Fatalf("unbounded capture: %d, %d", stream.pending.Len(), len(stream.tail))
		}
	}
	if _, err := stream.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if stream.Complete() || !stream.Capped() || stream.pending.Cap() != 0 {
		t.Fatal("partial output reported as complete or retained in memory")
	}
	content, err := os.ReadFile(stream.Path())
	if err != nil || !bytes.Equal(content, data[:4096]) {
		t.Fatalf("wrong spill prefix: len=%d err=%v", len(content), err)
	}
	if tail, partial := stream.Tail(); !partial || !strings.HasSuffix(tail, "世界") {
		t.Fatalf("wrong tail: %q", tail)
	}
}

func TestLiveOnlyStreamNeverSpills(t *testing.T) {
	s := NewStream(10, 64, nil, 0)
	for range 3000 {
		if _, err := s.Append([]byte("line\n")); err != nil {
			t.Fatal(err)
		}
	}
	if s.pending.Cap() != 0 || s.Path() != "" || s.TotalLines() != 3000 || !s.Truncated() {
		t.Fatal("unexpected live-only capture")
	}
}
