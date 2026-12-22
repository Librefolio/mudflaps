package docker

import (
	"slices"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// startedMachine creates and boots machine id with the given restart config,
// once the watcher listens.
func startedMachine(t *testing.T, fd *fakeDaemon, b *Backend, st *store.Store, id, restart string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !slices.Contains(fd.callLog(), "GET /events") {
		if time.Now().After(deadline) {
			t.Fatal("the watcher never subscribed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	newMachine(t, st, id, `{"image": "app:1"`+restart+`}`, flaps.StateCreating)
	b.Create("demo", id)
	waitState(t, st, id, flaps.StateStarted)
}

// TestWatchSettlesExits: a container that dies on its own settles its
// machine — stopped for a clean exit, failed for an error or an OOM kill —
// with an exit event.
func TestWatchSettlesExits(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)

	for _, c := range []struct {
		id       string
		exitCode int
		oom      bool
		want     flaps.MachineState
	}{
		{"clean", 0, false, flaps.StateStopped},
		{"crash", 2, false, flaps.StateFailed},
		{"oom", 137, true, flaps.StateFailed},
	} {
		startedMachine(t, fd, b, st, c.id, "")
		fd.crash("mf-demo-"+c.id, c.exitCode, c.oom)
		m := waitState(t, st, c.id, c.want)
		if m.Events[0].Type != flaps.EventExit || m.Events[0].Status != string(c.want) {
			t.Fatalf("%s events = %+v, want exit/%s first", c.id, m.Events, c.want)
		}
		want := flaps.ExitEvent{GuestSignal: -1, ExitCode: c.exitCode, Signal: -1, OOMKilled: c.oom, ExitedAt: "2025-03-04T05:06:07.089Z"}
		if req := m.Events[0].Request; req == nil || *req.RestartCount != 0 || req.ExitEvent == nil || *req.ExitEvent != want {
			t.Fatalf("%s exit = %+v, want %+v", c.id, req, want)
		}
	}
}

// A stop mudflaps asked for is not mistaken for a process that ended on its own:
// it has one exit, which says so, and the restart policy does nothing.
func TestWatchIgnoresOwnStops(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)

	startedMachine(t, fd, b, st, "stopped", `, "restart": {"policy": "always"}`)
	ask(t, st, "stopped", flaps.EventStop, flaps.StateStopping)
	b.Stop("demo", "stopped", flaps.StopOptions{})
	waitState(t, st, "stopped", flaps.StateStopped)

	// Let the watcher see the events, then drain the queues.
	time.Sleep(50 * time.Millisecond)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	m, _ := st.GetMachine("demo", "stopped")
	if got := history(m); m.State != flaps.StateStopped || got != "start started, stop asked, exit stopped" {
		t.Fatalf("stopped machine = %s %s, want stopped with one exit", m.State, got)
	}
	want := flaps.ExitEvent{RequestedStop: true, GuestSignal: -1, ExitCode: 143, Signal: -1, ExitedAt: "2025-03-04T05:06:07.089Z"}
	if req := m.Events[0].Request; req == nil || *req.ExitEvent != want || *req.RestartCount != 0 {
		t.Fatalf("exit = %+v, want %+v", req, want)
	}
}

// TestReopenedStreamRechecks: an exit that happened while the event stream was
// broken (a daemon that restarts takes its containers down) is found when the
// stream opens again.
func TestReopenedStreamRechecks(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	startedMachine(t, fd, b, st, "m1", "")

	fd.mu.Lock()
	fd.find("mf-demo-m1").State = ContainerState{Status: "exited", ExitCode: 1}
	fd.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	if m, _ := st.GetMachine("demo", "m1"); m.State != flaps.StateStarted {
		t.Fatalf("state before the stream breaks = %s, want started: nothing told of the exit", m.State)
	}
	fd.ts.CloseClientConnections()
	if m := waitState(t, st, "m1", flaps.StateFailed); m.Events[0].Type != flaps.EventExit {
		t.Fatalf("events = %+v, want an exit first", m.Events)
	}
}
