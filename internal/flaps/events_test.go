package flaps

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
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
// mudflaps does not have), a count of 0 included.
func TestExitEventOnTheWire(t *testing.T) {
	at := time.Date(2025, 1, 1, 1, 0, 0, 341_000_000, time.FixedZone("", 3600))
	exit := MachineEvent{ID: "a", Type: EventExit, Status: "stopped", Source: EventSourceFlyd, Timestamp: 1,
		Request: ExitRequest(ExitEvent{Restarting: true, ExitCode: 42}, at, 3)}
	want := `{"id":"a","type":"exit","status":"stopped","source":"flyd","timestamp":1,"request":{"exit_event":{` +
		`"requested_stop":false,"restarting":true,"guest_exit_code":0,"guest_signal":-1,"guest_error":"","exit_code":42,` +
		`"signal":-1,"error":"","oom_killed":false,"exited_at":"2025-01-01T00:00:00.341Z"},"restart_count":3}}`
	if raw, err := json.Marshal(exit); err != nil || string(raw) != want {
		t.Fatalf("exit = %s, %v\nwant %s", raw, err, want)
	}
	if raw, err := json.Marshal(ExitRequest(ExitEvent{}, at, 0)); err != nil || !strings.HasSuffix(string(raw), `,"restart_count":0}`) {
		t.Fatalf("first exit = %s, %v; want a count of 0", raw, err)
	}
}

// TestRequestsOnTheWire: each type of event has the request of Fly's, as
// captured on 2026-12-21 and 2026-12-22 (but for rootfs_usage).
func TestRequestsOnTheWire(t *testing.T) {
	at := time.UnixMilli(1)
	reason := ""
	for want, ev := range map[string]MachineEvent{
		`"type":"launch","status":"pending","source":"flyd","timestamp":1}`:                                                                          NewEvent(at, EventLaunch, EventStatusPending, nil),
		`"type":"launch","status":"created","source":"user","timestamp":1}`:                                                                          RequestEvent(at, EventLaunch, "created", nil),
		`"type":"promote","status":"pending","source":"flyd","timestamp":1,"request":{"previous_version":"","previous_local_version":""}}`:           PromoteEvent(at, EventStatusPending, ""),
		`"type":"promote","status":"created","source":"flyd","timestamp":1,"request":{"previous_version":"v1","previous_local_version":""}}`:         PromoteEvent(at, "created", "v1"),
		`"type":"start","status":"started","source":"flyd","timestamp":1,"request":{}}`:                                                              StartedEvent(at),
		`"type":"stop","status":"stopping","source":"user","timestamp":1,"request":{"reason":""}}`:                                                   RequestEvent(at, EventStop, "stopping", &EventRequest{Reason: &reason}),
		`"type":"update","status":"replacing","source":"user","timestamp":1,"request":{"new_version":"v2","persist_rootfs":"PERSIST_ROOTFS_NEVER"}}`: UpdateRequestEvent(at, "v2"),
	} {
		if raw, err := json.Marshal(ev); err != nil || string(raw) != `{"id":"",`+want {
			t.Errorf("event = %s, %v\nwant %s", raw, err, want)
		}
	}
}

// TestAddEventNamesInOrder: ids sort events as they were recorded, those of one
// millisecond included, as Fly's do; clients order a history by time and id.
func TestAddEventNamesInOrder(t *testing.T) {
	m := Machine{InstanceID: "v1"}
	for _, ms := range []int64{1000, 1000, 1000, 1001, 5000, 5000} {
		m.AddEvent(MachineEvent{Type: EventStart, Timestamp: ms})
	}
	for i := 1; i < len(m.Events); i++ {
		if newer, older := m.Events[i-1].ID, m.Events[i].ID; newer <= older || len(older) != 26 {
			t.Fatalf("event ids, newest first: %s then %s, want them in order", newer, older)
		}
	}
}

// TestAddRequestedExit: a stop or a restart ends the process of a machine that
// runs, or is suspended, and of no other.
func TestAddRequestedExit(t *testing.T) {
	at := time.UnixMilli(1)
	exit := func() MachineEvent {
		return NewEvent(at, EventExit, "stopped", ExitRequest(ExitEvent{RequestedStop: true}, at, 0))
	}
	stop := RequestEvent(at, EventStop, "stopping", nil)
	metadata := NewEvent(at, EventMetadataUpdate, "stopping", nil)
	for name, c := range map[string]struct {
		events          []MachineEvent
		exits, detailed bool
	}{
		"started":            {[]MachineEvent{StartedEvent(at), stop}, true, true},
		"suspended":          {[]MachineEvent{NewEvent(at, EventSuspension, "suspended", nil), stop}, true, true},
		"stopped by a proxy": {[]MachineEvent{StartedEvent(at)}, true, false},
		"asked twice":        {[]MachineEvent{StartedEvent(at), stop, stop}, true, true},
		"already stopped":    {[]MachineEvent{StartedEvent(at), exit(), stop}, false, false},
		"never started":      {[]MachineEvent{RequestEvent(at, EventLaunch, "created", nil), stop}, false, false},
		"no events":          {nil, false, false},
		"metadata since":     {[]MachineEvent{StartedEvent(at), stop, metadata}, true, true},
		"only requests left": {slices.Repeat([]MachineEvent{stop}, MaxMachineEvents), false, false},
		"only metadata left": {slices.Repeat([]MachineEvent{metadata}, MaxMachineEvents), true, false},
	} {
		var m Machine
		for _, ev := range c.events {
			m.AddEvent(ev)
		}
		m.AddRequestedExit(exit())
		if got := len(m.Events) > 0 && m.Events[0].Type == EventExit; got != c.exits {
			t.Errorf("%s: an exit recorded = %v, want %v", name, got, c.exits)
		} else if got && (m.Events[0].Request != nil) != c.detailed {
			t.Errorf("%s: exit = %+v, want its detail: %v", name, m.Events[0], c.detailed)
		}
	}
}

// TestLaunchEvents: an update's version has its launch events before it is the
// machine's, and adding them to the machine keeps their ids.
func TestLaunchEvents(t *testing.T) {
	at := time.UnixMilli(7000)
	m := Machine{InstanceID: "v1"}
	m.AddEvent(UpdateRequestEvent(at, "v2"))
	launched := m.LaunchEvents(at, "v2")
	if len(m.Events) != 1 || len(launched) != 2 || launched[0].Status != EventStatusPending || launched[1].Status != "created" ||
		launched[0].ID <= m.Events[0].ID || launched[1].ID <= launched[0].ID {
		t.Fatalf("launch events = %+v after %+v, want pending then created", launched, m.Events)
	}
	m.InstanceID = "v2"
	for _, ev := range launched {
		m.AddEvent(ev)
	}
	if got := m.VersionEvents(); len(got) != 2 || got[0].ID != launched[1].ID || got[1].ID != launched[0].ID {
		t.Fatalf("events of v2 = %+v, want the launch's", got)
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
		"metadata since":           {StateStopped, []MachineEvent{exit(true), {Type: EventMetadataUpdate}}, true},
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
// most MaxInlineEvents events, as Fly's 5, only of its version and without
// saying which it is, and encoding it leaves the machine as it was.
func TestMachineJSONCarriesTheNewestEvents(t *testing.T) {
	m := Machine{InstanceID: "v1"}
	m.AddEvent(MachineEvent{ID: "old", Type: EventStart})
	m.InstanceID = "v2"
	m.AddEvent(MachineEvent{ID: "new", Type: EventLaunch})
	if raw, err := json.Marshal(m); err != nil || !strings.Contains(string(raw), `"id":"new"`) || strings.Contains(string(raw), `"id":"old"`) {
		t.Fatalf("machine = %s, %v; want only the events of its version", raw, err)
	}
	m.Events = nil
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
	if len(got.Events) != 5 || got.Events[0]["id"] != fmt.Sprint(MaxInlineEvents+4) {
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
