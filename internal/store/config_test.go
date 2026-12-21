package store

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/intentius/mudflaps/internal/flaps"
)

// configWithExtra builds a config carrying unmodelled members at every level
// that keeps them.
func configWithExtra() *flaps.MachineConfig {
	raw := func(v string) json.RawMessage { return json.RawMessage(v) }
	return &flaps.MachineConfig{
		Image:   "nginx",
		Extra:   flaps.Extra{"stop_config": raw(`{"signal":"SIGTERM"}`)},
		Guest:   &flaps.MachineGuest{CPUs: 1, Extra: flaps.Extra{"kernel_args": raw(`["quiet"]`)}},
		Restart: &flaps.Restart{Policy: "always", Extra: flaps.Extra{"gpu_bid_price": raw(`1`)}},
		Services: []flaps.Service{{
			InternalPort: 80,
			Extra:        flaps.Extra{"autostop": raw(`"off"`)},
			Ports:        []flaps.Port{{Port: 443, Extra: flaps.Extra{"force_https": raw(`true`)}}},
		}},
		Mounts: []flaps.MachineMount{{Volume: "vol_1", Path: "/data", Extra: flaps.Extra{"add_size_percent": raw(`10`)}}},
	}
}

// scribble mutates every Extra of a config in place: raw bytes and map entries.
func scribble(c *flaps.MachineConfig) {
	extras := []flaps.Extra{c.Extra, c.Guest.Extra, c.Restart.Extra, c.Services[0].Extra, c.Services[0].Ports[0].Extra, c.Mounts[0].Extra}
	for _, e := range extras {
		for k := range e {
			e[k][0] = 'X'
		}
		e["scribbled"] = json.RawMessage(`1`)
	}
}

// TestMachineConfigExtraIsNotAliased extends the copy-on-read guarantee to the
// unmodelled config members: neither the caller's input nor a returned copy
// shares an Extra map or its raw bytes with the stored machine.
func TestMachineConfigExtraIsNotAliased(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	in := flaps.Machine{ID: "m1", State: flaps.StateCreating, Config: configWithExtra()}
	created, err := s.CreateMachine("demo", in)
	if err != nil {
		t.Fatalf("CreateMachine: %v", err)
	}
	scribble(in.Config)
	scribble(created.Config)

	got, err := s.GetMachine("demo", "m1")
	if err != nil {
		t.Fatalf("GetMachine: %v", err)
	}
	gotJSON, err := json.Marshal(got.Config)
	if err != nil {
		t.Fatalf("Marshal stored config: %v", err)
	}
	wantJSON, _ := json.Marshal(configWithExtra())
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("stored config was mutated through a copy\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
}

// TestVolumeAttachmentFollowsMounts: a volume's attached_machine_id follows the
// mounts of the machine that holds it, through create, update and removal.
func TestVolumeAttachmentFollowsMounts(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	for _, id := range []string{"vol_a", "vol_b"} {
		if _, err := s.CreateVolume("demo", flaps.Volume{ID: id}); err != nil {
			t.Fatalf("CreateVolume: %v", err)
		}
	}
	holder := func(volID string) string {
		t.Helper()
		v, err := s.GetVolume("demo", volID)
		if err != nil {
			t.Fatalf("GetVolume: %v", err)
		}
		if v.AttachedMachine == nil {
			return ""
		}
		return *v.AttachedMachine
	}
	mounting := func(vols ...string) *flaps.MachineConfig {
		c := &flaps.MachineConfig{Image: "nginx"}
		for _, v := range vols {
			c.Mounts = append(c.Mounts, flaps.MachineMount{Volume: v, Path: "/" + v})
		}
		return c
	}

	if _, err := s.CreateMachine("demo", flaps.Machine{ID: "m1", Config: mounting("vol_a", "vol_missing")}); err != nil {
		t.Fatalf("CreateMachine: %v", err)
	}
	if holder("vol_a") != "m1" || holder("vol_b") != "" {
		t.Fatalf("after create: vol_a=%q vol_b=%q, want m1 and free", holder("vol_a"), holder("vol_b"))
	}

	// An update that swaps the mount moves the attachment.
	if _, err := s.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.Config = mounting("vol_b")
		return nil
	}); err != nil {
		t.Fatalf("UpdateMachine: %v", err)
	}
	if holder("vol_a") != "" || holder("vol_b") != "m1" {
		t.Fatalf("after update: vol_a=%q vol_b=%q, want free and m1", holder("vol_a"), holder("vol_b"))
	}

	// A second machine cannot mount a held volume: neither at creation…
	var held *VolumeHeldError
	if _, err := s.CreateMachine("demo", flaps.Machine{ID: "m2", Config: mounting("vol_b")}); !errors.As(err, &held) ||
		held.VolumeID != "vol_b" || held.MachineID != "m1" {
		t.Fatalf("CreateMachine m2 mounting vol_b = %v, want a VolumeHeldError naming vol_b and m1", err)
	}
	if _, err := s.GetMachine("demo", "m2"); !errors.Is(err, ErrMachineNotFound) {
		t.Fatalf("a refused create stored m2: %v", err)
	}
	// …nor by an update, which is undone whole.
	if _, err := s.CreateMachine("demo", flaps.Machine{ID: "m3", Config: mounting()}); err != nil {
		t.Fatalf("CreateMachine m3: %v", err)
	}
	if _, err := s.UpdateMachine("demo", "m3", func(m *flaps.Machine) error {
		m.Config = mounting("vol_b")
		m.InstanceID = "CHANGED"
		return nil
	}); !errors.As(err, &held) {
		t.Fatalf("UpdateMachine m3 mounting vol_b = %v, want a VolumeHeldError", err)
	}
	if m3, _ := s.GetMachine("demo", "m3"); m3.InstanceID == "CHANGED" || len(m3.Config.Mounts) != 0 {
		t.Fatalf("a refused update left changes behind: %+v", m3)
	}
	if holder("vol_b") != "m1" {
		t.Fatalf("vol_b holder = %q, want m1 to keep it", holder("vol_b"))
	}
	// A state change of a machine that mounted the volume before is not
	// re-checked.
	if _, err := s.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.State = flaps.StateStopped
		return nil
	}); err != nil {
		t.Fatalf("state change of the holder: %v", err)
	}

	// Removing the machine releases its volumes.
	if err := s.DeleteMachine("demo", "m1"); err != nil {
		t.Fatalf("DeleteMachine: %v", err)
	}
	if holder("vol_b") != "" {
		t.Fatalf("vol_b holder after removing m1 = %q, want free", holder("vol_b"))
	}
}

// TestVolumeInitializedOnceItsMachineStarts: a volume is initialized when a
// machine that has it attached is started, not before, and stays so after the
// machine is gone; a volume the machine does not mount is left alone.
func TestVolumeInitializedOnceItsMachineStarts(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	for _, id := range []string{"vol_a", "vol_b"} {
		if _, err := s.CreateVolume("demo", flaps.Volume{ID: id}); err != nil {
			t.Fatalf("CreateVolume: %v", err)
		}
	}
	initialized := func(volID string) bool {
		t.Helper()
		v, err := s.GetVolume("demo", volID)
		if err != nil {
			t.Fatalf("GetVolume: %v", err)
		}
		return v.Initialized
	}
	config := &flaps.MachineConfig{Image: "nginx", Mounts: []flaps.MachineMount{{Volume: "vol_a", Path: "/data"}}}
	if _, err := s.CreateMachine("demo", flaps.Machine{ID: "m1", State: flaps.StateCreated, Config: config}); err != nil {
		t.Fatalf("CreateMachine: %v", err)
	}
	if initialized("vol_a") {
		t.Fatal("vol_a is initialized before its machine started")
	}
	for _, state := range []flaps.MachineState{flaps.StateStarting, flaps.StateStarted} {
		if err := s.SetMachineState("demo", "m1", state, flaps.MachineEvent{Type: flaps.EventStart}); err != nil {
			t.Fatalf("SetMachineState %s: %v", state, err)
		}
		if got, want := initialized("vol_a"), state == flaps.StateStarted; got != want {
			t.Fatalf("vol_a initialized with the machine %s = %v, want %v", state, got, want)
		}
	}
	if initialized("vol_b") {
		t.Fatal("vol_b, which no machine mounts, is initialized")
	}
	if err := s.DeleteMachine("demo", "m1"); err != nil {
		t.Fatalf("DeleteMachine: %v", err)
	}
	if !initialized("vol_a") {
		t.Fatal("vol_a is no longer initialized once its machine is gone")
	}
}
