package docker

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// socketGet sends a GET over a Unix socket, the way a machine calls
// /.fly/api ("http://flaps/...").
func socketGet(t *testing.T, sock, path string) (int, string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}}
	resp, err := client.Get("http://flaps" + path)
	if err != nil {
		t.Fatalf("GET %s over %s: %v", path, sock, err)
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
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o666 {
		t.Fatalf("socket = %v, %v; want a 0666 socket", info, err)
	}
	if dir, _ := os.Stat(filepath.Dir(sock)); dir.Mode().Perm() != 0o755 {
		t.Fatalf("socket directory mode = %v, want 0755", dir.Mode().Perm())
	}
	mounts := fd.container("mf-demo-m1").Spec.HostConfig.Mounts
	if len(mounts) != 1 || mounts[0] != (Mount{Type: "bind", Source: filepath.Dir(sock), Target: "/.fly"}) {
		t.Fatalf("mounts = %+v, want the machine's directory bound at /.fly", mounts)
	}

	// Before the server hands over its handler, the socket says so.
	if code, _ := socketGet(t, sock, "/v1/apps/demo/machines"); code != http.StatusServiceUnavailable {
		t.Fatalf("no handler yet = %d, want 503", code)
	}
	b.SetAPIHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "api:"+r.URL.Path)
	}))
	for _, ok := range []string{"/v1/apps/demo", "/v1/apps/demo/machines", "/v1/apps/demo/machines/m1/suspend"} {
		if code, body := socketGet(t, sock, ok); code != 200 || body != "api:"+ok {
			t.Fatalf("GET %s = %d %q, want it served", ok, code, body)
		}
	}
	for _, denied := range []string{"/v1/apps/other/machines", "/v1/apps", "/v1/apps/demo-twin/machines", "/v1/orgs/personal/machines", "/_mudflaps/apps/demo/delays"} {
		if code, _ := socketGet(t, sock, denied); code != http.StatusForbidden {
			t.Fatalf("GET %s = %d, want 403", denied, code)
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
