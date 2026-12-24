package terminal

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestOperationsNeverCreateAnImplicitTerminal(t *testing.T) {
	resolved := false
	s := New(Options{Resolve: func() (Defaults, error) {
		resolved = true
		return Defaults{}, errors.New("unexpected terminal startup")
	}})
	ctx := context.Background()
	for _, action := range []Action{Run, Read, Write, Interrupt, Close, Resize} {
		for _, id := range []string{"", " \t\n"} {
			request := Request{Action: action, ID: id, Command: "echo unexpected", Input: "unexpected\n", Cols: 80, Rows: 24}
			if _, err := s.Do(ctx, request, Agent); err == nil || !strings.Contains(err.Error(), "id is required") {
				t.Errorf("Agent %s with ID %q = %v, want missing ID error", action, id, err)
			}
			if _, err := s.View(ctx, request); err == nil || !strings.Contains(err.Error(), "id is required") {
				t.Errorf("surface %s with ID %q = %v, want missing ID error", action, id, err)
			}
		}
	}
	if _, err := s.Do(ctx, Request{Action: Run, ID: "missing", Command: "echo unexpected"}, Agent); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown ID = %v, want ErrNotFound", err)
	}
	listed, err := s.Do(ctx, Request{Action: List}, Agent)
	if err != nil || resolved || len(listed.Terminals) != 0 {
		t.Fatalf("invalid operations started a terminal: resolved=%t, terminals=%v, error=%v", resolved, listed.Terminals, err)
	}
}

func TestTerminalOverlaySeparatesUserAndAgentMetadata(t *testing.T) {
	cfg := map[string]string{"KEEP": "value", "OVERRIDE": "old", "PI_MODEL": "stale", "PI_SESSION_TOKEN": "secret"}
	overlay := map[string]string{"OVERRIDE": "new", "PI_SESSION_ID": "sess-1", "PI_EXECUTABLE": "/bin/pi-go", "PI_SESSION_TOKEN": "secret"}
	for _, remote := range []bool{true, false} {
		entries := terminalOverlay(cfg, overlay, false, remote)
		values := map[string]string{}
		for _, entry := range entries {
			k, v, _ := strings.Cut(entry, "=")
			values[k] = v
		}
		if values["KEEP"] != "value" || values["OVERRIDE"] != "new" || values["PI_MODEL"] != "" || values["PI_SESSION_ID"] != "sess-1" {
			t.Fatalf("unexpected metadata %v", values)
		}
		if (values["PI_SESSION_TOKEN"] == "secret") == remote || (values["PI_EXECUTABLE"] != "") == remote {
			t.Fatalf("unexpected Core metadata for remote=%t: %v", remote, values)
		}
	}
}

func TestValidateRejectsInvalidEnvironment(t *testing.T) {
	s := New(Options{})
	for _, env := range []map[string]string{
		{"": "value"},
		{"BAD=KEY": "value"},
		{"BAD\x00KEY": "value"},
		{"KEY": "bad\x00value"},
	} {
		if _, err := s.Do(context.Background(), Request{Action: Open, Environment: env}, Agent); err == nil {
			t.Fatalf("expected validation error for environment %v", env)
		}
	}
}
