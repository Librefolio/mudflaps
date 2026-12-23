// Package server wires the store, lease manager, and machine backend behind an
// net/http router that speaks the flaps wire protocol over the /v1 path space.
// It uses Go 1.22+ method+pattern routing so it needs no third-party router.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/backend/docker"
	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/id"
	"github.com/intentius/mudflaps/internal/lease"
	"github.com/intentius/mudflaps/internal/machine"
	"github.com/intentius/mudflaps/internal/proxy"
	"github.com/intentius/mudflaps/internal/store"
)

// LeaseNonceHeader carries the lease nonce on mutating requests, matching Fly.
const LeaseNonceHeader = "fly-machine-lease-nonce"

// waitPollInterval is how often a /wait handler re-checks machine state.
const waitPollInterval = 20 * time.Millisecond

// implementedPaths and unimplementedPaths back the health/coverage endpoint.
var implementedPaths = []string{
	"GET /v1/apps",
	"POST /v1/apps",
	"GET /v1/apps/{app}",
	"DELETE /v1/apps/{app}",
	"POST /v1/apps/{app}/machines",
	"GET /v1/apps/{app}/machines",
	"GET /v1/apps/{app}/machines/{id}",
	"POST /v1/apps/{app}/machines/{id}",
	"DELETE /v1/apps/{app}/machines/{id}",
	"POST /v1/apps/{app}/machines/{id}/start",
	"POST /v1/apps/{app}/machines/{id}/stop",
	"POST /v1/apps/{app}/machines/{id}/restart",
	"POST /v1/apps/{app}/machines/{id}/suspend",
	"POST /v1/apps/{app}/machines/{id}/cordon",
	"POST /v1/apps/{app}/machines/{id}/uncordon",
	"GET /v1/apps/{app}/machines/{id}/wait",
	"GET /v1/apps/{app}/machines/{id}/versions",
	"GET /v1/apps/{app}/machines/{id}/events",
	"GET /v1/apps/{app}/machines/{id}/metadata",
	"POST /v1/apps/{app}/machines/{id}/metadata/{key}",
	"DELETE /v1/apps/{app}/machines/{id}/metadata/{key}",
	"GET /v1/apps/{app}/machines/{id}/lease",
	"POST /v1/apps/{app}/machines/{id}/lease",
	"DELETE /v1/apps/{app}/machines/{id}/lease",
	"GET /v1/apps/{app}/volumes",
	"POST /v1/apps/{app}/volumes",
	"GET /v1/apps/{app}/volumes/{vol}",
	"PUT /v1/apps/{app}/volumes/{vol}",
	"PUT /v1/apps/{app}/volumes/{vol}/extend",
	"GET /v1/apps/{app}/volumes/{vol}/snapshots",
	"POST /v1/apps/{app}/volumes/{vol}/snapshots",
	"DELETE /v1/apps/{app}/volumes/{vol}",
	"GET /v1/apps/{app}/secrets",
	"POST /v1/apps/{app}/secrets",
	"GET /v1/apps/{app}/secrets/{name}",
	"POST /v1/apps/{app}/secrets/{name}",
	"DELETE /v1/apps/{app}/secrets/{name}",
	"GET /v1/apps/{app}/ip_assignments",
	"POST /v1/apps/{app}/ip_assignments",
	"DELETE /v1/apps/{app}/ip_assignments/{ip}",
	"GET /v1/apps/{app}/certificates",
	"POST /v1/apps/{app}/certificates/acme",
	"GET /v1/apps/{app}/certificates/{hostname}",
	"DELETE /v1/apps/{app}/certificates/{hostname}",
	"POST /v1/apps/{app}/machines/{id}/signal",
	"POST /v1/apps/{app}/machines/{id}/exec",
	"GET /v1/apps/{app}/machines/{id}/ps",
	"GET /v1/platform/regions",
	"GET /v1/orgs/{org_slug}/machines",
	"GET /v1/orgs/{org_slug}/volumes",
}

// controlPaths are mudflaps' own routes under /_mudflaps/: not part of the
// Machines API, they inject conditions a client must handle.
var controlPaths = []string{
	"GET /_mudflaps/health",
	"PUT /_mudflaps/apps/{app}/machines/{id}/host_status",
	"DELETE /_mudflaps/apps/{app}/machines/{id}/host_status",
	"PUT /_mudflaps/apps/{app}/volumes/{vol}/host_status",
	"DELETE /_mudflaps/apps/{app}/volumes/{vol}/host_status",
	"GET /_mudflaps/apps/{app}/delays",
	"PUT /_mudflaps/apps/{app}/delays",
	"DELETE /_mudflaps/apps/{app}/delays",
}

// unimplementedPaths is empty: every documented Machines endpoint mudflaps
// targets is now implemented. Retained so the health endpoint can keep reporting
// a (now empty) roadmap and a future endpoint can be staged here again.
var unimplementedPaths = []string{}

// Options configures a Server.
type Options struct {
	Version  string
	Clock    clock.Clock
	Logger   *slog.Logger
	Delays   machine.Delays
	LeaseTTL time.Duration
	// UpdatePromoteDelay makes a machine update asynchronous, as on Fly: for
	// this long the machine keeps its version and config and reads replacing,
	// then the new version takes over and is replaced as usual. Zero (the
	// default) swaps the version within the update request.
	UpdatePromoteDelay time.Duration
	// Backend names what realizes machines, volumes and apps (see
	// BackendNames); empty selects backend.Memory. Delays only applies to the
	// memory backend, Docker only to the docker backend.
	Backend string
	Docker  docker.Config
	// VolumeDestroyDelay keeps a deleted volume readable, as Fly does: a GET
	// reads waiting_for_detach (the list scheduling_destroy) for this long,
	// then pending_destroy, until it is forgotten a day after the delete, and
	// a second delete answers it again. Zero (the default) forgets it at once.
	VolumeDestroyDelay time.Duration
	// Proxy turns on mudflaps' Fly Proxy when Proxy.Addr is set; it needs a
	// backend that runs machines (docker).
	Proxy proxy.Config
	// SnapshotDelay shows a volume snapshot as Fly's list does while it is
	// taken: waiting, then running, and created only this long after the
	// request (see snapshotPhases). Zero (the default) lists it created at
	// once. The data are taken at once either way.
	SnapshotDelay time.Duration
	// CertificateIssueDelay, when set, issues every ACME certificate that long
	// after it was requested (zero: at once), as if its DNS had validated.
	// Unset, certificates stay pending: nothing validates DNS here.
	CertificateIssueDelay *time.Duration
	// CreatedSettleDelay, when set, moves a machine created with skip_launch
	// from created to stopped that long after its creation (zero: at once),
	// as Fly does, and a start of a created machine is then refused with 412.
	// Unset, such a machine stays created and a start boots it.
	CreatedSettleDelay *time.Duration
	// SecretsVersionRate makes the secrets version, which all apps share, grow
	// by this many a second besides the one of each change, as on Fly (about 8
	// there). An update that asks for a version still to come then waits for
	// it, replacing. Zero (the default) moves it only with the changes, and
	// such an update is refused.
	SecretsVersionRate float64
	// SecretsWait holds a read of the secrets that asks for a min_version not
	// reached yet for up to this long before it gives up, as Fly does (29 s
	// there). Zero (the default) gives up at once.
	SecretsWait time.Duration
}

// Server holds the mudflaps state and serves the API.
type Server struct {
	version     string
	clk         clock.Clock
	log         *slog.Logger
	store       *store.Store
	leases      *lease.Manager
	backend     backend.Backend
	backendName string
	proxy       *proxy.Proxy
	leaseTTL    time.Duration
	// delays are the ones Options sets for every app (see delay).
	delays store.Delays
	mux    *http.ServeMux
}

// backendNames lists the backends Open accepts, the default first.
var backendNames = []string{backend.Memory, backend.Docker}

// dockerOpenTimeout bounds connecting to the Docker daemon at startup.
const dockerOpenTimeout = 15 * time.Second

// BackendNames returns the names Options.Backend accepts, the default first.
func BackendNames() []string { return slices.Clone(backendNames) }

// Open constructs a Server, filling in sensible defaults for any zero option.
// It fails if opts.Backend names no known backend.
func Open(opts Options) (*Server, error) {
	opts = withDefaults(opts)
	if opts.UpdatePromoteDelay < 0 {
		return nil, fmt.Errorf("negative update promote delay %s", opts.UpdatePromoteDelay)
	}
	if d := opts.CertificateIssueDelay; d != nil && *d < 0 {
		return nil, fmt.Errorf("negative certificate issue delay %s", *d)
	}
	if d := opts.CreatedSettleDelay; d != nil && *d < 0 {
		return nil, fmt.Errorf("negative created settle delay %s", *d)
	}
	st := store.New()
	if opts.SnapshotDelay < 0 {
		return nil, fmt.Errorf("negative snapshot delay %s", opts.SnapshotDelay)
	}
	if r := opts.SecretsVersionRate; !(r >= 0) || math.IsInf(r, 1) {
		return nil, fmt.Errorf("invalid secrets version rate %v", r)
	}
	if opts.SecretsVersionRate > 0 {
		st.MoveSecretsVersion(opts.Clock, opts.SecretsVersionRate)
	}
	if opts.SecretsWait < 0 {
		return nil, fmt.Errorf("negative secrets wait %s", opts.SecretsWait)
	}
	var be backend.Backend
	switch opts.Backend {
	case backend.Memory:
		be = machine.NewAdvancer(st, opts.Clock, opts.Delays, opts.Logger)
	case backend.Docker:
		ctx, cancel := context.WithTimeout(context.Background(), dockerOpenTimeout)
		defer cancel()
		d, err := docker.Open(ctx, opts.Docker, st, opts.Clock, opts.Logger)
		if err != nil {
			return nil, fmt.Errorf("docker backend: %w", err)
		}
		be = d
	default:
		return nil, fmt.Errorf("unknown backend %q (available: %s)", opts.Backend, strings.Join(backendNames, ", "))
	}
	if opts.VolumeDestroyDelay < 0 {
		return nil, fmt.Errorf("negative volume destroy delay %s", opts.VolumeDestroyDelay)
	}
	s := newServer(opts, st, be)
	if api, ok := be.(backend.APIServer); ok {
		api.SetAPIHandler(s.Handler())
	}
	if opts.Proxy.Addr != "" {
		addr, ok := be.(backend.Addresser)
		if !ok {
			_ = s.Close()
			return nil, fmt.Errorf("the proxy needs a backend that runs machines (such as %s); %s has nothing to forward to", backend.Docker, opts.Backend)
		}
		s.proxy = proxy.New(opts.Proxy, st, addr, s, opts.Clock, opts.Logger)
	}
	return s, nil
}

// StartMachine starts a stopped (or created, or failed) machine, or resumes a
// suspended one, for the proxy's autostart: what POST .../start does, without
// the lease check, and without an event of the request: Fly's source of those
// its proxy makes is not known. A machine already started or on its way is left
// alone; one being stopped or destroyed cannot be started.
func (s *Server) StartMachine(app, id string) error {
	start := false
	_, err := s.store.UpdateMachine(app, id, func(m *flaps.Machine) error {
		if err := checkHost("machine", m.HostStatus); err != nil {
			return err
		}
		switch m.State {
		case flaps.StateStarted, flaps.StateCreating, flaps.StateStarting, flaps.StateRestarting,
			flaps.StateReplacing, flaps.StateUpdating:
			return nil
		case flaps.StateStopped, flaps.StateSuspended, flaps.StateCreated, flaps.StateFailed:
			m.State, start = flaps.StateStarting, true
			return nil
		default:
			return fmt.Errorf("machine %s is %s and cannot be started", m.ID, m.State)
		}
	})
	if err != nil || !start {
		return err
	}
	s.touch(app, id)
	s.backend.Start(app, id)
	return nil
}

// StopMachine stops a started machine, or suspends it, for the proxy's
// autostop: what POST .../stop or .../suspend does, without the lease check and
// the event of the request (see StartMachine). A machine that is not started is
// left alone.
func (s *Server) StopMachine(app, id string, suspend bool) error {
	transient := flaps.StateStopping
	if suspend {
		transient = flaps.StateSuspending
	}
	stop := false
	_, err := s.store.UpdateMachine(app, id, func(m *flaps.Machine) error {
		if m.State != flaps.StateStarted {
			return nil
		}
		if err := checkHost("machine", m.HostStatus); err != nil {
			return err
		}
		m.State, stop = transient, true
		return nil
	})
	if err != nil || !stop {
		return err
	}
	s.touch(app, id)
	if suspend {
		s.backend.Suspend(app, id)
	} else {
		s.backend.Stop(app, id, flaps.StopOptions{})
	}
	return nil
}

// Proxy returns mudflaps' Fly Proxy, or nil when it is off. The caller serves
// it (Proxy.Serve) on Options.Proxy.Addr.
func (s *Server) Proxy() *proxy.Proxy { return s.proxy }

// New is Open for options known to be valid, such as in tests: it panics if
// Open fails.
func New(opts Options) *Server {
	s, err := Open(opts)
	if err != nil {
		panic(err)
	}
	return s
}

// newServer assembles a Server around a store and the backend bound to it.
// opts must already carry its defaults (see withDefaults).
func newServer(opts Options, st *store.Store, be backend.Backend) *Server {
	s := &Server{
		version:     opts.Version,
		clk:         opts.Clock,
		log:         opts.Logger,
		store:       st,
		leases:      lease.New(opts.Clock),
		backend:     be,
		backendName: opts.Backend,
		leaseTTL:    opts.LeaseTTL,
		delays:      optionDelays(opts),
	}
	s.routes()
	return s
}

// withDefaults fills in a default for every zero option.
func withDefaults(opts Options) Options {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if (opts.Delays == machine.Delays{}) {
		opts.Delays = machine.DefaultDelays()
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = lease.DefaultTTL
	}
	if opts.Backend == "" {
		opts.Backend = backend.Memory
	}
	return opts
}

// Close releases the backend: it stops its background work and waits for
// operations in flight. What the backend created (containers, networks,
// volumes) stays.
func (s *Server) Close() error {
	if c, ok := s.backend.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// Handler returns the HTTP handler for the server.
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/apps", s.listApps)
	mux.HandleFunc("POST /v1/apps", s.createApp)
	mux.HandleFunc("GET /v1/apps/{app}", s.getApp)
	mux.HandleFunc("DELETE /v1/apps/{app}", s.deleteApp)

	mux.HandleFunc("POST /v1/apps/{app}/machines", s.createMachine)
	mux.HandleFunc("GET /v1/apps/{app}/machines", s.listMachines)
	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}", s.getMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}", s.updateMachine)
	mux.HandleFunc("DELETE /v1/apps/{app}/machines/{id}", s.deleteMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/start", s.startMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/stop", s.stopMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/restart", s.restartMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/suspend", s.suspendMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/cordon", s.cordonMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/uncordon", s.uncordonMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/signal", s.signalMachine)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/exec", s.execMachine)
	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}/ps", s.psMachine)
	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}/wait", s.waitMachine)
	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}/versions", s.machineVersions)
	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}/events", s.machineEvents)

	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}/metadata", s.getMetadata)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/metadata/{key}", s.setMetadata)
	mux.HandleFunc("DELETE /v1/apps/{app}/machines/{id}/metadata/{key}", s.deleteMetadata)

	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}/lease", s.getLease)
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/lease", s.acquireLease)
	mux.HandleFunc("DELETE /v1/apps/{app}/machines/{id}/lease", s.releaseLease)

	mux.HandleFunc("GET /v1/apps/{app}/volumes", s.listVolumes)
	mux.HandleFunc("POST /v1/apps/{app}/volumes", s.createVolume)
	mux.HandleFunc("GET /v1/apps/{app}/volumes/{vol}", s.getVolume)
	mux.HandleFunc("PUT /v1/apps/{app}/volumes/{vol}", s.updateVolume)
	mux.HandleFunc("PUT /v1/apps/{app}/volumes/{vol}/extend", s.extendVolume)
	mux.HandleFunc("GET /v1/apps/{app}/volumes/{vol}/snapshots", s.listVolumeSnapshots)
	mux.HandleFunc("POST /v1/apps/{app}/volumes/{vol}/snapshots", s.createVolumeSnapshot)
	mux.HandleFunc("DELETE /v1/apps/{app}/volumes/{vol}", s.deleteVolume)

	mux.HandleFunc("GET /v1/apps/{app}/secrets", s.listSecrets)
	mux.HandleFunc("POST /v1/apps/{app}/secrets", s.updateSecrets)
	mux.HandleFunc("GET /v1/apps/{app}/secrets/{name}", s.getSecret)
	mux.HandleFunc("POST /v1/apps/{app}/secrets/{name}", s.setSecret)
	mux.HandleFunc("DELETE /v1/apps/{app}/secrets/{name}", s.deleteSecret)

	mux.HandleFunc("GET /v1/apps/{app}/ip_assignments", s.listIPs)
	mux.HandleFunc("POST /v1/apps/{app}/ip_assignments", s.assignIP)
	mux.HandleFunc("DELETE /v1/apps/{app}/ip_assignments/{ip}", s.deleteIP)

	mux.HandleFunc("GET /v1/apps/{app}/certificates", s.listCertificates)
	mux.HandleFunc("POST /v1/apps/{app}/certificates/acme", s.createAcmeCertificate)
	// Real flaps has no POST on the bare collection and answers it with its
	// router's 404 (not a 405), so a client posting there fails here too.
	mux.HandleFunc("POST /v1/apps/{app}/certificates", http.NotFound)
	mux.HandleFunc("GET /v1/apps/{app}/certificates/{hostname}", s.getCertificate)
	mux.HandleFunc("DELETE /v1/apps/{app}/certificates/{hostname}", s.deleteCertificate)

	mux.HandleFunc("GET /v1/orgs/{org_slug}/machines", s.orgMachines)
	mux.HandleFunc("GET /v1/orgs/{org_slug}/volumes", s.orgVolumes)

	mux.HandleFunc("GET /v1/platform/regions", s.platformRegions)

	mux.HandleFunc("GET /_mudflaps/health", s.health)
	mux.HandleFunc("PUT /_mudflaps/apps/{app}/machines/{id}/host_status", s.injectMachineHostStatus)
	mux.HandleFunc("DELETE /_mudflaps/apps/{app}/machines/{id}/host_status", s.withdrawMachineHostStatus)
	mux.HandleFunc("PUT /_mudflaps/apps/{app}/volumes/{vol}/host_status", s.injectVolumeHostStatus)
	mux.HandleFunc("DELETE /_mudflaps/apps/{app}/volumes/{vol}/host_status", s.withdrawVolumeHostStatus)
	mux.HandleFunc("GET /_mudflaps/apps/{app}/delays", s.appDelays)
	mux.HandleFunc("PUT /_mudflaps/apps/{app}/delays", s.injectDelays)
	mux.HandleFunc("DELETE /_mudflaps/apps/{app}/delays", s.withdrawDelays)

	// Endpoints on the roadmap answer honestly with 501 so a client can tell
	// "not built yet" from "wrong URL".
	for _, p := range unimplementedPaths {
		mux.HandleFunc(p, s.notImplemented)
	}

	s.mux = mux
}

// ---- apps ----

// listApps handles GET /v1/apps?org_slug=: the org's apps, sorted by name, in
// one response unless ?limit= asks for pages (next_cursor in the body).
func (s *Server) listApps(w http.ResponseWriter, r *http.Request) {
	org := r.URL.Query().Get("org_slug")
	if org == "" {
		s.writeError(w, http.StatusBadRequest, "org_slug is required")
		return
	}
	p, err := parsePage(r, 0, 0, false, false)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid limit or cursor")
		return
	}
	apps := []flaps.App{}
	for _, app := range s.store.ListApps() {
		if app.Organization.Slug == org {
			apps = append(apps, app)
		}
	}
	page, next := paginate(apps, func(a flaps.App) string { return a.Name }, p)
	writeJSON(w, http.StatusOK, flaps.ListAppsResponse{Apps: page, NextCursor: next, TotalApps: len(apps)})
}

// createApp handles POST /v1/apps. The name comes from `name` (or the older
// `app_name`); an idempotency_key makes a retry return the app the first
// request created, even without a name.
func (s *Server) createApp(w http.ResponseWriter, r *http.Request) {
	var req flaps.CreateAppRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	name := req.Name
	if name == "" {
		name = req.AppName
	} else if req.AppName != "" && req.AppName != name {
		s.writeError(w, http.StatusBadRequest, "name and app_name differ")
		return
	}
	if req.OrgSlug == "" {
		s.writeError(w, http.StatusBadRequest, "authorization: request doesn't contain org_slug")
		return
	}
	if name == "" {
		// Only a retry may leave the name out: it gets the app its key created.
		app, err := s.store.AppByIdempotencyKey(req.IdempotencyKey)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		writeJSON(w, http.StatusCreated, app)
		return
	}
	network := req.Network
	if network == "" {
		network = "default"
	}
	app, created, err := s.store.CreateAppIdempotent(flaps.App{
		Name:         name,
		Organization: flaps.AppOrganizationInfo{Slug: req.OrgSlug},
		Network:      network,
	}, req.IdempotencyKey)
	switch {
	case errors.Is(err, store.ErrIdempotencyMismatch):
		s.writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	case errors.Is(err, store.ErrAppExists):
		// App names are global on Fly: a taken name is a validation failure
		// classified as name_taken, with the message older clients match on.
		s.writeErrorStatus(w, http.StatusUnprocessableEntity, flaps.ErrorStatusNameTaken, flaps.NameTakenMessage)
		return
	case err != nil:
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	case !created:
		// A retry of a create that already happened: the same app again.
		writeJSON(w, http.StatusCreated, app)
		return
	}
	if err := s.backend.CreateApp(r.Context(), app); err != nil {
		_ = s.store.DeleteApp(app.Name)
		s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, app)
}

func (s *Server) getApp(w http.ResponseWriter, r *http.Request) {
	app, err := s.store.GetApp(r.PathValue("app"))
	if errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	writeJSON(w, http.StatusOK, app)
}

func (s *Server) deleteApp(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if _, err := s.store.GetApp(app); errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	// The backend releases what it holds for the app before the records go,
	// so a failure leaves the app in place rather than orphaning resources.
	if err := s.backend.DestroyApp(r.Context(), app); err != nil {
		s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
		return
	}
	// Clear any leases held on this app's machines so they don't leak in the
	// lease manager after the machines are dropped.
	if machines, err := s.store.ListMachines(app); err == nil {
		for _, m := range machines {
			s.leases.Clear(leaseKey(app, m.ID))
		}
	}
	err := s.store.DeleteApp(app)
	if errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// ---- machines ----

func (s *Server) createMachine(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if _, err := s.store.GetApp(app); errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	var req flaps.CreateMachineRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Config == nil || req.Config.Image == "" {
		s.writeError(w, http.StatusBadRequest, "config.image required")
		return
	}
	// What Fly does with a create that asks for secrets still to come has not
	// been measured: it is refused.
	if _, refusal := s.secretsDue(app, req.MinSecretsVersion); s.handleFailedPrecondition(w, refusal) {
		return
	}
	if msg := deprecatedRegion(req.Region); msg != "" {
		s.writeError(w, http.StatusBadRequest, msg)
		return
	}
	now := s.clk.Now().UTC().Format(time.RFC3339Nano)
	instance := id.Instance()
	// A skip_launch machine is created but not booted, so it rests directly in
	// `created` rather than the transient `creating` state.
	initialState := flaps.StateCreating
	if req.SkipLaunch {
		initialState = flaps.StateCreated
	}
	m := flaps.Machine{
		ID:         id.Machine(),
		Name:       req.Name,
		State:      initialState,
		Region:     defaultString(req.Region, "local"),
		InstanceID: instance,
		Config:     req.Config,
		CreatedAt:  now,
		UpdatedAt:  now,
		Versions:   []flaps.MachineVersion{{InstanceID: instance, State: initialState}},
		HostStatus: flaps.HostStatusOK,

		MinSecretsVersion: req.MinSecretsVersion,
		SkipSecrets:       req.SkipSecrets,
	}
	asked := s.clk.Now()
	m.AddEvent(flaps.NewEvent(asked, flaps.EventLaunch, flaps.EventStatusPending, nil))
	m.AddEvent(flaps.PromoteEvent(asked, flaps.EventStatusPending, ""))
	m.AddEvent(flaps.RequestEvent(asked, flaps.EventLaunch, string(flaps.StateCreated), nil))
	if m.Name == "" {
		m.Name = "machine-" + m.ID
	}
	if d, ok := s.delay(app, store.CreatedSettleDelay); ok && req.SkipLaunch {
		m.SettleDelay = &d
	}
	created, err := s.store.CreateMachine(app, m)
	if s.handleVolumeHeld(w, err) {
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// lease_ttl takes a lease on the new machine; only this response carries
	// its nonce.
	if req.LeaseTTL > 0 {
		l, err := s.leases.Acquire(leaseKey(app, created.ID), "mudflaps", "", time.Duration(req.LeaseTTL)*time.Second)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		created.LeaseNonce = l.Nonce
	}
	if !req.SkipLaunch {
		s.backend.Create(app, created.ID)
	} else if d := m.SettleDelay; d != nil {
		s.clk.AfterFunc(*d, func() { s.settleCreated(app, created.ID) })
	}
	writeJSON(w, http.StatusOK, created)
}

// listMachines answers the app's machines sorted by ID, all at once unless
// ?limit= (1–1000) asks for pages; the next page's cursor is then in the
// fly-next-cursor header.
func (s *Server) listMachines(w http.ResponseWriter, r *http.Request) {
	p, err := parsePage(r, 0, 1000, false, true)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid limit or cursor: limit must be between 1 and 1000, and a cursor requires it")
		return
	}
	machines, err := s.store.ListMachines(r.PathValue("app"))
	if errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	page, next := paginate(machines, func(m flaps.Machine) string { return m.ID }, p)
	if next != "" {
		w.Header().Set(NextCursorHeader, next)
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) getMachine(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.GetMachine(r.PathValue("app"), r.PathValue("id"))
	if s.handleLookupError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// machineVersions exposes a machine's instance-ID history (an update mints a new
// version and marks the prior one replaced).
func (s *Server) machineVersions(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.GetMachine(r.PathValue("app"), r.PathValue("id"))
	if s.handleLookupError(w, err) {
		return
	}
	versions := m.Versions
	if versions == nil {
		versions = []flaps.MachineVersion{}
	}
	writeJSON(w, http.StatusOK, versions)
}

// defaultEventsLimit is how many events machineEvents lists without a limit.
const defaultEventsLimit = 20

// machineEvents lists a machine's events, newest first: as on Fly, only those
// of its current version, so an update starts the list anew. ?limit= asks for
// up to flaps.MaxMachineEvents of them; as on Fly, more is refused and 0 is no
// limit at all.
func (s *Server) machineEvents(w http.ResponseWriter, r *http.Request) {
	limit := defaultEventsLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			s.writeError(w, http.StatusBadRequest, "invalid limit: it must be a number")
			return
		case n < 0 || n > flaps.MaxMachineEvents:
			s.writeError(w, http.StatusBadRequest, fmt.Sprintf(
				"invalid_argument: invalid ListMachineEventsRequest.Limit: value must be inside range (0, %d]", flaps.MaxMachineEvents))
			return
		case n > 0:
			limit = n
		}
	}
	m, err := s.store.GetMachine(r.PathValue("app"), r.PathValue("id"))
	if s.handleLookupError(w, err) {
		return
	}
	events := m.VersionEvents()
	writeJSON(w, http.StatusOK, events[:min(len(events), limit)])
}

// errVersionMismatch rejects an update whose current_version is no longer the
// machine's version.
var errVersionMismatch = errors.New("current_version does not match the machine's version")

// updateMachine applies a new config and churns the instance_id (version
// churn). A current_version that is no longer the machine's rejects it with
// 409, changing nothing. With skip_launch the new version is not booted: a
// machine that never booted stays created, with nothing to replace, and any
// other is replaced and rests in stopped. Without it, as on Fly, the new
// version boots only if the machine was running: one that is created,
// stopped or suspended is replaced and rests in stopped.
func (s *Server) updateMachine(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	if s.rejectIfLeased(w, r, app, mID) {
		return
	}
	if s.rejectIfTerminal(w, app, mID) {
		return
	}
	var req flaps.CreateMachineRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	secretsIn, noSecrets := s.secretsDue(app, req.MinSecretsVersion)
	if secretsIn == 0 && s.handleFailedPrecondition(w, noSecrets) {
		return
	}
	// By default version churn is synchronous, matching flaps: minting the new
	// version and marking the previous one replaced is part of the update
	// response, and only the replacement (replacing -> started, or stopped) is
	// deferred to the backend, so a client can immediately GET
	// .../wait?instance_id=<new>&state=started. With an UpdatePromoteDelay the
	// update is asynchronous, as on Fly: the response carries the new version,
	// created, while the machine keeps the old one, replacing, until
	// promoteUpdate swaps them. So is, whatever the delay, one that asks for a
	// secrets version still to come: it is promoted when that one is due, as
	// it stood at the request.
	newInstance := id.Instance()
	asked := s.clk.Now()
	now := asked.UTC().Format(time.RFC3339Nano)
	promoteDelay, _ := s.delay(app, store.UpdatePromoteDelay)
	promoteDelay = max(promoteDelay, secretsIn)
	launch, deferred := false, false
	updated, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		if err := checkHost("machine", m.HostStatus); err != nil {
			return err
		}
		// While an update waits to be promoted its version is the machine's
		// latest, though reads still show the old one: as on Fly, a second
		// update that names that one is refused.
		latest := m.InstanceID
		if m.Pending != nil {
			latest = m.Pending.InstanceID
		}
		if req.CurrentVersion != "" && req.CurrentVersion != latest {
			return errVersionMismatch
		}
		from := m.State
		if m.Pending != nil {
			from = m.Pending.From
		}
		state := flaps.StateReplacing
		if req.SkipLaunch && from == flaps.StateCreated {
			if noSecrets != nil { // nothing is replaced, so nothing waits
				return noSecrets
			}
			state = flaps.StateCreated
		}
		launch = !req.SkipLaunch && !restsAfterUpdate[from]
		m.AddEvent(flaps.UpdateRequestEvent(asked, newInstance))
		launched := m.LaunchEvents(asked, newInstance)
		if promoteDelay > 0 && state == flaps.StateReplacing {
			m.Pending = &flaps.PendingUpdate{InstanceID: newInstance, Request: req, From: from, Launch: launched}
			m.State = flaps.StateReplacing
			m.UpdatedAt = now
			deferred = true
			return nil
		}
		m.Pending = nil
		applyVersion(m, req, newInstance, state, asked, launched)
		return nil
	})
	if errors.Is(err, errVersionMismatch) {
		s.writeError(w, http.StatusConflict, err.Error())
		return
	}
	if s.handleFailedPrecondition(w, err) || s.handleHostDown(w, err) || s.handleVolumeHeld(w, err) || s.handleLookupError(w, err) {
		return
	}
	if deferred {
		s.clk.AfterFunc(promoteDelay, func() { s.promoteUpdate(app, mID, newInstance) })
		writeJSON(w, http.StatusOK, pendingVersion(updated))
		return
	}
	if updated.State == flaps.StateReplacing {
		s.backend.Update(app, mID, launch)
	}
	writeJSON(w, http.StatusOK, updated)
}

// applyVersion makes req the machine's version: its config, name and secrets
// settings, the new instance_id and state, with the previous version marked
// replaced. It starts with the events in launched, and its promotion, now.
// UpdatedAt is set in the same mutation, so the response reflects it (not a
// later touch that the returned snapshot would miss).
func applyVersion(m *flaps.Machine, req flaps.CreateMachineRequest, instance string, state flaps.MachineState, now time.Time, launched []flaps.MachineEvent) {
	previous := m.InstanceID
	if req.Config != nil {
		m.Config = req.Config
	}
	if req.Name != "" {
		m.Name = req.Name
	}
	m.MinSecretsVersion, m.SkipSecrets = req.MinSecretsVersion, req.SkipSecrets
	if n := len(m.Versions); n > 0 {
		m.Versions[n-1].State = flaps.StateReplaced
	}
	m.InstanceID = instance
	m.State = state
	m.Versions = append(m.Versions, flaps.MachineVersion{
		InstanceID: instance,
		State:      state,
	})
	for _, ev := range launched {
		m.AddEvent(ev)
	}
	m.AddEvent(flaps.PromoteEvent(now, string(flaps.StateCreated), previous))
	m.UpdatedAt = now.UTC().Format(time.RFC3339Nano)
}

// pendingVersion is what Fly answers to an update it has not promoted yet: the
// new version, created, with the events it starts with, while reads still show
// the old one.
func pendingVersion(m flaps.Machine) flaps.Machine {
	p := m.Pending
	m.InstanceID, m.State, m.Events = p.InstanceID, flaps.StateCreated, nil
	for _, ev := range p.Launch {
		m.AddEvent(ev)
	}
	if p.Request.Config != nil {
		m.Config = p.Request.Config
	}
	if p.Request.Name != "" {
		m.Name = p.Request.Name
	}
	return m
}

// errStalePromotion marks a promotion whose update is no longer pending: a
// later update replaced it, or the machine is being destroyed.
var errStalePromotion = errors.New("the update is no longer pending")

// promoteUpdate ends an update's promote delay: its version becomes the
// machine's, as a synchronous update would have made it, and the backend
// replaces the machine. A machine that is gone, being destroyed, or whose
// update a later one replaced is left alone. If the new version cannot take
// over (another machine has taken a volume it mounts meanwhile), the machine
// keeps its version and goes back to the state it had.
func (s *Server) promoteUpdate(app, mID, instance string) {
	launch := false
	_, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		p := m.Pending
		if p == nil || p.InstanceID != instance || m.State == flaps.StateDestroying {
			return errStalePromotion
		}
		m.Pending = nil
		launch = !p.Request.SkipLaunch && !restsAfterUpdate[p.From]
		applyVersion(m, p.Request, p.InstanceID, flaps.StateReplacing, s.clk.Now(), p.Launch)
		return nil
	})
	if err == nil {
		s.backend.Update(app, mID, launch)
		return
	}
	s.log.Debug("update promotion skipped", "app", app, "machine", mID, "err", err)
	if errors.Is(err, errStalePromotion) {
		return
	}
	_, _ = s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		if m.Pending != nil && m.Pending.InstanceID == instance {
			m.State, m.Pending = m.Pending.From, nil
		}
		return nil
	})
}

// restsAfterUpdate are the states from which an update does not boot the new
// version even without skip_launch: on Fly it rests in stopped, and a start
// boots it. From any other state the new version boots.
var restsAfterUpdate = map[flaps.MachineState]bool{
	flaps.StateCreated:   true,
	flaps.StateStopped:   true,
	flaps.StateSuspended: true,
}

// destroyableWithoutForce are the states a machine can be destroyed from
// without ?force=true: the spec's "stopped, suspended, failed, pending or
// archived" (mudflaps has no pending or archived state).
var destroyableWithoutForce = map[flaps.MachineState]bool{
	flaps.StateStopped:   true,
	flaps.StateSuspended: true,
	flaps.StateFailed:    true,
}

// errAlreadyDestroying marks a destroy of a machine that is already being
// destroyed: the spec makes it succeed without doing anything.
var errAlreadyDestroying = errors.New("machine is already destroying")

// errNotStopped is the failed precondition of a destroy without force.
var errNotStopped = errors.New("failed_precondition: unable to destroy machine, not currently stopped, suspended, failed, pending or archived")

// deleteMachine destroys a machine. One that is not at rest (stopped,
// suspended, failed) needs ?force=true — or ?kill=true, the parameter fly-go
// sends — and is otherwise refused with 412, as on Fly. A machine already
// destroying is a no-op success. The body is {} rather than the spec's
// {"ok": true}: upstream's TestResponseShapesMatchFlaps pins it (see
// docs/fidelity.md).
func (s *Server) deleteMachine(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	if s.rejectIfLeased(w, r, app, mID) {
		return
	}
	force := queryBool(r, "force") || queryBool(r, "kill")
	_, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		if m.State == flaps.StateDestroying {
			return errAlreadyDestroying
		}
		if !force && !destroyableWithoutForce[m.State] {
			return errNotStopped
		}
		// Only a forced destroy goes ahead without the host.
		if !force {
			if err := checkHost("machine", m.HostStatus); err != nil {
				return err
			}
		}
		m.State = flaps.StateDestroying
		return nil
	})
	if errors.Is(err, errAlreadyDestroying) {
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	if errors.Is(err, errNotStopped) {
		s.writeError(w, http.StatusPreconditionFailed, err.Error())
		return
	}
	if s.handleHostDown(w, err) || s.handleLookupError(w, err) {
		return
	}
	s.leases.Clear(leaseKey(app, mID))
	s.touch(app, mID)
	s.backend.Destroy(app, mID)
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) startMachine(w http.ResponseWriter, r *http.Request) {
	// Start returns a MachineStartResponse (with the previous state), matching
	// fly-go/flaps.
	if prev, ok := s.transition(w, r, flaps.StateStarting, startRequested, startable, s.backend.Start); ok {
		writeJSON(w, http.StatusOK, flaps.MachineStartResponse{Status: "ok", PreviousState: string(prev)})
	}
}

// okResponse is what Fly answers to a stop, a restart or a suspension it takes.
type okResponse struct {
	OK bool `json:"ok"`
}

// stopMachine stops a machine as the optional body says, or else as
// config.stop_config does.
func (s *Server) stopMachine(w http.ResponseWriter, r *http.Request) {
	var in flaps.StopMachineInput
	if r.ContentLength != 0 && !decodeJSON(w, r, &in) {
		return
	}
	how, err := stopOptions(in.Signal, in.Timeout)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	stop := func(app, id string) { s.backend.Stop(app, id, how) }
	if _, ok := s.transition(w, r, flaps.StateStopping, stopRequested, stoppable, stop); ok {
		writeJSON(w, http.StatusOK, okResponse{true})
	}
}

// restartSignal is what a restart stops a machine with when it names no signal:
// on Fly SIGINT, whatever config.stop_config says.
const restartSignal = "SIGINT"

// restartMachine restarts a started or stopped machine; from any other state
// Fly refuses it with 412, and so does mudflaps. As on Fly the machine reads
// starting until it is started again, and the answer is {"ok": true}.
func (s *Server) restartMachine(w http.ResponseWriter, r *http.Request) {
	// force_stop is accepted and ignored: what it changes on Fly has not been
	// measured.
	q := r.URL.Query()
	how, err := stopOptions(defaultString(q.Get("signal"), restartSignal), q.Get("timeout"))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	restart := func(app, id string) { s.backend.Restart(app, id, how) }
	if _, ok := s.transition(w, r, flaps.StateStarting, restartRequested, restartable, restart); ok {
		writeJSON(w, http.StatusOK, okResponse{true})
	}
}

// stopSignals are the signals the spec lets a stop or a restart name.
var stopSignals = []string{"SIGHUP", "SIGINT", "SIGQUIT", "SIGKILL", "SIGUSR1", "SIGUSR2", "SIGTERM"}

// stopOptions reads the signal and the timeout of a stop or a restart, a Go
// duration or a number of seconds. A timeout of zero is no timeout: it is what
// fly-go sends with every stop when it is given none.
func stopOptions(signal, timeout string) (flaps.StopOptions, error) {
	how := flaps.StopOptions{Signal: signal}
	if signal != "" && !slices.Contains(stopSignals, signal) {
		return how, fmt.Errorf("invalid signal %q: it must be one of %s", signal, strings.Join(stopSignals, ", "))
	}
	if timeout == "" {
		return how, nil
	}
	d, err := time.ParseDuration(timeout)
	if n, notNumber := strconv.Atoi(timeout); notNumber == nil {
		d, err = time.Duration(n)*time.Second, nil
	}
	if err != nil || d < 0 {
		return how, fmt.Errorf("invalid timeout %q: it must be a duration or a number of seconds", timeout)
	}
	how.Timeout = d
	return how, nil
}

// suspendMachine moves a machine suspending -> suspended. Resume is a normal
// start.
func (s *Server) suspendMachine(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.transition(w, r, flaps.StateSuspending, suspensionRequested, nil, s.backend.Suspend); ok {
		writeJSON(w, http.StatusOK, okResponse{true})
	}
}

// cordonMachine / uncordonMachine toggle the machine's cordon flag (excluded
// from proxy routing in real Fly; internal bookkeeping here). Lease-gated.
func (s *Server) cordonMachine(w http.ResponseWriter, r *http.Request) {
	s.setCordon(w, r, true)
}

func (s *Server) uncordonMachine(w http.ResponseWriter, r *http.Request) {
	s.setCordon(w, r, false)
}

func (s *Server) setCordon(w http.ResponseWriter, r *http.Request, cordoned bool) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	if s.rejectIfLeased(w, r, app, mID) {
		return
	}
	if s.rejectIfTerminal(w, app, mID) {
		return
	}
	_, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		m.Cordoned = cordoned
		return nil
	})
	if s.handleLookupError(w, err) {
		return
	}
	s.touch(app, mID)
	writeJSON(w, http.StatusOK, struct{}{})
}

// validSignals is the SignalRequest enum from the Machines API OpenAPI.
var validSignals = map[string]bool{
	"SIGABRT": true, "SIGALRM": true, "SIGFPE": true, "SIGHUP": true,
	"SIGILL": true, "SIGINT": true, "SIGKILL": true, "SIGPIPE": true,
	"SIGQUIT": true, "SIGSEGV": true, "SIGTERM": true, "SIGTRAP": true,
	"SIGUSR1": true, "SIGUSR2": true,
}

// signalMachine handles POST .../signal. It validates the signal name and that
// the machine exists, then hands delivery to the backend (the memory backend
// does not model real signal delivery).
func (s *Server) signalMachine(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	var in flaps.SignalRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if !validSignals[in.Signal] {
		s.writeError(w, http.StatusBadRequest, "invalid or missing signal")
		return
	}
	m, err := s.store.GetMachine(app, mID)
	if s.handleLookupError(w, err) || s.handleHostDown(w, checkHost("machine", m.HostStatus)) {
		return
	}
	if err := s.backend.Signal(r.Context(), app, mID, in.Signal); err != nil {
		s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// execMachine handles POST .../exec. The backend runs the command (the memory
// backend echoes it with exit 0, see machine.Advancer.Exec). A machine that is
// not started is refused with 412 before the backend sees it, as Fly refuses a
// suspended one; so is a command whose executable does not exist, once the
// backend says so.
func (s *Server) execMachine(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	var in flaps.MachineExecRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	m, err := s.store.GetMachine(app, mID)
	if s.handleLookupError(w, err) {
		return
	}
	if in.CommandLine() == "" {
		s.writeError(w, http.StatusBadRequest, "exec requires cmd or command")
		return
	}
	if s.handleHostDown(w, checkHost("machine", m.HostStatus)) {
		return
	}
	if m.State != flaps.StateStarted {
		s.writeError(w, http.StatusPreconditionFailed, "failed_precondition: machine not running")
		return
	}
	res, err := s.backend.Exec(r.Context(), app, mID, in)
	if errors.Is(err, backend.ErrExecNotFound) {
		s.writeError(w, http.StatusPreconditionFailed, "failed_precondition: "+err.Error())
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// psMachine handles GET .../ps with the backend's process list (the memory
// backend reports a single pid-1 init). As on Fly, a machine being replaced is
// refused, though its old version may still run; the answer is that of exec.
func (s *Server) psMachine(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	m, err := s.store.GetMachine(app, mID)
	if s.handleLookupError(w, err) || s.handleHostDown(w, checkHost("machine", m.HostStatus)) {
		return
	}
	if m.State == flaps.StateReplacing {
		s.writeError(w, http.StatusPreconditionFailed, "failed_precondition: machine not running")
		return
	}
	procs, err := s.backend.Ps(r.Context(), app, mID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, procs)
}

// failedPrecondition is an operation refused because of the machine's state:
// it answers 412 with Fly's failed_precondition message.
type failedPrecondition string

func (e failedPrecondition) Error() string { return "failed_precondition: " + string(e) }

// restartable is Fly's precondition of a restart.
func restartable(m *flaps.Machine) error {
	if m.State == flaps.StateStarted || m.State == flaps.StateStopped {
		return nil
	}
	return failedPrecondition("unable to restart machine, not currently started or stopped")
}

// startable is Fly's precondition of a start, where created is a phase: a
// created machine with a SettleDelay cannot be started until it has settled in
// stopped. Nor can one whose update still waits to be promoted. Once promoted, a
// machine still replacing can: Fly never shows a new version there, and a client
// that has seen it expects to start it.
func startable(m *flaps.Machine) error {
	if m.State == flaps.StateCreated && m.SettleDelay != nil {
		return failedPrecondition("unable to start machine from current state: 'created'")
	}
	if m.State == flaps.StateReplacing && m.Pending != nil {
		return failedPrecondition("machine getting replaced, refusing to start. Retry the start request after the replacement finishes")
	}
	return nil
}

// errIgnored marks a request that succeeds without doing anything.
var errIgnored = errors.New("the request changes nothing")

// stoppable ignores the stop of a machine in the pause between a crash and its
// restart: Fly takes it, records nothing, and the restart policy starts the
// machine again all the same.
func stoppable(m *flaps.Machine) error {
	if m.AwaitingRestart() {
		return errIgnored
	}
	return nil
}

// settleCreated moves a machine created with skip_launch to stopped, with an
// update event and its version, as Fly does a few seconds after the create;
// an update with skip_launch meanwhile leaves it created, with a new version,
// and it settles all the same. A machine that has left created is left alone
// (none comes back to it), but one being replaced is looked at again a delay
// later (never sooner than createdSettleRecheck, so that a delay of 0s does
// not spin while the update runs): the update may still leave it created.
func (s *Server) settleCreated(app, mID string) {
	again := false
	m, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		if m.State == flaps.StateReplacing {
			again = true
			return nil
		}
		if m.State != flaps.StateCreated {
			return nil
		}
		m.SetState(flaps.StateStopped)
		m.AddEvent(flaps.NewEvent(s.clk.Now(), flaps.EventUpdate, string(flaps.StateStopped), nil))
		return nil
	})
	if err != nil {
		s.log.Debug("created settle skipped", "app", app, "machine", mID, "err", err)
		return
	}
	if again {
		s.clk.AfterFunc(max(*m.SettleDelay, createdSettleRecheck), func() { s.settleCreated(app, mID) })
	}
}

// createdSettleRecheck is the shortest wait before settleCreated looks again at
// a machine being replaced.
const createdSettleRecheck = 250 * time.Millisecond

// The events of what the API asks of a machine. A restart reads stopping, though
// the machine itself reads starting (see restartMachine).
func startRequested(at time.Time) flaps.MachineEvent {
	return flaps.RequestEvent(at, flaps.EventStart, string(flaps.StateStarting), nil)
}

func stopRequested(at time.Time) flaps.MachineEvent {
	reason := ""
	return flaps.RequestEvent(at, flaps.EventStop, string(flaps.StateStopping), &flaps.EventRequest{Reason: &reason})
}

func restartRequested(at time.Time) flaps.MachineEvent {
	return flaps.RequestEvent(at, flaps.EventRestart, string(flaps.StateStopping), nil)
}

func suspensionRequested(at time.Time) flaps.MachineEvent {
	return flaps.RequestEvent(at, flaps.EventSuspension, string(flaps.StateSuspending), nil)
}

// transition sets a transient state, records the event asked makes of the
// request, and schedules the advance to rest. allowed, when not nil, vets the
// machine as it is (after its host): an error that is a failedPrecondition
// answers 412 and changes nothing, and errIgnored succeeds, changing nothing
// either. It returns the machine's previous state and whether it succeeded; on
// failure it has already written the error response, and the caller writes the
// success body (which differs per endpoint).
func (s *Server) transition(w http.ResponseWriter, r *http.Request, transient flaps.MachineState, asked func(time.Time) flaps.MachineEvent, allowed func(*flaps.Machine) error, advance func(app, id string)) (flaps.MachineState, bool) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	if s.rejectIfLeased(w, r, app, mID) {
		return "", false
	}
	if s.rejectIfTerminal(w, app, mID) {
		return "", false
	}
	var prev flaps.MachineState
	_, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		if err := checkHost("machine", m.HostStatus); err != nil {
			return err
		}
		prev = m.State
		if allowed != nil {
			if err := allowed(m); err != nil {
				return err
			}
		}
		m.State = transient
		m.AddEvent(asked(s.clk.Now()))
		return nil
	})
	if errors.Is(err, errIgnored) {
		return prev, true
	}
	if s.handleFailedPrecondition(w, err) || s.handleHostDown(w, err) || s.handleLookupError(w, err) {
		return "", false
	}
	s.touch(app, mID)
	advance(app, mID)
	return prev, true
}

// waitMachine blocks until the machine reaches the requested state or the
// (clamped) timeout elapses, in which case it returns 408. A wait for the
// machine's current version ends with 409, as on Fly, when an update replaces
// that version before the state is reached.
func (s *Server) waitMachine(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	// fly-go sends `state` repeated (any match satisfies the wait) and the
	// version filter as `version`; accept comma-separated states and
	// `instance_id` too, as in the spec.
	var states []string
	for _, v := range r.URL.Query()["state"] {
		states = append(states, strings.Split(v, ",")...)
	}
	if len(states) == 0 {
		states = []string{string(flaps.StateStarted)}
	}
	wantVersion := r.URL.Query().Get("version")
	if wantVersion == "" {
		wantVersion = r.URL.Query().Get("instance_id")
	}
	timeout := clampTimeout(r.URL.Query().Get("timeout"))

	// The deadline is measured on the injected clock, so production uses a real
	// wall-clock timeout while tests drive it deterministically by advancing the
	// fake clock. The poll interval below stays real time — it only paces how
	// often state is re-checked.
	deadline := s.clk.Now().Add(timeout)
	// waitingOnCurrent: the version waited for was the machine's current one
	// when the wait began. A version already replaced then is left to time
	// out, as before: what Fly answers there has not been measured.
	waitingOnCurrent, first := false, true
	for {
		m, err := s.store.GetMachine(app, mID)
		switch {
		case errors.Is(err, store.ErrMachineNotFound):
			// A destroyed machine that has been reaped counts as destroyed.
			if slices.Contains(states, string(flaps.StateDestroyed)) {
				writeJSON(w, http.StatusOK, flaps.WaitResponse{OK: true, State: flaps.StateDestroyed})
				return
			}
			s.writeError(w, http.StatusNotFound, "machine not found")
			return
		case errors.Is(err, store.ErrAppNotFound):
			s.writeError(w, http.StatusNotFound, "app not found")
			return
		}
		if first {
			waitingOnCurrent, first = wantVersion != "" && wantVersion == m.InstanceID, false
		}
		if waitSatisfied(states, m.State) && (wantVersion == "" || wantVersion == m.InstanceID) {
			reached := flaps.WaitResponse{OK: true, State: m.State, Version: m.InstanceID}
			if len(m.Events) > 0 {
				reached.EventID = m.Events[0].ID
			}
			writeJSON(w, http.StatusOK, reached)
			return
		}
		if waitingOnCurrent && m.InstanceID != wantVersion {
			s.writeError(w, http.StatusConflict, "aborted: machine version was replaced while waiting for desired state, "+strings.Join(states, "|"))
			return
		}
		if s.clk.Now().After(deadline) {
			s.writeError(w, http.StatusRequestTimeout, fmt.Sprintf(
				"deadline_exceeded: machine failed to reach desired state, %s, currently %s", strings.Join(states, "|"), m.State))
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(waitPollInterval):
		}
	}
}

// settledStates are the states a wait for "settled" accepts: the resting ones
// but created, which on Fly is still on its way to stopped or started.
var settledStates = map[flaps.MachineState]bool{
	flaps.StateStarted:   true,
	flaps.StateStopped:   true,
	flaps.StateSuspended: true,
	flaps.StateFailed:    true,
}

// waitSatisfied reports whether a machine in state ends a wait for states:
// one of them, or "settled" and a settled state.
func waitSatisfied(states []string, state flaps.MachineState) bool {
	return slices.Contains(states, string(state)) || (slices.Contains(states, "settled") && settledStates[state])
}

// ---- metadata ----
//
// Metadata is the ownership-marker surface (e.g. managed-by: chant). Matching
// flaps/fly-go, these endpoints are not lease-gated: fly-go sends no nonce.

func (s *Server) getMetadata(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.GetMachine(r.PathValue("app"), r.PathValue("id"))
	if s.handleLookupError(w, err) {
		return
	}
	md := map[string]string{}
	if m.Config != nil && m.Config.Metadata != nil {
		md = m.Config.Metadata
	}
	writeJSON(w, http.StatusOK, md)
}

func (s *Server) setMetadata(w http.ResponseWriter, r *http.Request) {
	app, mID, key := r.PathValue("app"), r.PathValue("id"), r.PathValue("key")
	var req struct {
		Value string `json:"value"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	_, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		if m.Config == nil {
			m.Config = &flaps.MachineConfig{}
		}
		if m.Config.Metadata == nil {
			m.Config.Metadata = map[string]string{}
		}
		m.Config.Metadata[key] = req.Value
		m.AddEvent(flaps.NewEvent(s.clk.Now(), flaps.EventMetadataUpdate, string(m.State), nil))
		return nil
	})
	if s.handleLookupError(w, err) {
		return
	}
	s.touch(app, mID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteMetadata(w http.ResponseWriter, r *http.Request) {
	app, mID, key := r.PathValue("app"), r.PathValue("id"), r.PathValue("key")
	_, err := s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		if m.Config != nil && m.Config.Metadata != nil {
			delete(m.Config.Metadata, key)
		}
		return nil
	})
	if s.handleLookupError(w, err) {
		return
	}
	s.touch(app, mID)
	w.WriteHeader(http.StatusNoContent)
}

// ---- leases ----

func (s *Server) getLease(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	if _, err := s.store.GetMachine(app, mID); s.handleLookupError(w, err) {
		return
	}
	l, err := s.leases.Get(leaseKey(app, mID))
	if errors.Is(err, lease.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "no active lease")
		return
	}
	writeJSON(w, http.StatusOK, leaseEnvelope(l))
}

func (s *Server) acquireLease(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	if _, err := s.store.GetMachine(app, mID); s.handleLookupError(w, err) {
		return
	}
	var req flaps.AcquireLeaseRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	ttl := s.leaseTTL
	if req.TTL > 0 {
		ttl = time.Duration(req.TTL) * time.Second
	}
	key := leaseKey(app, mID)

	// A request that carries a nonce is a refresh of an existing lease.
	if nonce := r.Header.Get(LeaseNonceHeader); nonce != "" {
		l, err := s.leases.Refresh(key, nonce, ttl)
		if err != nil {
			s.writeError(w, http.StatusConflict, "lease refresh rejected: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, leaseEnvelope(l))
		return
	}

	l, err := s.leases.Acquire(key, "mudflaps", req.Description, ttl)
	if errors.Is(err, lease.ErrConflict) {
		// l is the lease currently held by someone else. Flaps reports the
		// conflict as a MachineLease envelope (status/code/message) so a client
		// can see the holder and expiry — but never the nonce, which is the
		// holder's secret.
		writeJSON(w, http.StatusConflict, flaps.MachineLease{
			Status:  "error",
			Code:    "lease_currently_held",
			Message: "machine lease currently held",
			Data: &flaps.MachineLeaseData{
				Owner:     l.Owner,
				ExpiresAt: l.ExpiresAt.Unix(),
			},
		})
		return
	}
	writeJSON(w, http.StatusOK, leaseEnvelope(l))
}

func (s *Server) releaseLease(w http.ResponseWriter, r *http.Request) {
	app, mID := r.PathValue("app"), r.PathValue("id")
	if _, err := s.store.GetMachine(app, mID); s.handleLookupError(w, err) {
		return
	}
	nonce := r.Header.Get(LeaseNonceHeader)
	err := s.leases.Release(leaseKey(app, mID), nonce)
	switch {
	case errors.Is(err, lease.ErrNotFound):
		s.writeError(w, http.StatusNotFound, "no active lease")
		return
	case errors.Is(err, lease.ErrNonceMismatch):
		s.writeError(w, http.StatusConflict, "lease nonce mismatch")
		return
	}
	writeJSON(w, http.StatusOK, flaps.MachineLease{Status: "released"})
}

// ---- orgs ----
//
// Org-scoped listing flattens across every app owned by the org slug. An unknown
// org returns an empty list, not a 404.

// orgMachines lists an overview of the org's machines, oldest updated_at first
// (ID breaks ties), in pages of ?limit= (default and cap 1000) with
// next_cursor. ?updated_after= keeps later machines unless a cursor is given,
// which takes precedence.
func (s *Server) orgMachines(w http.ResponseWriter, r *http.Request) {
	p, err := parsePage(r, 1000, 1000, true, false)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid limit or cursor")
		return
	}
	q := r.URL.Query()
	machines := s.store.ListMachinesByOrg(r.PathValue("org_slug"))
	if raw := q.Get("updated_after"); raw != "" && q.Get("cursor") == "" {
		after, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "updated_after must be an RFC 3339 timestamp")
			return
		}
		machines = slices.DeleteFunc(machines, func(m flaps.OrgMachine) bool { return !updatedAt(m).After(after) })
	}
	key := func(m flaps.OrgMachine) string { return fmt.Sprintf("%020d/%s", max(updatedAt(m).UnixNano(), 0), m.ID) }
	slices.SortFunc(machines, func(a, b flaps.OrgMachine) int { return strings.Compare(key(a), key(b)) })
	page, next := paginate(machines, key, p)
	resp := flaps.OrgMachinesResponse{Machines: page, NextCursor: next, ErrorRegions: []string{}}
	if n := len(page); n > 0 {
		resp.LastMachineID, resp.LastUpdatedAt = page[n-1].ID, page[n-1].UpdatedAt
	}
	writeJSON(w, http.StatusOK, resp)
}

// updatedAt parses a machine's updated_at; an unparsable one sorts first.
func updatedAt(m flaps.OrgMachine) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, m.UpdatedAt)
	return t
}

// orgVolumes lists the org's volumes by ID, in pages of ?limit= (default and
// cap 1000) with next_cursor.
func (s *Server) orgVolumes(w http.ResponseWriter, r *http.Request) {
	p, err := parsePage(r, 1000, 1000, true, false)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid limit or cursor")
		return
	}
	vols := s.store.ListVolumesByOrg(r.PathValue("org_slug"))
	page, next := paginate(vols, func(v flaps.OrgVolume) string { return v.ID }, p)
	resp := flaps.OrgVolumesResponse{Volumes: page, NextCursor: next}
	if n := len(page); n > 0 {
		resp.LastVolumeID = page[n-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- platform ----

func (s *Server) platformRegions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, flaps.RegionData{Regions: flyRegions, Nearest: "iad"})
}

// ---- meta ----

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"version":       s.version,
		"backend":       s.backendName,
		"implemented":   implementedPaths,
		"unimplemented": unimplementedPaths,
		"control":       controlPaths,
	})
}

func (s *Server) notImplemented(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, http.StatusNotImplemented, r.URL.Path+" is on the mudflaps roadmap but not implemented yet")
}

// ---- helpers ----

// rejectIfLeased returns true (and has written a 409) when a mutating request
// lacks the nonce for an actively held lease.
func (s *Server) rejectIfLeased(w http.ResponseWriter, r *http.Request, app, mID string) bool {
	if err := s.leases.Check(leaseKey(app, mID), r.Header.Get(LeaseNonceHeader)); errors.Is(err, lease.ErrConflict) {
		s.writeError(w, http.StatusConflict, "machine is leased; supply the "+LeaseNonceHeader+" header")
		return true
	}
	return false
}

// rejectIfTerminal returns true (and has written a 400) when the machine is
// being destroyed or has been destroyed, so a mutating op cannot resurrect it.
// A missing machine is left to the caller's own lookup (which returns 404).
func (s *Server) rejectIfTerminal(w http.ResponseWriter, app, mID string) bool {
	m, err := s.store.GetMachine(app, mID)
	if err != nil {
		return false
	}
	if m.State == flaps.StateDestroying || m.State == flaps.StateDestroyed {
		s.writeError(w, http.StatusBadRequest, "machine is "+string(m.State)+" and cannot be modified")
		return true
	}
	return false
}

// touch updates a machine's UpdatedAt to the current clock time.
func (s *Server) touch(app, mID string) {
	_, _ = s.store.UpdateMachine(app, mID, func(m *flaps.Machine) error {
		m.UpdatedAt = s.clk.Now().UTC().Format(time.RFC3339Nano)
		return nil
	})
}

// secretsDue tells a create or an update that asks for minVersion of the secrets
// how long that takes to come: zero if it is there already. Until then refusal
// is the 412 of a request that cannot wait for it, and wait is zero if the
// version does not come on its own.
func (s *Server) secretsDue(app string, minVersion *uint64) (wait time.Duration, refusal error) {
	if minVersion == nil {
		return 0, nil
	}
	current, err := s.store.SecretsVersion(app)
	if err != nil || *minVersion <= current {
		return 0, nil
	}
	refusal = failedPrecondition(fmt.Sprintf(
		"min_secrets_version %d is newer than the secrets version %d", *minVersion, current))
	wait, comes := s.store.SecretsVersionIn(*minVersion)
	if comes && wait == 0 { // it has come just now
		return 0, nil
	}
	return wait, refusal
}

// handleFailedPrecondition writes a 412 when err is a failedPrecondition and
// reports whether it wrote a response.
func (s *Server) handleFailedPrecondition(w http.ResponseWriter, err error) bool {
	var fp failedPrecondition
	if !errors.As(err, &fp) {
		return false
	}
	s.writeError(w, http.StatusPreconditionFailed, fp.Error())
	return true
}

// handleVolumeHeld writes a 412 failed_precondition when err says a machine
// would mount a volume another machine holds, and reports whether it did. The
// spec does not document this failure; the code follows flaps' own
// failed_precondition for a destroy that is not allowed.
func (s *Server) handleVolumeHeld(w http.ResponseWriter, err error) bool {
	var held *store.VolumeHeldError
	if !errors.As(err, &held) {
		return false
	}
	s.writeError(w, http.StatusPreconditionFailed, "failed_precondition: "+held.Error())
	return true
}

// handleLookupError writes a 404 for app/machine not-found errors and reports
// whether it wrote a response.
func (s *Server) handleLookupError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrAppNotFound):
		s.writeError(w, http.StatusNotFound, "app not found")
	case errors.Is(err, store.ErrMachineNotFound):
		s.writeError(w, http.StatusNotFound, "machine not found")
	default:
		s.writeError(w, http.StatusInternalServerError, err.Error())
	}
	return true
}

// writeError writes an unclassified error: a message without a status word.
func (s *Server) writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, flaps.ErrorResponse{Error: msg})
}

// writeErrorStatus writes an error classified with one of the spec's status
// words.
func (s *Server) writeErrorStatus(w http.ResponseWriter, code int, status flaps.ErrorStatus, msg string) {
	writeJSON(w, code, flaps.ErrorResponse{Error: msg, Status: status})
}

func leaseKey(app, machineID string) string { return app + "/" + machineID }

func leaseEnvelope(l *lease.Lease) flaps.MachineLease {
	return flaps.MachineLease{
		Status: "success",
		Data: &flaps.MachineLeaseData{
			Nonce:     l.Nonce,
			ExpiresAt: l.ExpiresAt.Unix(),
			Owner:     l.Owner,
		},
	}
}

func clampTimeout(raw string) time.Duration {
	const minTimeout, maxTimeout = time.Second, 60 * time.Second
	if raw == "" {
		return maxTimeout
	}
	// The flaps timeout parameter is an integer number of seconds. Invalid or
	// non-positive values clamp to the 1s floor, not the 60s ceiling.
	secs, err := strconv.Atoi(raw)
	if err != nil {
		return minTimeout
	}
	d := time.Duration(secs) * time.Second
	switch {
	case d < minTimeout: // includes 0 and negative
		return minTimeout
	case d > maxTimeout:
		return maxTimeout
	default:
		return d
	}
}

// queryBool reports whether the query parameter is a true boolean ("true",
// "1", …); anything else, including absence, is false.
func queryBool(r *http.Request, name string) bool {
	v, err := strconv.ParseBool(r.URL.Query().Get(name))
	return err == nil && v
}

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	err := json.NewDecoder(r.Body).Decode(dst)
	if err == nil || errors.Is(err, io.EOF) {
		// An empty body decodes to the zero value, which is a valid request for
		// the endpoints that accept optional bodies.
		return true
	}
	writeJSON(w, http.StatusBadRequest, flaps.ErrorResponse{Error: "invalid JSON body: " + err.Error()})
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
