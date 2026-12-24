//go:build docker

// Integration tests of the whole stack — API, docker backend, Fly Proxy and
// /.fly/api — against the real Docker daemon at MUDFLAPS_DOCKER_HOST (default:
// the local socket). They run only with -tags docker:
//
//	go test -tags docker -run Integration ./internal/server/
//
// They build their workload image FROM scratch from the docker backend's
// testdata/machine (nothing is pulled), running as user 1000:1000; every
// resource lives in a namespace of its own, and the run fails if any
// container, network or volume of it is left at the end.

package server

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/backend/docker"
	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/proxy"
)

var (
	itHost      string
	itNamespace string
	itImage     string
)

func TestMain(m *testing.M) {
	itHost = os.Getenv("MUDFLAPS_DOCKER_HOST")
	if itHost == "" {
		itHost = docker.DefaultHost
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	suffix := hex.EncodeToString(b)
	itNamespace = "itest-proxy-" + suffix
	itImage = "mudflaps-itest-proxy:" + suffix

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client, err := docker.NewClient(itHost)
	if err == nil {
		_, err = client.Negotiate(ctx)
	}
	if err == nil {
		err = buildMachineImage(ctx, client, itImage, "1000:1000")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "integration:", err)
		os.Exit(1)
	}
	code := m.Run()
	filter := []string{docker.LabelNamespace + "=" + itNamespace}
	var left []string
	if cs, _ := client.ListContainers(ctx, filter); len(cs) > 0 {
		for _, c := range cs {
			left = append(left, "container "+c.Names[0])
			_ = client.RemoveContainer(ctx, c.ID, true)
		}
	}
	if ns, _ := client.ListNetworks(ctx, filter); len(ns) > 0 {
		for _, n := range ns {
			left = append(left, "network "+n.Name)
			_ = client.RemoveNetwork(ctx, n.ID)
		}
	}
	if vs, _ := client.ListVolumes(ctx, filter); len(vs) > 0 {
		for _, v := range vs {
			left = append(left, "volume "+v.Name)
			_ = client.RemoveVolume(ctx, v.Name, true)
		}
	}
	if len(left) > 0 {
		fmt.Fprintln(os.Stderr, "integration: resources left behind:", strings.Join(left, ", "))
		code = 1
	}
	if err := client.RemoveImage(ctx, itImage, true); err != nil {
		fmt.Fprintln(os.Stderr, "integration: removing the workload image:", err)
		code = 1
	}
	os.Exit(code)
}

// buildMachineImage compiles the docker backend's test workload and builds
// it into a FROM scratch image that runs as user.
func buildMachineImage(ctx context.Context, c *docker.Client, image, user string) error {
	tmp, err := os.MkdirTemp("", "mudflaps-itest-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	bin := filepath.Join(tmp, "machine")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", bin, "../backend/docker/testdata/machine")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if out, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("go build: %v: %s", err, out)
	}
	binary, err := os.ReadFile(bin)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dockerfile := "FROM scratch\nCOPY machine /machine\nCOPY --chown=" + user + " data /data\nUSER " + user + "\nENTRYPOINT [\"/machine\"]\n"
	_ = tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0o755, Typeflag: tar.TypeDir})
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{{"Dockerfile", 0o644, []byte(dockerfile)}, {"machine", 0o755, binary}} {
		_ = tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(f.data)
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return c.BuildImage(ctx, image, "linux/amd64", &buf)
}

// stack is a running mudflaps: the API on an httptest server, the docker
// backend, and the proxy on a listener of its own.
type stack struct {
	*harness
	srv     *Server
	proxy   string // http://127.0.0.1:<port>
	dataDir string
}

func startStack(t *testing.T, idle time.Duration) *stack {
	t.Helper()
	return startStackWith(t, idle, nil)
}

// startStackWith is startStack with the docker backend's config adjusted by
// mutate.
func startStackWith(t *testing.T, idle time.Duration, mutate func(*docker.Config)) *stack {
	t.Helper()
	// Not t.TempDir, whose path has the test's name in it: with a long one the
	// path of a machine's /.fly/api socket is over the 107 bytes a Unix socket
	// may have, and the machine fails to boot.
	dataDir, err := os.MkdirTemp("", "mudflaps-itest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dataDir) })
	cfg := docker.Config{
		Host:      itHost,
		Prefix:    strings.TrimPrefix(itNamespace, "itest-") + "-",
		Namespace: itNamespace,
		Platform:  "linux/amd64",
		DataDir:   dataDir,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := Open(Options{
		Version: "itest",
		Backend: backend.Docker,
		Docker:  cfg,
		Proxy:   proxy.Config{Addr: "127.0.0.1:0", Idle: idle, WakeTimeout: 30 * time.Second},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Proxy().Serve(ctx, ln); close(done) }()
	s := &stack{harness: &harness{t: t, ts: ts}, srv: srv, proxy: "http://" + ln.Addr().String(), dataDir: cfg.DataDir}
	t.Cleanup(func() {
		for _, app := range []string{"web", "idle", "snap", "down", "skip", "race", "shared", "late", "crash", "self"} {
			s.do(http.MethodDelete, "/v1/apps/"+app, nil, nil)
		}
		cancel()
		<-done
		ts.Close()
		_ = srv.Close()
	})
	return s
}

// app creates an app and one machine of the workload serving HTTP on 8080,
// with the given extra service members, and waits for it to start.
func (s *stack) app(name, serviceExtra string) flaps.Machine {
	s.t.Helper()
	return s.appOn(itImage, name, "", serviceExtra)
}

// appOn is app on another image of the workload, with extra env members.
func (s *stack) appOn(image, name, envExtra, serviceExtra string) flaps.Machine {
	s.t.Helper()
	if code, body := s.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: name, OrgSlug: "personal"}, nil); code != http.StatusCreated {
		s.t.Fatalf("create app %s: %d %s", name, code, body)
	}
	cfg := `{"image": "` + image + `", "env": {"PORT": "8080"` + envExtra + `},
	  "services": [{"protocol": "tcp", "internal_port": 8080, "ports": [{"port": 80, "handlers": ["http"]}]` + serviceExtra + `}]}`
	code, body := s.do(http.MethodPost, "/v1/apps/"+name+"/machines", map[string]any{"config": rawJSON(cfg)}, nil)
	if code != http.StatusOK {
		s.t.Fatalf("create machine in %s: %d %s", name, code, body)
	}
	var m flaps.Machine
	s.mustJSON(body, &m)
	s.waitFor(name, m.ID, flaps.StateStarted)
	return m
}

type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }

// waitFor polls the API until the machine reaches state.
func (s *stack) waitFor(app, id string, state flaps.MachineState) flaps.Machine {
	s.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		_, body := s.do(http.MethodGet, "/v1/apps/"+app+"/machines/"+id, nil, nil)
		var m flaps.Machine
		s.mustJSON(body, &m)
		if m.State == state {
			return m
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("machine %s: state %s, want %s", id, m.State, state)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// via sends a GET through the proxy to <app>.localhost.
func (s *stack) via(app, path string) (int, string) {
	s.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, s.proxy+path, nil)
	req.Host = app + ".localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("proxy GET %s%s: %v", app, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// lifecycle posts start/stop/suspend and waits for the resting state.
func (s *stack) lifecycle(app, id, op string, rest flaps.MachineState) {
	s.t.Helper()
	if code, body := s.do(http.MethodPost, "/v1/apps/"+app+"/machines/"+id+"/"+op, nil, nil); code != http.StatusOK {
		s.t.Fatalf("%s: %d %s", op, code, body)
	}
	s.waitFor(app, id, rest)
}

// countEvents counts the events of a type of the machine's current version.
func (s *stack) countEvents(app, id, typ string) int {
	s.t.Helper()
	code, body := s.do(http.MethodGet, "/v1/apps/"+app+"/machines/"+id+"/events?limit=50", nil, nil)
	if code != http.StatusOK {
		s.t.Fatalf("events: %d %s", code, body)
	}
	var events []flaps.MachineEvent
	s.mustJSON(body, &events)
	n := 0
	for _, ev := range events {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// TestIntegrationProxy: the proxy routes to the container, and wakes a stopped
// and a suspended machine (once, however many requests arrive together).
func TestIntegrationProxy(t *testing.T) {
	s := startStack(t, time.Hour)
	m := s.app("web", "")
	hello := "hello from " + m.ID + "\n"

	if code, body := s.via("web", "/"); code != 200 || body != hello {
		t.Fatalf("proxy to the container = %d %q", code, body)
	}
	if _, body := s.via("web", "/whoami"); body != "1000\n" {
		t.Fatalf("workload uid = %q, want 1000 (non-root)", body)
	}

	// A stopped machine is started by the first request.
	s.lifecycle("web", m.ID, "stop", flaps.StateStopped)
	if code, body := s.via("web", "/"); code != 200 || body != hello {
		t.Fatalf("waking a stopped machine = %d %q", code, body)
	}
	// A suspended one is resumed.
	s.lifecycle("web", m.ID, "suspend", flaps.StateSuspended)
	if code, body := s.via("web", "/"); code != 200 || body != hello {
		t.Fatalf("resuming a suspended machine = %d %q", code, body)
	}

	// Concurrent requests to a stopped machine start it once.
	s.lifecycle("web", m.ID, "stop", flaps.StateStopped)
	before := s.countEvents("web", m.ID, flaps.EventStart)
	var wg sync.WaitGroup
	failures := make(chan string, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, body := s.via("web", "/"); code != 200 || body != hello {
				failures <- fmt.Sprintf("%d %q", code, body)
			}
		}()
	}
	wg.Wait()
	close(failures)
	for f := range failures {
		t.Fatalf("a concurrent request during the wake: %s", f)
	}
	s.waitFor("web", m.ID, flaps.StateStarted)
	if after := s.countEvents("web", m.ID, flaps.EventStart); after != before+1 {
		t.Fatalf("start events went from %d to %d, want exactly one more", before, after)
	}
}

// TestIntegrationFlyAPI: /.fly/api refuses a process that is not root until
// root gives it the socket. Then it serves the machine's metadata but not the
// machine, and the machine suspends itself through it and is woken by the next
// request. A suspension leaves the socket given; a restart does not.
func TestIntegrationFlyAPI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dc, image := dockerClient(t), itImage+"-root"
	if err := buildMachineImage(ctx, dc, image, "0:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dc.RemoveImage(context.Background(), image, true); err != nil {
			t.Errorf("removing the root image: %v", err)
		}
	})
	s := startStack(t, time.Hour)
	// On the host the socket belongs to mudflaps' user: the machine's process
	// runs as another one.
	user := strconv.Itoa(os.Getuid() + 1)
	m := s.appOn(image, "self", `, "RUN_AS": "`+user+`"`, "")
	if _, body := s.via("self", "/whoami"); body != user+"\n" {
		t.Fatalf("workload uid = %q, want %s", body, user)
	}
	own := "/v1/apps/self/machines/" + m.ID
	refused := func(when string) {
		t.Helper()
		if code, body := s.via("self", "/flyapi?path="+own+"/metadata"); code != http.StatusBadGateway || !strings.Contains(body, "permission denied") {
			t.Fatalf("/.fly/api for a non-root process %s = %d %q, want permission denied", when, code, body)
		}
	}
	served := func(when string) {
		t.Helper()
		if _, body := s.via("self", "/flyapi?path="+own+"/metadata"); body != "200 {}\n" {
			t.Fatalf("own metadata through /.fly/api %s = %q", when, body)
		}
	}
	refused("at first")
	if out := s.exec("self", m.ID, "flyapi", own+"/metadata"); out != "200 {}\n" {
		t.Fatalf("/.fly/api for the machine's root = %q, want it served", out)
	}

	s.exec("self", m.ID, "give", user)
	served("once given")
	if _, body := s.via("self", "/flyapi?path="+own); body != `403 {"error":"unauthorized"}`+"\n" {
		t.Fatalf("own machine through /.fly/api = %q, want 403", body)
	}

	if code, _ := s.via("self", "/suspend-self"); code != http.StatusAccepted {
		t.Fatalf("suspend-self = %d", code)
	}
	s.waitFor("self", m.ID, flaps.StateSuspended)
	if code, body := s.via("self", "/"); code != 200 || body != "hello from "+m.ID+"\n" {
		t.Fatalf("waking the self-suspended machine = %d %q", code, body)
	}
	served("after a suspension")

	if code, body := s.do(http.MethodPost, own+"/restart", nil, nil); code != http.StatusOK {
		t.Fatalf("restart: %d %s", code, body)
	}
	s.waitFor("self", m.ID, flaps.StateStarted)
	if code, body := s.via("self", "/"); code != 200 {
		t.Fatalf("after the restart = %d %q", code, body)
	}
	refused("after a restart")
}

// TestIntegrationAutostop: a machine without traffic is suspended by the
// autostop pass, and woken again by a request.
func TestIntegrationAutostop(t *testing.T) {
	s := startStack(t, 2*time.Second)
	m := s.app("idle", `, "autostop": "suspend", "autostart": true, "min_machines_running": 0`)
	if code, _ := s.via("idle", "/"); code != 200 {
		t.Fatalf("first request = %d", code)
	}
	// Two passes (first notice, then a full idle period) at most.
	got := s.waitFor("idle", m.ID, flaps.StateSuspended)
	if got.Events[0].Type != flaps.EventSuspension {
		t.Fatalf("events = %+v, want a suspension first", got.Events)
	}
	if code, body := s.via("idle", "/"); code != 200 || !strings.Contains(body, m.ID) {
		t.Fatalf("request after autostop = %d %q", code, body)
	}
}

// machineOn creates a machine of the workload in app with volume vol mounted
// at /data, and waits for it to start.
func (s *stack) machineOn(app, vol string) flaps.Machine {
	s.t.Helper()
	cfg := `{"image": "` + itImage + `", "mounts": [{"volume": "` + vol + `", "path": "/data"}]}`
	code, body := s.do(http.MethodPost, "/v1/apps/"+app+"/machines", map[string]any{"config": rawJSON(cfg)}, nil)
	if code != http.StatusOK {
		s.t.Fatalf("create machine on %s: %d %s", vol, code, body)
	}
	var m flaps.Machine
	s.mustJSON(body, &m)
	s.waitFor(app, m.ID, flaps.StateStarted)
	return m
}

// exec runs the workload's command in a machine and fails unless it exits 0.
func (s *stack) exec(app, id string, args ...string) string {
	s.t.Helper()
	code, body := s.do(http.MethodPost, "/v1/apps/"+app+"/machines/"+id+"/exec",
		flaps.MachineExecRequest{Command: append([]string{"/machine"}, args...)}, nil)
	var res flaps.ExecResponse
	if code == http.StatusOK {
		s.mustJSON(body, &res)
	}
	if code != http.StatusOK || res.ExitCode != 0 {
		s.t.Fatalf("exec %v: %d %s", args, code, body)
	}
	return res.Stdout
}

// TestIntegrationSnapshot: a file written on a volume is in a snapshot taken
// while its machine runs and in one taken while it is stopped; a new volume
// created from the snapshot gives a new machine the same bytes, with the
// owner the files had (the machine runs as 1000:1000 and can write there).
// The snapshot's data goes with its app.
func TestIntegrationSnapshot(t *testing.T) {
	s := startStack(t, time.Hour)
	if code, body := s.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "snap", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	vol := s.createVolume("snap", flaps.CreateVolumeRequest{Name: "data"})
	m := s.machineOn("snap", vol.ID)
	const note = "the same bytes, please\n"
	s.exec("snap", m.ID, "write", "/data/note.txt", note)

	s.snapshot("snap", vol.ID) // the machine runs
	s.lifecycle("snap", m.ID, "stop", flaps.StateStopped)
	s.snapshot("snap", vol.ID) // the machine is stopped
	snaps := s.snapshots("snap", vol.ID)
	if len(snaps) != 2 {
		t.Fatalf("snapshots = %+v, want two", snaps)
	}
	for _, snap := range snaps {
		if snap.Size != len(note) || !strings.HasPrefix(snap.Digest, "sha256:") {
			t.Fatalf("snapshot = %+v, want size %d and a sha256 digest", snap, len(note))
		}
	}
	archive := filepath.Join(s.dataDir, itNamespace, "snapshots", "snap", snaps[1].ID+".tar")
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("snapshot archive: %v", err)
	}

	restored := s.createVolume("snap", map[string]any{"name": "copy", "snapshot_id": snaps[1].ID})
	m2 := s.machineOn("snap", restored.ID)
	if got := s.exec("snap", m2.ID, "cat", "/data/note.txt"); got != note {
		t.Fatalf("restored file = %q, want %q", got, note)
	}
	s.exec("snap", m2.ID, "write", "/data/after.txt", "still writable")

	if code, body := s.do(http.MethodDelete, "/v1/apps/snap", nil, nil); code != http.StatusAccepted {
		t.Fatalf("delete app: %d %s", code, body)
	}
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		t.Fatalf("snapshot archive after deleting the app: %v, want it gone", err)
	}
}

// forwarder relays TCP connections to the daemon, so a test can take the
// daemon away (cut: every connection is dropped, new ones closed at once)
// and bring it back (restore).
type forwarder struct {
	ln      net.Listener
	network string
	addr    string

	mu    sync.Mutex
	down  bool
	conns map[net.Conn]bool
}

func newForwarder(t *testing.T) *forwarder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &forwarder{ln: ln, network: "unix", addr: strings.TrimPrefix(itHost, "unix://"), conns: map[net.Conn]bool{}}
	if rest, ok := strings.CutPrefix(itHost, "tcp://"); ok {
		f.network, f.addr = "tcp", rest
	}
	go f.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		f.cut()
	})
	return f
}

func (f *forwarder) host() string { return "tcp://" + f.ln.Addr().String() }

func (f *forwarder) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.relay(c)
	}
}

func (f *forwarder) relay(c net.Conn) {
	d, err := net.Dial(f.network, f.addr)
	if err != nil {
		_ = c.Close()
		return
	}
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		_, _ = c.Close(), d.Close()
		return
	}
	f.conns[c], f.conns[d] = true, true
	f.mu.Unlock()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(d, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, d); done <- struct{}{} }()
	<-done
	_, _ = c.Close(), d.Close()
	f.mu.Lock()
	delete(f.conns, c)
	delete(f.conns, d)
	f.mu.Unlock()
}

func (f *forwarder) cut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = true
	for c := range f.conns {
		_ = c.Close()
	}
}

func (f *forwarder) restore() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = false
}

// TestIntegrationDaemonDown: when the daemon stops answering, every machine
// and volume turns unreachable after the configured failed pings — the
// operations that need the host answer 503, an injected status still wins —
// and all are ok again once it answers.
func TestIntegrationDaemonDown(t *testing.T) {
	fwd := newForwarder(t)
	s := startStackWith(t, time.Hour, func(c *docker.Config) {
		c.Host = fwd.host()
		c.PingInterval, c.PingFailures = 200*time.Millisecond, 2
	})
	m := s.app("down", "")
	vol := s.createVolume("down", flaps.CreateVolumeRequest{Name: "data"})
	base := "/v1/apps/down/machines/" + m.ID
	waitHosts := func(want flaps.HostStatus) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			machine := s.waitFor("down", m.ID, flaps.StateStarted).HostStatus
			volume := s.getVolume("down", vol.ID).HostStatus
			if machine == want && volume == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("host status: machine %q, volume %q; want %q", machine, volume, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitHosts(flaps.HostStatusOK)

	fwd.cut()
	waitHosts(flaps.HostStatusUnreachable)
	if code, body := s.do(http.MethodPost, base+"/stop", nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("stop with the daemon away = %d %s, want 503", code, body)
	}
	inject := "/_mudflaps/apps/down/machines/" + m.ID + "/host_status"
	if code, body := s.do(http.MethodPut, inject, map[string]any{"host_status": "ok"}, nil); code != http.StatusOK {
		t.Fatalf("inject: %d %s", code, body)
	}
	if got := s.waitFor("down", m.ID, flaps.StateStarted).HostStatus; got != flaps.HostStatusOK {
		t.Fatalf("injected ok with the daemon away = %q", got)
	}
	if code, body := s.do(http.MethodDelete, inject, nil, nil); code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", code, body)
	}

	fwd.restore()
	waitHosts(flaps.HostStatusOK)
	s.lifecycle("down", m.ID, "stop", flaps.StateStopped)
}

// dockerClient returns a negotiated client for the test daemon.
func dockerClient(t *testing.T) *docker.Client {
	t.Helper()
	c, err := docker.NewClient(itHost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Negotiate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestIntegrationUpdateSkipLaunch: an update with skip_launch leaves the
// machine stopped with the new version and no container; the next start runs
// the new config.
func TestIntegrationUpdateSkipLaunch(t *testing.T) {
	s := startStack(t, time.Hour)
	dc := dockerClient(t)
	m := s.app("skip", "")
	s.lifecycle("skip", m.ID, "stop", flaps.StateStopped)

	cfg := `{"image": "` + itImage + `", "env": {"PORT": "8080", "RELEASE": "2"}}`
	code, body := s.do(http.MethodPost, "/v1/apps/skip/machines/"+m.ID,
		map[string]any{"config": rawJSON(cfg), "skip_launch": true}, nil)
	if code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	var updated flaps.Machine
	s.mustJSON(body, &updated)
	got := s.waitFor("skip", m.ID, flaps.StateStopped)
	if got.InstanceID != updated.InstanceID || s.countEvents("skip", m.ID, flaps.EventStart) != 0 {
		t.Fatalf("after the update: instance %s (want %s), events %+v", got.InstanceID, updated.InstanceID, got.Events)
	}
	prefix := strings.TrimPrefix(itNamespace, "itest-") + "-"
	if _, err := dc.InspectContainer(t.Context(), prefix+"skip-"+m.ID); !docker.IsNotFound(err) {
		t.Fatalf("container after an update with skip_launch: %v, want none", err)
	}
	s.lifecycle("skip", m.ID, "start", flaps.StateStarted)
	if out := s.exec("skip", m.ID, "env", "RELEASE"); out != "2\n" {
		t.Fatalf("RELEASE after start = %q, want the new config's", out)
	}
}

// TestIntegrationDeleteAppRaces: deleting an app answers 202 and leaves
// nothing — no container, network or volume of the namespace, and no volume
// Docker would have created again, without labels — both right after its
// running machine was destroyed with force (the daemon is still removing the
// container: before the fix, 500 with Docker's 409) and while an update of
// the machine is under way (a stop that takes its 2s timeout).
func TestIntegrationDeleteAppRaces(t *testing.T) {
	s := startStack(t, time.Hour)
	dc := dockerClient(t)
	ctx := t.Context()
	prefix := strings.TrimPrefix(itNamespace, "itest-") + "-"
	for round, updating := range []bool{false, false, false, true} {
		if code, body := s.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "race", OrgSlug: "personal"}, nil); code != http.StatusCreated {
			t.Fatalf("round %d: create app: %d %s", round, code, body)
		}
		vol := s.createVolume("race", flaps.CreateVolumeRequest{Name: "data"})
		// SIGUSR1 does not stop the workload: a stop lasts its timeout.
		cfg := `{"image": "` + itImage + `", "mounts": [{"volume": "` + vol.ID + `", "path": "/data"}],
		  "stop_config": {"signal": "SIGUSR1", "timeout": "2s"}}`
		code, body := s.do(http.MethodPost, "/v1/apps/race/machines", map[string]any{"config": rawJSON(cfg)}, nil)
		if code != http.StatusOK {
			t.Fatalf("round %d: create machine: %d %s", round, code, body)
		}
		var m flaps.Machine
		s.mustJSON(body, &m)
		s.waitFor("race", m.ID, flaps.StateStarted)

		if updating {
			if code, body := s.do(http.MethodPost, "/v1/apps/race/machines/"+m.ID, map[string]any{"config": rawJSON(cfg)}, nil); code != http.StatusOK {
				t.Fatalf("round %d: update: %d %s", round, code, body)
			}
			time.Sleep(300 * time.Millisecond) // the update is stopping the old container
		} else if code, body := s.do(http.MethodDelete, "/v1/apps/race/machines/"+m.ID+"?force=true", nil, nil); code != http.StatusOK {
			t.Fatalf("round %d: destroy: %d %s", round, code, body)
		}
		if code, body := s.do(http.MethodDelete, "/v1/apps/race", nil, nil); code != http.StatusAccepted {
			t.Fatalf("round %d: delete app = %d %s, want 202", round, code, body)
		}

		time.Sleep(500 * time.Millisecond) // room for a stray operation to show
		filter := []string{docker.LabelNamespace + "=" + itNamespace}
		cs, _ := dc.ListContainers(ctx, filter)
		ns, _ := dc.ListNetworks(ctx, filter)
		vs, _ := dc.ListVolumes(ctx, filter)
		if len(cs)+len(ns)+len(vs) != 0 {
			t.Fatalf("round %d: left behind: containers %+v, networks %+v, volumes %+v", round, cs, ns, vs)
		}
		if v, err := dc.InspectVolume(ctx, prefix+"race-"+vol.ID); !docker.IsNotFound(err) {
			_ = dc.RemoveVolume(ctx, prefix+"race-"+vol.ID, true)
			t.Fatalf("round %d: volume %s is back (labels %v, err %v)", round, vol.ID, v.Labels, err)
		}
	}
}

// TestIntegrationSharedContainers: a shared container joins the app's
// network with its alias — a machine reaches it by that name — and a gateway
// priority below the default; it leaves the network before the network goes.
func TestIntegrationSharedContainers(t *testing.T) {
	dc := dockerClient(t)
	ctx := t.Context()
	name := "mudflaps-itest-shared-" + strings.TrimPrefix(itNamespace, "itest-proxy-")
	cid, err := dc.CreateContainer(ctx, name, "linux/amd64", docker.ContainerSpec{
		Image: itImage, Env: []string{"PORT=8080", "FLY_MACHINE_ID=shared"},
		HostConfig: docker.HostConfig{RestartPolicy: docker.RestartPolicy{Name: "no"}},
	})
	if err != nil {
		t.Fatalf("shared container: %v", err)
	}
	t.Cleanup(func() { _ = dc.RemoveContainer(context.Background(), cid, true) })
	if err := dc.StartContainer(ctx, cid); err != nil {
		t.Fatal(err)
	}

	s := startStackWith(t, time.Hour, func(c *docker.Config) {
		c.SharedContainers = []docker.SharedContainer{{Name: name, Alias: "mail"}}
	})
	m := s.app("shared", "")
	if out := s.exec("shared", m.ID, "get", "http://mail:8080/"); out != "hello from shared\n" {
		t.Fatalf("GET http://mail:8080/ from the machine = %q", out)
	}
	network := strings.TrimPrefix(itNamespace, "itest-") + "-shared"
	in, err := dc.InspectContainer(ctx, cid)
	if err != nil {
		t.Fatal(err)
	}
	ep, ok := in.NetworkSettings.Networks[network]
	if !ok || (dc.HasGwPriority() && ep.GwPriority != -1) {
		t.Fatalf("shared container on %s: %v, gateway priority %d; want joined with -1", network, ok, ep.GwPriority)
	}
	if code, body := s.do(http.MethodDelete, "/v1/apps/shared", nil, nil); code != http.StatusAccepted {
		t.Fatalf("delete app = %d %s, want 202", code, body)
	}
	if in, _ := dc.InspectContainer(ctx, cid); len(in.NetworkSettings.Networks) != 1 {
		t.Fatalf("shared container after the app went: networks %v, want its own only", in.NetworkSettings.Networks)
	}
}

// TestIntegrationUpdateWaitsForItsSecrets: while an update waits for a secrets
// version still to come, the old container runs on, and a start is refused; the
// new one, once it is there, has the new config and secrets.
func TestIntegrationUpdateWaitsForItsSecrets(t *testing.T) {
	s := startStack(t, time.Hour)
	dc := dockerClient(t)
	m := s.app("late", "")
	s.srv.store.MoveSecretsVersion(clock.Real(), 100)
	ahead := s.setSecret("late", "TOKEN") + 1000 // ten seconds, for a slow machine to look meanwhile

	cfg := `{"image": "` + itImage + `", "env": {"PORT": "8080", "RELEASE": "2"}}`
	code, body := s.do(http.MethodPost, "/v1/apps/late/machines/"+m.ID,
		map[string]any{"config": rawJSON(cfg), "min_secrets_version": ahead}, nil)
	if code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	var updated flaps.Machine
	s.mustJSON(body, &updated)
	if code, body := s.do(http.MethodPost, "/v1/apps/late/machines/"+m.ID+"/start", nil, nil); code != http.StatusPreconditionFailed {
		t.Fatalf("start while the update waits = %d %s, want 412", code, body)
	}
	time.Sleep(time.Second)
	name := strings.TrimPrefix(itNamespace, "itest-") + "-late-" + m.ID
	in, err := dc.InspectContainer(t.Context(), name)
	if err != nil || !in.State.Running || in.Config.Labels[docker.LabelInstance] != m.InstanceID {
		t.Fatalf("container while the update waits = %+v, %v; want the old one, running", in.State, err)
	}
	if got := s.getMachine("late", m.ID); got.State != flaps.StateReplacing || got.InstanceID != m.InstanceID {
		t.Fatalf("machine while the update waits = %s at %s, want replacing at %s", got.State, got.InstanceID, m.InstanceID)
	}
	if got := s.waitFor("late", m.ID, flaps.StateStarted); got.InstanceID != updated.InstanceID {
		t.Fatalf("started at %s, want the update's %s", got.InstanceID, updated.InstanceID)
	}
	if out := s.exec("late", m.ID, "env", "RELEASE") + s.exec("late", m.ID, "env", "TOKEN"); out != "2\nx\n" {
		t.Fatalf("RELEASE and TOKEN after the update = %q, want the new ones", out)
	}
}

// TestIntegrationBetweenCrashes: a machine that keeps crashing takes a stop
// asked for in the pause before its restart and ignores it, as on Fly: it starts
// again, and crashes again, with the count of its restarts going on. A start
// ends the pause at once, and an update without launch holds the machine.
func TestIntegrationBetweenCrashes(t *testing.T) {
	s := startStack(t, time.Hour)
	if code, body := s.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "crash", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	cfg := `{"image": "` + itImage + `", "env": {"CRASH_AFTER": "200ms", "CRASH_CODE": "3"}, "restart": {"policy": "always"}}`
	code, body := s.do(http.MethodPost, "/v1/apps/crash/machines", map[string]any{"config": rawJSON(cfg)}, nil)
	if code != http.StatusOK {
		t.Fatalf("create machine: %d %s", code, body)
	}
	var m flaps.Machine
	s.mustJSON(body, &m)
	crashes := func(n int) {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for s.countEvents("crash", m.ID, flaps.EventExit) < n {
			if time.Now().After(deadline) {
				t.Fatalf("no crash number %d: %s", n, history(s.events("crash", m.ID, "?limit=50")))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	crashes(5) // the pause after the fifth lasts 1.6 s
	before := s.events("crash", m.ID, "?limit=50")
	if code, body := s.do(http.MethodPost, "/v1/apps/crash/machines/"+m.ID+"/stop", nil, nil); code != http.StatusOK || strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Fatalf("stop in the pause = %d %s, want 200 {\"ok\":true}", code, body)
	}
	crashes(6)
	after := s.events("crash", m.ID, "?limit=50")
	if got, want := history(after), history(before)+", restart starting flyd, start started flyd, exit stopped flyd"; got != want {
		t.Fatalf("events after a stop in the pause:\n%s\nwant\n%s", got, want)
	}
	if exit := after[0].Request; *exit.RestartCount != 5 || !exit.ExitEvent.Restarting || exit.ExitEvent.RequestedStop {
		t.Fatalf("exit after a stop in the pause = %+v, %d restarts; want one more crash", exit.ExitEvent, *exit.RestartCount)
	}

	// The pause now lasts 3.2 s.
	if code, body := s.do(http.MethodPost, "/v1/apps/crash/machines/"+m.ID+"/start", nil, nil); code != http.StatusOK || !strings.Contains(string(body), `"previous_state":"stopped"`) {
		t.Fatalf("start in the pause = %d %s, want 200 from stopped", code, body)
	}
	crashes(7)
	before, after = after, s.events("crash", m.ID, "?limit=50")
	if got, want := history(after), history(before)+", start starting user, restart starting flyd, start started flyd, exit stopped flyd"; got != want {
		t.Fatalf("events after a start in the pause:\n%s\nwant\n%s", got, want)
	}
	if got := *after[0].Request.RestartCount; got != 6 {
		t.Fatalf("exit after a start in the pause has %d restarts, want the count going on to 6", got)
	}
	if paused := after[2].Timestamp - after[4].Timestamp; paused > 3000 {
		t.Fatalf("a start in the pause left it %d ms long, want it cut short", paused)
	}

	// And now 6.4 s.
	off := `{"image": "` + itImage + `", "env": {"CRASH_AFTER": "200ms", "CRASH_CODE": "3"}, "restart": {"policy": "no"}}`
	if code, body := s.do(http.MethodPost, "/v1/apps/crash/machines/"+m.ID, map[string]any{"config": rawJSON(off), "skip_launch": true}, nil); code != http.StatusOK {
		t.Fatalf("update in the pause = %d %s", code, body)
	}
	s.waitFor("crash", m.ID, flaps.StateStopped)
	held := history(s.events("crash", m.ID, "?limit=50"))
	time.Sleep(8 * time.Second)
	if got := history(s.events("crash", m.ID, "?limit=50")); got != held {
		t.Fatalf("events after an update in the pause:\n%s\nwant the machine to rest\n%s", got, held)
	}
	s.waitFor("crash", m.ID, flaps.StateStopped)
}
