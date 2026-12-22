package flaps

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestAddEventKeepsNewestFirstAndBounded(t *testing.T) {
	var m Machine
	for i := range MaxMachineEvents + 5 {
		m.AddEvent(MachineEvent{ID: fmt.Sprint(i), Type: EventStart})
	}
	if len(m.Events) != MaxMachineEvents {
		t.Fatalf("kept %d events, want %d", len(m.Events), MaxMachineEvents)
	}
	if m.Events[0].ID != fmt.Sprint(MaxMachineEvents+4) || m.Events[MaxMachineEvents-1].ID != "5" {
		t.Fatalf("events = %v…%v, want the newest first and the oldest dropped", m.Events[0], m.Events[MaxMachineEvents-1])
	}
}

// TestVersionEvents: each event belongs to the version the machine had when it
// was recorded, and only those of the current one are listed.
func TestVersionEvents(t *testing.T) {
	m := Machine{InstanceID: "v1"}
	if got := m.VersionEvents(); got == nil || len(got) != 0 {
		t.Fatalf("events of a new machine = %#v, want an empty list", got)
	}
	m.AddEvent(MachineEvent{ID: "a"})
	m.InstanceID = "v2"
	if got := m.VersionEvents(); len(got) != 0 {
		t.Fatalf("events right after an update = %+v, want none", got)
	}
	m.AddEvent(MachineEvent{ID: "b"})
	m.AddEvent(MachineEvent{ID: "c"})
	if got := m.VersionEvents(); len(got) != 2 || got[0].ID != "c" || got[1].ID != "b" {
		t.Fatalf("events of v2 = %+v, want c then b", got)
	}
	if len(m.Events) != 3 {
		t.Fatalf("the machine keeps %d events, want all 3", len(m.Events))
	}
}

// TestExitEventOnTheWire: an exit carries its detail in Fly's shape, as
// captured from a crash loop on 2026-12-18 (but for rootfs_usage, which
// mudflaps does not have), and other events carry none.
func TestExitEventOnTheWire(t *testing.T) {
	exit := MachineEvent{ID: "a", Type: EventExit, Status: "stopped", Source: EventSourceFlyd, Timestamp: 1, Request: &EventRequest{
		ExitEvent:    &ExitEvent{Restarting: true, GuestSignal: -1, ExitCode: 42, Signal: -1, ExitedAt: "2025-01-01T00:00:00.341Z"},
		RestartCount: 3,
	}}
	want := `{"id":"a","type":"exit","status":"stopped","source":"flyd","timestamp":1,"request":{"exit_event":{` +
		`"requested_stop":false,"restarting":true,"guest_exit_code":0,"guest_signal":-1,"guest_error":"","exit_code":42,` +
		`"signal":-1,"error":"","oom_killed":false,"exited_at":"2025-01-01T00:00:00.341Z"},"restart_count":3}}`
	if raw, err := json.Marshal(exit); err != nil || string(raw) != want {
		t.Fatalf("exit = %s, %v\nwant %s", raw, err, want)
	}
	if raw, err := json.Marshal(MachineEvent{ID: "a", Type: EventStart}); err != nil || strings.Contains(string(raw), "request") {
		t.Fatalf("start = %s, %v; want no request", raw, err)
	}
}

// TestAwaitingRestart: only a stopped machine whose last event is an exit its
// restart policy answers awaits a restart.
func TestAwaitingRestart(t *testing.T) {
	exit := func(restarting bool) MachineEvent {
		return MachineEvent{Type: EventExit, Request: &EventRequest{ExitEvent: &ExitEvent{Restarting: restarting}}}
	}
	for name, c := range map[string]struct {
		state  MachineState
		events []MachineEvent
		want   bool
	}{
		"in the pause":             {StateStopped, []MachineEvent{exit(true)}, true},
		"no policy":                {StateStopped, []MachineEvent{exit(false)}, false},
		"unknown exit":             {StateStopped, []MachineEvent{{Type: EventExit}}, false},
		"being started":            {StateStarting, []MachineEvent{exit(true)}, false},
		"stopped since":            {StateStopped, []MachineEvent{exit(true), {Type: EventStop}}, false},
		"no events (never booted)": {StateStopped, nil, false},
	} {
		m := Machine{State: c.state}
		for _, ev := range c.events {
			m.AddEvent(ev)
		}
		if got := m.AwaitingRestart(); got != c.want {
			t.Fatalf("%s: AwaitingRestart = %v, want %v", name, got, c.want)
		}
	}
}

// TestMachineJSONCarriesTheNewestEvents: a machine read on its own carries at
// most MaxInlineEvents events, without the version they belong to, and
// encoding it leaves the machine as it was.
func TestMachineJSONCarriesTheNewestEvents(t *testing.T) {
	m := Machine{InstanceID: "v1"}
	for i := range MaxInlineEvents + 5 {
		m.AddEvent(MachineEvent{ID: fmt.Sprint(i), Type: EventStart})
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != MaxInlineEvents || got.Events[0]["id"] != fmt.Sprint(MaxInlineEvents+4) {
		t.Fatalf("%d events on the wire, the first %v; want the newest %d", len(got.Events), got.Events[0], MaxInlineEvents)
	}
	for _, name := range []string{"version", "Version"} {
		if v, ok := got.Events[0][name]; ok {
			t.Fatalf("event = %v, its %s (%v) is not on the wire", got.Events[0], name, v)
		}
	}
	if len(m.Events) != MaxInlineEvents+5 {
		t.Fatalf("encoding left the machine %d events, want %d", len(m.Events), MaxInlineEvents+5)
	}
}
