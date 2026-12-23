package server

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// TestStopOptions: a stop tells the backend the signal and the timeout of its
// body, a restart those of its query, and a restart that names no signal uses
// SIGINT, as on Fly.
func TestStopOptions(t *testing.T) {
	h, rec := newRecordingHarness(t)
	m := h.createStartedMachine("demo")
	path, key := "/v1/apps/demo/machines/"+m.ID, "demo/"+m.ID
	settled := func() { h.clk.Advance(time.Hour) }
	last := func() string {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.calls[len(rec.calls)-1]
	}

	for _, c := range []struct {
		body map[string]string
		want string
	}{
		{nil, "Stop " + key},
		{map[string]string{"timeout": "0s"}, "Stop " + key}, // fly-go's, for no timeout
		{map[string]string{"signal": "SIGTERM", "timeout": "10s"}, "Stop " + key + " SIGTERM/10s"},
		{map[string]string{"timeout": "7"}, "Stop " + key + " /7s"},
	} {
		h.ok(http.MethodPost, path+"/stop", c.body, nil)
		settled()
		if got := last(); got != c.want {
			t.Errorf("stop %v = %q, want %q", c.body, got, c.want)
		}
		h.ok(http.MethodPost, path+"/start", nil, nil)
		settled()
	}
	for query, want := range map[string]string{
		"":                                "SIGINT/0s",
		"force_stop=true":                 "SIGINT/0s",
		"signal=SIGTERM":                  "SIGTERM/0s",
		"timeout=90":                      "SIGINT/1m30s",
		"signal=SIGQUIT&timeout=1m":       "SIGQUIT/1m0s",
		"force_stop=false&timeout=2500ms": "SIGINT/2.5s",
	} {
		h.ok(http.MethodPost, path+"/restart?"+query, nil, nil)
		settled()
		if got := last(); got != "Restart "+key+" "+want {
			t.Errorf("restart?%s = %q, want %s", query, got, want)
		}
	}

	rec.mu.Lock()
	before := len(rec.calls)
	rec.mu.Unlock()
	for _, bad := range []map[string]string{
		{"signal": "SIGSTOP"}, {"signal": "TERM"}, {"timeout": "soon"}, {"timeout": "-1s"}, {"timeout": "-1"},
	} {
		query := url.Values{}
		for k, v := range bad {
			query.Set(k, v)
		}
		for _, answer := range [][2]any{{"/stop", bad}, {"/restart?" + query.Encode(), nil}} {
			code, body := h.do(http.MethodPost, path+answer[0].(string), answer[1], nil)
			if code != http.StatusBadRequest || !strings.Contains(string(body), "invalid") {
				t.Errorf("%s with %v = %d %s, want 400", answer[0], bad, code, body)
			}
		}
	}
	if rec.mu.Lock(); len(rec.calls) != before {
		t.Errorf("refused requests reached the backend: %v", rec.calls[before:])
	}
	rec.mu.Unlock()
	if got := h.getMachine("demo", m.ID); got.State != flaps.StateStarted {
		t.Errorf("refused requests left the machine %s", got.State)
	}
}

// TestAcceptedAnswers: as on Fly, a stop, a suspension and a restart that are
// taken answer {"ok": true}.
func TestAcceptedAnswers(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	for _, op := range []string{"suspend", "start", "stop", "start", "restart"} {
		code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/"+op, nil, nil)
		if got := strings.TrimSpace(string(body)); code != http.StatusOK || (op != "start" && got != `{"ok":true}`) {
			t.Fatalf("%s = %d %s, want 200 {\"ok\":true}", op, code, got)
		}
		h.clk.Advance(time.Hour)
	}
}

// TestPsWhileReplaced: as on Fly, ps is refused while an update waits to be
// promoted, as exec is.
func TestPsWhileReplaced(t *testing.T) {
	h := newHarnessWith(t, Options{UpdatePromoteDelay: 3 * time.Second})
	m := h.createStartedMachine("demo")
	path := "/v1/apps/demo/machines/" + m.ID
	h.ok(http.MethodPost, path, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
	for _, ask := range []func() (int, []byte){
		func() (int, []byte) { return h.do(http.MethodGet, path+"/ps", nil, nil) },
		func() (int, []byte) {
			return h.do(http.MethodPost, path+"/exec", map[string]string{"cmd": "true"}, nil)
		},
	} {
		if code, body := ask(); code != http.StatusPreconditionFailed || !strings.Contains(string(body), "failed_precondition: machine not running") {
			t.Errorf("a machine being replaced = %d %s, want 412", code, body)
		}
	}
	h.clk.Advance(time.Hour)
	h.ok(http.MethodGet, path+"/ps", nil, nil)
}

// TestWaitAnswer: a wait answers with what it found, as captured from Fly, and
// one that times out says where the machine is.
func TestWaitAnswer(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	h.clk.Advance(time.Hour)
	// wait asks for states and lets the clock run until the answer comes.
	wait := func(states string) (int, string) {
		t.Helper()
		type answer struct {
			code int
			body string
		}
		done := make(chan answer, 1)
		go func() {
			code, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?timeout=1&state="+states, nil, nil)
			done <- answer{code, strings.TrimSpace(string(body))}
		}()
		safety := time.After(5 * time.Second)
		for {
			select {
			case a := <-done:
				return a.code, a.body
			case <-safety:
				t.Fatalf("the wait for %s did not end", states)
			case <-time.After(2 * time.Millisecond):
				h.clk.Advance(100 * time.Millisecond)
			}
		}
	}
	want := fmt.Sprintf(`{"ok":true,"state":"started","event_id":%q,"version":%q}`, h.getMachine("demo", m.ID).Events[0].ID, m.InstanceID)
	for _, states := range []string{"started", "stopped,started", "settled"} {
		if code, body := wait(states); code != http.StatusOK || body != want {
			t.Errorf("wait for %s = %d %s, want 200 %s", states, code, body, want)
		}
	}
	want = `{"error":"deadline_exceeded: machine failed to reach desired state, stopped, currently started"}`
	if code, body := wait("stopped"); code != http.StatusRequestTimeout || body != want {
		t.Errorf("a wait that times out = %d %s, want 408 %s", code, body, want)
	}

	h.ok(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID+"?force=true", nil, nil)
	h.clk.Advance(time.Hour)
	if code, body := wait("destroyed"); code != http.StatusOK || body != `{"ok":true,"state":"destroyed"}` {
		t.Errorf("wait for a machine that is gone = %d %s", code, body)
	}
}

// TestSecondUpdateNamesTheFirst: until an update is promoted, reads show the
// version before it, but, as on Fly, a second update that names that one is
// refused: the machine's version is already the first update's.
func TestSecondUpdateNamesTheFirst(t *testing.T) {
	h := newHarnessWith(t, Options{UpdatePromoteDelay: 3 * time.Second})
	m := h.createStartedMachine("demo")
	update := func(image, current string) (int, flaps.Machine) {
		t.Helper()
		code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
			flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: image}, CurrentVersion: current}, nil)
		var got flaps.Machine
		h.mustJSON(body, &got)
		return code, got
	}
	_, first := update("nginx:2", m.InstanceID)
	read := h.getMachine("demo", m.ID).InstanceID
	if code, _ := update("nginx:3", read); read != m.InstanceID || code != http.StatusConflict {
		t.Fatalf("a second update on %s, as read (the machine's was %s) = %d, want 409", read, m.InstanceID, code)
	}
	if code, _ := update("nginx:3", first.InstanceID); code != http.StatusOK {
		t.Fatalf("a second update on the first's version = %d, want 200", code)
	}
	h.clk.Advance(time.Hour)
	if got := h.getMachine("demo", m.ID); got.Config.Image != "nginx:3" || got.State != flaps.StateStarted {
		t.Fatalf("in the end: %s, %s; want nginx:3, started", got.Config.Image, got.State)
	}
}

// crashIn makes a machine read as the Docker backend leaves one whose process
// has just crashed, in the pause before its restart policy starts it again: the
// memory backend's processes never end on their own.
func crashIn(t *testing.T, st *store.Store, app, id string, at time.Time) {
	t.Helper()
	exit := flaps.ExitRequest(flaps.ExitEvent{Restarting: true, ExitCode: 3}, at, 0)
	if err := st.MoveMachineState(app, id, flaps.StateStarted, flaps.StateStopped, flaps.NewEvent(at, flaps.EventExit, "", exit)); err != nil {
		t.Fatal(err)
	}
}

// TestStopBetweenCrashAndRestart: a stop asked for in the pause between a crash
// and the restart is taken and ignored, as on Fly: it changes nothing of the
// machine, records nothing and never reaches the backend, which starts it again.
func TestStopBetweenCrashAndRestart(t *testing.T) {
	st := store.New()
	h, rec := newRecordingHarnessOn(t, st)
	m := h.createStartedMachine("demo")
	crashIn(t, st, "demo", m.ID, h.clk.Now())
	path := "/v1/apps/demo/machines/" + m.ID
	read := func() string {
		t.Helper()
		_, machine := h.do(http.MethodGet, path, nil, nil)
		_, events := h.do(http.MethodGet, path+"/events?limit=50", nil, nil)
		return string(machine) + string(events)
	}
	before, calls := read(), rec.log()
	h.clk.Advance(time.Second)

	for _, body := range []any{nil, map[string]string{"signal": "SIGKILL", "timeout": "10s"}} {
		if code, answer := h.do(http.MethodPost, path+"/stop", body, nil); code != http.StatusOK || strings.TrimSpace(string(answer)) != `{"ok":true}` {
			t.Fatalf("stop %v = %d %s, want 200 {\"ok\":true}", body, code, answer)
		}
	}
	h.clk.Advance(time.Hour)
	if got := read(); got != before {
		t.Fatalf("after a stop in the pause the machine reads\n%s\nwant it as it was\n%s", got, before)
	}
	if got := rec.log(); !slices.Equal(got, calls) {
		t.Fatalf("a stop in the pause reached the backend: %v", got[len(calls):])
	}
	if m, err := st.GetMachine("demo", m.ID); err != nil || !m.AwaitingRestart() {
		t.Fatalf("after a stop in the pause the machine does not await its restart: %s %v", m.State, err)
	}
}

// TestUpdateBetweenCrashAndRestart: an update asked for in the pause between a
// crash and the restart holds the machine, as on Fly, with skip_launch or
// without it and whatever its new restart policy: it does not boot, and the old
// version's policy has nothing left to start.
func TestUpdateBetweenCrashAndRestart(t *testing.T) {
	for name, req := range map[string]flaps.CreateMachineRequest{
		"no policy, skip_launch": {Config: &flaps.MachineConfig{Image: "nginx", Restart: &flaps.Restart{Policy: "no"}}, SkipLaunch: true},
		"always, skip_launch":    {Config: &flaps.MachineConfig{Image: "nginx", Restart: &flaps.Restart{Policy: "always"}}, SkipLaunch: true},
		"always":                 {Config: &flaps.MachineConfig{Image: "nginx", Restart: &flaps.Restart{Policy: "always"}}},
	} {
		st := store.New()
		h, rec := newRecordingHarnessOn(t, st)
		m := h.createStartedMachine("demo")
		crashIn(t, st, "demo", m.ID, h.clk.Now())
		h.ok(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, req, nil)
		h.settle("demo", m.ID, "", flaps.StateStopped)
		if m, _ := st.GetMachine("demo", m.ID); m.AwaitingRestart() {
			t.Errorf("%s: after an update in the pause the machine awaits its restart", name)
		}
		if got, want := rec.log(), "Update demo/"+m.ID+" launch=false"; got[len(got)-1] != want {
			t.Errorf("%s: last backend call %q, want %q", name, got[len(got)-1], want)
		}
	}
}
