package docker

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// openOnFakeClock is openBackend on a clock the test moves.
func openOnFakeClock(t *testing.T, fd *fakeDaemon) (*Backend, *store.Store, *clock.Fake) {
	t.Helper()
	st := store.New()
	if _, err := st.CreateApp(flaps.App{Name: "demo", Organization: flaps.AppOrganizationInfo{Slug: "personal"}}); err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Time{})
	b, err := Open(t.Context(), testConfig(fd), st, clk, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, st, clk
}

// waitPending waits until n callbacks are scheduled on the clock.
func waitPending(t *testing.T, clk *clock.Fake, n int) {
	t.Helper()
	deadline := time.Now().Add(settleTimeout)
	for clk.Pending() != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d callbacks scheduled, want %d", clk.Pending(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// history lists a machine's events as "type status", oldest first.
func history(m flaps.Machine) string {
	var h []string
	for _, ev := range slices.Backward(m.Events) {
		h = append(h, ev.Type+" "+ev.Status)
	}
	return strings.Join(h, ", ")
}

// crashed makes a machine's process end and waits until its restart policy
// has it in a pause.
func crashed(t *testing.T, fd *fakeDaemon, st *store.Store, clk *clock.Fake, id string, code int) flaps.Machine {
	t.Helper()
	fd.crash("mf-demo-"+id, code, false)
	m := waitState(t, st, id, flaps.StateStopped)
	waitPending(t, clk, 1)
	return m
}

// TestRestartPolicyBootsAfresh: a machine whose process ends on its own reads
// stopped for a pause, then boots on a new container with the secrets of its
// version, and its events tell so as Fly's do. Each pause is longer.
func TestRestartPolicyBootsAfresh(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st, clk := openOnFakeClock(t, fd)
	if _, _, err := st.SetSecret("demo", "TOKEN", "old", "t"); err != nil {
		t.Fatal(err)
	}
	startedMachine(t, fd, b, st, "m1", `, "restart": {"policy": "always"}`)
	if _, _, err := st.SetSecret("demo", "TOKEN", "new", "t"); err != nil {
		t.Fatal(err)
	}
	first := fd.container("mf-demo-m1").ID

	m := crashed(t, fd, st, clk, "m1", 3)
	want := flaps.ExitEvent{Restarting: true, GuestSignal: -1, ExitCode: 3, Signal: -1, ExitedAt: "2025-03-04T05:06:07.089Z"}
	if req := m.Events[0].Request; m.Events[0].Type != flaps.EventExit || req == nil || *req.ExitEvent != want || *req.RestartCount != 0 {
		t.Fatalf("first exit = %+v %+v, want %+v and no restart before", m.Events[0], req, want)
	}
	if !m.AwaitingRestart() {
		t.Fatal("the machine does not await its restart")
	}
	// A write of its metadata meanwhile does not take the machine over.
	if _, err := st.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.AddEvent(flaps.NewEvent(clk.Now(), flaps.EventMetadataUpdate, string(m.State), nil))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(rebootDelayMin - time.Millisecond)
	if m, _ := st.GetMachine("demo", "m1"); m.State != flaps.StateStopped {
		t.Fatalf("state before the pause ends = %s, want stopped", m.State)
	}
	clk.Advance(time.Millisecond)
	m = waitState(t, st, "m1", flaps.StateStarted)
	if got := history(m); got != "start started, exit stopped, metadata_update stopped, restart starting, start started" {
		t.Fatalf("events = %s", got)
	}
	c := fd.container("mf-demo-m1")
	if c.ID == first || fd.container(first) != nil {
		t.Fatal("the machine did not boot on a new container")
	}
	if !slices.Contains(c.Spec.Env, "TOKEN=old") {
		t.Fatalf("env = %v, want the secrets of the machine's version", c.Spec.Env)
	}

	// A clean exit is started again too, after twice the pause.
	m = crashed(t, fd, st, clk, "m1", 0)
	if req := m.Events[0].Request; *req.RestartCount != 1 || !req.ExitEvent.Restarting || req.ExitEvent.ExitCode != 0 {
		t.Fatalf("second exit = %+v %+v, want one restart before", req, req.ExitEvent)
	}
	clk.Advance(2*rebootDelayMin - time.Millisecond)
	if m, _ := st.GetMachine("demo", "m1"); m.State != flaps.StateStopped {
		t.Fatalf("state before the second pause ends = %s, want stopped", m.State)
	}
	clk.Advance(time.Millisecond)
	waitState(t, st, "m1", flaps.StateStarted)

	// A stop that is asked for ends it, and its exit still has the count.
	ask(t, st, "m1", flaps.EventStop, flaps.StateStopping)
	b.Stop("demo", "m1", flaps.StopOptions{})
	m = waitState(t, st, "m1", flaps.StateStopped)
	if req := m.Events[0].Request; *req.RestartCount != 2 || !req.ExitEvent.RequestedStop || req.ExitEvent.Restarting || clk.Pending() != 0 {
		t.Fatalf("exit of a stop = %+v %+v, want 2 restarts before and none after", req, req.ExitEvent)
	}
}

// TestRestartPolicyOnFailure: on-failure starts a machine again after a crash,
// max_retries times, and leaves it alone after a clean exit.
func TestRestartPolicyOnFailure(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st, clk := openOnFakeClock(t, fd)
	startedMachine(t, fd, b, st, "m1", `, "restart": {"policy": "on-failure", "max_retries": 2}`)
	for range 2 {
		crashed(t, fd, st, clk, "m1", 1)
		clk.Advance(time.Minute)
		waitState(t, st, "m1", flaps.StateStarted)
	}
	fd.crash("mf-demo-m1", 1, false)
	m := waitState(t, st, "m1", flaps.StateFailed)
	if req := m.Events[0].Request; *req.RestartCount != 2 || req.ExitEvent.Restarting {
		t.Fatalf("last exit = %+v %+v, want 2 restarts before and none after", req, req.ExitEvent)
	}

	startedMachine(t, fd, b, st, "clean", `, "restart": {"policy": "on-failure"}`)
	fd.crash("mf-demo-clean", 0, false)
	if m := waitState(t, st, "clean", flaps.StateStopped); m.AwaitingRestart() || clk.Pending() != 0 {
		t.Fatalf("on-failure starts a machine again after a clean exit: %+v", m.Events[0].Request.ExitEvent)
	}
}

// TestRestartPolicyYieldsToOperations: an operation on a machine during the
// pause takes it over; the policy does nothing more. A stop is not one: the
// server ignores it there, as Fly does.
func TestRestartPolicyYieldsToOperations(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st, clk := openOnFakeClock(t, fd)
	startedMachine(t, fd, b, st, "m1", `, "restart": {"policy": "always"}`)

	crashed(t, fd, st, clk, "m1", 1)
	setState(t, st, "m1", flaps.StateReplacing)
	b.Update("demo", "m1", false)
	m := waitState(t, st, "m1", flaps.StateStopped)
	waitPending(t, clk, 0)
	clk.Advance(time.Hour)
	if m2, _ := st.GetMachine("demo", "m1"); m2.State != flaps.StateStopped || m2.AwaitingRestart() || len(m2.Events) != len(m.Events) {
		t.Fatalf("after an update without launch in the pause: %s %s, want it to rest", m2.State, history(m2))
	}
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	crashed(t, fd, st, clk, "m1", 1)

	// A pause that ends just as a start is asked for leaves the machine to it.
	setState(t, st, "m1", flaps.StateStarting)
	resting := fd.container("mf-demo-m1").ID
	if err := b.reboot(t.Context(), "demo", "m1"); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.GetMachine("demo", "m1"); m.State != flaps.StateStarting || fd.container(resting) == nil {
		t.Fatalf("the end of a pause touched a machine being started: %s", m.State)
	}

	setState(t, st, "m1", flaps.StateDestroying)
	b.Destroy("demo", "m1")
	waitPending(t, clk, 0)
}

// TestStartCutsThePauseShort: as on Fly, a start asked for in the pause ends it
// at once, with the event of the policy's restart after its own, and the count
// and the pauses go on from there; one asked for at rest starts them over.
func TestStartCutsThePauseShort(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st, clk := openOnFakeClock(t, fd)
	startedMachine(t, fd, b, st, "m1", `, "restart": {"policy": "always"}`)
	crashed(t, fd, st, clk, "m1", 1)
	clk.Advance(rebootDelayMin)
	waitState(t, st, "m1", flaps.StateStarted)

	crashed(t, fd, st, clk, "m1", 1)
	ask(t, st, "m1", flaps.EventStart, flaps.StateStarting)
	b.Start("demo", "m1")
	m := waitState(t, st, "m1", flaps.StateStarted)
	if got := history(m); !strings.HasSuffix(got, "exit stopped, start asked, restart starting, start started") {
		t.Fatalf("events after a start in the pause = %s", got)
	}
	started := fd.container("mf-demo-m1").ID
	waitPending(t, clk, 0)

	m = crashed(t, fd, st, clk, "m1", 1)
	if got := *m.Events[0].Request.RestartCount; got != 2 || fd.container(started) == nil {
		t.Fatalf("after a start in the pause: %d restarts, want one boot and the count going on to 2", got)
	}
	clk.Advance(4*rebootDelayMin - time.Millisecond)
	if m, _ := st.GetMachine("demo", "m1"); m.State != flaps.StateStopped {
		t.Fatalf("state before the third pause ends = %s, want stopped", m.State)
	}
	clk.Advance(time.Millisecond)
	waitState(t, st, "m1", flaps.StateStarted)

	ask(t, st, "m1", flaps.EventStop, flaps.StateStopping)
	b.Stop("demo", "m1", flaps.StopOptions{})
	waitState(t, st, "m1", flaps.StateStopped)
	ask(t, st, "m1", flaps.EventStart, flaps.StateStarting)
	b.Start("demo", "m1")
	if got := history(waitState(t, st, "m1", flaps.StateStarted)); !strings.HasSuffix(got, "stop asked, exit stopped, start asked, start started") {
		t.Fatalf("events after a start at rest = %s", got)
	}
	if m := crashed(t, fd, st, clk, "m1", 1); *m.Events[0].Request.RestartCount != 0 {
		t.Fatalf("after a start at rest: %d restarts, want a new count", *m.Events[0].Request.RestartCount)
	}
}

// TestRestartPolicySurvivesAFailedRemoval: a daemon that does not remove the
// old container is asked again.
func TestRestartPolicySurvivesAFailedRemoval(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st, clk := openOnFakeClock(t, fd)
	startedMachine(t, fd, b, st, "m1", `, "restart": {"policy": "always"}`)
	crashed(t, fd, st, clk, "m1", 1)
	fd.mu.Lock()
	fd.removeStatus = 500
	fd.mu.Unlock()
	clk.Advance(rebootDelayMin)
	waitPending(t, clk, 1)
	if m, _ := st.GetMachine("demo", "m1"); !m.AwaitingRestart() {
		t.Fatalf("after a failed removal: %s %s, want it to await its restart", m.State, history(m))
	}
	fd.mu.Lock()
	fd.removeStatus = 0
	fd.mu.Unlock()
	clk.Advance(b.cfg.PingInterval)
	waitState(t, st, "m1", flaps.StateStarted)
}

// TestRebootPauses: the pauses double from the shortest to the longest, and a
// machine that ran for a while starts over; the count goes on.
func TestRebootPauses(t *testing.T) {
	var r reboots
	always := &flaps.Restart{Policy: "always"}
	want := 100 * time.Millisecond
	for i := range 14 {
		if got := r.decide("k", always, true, 9*time.Second); !got.again || got.delay != want || got.count != i {
			t.Fatalf("exit %d: %+v, want a pause of %s", i, got, want)
		}
		want = min(2*want, time.Minute)
	}
	if got := r.decide("k", always, true, 10*time.Second); got.delay != 100*time.Millisecond || got.count != 14 {
		t.Fatalf("after 10 s up: %+v, want the shortest pause and the count going on", got)
	}
	r.forget("k")
	if got := r.decide("k", always, true, 0); got.count != 0 {
		t.Fatalf("forgotten: %+v, want a new count", got)
	}
	for _, policy := range []*flaps.Restart{nil, {}, {Policy: "no"}} {
		if got := r.decide("other", policy, true, 0); got.again {
			t.Fatalf("policy %+v starts the machine again", policy)
		}
	}
}
