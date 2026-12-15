package main

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadSSECursorPreservesEpochAndDropsInterruptedFrame(t *testing.T) {
	input := strings.NewReader("id: epochOne:99\ndata: one\n\nid: epochTwo:1\ndata: reset\n\nid: epochTwo:2\ndata: interrupted")
	var ids, values []string
	err := readSSECursor(input, func(id, data string) error { ids = append(ids, id); values = append(values, data); return nil })
	if err != io.EOF || len(ids) != 2 || ids[0] != "epochOne:99" || ids[1] != "epochTwo:1" || values[1] != "reset" {
		t.Fatalf("SSE resume positions = %v %v %v", ids, values, err)
	}
	stream := &remoteEventStream{readCursor: ids[0]}
	stream.setOpaqueCursor(ids[1])
	if stream.opaqueCursor() != "epochTwo:1" {
		t.Fatal("cursor cannot follow a new stream with a lower sequence")
	}
	url, err := remoteReadEventsURL("https://example.com/prefix", stream.opaqueCursor(), `["selected"]`)
	if err != nil || url.Path != "/prefix/api/v1/events" || url.Query().Get("cursor") != "epochTwo:1" || url.Query().Get("sessions") != `["selected"]` {
		t.Fatalf("reconnect URL = %v %v", url, err)
	}
}

func TestRemoteEventCoalescerCoalescesBurstAndPreservesOrder(t *testing.T) {
	var mu sync.Mutex
	var emitted []string
	now := time.Unix(1000, 0)
	coalescer := newRemoteEventCoalescer(30*time.Millisecond, func(data string) {
		mu.Lock()
		emitted = append(emitted, data)
		mu.Unlock()
	})
	coalescer.now = func() time.Time { return now }

	msgUpdate := func(seq int, text string) string {
		return fmt.Sprintf(`{"sequence":%d,"sessionId":"s1","event":{"type":"message_update","messageId":"m1","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}}`, seq, text)
	}
	msgEnd := `{"sequence":9,"sessionId":"s1","event":{"type":"message_end","messageId":"m1"}}`

	// Leading-edge message_update emits immediately.
	u1 := msgUpdate(1, "a")
	u2 := msgUpdate(2, "ab")
	u3 := msgUpdate(3, "abc")
	coalescer.Push(u1)
	coalescer.Push(u2)
	coalescer.Push(u3)

	mu.Lock()
	if len(emitted) != 1 || emitted[0] != u1 {
		mu.Unlock()
		t.Fatalf("after burst expected only leading emit, got %v", emitted)
	}
	mu.Unlock()

	// Non-coalescable message_end flushes latest pending message_update first, then emits itself.
	coalescer.Push(msgEnd)
	coalescer.Close(true)

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 3 || emitted[0] != u1 || emitted[1] != u3 || emitted[2] != msgEnd {
		t.Fatalf("unexpected emitted sequence: %v", emitted)
	}
}

func TestRemoteEventCoalescerBypassesActivityAndNewToolCallsAndFlushesTrailing(t *testing.T) {
	var mu sync.Mutex
	var emitted []string
	done := make(chan struct{}, 8)
	coalescer := newRemoteEventCoalescer(15*time.Millisecond, func(data string) {
		mu.Lock()
		emitted = append(emitted, data)
		mu.Unlock()
		select {
		case done <- struct{}{}:
		default:
		}
	})
	defer coalescer.Close(false)

	u1 := `{"sessionId":"s1","event":{"type":"message_update","messageId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}}`
	u2 := `{"sessionId":"s1","event":{"type":"message_update","messageId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"hi!"}]}}}`
	uTool := `{"sessionId":"s1","event":{"type":"message_update","messageId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"hi!"},{"type":"toolCall","id":"tc1"}]}}}`
	uActivity := `{"sessionId":"s1","event":{"type":"message_update","messageId":"m1","activity":{"phase":"streaming"},"message":{"role":"assistant","content":[{"type":"text","text":"hi!"}]}}}`

	coalescer.Push(u1)
	coalescer.Push(u2)
	// New toolCall block changes the key -> flushes u2 and emits uTool immediately.
	coalescer.Push(uTool)
	// Activity payload bypasses coalescing immediately.
	coalescer.Push(uActivity)

	mu.Lock()
	gotBeforeTrailing := append([]string(nil), emitted...)
	mu.Unlock()
	if len(gotBeforeTrailing) != 4 || gotBeforeTrailing[0] != u1 || gotBeforeTrailing[1] != u2 || gotBeforeTrailing[2] != uTool || gotBeforeTrailing[3] != uActivity {
		t.Fatalf("expected immediate flush on toolCall and activity, got %v", gotBeforeTrailing)
	}

	// Verify trailing timer flush delivers final snapshot after quiet period.
	uNext1 := `{"sessionId":"s1","event":{"type":"message_update","messageId":"m2","message":{"role":"assistant","content":[{"type":"text","text":"1"}]}}}`
	uNext2 := `{"sessionId":"s1","event":{"type":"message_update","messageId":"m2","message":{"role":"assistant","content":[{"type":"text","text":"12"}]}}}`
	coalescer.Push(uNext1)
	coalescer.Push(uNext2)

	deadline := time.After(500 * time.Millisecond)
	for {
		mu.Lock()
		count := len(emitted)
		last := ""
		if count > 0 {
			last = emitted[count-1]
		}
		mu.Unlock()
		if count == 6 && last == uNext2 {
			break
		}
		select {
		case <-done:
		case <-deadline:
			t.Fatalf("timed out waiting for trailing flush, emitted=%d", count)
		}
	}
}

func TestRemoteEventCoalescerCoalescesLiveResourceSnapshotsAndToolUpdates(t *testing.T) {
	var mu sync.Mutex
	var emitted []string
	now := time.Unix(2000, 0)
	coalescer := newRemoteEventCoalescer(30*time.Millisecond, func(data string) {
		mu.Lock()
		emitted = append(emitted, data)
		mu.Unlock()
	})
	coalescer.now = func() time.Time { return now }

	lr1 := `{"sequence":1,"cursor":"e:1","sessionId":"acp-1","event":{"type":"live_resource","snapshotChanged":true}}`
	lr2 := `{"sequence":2,"cursor":"e:2","sessionId":"acp-1","event":{"type":"live_resource","snapshotChanged":true}}`
	lr3 := `{"sequence":3,"cursor":"e:3","sessionId":"acp-1","event":{"type":"live_resource","snapshotChanged":true}}`
	lrControl := `{"sequence":4,"cursor":"e:4","sessionId":"acp-1","event":{"type":"live_resource","agent":{"generation":"g1","state":4,"configuration":1,"queue":0}}}`
	tu1 := `{"sequence":5,"cursor":"e:5","sessionId":"s1","event":{"type":"tool_execution_update","toolCallId":"tc1"}}`
	tu2 := `{"sequence":6,"cursor":"e:6","sessionId":"s1","event":{"type":"tool_execution_update","toolCallId":"tc1"}}`
	opDone := `{"sequence":7,"cursor":"e:7","sessionId":"acp-1","event":{"type":"operation","status":"completed"}}`

	coalescer.Push(lr1)
	coalescer.Push(lr2)
	coalescer.Push(lr3)
	// Versioned control/activity live_resource must flush pending snapshotChanged and emit immediately.
	coalescer.Push(lrControl)
	coalescer.Push(tu1)
	coalescer.Push(tu2)
	coalescer.Push(opDone)
	coalescer.Close(true)

	mu.Lock()
	defer mu.Unlock()
	want := []string{lr1, lr3, lrControl, tu1, tu2, opDone}
	if len(emitted) != len(want) {
		t.Fatalf("emitted count = %d (%v), want %d (%v)", len(emitted), emitted, len(want), want)
	}
	for i := range want {
		if emitted[i] != want[i] {
			t.Fatalf("emitted[%d] = %s, want %s", i, emitted[i], want[i])
		}
	}
}
