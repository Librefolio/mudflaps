package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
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

// history lists events as "type status source", oldest first.
func history(events []flaps.MachineEvent) string {
	var h []string
	for _, ev := range slices.Backward(events) {
		h = append(h, ev.Type+" "+ev.Status+" "+ev.Source)
	}
	return strings.Join(h, ", ")
}

// The histories Fly gives, as captured on 2026-12-21 and 2026-12-22.
const (
	createdHistory   = "launch pending flyd, promote pending flyd, launch created user"
	updatedHistory   = "launch pending flyd, launch created user, promote created flyd"
	stoppedHistory   = ", stop stopping user, exit stopped flyd"
	startedHistory   = ", start starting user, start started flyd"
	restartedHistory = ", restart stopping user, exit stopped flyd, restart starting flyd, start started flyd"
	suspendedHistory = ", suspension suspending user, suspension suspended flyd"
)

// TestMachineEventsAreFlys: what is asked of a machine and what happens to it
// are recorded with Fly's names, statuses and sources, in Fly's order.
func TestMachineEventsAreFlys(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	want := createdHistory + ", start started flyd"
	for _, step := range []struct {
		op   string
		rest flaps.MachineState
		adds string
	}{
		{"restart", flaps.StateStarted, restartedHistory},
		{"stop", flaps.StateStopped, stoppedHistory},
		{"start", flaps.StateStarted, startedHistory},
		{"suspend", flaps.StateSuspended, suspendedHistory},
		{"start", flaps.StateStarted, startedHistory},
	} {
		h.settle("demo", m.ID, step.op, step.rest)
		want += step.adds
		if got := history(h.events("demo", m.ID, "?limit=50")); got != want {
			t.Fatalf("events after %s:\n%s\nwant\n%s", step.op, got, want)
		}
	}

	events := h.events("demo", m.ID, "?limit=50")
	for i := 1; i < len(events); i++ {
		if events[i-1].ID <= events[i].ID || events[i-1].Timestamp < events[i].Timestamp {
			t.Fatalf("events %+v and %+v are not newest first by time and id", events[i-1], events[i])
		}
	}
	exits := 0
	for _, ev := range events {
		if ev.Type != flaps.EventExit {
			continue
		}
		exits++
		want := flaps.ExitEvent{RequestedStop: true, GuestSignal: -1, Signal: -1, ExitedAt: ev.Request.ExitEvent.ExitedAt}
		if *ev.Request.ExitEvent != want || *ev.Request.RestartCount != 0 {
			t.Fatalf("exit = %+v, want a clean one that was asked for", ev.Request.ExitEvent)
		}
	}
	if exits != 2 {
		t.Fatalf("%d exits after a restart and a stop, want 2", exits)
	}

	// A machine that is not running has no process to end.
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	h.settle("demo", m.ID, "restart", flaps.StateStarted)
	want += stoppedHistory + ", stop stopping user, restart stopping user, restart starting flyd, start started flyd"
	if got := history(h.events("demo", m.ID, "?limit=50")); got != want {
		t.Fatalf("events after stopping twice and a restart:\n%s\nwant\n%s", got, want)
	}
}

// TestMetadataEvent: a write of a machine's metadata is recorded, with the state
// the machine is in, and does not hide what the machine went through: a stop
// under way still records its exit.
func TestMetadataEvent(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	path := "/v1/apps/demo/machines/" + m.ID
	write := func() {
		t.Helper()
		if code, body := h.do(http.MethodPost, path+"/metadata/role", map[string]string{"value": "x"}, nil); code != http.StatusNoContent {
			t.Fatalf("set metadata = %d %s", code, body)
		}
	}
	write()
	if code, body := h.do(http.MethodPost, path+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop = %d %s", code, body)
	}
	write()
	h.clk.Advance(time.Hour)
	want := createdHistory + ", start started flyd, metadata_update started flyd, stop stopping user, metadata_update stopping flyd, exit stopped flyd"
	if got := history(h.events("demo", m.ID, "")); got != want {
		t.Fatalf("events:\n%s\nwant\n%s", got, want)
	}
}

// TestMachineEventsOfASkippedLaunch: a machine created with skip_launch has the
// events of its creation, then Fly's update as it settles in stopped.
func TestMachineEventsOfASkippedLaunch(t *testing.T) {
	delay := 3 * time.Second
	h := newHarnessWith(t, Options{CreatedSettleDelay: &delay})
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	_, body := h.do(http.MethodPost, "/v1/apps/demo/machines",
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}, SkipLaunch: true}, nil)
	var m flaps.Machine
	h.mustJSON(body, &m)
	if got := history(m.Events); got != createdHistory {
		t.Fatalf("events of the create's answer = %s, want %s", got, createdHistory)
	}
	h.clk.Advance(delay)
	h.settle("demo", m.ID, "start", flaps.StateStarted)
	if got, want := history(h.events("demo", m.ID, "")), createdHistory+", update stopped flyd"+startedHistory; got != want {
		t.Fatalf("events =\n%s\nwant\n%s", got, want)
	}
}

// TestMachineEventsRoute: the route lists the events of the machine's current
// version, newest first — 20 unless limit asks for up to 50 — while the
// machine itself carries the newest 5.
func TestMachineEventsRoute(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	// 4 events so far, and 52 more: the machine keeps the newest 50.
	for range 13 {
		h.settle("demo", m.ID, "stop", flaps.StateStopped)
		h.settle("demo", m.ID, "start", flaps.StateStarted)
	}
	all := h.events("demo", m.ID, "?limit=50")
	for query, want := range map[string]int{"": 20, "?limit=": 20, "?limit=2": 2, "?limit=21": 21, "?limit=50": 50, "?limit=0": 20} {
		if got := h.events("demo", m.ID, query); len(got) != want || history(got) != history(all[:want]) {
			t.Fatalf("events%s lists %d: %s; want the newest %d", query, len(got), history(got), want)
		}
	}
	inline := h.getMachine("demo", m.ID).Events
	if len(inline) != 5 {
		t.Fatalf("the machine carries %d events, want 5", len(inline))
	}
	for i, ev := range inline {
		if ev.ID != all[i].ID {
			t.Fatalf("event %d is %+v on the machine and %+v in the list", i, ev, all[i])
		}
	}
}

// TestMachineEventsStartAnewOnUpdate: as on Fly, neither the machine nor the
// list shows the events of an earlier version, and a restart makes no version.
func TestMachineEventsStartAnewOnUpdate(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	path := "/v1/apps/demo/machines/" + m.ID
	h.settle("demo", m.ID, "restart", flaps.StateStarted)

	update := flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}
	if code, body := h.do(http.MethodPost, path, update, nil); code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	if got := history(h.events("demo", m.ID, "")); got != updatedHistory {
		t.Fatalf("events while the machine is replaced = %s, want %s", got, updatedHistory)
	}
	h.clk.Advance(time.Hour)
	want := updatedHistory + ", start started flyd"
	if got := history(h.events("demo", m.ID, "?limit=50")); got != want {
		t.Fatalf("events after the update = %s, want %s", got, want)
	}
	if got := history(h.getMachine("demo", m.ID).Events); got != want {
		t.Fatalf("the machine carries %s, want only the events of its version", got)
	}

	// A machine that was not running rests in stopped, and is then started.
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	if code, body := h.do(http.MethodPost, path, update, nil); code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	h.settle("demo", m.ID, "start", flaps.StateStarted)
	if got, want := history(h.events("demo", m.ID, "")), updatedHistory+", update stopped flyd"+startedHistory; got != want {
		t.Fatalf("events after an update of a stopped machine = %s, want %s", got, want)
	}
}

// TestMachineEventsBeforePromotion: until an update is promoted the machine
// shows its old version, whose last event is the update, while the update's
// answer already has the new one's launch; the promotion then names the old one.
func TestMachineEventsBeforePromotion(t *testing.T) {
	h := newHarnessWith(t, Options{UpdatePromoteDelay: 3 * time.Second})
	m := h.createStartedMachine("demo")
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	var answer flaps.Machine
	h.mustJSON(body, &answer)
	if got := history(answer.Events); got != "launch pending flyd, launch created user" {
		t.Fatalf("events of the answer = %s, want the launch", got)
	}
	got := h.events("demo", m.ID, "")
	if want := createdHistory + ", start started flyd, update replacing user"; history(got) != want {
		t.Fatalf("events before the promotion = %s, want %s", history(got), want)
	}
	if req := got[0].Request; req.NewVersion != answer.InstanceID || req.PersistRootfs != "PERSIST_ROOTFS_NEVER" {
		t.Fatalf("update = %+v, want the new version %s", req, answer.InstanceID)
	}
	h.clk.Advance(3 * time.Second)
	h.clk.Advance(time.Hour)
	got = h.events("demo", m.ID, "")
	if want := updatedHistory + ", start started flyd"; history(got) != want {
		t.Fatalf("events after the promotion = %s, want %s", history(got), want)
	}
	if req := got[1].Request; *req.PreviousVersion != m.InstanceID || *req.PreviousLocalVersion != "" {
		t.Fatalf("promotion = %+v, want the previous version %s", req, m.InstanceID)
	}
	if got[3].ID != answer.Events[1].ID || got[2].ID != answer.Events[0].ID || got[1].Timestamp-got[2].Timestamp != 3000 {
		t.Fatalf("events = %+v, want the launch of the answer %+v, then the promotion 3 s later", got, answer.Events)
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
	outside := "invalid_argument: invalid ListMachineEventsRequest.Limit: value must be inside range (0, 50]"
	for limit, want := range map[string]string{
		"51": outside, "100": outside, "-1": outside, "ten": "invalid limit: it must be a number",
	} {
		code, body := h.do(http.MethodGet, fmt.Sprintf("/v1/apps/demo/machines/%s/events?limit=%s", m.ID, limit), nil, nil)
		var refusal flaps.ErrorResponse
		h.mustJSON(body, &refusal)
		if code != http.StatusBadRequest || refusal.Error != want {
			t.Fatalf("limit=%s = %d %s, want 400 %q", limit, code, body, want)
		}
	}
	for _, path := range []string{"/v1/apps/demo/machines/gone/events", "/v1/apps/none/machines/" + m.ID + "/events"} {
		if code, body := h.do(http.MethodGet, path, nil, nil); code != http.StatusNotFound {
			t.Fatalf("%s = %d %s, want 404", path, code, body)
		}
	}
}
