package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNewClientHosts(t *testing.T) {
	for _, ok := range []string{DefaultHost, "unix:///tmp/d.sock", "tcp://127.0.0.1:2375", "http://localhost:2375"} {
		if _, err := NewClient(ok); err != nil {
			t.Fatalf("NewClient(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "unix://", "ftp://x", "tcp://", "/var/run/docker.sock"} {
		if _, err := NewClient(bad); err == nil {
			t.Fatalf("NewClient(%q) accepted a bad host", bad)
		}
	}
}

func TestNegotiate(t *testing.T) {
	cases := []struct {
		server, serverMin, want string
		fails                   bool
	}{
		{"1.56", "1.40", MaxAPIVersion, false}, // newer daemon: the client's highest
		{"1.43", "1.12", "1.43", false},        // older daemon: its own version
		{"1.40", "1.12", "", true},             // too old for the client
		{"1.60", "1.50", "", true},             // no longer speaks the client's versions
	}
	for _, c := range cases {
		fd := newFakeDaemon(t)
		fd.apiVersion, fd.minAPIVersion = c.server, c.serverMin
		cl, err := NewClient(fd.host())
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		_, err = cl.Negotiate(t.Context())
		if c.fails {
			if err == nil {
				t.Fatalf("daemon %s (min %s): negotiated %s, want an error", c.server, c.serverMin, cl.APIVersion())
			}
			continue
		}
		if err != nil || cl.APIVersion() != c.want {
			t.Fatalf("daemon %s: version %q, err %v; want %s", c.server, cl.APIVersion(), err, c.want)
		}
	}

	// A daemon that does not answer is reported as such.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cl, _ := NewClient("tcp://" + addr)
	if _, err := cl.Negotiate(t.Context()); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("Negotiate with no daemon = %v, want a not-reachable error", err)
	}
	// Nothing is sent before negotiation.
	if _, err := cl.ListContainers(t.Context(), nil); err == nil {
		t.Fatal("a call before Negotiate succeeded")
	}
}

// TestUnixSocket talks to a daemon on a Unix socket, the default transport.
func TestUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	if len(sock) > 100 {
		t.Skipf("temp dir too long for a Unix socket: %s", sock)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	fd := newFakeDaemon(t)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(fd.serve)}}
	srv.Start()
	t.Cleanup(srv.Close)
	cl, err := NewClient("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Negotiate(t.Context()); err != nil {
		t.Fatalf("Negotiate over a Unix socket: %v", err)
	}
	if _, err := cl.ListNetworks(t.Context(), nil); err != nil {
		t.Fatalf("ListNetworks over a Unix socket: %v", err)
	}
}

func TestSplitRef(t *testing.T) {
	for ref, want := range map[string][2]string{
		"nginx":                             {"nginx", "latest"},
		"nginx:1.25":                        {"nginx", "1.25"},
		"registry.fly.io/app:deploy-1":      {"registry.fly.io/app", "deploy-1"},
		"localhost:5000/app":                {"localhost:5000/app", "latest"},
		"localhost:5000/app:v2":             {"localhost:5000/app", "v2"},
		"nginx@sha256:0123456789abcdef0000": {"nginx@sha256:0123456789abcdef0000", ""},
	} {
		if name, tag := splitRef(ref); name != want[0] || tag != want[1] {
			t.Fatalf("splitRef(%q) = %q, %q; want %q, %q", ref, name, tag, want[0], want[1])
		}
	}
}

func TestImages(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["local:1"] = true
	fd.pullable["remote/app:2"] = true
	cl := fd.client()
	ctx := t.Context()

	if ok, err := cl.ImageExists(ctx, "local:1"); !ok || err != nil {
		t.Fatalf("ImageExists(local:1) = %v, %v", ok, err)
	}
	if ok, err := cl.ImageExists(ctx, "remote/app:2"); ok || err != nil {
		t.Fatalf("ImageExists(remote/app:2) before pull = %v, %v", ok, err)
	}
	if err := cl.PullImage(ctx, "remote/app:2", "linux/amd64"); err != nil {
		t.Fatalf("PullImage: %v", err)
	}
	if ok, _ := cl.ImageExists(ctx, "remote/app:2"); !ok {
		t.Fatal("pulled image not present")
	}
	// A failure inside the progress stream is an error.
	if err := cl.PullImage(ctx, "nope/missing", ""); err == nil || !strings.Contains(err.Error(), "pull access denied") {
		t.Fatalf("PullImage of a missing image = %v, want the stream's error", err)
	}
}

func TestNetworksAndVolumes(t *testing.T) {
	fd := newFakeDaemon(t)
	cl := fd.client()
	ctx := t.Context()
	labels := map[string]string{"mudflaps.namespace": "t"}

	id, err := cl.CreateNetwork(ctx, "mf-demo", labels)
	if err != nil || id == "" {
		t.Fatalf("CreateNetwork = %q, %v", id, err)
	}
	if _, err := cl.CreateNetwork(ctx, "mf-demo", labels); !IsConflict(err) {
		t.Fatalf("duplicate CreateNetwork = %v, want a conflict", err)
	}
	if _, err := cl.CreateNetwork(ctx, "unlabeled", nil); err != nil {
		t.Fatal(err)
	}
	nets, err := cl.ListNetworks(ctx, []string{"mudflaps.namespace=t"})
	if err != nil || len(nets) != 1 || nets[0].Name != "mf-demo" {
		t.Fatalf("ListNetworks by label = %+v, %v", nets, err)
	}
	if err := cl.RemoveNetwork(ctx, id); err != nil {
		t.Fatalf("RemoveNetwork: %v", err)
	}
	if err := cl.RemoveNetwork(ctx, id); !IsNotFound(err) {
		t.Fatalf("RemoveNetwork twice = %v, want not found", err)
	}

	if err := cl.CreateVolume(ctx, "mf-vol_1", labels); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	vols, err := cl.ListVolumes(ctx, []string{"mudflaps.namespace=t"})
	if err != nil || len(vols) != 1 || vols[0].Name != "mf-vol_1" {
		t.Fatalf("ListVolumes = %+v, %v", vols, err)
	}
	if err := cl.RemoveVolume(ctx, "mf-vol_1", false); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
	if err := cl.RemoveVolume(ctx, "mf-vol_1", false); !IsNotFound(err) {
		t.Fatalf("RemoveVolume twice = %v, want not found", err)
	}
}

func TestContainers(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	cl := fd.client()
	ctx := t.Context()
	timeout := 7
	spec := ContainerSpec{
		Image:      "app:1",
		Cmd:        []string{"serve"},
		Labels:     map[string]string{"mudflaps.namespace": "t"},
		StopSignal: "SIGINT",
		HostConfig: HostConfig{RestartPolicy: RestartPolicy{Name: "no"}},
	}
	id, err := cl.CreateContainer(ctx, "mf-demo-m1", "linux/amd64", spec)
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	if fd.container("mf-demo-m1").Platform != "linux/amd64" {
		t.Fatal("platform not sent")
	}
	if _, err := cl.CreateContainer(ctx, "mf-demo-m1", "", spec); !IsConflict(err) {
		t.Fatalf("duplicate name = %v, want a conflict", err)
	}
	if _, err := cl.CreateContainer(ctx, "other", "", ContainerSpec{Image: "missing:1"}); !IsNotFound(err) {
		t.Fatalf("missing image = %v, want not found", err)
	}

	// Files land in the container before it starts.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "etc/app.conf", Mode: 0o640, Size: 5, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("hello"))
	_ = tw.Close()
	if err := cl.CopyToContainer(ctx, id, "/", &buf); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	if f := fd.container(id).Files["/etc/app.conf"]; string(f.Data) != "hello" || f.Mode != 0o640 {
		t.Fatalf("copied file = %+v", f)
	}

	if err := cl.StartContainer(ctx, id); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	if err := cl.StartContainer(ctx, id); err != nil {
		t.Fatalf("starting a running container = %v, want no error (304)", err)
	}
	if in, err := cl.InspectContainer(ctx, "mf-demo-m1"); err != nil || !in.State.Running || in.Config.Labels["mudflaps.namespace"] != "t" {
		t.Fatalf("InspectContainer = %+v, %v", in, err)
	}
	top, err := cl.TopContainer(ctx, id, "")
	if err != nil || len(top.Processes) != 1 || !slices.Contains(top.Titles, "PID") {
		t.Fatalf("TopContainer = %+v, %v", top, err)
	}
	if err := cl.KillContainer(ctx, id, "SIGUSR1"); err != nil {
		t.Fatalf("KillContainer: %v", err)
	}
	if err := cl.PauseContainer(ctx, id); err != nil {
		t.Fatalf("PauseContainer: %v", err)
	}
	if err := cl.UnpauseContainer(ctx, id); err != nil {
		t.Fatalf("UnpauseContainer: %v", err)
	}
	if err := cl.StopContainer(ctx, id, "SIGTERM", &timeout); err != nil {
		t.Fatalf("StopContainer: %v", err)
	}
	c := fd.container(id)
	if c.State.Running || !slices.Equal(c.Signals, []string{"SIGUSR1"}) || !slices.Equal(c.Stops, []string{"SIGTERM/7"}) {
		t.Fatalf("container after kill/stop = %+v", c)
	}
	if err := cl.RestartContainer(ctx, id, "", nil); err != nil {
		t.Fatalf("RestartContainer: %v", err)
	}
	list, err := cl.ListContainers(ctx, []string{"mudflaps.namespace=t"})
	if err != nil || len(list) != 1 || list[0].Names[0] != "/mf-demo-m1" {
		t.Fatalf("ListContainers = %+v, %v", list, err)
	}
	fd.startRemoval(id)
	if err := cl.RemoveContainer(ctx, id, true); !IsRemovalInProgress(err) || !IsConflict(err) {
		t.Fatalf("RemoveContainer during a removal = %v, want 409 already in progress", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cl.WaitContainerRemoved(ctx, id) }()
	for !slices.Contains(fd.callLog(), "POST /containers/"+id+"/wait") {
		time.Sleep(time.Millisecond)
	}
	fd.finishRemoval(id)
	if err := <-waited; err != nil {
		t.Fatalf("WaitContainerRemoved: %v", err)
	}
	if err := cl.WaitContainerRemoved(ctx, id); !IsNotFound(err) {
		t.Fatalf("WaitContainerRemoved of a gone container = %v, want not found", err)
	}
	if err := cl.RemoveContainer(ctx, id, true); !IsNotFound(err) || IsRemovalInProgress(err) {
		t.Fatalf("RemoveContainer of a gone container = %v, want not found", err)
	}
}

func TestExec(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	cl := fd.client()
	ctx := t.Context()
	id, _ := cl.CreateContainer(ctx, "c", "", ContainerSpec{Image: "app:1"})
	if _, err := cl.ExecCreate(ctx, id, ExecConfig{Cmd: []string{"ls"}}); err == nil {
		t.Fatal("exec in a stopped container succeeded")
	}
	_ = cl.StartContainer(ctx, id)

	execID, err := cl.ExecCreate(ctx, id, ExecConfig{Cmd: []string{"false", "--stderr"}, WorkingDir: "/srv", User: "0", Env: []string{"HOME=/"}})
	if err != nil {
		t.Fatalf("ExecCreate: %v", err)
	}
	if e := fd.exec(execID); e.User != "0" || len(e.Env) != 1 || e.Env[0] != "HOME=/" {
		t.Fatalf("exec sent user %q env %q, want 0 and [HOME=/]", e.User, e.Env)
	}
	stdout, stderr, err := cl.ExecStart(ctx, execID)
	if err != nil || string(stdout) != "ran: false --stderr\n" || string(stderr) != "to stderr\n" {
		t.Fatalf("ExecStart = %q, %q, %v", stdout, stderr, err)
	}
	if in, err := cl.InspectExec(ctx, execID); err != nil || in.ExitCode != 1 || in.Running {
		t.Fatalf("InspectExec = %+v, %v", in, err)
	}
	if got := fd.exec(execID).WorkingDir; got != "/srv" {
		t.Fatalf("exec working dir = %q, want /srv", got)
	}
}

func TestDemux(t *testing.T) {
	stream := append(fakeFrame(streamStdout, []byte("out1 ")), fakeFrame(streamStderr, []byte("err"))...)
	stream = append(stream, fakeFrame(streamStdout, []byte("out2"))...)
	out, errOut, err := demux(bytes.NewReader(stream))
	if err != nil || string(out) != "out1 out2" || string(errOut) != "err" {
		t.Fatalf("demux = %q, %q, %v", out, errOut, err)
	}
	if _, _, err := demux(bytes.NewReader(fakeFrame(9, []byte("x")))); err == nil {
		t.Fatal("demux accepted an unknown stream")
	}
	if _, _, err := demux(bytes.NewReader(fakeFrame(streamStdout, []byte("abc"))[:9])); err == nil {
		t.Fatal("demux accepted a truncated frame")
	}
}

func TestEvents(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	cl := fd.client()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	got := make(chan Event, 16)
	done := make(chan error, 1)
	go func() {
		done <- cl.Events(ctx, []string{"container"}, []string{"mudflaps.namespace=t"}, func(ev Event) { got <- ev })
	}()
	// Wait until the stream is subscribed, then make a labeled container die.
	deadline := time.After(2 * time.Second)
	for !slices.Contains(fd.callLog(), "GET /events") {
		select {
		case <-deadline:
			t.Fatal("events never subscribed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	time.Sleep(20 * time.Millisecond)
	labeled, _ := cl.CreateContainer(t.Context(), "labeled", "", ContainerSpec{Image: "app:1", Labels: map[string]string{"mudflaps.namespace": "t"}})
	_, _ = cl.CreateContainer(t.Context(), "other", "", ContainerSpec{Image: "app:1"})
	_ = cl.StartContainer(t.Context(), labeled)
	fd.crash(labeled, 3, false)

	var actions []string
	for len(actions) < 3 {
		select {
		case ev := <-got:
			if ev.Actor.ID != labeled {
				t.Fatalf("event for an unlabeled container: %+v", ev)
			}
			actions = append(actions, ev.Action)
			if ev.Action == "die" && ev.Actor.Attributes["exitCode"] != "3" {
				t.Fatalf("die event = %+v, want exitCode 3", ev)
			}
		case <-deadline:
			t.Fatalf("events so far %v, want create, start, die", actions)
		}
	}
	if !slices.Equal(actions, []string{"create", "start", "die"}) {
		t.Fatalf("actions = %v", actions)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Events after cancel = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after cancel")
	}
}

func TestAPIError(t *testing.T) {
	fd := newFakeDaemon(t)
	cl := fd.client()
	_, err := cl.InspectContainer(t.Context(), "nope")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 404 || !strings.Contains(apiErr.Message, "No such container") {
		t.Fatalf("error = %#v, want a 404 APIError with the daemon's message", err)
	}
	if !IsNotFound(err) || IsConflict(err) {
		t.Fatal("IsNotFound/IsConflict disagree with the status")
	}
}
