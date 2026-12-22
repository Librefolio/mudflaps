package flaps

import (
	"encoding/json"
	"fmt"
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
