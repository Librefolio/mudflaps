package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/machine"
	"github.com/intentius/mudflaps/internal/store"
)

// TestProxyController: the proxy starts, resumes, stops and suspends machines
// through the server, like the API but without the lease check, and leaves
// alone machines already where it wants them.
func TestProxyController(t *testing.T) {
	clk := clock.NewFake(time.Time{})
	opts := withDefaults(Options{Version: "test", Clock: clk})
	st := store.New()
	rec := &recordingBackend{Backend: machine.NewAdvancer(st, clk, opts.Delays, nil)}
	s := newServer(opts, st, rec)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	h := &harness{t: t, ts: ts, clk: clk}
	m := h.createStartedMachine("demo")
	key := "demo/" + m.ID
	state := func() flaps.MachineState {
		got, _ := st.GetMachine("demo", m.ID)
		return got.State
	}

	// A lease does not stop the proxy.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease", flaps.AcquireLeaseRequest{TTL: 3600}, nil); code != http.StatusOK {
		t.Fatalf("lease: %d %s", code, body)
	}
	if err := s.StopMachine("demo", m.ID, true); err != nil {
		t.Fatalf("StopMachine(suspend): %v", err)
	}
	clk.Advance(time.Hour)
	if state() != flaps.StateSuspended {
		t.Fatalf("state = %s, want suspended", state())
	}
	if err := s.StopMachine("demo", m.ID, false); err != nil { // not started: no-op
		t.Fatal(err)
	}
	if err := s.StartMachine("demo", m.ID); err != nil {
		t.Fatalf("StartMachine: %v", err)
	}
	if err := s.StartMachine("demo", m.ID); err != nil { // already starting: no-op
		t.Fatal(err)
	}
	clk.Advance(time.Hour)
	if state() != flaps.StateStarted {
		t.Fatalf("state = %s, want started", state())
	}
	if err := s.StopMachine("demo", m.ID, false); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Hour)
	if state() != flaps.StateStopped {
		t.Fatalf("state = %s, want stopped", state())
	}

	// Its requests are not recorded, nor the detail of the exit, because Fly's
	// are not known; what happens to the machine is.
	events := h.events("demo", m.ID, "")
	if got, want := history(events), createdHistory+", start started flyd, suspension suspended flyd, start started flyd, exit stopped flyd"; got != want || events[0].Request != nil {
		t.Fatalf("events = %s (exit %+v), want %s", got, events[0].Request, want)
	}

	want := []string{"Create " + key, "Suspend " + key, "Start " + key, "Stop " + key}
	if got := rec.log(); !slices.Equal(got[1:], want) { // got[0] is CreateApp
		t.Fatalf("backend calls = %v, want %v", got, want)
	}

	if _, err := st.UpdateMachine("demo", m.ID, func(m *flaps.Machine) error { m.State = flaps.StateDestroying; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.StartMachine("demo", m.ID); err == nil {
		t.Fatal("StartMachine of a destroying machine succeeded")
	}
}
