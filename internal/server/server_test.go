package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/machine"
)

type harness struct {
	t   *testing.T
	ts  *httptest.Server
	clk *clock.Fake
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, Options{})
}

// newHarnessWith is newHarness with options of the test's own; the version
// and the fake clock are the harness's.
func newHarnessWith(t *testing.T, opts Options) *harness {
	t.Helper()
	clk := clock.NewFake(time.Time{})
	opts.Version, opts.Clock = "test", clk
	s := New(opts)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &harness{t: t, ts: ts, clk: clk}
}

// do performs a request and returns status and raw body.
func (h *harness) do(method, path string, body any, headers map[string]string) (int, []byte) {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, reader)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (h *harness) mustJSON(raw []byte, dst any) {
	h.t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		h.t.Fatalf("unmarshal %s: %v", raw, err)
	}
}

// createStartedMachine creates an app+machine and drives it to started.
func (h *harness) createStartedMachine(app string) flaps.Machine {
	h.t.Helper()
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: app, OrgSlug: "personal"}, nil); code != http.StatusCreated {
		h.t.Fatalf("create app: %d %s", code, body)
	}
	code, body := h.do(http.MethodPost, "/v1/apps/"+app+"/machines", flaps.CreateMachineRequest{
		Config: &flaps.MachineConfig{Image: "nginx"},
	}, nil)
	if code != http.StatusOK {
		h.t.Fatalf("create machine: %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)
	if m.State != flaps.StateCreating {
		h.t.Fatalf("new machine state = %q, want creating", m.State)
	}
	h.clk.Advance(time.Hour) // fire creating -> starting -> started
	return m
}

func TestHealth(t *testing.T) {
	h := newHarness(t)
	code, body := h.do(http.MethodGet, "/_mudflaps/health", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("health status = %d", code)
	}
	var payload struct {
		Status        string   `json:"status"`
		Version       string   `json:"version"`
		Implemented   []string `json:"implemented"`
		Unimplemented []string `json:"unimplemented"`
	}
	h.mustJSON(body, &payload)
	if payload.Status != "ok" || payload.Version != "test" {
		t.Fatalf("unexpected health payload: %+v", payload)
	}
	if len(payload.Implemented) == 0 {
		t.Fatalf("expected a non-empty implemented list: %+v", payload)
	}
	// The roadmap is cleared — every documented endpoint mudflaps targets is now
	// implemented, so the unimplemented list is empty (but still reported).
	if len(payload.Unimplemented) != 0 {
		t.Fatalf("expected an empty unimplemented list, got: %+v", payload.Unimplemented)
	}
}

func TestCreateAndWaitStarted(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	code, body := h.do(http.MethodGet,
		"/v1/apps/demo/machines/"+m.ID+"/wait?state=started&timeout=5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("wait status = %d %s", code, body)
	}
	var wr flaps.WaitResponse
	h.mustJSON(body, &wr)
	if !wr.OK {
		t.Fatalf("wait ok = false")
	}

	// The machine should report started.
	code, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get machine = %d %s", code, body)
	}
	var got flaps.Machine
	h.mustJSON(body, &got)
	if got.State != flaps.StateStarted {
		t.Fatalf("machine state = %q, want started", got.State)
	}
}

// TestUnpullableImageDeployFails is the #61 deploy-failure path: a machine
// created with the UnpullableImage sentinel settles into `failed` (modeling a
// boot-time image-pull failure), so a client that waits for `started` sees a
// deploy that never comes up — mirroring the forum report this feature targets.
func TestUnpullableImageDeployFails(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines", flaps.CreateMachineRequest{
		Config: &flaps.MachineConfig{Image: flaps.UnpullableImage},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("create machine: %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)

	h.clk.Advance(time.Hour) // fire creating -> starting -> failed

	// The machine is observable as failed (how a client learns the deploy died).
	code, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get machine = %d %s", code, body)
	}
	var got flaps.Machine
	h.mustJSON(body, &got)
	if got.State != flaps.StateFailed {
		t.Fatalf("machine state = %q, want failed", got.State)
	}

	// A wait for `started` never falsely reports success — it times out (408).
	done := make(chan int, 1)
	go func() {
		c, _ := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=started&timeout=1", nil, nil)
		done <- c
	}()
	safety := time.After(3 * time.Second)
	for {
		select {
		case c := <-done:
			if c != http.StatusRequestTimeout {
				t.Fatalf("wait-for-started on a failed machine = %d, want 408", c)
			}
			return
		case <-safety:
			t.Fatal("wait-for-started on a failed machine did not time out")
		default:
			h.clk.Advance(500 * time.Millisecond)
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// TestCreateAppRequiresOrgSlug mirrors real Fly, which rejects app creation
// without an org_slug (400) rather than silently creating the app.
func TestCreateAppRequiresOrgSlug(t *testing.T) {
	h := newHarness(t)
	code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "x"}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("create app without org_slug = %d %s, want 400", code, body)
	}
	if !strings.Contains(string(body), "org_slug") {
		t.Fatalf("error body = %s, want it to mention org_slug", body)
	}
}

func TestLeaseBlocksMutationWithoutNonce(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	// Acquire a lease.
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease",
		flaps.AcquireLeaseRequest{TTL: 30}, nil)
	if code != http.StatusOK {
		t.Fatalf("acquire lease = %d %s", code, body)
	}
	var envelope flaps.MachineLease
	h.mustJSON(body, &envelope)
	if envelope.Data == nil || envelope.Data.Nonce == "" {
		t.Fatalf("lease response missing nonce: %s", body)
	}
	nonce := envelope.Data.Nonce

	// A mutation without the nonce is rejected 409.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/stop", nil, nil); code != http.StatusConflict {
		t.Fatalf("stop without nonce = %d %s, want 409", code, body)
	}

	// The same mutation with the nonce succeeds.
	code, body = h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/stop", nil,
		map[string]string{LeaseNonceHeader: nonce})
	if code != http.StatusOK {
		t.Fatalf("stop with nonce = %d %s", code, body)
	}
	// Advance only enough to settle the stop transition; keep the 30s lease alive.
	h.clk.Advance(time.Second)
	code, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=stopped&timeout=5", nil,
		map[string]string{LeaseNonceHeader: nonce})
	if code != http.StatusOK {
		t.Fatalf("wait stopped = %d %s", code, body)
	}

	// Release the lease and confirm mutation is unguarded again.
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID+"/lease", nil,
		map[string]string{LeaseNonceHeader: nonce}); code != http.StatusOK {
		t.Fatalf("release lease = %d %s", code, body)
	}
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start after release = %d %s", code, body)
	}
}

func TestUpdateChurnsInstanceIDOverHTTP(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)

	code, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get after update = %d %s", code, body)
	}
	var got flaps.Machine
	h.mustJSON(body, &got)
	if got.State != flaps.StateStarted {
		t.Fatalf("state after update = %q, want started", got.State)
	}
	if got.InstanceID == m.InstanceID {
		t.Fatalf("instance_id did not churn from %q", m.InstanceID)
	}
	if got.Config == nil || got.Config.Image != "nginx:2" {
		t.Fatalf("config not updated: %+v", got.Config)
	}
}

// TestUpdateReturnsNewInstanceIDSynchronously asserts the fidelity guarantee:
// the update response itself carries the new version (instance_id + replaced
// prior version), and a wait keyed to that new instance_id succeeds once it
// boots — the client never has to discover the new id by polling.
func TestUpdateReturnsNewInstanceIDSynchronously(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	var resp flaps.Machine
	h.mustJSON(body, &resp)

	// The new instance_id and replacing state are in the RESPONSE, before any
	// async boot. (Version history is internal — flaps doesn't expose it on the
	// machine object — so it's asserted at the store level in the machine tests.)
	if resp.InstanceID == m.InstanceID {
		t.Fatalf("update response instance_id did not churn from %q", m.InstanceID)
	}
	if resp.State != flaps.StateReplacing {
		t.Fatalf("update response state = %q, want replacing", resp.State)
	}

	// The new version boots and a wait keyed to the new instance_id succeeds —
	// the client never had to poll to learn the new id.
	h.clk.Advance(time.Hour)
	code, body = h.do(http.MethodGet,
		"/v1/apps/demo/machines/"+m.ID+"/wait?state=started&instance_id="+resp.InstanceID+"&timeout=5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("wait new instance = %d %s", code, body)
	}
}

// TestUpdateWithSkipLaunch: an update with skip_launch records the new version
// without booting it. A machine that has run is replaced and rests in
// stopped, with an update event and no launch; one that never booted stays
// created.
func TestUpdateWithSkipLaunch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		from       string // "started", "stopped" or "created"
		transient  flaps.MachineState
		wantResult flaps.MachineState
	}{
		{"started", "started", flaps.StateReplacing, flaps.StateStopped},
		{"stopped", "stopped", flaps.StateReplacing, flaps.StateStopped},
		{"never booted", "created", flaps.StateCreated, flaps.StateCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			var m flaps.Machine
			if tc.from == "created" {
				if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
					t.Fatalf("create app = %d %s", code, body)
				}
				_, body := h.do(http.MethodPost, "/v1/apps/demo/machines",
					flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}, SkipLaunch: true}, nil)
				h.mustJSON(body, &m)
			} else {
				m = h.createStartedMachine("demo")
			}
			if tc.from == "stopped" {
				if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/stop", nil, nil); code != http.StatusOK {
					t.Fatalf("stop = %d %s", code, body)
				}
				h.clk.Advance(time.Hour)
			}

			code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
				flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}, SkipLaunch: true}, nil)
			if code != http.StatusOK {
				t.Fatalf("update = %d %s", code, body)
			}
			var resp flaps.Machine
			h.mustJSON(body, &resp)
			if resp.State != tc.transient || resp.InstanceID == m.InstanceID {
				t.Fatalf("update response: state %q instance %q, want %q and a new instance", resp.State, resp.InstanceID, tc.transient)
			}

			h.clk.Advance(time.Hour)
			_, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
			var got flaps.Machine
			h.mustJSON(body, &got)
			if got.State != tc.wantResult || got.InstanceID != resp.InstanceID || got.Config.Image != "nginx:2" {
				t.Fatalf("after update: state %q instance %q image %q, want %q, %q, nginx:2",
					got.State, got.InstanceID, got.Config.Image, tc.wantResult, resp.InstanceID)
			}
			if tc.from != "created" {
				if ev := got.Events[0]; ev.Type != flaps.EventUpdate || ev.Status != string(flaps.StateStopped) {
					t.Fatalf("last event = %+v, want update/stopped", ev)
				}
			}
			launches := func(events []flaps.MachineEvent) (n int) {
				for _, ev := range events {
					if ev.Type == flaps.EventLaunch {
						n++
					}
				}
				return n
			}
			if launches(got.Events) != launches(resp.Events) {
				t.Fatalf("the update launched the machine: %+v", got.Events)
			}
			code, _ = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state="+string(tc.wantResult)+"&instance_id="+resp.InstanceID+"&timeout=5", nil, nil)
			if code != http.StatusOK {
				t.Fatalf("wait %s on the new instance = %d", tc.wantResult, code)
			}
		})
	}
}

// TestStartWhileReplaced: a machine started while an update with skip_launch
// still replaces it does not read stopped on the way to started: a client that
// polls it would take the new version for one that ended at once.
func TestStartWhileReplaced(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	path := "/v1/apps/demo/machines/" + m.ID
	var updated flaps.Machine
	h.ok(http.MethodPost, path, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}, SkipLaunch: true}, &updated)
	h.clk.Advance(machine.DefaultDelays().Update / 2)
	h.ok(http.MethodPost, path+"/start", nil, nil)

	h.clk.Advance(machine.DefaultDelays().Update / 2) // the replacement ends
	if got := h.getMachine("demo", m.ID); got.State != flaps.StateStarting {
		t.Fatalf("state once replaced = %s, want starting", got.State)
	}
	h.clk.Advance(machine.DefaultDelays().Start)
	if got := h.getMachine("demo", m.ID); got.State != flaps.StateStarted || got.InstanceID != updated.InstanceID {
		t.Fatalf("machine in the end = %s at %s, want started at %s", got.State, got.InstanceID, updated.InstanceID)
	}
	if got := history(h.events("demo", m.ID, "")); !strings.HasSuffix(got, "promote created flyd, start starting user, start started flyd") {
		t.Fatalf("events = %s, want the start alone after the promotion", got)
	}

	// A start the update came after does not count: the machine rests.
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	h.ok(http.MethodPost, path+"/start", nil, nil)
	h.clk.Advance(machine.DefaultDelays().Start / 2)
	h.ok(http.MethodPost, path, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:3"}, SkipLaunch: true}, &updated)
	h.clk.Advance(time.Hour)
	if got := h.getMachine("demo", m.ID); got.State != flaps.StateStopped || got.InstanceID != updated.InstanceID {
		t.Fatalf("machine updated after its start = %s at %s, want stopped at %s", got.State, got.InstanceID, updated.InstanceID)
	}
}

// TestStartWhileAnUpdateWaits: as on Fly, a start is refused while an update
// waits to be promoted and the machine reads replacing, at its old version. It
// changes nothing, and one sent again after the replacement boots the new
// version.
func TestStartWhileAnUpdateWaits(t *testing.T) {
	const wait = 10 * time.Second // 80 secrets versions, at 8 a second
	for _, tc := range []struct {
		name       string
		delay      time.Duration
		secrets    uint64
		skipLaunch bool
		rests      flaps.MachineState
	}{
		{"promote delay", wait, 0, true, flaps.StateStopped},
		{"promote delay, launching", wait, 0, false, flaps.StateStarted},
		{"secrets to come", 0, 80, true, flaps.StateStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarnessWith(t, Options{SecretsVersionRate: 8, UpdatePromoteDelay: tc.delay})
			m := h.createStartedMachine("demo")
			path := "/v1/apps/demo/machines/" + m.ID
			req := flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}, SkipLaunch: tc.skipLaunch}
			if tc.secrets > 0 {
				ahead := h.setSecret("demo", "TOKEN") + tc.secrets
				req.MinSecretsVersion = &ahead
			}
			var updated flaps.Machine
			h.ok(http.MethodPost, path, req, &updated)
			before := h.getMachine("demo", m.ID)
			if before.State != flaps.StateReplacing || before.InstanceID != m.InstanceID {
				t.Fatalf("machine while the update waits = %s at %s, want replacing at %s", before.State, before.InstanceID, m.InstanceID)
			}

			const want = `{"error":"failed_precondition: machine getting replaced, refusing to start. Retry the start request after the replacement finishes"}`
			code, body := h.do(http.MethodPost, path+"/start", nil, nil)
			if code != http.StatusPreconditionFailed || strings.TrimSpace(string(body)) != want {
				t.Fatalf("start = %d %s, want 412 %s", code, body, want)
			}
			h.clk.Advance(wait - time.Millisecond) // a start the backend was given would show by now
			if after := h.getMachine("demo", m.ID); !reflect.DeepEqual(after, before) {
				t.Fatalf("a refused start changed the machine:\n%+v\nwant\n%+v", after, before)
			}

			h.clk.Advance(time.Hour)
			if got := h.getMachine("demo", m.ID); got.State != tc.rests || got.InstanceID != updated.InstanceID {
				t.Fatalf("machine once replaced = %s at %s, want %s at %s", got.State, got.InstanceID, tc.rests, updated.InstanceID)
			}
			if code, body := h.do(http.MethodPost, path+"/start", nil, nil); code != http.StatusOK || !strings.Contains(string(body), `"previous_state":"`+string(tc.rests)+`"`) {
				t.Fatalf("start once replaced = %d %s, want 200 from %s", code, body, tc.rests)
			}
			h.clk.Advance(time.Hour)
			if got := h.getMachine("demo", m.ID); got.State != flaps.StateStarted || got.InstanceID != updated.InstanceID {
				t.Fatalf("machine in the end = %s at %s, want started at %s", got.State, got.InstanceID, updated.InstanceID)
			}
		})
	}
}

// TestUpdateBootsOnlyARunningMachine: as on Fly, an update without skip_launch
// boots the new version only if the machine was started. One that is created,
// stopped or suspended is replaced and rests in stopped with the new version,
// and a start boots it.
func TestUpdateBootsOnlyARunningMachine(t *testing.T) {
	for _, tc := range []struct {
		from, want flaps.MachineState
	}{
		{flaps.StateStarted, flaps.StateStarted},
		{flaps.StateStopped, flaps.StateStopped},
		{flaps.StateSuspended, flaps.StateStopped},
		{flaps.StateCreated, flaps.StateStopped},
	} {
		t.Run(string(tc.from), func(t *testing.T) {
			h := newHarness(t)
			m := h.createStartedMachine("demo")
			switch tc.from {
			case flaps.StateStopped:
				h.settle("demo", m.ID, "stop", flaps.StateStopped)
			case flaps.StateSuspended:
				h.settle("demo", m.ID, "suspend", flaps.StateSuspended)
			case flaps.StateCreated:
				m = h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
			}
			code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
				flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
			if code != http.StatusOK {
				t.Fatalf("update = %d %s", code, body)
			}
			var resp flaps.Machine
			h.mustJSON(body, &resp)
			h.clk.Advance(time.Hour)
			got := h.getMachine("demo", m.ID)
			if got.State != tc.want || got.InstanceID != resp.InstanceID || got.Config.Image != "nginx:2" {
				t.Fatalf("after the update: state %q instance %q image %q, want %q, %q, nginx:2",
					got.State, got.InstanceID, got.Config.Image, tc.want, resp.InstanceID)
			}
			if tc.want == flaps.StateStopped {
				h.settle("demo", m.ID, "start", flaps.StateStarted)
			}
		})
	}
}

// TestAcquireLeaseConflictReturnsHeldLease asserts that a second acquire on a
// held lease returns a MachineLease envelope (status/code/message + holder), not
// a plain error — and that the holder's nonce is never leaked.
func TestAcquireLeaseConflictReturnsHeldLease(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	// First acquire succeeds and yields a nonce.
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease",
		flaps.AcquireLeaseRequest{TTL: 30}, nil)
	if code != http.StatusOK {
		t.Fatalf("first acquire = %d %s", code, body)
	}
	var held flaps.MachineLease
	h.mustJSON(body, &held)
	if held.Data == nil || held.Data.Nonce == "" {
		t.Fatalf("first acquire missing nonce: %s", body)
	}
	heldNonce := held.Data.Nonce

	// Second acquire (no nonce) conflicts and returns the envelope.
	code, body = h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease",
		flaps.AcquireLeaseRequest{}, nil)
	if code != http.StatusConflict {
		t.Fatalf("second acquire = %d %s, want 409", code, body)
	}
	var conflict flaps.MachineLease
	h.mustJSON(body, &conflict)
	if conflict.Status != "error" || conflict.Code != "lease_currently_held" {
		t.Fatalf("conflict envelope = %+v, want status=error code=lease_currently_held", conflict)
	}
	if conflict.Message == "" {
		t.Fatalf("conflict envelope missing message: %s", body)
	}
	if conflict.Data == nil || conflict.Data.Owner == "" || conflict.Data.ExpiresAt == 0 {
		t.Fatalf("conflict envelope missing holder data: %s", body)
	}
	// The holder's nonce must never appear in a conflict body.
	if conflict.Data.Nonce != "" {
		t.Fatalf("conflict body leaked the holder nonce %q", conflict.Data.Nonce)
	}
	if conflict.Data.Nonce == heldNonce && heldNonce != "" {
		t.Fatalf("conflict body exposed the real nonce")
	}
}

// TestSuspendAndResume covers the suspend lifecycle: started -> suspending ->
// suspended, then resume via start -> started. It also checks the mutation is
// lease-gated.
func TestSuspendAndResume(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/suspend", nil, nil); code != http.StatusOK {
		t.Fatalf("suspend = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodGet,
		"/v1/apps/demo/machines/"+m.ID+"/wait?state=suspended&timeout=5", nil, nil); code != http.StatusOK {
		t.Fatalf("wait suspended = %d %s", code, body)
	}

	// Resume with a normal start.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start (resume) = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	code, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get after resume = %d %s", code, body)
	}
	var got flaps.Machine
	h.mustJSON(body, &got)
	if got.State != flaps.StateStarted {
		t.Fatalf("state after resume = %q, want started", got.State)
	}
}

// TestSuspendIsLeaseGated confirms suspend obeys an active lease.
func TestSuspendIsLeaseGated(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease",
		flaps.AcquireLeaseRequest{TTL: 30}, nil)
	if code != http.StatusOK {
		t.Fatalf("acquire lease = %d %s", code, body)
	}
	var env flaps.MachineLease
	h.mustJSON(body, &env)
	nonce := env.Data.Nonce

	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/suspend", nil, nil); code != http.StatusConflict {
		t.Fatalf("suspend without nonce = %d %s, want 409", code, body)
	}
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/suspend", nil,
		map[string]string{LeaseNonceHeader: nonce}); code != http.StatusOK {
		t.Fatalf("suspend with nonce = %d %s", code, body)
	}
}

// TestMachineMetadataCRUD covers set/get/delete on machine metadata — the
// ownership-marker surface — and that changes are reflected on the machine.
func TestMachineMetadataCRUD(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	// Set managed-by: chant.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/metadata/managed-by",
		map[string]string{"value": "chant"}, nil); code != http.StatusNoContent {
		t.Fatalf("set metadata = %d %s, want 204", code, body)
	}

	// Get returns the map.
	code, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/metadata", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get metadata = %d %s", code, body)
	}
	var md map[string]string
	h.mustJSON(body, &md)
	if md["managed-by"] != "chant" {
		t.Fatalf("metadata = %+v, want managed-by=chant", md)
	}

	// The key is also visible on the machine object.
	code, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get machine = %d %s", code, body)
	}
	var got flaps.Machine
	h.mustJSON(body, &got)
	if got.Config == nil || got.Config.Metadata["managed-by"] != "chant" {
		t.Fatalf("machine metadata not reflected: %+v", got.Config)
	}

	// Delete removes it.
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID+"/metadata/managed-by", nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete metadata = %d %s, want 204", code, body)
	}
	code, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/metadata", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get metadata after delete = %d %s", code, body)
	}
	// Use a fresh map: unmarshaling into a populated map would not clear keys.
	var after map[string]string
	h.mustJSON(body, &after)
	if _, ok := after["managed-by"]; ok {
		t.Fatalf("metadata key not deleted: %+v", after)
	}
}

// TestCordonUncordon covers the cordon endpoints and their lease gating.
func TestCordonUncordon(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/cordon", nil, nil); code != http.StatusOK {
		t.Fatalf("cordon = %d %s", code, body)
	}
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/uncordon", nil, nil); code != http.StatusOK {
		t.Fatalf("uncordon = %d %s", code, body)
	}

	// Cordon is lease-gated.
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease",
		flaps.AcquireLeaseRequest{TTL: 30}, nil)
	if code != http.StatusOK {
		t.Fatalf("acquire lease = %d %s", code, body)
	}
	var env flaps.MachineLease
	h.mustJSON(body, &env)
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/cordon", nil, nil); code != http.StatusConflict {
		t.Fatalf("cordon without nonce = %d %s, want 409", code, body)
	}
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/cordon", nil,
		map[string]string{LeaseNonceHeader: env.Data.Nonce}); code != http.StatusOK {
		t.Fatalf("cordon with nonce = %d %s", code, body)
	}
}

// TestStopAndRestartAcceptInputs confirms stop honors a StopMachineInput body
// and restart honors ?force_stop= without error.
func TestStopAndRestartAcceptInputs(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/stop",
		flaps.StopMachineInput{Signal: "SIGTERM", Timeout: "30s"}, nil); code != http.StatusOK {
		t.Fatalf("stop with input = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/restart?force_stop=true", nil, nil); code != http.StatusOK {
		t.Fatalf("restart force_stop = %d %s", code, body)
	}
}

// machineIn creates a machine in app (which must exist) with the given request
// and returns it as the create answered.
func (h *harness) machineIn(app string, req flaps.CreateMachineRequest) flaps.Machine {
	h.t.Helper()
	if req.Config == nil {
		req.Config = &flaps.MachineConfig{Image: "nginx"}
	}
	code, body := h.do(http.MethodPost, "/v1/apps/"+app+"/machines", req, nil)
	if code != http.StatusOK {
		h.t.Fatalf("create machine: %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)
	return m
}

// getMachine reads a machine back.
func (h *harness) getMachine(app, id string) flaps.Machine {
	h.t.Helper()
	code, body := h.do(http.MethodGet, "/v1/apps/"+app+"/machines/"+id, nil, nil)
	if code != http.StatusOK {
		h.t.Fatalf("get machine: %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)
	return m
}

// settle makes a lifecycle call (an empty op is none) and lets it settle; the
// machine must then be in want.
func (h *harness) settle(app, id, op string, want flaps.MachineState) {
	h.t.Helper()
	if op != "" {
		if code, body := h.do(http.MethodPost, "/v1/apps/"+app+"/machines/"+id+"/"+op, nil, nil); code != http.StatusOK {
			h.t.Fatalf("%s: %d %s", op, code, body)
		}
	}
	h.clk.Advance(time.Hour)
	if got := h.getMachine(app, id).State; got != want {
		h.t.Fatalf("state after %q = %s, want %s", op, got, want)
	}
}

// TestRestartOnlyFromStartedOrStopped: as on Fly, a restart is refused with
// 412 unless the machine is started or stopped — also while it is created
// (skip_launch), still booting, or suspended — and the refusal changes nothing.
func TestRestartOnlyFromStartedOrStopped(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	refused := func(id string, state flaps.MachineState) {
		t.Helper()
		code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+id+"/restart", nil, nil)
		if code != http.StatusPreconditionFailed ||
			!strings.Contains(string(body), "failed_precondition: unable to restart machine, not currently started or stopped") {
			t.Fatalf("restart of a %s machine = %d %s, want 412 failed_precondition", state, code, body)
		}
		if got := h.getMachine("demo", id).State; got != state {
			t.Fatalf("a refused restart moved the machine from %s to %s", state, got)
		}
	}

	created := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	refused(created.ID, flaps.StateCreated)

	m := h.machineIn("demo", flaps.CreateMachineRequest{})
	refused(m.ID, flaps.StateCreating) // still booting
	h.settle("demo", m.ID, "", flaps.StateStarted)
	h.settle("demo", m.ID, "restart", flaps.StateStarted)
	h.settle("demo", m.ID, "suspend", flaps.StateSuspended)
	refused(m.ID, flaps.StateSuspended)
	h.settle("demo", m.ID, "start", flaps.StateStarted)
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	h.settle("demo", m.ID, "restart", flaps.StateStarted)
}

// TestStopAcceptsDurationStringTimeout is the regression for audit H1: fly-go
// sends `timeout` as a duration string ("0s"), and stop must accept it, not 400.
func TestStopAcceptsDurationStringTimeout(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	// Raw JSON matching fly-go's exact StopMachineInput wire shape.
	for _, body := range []string{`{"id":"x","timeout":"0s"}`, `{"timeout":"10s","signal":"SIGTERM"}`} {
		req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/v1/apps/demo/machines/"+m.ID+"/stop", strings.NewReader(body))
		resp, err := h.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("stop request: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stop %s -> %d, want 200", body, resp.StatusCode)
		}
	}
}

// TestSkipLaunchRestsInCreated is the regression for audit M1.
func TestSkipLaunchRestsInCreated(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines",
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}, SkipLaunch: true}, nil)
	if code != http.StatusOK {
		t.Fatalf("create = %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)
	if m.State != flaps.StateCreated {
		t.Fatalf("skip_launch state = %q, want created", m.State)
	}
	// Give the clock a shove; a skip_launch machine must not drift to started.
	h.clk.Advance(time.Hour)
	_, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	h.mustJSON(body, &m)
	if m.State != flaps.StateCreated {
		t.Fatalf("skip_launch state after advance = %q, want created", m.State)
	}
}

// TestCreatedStaysWithoutSettleDelay: without a CreatedSettleDelay nothing
// changes. A skip_launch machine stays created, however long, and a start
// boots it.
func TestCreatedStaysWithoutSettleDelay(t *testing.T) {
	h := newHarness(t)
	h.createStartedMachine("demo")
	m := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	h.clk.Advance(24 * time.Hour)
	if got := h.getMachine("demo", m.ID).State; got != flaps.StateCreated {
		t.Fatalf("state a day later = %q, want created", got)
	}
	h.settle("demo", m.ID, "start", flaps.StateStarted)
}

// TestCreatedSettlesAtOnce: with a CreatedSettleDelay of 0s the machine
// settles in stopped at the first tick of the clock; until then it is created
// and a start answers 412, and once stopped a start boots it.
func TestCreatedSettlesAtOnce(t *testing.T) {
	var zero time.Duration
	h := newHarnessWith(t, Options{CreatedSettleDelay: &zero})
	h.createStartedMachine("demo")
	m := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	if m.State != flaps.StateCreated {
		t.Fatalf("skip_launch state = %q, want created", m.State)
	}
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/start", nil, nil); code != http.StatusPreconditionFailed {
		t.Fatalf("start of a created machine = %d %s, want 412", code, body)
	}
	h.clk.Advance(0)
	if got := h.getMachine("demo", m.ID).State; got != flaps.StateStopped {
		t.Fatalf("state with no time passed = %q, want stopped", got)
	}
	h.settle("demo", m.ID, "start", flaps.StateStarted)
}

// TestZeroCreatedSettleDelayDuringAnUpdate: with a CreatedSettleDelay of 0s,
// an update that replaces the created machine before it settles is waited
// for, without spinning, and the machine does not stay created.
func TestZeroCreatedSettleDelayDuringAnUpdate(t *testing.T) {
	var zero time.Duration
	h := newHarnessWith(t, Options{CreatedSettleDelay: &zero})
	h.createStartedMachine("demo")
	m := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{
		Config: &flaps.MachineConfig{Image: "nginx:2"},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	switch got := h.getMachine("demo", m.ID).State; got {
	case flaps.StateStarted, flaps.StateStopped:
	default:
		t.Fatalf("state after the update = %q, want it settled", got)
	}
}

// TestCreatedSettlesToStopped: with a short CreatedSettleDelay (Fly's 3.2 s) a
// skip_launch machine behaves as on Fly. A start answers 412 while it is
// created; after the delay it is stopped, with an update event and the same
// version, a wait for "settled" ends there, and a start answers 200 and boots
// it.
func TestCreatedSettlesToStopped(t *testing.T) {
	delay := 3200 * time.Millisecond
	h := newHarnessWith(t, Options{CreatedSettleDelay: &delay})
	h.createStartedMachine("demo")
	m := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	if m.State != flaps.StateCreated {
		t.Fatalf("skip_launch state = %q, want created", m.State)
	}
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/start", nil, nil)
	if code != http.StatusPreconditionFailed || !strings.Contains(string(body), "failed_precondition: unable to start machine from current state: 'created'") {
		t.Fatalf("start of a created machine = %d %s, want 412", code, body)
	}

	type result struct {
		code int
		body []byte
	}
	done := make(chan result, 1)
	go func() {
		c, b := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=settled&timeout=10", nil, nil)
		done <- result{c, b}
	}()
	time.Sleep(100 * time.Millisecond) // the wait has read the machine by now
	h.clk.Advance(3 * time.Second)
	select {
	case res := <-done:
		t.Fatalf("the wait for settled ended while the machine was created: %d %s", res.code, res.body)
	default:
	}
	if got := h.getMachine("demo", m.ID); got.State != flaps.StateCreated {
		t.Fatalf("state before the delay = %q, want created", got.State)
	}
	h.clk.Advance(200 * time.Millisecond)
	select {
	case res := <-done:
		if res.code != http.StatusOK {
			t.Fatalf("wait for settled = %d %s, want 200", res.code, res.body)
		}
	case <-time.After(3 * time.Second):
		h.clk.Advance(time.Minute) // release the wait
		t.Fatal("the wait for settled did not end at stopped")
	}
	got := h.getMachine("demo", m.ID)
	if got.State != flaps.StateStopped || got.InstanceID != m.InstanceID {
		t.Fatalf("after the delay: state %q instance %q, want stopped, %q", got.State, got.InstanceID, m.InstanceID)
	}
	if ev := got.Events[0]; ev.Type != flaps.EventUpdate || ev.Status != string(flaps.StateStopped) {
		t.Fatalf("last event = %+v, want update/stopped", ev)
	}
	h.settle("demo", m.ID, "start", flaps.StateStarted)
}

// TestCreatedSettlesAfterAnUpdate: an update with skip_launch leaves a created
// machine created, with a new version; it still settles in stopped once the
// delay has passed, and a start boots it.
func TestCreatedSettlesAfterAnUpdate(t *testing.T) {
	delay := 3200 * time.Millisecond
	h := newHarnessWith(t, Options{CreatedSettleDelay: &delay})
	h.createStartedMachine("demo")
	m := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}, SkipLaunch: true}, nil)
	if code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	got := h.getMachine("demo", m.ID)
	if got.State != flaps.StateCreated || got.InstanceID == m.InstanceID {
		t.Fatalf("after the update: state %q instance %q, want created with a new version", got.State, got.InstanceID)
	}
	h.clk.Advance(delay)
	if got := h.getMachine("demo", m.ID); got.State != flaps.StateStopped {
		t.Fatalf("state after the delay = %q, want stopped", got.State)
	}
	h.settle("demo", m.ID, "start", flaps.StateStarted)
}

// TestNegativeCreatedSettleDelay: a delay cannot be negative.
func TestNegativeCreatedSettleDelay(t *testing.T) {
	d := -time.Second
	if _, err := Open(Options{CreatedSettleDelay: &d}); err == nil || !strings.Contains(err.Error(), "created settle delay") {
		t.Fatalf("Open with a negative delay: %v, want an error", err)
	}
}

// TestDestroyReapsAndBlocksResurrection is the regression for audit M2.
func TestDestroyReapsAndBlocksResurrection(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID+"?force=true", nil, nil); code != http.StatusOK {
		t.Fatalf("destroy = %d %s", code, body)
	}
	// While destroying (before reap), a mutating op is rejected, not obeyed.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/start", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("start while destroying = %d %s, want 400", code, body)
	}
	// After the destroy settles, the machine is reaped (gone).
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("get after reap = %d %s, want 404", code, body)
	}
	// wait?state=destroyed is still satisfied by the machine being gone.
	if code, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=destroyed&timeout=5", nil, nil); code != http.StatusOK {
		t.Fatalf("wait destroyed after reap = %d %s", code, body)
	}
}

// TestWaitHonorsVersionFilter is the regression for audit M3 (version filter):
// fly-go scopes a wait with `version`, which must match the machine's current
// instance_id; a stale version must not match.
func TestWaitHonorsVersionFilter(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	// A wait keyed to the current version succeeds immediately.
	if code, body := h.do(http.MethodGet,
		"/v1/apps/demo/machines/"+m.ID+"/wait?state=started&version="+m.InstanceID+"&timeout=5", nil, nil); code != http.StatusOK {
		t.Fatalf("wait current version = %d %s", code, body)
	}
	// A wait keyed to a stale version times out (never matches the current one).
	done := make(chan int, 1)
	go func() {
		c, _ := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=started&version=STALE&timeout=1", nil, nil)
		done <- c
	}()
	safety := time.After(3 * time.Second)
	for {
		select {
		case c := <-done:
			if c != http.StatusRequestTimeout {
				t.Fatalf("stale-version wait = %d, want 408", c)
			}
			return
		case <-safety:
			t.Fatal("stale-version wait did not time out")
		default:
			h.clk.Advance(500 * time.Millisecond)
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// TestWaitAbortsWhenItsVersionIsReplaced: a wait for the machine's current
// version that an update replaces before the state is reached answers 409, as
// on Fly ("aborted: machine version was replaced while waiting for desired
// state, started").
func TestWaitAbortsWhenItsVersionIsReplaced(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	version := h.getMachine("demo", m.ID).InstanceID

	type result struct {
		code int
		body []byte
	}
	done := make(chan result, 1)
	go func() {
		c, b := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=started&version="+version+"&timeout=5", nil, nil)
		done <- result{c, b}
	}()
	time.Sleep(100 * time.Millisecond) // the wait has read the machine by now
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil); code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	select {
	case res := <-done:
		if res.code != http.StatusConflict ||
			!strings.Contains(string(res.body), "aborted: machine version was replaced while waiting for desired state, started") {
			t.Fatalf("wait on a replaced version = %d %s, want 409 aborted", res.code, res.body)
		}
	case <-time.After(3 * time.Second):
		h.clk.Advance(time.Minute) // release the wait
		t.Fatal("the wait did not end when its version was replaced")
	}
}

// TestWaitHonorsRepeatableState is the regression for audit M3 (repeatable
// state, folding in #23): any of several requested states satisfies the wait.
func TestWaitHonorsRepeatableState(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	// Machine is started; a wait for stopped OR started matches immediately.
	if code, body := h.do(http.MethodGet,
		"/v1/apps/demo/machines/"+m.ID+"/wait?state=stopped&state=started&timeout=5", nil, nil); code != http.StatusOK {
		t.Fatalf("multi-state wait (started present) = %d %s", code, body)
	}
	// Stop it, then a wait for stopped OR suspended matches once stopped.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodGet,
		"/v1/apps/demo/machines/"+m.ID+"/wait?state=stopped&state=suspended&timeout=5", nil, nil); code != http.StatusOK {
		t.Fatalf("multi-state wait (stopped) = %d %s", code, body)
	}
}

func TestDestroyAndWaitDestroyed(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID+"?force=true", nil, nil); code != http.StatusOK {
		t.Fatalf("destroy = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)

	code, body := h.do(http.MethodGet,
		"/v1/apps/demo/machines/"+m.ID+"/wait?state=destroyed&timeout=5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("wait destroyed = %d %s", code, body)
	}
	var wr flaps.WaitResponse
	h.mustJSON(body, &wr)
	if !wr.OK {
		t.Fatalf("wait destroyed ok = false")
	}
}

// TestWaitTimesOut drives the injected clock past the wait deadline and asserts
// a 408. The wait runs on the httptest server's goroutine while the test keeps
// advancing the fake clock until the handler returns — no race and no
// multi-second real sleep.
func TestWaitTimesOut(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	// skip_launch leaves the machine in 'created', so it never reaches 'started'.
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines",
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}, SkipLaunch: true}, nil)
	if code != http.StatusOK {
		t.Fatalf("create machine = %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)

	done := make(chan int, 1)
	go func() {
		c, _ := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=started&timeout=1", nil, nil)
		done <- c
	}()

	safety := time.After(3 * time.Second)
	for {
		select {
		case c := <-done:
			if c != http.StatusRequestTimeout {
				t.Fatalf("wait returned %d, want 408", c)
			}
			return
		case <-safety:
			t.Fatal("wait did not time out")
		default:
			h.clk.Advance(500 * time.Millisecond)
			time.Sleep(2 * time.Millisecond)
		}
	}
}

func TestSignalMachine(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	base := "/v1/apps/demo/machines/" + m.ID

	if code, body := h.do(http.MethodPost, base+"/signal", flaps.SignalRequest{Signal: "SIGTERM"}, nil); code != http.StatusOK {
		t.Fatalf("signal SIGTERM = %d %s, want 200", code, body)
	}
	if code, _ := h.do(http.MethodPost, base+"/signal", flaps.SignalRequest{Signal: "SIGBOGUS"}, nil); code != http.StatusBadRequest {
		t.Fatalf("invalid signal, want 400")
	}
	if code, _ := h.do(http.MethodPost, base+"/signal", flaps.SignalRequest{}, nil); code != http.StatusBadRequest {
		t.Fatalf("missing signal, want 400")
	}
	if code, _ := h.do(http.MethodPost, "/v1/apps/demo/machines/nope/signal", flaps.SignalRequest{Signal: "SIGKILL"}, nil); code != http.StatusNotFound {
		t.Fatalf("signal unknown machine, want 404")
	}
}

// TestCordonSurfacedOnMachine is the regression for audit M4: cordon status is
// readable on the machine object.
func TestCordonSurfacedOnMachine(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")

	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/cordon", nil, nil); code != http.StatusOK {
		t.Fatalf("cordon = %d %s", code, body)
	}
	_, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	var got flaps.Machine
	h.mustJSON(body, &got)
	if !got.Cordoned {
		t.Fatalf("machine cordoned = false after cordon, want true: %s", body)
	}
	if code, _ := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/uncordon", nil, nil); code != http.StatusOK {
		t.Fatalf("uncordon = %d", code)
	}
	_, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	h.mustJSON(body, &got)
	if got.Cordoned {
		t.Fatalf("machine cordoned = true after uncordon, want false")
	}
}

// TestExecMachine covers POST .../exec: mudflaps returns a deterministic
// ExecResponse (it cannot run a real command).
func TestExecMachine(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	base := "/v1/apps/demo/machines/" + m.ID

	code, body := h.do(http.MethodPost, base+"/exec", flaps.MachineExecRequest{Command: []string{"echo", "hi"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("exec = %d %s, want 200", code, body)
	}
	var res flaps.ExecResponse
	h.mustJSON(body, &res)
	if res.ExitCode != 0 || res.Stdout != "echo hi\n" {
		t.Fatalf("exec response = %+v", res)
	}
	if code, _ := h.do(http.MethodPost, base+"/exec", flaps.MachineExecRequest{}, nil); code != http.StatusBadRequest {
		t.Fatalf("exec with no command, want 400")
	}
	if code, _ := h.do(http.MethodPost, "/v1/apps/demo/machines/nope/exec", flaps.MachineExecRequest{Cmd: "ls"}, nil); code != http.StatusNotFound {
		t.Fatalf("exec unknown machine, want 404")
	}
}

// TestExecNeedsARunningMachine: exec runs only in a started machine. Fly
// answers 412 "failed_precondition: machine not running" for a suspended one;
// mudflaps answers the same for every other state, and the backend never sees
// the command.
func TestExecNeedsARunningMachine(t *testing.T) {
	h, rec := newRecordingHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	exec := func(id string) (int, []byte) {
		return h.do(http.MethodPost, "/v1/apps/demo/machines/"+id+"/exec", flaps.MachineExecRequest{Command: []string{"true"}}, nil)
	}
	refused := func(id string, state flaps.MachineState) {
		t.Helper()
		before := len(rec.log())
		code, body := exec(id)
		if code != http.StatusPreconditionFailed || !strings.Contains(string(body), "failed_precondition: machine not running") {
			t.Fatalf("exec in a %s machine = %d %s, want 412 machine not running", state, code, body)
		}
		if after := rec.log(); len(after) != before {
			t.Fatalf("a refused exec reached the backend: %v", after[before:])
		}
	}

	created := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	refused(created.ID, flaps.StateCreated)
	m := h.machineIn("demo", flaps.CreateMachineRequest{})
	refused(m.ID, flaps.StateCreating)
	h.settle("demo", m.ID, "", flaps.StateStarted)
	if code, body := exec(m.ID); code != http.StatusOK {
		t.Fatalf("exec in a started machine = %d %s, want 200", code, body)
	}
	h.settle("demo", m.ID, "suspend", flaps.StateSuspended)
	refused(m.ID, flaps.StateSuspended)
	h.settle("demo", m.ID, "start", flaps.StateStarted)
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	refused(m.ID, flaps.StateStopped)
}

// TestPsMachine covers GET .../ps: a deterministic process list.
func TestPsMachine(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	base := "/v1/apps/demo/machines/" + m.ID

	code, body := h.do(http.MethodGet, base+"/ps", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("ps = %d %s, want 200", code, body)
	}
	var procs []flaps.ProcessStat
	h.mustJSON(body, &procs)
	if len(procs) == 0 || procs[0].PID != 1 {
		t.Fatalf("ps response = %+v", procs)
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/demo/machines/nope/ps", nil, nil); code != http.StatusNotFound {
		t.Fatalf("ps unknown machine, want 404")
	}
}

func TestNotFoundPaths(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.do(http.MethodGet, "/v1/apps/nope", nil, nil); code != http.StatusNotFound {
		t.Fatalf("missing app = %d, want 404", code)
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/nope/machines/x", nil, nil); code != http.StatusNotFound {
		t.Fatalf("missing machine app = %d, want 404", code)
	}
}

// TestClampTimeoutFloor is the regression for the audit clampTimeout finding:
// non-positive/garbage timeouts clamp to the 1s floor, not the 60s ceiling.
func TestClampTimeoutFloor(t *testing.T) {
	cases := map[string]time.Duration{
		"":    60 * time.Second, // unspecified -> default max
		"0":   time.Second,      // non-positive -> floor
		"-5":  time.Second,
		"abc": time.Second, // garbage -> floor
		"30":  30 * time.Second,
		"120": 60 * time.Second, // above ceiling -> max
	}
	for raw, want := range cases {
		if got := clampTimeout(raw); got != want {
			t.Fatalf("clampTimeout(%q) = %v, want %v", raw, got, want)
		}
	}
}

// TestUpdatePromotedAfterADelay: with an UpdatePromoteDelay an update is
// asynchronous, as on Fly. The response carries the new version, created;
// reads keep the old version and config, replacing, until the delay ends; a
// wait for the old version then answers 409, and one for the new version
// succeeds once it is started.
func TestUpdatePromotedAfterADelay(t *testing.T) {
	h := newHarnessWith(t, Options{UpdatePromoteDelay: 3 * time.Second})
	m := h.createStartedMachine("demo")

	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	var resp flaps.Machine
	h.mustJSON(body, &resp)
	if resp.State != flaps.StateCreated || resp.InstanceID == m.InstanceID || resp.Config.Image != "nginx:2" {
		t.Fatalf("update response: state %q instance %q image %q, want created, a new instance, nginx:2", resp.State, resp.InstanceID, resp.Config.Image)
	}
	got := h.getMachine("demo", m.ID)
	if got.State != flaps.StateReplacing || got.InstanceID != m.InstanceID || got.Config.Image != "nginx" {
		t.Fatalf("during the delay: state %q instance %q image %q, want replacing, the old instance, nginx", got.State, got.InstanceID, got.Config.Image)
	}

	// A wait for the version reads show, as a client that reads the machine
	// after the update would send.
	type result struct {
		code int
		body []byte
	}
	done := make(chan result, 1)
	go func() {
		c, b := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=started&version="+m.InstanceID+"&timeout=10", nil, nil)
		done <- result{c, b}
	}()
	time.Sleep(100 * time.Millisecond) // the wait has read the machine by now
	h.clk.Advance(2 * time.Second)
	if got := h.getMachine("demo", m.ID); got.InstanceID != m.InstanceID {
		t.Fatalf("instance before the delay ended = %q, want the old one", got.InstanceID)
	}
	select {
	case res := <-done:
		t.Fatalf("the wait ended before the promotion: %d %s", res.code, res.body)
	default:
	}

	h.clk.Advance(time.Second)
	select {
	case res := <-done:
		if res.code != http.StatusConflict {
			t.Fatalf("wait on the old version = %d %s, want 409", res.code, res.body)
		}
	case <-time.After(3 * time.Second):
		h.clk.Advance(time.Minute) // release the wait
		t.Fatal("the wait on the old version did not end at the promotion")
	}
	h.clk.Advance(time.Hour)
	got = h.getMachine("demo", m.ID)
	if got.State != flaps.StateStarted || got.InstanceID != resp.InstanceID || got.Config.Image != "nginx:2" {
		t.Fatalf("after the promotion: state %q instance %q image %q, want started, %q, nginx:2", got.State, got.InstanceID, got.Config.Image, resp.InstanceID)
	}
	if code, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/wait?state=started&version="+resp.InstanceID+"&timeout=5", nil, nil); code != http.StatusOK {
		t.Fatalf("wait on the new version = %d %s", code, body)
	}
}

// TestUpdateDuringItsPromoteDelay: a second update while the first waits for
// its promotion replaces it (see also TestSecondUpdateNamesTheFirst), and a
// stopped machine still rests in stopped after the promotion.
func TestUpdateDuringItsPromoteDelay(t *testing.T) {
	h := newHarnessWith(t, Options{UpdatePromoteDelay: 3 * time.Second})
	m := h.createStartedMachine("demo")
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	update := func(image, current string) flaps.Machine {
		t.Helper()
		code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
			flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: image}, CurrentVersion: current}, nil)
		if code != http.StatusOK {
			t.Fatalf("update to %s: %d %s", image, code, body)
		}
		var resp flaps.Machine
		h.mustJSON(body, &resp)
		return resp
	}
	first := update("nginx:2", m.InstanceID)
	h.clk.Advance(time.Second)
	second := update("nginx:3", first.InstanceID)
	h.clk.Advance(2 * time.Second) // the first update's promotion: nothing happens
	if got := h.getMachine("demo", m.ID); got.InstanceID != m.InstanceID || got.State != flaps.StateReplacing {
		t.Fatalf("after the first delay: instance %q state %q, want the old instance, replacing", got.InstanceID, got.State)
	}
	h.clk.Advance(time.Hour)
	got := h.getMachine("demo", m.ID)
	if got.InstanceID != second.InstanceID || got.Config.Image != "nginx:3" || got.State != flaps.StateStopped {
		t.Fatalf("after the promotion: instance %q image %q state %q, want %q, nginx:3, stopped", got.InstanceID, got.Config.Image, got.State, second.InstanceID)
	}
	if code, _ := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:4"}, CurrentVersion: first.InstanceID}, nil); code != http.StatusConflict {
		t.Fatalf("update on a superseded version = %d, want 409", code)
	}
}

// TestPromoteDelayChecksMountsAtTheUpdate: an update that would mount a volume
// another machine holds is refused when it arrives, not when it is promoted.
func TestPromoteDelayChecksMountsAtTheUpdate(t *testing.T) {
	h := newHarnessWith(t, Options{UpdatePromoteDelay: 3 * time.Second})
	holder := h.createStartedMachine("demo")
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	mounting := &flaps.MachineConfig{Image: "nginx", Mounts: []flaps.MachineMount{{Volume: vol.ID, Path: "/data"}}}
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+holder.ID, flaps.CreateMachineRequest{Config: mounting}, nil); code != http.StatusOK {
		t.Fatalf("update of the holder: %d %s", code, body)
	}
	other := h.machineIn("demo", flaps.CreateMachineRequest{})
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+other.ID, flaps.CreateMachineRequest{Config: mounting}, nil); code != http.StatusPreconditionFailed {
		t.Fatalf("update onto the held volume = %d %s, want 412", code, body)
	}
	if got := h.getMachine("demo", other.ID); got.State != flaps.StateStarted || got.InstanceID != other.InstanceID {
		t.Fatalf("refused update changed the machine: state %q instance %q", got.State, got.InstanceID)
	}
}

// TestNegativeUpdatePromoteDelay: a delay cannot be negative.
func TestNegativeUpdatePromoteDelay(t *testing.T) {
	if _, err := Open(Options{UpdatePromoteDelay: -time.Second}); err == nil || !strings.Contains(err.Error(), "update promote delay") {
		t.Fatalf("Open with a negative delay: %v, want an error", err)
	}
}

// TestUpdateResponseHasFreshUpdatedAt is the regression for the audit stale
// updated_at finding: the update response carries the bumped timestamp.
func TestUpdateResponseHasFreshUpdatedAt(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	h.clk.Advance(time.Hour) // move the clock past create time
	_, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
	var resp flaps.Machine
	h.mustJSON(body, &resp)
	if resp.UpdatedAt == m.UpdatedAt {
		t.Fatalf("update response updated_at not refreshed from %q", m.UpdatedAt)
	}
	_, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil)
	var got flaps.Machine
	h.mustJSON(body, &got)
	if got.UpdatedAt != resp.UpdatedAt {
		t.Fatalf("updated_at diverged: response %q vs get %q", resp.UpdatedAt, got.UpdatedAt)
	}
}

// TestDeleteAppWithLeasedMachine exercises the audit cleanup path: deleting an
// app that has a leased machine succeeds and clears its leases (no leak).
func TestDeleteAppWithLeasedMachine(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease",
		flaps.AcquireLeaseRequest{TTL: 30}, nil); code != http.StatusOK {
		t.Fatalf("acquire lease = %d %s", code, body)
	}
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo", nil, nil); code != http.StatusAccepted {
		t.Fatalf("delete app = %d %s, want 202", code, body)
	}
	// The app and its machines are gone.
	if code, _ := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("machine still present after app delete = %d", code)
	}
}

// TestResponseShapesMatchFlaps is the regression for the audit cosmetic bundle:
// create -> 200, start -> MachineStartResponse, delete -> empty body, and lease
// data has no description field.
func TestResponseShapesMatchFlaps(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	// create machine -> 200 (not 201)
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines",
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("create machine = %d, want 200", code)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)
	h.clk.Advance(time.Hour)

	// start -> MachineStartResponse with previous_state
	_, body = h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/start", nil, nil)
	var sr flaps.MachineStartResponse
	h.mustJSON(body, &sr)
	if sr.Status != "ok" || sr.PreviousState == "" {
		t.Fatalf("start response = %+v, want status=ok + previous_state", sr)
	}
	if strings.Contains(string(body), `"ok":`) {
		t.Fatalf("start body should not be the wait envelope: %s", body)
	}

	// lease data has no `description` field
	_, body = h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/lease", flaps.AcquireLeaseRequest{TTL: 30, Description: "x"}, nil)
	if strings.Contains(string(body), `"description"`) {
		t.Fatalf("lease data should not surface description: %s", body)
	}

	// delete -> empty object body (no "ok")
	_, body = h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID, nil, map[string]string{})
	if strings.Contains(string(body), `"ok"`) {
		t.Fatalf("delete body should be empty object, got: %s", body)
	}
}

// TestDeprecatedRegionTakesNoNewResources: a deprecated region (ams) is marked
// so in the region list, and a machine or a volume created there answers 400
// with Fly's message; other regions, unknown ones included, are accepted.
func TestDeprecatedRegionTakesNoNewResources(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	_, body := h.do(http.MethodGet, "/v1/platform/regions", nil, nil)
	var rd flaps.RegionData
	h.mustJSON(body, &rd)
	for _, r := range rd.Regions {
		if r.Deprecated != (r.Code == "ams") {
			t.Fatalf("region %s deprecated = %v", r.Code, r.Deprecated)
		}
	}

	const want = "Region ams is deprecated and cannot have new resources provisioned. Please consider using an alternate region such as fra"
	for _, c := range []struct {
		path string
		body any
	}{
		{"/v1/apps/demo/machines", flaps.CreateMachineRequest{Region: "ams", Config: &flaps.MachineConfig{Image: "nginx"}}},
		{"/v1/apps/demo/volumes", flaps.CreateVolumeRequest{Name: "data", Region: "ams"}},
	} {
		code, body := h.do(http.MethodPost, c.path, c.body, nil)
		if code != http.StatusBadRequest || decodeFlyGoError(t, body).Error != want {
			t.Fatalf("POST %s in ams = %d %s, want 400 %q", c.path, code, body, want)
		}
	}
	for _, region := range []string{"fra", "nowhere", ""} {
		h.machineIn("demo", flaps.CreateMachineRequest{Region: region})
		h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data", Region: region})
	}
}

// TestPlatformRegions covers GET /v1/platform/regions (breadth #22).
func TestPlatformRegions(t *testing.T) {
	h := newHarness(t)
	code, body := h.do(http.MethodGet, "/v1/platform/regions", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("regions = %d %s", code, body)
	}
	var rd flaps.RegionData
	h.mustJSON(body, &rd)
	if len(rd.Regions) == 0 {
		t.Fatalf("expected non-empty regions")
	}
	found := map[string]bool{}
	for _, r := range rd.Regions {
		if r.Code == "" || r.Name == "" {
			t.Fatalf("region missing code/name: %+v", r)
		}
		found[r.Code] = true
	}
	for _, want := range []string{"iad", "lhr", "syd"} {
		if !found[want] {
			t.Fatalf("regions missing %q", want)
		}
	}
	// The wire tag is capital-R "Regions" (fly-go contract).
	if !strings.Contains(string(body), `"Regions"`) {
		t.Fatalf("response must use the capital-R Regions tag: %s", body[:80])
	}
}

// TestVolumeCRUD covers the volume endpoints (breadth #18).
func TestVolumeCRUD(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	// empty list, not 501
	code, body := h.do(http.MethodGet, "/v1/apps/demo/volumes", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list volumes = %d %s, want 200", code, body)
	}
	var vols []flaps.Volume
	h.mustJSON(body, &vols)
	if len(vols) != 0 {
		t.Fatalf("expected empty volume list, got %d", len(vols))
	}
	// create
	size := 3
	code, body = h.do(http.MethodPost, "/v1/apps/demo/volumes",
		flaps.CreateVolumeRequest{Name: "data", Region: "iad", SizeGb: &size}, nil)
	if code != http.StatusOK {
		t.Fatalf("create volume = %d %s", code, body)
	}
	var v flaps.Volume
	h.mustJSON(body, &v)
	if v.ID == "" || v.Name != "data" || v.SizeGb != 3 || v.Region != "iad" || v.State != "created" {
		t.Fatalf("unexpected created volume: %+v", v)
	}
	// get
	if code, body := h.do(http.MethodGet, "/v1/apps/demo/volumes/"+v.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("get volume = %d %s", code, body)
	}
	// list shows it
	_, body = h.do(http.MethodGet, "/v1/apps/demo/volumes", nil, nil)
	h.mustJSON(body, &vols)
	if len(vols) != 1 {
		t.Fatalf("expected 1 volume, got %d", len(vols))
	}
	// update
	ab := true
	if code, body := h.do(http.MethodPut, "/v1/apps/demo/volumes/"+v.ID,
		flaps.UpdateVolumeRequest{AutoBackupEnabled: &ab}, nil); code != http.StatusOK {
		t.Fatalf("update volume = %d %s", code, body)
	}
	// delete
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/volumes/"+v.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("delete volume = %d %s", code, body)
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/demo/volumes/"+v.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", code)
	}
}

// TestSecretsApplyOnly covers the secret endpoints (breadth #19): set/list/get/
// delete, and the invariant that a value is never returned.
func TestSecretsApplyOnly(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	// set
	code, body := h.do(http.MethodPost, "/v1/apps/demo/secrets/DATABASE_URL",
		flaps.SetAppSecretRequest{Value: "postgres://secret"}, nil)
	if code != http.StatusCreated {
		t.Fatalf("set secret = %d %s, want 201", code, body)
	}
	var setResp flaps.SetAppSecretResp
	h.mustJSON(body, &setResp)
	if setResp.Name != "DATABASE_URL" || setResp.Digest == "" || setResp.Version == 0 {
		t.Fatalf("unexpected set response: %+v", setResp)
	}
	// the value must never appear in any response
	for _, path := range []string{"/v1/apps/demo/secrets", "/v1/apps/demo/secrets/DATABASE_URL"} {
		_, b := h.do(http.MethodGet, path, nil, nil)
		if strings.Contains(string(b), "postgres://secret") {
			t.Fatalf("secret value leaked in %s: %s", path, b)
		}
	}
	// list shows the name + digest
	_, body = h.do(http.MethodGet, "/v1/apps/demo/secrets", nil, nil)
	var list flaps.ListAppSecretsResp
	h.mustJSON(body, &list)
	if len(list.Secrets) != 1 || list.Secrets[0].Name != "DATABASE_URL" || list.Secrets[0].Value != nil {
		t.Fatalf("unexpected list: %+v", list)
	}
	// delete bumps the version
	_, body = h.do(http.MethodDelete, "/v1/apps/demo/secrets/DATABASE_URL", nil, nil)
	var del flaps.DeleteAppSecretResp
	h.mustJSON(body, &del)
	if del.Version <= setResp.Version {
		t.Fatalf("delete version %d not greater than set version %d", del.Version, setResp.Version)
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/demo/secrets/DATABASE_URL", nil, nil); code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", code)
	}
}

// TestIPAssignments covers the ip_assignments endpoints (breadth #21).
func TestIPAssignments(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	// shared v4
	code, body := h.do(http.MethodPost, "/v1/apps/demo/ip_assignments", flaps.AssignIPRequest{Type: "shared_v4", Region: "global"}, nil)
	if code != http.StatusOK {
		t.Fatalf("assign shared_v4 = %d %s", code, body)
	}
	var ip flaps.IPAssignment
	h.mustJSON(body, &ip)
	if ip.IP == "" || !ip.Shared {
		t.Fatalf("unexpected shared ip: %+v", ip)
	}
	// dedicated v6
	_, body = h.do(http.MethodPost, "/v1/apps/demo/ip_assignments", flaps.AssignIPRequest{Type: "v6"}, nil)
	h.mustJSON(body, &ip)
	if ip.Shared {
		t.Fatalf("v6 should not be shared: %+v", ip)
	}
	// list has 2
	_, body = h.do(http.MethodGet, "/v1/apps/demo/ip_assignments", nil, nil)
	var list flaps.ListIPAssignmentsResponse
	h.mustJSON(body, &list)
	if len(list.IPs) != 2 {
		t.Fatalf("expected 2 ips, got %d", len(list.IPs))
	}
	// delete one: 204 with no body, as in the spec
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/ip_assignments/"+ip.IP, nil, nil); code != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("delete ip = %d %q, want 204 with no body", code, body)
	}
	if code, _ := h.do(http.MethodDelete, "/v1/apps/demo/ip_assignments/9.9.9.9", nil, nil); code != http.StatusNotFound {
		t.Fatalf("delete missing ip = %d, want 404", code)
	}
}

// TestCertificates covers the certificate endpoints (breadth #20).
func TestCertificates(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	// create
	code, body := h.do(http.MethodPost, "/v1/apps/demo/certificates/acme", flaps.CreateCertificateRequest{Hostname: "example.com"}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create cert = %d %s, want 201", code, body)
	}
	var cert flaps.CertificateDetailResponse
	h.mustJSON(body, &cert)
	if cert.Hostname != "example.com" || cert.Status == "" || cert.Configured {
		t.Fatalf("unexpected cert: %+v", cert)
	}
	// get
	if code, body := h.do(http.MethodGet, "/v1/apps/demo/certificates/example.com", nil, nil); code != http.StatusOK {
		t.Fatalf("get cert = %d %s", code, body)
	}
	// list
	_, body = h.do(http.MethodGet, "/v1/apps/demo/certificates", nil, nil)
	var list flaps.ListCertificatesResponse
	h.mustJSON(body, &list)
	if len(list.Certificates) != 1 || list.Certificates[0].Hostname != "example.com" {
		t.Fatalf("unexpected cert list: %+v", list)
	}
	// delete: 204 with no body, as in the spec
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/certificates/example.com", nil, nil); code != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("delete cert = %d %q, want 204 with no body", code, body)
	}
	if code, _ := h.do(http.MethodDelete, "/v1/apps/demo/certificates/example.com", nil, nil); code != http.StatusNotFound {
		t.Fatalf("delete a deleted cert, want 404")
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/demo/certificates/example.com", nil, nil); code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", code)
	}
}

// TestMachineVersionsEndpoint covers GET .../versions (fidelity #24).
func TestMachineVersionsEndpoint(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	// After an update, versions should show the prior (replaced) + current.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID,
		flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil); code != http.StatusOK {
		t.Fatalf("update = %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	code, body := h.do(http.MethodGet, "/v1/apps/demo/machines/"+m.ID+"/versions", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("versions = %d %s", code, body)
	}
	var vers []flaps.MachineVersion
	h.mustJSON(body, &vers)
	if len(vers) < 2 {
		t.Fatalf("expected >=2 versions, got %d: %s", len(vers), body)
	}
	if vers[len(vers)-2].State != flaps.StateReplaced {
		t.Fatalf("prior version not replaced: %+v", vers)
	}
	if vers[len(vers)-1].InstanceID == m.InstanceID {
		t.Fatalf("current version instance_id did not churn")
	}
}

// TestOrgScopedListing covers GET /v1/orgs/{org}/machines|volumes (fidelity #25).
func TestOrgScopedListing(t *testing.T) {
	h := newHarness(t)
	// Two apps under org "acme", one under "other".
	for _, a := range []struct{ name, org string }{{"a1", "acme"}, {"a2", "acme"}, {"a3", "other"}} {
		if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: a.name, OrgSlug: a.org}, nil); code != http.StatusCreated {
			t.Fatalf("create app %s = %d %s", a.name, code, body)
		}
		if code, body := h.do(http.MethodPost, "/v1/apps/"+a.name+"/machines",
			flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}}, nil); code != http.StatusOK {
			t.Fatalf("create machine in %s = %d %s", a.name, code, body)
		}
	}
	_, body := h.do(http.MethodGet, "/v1/orgs/acme/machines", nil, nil)
	var resp flaps.OrgMachinesResponse
	h.mustJSON(body, &resp)
	if len(resp.Machines) != 2 {
		t.Fatalf("org acme machines = %d, want 2", len(resp.Machines))
	}
	// unknown org -> empty list, not 404
	code, body := h.do(http.MethodGet, "/v1/orgs/nobody/machines", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("unknown org = %d, want 200", code)
	}
	resp = flaps.OrgMachinesResponse{}
	h.mustJSON(body, &resp)
	if len(resp.Machines) != 0 {
		t.Fatalf("unknown org machines = %d, want 0", len(resp.Machines))
	}
}
