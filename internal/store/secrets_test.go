package store

import (
	"errors"
	"maps"
	"math"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
)

// TestSecretValuesStayInMemory: the values reach SecretValues (a copy), as
// sets, bulk updates and deletes left them, while the metadata never carries
// them.
func TestSecretValuesStayInMemory(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	sec, _, err := s.SetSecret("demo", "A", "alpha", "t1")
	if err != nil || sec.Value != nil || sec.Digest == "" {
		t.Fatalf("SetSecret = %+v, %v; want a digest and no value", sec, err)
	}
	b := "beta"
	if _, _, err := s.UpdateSecrets("demo", map[string]*string{"B": &b, "A": nil}, "t2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SetSecret("demo", "C", "gamma", "t3"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteSecret("demo", "C"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateMachine("demo", flaps.Machine{ID: "m1", InstanceID: "I1"}); err != nil {
		t.Fatal(err)
	}
	values, err := s.SecretValues("demo", "m1")
	if err != nil || len(values) != 1 || values["B"] != "beta" {
		t.Fatalf("SecretValues = %v, %v; want {B: beta}", values, err)
	}
	values["B"] = "mutated"
	if again, _ := s.SecretValues("demo", "m1"); again["B"] != "beta" {
		t.Fatal("SecretValues returned the stored map, not a copy")
	}
	if v, err := s.SecretsVersion("demo"); v != 4 || err != nil {
		t.Fatalf("SecretsVersion = %d, %v", v, err)
	}
	if _, err := s.SecretValues("nope", "m1"); !errors.Is(err, ErrAppNotFound) {
		t.Fatalf("SecretValues of a missing app = %v", err)
	}
	if _, err := s.SecretValues("demo", "nope"); !errors.Is(err, ErrMachineNotFound) {
		t.Fatalf("SecretValues of a missing machine = %v", err)
	}
}

// TestSecretValuesBelongToTheVersion: a machine keeps the secrets its version
// was made with, whatever is set, changed or deleted later, until an update
// makes a new version.
func TestSecretValuesBelongToTheVersion(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	set := func(name, value string) {
		t.Helper()
		if _, _, err := s.SetSecret("demo", name, value, "t"); err != nil {
			t.Fatal(err)
		}
	}
	update := func(fn func(m *flaps.Machine)) {
		t.Helper()
		if _, err := s.UpdateMachine("demo", "m1", func(m *flaps.Machine) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, want map[string]string) {
		t.Helper()
		if got, err := s.SecretValues("demo", "m1"); err != nil || !maps.Equal(got, want) {
			t.Fatalf("%s: values = %v, %v; want %v", when, got, err, want)
		}
	}

	set("A", "a1")
	set("B", "b1")
	if _, err := s.CreateMachine("demo", flaps.Machine{ID: "m1", InstanceID: "I1", State: flaps.StateCreated}); err != nil {
		t.Fatal(err)
	}
	born := map[string]string{"A": "a1", "B": "b1"}
	set("A", "a2")
	set("C", "c1")
	if _, err := s.DeleteSecret("demo", "B"); err != nil {
		t.Fatal(err)
	}
	want("after the secrets changed", born)
	update(func(m *flaps.Machine) { m.State = flaps.StateStarted })
	want("after a change of state", born)

	update(func(m *flaps.Machine) { m.InstanceID = "I2" })
	want("with a new version", map[string]string{"A": "a2", "C": "c1"})
	update(func(m *flaps.Machine) { m.InstanceID, m.SkipSecrets = "I3", true })
	want("with a version that skips them", nil)
	update(func(m *flaps.Machine) { m.InstanceID, m.SkipSecrets = "I4", false })
	want("with a version that takes them again", map[string]string{"A": "a2", "C": "c1"})

	if err := s.DeleteMachine("demo", "m1"); err != nil {
		t.Fatal(err)
	}
	if kept := s.apps["demo"].versionSecrets; len(kept) != 0 {
		t.Fatalf("a deleted machine left its values: %v", kept)
	}
}

// TestSetMachineState: the backend helper moves the state, keeps the version
// entry in step and records the event with the new status.
func TestSetMachineState(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	m := flaps.Machine{ID: "m1", State: flaps.StateStarting, InstanceID: "I1",
		Versions: []flaps.MachineVersion{{InstanceID: "I1", State: flaps.StateStarting}}}
	if _, err := s.CreateMachine("demo", m); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineState("demo", "m1", flaps.StateStarted, flaps.MachineEvent{Type: flaps.EventStart}); err != nil {
		t.Fatalf("SetMachineState: %v", err)
	}
	got, _ := s.GetMachine("demo", "m1")
	if got.State != flaps.StateStarted || got.Versions[0].State != flaps.StateStarted ||
		len(got.Events) != 1 || got.Events[0].Status != "started" || got.Events[0].Type != flaps.EventStart {
		t.Fatalf("machine = %+v", got)
	}
	got.Events[0].Type = "mutated"
	if again, _ := s.GetMachine("demo", "m1"); again.Events[0].Type != flaps.EventStart {
		t.Fatal("events aliased between copies")
	}
	if err := s.SetMachineState("demo", "gone", flaps.StateStarted, flaps.MachineEvent{}); !errors.Is(err, ErrMachineNotFound) {
		t.Fatalf("SetMachineState on a missing machine = %v", err)
	}
}

// TestMoveMachineState: the move happens only from the state it names, and an
// event's detail is copied, not shared.
func TestMoveMachineState(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateMachine("demo", flaps.Machine{ID: "m1", InstanceID: "I1", State: flaps.StateStarted,
		Versions: []flaps.MachineVersion{{InstanceID: "I1", State: flaps.StateStarted}}}); err != nil {
		t.Fatal(err)
	}
	exit := flaps.NewEvent(time.UnixMilli(1), flaps.EventExit, "", flaps.ExitRequest(flaps.ExitEvent{ExitCode: 3}, time.UnixMilli(1), 0))
	if err := s.MoveMachineState("demo", "m1", flaps.StateStopped, flaps.StateFailed, exit); !errors.Is(err, ErrMachineMoved) {
		t.Fatalf("move from a state the machine is not in = %v, want ErrMachineMoved", err)
	}
	if m, _ := s.GetMachine("demo", "m1"); m.State != flaps.StateStarted || len(m.Events) != 0 {
		t.Fatalf("a refused move changed the machine: %s %+v", m.State, m.Events)
	}
	if err := s.MoveMachineState("demo", "m1", flaps.StateStarted, flaps.StateStopped, exit); err != nil {
		t.Fatal(err)
	}
	m, _ := s.GetMachine("demo", "m1")
	if m.State != flaps.StateStopped || m.Versions[0].State != flaps.StateStopped || len(m.Events) != 1 || m.Events[0].Status != "stopped" {
		t.Fatalf("moved machine = %s %+v %+v", m.State, m.Versions, m.Events)
	}
	m.Events[0].Request.ExitEvent.ExitCode = 9
	*m.Events[0].Request.RestartCount = 9
	if again, _ := s.GetMachine("demo", "m1"); again.Events[0].Request.ExitEvent.ExitCode != 3 || *again.Events[0].Request.RestartCount != 0 {
		t.Fatal("a returned machine shares its events' detail with the stored one")
	}
	if err := s.MoveMachineState("demo", "gone", flaps.StateStarted, flaps.StateStopped, exit); !errors.Is(err, ErrMachineNotFound) {
		t.Fatalf("move of a missing machine = %v", err)
	}
}

// TestSecretsVersionIsShared: all apps share one secrets version, each change
// moving it by one, and it survives an app deleted and created again.
func TestSecretsVersionIsShared(t *testing.T) {
	s := New()
	for _, app := range []string{"a", "b"} {
		if _, err := s.CreateApp(flaps.App{Name: app}); err != nil {
			t.Fatal(err)
		}
	}
	set := func(app string) uint64 {
		t.Helper()
		_, v, err := s.SetSecret(app, "TOKEN", "x", "t")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if first, other, again := set("a"), set("b"), set("a"); other != first+1 || again != first+2 {
		t.Fatalf("versions = %d, %d, %d; want one count for both apps", first, other, again)
	}
	x := "x"
	if _, v, err := s.UpdateSecrets("b", map[string]*string{"A": &x, "B": &x}, "t"); err != nil || v != 4 {
		t.Fatalf("a batch = version %d, %v; want 4", v, err)
	}
	if v, err := s.DeleteSecret("a", "TOKEN"); err != nil || v != 5 {
		t.Fatalf("a delete = version %d, %v; want 5", v, err)
	}
	for _, app := range []string{"a", "b"} {
		if v, err := s.SecretsVersion(app); err != nil || v != 5 {
			t.Fatalf("SecretsVersion(%s) = %d, %v; want 5", app, v, err)
		}
	}
	if err := s.DeleteApp("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SecretsVersion("a"); !errors.Is(err, ErrAppNotFound) {
		t.Fatalf("SecretsVersion of a deleted app = %v", err)
	}
	if _, err := s.CreateApp(flaps.App{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if v := set("a"); v != 6 {
		t.Fatalf("version in the app created again = %d, want 6", v)
	}
}

// TestSecretsVersionMoves: with a rate the version grows on its own too, and
// the changes come on top.
func TestSecretsVersionMoves(t *testing.T) {
	s := New()
	if _, err := s.CreateApp(flaps.App{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Time{})
	clk.Advance(time.Hour)
	s.MoveSecretsVersion(clk, 8)
	want := func(want uint64) {
		t.Helper()
		if v, err := s.SecretsVersion("a"); err != nil || v != want {
			t.Fatalf("version = %d, %v; want %d", v, err, want)
		}
	}
	want(0)
	clk.Advance(500 * time.Millisecond)
	want(4)
	if _, v, err := s.SetSecret("a", "TOKEN", "x", "t"); err != nil || v != 5 {
		t.Fatalf("SetSecret = version %d, %v; want 5", v, err)
	}
	clk.Advance(100 * time.Millisecond) // four fifths of a version
	want(5)
	clk.Advance(2 * time.Minute)
	want(965)
}

// TestSecretsVersionIn: the time a version takes to come is the time after which
// it is there, and is known only when the version moves on its own.
func TestSecretsVersionIn(t *testing.T) {
	for _, rate := range []float64{0, 0.3, 1, 7.7, 8, 1000} {
		s := New()
		if _, err := s.CreateApp(flaps.App{Name: "a"}); err != nil {
			t.Fatal(err)
		}
		clk := clock.NewFake(time.Time{})
		if rate > 0 {
			s.MoveSecretsVersion(clk, rate)
		}
		clk.Advance(1234567 * time.Microsecond)
		if _, _, err := s.SetSecret("a", "TOKEN", "x", "t"); err != nil {
			t.Fatal(err)
		}
		now, _ := s.SecretsVersion("a")
		if wait, ok := s.SecretsVersionIn(now); !ok || wait != 0 {
			t.Fatalf("rate %v: the version now comes in %s, %v; want at once", rate, wait, ok)
		}
		wait, ok := s.SecretsVersionIn(now + 1000)
		if ok != (rate > 0) {
			t.Fatalf("rate %v: a version ahead comes = %v (in %s)", rate, ok, wait)
		}
		if !ok {
			continue
		}
		clk.Advance(wait - 2*time.Millisecond)
		if v, _ := s.SecretsVersion("a"); v >= now+1000 && rate < 500 {
			t.Fatalf("rate %v: version %d before the %s it takes", rate, v-now, wait)
		}
		clk.Advance(3 * time.Millisecond)
		if v, _ := s.SecretsVersion("a"); v < now+1000 {
			t.Fatalf("rate %v: only %d versions after the %s that 1000 take", rate, v-now, wait)
		}
		if wait, ok := s.SecretsVersionIn(math.MaxUint64); ok {
			t.Fatalf("rate %v: the last version comes in %s, want never", rate, wait)
		}
	}
}
