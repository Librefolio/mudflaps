package proxy

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// fakeCtl plays the server and backend: a start settles the machine in
// started after a short delay (unless frozen), a stop or suspend at once.
type fakeCtl struct {
	st     *store.Store
	starts atomic.Int32
	frozen bool // starts never finish
	mu     sync.Mutex
	stops  []string
}

func (c *fakeCtl) setStore(st *store.Store) { c.st = st }

func (c *fakeCtl) set(app, id string, state flaps.MachineState) {
	_, _ = c.st.UpdateMachine(app, id, func(m *flaps.Machine) error { m.State = state; return nil })
}

func (c *fakeCtl) StartMachine(app, id string) error {
	c.starts.Add(1)
	c.set(app, id, flaps.StateStarting)
	if !c.frozen {
		go func() {
			time.Sleep(30 * time.Millisecond)
			c.set(app, id, flaps.StateStarted)
		}()
	}
	return nil
}

func (c *fakeCtl) StopMachine(app, id string, suspend bool) error {
	state, verb := flaps.StateStopped, "stop "
	if suspend {
		state, verb = flaps.StateSuspended, "suspend "
	}
	c.set(app, id, state)
	c.mu.Lock()
	c.stops = append(c.stops, verb+id)
	c.mu.Unlock()
	return nil
}

func (c *fakeCtl) stopLog() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.stops...)
}

func TestPolicyOf(t *testing.T) {
	for extra, want := range map[string]policy{
		``:                                      {autostart: true, autostop: "off"},
		`"autostop": "suspend"`:                 {autostart: true, autostop: "suspend"},
		`"autostop": true`:                      {autostart: true, autostop: "stop"},
		`"autostop": "off"`:                     {autostart: true, autostop: "off"},
		`"autostop": false, "autostart": false`: {autostart: false, autostop: "off"},
		`"autostop": "stop", "min_machines_running": 2`: {autostart: true, autostop: "stop", minMachines: 2},
	} {
		r := newRig(t, Config{})
		r.app("web")
		r.machineWith("web", "m", flaps.StateStarted, nil, extra)
		m, _ := r.st.GetMachine("web", "m")
		if got := policyOf(m); got != want {
			t.Fatalf("policyOf(%s) = %+v, want %+v", extra, got, want)
		}
	}
}

// TestAutostartWakesOnce: concurrent requests to an app with nothing running
// wake one machine, once, and all get through.
func TestAutostartWakesOnce(t *testing.T) {
	ctl := &fakeCtl{}
	r := newRigWith(t, Config{}, ctl, nil)
	r.app("web")
	r.machine("web", "m1", flaps.StateStopped, named(t, "m1"))

	var wg sync.WaitGroup
	codes := make(chan int, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, body := r.get("web.localhost", "/")
			if body != "m1" {
				codes <- -resp.StatusCode
				return
			}
			codes <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != http.StatusOK {
			t.Fatalf("a request during the wake got %d", c)
		}
	}
	if n := ctl.starts.Load(); n != 1 {
		t.Fatalf("machine started %d times, want once", n)
	}
}

func TestAutostartPrefersSuspended(t *testing.T) {
	ctl := &fakeCtl{}
	r := newRigWith(t, Config{}, ctl, nil)
	r.app("web")
	r.machine("web", "a-stopped", flaps.StateStopped, named(t, "stopped"))
	r.machine("web", "b-suspended", flaps.StateSuspended, named(t, "suspended"))
	if _, body := r.get("web.localhost", "/"); body != "suspended" {
		t.Fatalf("woke %q, want the suspended machine", body)
	}
}

func TestAutostartOffAndTimeout(t *testing.T) {
	ctl := &fakeCtl{frozen: true}
	r := newRigWith(t, Config{WakeTimeout: 200 * time.Millisecond}, ctl, nil)
	r.app("off")
	r.machineWith("off", "m", flaps.StateStopped, named(t, "m"), `"autostart": false`)
	if resp, body := r.get("off.localhost", "/"); resp.StatusCode != http.StatusServiceUnavailable || !strings.HasPrefix(body, "PR04") {
		t.Fatalf("autostart off = %d %q, want 503 PR04", resp.StatusCode, body)
	}
	if ctl.starts.Load() != 0 {
		t.Fatal("a machine with autostart off was started")
	}

	r.app("slow")
	r.machine("slow", "m", flaps.StateStopped, named(t, "m"))
	if resp, body := r.get("slow.localhost", "/"); resp.StatusCode != http.StatusServiceUnavailable || !strings.HasPrefix(body, "PM03") {
		t.Fatalf("wake timeout = %d %q, want 503 PM03", resp.StatusCode, body)
	}
}

// TestAutostartWaitsForARestartPolicy: a machine between a crash and its
// restart is waited for, not started: a request does not shorten the pause.
// Another machine that can be started comes first.
func TestAutostartWaitsForARestartPolicy(t *testing.T) {
	ctl := &fakeCtl{}
	r := newRigWith(t, Config{}, ctl, nil)
	r.app("web")
	r.machine("web", "a-crashed", flaps.StateStarted, named(t, "crashed"))
	exit := flaps.MachineEvent{Type: flaps.EventExit, Request: &flaps.EventRequest{ExitEvent: &flaps.ExitEvent{Restarting: true}}}
	if err := r.st.MoveMachineState("web", "a-crashed", flaps.StateStarted, flaps.StateStopped, exit); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = r.st.SetMachineState("web", "a-crashed", flaps.StateStarted, flaps.MachineEvent{Type: flaps.EventStart})
	}()
	if resp, body := r.get("web.localhost", "/"); resp.StatusCode != http.StatusOK || body != "crashed" {
		t.Fatalf("request in the pause = %d %q, want the machine's answer once it is back", resp.StatusCode, body)
	}
	if n := ctl.starts.Load(); n != 0 {
		t.Fatalf("the proxy started the machine %d times, want it to wait", n)
	}

	if err := r.st.MoveMachineState("web", "a-crashed", flaps.StateStarted, flaps.StateStopped, exit); err != nil {
		t.Fatal(err)
	}
	r.machine("web", "b-stopped", flaps.StateStopped, named(t, "stopped"))
	if _, body := r.get("web.localhost", "/"); body != "stopped" {
		t.Fatalf("woke %q, want the machine that can be started", body)
	}
}

// TestAutostop: each pass stops at most one idle machine per region, keeps
// min_machines_running, and spares machines with recent traffic.
func TestAutostop(t *testing.T) {
	ctl := &fakeCtl{}
	clk := clock.NewFake(time.Time{})
	r := newRigWith(t, Config{Idle: time.Minute}, ctl, clk)
	r.app("web")
	extra := `"autostop": "suspend", "min_machines_running": 1`
	for _, id := range []string{"a", "b", "c"} {
		r.machineWith("web", id, flaps.StateStarted, named(t, id), extra)
	}
	r.app("keep")
	r.machine("keep", "k", flaps.StateStarted, named(t, "k")) // no autostop setting: off
	waitAutostopScheduled(t, clk)

	clk.Advance(time.Minute) // first pass: machines first noticed, nothing idle yet
	if got := ctl.stopLog(); len(got) != 0 {
		t.Fatalf("first pass stopped %v", got)
	}
	clk.Advance(time.Minute) // idle for a full period: one machine per region goes
	if got := ctl.stopLog(); len(got) != 1 || !strings.HasPrefix(got[0], "suspend ") {
		t.Fatalf("second pass = %v, want one suspend", got)
	}
	// Traffic to a remaining machine, half a period before the next pass,
	// spares it.
	clk.Advance(30 * time.Second)
	_, body := r.get("web.localhost", "/")
	clk.Advance(30 * time.Second)
	got := ctl.stopLog()
	if len(got) != 2 || got[1] == "suspend "+body {
		t.Fatalf("third pass = %v; the machine that served %q must be spared", got, body)
	}
	// min_machines_running = 1 keeps the last one running for good.
	clk.Advance(time.Minute)
	clk.Advance(time.Minute)
	if got := ctl.stopLog(); len(got) != 2 {
		t.Fatalf("passes went below min_machines_running: %v", got)
	}
	if m, _ := r.st.GetMachine("keep", "k"); m.State != flaps.StateStarted {
		t.Fatal("a machine without autostop was stopped")
	}
}

// waitAutostopScheduled waits for Serve to schedule the first autostop pass.
func waitAutostopScheduled(t *testing.T, clk *clock.Fake) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for clk.Pending() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the autostop pass was never scheduled")
		}
		time.Sleep(time.Millisecond)
	}
}
