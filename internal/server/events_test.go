package server

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// events lists a machine's events through its route; query is what follows the
// path ("" or "?limit=…").
func (h *harness) events(app, id, query string) []flaps.MachineEvent {
	h.t.Helper()
	code, body := h.do(http.MethodGet, "/v1/apps/"+app+"/machines/"+id+"/events"+query, nil, nil)
	if code != http.StatusOK {
		h.t.Fatalf("events%s = %d %s", query, code, body)
	}
	var events []flaps.MachineEvent
	h.mustJSON(body, &events)
	return events
}

// TestMachineEventsRoute: the route lists the events of the machine's current
// version, newest first — 20 unless limit asks for up to 50 — while the
// machine itself keeps carrying the newest 20 of any version.
func TestMachineEventsRoute(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	if got := h.events("demo", m.ID, ""); len(got) != 1 || got[0].Type != flaps.EventLaunch || got[0].Status != "started" {
		t.Fatalf("events of a new machine = %+v, want its launch", got)
	}

	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	h.settle("demo", m.ID, "start", flaps.StateStarted)
	got := h.events("demo", m.ID, "")
	if len(got) != 3 || got[0].Type != flaps.EventStart || got[1].Type != flaps.EventStop || got[2].Type != flaps.EventLaunch {
		t.Fatalf("events = %+v, want start, stop, launch", got)
	}
	for i, inline := range h.getMachine("demo", m.ID).Events {
		if inline != got[i] {
			t.Fatalf("event %d is %+v on the machine and %+v in the list", i, inline, got[i])
		}
	}
	if got := h.events("demo", m.ID, "?limit=2"); len(got) != 2 || got[0].Type != flaps.EventStart || got[1].Type != flaps.EventStop {
		t.Fatalf("events?limit=2 = %+v, want the newest two", got)
	}

	// 3 events so far, and 52 more: the machine keeps the newest 50.
	for range 26 {
		h.settle("demo", m.ID, "stop", flaps.StateStopped)
		h.settle("demo", m.ID, "start", flaps.StateStarted)
	}
	for query, want := range map[string]int{"": 20, "?limit=": 20, "?limit=21": 21, "?limit=50": 50, "?limit=1000": 50} {
		if got := h.events("demo", m.ID, query); len(got) != want || got[0].Type != flaps.EventStart {
			t.Fatalf("events%s lists %d, the first %+v; want %d, a start first", query, len(got), got[0], want)
		}
	}
	if got := h.getMachine("demo", m.ID).Events; len(got) != 20 {
		t.Fatalf("the machine carries %d events, want 20", len(got))
	}
}

// TestMachineEventsStartAnewOnUpdate: as on Fly, the list never shows the
// events of an earlier version, and a restart makes no version.
func TestMachineEventsStartAnewOnUpdate(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	path := "/v1/apps/demo/machines/" + m.ID
	h.settle("demo", m.ID, "restart", flaps.StateStarted)
	if got := h.events("demo", m.ID, "?limit=50"); len(got) != 2 || got[0].Type != flaps.EventRestart {
		t.Fatalf("events after a restart = %+v, want restart, launch", got)
	}

	if code, body := h.do(http.MethodPost, path, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil); code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	if code, body := h.do(http.MethodGet, path+"/events", nil, nil); code != http.StatusOK || string(body) != "[]\n" {
		t.Fatalf("events while the machine is replaced = %d %q, want an empty list", code, body)
	}
	h.clk.Advance(time.Hour)
	if got := h.events("demo", m.ID, "?limit=50"); len(got) != 1 || got[0].Type != flaps.EventUpdate || got[0].Status != "started" {
		t.Fatalf("events after the update = %+v, want only the update's", got)
	}
	if got := h.getMachine("demo", m.ID).Events; len(got) != 3 {
		t.Fatalf("the machine carries %+v, want the events of both versions", got)
	}
}

// TestMachineEventsBeforePromotion: an update that is not promoted yet has made
// no version, so the list is still the running one's.
func TestMachineEventsBeforePromotion(t *testing.T) {
	h := newHarnessWith(t, Options{UpdatePromoteDelay: 3 * time.Second})
	m := h.createStartedMachine("demo")
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil); code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	if got := h.events("demo", m.ID, ""); len(got) != 1 || got[0].Type != flaps.EventLaunch {
		t.Fatalf("events before the promotion = %+v, want the launch", got)
	}
	h.clk.Advance(time.Hour)
	if got := h.events("demo", m.ID, ""); len(got) != 1 || got[0].Type != flaps.EventUpdate {
		t.Fatalf("events after the promotion = %+v, want the update", got)
	}
}

// TestMachineEventsInHealth: the coverage report names the route.
func TestMachineEventsInHealth(t *testing.T) {
	h := newHarness(t)
	_, body := h.do(http.MethodGet, "/_mudflaps/health", nil, nil)
	var health struct {
		Implemented []string `json:"implemented"`
	}
	h.mustJSON(body, &health)
	if want := "GET /v1/apps/{app}/machines/{id}/events"; !slices.Contains(health.Implemented, want) {
		t.Fatalf("implemented = %v, want %s among them", health.Implemented, want)
	}
}

func TestMachineEventsErrors(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	for _, limit := range []string{"0", "-1", "ten"} {
		if code, body := h.do(http.MethodGet, fmt.Sprintf("/v1/apps/demo/machines/%s/events?limit=%s", m.ID, limit), nil, nil); code != http.StatusBadRequest {
			t.Fatalf("limit=%s = %d %s, want 400", limit, code, body)
		}
	}
	for _, path := range []string{"/v1/apps/demo/machines/gone/events", "/v1/apps/none/machines/" + m.ID + "/events"} {
		if code, body := h.do(http.MethodGet, path, nil, nil); code != http.StatusNotFound {
			t.Fatalf("%s = %d %s, want 404", path, code, body)
		}
	}
}
