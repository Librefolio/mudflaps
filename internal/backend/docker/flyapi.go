package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// flyAPIMountPoint is where a machine finds its /.fly directory; the socket
// is /.fly/api inside it, as on Fly.
const flyAPIMountPoint = "/.fly"

// subpathAPIVersion is the first Engine API version with volume subpaths.
const subpathAPIVersion = "1.45"

// flyAPI serves each machine its own /.fly/api: a Unix socket in a directory
// of its own under root, mounted into the machine's container. Through it the
// machine reaches the few routes of the Machines API in socketRoutes.
type flyAPI struct {
	root    string // one directory per machine below it
	volume  string // the named volume holding the data dir, when mudflaps runs in a container
	subpath string // root's path inside that volume
	log     func(msg string, args ...any)

	mu      sync.Mutex
	handler http.Handler
	sockets map[string]*apiSocket // by app/machine
}

type apiSocket struct {
	srv *http.Server
	dir string
}

// setupFlyAPI decides how machines get /.fly/api, or that they do not. The
// sockets live in <data root>/flyapi/<app>-<id>/api, mounted into machines:
//
//   - mudflaps on the host: a bind mount of the machine's directory;
//   - mudflaps in a container: the named volume cfg.DataVolume, which must be
//     mounted at cfg.DataDir in mudflaps' own container, mounted into each
//     machine with a subpath (Engine API 1.45+). Without it, /.fly/api is off.
func (b *Backend) setupFlyAPI() error {
	volume := ""
	if b.self != "" {
		if b.cfg.DataDir == "" || b.cfg.DataVolume == "" {
			b.log.Warn("/.fly/api is off: mudflaps runs in a container; set MUDFLAPS_DATA_VOLUME to the named volume mounted at MUDFLAPS_DATA_DIR")
			return nil
		}
		if compareVersions(b.client.APIVersion(), subpathAPIVersion) < 0 {
			b.log.Warn("/.fly/api is off: volume subpaths need Engine API " + subpathAPIVersion + ", negotiated " + b.client.APIVersion())
			return nil
		}
		volume = b.cfg.DataVolume
	}
	root := filepath.Join(b.dataRoot, "flyapi")
	// 0755 down the path: a machine's root may give the socket to another user.
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("/.fly/api: %w", err)
	}
	_ = os.Chmod(root, 0o755)
	b.api = &flyAPI{root: root, volume: volume, subpath: b.cfg.Namespace + "/flyapi",
		log: b.log.Debug, sockets: map[string]*apiSocket{}}
	return nil
}

// SetAPIHandler is how the server hands the backend its Machines API handler,
// which every /.fly/api socket serves (restricted to socketRoutes).
func (b *Backend) SetAPIHandler(h http.Handler) {
	if b.api == nil {
		return
	}
	b.api.mu.Lock()
	b.api.handler = h
	b.api.mu.Unlock()
}

// machineDir is the directory holding one machine's socket, relative to root.
func machineDir(app, machineID string) string { return app + "-" + machineID }

// mount returns how a machine's container mounts its /.fly directory.
func (a *flyAPI) mount(app, machineID string) Mount {
	if a.volume != "" {
		return Mount{Type: "volume", Source: a.volume, Target: flyAPIMountPoint,
			VolumeOptions: &VolumeOptions{Subpath: a.subpath + "/" + machineDir(app, machineID)}}
	}
	return Mount{Type: "bind", Source: filepath.Join(a.root, machineDir(app, machineID)), Target: flyAPIMountPoint}
}

// open serves a machine's socket for the container about to boot. As on Fly
// after a restart, the socket is new at every boot, with mode 0755: connecting
// takes write permission, so only the machine's root can, until it gives the
// socket to another user. One served since an earlier boot is replaced, and not just set
// back, since its owner may no longer be mudflaps' own user.
func (a *flyAPI) open(app, machineID string) error {
	key := app + "/" + machineID
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.sockets[key]; ok {
		_ = s.srv.Close()
		delete(a.sockets, key)
	}
	dir := filepath.Join(a.root, machineDir(app, machineID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o755)
	path := filepath.Join(dir, "api")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("/.fly/api: %w", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("/.fly/api: %w", err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		_ = ln.Close()
		return err
	}
	srv := &http.Server{Handler: a.scoped(app, machineID), ReadHeaderTimeout: 30 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.log("/.fly/api socket stopped", "app", app, "machine", machineID, "err", err)
		}
	}()
	a.sockets[key] = &apiSocket{srv: srv, dir: dir}
	return nil
}

// close stops serving a machine's socket and removes its directory.
func (a *flyAPI) close(app, machineID string) {
	key := app + "/" + machineID
	a.mu.Lock()
	s, ok := a.sockets[key]
	delete(a.sockets, key)
	a.mu.Unlock()
	if ok {
		_ = s.srv.Close()
		_ = os.RemoveAll(s.dir)
	}
}

// closeApp closes the sockets of every machine of an app.
func (a *flyAPI) closeApp(app string) {
	a.mu.Lock()
	var ids []string
	for key := range a.sockets {
		if owner, id, ok := strings.Cut(key, "/"); ok && owner == app {
			ids = append(ids, id)
		}
	}
	a.mu.Unlock()
	for _, id := range ids {
		a.close(app, id)
	}
}

// closeAll closes every socket and removes their directory.
func (a *flyAPI) closeAll() {
	a.mu.Lock()
	sockets := a.sockets
	a.sockets = map[string]*apiSocket{}
	a.mu.Unlock()
	for _, s := range sockets {
		_ = s.srv.Close()
	}
	_ = os.RemoveAll(a.root)
}

// socketRoutes are the requests a machine may send over its socket, about itself
// and its own app: those Fly answered there without a token (measured
// 2026-12-22). Everything else is refused, also the two reads of secrets that
// Fly allows besides (measured 2026-12-23): a single one, and their values.
var socketRoutes = []string{
	"POST /v1/apps/{app}/machines/{id}/suspend",
	"POST /v1/apps/{app}/machines/{id}/stop",
	"GET /v1/apps/{app}/machines/{id}/metadata",
	"POST /v1/apps/{app}/machines/{id}/metadata/{key}",
	"GET /v1/apps/{app}/secrets",
}

// scoped serves socketRoutes of the Machines API to one machine, and refuses
// any other request as Fly does, before looking at it: with a 403.
func (a *flyAPI) scoped(app, machineID string) http.Handler {
	refuse := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(flaps.ErrorResponse{Error: "unauthorized"})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", refuse)
	for _, route := range socketRoutes {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id") // "" on the app's own routes
			if r.PathValue("app") != app || (id != "" && id != machineID) || r.URL.Query().Has("show_secrets") {
				refuse(w, r)
				return
			}
			a.mu.Lock()
			h := a.handler
			a.mu.Unlock()
			if h == nil {
				http.Error(w, "the Machines API is not wired to /.fly/api", http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	return mux
}

// ensureFlyAPI opens a new socket for the machine before its container is built,
// and returns the mount for it (nil when /.fly/api is off).
func (b *Backend) ensureFlyAPI(_ context.Context, app, machineID string) (*Mount, error) {
	if b.api == nil {
		return nil, nil
	}
	if err := b.api.open(app, machineID); err != nil {
		return nil, err
	}
	m := b.api.mount(app, machineID)
	return &m, nil
}
