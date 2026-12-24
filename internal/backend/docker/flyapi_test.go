package docker

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// socketDo sends a request over a Unix socket, the way a machine calls
// /.fly/api ("http://flaps/...").
func socketDo(t *testing.T, sock, method, path string) (int, string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}}
	req, err := http.NewRequestWithContext(t.Context(), method, "http://flaps"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s over %s: %v", method, path, sock, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestFlyAPISocket(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	sock := filepath.Join(b.cfg.DataDir, "test", "flyapi", "demo-m1", "api")

	if _, err := os.Stat(sock); err == nil {
		t.Fatal("a socket exists before the machine")
	}
	newMachine(t, st, "m1", `{"image": "app:1"}`, flaps.StateCreating)
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)

	info, err := os.Stat(sock)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o755 {
		t.Fatalf("socket = %v, %v; want a 0755 socket", info, err)
	}
	if dir, _ := os.Stat(filepath.Dir(sock)); dir.Mode().Perm() != 0o755 {
		t.Fatalf("socket directory mode = %v, want 0755", dir.Mode().Perm())
	}
	mounts := fd.container("mf-demo-m1").Spec.HostConfig.Mounts
	if len(mounts) != 1 || mounts[0] != (Mount{Type: "bind", Source: filepath.Dir(sock), Target: "/.fly"}) {
		t.Fatalf("mounts = %+v, want the machine's directory bound at /.fly", mounts)
	}

	// Before the server hands over its handler, the socket says so.
	if code, _ := socketDo(t, sock, http.MethodGet, "/v1/apps/demo/secrets"); code != http.StatusServiceUnavailable {
		t.Fatalf("no handler yet = %d, want 503", code)
	}
	b.SetAPIHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "api:"+r.Method+" "+r.URL.RequestURI())
	}))
	for _, ok := range []string{
		"POST /v1/apps/demo/machines/m1/suspend",
		"POST /v1/apps/demo/machines/m1/stop",
		"GET /v1/apps/demo/machines/m1/metadata",
		"POST /v1/apps/demo/machines/m1/metadata/role",
		"GET /v1/apps/demo/secrets",
	} {
		method, path, _ := strings.Cut(ok, " ")
		if code, body := socketDo(t, sock, method, path); code != http.StatusOK || body != "api:"+ok {
			t.Errorf("%s = %d %q, want it served", ok, code, body)
		}
	}
	for _, denied := range []string{
		// Measured on Fly.
		"GET /v1/apps/demo/machines/m1",
		"POST /v1/apps/demo/machines/m1",
		"DELETE /v1/apps/demo/machines/m1?force=true",
		"POST /v1/apps/demo/machines/m1/exec",
		"GET /v1/apps/demo/machines",
		"POST /v1/apps/demo/machines",
		"GET /v1/apps/demo/volumes",
		"GET /v1/apps/other/machines/m1",
		"POST /v1/apps/other/machines/m1/stop",
		"POST /v1/apps/other/machines/m1/suspend",
		"GET /v1/apps/other/machines/m1/metadata",
		"POST /v1/apps/other/machines/m1/metadata/role",
		"GET /v1/apps/other/secrets",
		"POST /v1/apps/demo/secrets",
		"POST /v1/apps/demo/secrets/KEY",
		"DELETE /v1/apps/demo/secrets/KEY",
		// Fly answers these two.
		"GET /v1/apps/demo/secrets?show_secrets=true",
		"GET /v1/apps/demo/secrets/KEY",
		// Not measured, and refused by choice.
		"POST /v1/apps/demo/machines/m2/suspend",
		"POST /v1/apps/demo/machines/m2/stop",
		"GET /v1/apps/demo/machines/m2/metadata",
		"POST /v1/apps/demo/machines/m2/metadata/role",
		"POST /v1/apps/demo/machines/m1/start",
		"POST /v1/apps/demo/machines/m1/restart",
		"GET /v1/apps/demo/machines/m1/events",
		"DELETE /v1/apps/demo/machines/m1/metadata/role",
		"GET /v1/apps/demo",
		"DELETE /v1/apps/demo",
		"GET /v1/apps",
		"GET /v1/orgs/personal/machines",
		"GET /_mudflaps/apps/demo/delays",
		// An allowed path with another method, app or tail.
		"GET /v1/apps/demo/machines/m1/suspend",
		"GET /v1/apps/demo-twin/secrets",
		"POST /v1/apps/demo/machines/m1/metadata/role/more",
	} {
		method, path, _ := strings.Cut(denied, " ")
		if code, body := socketDo(t, sock, method, path); code != http.StatusForbidden || body != `{"error":"unauthorized"}`+"\n" {
			t.Errorf("%s = %d %q, want Fly's 403", denied, code, body)
		}
	}

	// Destroying the machine closes and removes its socket.
	setState(t, st, "m1", flaps.StateDestroying)
	b.Destroy("demo", "m1")
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(sock)); !os.IsNotExist(err) {
		t.Fatalf("socket directory after destroy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.cfg.DataDir, "test")); !os.IsNotExist(err) {
		t.Fatalf("namespace directory after Close: %v", err)
	}
}

// TestFlyAPISocketPerBoot: what a machine's root did to the socket lasts through
// a suspension, and until the next boot, which gets a new socket.
func TestFlyAPISocketPerBoot(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.images["app:1"] = true
	b, st := openBackend(t, fd)
	b.SetAPIHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "api") }))
	sock := filepath.Join(b.cfg.DataDir, "test", "flyapi", "demo-m1", "api")
	newMachine(t, st, "m1", `{"image": "app:1", "restart": {"policy": "always"}}`, flaps.StateCreating)
	b.Create("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)

	// give opens the socket to everybody, as the machine's root may.
	give := func() os.FileInfo {
		t.Helper()
		if err := os.Chmod(sock, 0o666); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(sock)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	given := give()
	setState(t, st, "m1", flaps.StateSuspending)
	b.Suspend("demo", "m1")
	waitState(t, st, "m1", flaps.StateSuspended)
	setState(t, st, "m1", flaps.StateStarting)
	b.Start("demo", "m1")
	waitState(t, st, "m1", flaps.StateStarted)
	if info, err := os.Stat(sock); err != nil || info.Mode().Perm() != 0o666 || !os.SameFile(info, given) {
		t.Fatalf("socket after a suspension = %v, %v; want it as it was given", info, err)
	}

	for _, boot := range []struct {
		name string
		do   func()
	}{
		{"a restart", func() {
			setState(t, st, "m1", flaps.StateStarting)
			b.Restart("demo", "m1", flaps.StopOptions{})
		}},
		{"a crash", func() { fd.crash("mf-demo-m1", 1, false) }},
	} {
		// The file given is kept under another name, or the new one could take
		// its inode and pass for it.
		given, old := give(), filepath.Join(t.TempDir(), "given")
		if err := os.Link(sock, old); err != nil {
			t.Fatal(err)
		}
		boot.do()
		deadline := time.Now().Add(5 * time.Second)
		for {
			info, err := os.Stat(sock)
			if err == nil && !os.SameFile(info, given) && info.Mode().Perm() == 0o755 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("socket after %s = %v, %v; want a new 0755 one", boot.name, info, err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		waitState(t, st, "m1", flaps.StateStarted)
		if code, body := socketDo(t, sock, http.MethodGet, "/v1/apps/demo/secrets"); code != http.StatusOK || body != "api" {
			t.Fatalf("the socket after %s = %d %q, want it served", boot.name, code, body)
		}
		if conn, err := net.Dial("unix", old); err == nil {
			_ = conn.Close()
			t.Fatalf("the socket from before %s still answers", boot.name)
		}
	}
}

// TestFlyAPIInAContainer: in a container, machines mount the named volume
// with a subpath — or, without the volume configured, get no /.fly at all.
func TestFlyAPIInAContainer(t *testing.T) {
	for _, withVolume := range []bool{false, true} {
		fd := newFakeDaemon(t)
		fd.images["app:1"] = true
		fd.images["mudflaps:local"] = true
		cl := fd.client()
		selfID, _ := cl.CreateContainer(t.Context(), "mudflaps-self", "", ContainerSpec{Image: "mudflaps:local"})
		_ = cl.StartContainer(t.Context(), selfID)
		cfg := testConfig(fd)
		cfg.Self = "mudflaps-self"
		if withVolume {
			cfg.DataVolume = "mudflaps-data"
		}
		st := store.New()
		if _, err := st.CreateApp(flaps.App{Name: "demo"}); err != nil {
			t.Fatal(err)
		}
		b, err := Open(t.Context(), cfg, st, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		newMachine(t, st, "m1", `{"image": "app:1"}`, flaps.StateCreating)
		b.Create("demo", "m1")
		waitState(t, st, "m1", flaps.StateStarted)
		mounts := fd.container("mf-demo-m1").Spec.HostConfig.Mounts
		_ = b.Close()
		if !withVolume {
			if len(mounts) != 0 {
				t.Fatalf("without a volume: mounts %+v, want none", mounts)
			}
			continue
		}
		want := Mount{Type: "volume", Source: "mudflaps-data", Target: "/.fly", VolumeOptions: &VolumeOptions{Subpath: "test/flyapi/demo-m1"}}
		if len(mounts) != 1 || mounts[0].Type != want.Type || mounts[0].Source != want.Source ||
			mounts[0].Target != want.Target || mounts[0].VolumeOptions == nil || *mounts[0].VolumeOptions != *want.VolumeOptions {
			t.Fatalf("mounts = %+v, want %+v", mounts, want)
		}
	}
}
