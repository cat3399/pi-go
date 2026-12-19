package protocolv1

import (
	"encoding/json"
	"testing"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
	"github.com/cat3399/pi-go/internal/terminal"
)

func TestSwitchEnvironmentCommandDecodeAndResultEncode(t *testing.T) {
	cmd, err := DecodeCommand([]byte(`{"type":"switch_environment","environmentId":"gpu-1","cwd":"/workspace/app"}`), agent.InputRPC)
	if err != nil {
		t.Fatalf("DecodeCommand: %v", err)
	}
	sw, ok := cmd.(application.SwitchEnvironmentCommand)
	if !ok || sw.EnvironmentID != "gpu-1" || sw.CWD != "/workspace/app" {
		t.Fatalf("decoded = %#v", cmd)
	}

	// Optional cwd is allowed.
	cmdNoCWD, err := DecodeCommand([]byte(`{"type":"switch_environment","environmentId":"local"}`), agent.InputRPC)
	if err != nil {
		t.Fatalf("DecodeCommand(no cwd): %v", err)
	}
	swNoCWD := cmdNoCWD.(application.SwitchEnvironmentCommand)
	if swNoCWD.EnvironmentID != "local" || swNoCWD.CWD != "" {
		t.Fatalf("decoded no cwd = %#v", swNoCWD)
	}

	// Missing or invalid environmentId rejected.
	if _, err := DecodeCommand([]byte(`{"type":"switch_environment"}`), agent.InputRPC); err == nil {
		t.Fatal("expected error for missing environmentId")
	}
	if _, err := DecodeCommand([]byte(`{"type":"switch_environment","environmentId":"bad/id"}`), agent.InputRPC); err == nil {
		t.Fatal("expected error for invalid environmentId")
	}

	data, present, err := EncodeResult(application.SwitchEnvironmentResult{
		Result: agent.EnvironmentChangeResult{
			State:         "completed",
			EnvironmentID: "gpu-1",
			CWD:           "/workspace/app",
		},
	})
	if err != nil || !present {
		t.Fatalf("EncodeResult = (%#v, %v, %v)", data, present, err)
	}
	encoded := data.(map[string]any)
	if encoded["state"] != "completed" || encoded["environmentId"] != "gpu-1" || encoded["cwd"] != "/workspace/app" {
		t.Fatalf("encoded SwitchEnvironmentResult = %#v", encoded)
	}
}

func TestStateLiveSnapshotTerminalAndEnvironmentEventsEncodeEnvFields(t *testing.T) {
	stateWire := EncodeState(application.State{
		SessionID:           "sess-1",
		EnvironmentID:       "local",
		CWD:                 "/local/proj",
		ActiveEnvironmentID: "gpu-1",
		ActiveCWD:           "/remote/proj",
	})
	if stateWire["environmentId"] != "local" || stateWire["activeEnvironmentId"] != "gpu-1" || stateWire["activeCwd"] != "/remote/proj" {
		t.Fatalf("EncodeState env fields = %#v", stateWire)
	}

	// Empty env fields default cleanly to local / CWD.
	defaultState := EncodeState(application.State{SessionID: "sess-2", CWD: "/local/proj"})
	if defaultState["environmentId"] != "local" || defaultState["activeEnvironmentId"] != "local" || defaultState["activeCwd"] != "/local/proj" {
		t.Fatalf("EncodeState defaults = %#v", defaultState)
	}

	// LiveSnapshot includes active env fields.
	live, err := EncodeLiveSnapshot(application.LiveSnapshot{
		SessionID:           "sess-1",
		EnvironmentID:       "local",
		ActiveEnvironmentID: "gpu-1",
		ActiveCWD:           "/remote/proj",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	liveState := live["state"].(map[string]any)
	if liveState["environmentId"] != "local" || liveState["activeEnvironmentId"] != "gpu-1" || liveState["activeCwd"] != "/remote/proj" {
		t.Fatalf("EncodeLiveSnapshot state = %#v", liveState)
	}

	// TerminalResult projects environmentId.
	termData, present, err := EncodeResult(application.TerminalResult{
		Result: terminal.Result{
			Terminal: &terminal.Info{ID: "t1", EnvironmentID: "gpu-1", CWD: "/remote/proj", State: "running"},
		},
	})
	if err != nil || !present {
		t.Fatalf("EncodeResult(TerminalResult) = (%#v, %v, %v)", termData, present, err)
	}
	termWire := termData.(map[string]any)["terminal"].(map[string]any)
	if termWire["environmentId"] != "gpu-1" {
		t.Fatalf("terminal wire = %#v", termWire)
	}

	// EnvironmentChangedEvent & ProjectCatalogEvent encoding.
	envEv, err := EncodeEvent(application.Event{
		Sequence: 7,
		Value: application.EnvironmentChangedEvent{
			Change: env.EventStatusChanged,
			EnvID:  "gpu-1",
			Info:   env.Info{ID: "gpu-1", Driver: env.DriverWorker, Status: env.StatusOnline},
		},
	})
	if err != nil {
		t.Fatalf("EncodeEvent(EnvironmentChangedEvent): %v", err)
	}
	raw, _ := json.Marshal(envEv)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["type"] != "environment_changed" || decoded["change"] != "status_changed" || decoded["envId"] != "gpu-1" {
		t.Fatalf("encoded env event = %s", raw)
	}

	projEv, err := EncodeEvent(application.Event{
		Sequence: 8,
		Value: application.ProjectCatalogEvent{
			Change:        application.ProjectAdded,
			EnvironmentID: "gpu-1",
			Path:          "/remote/proj",
		},
	})
	if err != nil {
		t.Fatalf("EncodeEvent(ProjectCatalogEvent): %v", err)
	}
	projMap := projEv.(map[string]any)
	if projMap["environmentId"] != "gpu-1" || projMap["path"] != "/remote/proj" {
		t.Fatalf("encoded project event = %#v", projMap)
	}
}
