package docker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// newMachine stores a machine the way the server does before calling the
// backend, and returns it.
func newMachine(t *testing.T, st *store.Store, id string, cfg string, state flaps.MachineState) flaps.Machine {
	t.Helper()
	var config flaps.MachineConfig
	if err := json.Unmarshal([]byte(cfg), &config); err != nil {
		t.Fatalf("config: %v", err)
	}
	m, err := st.CreateMachine("demo", flaps.Machine{
		ID: id, Name: id, State: state, Region: "fra", InstanceID: "INST" + id, Config: &config,
		Versions: []flaps.MachineVersion{{InstanceID: "INST" + id, State: state}},
	})
	if err != nil {
		t.Fatalf("CreateMachine: %v", err)
	}
	return m
}

// settleTimeout bounds how long waitState waits; a real daemon needs longer
// than the fake (see integration_test.go).
var settleTimeout = 5 * time.Second

// waitState waits for the backend to settle the machine in want.
func waitState(t *testing.T, st *store.Store, id string, want flaps.MachineState) flaps.Machine {
	t.Helper()
	deadline := time.Now().Add(settleTimeout)
	for {
		m, err := st.GetMachine("demo", id)
		if err == nil && m.State == want {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("machine %s: state %q (err %v), want %q", id, m.State, err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func setState(t *testing.T, st *store.Store, id string, state flaps.MachineState) {
	t.Helper()
	if _, err := st.UpdateMachine("demo", id, func(m *flaps.Machine) error { m.State = state; return nil }); err != nil {
		t.Fatal(err)
	}
}

// ask puts a machine in the transient state of an operation and records the
// request, as the server does before it calls the backend.
func ask(t *testing.T, st *store.Store, id, eventType string, state flaps.MachineState) {
	t.Helper()
	if _, err := st.UpdateMachine("demo", id, func(m *flaps.Machine) error {
		m.State = state
		m.AddEvent(flaps.RequestEvent(time.Now(), eventType, "asked", nil))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCreateBuildsTheContainer(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.pullable["registry.example/app:1"] = true
	b, st := openBackend(t, fd)
	if _, _, err := st.SetSecret("demo", "DB_PASSWORD", "s3cret", "t"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetSecret("demo", "CERT", base64.StdEncoding.EncodeToString([]byte("PEM")), "t"); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateVolume(t.Context(), "demo", flaps.Volume{ID: "vol_data"}); err != nil {
		t.Fatal(err)
	}
	conf := base64.StdEncoding.EncodeToString([]byte("key = 1\n"))
	newMachine(t, st, "m1", `{
	  "image": "registry.example/app:1",
	  "env": {"PORT": "8080", "DB_PASSWORD": "overridden"},
	  "init": {"entrypoint": ["/bin/app"], "cmd": ["serve", "--port", "8080"]},
	  "guest": {"cpus": 2, "memory_mb": 512},
	  "mounts": [{"volume": "vol_data", "path": "/data"}],
	  "files": [{"guest_path": "/etc/app/app.toml", "raw_value": "`+conf+`", "mode": 384},
	            {"guest_path": "/etc/ssl/cert.pem", "secret_name": "CERT"}],
	  "stop_config": {"signal": "SIGTERM", "timeout": "10s"},
	  "restart": {"policy": "on-failure", "max_retries": 3}
	}`, flaps.StateCreating)

	b.Create("demo", "m1")
	m := waitState(t, st, "m1", flaps.StateStarted)
	if got := history(m); got != "start started" {
		t.Fatalf("events = %s, want start started", got)
	}

	c := fd.container("mf-demo-m1")
	if c == nil || !c.State.Running {
		t.Fatalf("container = %+v, want mf-demo-m1 running", c)
	}
	if c.Platform != "linux/amd64" || !slices.Contains(fd.callLog(), "POST /images/create") {
		t.Fatalf("image not pulled for linux/amd64 (platform %q, calls %v)", c.Platform, fd.callLog())
	}
	s := c.Spec
	for _, want := range []string{"PORT=8080", "DB_PASSWORD=s3cret", "FLY_APP_NAME=demo", "FLY_MACHINE_ID=m1", "FLY_REGION=fra", "FLY_VM_MEMORY_MB=512"} {
		if !slices.Contains(s.Env, want) {
			t.Fatalf("env %v lacks %s", s.Env, want)
		}
	}
	if !slices.Equal(s.Entrypoint, []string{"/bin/app"}) || !slices.Equal(s.Cmd, []string{"serve", "--port", "8080"}) {
		t.Fatalf("entrypoint/cmd = %v %v", s.Entrypoint, s.Cmd)
	}
	if s.HostConfig.Memory != 512<<20 || s.HostConfig.NanoCPUs != 2e9 {
		t.Fatalf("resources = %d bytes, %d nanocpus", s.HostConfig.Memory, s.HostConfig.NanoCPUs)
	}
	if len(s.HostConfig.Mounts) != 2 || s.HostConfig.Mounts[0] != (Mount{Type: "volume", Source: "mf-demo-vol_data", Target: "/data"}) ||
		s.HostConfig.Mounts[1].Target != "/.fly" || s.HostConfig.Mounts[1].Type != "bind" {
		t.Fatalf("mounts = %+v, want the data volume and the /.fly directory", s.HostConfig.Mounts)
	}
	if s.StopSignal != "SIGTERM" || s.StopTimeout == nil || *s.StopTimeout != 10 {
		t.Fatalf("stop signal/timeout = %q/%v", s.StopSignal, s.StopTimeout)
	}
	if s.HostConfig.RestartPolicy != (RestartPolicy{Name: "no"}) {
		t.Fatalf("restart policy = %+v, want Docker to leave restarts to the backend", s.HostConfig.RestartPolicy)
	}
	if s.Labels[LabelNamespace] != "test" || s.Labels[LabelApp] != "demo" || s.Labels[LabelMachine] != "m1" || s.Labels[LabelRegion] != "fra" {
		t.Fatalf("labels = %v", s.Labels)
	}
	if s.HostConfig.NetworkMode != "mf-demo" || !slices.Contains(s.NetworkingConfig.EndpointsConfig["mf-demo"].Aliases, "m1.vm.demo.internal") {
		t.Fatalf("network = %q %+v", s.HostConfig.NetworkMode, s.NetworkingConfig)
	}
	if f := c.Files["/etc/app/app.toml"]; string(f.Data) != "key = 1\n" || f.Mode != 0o600 {
		t.Fatalf("raw_value file = %+v", f)
	}
	if f := c.Files["/etc/ssl/cert.pem"]; string(f.Data) != "PEM" {
		t.Fatalf("secret file = %+v", f)
	}
}

func TestCreateWithoutSecrets(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	_, _, _ = st.SetSecret("demo", "TOKEN", "x", "t")
	m := newMachine(t, st, "m1", `{"image": "app:1"}`, flaps.StateCreating)
	if _, err := st.UpdateMachine("demo", m.ID, func(m *flaps.Machine) error {
		m.InstanceID, m.SkipSecrets = "INST2", true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	for _, e := range fd.container("mf-demo-m1").Spec.Env {
		if strings.HasPrefix(e, "TOKEN=") {
			t.Fatal("skip_secrets machine got the secret")
		}
	}
	if slices.Contains(fd.callLog(), "POST /images/create") {
		t.Fatal("pulled an image that was present")
	}
}

// TestSecretsChangeWithTheVersion: as on Fly, a restart and a stop and start
// boot the machine with the secrets its version was made with; only an update
// brings the new ones — those of its own moment, even if it does not launch.
func TestSecretsChangeWithTheVersion(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	set := func(value string) {
		t.Helper()
		if _, _, err := st.SetSecret("demo", "TOKEN", value, "t"); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when, value string) {
		t.Helper()
		if env := fd.container("mf-demo-m1").Spec.Env; !slices.Contains(env, "TOKEN="+value) {
			t.Fatalf("%s: env = %v, want TOKEN=%s", when, env, value)
		}
	}
	update := func(instance string, launch bool, state flaps.MachineState) {
		t.Helper()
		if _, err := st.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
			m.InstanceID, m.State = instance, flaps.StateReplacing
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		b.Update("demo", "m1", launch)
		waitState(t, st, "m1", state)
	}

	set("one")
	newMachine(t, st, "m1", `{"image": "app:1"}`, flaps.StateCreating)
	set("two")
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	want("at creation", "one")

	setState(t, st, "m1", flaps.StateStarting)
	b.Restart("demo", "m1", flaps.StopOptions{})
	waitState(t, st, "m1", flaps.StateStarted)
	want("after a restart", "one")

	setState(t, st, "m1", flaps.StateStopping)
	b.Stop("demo", "m1", flaps.StopOptions{})
	waitState(t, st, "m1", flaps.StateStopped)
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	want("after a stop and a start", "one")

	update("INST2", true, flaps.StateStarted)
	want("after an update", "two")

	set("three")
	update("INST3", false, flaps.StateStopped)
	set("four")
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	want("started after an update without launch", "three")
}

// A pull that fails, the failure-injection sentinel, and a config that
// cannot be built all settle the machine in failed.
func TestCreateFailures(t *testing.T) {
	fd := newFakeDaemon(t)
	b, st := openBackend(t, fd)
	newMachine(t, st, "pull", `{"image": "nowhere/app:1"}`, flaps.StateCreating)
	newMachine(t, st, "sentinel", `{"image": "mudflaps/unpullable"}`, flaps.StateCreating)
	newMachine(t, st, "badfile", `{"image": "nowhere/app:1", "files": [{"guest_path": "relative", "raw_value": "eA=="}]}`, flaps.StateCreating)
	for _, id := range []string{"pull", "sentinel", "badfile"} {
		b.Create("demo", id)
		m := waitState(t, st, id, flaps.StateFailed)
		if m.Events[0].Type != flaps.EventLaunch || m.Events[0].Status != "failed" {
			t.Fatalf("%s events = %+v", id, m.Events)
		}
	}
	for _, c := range fd.callLog() {
		if strings.Contains(c, "mudflaps/unpullable") {
			t.Fatal("the sentinel image was looked up on the daemon")
		}
	}
}

func TestLifecycle(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	fd.images["app:2"] = true
	b, st := openBackend(t, fd)

	// skip_launch: no container until the first start.
	newMachine(t, st, "m1", `{"image": "app:1", "stop_config": {"signal": "SIGINT", "timeout": "3s"}}`, flaps.StateCreated)
	if fd.container("mf-demo-m1") != nil {
		t.Fatal("a skip_launch machine has a container")
	}
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	if c := fd.container("mf-demo-m1"); c == nil || !c.State.Running {
		t.Fatal("start did not create and run the container")
	}

	setState(t, st, "m1", flaps.StateStopping)
	b.Stop("demo", "m1", flaps.StopOptions{})
	waitState(t, st, "m1", flaps.StateStopped)
	if c := fd.container("mf-demo-m1"); c.State.Running || c.Spec.StopSignal != "SIGINT" || *c.Spec.StopTimeout != 3 ||
		!slices.Equal(c.Stops, []string{"/"}) {
		t.Fatalf("after stop = %+v, want it stopped as its config says", c)
	}

	// A start after a stop boots a new container: a fresh root filesystem,
	// as on Fly.
	stoppedID := fd.container("mf-demo-m1").ID
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	if c := fd.container("mf-demo-m1"); c.ID == stoppedID || !c.State.Running {
		t.Fatalf("start after stop: container %+v, want a new one running (old %s)", c, stoppedID)
	}
	if fd.container(stoppedID) != nil {
		t.Fatal("start after stop left the old container")
	}

	setState(t, st, "m1", flaps.StateSuspending)
	b.Suspend("demo", "m1")
	waitState(t, st, "m1", flaps.StateSuspended)
	if !fd.container("mf-demo-m1").State.Paused {
		t.Fatal("suspend did not pause the container")
	}
	suspendedID := fd.container("mf-demo-m1").ID
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	if c := fd.container("mf-demo-m1"); c.ID != suspendedID || c.State.Paused || !c.State.Running {
		t.Fatal("start did not resume the suspended container in place")
	}

	// A restart replaces the container, for a fresh root filesystem.
	ask(t, st, "m1", flaps.EventRestart, flaps.StateStarting)
	b.Restart("demo", "m1", flaps.StopOptions{})
	m := waitState(t, st, "m1", flaps.StateStarted)
	if got := history(m); !strings.HasSuffix(got, "suspension suspended, start started, restart asked, exit stopped, restart starting, start started") {
		t.Fatalf("events = %s, want the resume, then the exit and the boot of the restart", got)
	}
	want := flaps.ExitEvent{RequestedStop: true, GuestSignal: -1, ExitCode: 143, Signal: -1, ExitedAt: "2025-03-04T05:06:07.089Z"}
	if req := m.Events[2].Request; req == nil || *req.ExitEvent != want || *req.RestartCount != 0 {
		t.Fatalf("exit of the restart = %+v, want %+v", req, want)
	}
	if c := fd.container("mf-demo-m1"); c.ID == suspendedID || !c.State.Running {
		t.Fatal("restart kept the container")
	}

	// update: a new container from the new config replaces the old one.
	oldID := fd.container("mf-demo-m1").ID
	if _, err := st.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.Config.Image = "app:2"
		m.State = flaps.StateReplacing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Update("demo", "m1", true)
	m = waitState(t, st, "m1", flaps.StateStarted)
	c := fd.container("mf-demo-m1")
	if c.ID == oldID || c.Spec.Image != "app:2" || !c.State.Running || !strings.HasSuffix(history(m), ", start started, start started") {
		t.Fatalf("after update: container %+v, events %s", c, history(m))
	}

	// update without launch (skip_launch): the old container goes, no new one
	// runs, and the next start builds it from the new config.
	if _, err := st.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.Config.Image = "app:1"
		m.State = flaps.StateReplacing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Update("demo", "m1", false)
	m = waitState(t, st, "m1", flaps.StateStopped)
	if c := fd.container("mf-demo-m1"); c != nil || m.Events[0].Type != flaps.EventUpdate {
		t.Fatalf("after update without launch: container %+v, events %+v", c, m.Events)
	}
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	if c := fd.container("mf-demo-m1"); c == nil || c.Spec.Image != "app:1" || !c.State.Running {
		t.Fatalf("start after update without launch: container %+v", c)
	}

	// destroy removes the container and reaps the machine.
	setState(t, st, "m1", flaps.StateDestroying)
	b.Destroy("demo", "m1")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := st.GetMachine("demo", "m1"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("destroy did not reap the machine")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if fd.container("mf-demo-m1") != nil {
		t.Fatal("destroy left the container")
	}
}

// Once DestroyApp starts, no operation of the app's machines runs: one
// queued behind the operation under way is dropped, so it cannot create a
// container — and with it an empty volume without labels — after the app's
// resources are gone.
func TestNoMachineOperationAfterDestroyApp(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	ctx := t.Context()
	if err := b.CreateApp(ctx, flaps.App{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateVolume(ctx, "demo", flaps.Volume{ID: "vol_1"}); err != nil {
		t.Fatal(err)
	}
	newMachine(t, st, "m1", `{"image": "app:1", "mounts": [{"volume": "vol_1", "path": "/data"}]}`, flaps.StateCreating)
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)

	// An operation under way holds the queue; an update waits behind it.
	busy, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock) // runs before the backend's Close, which waits for the job
	b.jobs.run(machineKey("demo", "m1"), func() { close(busy); <-release })
	<-busy
	setState(t, st, "m1", flaps.StateReplacing)
	b.Update("demo", "m1", true)

	done := make(chan error, 1)
	go func() { done <- b.DestroyApp(ctx, "demo") }()
	select {
	case err := <-done:
		t.Fatalf("DestroyApp returned (%v) before the operation under way ended", err)
	case <-time.After(30 * time.Millisecond):
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatalf("DestroyApp: %v", err)
	}
	if err := b.jobs.flush(ctx, machineKey("demo", "")); err != nil {
		t.Fatal(err)
	}
	if c := fd.container("mf-demo-m1"); c != nil {
		t.Fatalf("a container was created after DestroyApp: %+v", c)
	}
	if vols, _ := fd.client().ListVolumes(ctx, nil); len(vols) != 0 {
		t.Fatalf("volumes left after DestroyApp: %+v", vols)
	}

	// An app created again under the same name takes operations.
	if err := b.CreateApp(ctx, flaps.App{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	newMachine(t, st, "m2", `{"image": "app:1"}`, flaps.StateCreating)
	b.Create("demo", "m2")
	waitState(t, st, "m2", flaps.StateStarted)
}

// A container is created only while the volumes it mounts exist: one whose
// volume is gone fails, and Docker does not get to create an empty volume in
// its place. The same holds for the helpers of snapshots.
func TestContainerNeedsItsVolumes(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	ctx := t.Context()
	newMachine(t, st, "m1", `{"image": "app:1", "mounts": [{"volume": "vol_gone", "path": "/data"}]}`, flaps.StateCreating)
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateFailed)
	if c := fd.container("mf-demo-m1"); c != nil {
		t.Fatalf("container created without its volume: %+v", c)
	}
	err := b.withHelper(ctx, "demo", "vol_gone", "app:1", false, func(string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "vol_gone") {
		t.Fatalf("helper on a missing volume = %v, want an error naming it", err)
	}
	if vols, _ := fd.client().ListVolumes(ctx, nil); len(vols) != 0 {
		t.Fatalf("Docker created volumes: %+v", vols)
	}
}

// Operations on one machine run in the order they were asked for.
func TestOperationsKeepTheirOrder(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	newMachine(t, st, "m1", `{"image": "app:1"}`, flaps.StateCreating)
	b.Create("demo", "m1")
	b.Stop("demo", "m1", flaps.StopOptions{})
	b.Start("demo", "m1")
	b.Stop("demo", "m1", flaps.StopOptions{})
	var m flaps.Machine
	for deadline := time.Now().Add(settleTimeout); len(m.Events) < 4; time.Sleep(time.Millisecond) {
		if m, _ = st.GetMachine("demo", "m1"); time.Now().After(deadline) {
			break
		}
	}
	if got := history(m); m.State != flaps.StateStopped || got != "start started, exit stopped, start started, exit stopped" {
		t.Fatalf("state %s, events %s; want stopped after two boots and two exits", m.State, got)
	}
}

func TestExecSignalPs(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	newMachine(t, st, "m1", `{"image": "app:1", "init": {"cmd": ["serve"]}}`, flaps.StateCreating)
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	ctx := t.Context()

	res, err := b.Exec(ctx, "demo", "m1", flaps.MachineExecRequest{Command: []string{"false", "--stderr"}})
	if err != nil || res.ExitCode != 1 || res.Stdout != "ran: false --stderr\n" || res.Stderr != "to stderr\n" {
		t.Fatalf("Exec = %+v, %v", res, err)
	}
	res, err = b.Exec(ctx, "demo", "m1", flaps.MachineExecRequest{Cmd: "ls -l /"})
	if err != nil || res.Stdout != "ran: ls -l /\n" || res.ExitCode != 0 {
		t.Fatalf("Exec with cmd = %+v, %v", res, err)
	}
	// As on Fly, the command runs as root with HOME=/, whatever the image's USER.
	if e := fd.lastExec(); e.User != "0" || !slices.Contains(e.Env, "HOME=/") {
		t.Fatalf("exec user %q env %q, want 0 and HOME=/", e.User, e.Env)
	}
	// As on Fly, the command runs in /, whatever the image's WORKDIR.
	if got := fd.lastExec().WorkingDir; got != "/" {
		t.Fatalf("exec working dir = %q, want /", got)
	}
	// An executable that is not there is ErrExecNotFound (Fly's 412); a command
	// that runs and exits 127 by itself is an ordinary result.
	if _, err := b.Exec(ctx, "demo", "m1", flaps.MachineExecRequest{Command: []string{"/nonexistent"}}); !errors.Is(err, backend.ErrExecNotFound) {
		t.Fatalf("Exec of a missing executable: %v, want ErrExecNotFound", err)
	}
	if _, err := b.Exec(ctx, "demo", "m1", flaps.MachineExecRequest{Cmd: "cat", Stdin: "x"}); err == nil {
		t.Fatal("Exec with stdin succeeded")
	}

	if err := b.Signal(ctx, "demo", "m1", "SIGHUP"); err != nil {
		t.Fatalf("Signal: %v", err)
	}
	if got := fd.container("mf-demo-m1").Signals; !slices.Equal(got, []string{"SIGHUP"}) {
		t.Fatalf("signals = %v", got)
	}

	procs, err := b.Ps(ctx, "demo", "m1")
	if err != nil || len(procs) != 1 || procs[0].PID != 4242 || procs[0].Command != "serve" {
		t.Fatalf("Ps = %+v, %v", procs, err)
	}

	setState(t, st, "m1", flaps.StateStopping)
	b.Stop("demo", "m1", flaps.StopOptions{})
	waitState(t, st, "m1", flaps.StateStopped)
	if _, err := b.Exec(ctx, "demo", "m1", flaps.MachineExecRequest{Cmd: "ls"}); err == nil {
		t.Fatal("Exec in a stopped machine succeeded")
	}
}

// TestStopOptions: the signal and the timeout a stop or a restart is told go to
// Docker, in whole seconds; what it is not told is left to the container.
func TestStopOptions(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	newMachine(t, st, "m1", `{"image": "app:1", "stop_config": {"signal": "SIGTERM", "timeout": "10s"}}`, flaps.StateCreating)
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	for _, c := range []struct {
		how  flaps.StopOptions
		want string
	}{
		{flaps.StopOptions{}, "/"},
		{flaps.StopOptions{Signal: "SIGINT"}, "SIGINT/"},
		{flaps.StopOptions{Signal: "SIGQUIT", Timeout: 1500 * time.Millisecond}, "SIGQUIT/2"},
	} {
		setState(t, st, "m1", flaps.StateStopping)
		b.Stop("demo", "m1", c.how)
		waitState(t, st, "m1", flaps.StateStopped)
		setState(t, st, "m1", flaps.StateStarting)
		b.Start("demo", "m1")
		waitState(t, st, "m1", flaps.StateStarted)

		setState(t, st, "m1", flaps.StateStarting)
		b.Restart("demo", "m1", c.how)
		waitState(t, st, "m1", flaps.StateStarted)
		fd.mu.Lock()
		if !slices.Equal(fd.stops, []string{c.want, c.want}) {
			t.Errorf("stop and restart %+v = %q, want %q twice", c.how, fd.stops, c.want)
		}
		fd.stops = nil
		fd.mu.Unlock()
	}
}

// TestStartWhileReplaced: a start asked while an update that launches nothing
// replaces the container keeps the machine starting, and boots the new version.
func TestStartWhileReplaced(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"], fd.images["app:2"] = true, true
	b, st := openBackend(t, fd)
	startedMachine(t, fd, b, st, "m1", "")

	asked := make(chan struct{})
	b.jobs.run(machineKey("demo", "m1"), func() { <-asked })
	if _, err := st.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.State, m.Config.Image = flaps.StateReplacing, "app:2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Update("demo", "m1", false)
	var replaced flaps.Machine
	b.jobs.run(machineKey("demo", "m1"), func() { replaced, _ = st.GetMachine("demo", "m1") })
	ask(t, st, "m1", flaps.EventStart, flaps.StateStarting)
	b.Start("demo", "m1")
	close(asked)

	m := waitState(t, st, "m1", flaps.StateStarted)
	if replaced.State != flaps.StateStarting {
		t.Fatalf("state once replaced = %s, want starting", replaced.State)
	}
	if got := history(m); got != "start started, start asked, start started" {
		t.Fatalf("events = %s, want the two starts alone", got)
	}
	if got := fd.container("mf-demo-m1").Spec.Image; got != "app:2" {
		t.Fatalf("image = %s, want the update's", got)
	}
}
