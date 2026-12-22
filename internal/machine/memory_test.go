package machine

import (
	"context"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

func TestMemoryExecEchoesCommandLine(t *testing.T) {
	_, _, a := newFixture(t)
	cases := []struct {
		req  flaps.MachineExecRequest
		want string
	}{
		{flaps.MachineExecRequest{Command: []string{"echo", "hi"}}, "echo hi\n"},
		// The deprecated single-string cmd wins over command.
		{flaps.MachineExecRequest{Cmd: "ls -l", Command: []string{"ignored"}}, "ls -l\n"},
	}
	for _, c := range cases {
		res, err := a.Exec(context.Background(), "demo", "m1", c.req)
		if err != nil {
			t.Fatalf("Exec(%+v): %v", c.req, err)
		}
		if res.ExitCode != 0 || res.Stdout != c.want || res.Stderr != "" {
			t.Fatalf("Exec(%+v) = %+v, want exit 0 and stdout %q", c.req, res, c.want)
		}
	}
}

func TestMemoryPsReportsInit(t *testing.T) {
	_, _, a := newFixture(t)
	procs, err := a.Ps(context.Background(), "demo", "m1")
	if err != nil {
		t.Fatalf("Ps: %v", err)
	}
	if len(procs) != 1 || procs[0].PID != 1 || procs[0].Command != "/init" || procs[0].ListenSockets == nil {
		t.Fatalf("Ps = %+v, want a single pid-1 /init with an empty socket list", procs)
	}
}

// The memory backend has no resources outside the store, so every resource
// operation succeeds without touching it.
func TestMemoryResourceOpsSucceed(t *testing.T) {
	s, _, a := newFixture(t)
	seed(t, s)
	ctx := context.Background()
	if err := a.Signal(ctx, "demo", "m1", "SIGTERM"); err != nil {
		t.Fatalf("Signal: %v", err)
	}
	if err := a.CreateVolume(ctx, "demo", flaps.Volume{ID: "vol_1"}); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if err := a.DestroyVolume(ctx, "demo", flaps.Volume{ID: "vol_1"}); err != nil {
		t.Fatalf("DestroyVolume: %v", err)
	}
	if err := a.CreateApp(ctx, flaps.App{Name: "other"}); err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	if err := a.DestroyApp(ctx, "demo"); err != nil {
		t.Fatalf("DestroyApp: %v", err)
	}
	if got := stateOf(t, s); got != flaps.StateCreating {
		t.Fatalf("state = %q after resource ops, want it untouched (creating)", got)
	}
}

// TestAdvancerRecordsEvents: a boot records its start and a stop the exit it
// asked for (newest first), with the clock's time; the intermediate creating ->
// starting step records none.
func TestAdvancerRecordsEvents(t *testing.T) {
	s, clk, a := newFixture(t)
	seed(t, s)
	a.Create("demo", "m1")
	clk.Advance(time.Hour)
	if err := setState(s, flaps.StateStopping); err != nil {
		t.Fatal(err)
	}
	a.Stop("demo", "m1", flaps.StopOptions{})
	clk.Advance(time.Hour)

	m, err := s.GetMachine("demo", "m1")
	if err != nil {
		t.Fatalf("GetMachine: %v", err)
	}
	want := []struct{ typ, status string }{{flaps.EventExit, "stopped"}, {flaps.EventStart, "started"}}
	if len(m.Events) != len(want) {
		t.Fatalf("events = %+v, want %v", m.Events, want)
	}
	for i, w := range want {
		ev := m.Events[i]
		if ev.Type != w.typ || ev.Status != w.status || ev.Source != flaps.EventSourceFlyd || ev.ID == "" || ev.Timestamp == 0 {
			t.Fatalf("event %d = %+v, want %s/%s from flyd with id and timestamp", i, ev, w.typ, w.status)
		}
	}
	if m.Events[0].Timestamp < m.Events[1].Timestamp {
		t.Fatal("events not newest first")
	}
}

func setState(s *store.Store, state flaps.MachineState) error {
	_, err := s.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.State = state
		return nil
	})
	return err
}
