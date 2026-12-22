//go:build docker

// Integration tests against the real Docker daemon at MUDFLAPS_DOCKER_HOST
// (default: the local socket). They run only with -tags docker:
//
//	go test -tags docker -run Integration ./internal/backend/docker/
//
// They build their own workload image FROM scratch from testdata/machine, so
// nothing is pulled; every resource lives in a namespace of its own, and the
// run fails if any container, network or volume of it is left at the end.

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

var (
	itNamespace string // this run's namespace
	itImage     string // this run's workload image
	itHost      string
)

func init() { settleTimeout = time.Minute }

func TestMain(m *testing.M) {
	itHost = os.Getenv("MUDFLAPS_DOCKER_HOST")
	if itHost == "" {
		itHost = DefaultHost
	}
	suffix := randomHex(4)
	itNamespace = "itest-" + suffix
	itImage = "mudflaps-itest-machine:" + suffix

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client, err := NewClient(itHost)
	if err == nil {
		_, err = client.Negotiate(ctx)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "integration: no docker daemon:", err)
		os.Exit(1)
	}
	if err := buildImage(ctx, client); err != nil {
		fmt.Fprintln(os.Stderr, "integration: building the workload image:", err)
		os.Exit(1)
	}
	code := m.Run()
	if left := leftovers(ctx, client); len(left) > 0 {
		fmt.Fprintln(os.Stderr, "integration: resources left behind:", strings.Join(left, ", "))
		code = 1
	}
	if err := removeImage(ctx, client); err != nil {
		fmt.Fprintln(os.Stderr, "integration: removing the workload image:", err)
		code = 1
	}
	os.Exit(code)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// buildImage compiles testdata/machine for linux/amd64 and builds it into a
// FROM scratch image that runs as 1000:1000 (a non-root process, with /data
// its own so a fresh volume mounted there is writable) in WORKDIR /data, so
// a test sees that exec does not start there. /scratch, also its own, is a
// writable directory of the root filesystem.
func buildImage(ctx context.Context, c *Client) error {
	ctxTar, err := machineImageContext(ctx, "./testdata/machine")
	if err != nil {
		return err
	}
	return c.BuildImage(ctx, itImage, "linux/amd64", ctxTar)
}

// machineImageContext builds the tar build context of the workload image from
// the program in dir.
func machineImageContext(ctx context.Context, dir string) (io.Reader, error) {
	tmp, err := os.MkdirTemp("", "mudflaps-itest-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	bin := filepath.Join(tmp, "machine")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", bin, dir)
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if out, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("go build: %v: %s", err, out)
	}
	binary, err := os.ReadFile(bin)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dockerfile := "FROM scratch\nCOPY machine /machine\nCOPY --chown=1000:1000 data /data\nCOPY --chown=1000:1000 data /scratch\nUSER 1000:1000\nWORKDIR /data\nENTRYPOINT [\"/machine\"]\n"
	if err := tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{{"Dockerfile", 0o644, []byte(dockerfile)}, {"machine", 0o755, binary}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

func removeImage(ctx context.Context, c *Client) error {
	return c.RemoveImage(ctx, itImage, true)
}

// leftovers lists what the run's namespace still holds, removing it so a
// failed run does not leak.
func leftovers(ctx context.Context, c *Client) []string {
	filter := []string{LabelNamespace + "=" + itNamespace}
	var left []string
	if cs, err := c.ListContainers(ctx, filter); err == nil {
		for _, ct := range cs {
			left = append(left, "container "+firstName(ct.Names))
			_ = c.RemoveContainer(ctx, ct.ID, true)
		}
	}
	if ns, err := c.ListNetworks(ctx, filter); err == nil {
		for _, n := range ns {
			left = append(left, "network "+n.Name)
			_ = c.RemoveNetwork(ctx, n.ID)
		}
	}
	if vs, err := c.ListVolumes(ctx, filter); err == nil {
		for _, v := range vs {
			left = append(left, "volume "+v.Name)
			_ = c.RemoveVolume(ctx, v.Name, true)
		}
	}
	return left
}

// openReal opens a backend on the real daemon in the run's namespace, with
// app "demo" in the store and its network created; cleanup destroys the app
// and closes the backend.
func openReal(t *testing.T) (*Backend, *store.Store) {
	t.Helper()
	st := store.New()
	if _, err := st.CreateApp(flaps.App{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Host: itHost, Prefix: "mfit-" + strings.TrimPrefix(itNamespace, "itest-") + "-", Namespace: itNamespace,
		Platform: "linux/amd64", DataDir: t.TempDir()}
	b, err := Open(t.Context(), cfg, st, nil, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := b.CreateApp(t.Context(), flaps.App{Name: "demo"}); err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	t.Cleanup(func() {
		if err := b.DestroyApp(context.Background(), "demo"); err != nil {
			t.Errorf("DestroyApp: %v", err)
		}
		_ = b.Close()
	})
	return b, st
}

func execOK(t *testing.T, b *Backend, id string, cmd ...string) flaps.ExecResponse {
	t.Helper()
	res, err := b.Exec(t.Context(), "demo", id, flaps.MachineExecRequest{Command: cmd})
	if err != nil {
		t.Fatalf("exec %v: %v", cmd, err)
	}
	return res
}

func TestIntegrationMachineLifecycle(t *testing.T) {
	b, st := openReal(t)
	ctx := t.Context()
	if _, _, err := st.SetSecret("demo", "SECRET_TOKEN", "t0k3n", "now"); err != nil {
		t.Fatal(err)
	}
	vol := flaps.Volume{ID: "vol_it1"}
	if _, err := st.CreateVolume("demo", vol); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateVolume(ctx, "demo", vol); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	conf := base64.StdEncoding.EncodeToString([]byte("answer = 42\n"))
	newMachine(t, st, "m1", `{
	  "image": "`+itImage+`",
	  "env": {"GREETING": "hello"},
	  "guest": {"cpus": 1, "memory_mb": 128},
	  "mounts": [{"volume": "vol_it1", "path": "/data"}],
	  "files": [{"guest_path": "/etc/app/app.toml", "raw_value": "`+conf+`"}],
	  "stop_config": {"signal": "SIGTERM", "timeout": "5s"}
	}`, flaps.StateCreating)

	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)

	if got := execOK(t, b, "m1", "/machine", "cat", "/etc/app/app.toml"); got.Stdout != "answer = 42\n" {
		t.Fatalf("file = %q", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "env", "SECRET_TOKEN"); got.Stdout != "t0k3n\n" {
		t.Fatalf("secret env = %q", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "env", "FLY_MACHINE_ID"); got.Stdout != "m1\n" {
		t.Fatalf("FLY_MACHINE_ID = %q", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "stderr", "oops"); got.Stderr != "oops\n" || got.Stdout != "" {
		t.Fatalf("stderr exec = %+v", got)
	}
	// As on Fly, exec runs as root with HOME=/ (the image's USER is 1000).
	if got := execOK(t, b, "m1", "/machine", "uid"); got.Stdout != "0\n" {
		t.Fatalf("exec uid = %q, want 0", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "env", "HOME"); got.Stdout != "/\n" {
		t.Fatalf("exec HOME = %q, want /", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "pwd"); got.Stdout != "/\n" {
		t.Fatalf("exec working dir = %q, want / (the image's WORKDIR is /data)", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "exit", "3"); got.ExitCode != 3 {
		t.Fatalf("exit code = %d, want 3", got.ExitCode)
	}
	if got := execOK(t, b, "m1", "/machine", "exit", "127"); got.ExitCode != 127 {
		t.Fatalf("a command that exits 127 itself: exit code %d, want 127", got.ExitCode)
	}
	// An executable that is not there is Fly's 412, not a result.
	if _, err := b.Exec(ctx, "demo", "m1", flaps.MachineExecRequest{Command: []string{"/nonexistent"}}); !errors.Is(err, backend.ErrExecNotFound) {
		t.Fatalf("exec of a missing executable: %v, want ErrExecNotFound", err)
	}
	execOK(t, b, "m1", "/machine", "write", "/data/kept", "persisted")

	procs, err := b.Ps(ctx, "demo", "m1")
	if err != nil || len(procs) == 0 || !strings.Contains(procs[0].Command, "/machine") || procs[0].PID == 0 {
		t.Fatalf("Ps = %+v, %v", procs, err)
	}
	if err := b.Signal(ctx, "demo", "m1", "SIGUSR1"); err != nil {
		t.Fatalf("Signal: %v", err)
	}

	// As on Fly, a stop and a start give a fresh root filesystem; the volume
	// keeps its data, and the machine the secrets of its version.
	if _, _, err := st.SetSecret("demo", "SECRET_TOKEN", "later", "now"); err != nil {
		t.Fatal(err)
	}
	execOK(t, b, "m1", "/machine", "write", "/scratch/marker", "rootfs")
	setState(t, st, "m1", flaps.StateStopping)
	b.Stop("demo", "m1", flaps.StopOptions{})
	waitState(t, st, "m1", flaps.StateStopped)
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	if got := execOK(t, b, "m1", "/machine", "cat", "/scratch/marker"); got.ExitCode == 0 {
		t.Fatalf("root filesystem file after stop and start = %q, want it gone", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "cat", "/data/kept"); got.Stdout != "persisted" {
		t.Fatalf("volume data after stop and start = %q", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "env", "SECRET_TOKEN"); got.Stdout != "t0k3n\n" {
		t.Fatalf("secret env after stop and start = %q, want the version's", got.Stdout)
	}

	// A suspend and a resume keep it.
	execOK(t, b, "m1", "/machine", "write", "/scratch/marker", "rootfs")
	setState(t, st, "m1", flaps.StateSuspending)
	b.Suspend("demo", "m1")
	waitState(t, st, "m1", flaps.StateSuspended)
	if in, err := b.client.InspectContainer(ctx, b.containerName("demo", "m1")); err != nil || !in.State.Paused {
		t.Fatalf("suspended container = %+v, %v", in.State, err)
	}
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	if got := execOK(t, b, "m1", "/machine", "cat", "/scratch/marker"); got.Stdout != "rootfs" {
		t.Fatalf("root filesystem file after suspend and resume = %q, want it kept", got.Stdout)
	}

	// A restart gives a fresh root filesystem too, as on Fly; the volume keeps
	// its data. The signal it is told wins over stop_config's.
	ask(t, st, "m1", flaps.EventRestart, flaps.StateStarting)
	b.Restart("demo", "m1", flaps.StopOptions{Signal: "SIGINT"})
	m := waitState(t, st, "m1", flaps.StateStarted)
	if exit := m.Events[2]; exit.Type != flaps.EventExit || exit.Request == nil || exit.Request.ExitEvent.ExitCode != 130 {
		t.Fatalf("events after a restart with SIGINT = %+v, want an exit with code 130", m.Events)
	}
	if got := execOK(t, b, "m1", "/machine", "cat", "/scratch/marker"); got.ExitCode == 0 {
		t.Fatalf("root filesystem file after restart = %q, want it gone", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "cat", "/data/kept"); got.Stdout != "persisted" {
		t.Fatalf("volume data after restart = %q", got.Stdout)
	}

	// update: a new container with the new env, on the same volume.
	if _, err := st.UpdateMachine("demo", "m1", func(m *flaps.Machine) error {
		m.Config.Env["GREETING"] = "updated"
		m.State = flaps.StateReplacing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Update("demo", "m1", true)
	waitState(t, st, "m1", flaps.StateStarted)
	if got := execOK(t, b, "m1", "/machine", "env", "GREETING"); got.Stdout != "updated\n" {
		t.Fatalf("GREETING after update = %q", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "cat", "/data/kept"); got.Stdout != "persisted" {
		t.Fatalf("volume data after update = %q", got.Stdout)
	}

	setState(t, st, "m1", flaps.StateDestroying)
	b.Destroy("demo", "m1")
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := st.GetMachine("demo", "m1"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("destroy did not reap the machine")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := b.client.InspectContainer(ctx, b.containerName("demo", "m1")); !IsNotFound(err) {
		t.Fatalf("container after destroy: %v", err)
	}
	if err := b.DestroyVolume(ctx, "demo", vol); err != nil {
		t.Fatalf("DestroyVolume: %v", err)
	}
}

// TestIntegrationRestartPolicy: a machine whose process ends on its own boots
// again on a new container: its root filesystem is the image's, its volume and
// the secrets of its version stay.
func TestIntegrationRestartPolicy(t *testing.T) {
	b, st := openReal(t)
	ctx := t.Context()
	if _, _, err := st.SetSecret("demo", "SECRET_TOKEN", "t0k3n", "now"); err != nil {
		t.Fatal(err)
	}
	vol := flaps.Volume{ID: "vol_it1"}
	if _, err := st.CreateVolume("demo", vol); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateVolume(ctx, "demo", vol); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	newMachine(t, st, "m1", `{"image": "`+itImage+`", "restart": {"policy": "always"},
	  "mounts": [{"volume": "vol_it1", "path": "/data"}]}`, flaps.StateCreating)
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	execOK(t, b, "m1", "/machine", "write", "/data/kept", "persisted")
	execOK(t, b, "m1", "/machine", "write", "/scratch/marker", "rootfs")
	if _, _, err := st.SetSecret("demo", "SECRET_TOKEN", "later", "now"); err != nil {
		t.Fatal(err)
	}

	if err := b.Signal(ctx, "demo", "m1", "SIGKILL"); err != nil {
		t.Fatalf("Signal: %v", err)
	}
	deadline := time.Now().Add(settleTimeout)
	var m flaps.Machine
	for {
		m, _ = st.GetMachine("demo", "m1")
		if m.State == flaps.StateStarted && len(m.Events) > 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the machine did not come back: %s %s", m.State, history(m))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := history(m); got != "start started, exit stopped, restart starting, start started" {
		t.Fatalf("events = %s", got)
	}
	if exit := m.Events[2].Request.ExitEvent; exit.ExitCode != 137 || !exit.Restarting || exit.RequestedStop || exit.ExitedAt < "2025" {
		t.Fatalf("exit = %+v, want code 137, restarting", exit)
	}
	if got := execOK(t, b, "m1", "/machine", "cat", "/scratch/marker"); got.ExitCode == 0 {
		t.Fatalf("root filesystem file after the exit = %q, want it gone", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "cat", "/data/kept"); got.Stdout != "persisted" {
		t.Fatalf("volume data after the exit = %q", got.Stdout)
	}
	if got := execOK(t, b, "m1", "/machine", "env", "SECRET_TOKEN"); got.Stdout != "t0k3n\n" {
		t.Fatalf("secret env after the exit = %q, want the version's", got.Stdout)
	}
}

// TestIntegrationExitsAndFailures: the daemon's events settle machines whose
// process ends on its own; an image that cannot be pulled fails the machine.
func TestIntegrationExitsAndFailures(t *testing.T) {
	b, st := openReal(t)
	newMachine(t, st, "crash", `{"image": "`+itImage+`", "env": {"CRASH_AFTER": "1s", "CRASH_CODE": "3"}}`, flaps.StateCreating)
	newMachine(t, st, "done", `{"image": "`+itImage+`", "env": {"CRASH_AFTER": "1s", "CRASH_CODE": "0"}}`, flaps.StateCreating)
	// localhost:1 refuses at once: a failed pull without downloading anything.
	newMachine(t, st, "nopull", `{"image": "localhost:1/mudflaps-itest/missing:1"}`, flaps.StateCreating)
	for _, id := range []string{"crash", "done", "nopull"} {
		b.Create("demo", id)
	}
	waitState(t, st, "nopull", flaps.StateFailed)
	if m := waitState(t, st, "crash", flaps.StateFailed); m.Events[0].Type != flaps.EventExit {
		t.Fatalf("crash events = %+v", m.Events)
	}
	if m := waitState(t, st, "done", flaps.StateStopped); m.Events[0].Type != flaps.EventExit {
		t.Fatalf("done events = %+v", m.Events)
	}
}

// TestIntegrationLeftovers: resources of the namespace stop the next Open,
// and Clean removes them.
func TestIntegrationLeftovers(t *testing.T) {
	ctx := t.Context()
	client, err := NewClient(itHost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Negotiate(ctx); err != nil {
		t.Fatal(err)
	}
	ns := itNamespace + "-left"
	if _, err := client.CreateNetwork(ctx, "mfit-left-"+strings.TrimPrefix(itNamespace, "itest-"), map[string]string{LabelNamespace: ns}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Host: itHost, Prefix: "mfit-", Namespace: ns, Platform: "linux/amd64", DataDir: t.TempDir()}
	if _, err := Open(ctx, cfg, store.New(), nil, nil); err == nil {
		t.Fatal("Open succeeded over a leftover network")
	}
	cfg.Clean = true
	b, err := Open(ctx, cfg, store.New(), nil, nil)
	if err != nil {
		t.Fatalf("Open with Clean: %v", err)
	}
	_ = b.Close()
	if nets, _ := client.ListNetworks(ctx, []string{LabelNamespace + "=" + ns}); len(nets) != 0 {
		t.Fatalf("Clean left %+v", nets)
	}
}
