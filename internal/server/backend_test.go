package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/backend/docker"
	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/machine"
	"github.com/intentius/mudflaps/internal/proxy"
	"github.com/intentius/mudflaps/internal/store"
)

// recordingBackend wraps the memory backend, logs every call the server makes
// to it, and can be told to fail the calls that return an error.
type recordingBackend struct {
	backend.Backend

	mu    sync.Mutex
	calls []string
	fail  error
}

func (b *recordingBackend) record(format string, args ...any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, fmt.Sprintf(format, args...))
	return b.fail
}

func (b *recordingBackend) setFail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail = err
}

func (b *recordingBackend) log() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

func (b *recordingBackend) Create(app, id string) {
	_ = b.record("Create %s/%s", app, id)
	b.Backend.Create(app, id)
}

func (b *recordingBackend) Start(app, id string) {
	_ = b.record("Start %s/%s", app, id)
	b.Backend.Start(app, id)
}

func (b *recordingBackend) Stop(app, id string, how flaps.StopOptions) {
	_ = b.record("Stop %s/%s%s", app, id, told(how))
	b.Backend.Stop(app, id, how)
}

func (b *recordingBackend) Restart(app, id string, how flaps.StopOptions) {
	_ = b.record("Restart %s/%s%s", app, id, told(how))
	b.Backend.Restart(app, id, how)
}

// told is what a stop or a restart is told, if anything.
func told(how flaps.StopOptions) string {
	if how == (flaps.StopOptions{}) {
		return ""
	}
	return fmt.Sprintf(" %s/%s", how.Signal, how.Timeout)
}

func (b *recordingBackend) Suspend(app, id string) {
	_ = b.record("Suspend %s/%s", app, id)
	b.Backend.Suspend(app, id)
}

func (b *recordingBackend) Update(app, id string, launch bool) {
	_ = b.record("Update %s/%s launch=%t", app, id, launch)
	b.Backend.Update(app, id, launch)
}

func (b *recordingBackend) Destroy(app, id string) {
	_ = b.record("Destroy %s/%s", app, id)
	b.Backend.Destroy(app, id)
}

func (b *recordingBackend) Signal(ctx context.Context, app, id, sig string) error {
	if err := b.record("Signal %s/%s %s", app, id, sig); err != nil {
		return err
	}
	return b.Backend.Signal(ctx, app, id, sig)
}

func (b *recordingBackend) Exec(ctx context.Context, app, id string, req flaps.MachineExecRequest) (flaps.ExecResponse, error) {
	if err := b.record("Exec %s/%s %s", app, id, req.CommandLine()); err != nil {
		return flaps.ExecResponse{}, err
	}
	return b.Backend.Exec(ctx, app, id, req)
}

func (b *recordingBackend) Ps(ctx context.Context, app, id string) ([]flaps.ProcessStat, error) {
	if err := b.record("Ps %s/%s", app, id); err != nil {
		return nil, err
	}
	return b.Backend.Ps(ctx, app, id)
}

func (b *recordingBackend) CreateVolume(ctx context.Context, app string, v flaps.Volume) error {
	if err := b.record("CreateVolume %s/%s", app, v.Name); err != nil {
		return err
	}
	return b.Backend.CreateVolume(ctx, app, v)
}

func (b *recordingBackend) DestroyVolume(ctx context.Context, app string, v flaps.Volume) error {
	if err := b.record("DestroyVolume %s/%s", app, v.Name); err != nil {
		return err
	}
	return b.Backend.DestroyVolume(ctx, app, v)
}

func (b *recordingBackend) CreateApp(ctx context.Context, app flaps.App) error {
	if err := b.record("CreateApp %s", app.Name); err != nil {
		return err
	}
	return b.Backend.CreateApp(ctx, app)
}

func (b *recordingBackend) DestroyApp(ctx context.Context, app string) error {
	if err := b.record("DestroyApp %s", app); err != nil {
		return err
	}
	return b.Backend.DestroyApp(ctx, app)
}

// newRecordingHarness is newHarness with the memory backend wrapped in a
// recordingBackend.
func newRecordingHarness(t *testing.T) (*harness, *recordingBackend) {
	t.Helper()
	return newRecordingHarnessOn(t, store.New())
}

// newRecordingHarnessOn is newRecordingHarness on a store of the test's own.
func newRecordingHarnessOn(t *testing.T, st *store.Store) (*harness, *recordingBackend) {
	t.Helper()
	clk := clock.NewFake(time.Time{})
	opts := withDefaults(Options{Version: "test", Clock: clk})
	rec := &recordingBackend{Backend: machine.NewAdvancer(st, clk, opts.Delays, nil)}
	ts := httptest.NewServer(newServer(opts, st, rec).Handler())
	t.Cleanup(ts.Close)
	return &harness{t: t, ts: ts, clk: clk}, rec
}

func TestOpenSelectsBackend(t *testing.T) {
	for _, name := range []string{"", backend.Memory} {
		s, err := Open(Options{Backend: name})
		if err != nil {
			t.Fatalf("Open(Backend: %q): %v", name, err)
		}
		if s.backendName != backend.Memory {
			t.Fatalf("Open(Backend: %q) backend = %q, want memory", name, s.backendName)
		}
	}

	_, err := Open(Options{Backend: "nope"})
	if err == nil || !strings.Contains(err.Error(), `"nope"`) || !strings.Contains(err.Error(), backend.Memory) {
		t.Fatalf("Open(Backend: nope) err = %v, want an unknown-backend error listing memory", err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("New(Backend: nope) did not panic")
		}
	}()
	New(Options{Backend: "nope"})
}

func TestBackendNames(t *testing.T) {
	names := BackendNames()
	if len(names) == 0 || names[0] != backend.Memory {
		t.Fatalf("BackendNames() = %v, want memory first", names)
	}
	names[0] = "mutated"
	if BackendNames()[0] != backend.Memory {
		t.Fatal("BackendNames returned the package slice, not a copy")
	}
}

func TestHealthReportsBackend(t *testing.T) {
	h := newHarness(t)
	_, body := h.do(http.MethodGet, "/_mudflaps/health", nil, nil)
	var payload struct {
		Backend string `json:"backend"`
	}
	h.mustJSON(body, &payload)
	if payload.Backend != backend.Memory {
		t.Fatalf("health backend = %q, want memory", payload.Backend)
	}
}

// TestServerDrivesBackend pins which backend call each route makes, and that a
// request the server rejects (lease, validation, lookup) never reaches the
// backend.
func TestServerDrivesBackend(t *testing.T) {
	h, rec := newRecordingHarness(t)
	m := h.createStartedMachine("demo")
	base := "/v1/apps/demo/machines/" + m.ID
	key := "demo/" + m.ID

	mustStatus := func(want int, method, path string, body any, headers map[string]string) []byte {
		t.Helper()
		code, out := h.do(method, path, body, headers)
		if code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, code, out, want)
		}
		return out
	}
	// lifecycle makes a lifecycle call and lets the transition it scheduled
	// settle before the next one.
	lifecycle := func(method, path string, body any) {
		t.Helper()
		mustStatus(http.StatusOK, method, path, body, nil)
		h.clk.Advance(time.Hour)
	}

	lifecycle(http.MethodPost, base+"/stop", nil)
	lifecycle(http.MethodPost, base+"/start", nil)
	lifecycle(http.MethodPost, base+"/restart", nil)
	lifecycle(http.MethodPost, base+"/suspend", nil)
	lifecycle(http.MethodPost, base+"/start", nil) // an update boots only a running machine
	lifecycle(http.MethodPost, base, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}})
	mustStatus(http.StatusOK, http.MethodPost, base+"/signal", flaps.SignalRequest{Signal: "SIGTERM"}, nil)
	mustStatus(http.StatusOK, http.MethodPost, base+"/exec", flaps.MachineExecRequest{Command: []string{"echo", "hi"}}, nil)
	mustStatus(http.StatusOK, http.MethodGet, base+"/ps", nil, nil)
	out := mustStatus(http.StatusOK, http.MethodPost, "/v1/apps/demo/volumes", flaps.CreateVolumeRequest{Name: "data"}, nil)
	var vol flaps.Volume
	h.mustJSON(out, &vol)
	mustStatus(http.StatusOK, http.MethodDelete, "/v1/apps/demo/volumes/"+vol.ID, nil, nil)

	// Rejected before the backend.
	before := len(rec.log())
	out = mustStatus(http.StatusOK, http.MethodPost, base+"/lease", flaps.AcquireLeaseRequest{TTL: 30}, nil)
	var l flaps.MachineLease
	h.mustJSON(out, &l)
	mustStatus(http.StatusConflict, http.MethodPost, base+"/stop", nil, nil)
	mustStatus(http.StatusBadRequest, http.MethodPost, base+"/signal", flaps.SignalRequest{Signal: "SIGNOPE"}, nil)
	mustStatus(http.StatusBadRequest, http.MethodPost, base+"/exec", flaps.MachineExecRequest{}, nil)
	mustStatus(http.StatusNotFound, http.MethodGet, "/v1/apps/demo/machines/nope/ps", nil, nil)
	mustStatus(http.StatusNotFound, http.MethodDelete, "/v1/apps/demo/volumes/vol_nope", nil, nil)
	mustStatus(http.StatusUnprocessableEntity, http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "demo", OrgSlug: "personal"}, nil)
	mustStatus(http.StatusNotFound, http.MethodDelete, "/v1/apps/nope", nil, nil)
	if after := rec.log(); len(after) != before {
		t.Fatalf("rejected requests reached the backend: %v", after[before:])
	}

	mustStatus(http.StatusOK, http.MethodDelete, base+"?force=true", nil, map[string]string{LeaseNonceHeader: l.Data.Nonce})
	mustStatus(http.StatusAccepted, http.MethodDelete, "/v1/apps/demo", nil, nil)

	want := []string{
		"CreateApp demo",
		"Create " + key,
		"Stop " + key,
		"Start " + key,
		"Restart " + key + " SIGINT/0s",
		"Suspend " + key,
		"Start " + key,
		"Update " + key + " launch=true",
		"Signal " + key + " SIGTERM",
		"Exec " + key + " echo hi",
		"Ps " + key,
		"CreateVolume demo/data",
		"DestroyVolume demo/data",
		"Destroy " + key,
		"DestroyApp demo",
	}
	if got := rec.log(); !slices.Equal(got, want) {
		t.Fatalf("backend calls:\n got %q\nwant %q", got, want)
	}
}

// TestBackendFailuresAnswer500 covers the synchronous backend calls: a failure
// is a 500 that names the backend, and the store is left as if the request had
// not happened.
func TestBackendFailuresAnswer500(t *testing.T) {
	h, rec := newRecordingHarness(t)
	m := h.createStartedMachine("demo")
	base := "/v1/apps/demo/machines/" + m.ID
	code, out := h.do(http.MethodPost, "/v1/apps/demo/volumes", flaps.CreateVolumeRequest{Name: "keep"}, nil)
	if code != http.StatusOK {
		t.Fatalf("create volume = %d %s", code, out)
	}
	var keep flaps.Volume
	h.mustJSON(out, &keep)

	rec.setFail(errors.New("boom"))
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, base + "/signal", flaps.SignalRequest{Signal: "SIGTERM"}},
		{http.MethodPost, base + "/exec", flaps.MachineExecRequest{Cmd: "ls"}},
		{http.MethodGet, base + "/ps", nil},
		{http.MethodPost, "/v1/apps/demo/volumes", flaps.CreateVolumeRequest{Name: "new"}},
		{http.MethodDelete, "/v1/apps/demo/volumes/" + keep.ID, nil},
		{http.MethodPost, "/v1/apps", flaps.CreateAppRequest{AppName: "other", OrgSlug: "personal"}},
		{http.MethodDelete, "/v1/apps/demo", nil},
	} {
		code, out := h.do(c.method, c.path, c.body, nil)
		if code != http.StatusInternalServerError || !strings.Contains(string(out), "backend: boom") {
			t.Fatalf("%s %s with a failing backend = %d %s, want 500 naming the backend", c.method, c.path, code, out)
		}
	}
	rec.setFail(nil)

	// An exec whose executable does not exist is Fly's 412, not a 500.
	rec.setFail(backend.ErrExecNotFound)
	code, out = h.do(http.MethodPost, base+"/exec", flaps.MachineExecRequest{Command: []string{"/nonexistent"}}, nil)
	if code != http.StatusPreconditionFailed || !strings.Contains(string(out), "failed_precondition: exec request failed: No such file or directory (os error 2)") {
		t.Fatalf("exec of a missing executable = %d %s, want 412", code, out)
	}
	rec.setFail(nil)

	// The failed volume create was rolled back; the failed delete kept "keep".
	_, out = h.do(http.MethodGet, "/v1/apps/demo/volumes", nil, nil)
	var vols []flaps.Volume
	h.mustJSON(out, &vols)
	if len(vols) != 1 || vols[0].ID != keep.ID {
		t.Fatalf("volumes after failures = %+v, want only %s", vols, keep.ID)
	}
	// The failed app create was rolled back; the failed delete kept demo and
	// its machine.
	if code, _ := h.do(http.MethodGet, "/v1/apps/other", nil, nil); code != http.StatusNotFound {
		t.Fatalf("GET app other = %d, want 404 (rolled back)", code)
	}
	if code, _ := h.do(http.MethodGet, base, nil, nil); code != http.StatusOK {
		t.Fatalf("GET machine after failed app delete = %d, want 200", code)
	}
}

// TestOpenDockerNeedsADaemon: selecting the docker backend fails at once when
// the daemon does not answer, so mudflaps exits instead of serving.
func TestOpenDockerNeedsADaemon(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	_, err = Open(Options{Backend: backend.Docker, Docker: docker.Config{Host: "tcp://" + addr}})
	if err == nil || !strings.Contains(err.Error(), "docker") {
		t.Fatalf("Open(docker) without a daemon = %v, want a docker error", err)
	}
	if !slices.Contains(BackendNames(), backend.Docker) {
		t.Fatalf("BackendNames() = %v, want docker listed", BackendNames())
	}
}

// TestProxyNeedsAMachineBackend: the memory backend runs nothing the proxy
// could forward to, so asking for the proxy with it fails at startup.
func TestProxyNeedsAMachineBackend(t *testing.T) {
	_, err := Open(Options{Proxy: proxy.Config{Addr: "127.0.0.1:0"}})
	if err == nil || !strings.Contains(err.Error(), "proxy") {
		t.Fatalf("Open(memory, proxy) = %v, want a proxy error", err)
	}
	s, err := Open(Options{})
	if err != nil || s.Proxy() != nil {
		t.Fatalf("Open without a proxy address: proxy %v, err %v; want none", s.Proxy(), err)
	}
}
