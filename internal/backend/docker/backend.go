package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

var (
	_ backend.Backend   = (*Backend)(nil)
	_ backend.Addresser = (*Backend)(nil)
)

// Config configures the docker backend.
type Config struct {
	// Host is the Engine endpoint (DefaultHost when empty).
	Host string
	// Prefix starts the name of every network, container and volume mudflaps
	// creates.
	Prefix string
	// Namespace is the value of the LabelNamespace label on every resource
	// mudflaps creates; it only ever lists, changes or removes resources
	// carrying it, so instances with different namespaces share a daemon.
	Namespace string
	// Platform is the platform images are pulled and containers created for
	// ("os/arch").
	Platform string
	// Clean removes the namespace's leftover resources at startup instead of
	// refusing to start.
	Clean bool
	// CleanOnExit removes all of the namespace's resources when the backend
	// closes, so the next start finds none (for compose down/up cycles).
	CleanOnExit bool
	// Self is the container mudflaps runs in (ID or name), which joins every
	// app's network to reach its machines. Empty: detected from
	// /proc/self/mountinfo, or none when mudflaps runs on the host.
	Self string
	// DataDir is where mudflaps keeps its files: per namespace, the
	// machines' /.fly/api sockets and the volume snapshots (default: a
	// directory under the system temp dir). In a container it should be the
	// mount point of the named volume DataVolume, which machines mount (with
	// a subpath) to reach their /.fly/api; without DataVolume there,
	// /.fly/api is off.
	DataDir    string
	DataVolume string
	// PingInterval is how often the daemon is pinged, and PingFailures how
	// many pings in a row must fail before every host is reported
	// unreachable (DefaultPingInterval, DefaultPingFailures when zero).
	PingInterval time.Duration
	PingFailures int
	// HelperImage is the image of the containers that copy a volume's data
	// for a snapshot when no machine has run on the volume (otherwise they
	// run the last machine's image). It must be present on the daemon:
	// mudflaps never pulls it.
	HelperImage string
	// SharedContainers are containers mudflaps does not manage — say, a mail
	// server of the same Compose project — that join every app's network as
	// it is created, so the app's machines reach them by name or alias. They
	// leave it before it is removed.
	SharedContainers []SharedContainer
	// Labels are put on every container, network and volume mudflaps
	// creates, next to its own; the mudflaps.* keys are reserved. mudflaps
	// still lists and removes resources by namespace only.
	Labels map[string]string
}

// SharedContainer is a container that joins every app's network: Name is its
// name or ID, Alias (optional) one more name it answers to there.
type SharedContainer struct {
	Name  string
	Alias string
}

// ParseLabels parses MUDFLAPS_DOCKER_LABELS: "key=value,…" (empty: none). A
// value cannot hold a comma.
func ParseLabels(s string) (map[string]string, error) {
	var out map[string]string
	for item := range strings.SplitSeq(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("docker label %q: want key=value", item)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}

// ParseSharedContainers parses MUDFLAPS_DOCKER_SHARED_CONTAINERS:
// "name[:alias],…" (empty: none).
func ParseSharedContainers(s string) ([]SharedContainer, error) {
	var out []SharedContainer
	for item := range strings.SplitSeq(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, alias, _ := strings.Cut(item, ":")
		if !dockerName.MatchString(name) || (alias != "" && !dockerName.MatchString(alias)) {
			return nil, fmt.Errorf("shared container %q: want name[:alias], with letters, digits, '_', '.' or '-'", item)
		}
		out = append(out, SharedContainer{Name: name, Alias: alias})
	}
	return out, nil
}

// DefaultConfig is the configuration used when nothing is overridden.
func DefaultConfig() Config {
	return Config{Host: DefaultHost, Prefix: "mudflaps-", Namespace: "default", Platform: "linux/amd64",
		PingInterval: DefaultPingInterval, PingFailures: DefaultPingFailures}
}

// The labels mudflaps puts on the resources it creates.
const (
	LabelNamespace = "mudflaps.namespace"
	LabelApp       = "mudflaps.app"
	LabelMachine   = "mudflaps.machine"
	LabelInstance  = "mudflaps.instance"
	LabelRegion    = "mudflaps.region"
	LabelVolume    = "mudflaps.volume"
)

// dockerName is what Docker accepts as a container, network or volume name.
var dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func (c Config) validate() error {
	if !dockerName.MatchString(c.Prefix) {
		return fmt.Errorf("docker prefix %q: want letters, digits, '_', '.' or '-', starting with a letter or digit", c.Prefix)
	}
	if !dockerName.MatchString(c.Namespace) {
		return fmt.Errorf("docker namespace %q: want letters, digits, '_', '.' or '-', starting with a letter or digit", c.Namespace)
	}
	if _, _, ok := strings.Cut(c.Platform, "/"); !ok {
		return fmt.Errorf("docker platform %q: want os/arch, such as linux/amd64", c.Platform)
	}
	for k := range c.Labels {
		if k == "" || strings.HasPrefix(k, "mudflaps.") {
			return fmt.Errorf("docker label %q: want a key outside mudflaps.*, which mudflaps sets itself", k)
		}
	}
	return nil
}

// Backend runs machines as containers on a Docker Engine. Apps are bridge
// networks, volumes are Docker volumes, and every resource carries the
// namespace label and the configured name prefix.
type Backend struct {
	cfg    Config
	client *Client
	store  *store.Store
	clk    clock.Clock
	log    *slog.Logger
	// self is the ID of the container mudflaps runs in ("" on the host).
	self string
	// dataRoot is <DataDir>/<namespace>, emptied at start.
	dataRoot string
	// api serves the machines' /.fly/api sockets (nil when off).
	api *flyAPI
	// health is what the backend has seen of its hosts.
	health health
	// snaps holds the volume snapshots' data.
	snaps snapshots
	// reboots are the machines whose restart policy is at work.
	reboots reboots
	// closed are the apps DestroyApp has taken down, or is taking down: their
	// machines' queued operations no longer run.
	closedMu sync.Mutex
	closed   map[string]bool
	// volumes orders container creation, which checks the volumes first,
	// before volume removal (see createContainer).
	volumes sync.RWMutex

	// ctx bounds the background work; Close cancels it.
	ctx      context.Context
	cancel   context.CancelFunc
	jobs     serial
	watchers sync.WaitGroup
}

// Open connects to the daemon, negotiates the API version and checks the
// namespace for resources left by an earlier run: since the store lives in
// memory and the daemon's resources do not, it refuses to start while any
// exist, unless cfg.Clean asks to remove them first. Empty fields of cfg take
// DefaultConfig's values; clk stamps machine events (nil: the real clock).
func Open(ctx context.Context, cfg Config, st *store.Store, clk clock.Clock, log *slog.Logger) (*Backend, error) {
	def := DefaultConfig()
	if cfg.Host == "" {
		cfg.Host = def.Host
	}
	if cfg.Prefix == "" {
		cfg.Prefix = def.Prefix
	}
	if cfg.Namespace == "" {
		cfg.Namespace = def.Namespace
	}
	if cfg.Platform == "" {
		cfg.Platform = def.Platform
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = def.PingInterval
	}
	if cfg.PingFailures <= 0 {
		cfg.PingFailures = def.PingFailures
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if clk == nil {
		clk = clock.Real()
	}
	client, err := NewClient(cfg.Host)
	if err != nil {
		return nil, err
	}
	v, err := client.Negotiate(ctx)
	if err != nil {
		return nil, err
	}
	b := &Backend{cfg: cfg, client: client, store: st, clk: clk, log: log,
		health: health{unknown: map[hostRef]bool{}},
		snaps:  snapshots{files: map[string]*snapshotFile{}, images: map[string]string{}},
		closed: map[string]bool{}}
	if err := b.resolveSelf(ctx); err != nil {
		return nil, err
	}
	if err := b.checkLeftovers(ctx); err != nil {
		return nil, err
	}
	if err := b.setupData(); err != nil {
		return nil, err
	}
	if err := b.setupFlyAPI(); err != nil {
		return nil, err
	}
	for _, sc := range cfg.SharedContainers {
		if _, err := client.InspectContainer(ctx, sc.Name); err != nil {
			log.Warn("docker shared container not found: creating an app fails until it exists", "container", sc.Name, "err", err)
		}
	}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.watchers.Add(2)
	go b.watch()
	go b.pingLoop()
	log.Info("docker backend ready", "host", cfg.Host, "engine", v.Version, "api", client.APIVersion(),
		"namespace", cfg.Namespace, "prefix", cfg.Prefix, "self", b.self)
	return b, nil
}

// setupData settles <DataDir>/<namespace> and clears what an earlier run left
// there: like the store, the sockets and snapshots it holds only make sense
// for this run.
func (b *Backend) setupData() error {
	dir := b.cfg.DataDir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "mudflaps-data")
	}
	root := filepath.Join(dir, b.cfg.Namespace)
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("data dir: clearing %s: %w", root, err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("data dir: %w", err)
	}
	_ = os.Chmod(dir, 0o755)
	_ = os.Chmod(root, 0o755)
	b.dataRoot = root
	return nil
}

// ---- names and labels ----

func (b *Backend) networkName(app string) string { return b.cfg.Prefix + app }

func (b *Backend) containerName(app, machineID string) string {
	return b.cfg.Prefix + app + "-" + machineID
}

func (b *Backend) volumeName(app, volumeID string) string { return b.cfg.Prefix + app + "-" + volumeID }

// labels returns the configured labels, the namespace label and the given
// key/value pairs.
func (b *Backend) labels(kv ...string) map[string]string {
	l := maps.Clone(b.cfg.Labels)
	if l == nil {
		l = map[string]string{}
	}
	l[LabelNamespace] = b.cfg.Namespace
	for i := 0; i+1 < len(kv); i += 2 {
		l[kv[i]] = kv[i+1]
	}
	return l
}

// filter returns the label filters for the namespace plus "key=value" pairs.
func (b *Backend) filter(kv ...string) []string {
	f := []string{LabelNamespace + "=" + b.cfg.Namespace}
	for i := 0; i+1 < len(kv); i += 2 {
		f = append(f, kv[i]+"="+kv[i+1])
	}
	return f
}

// ---- startup ----

// namespaceResources is everything the namespace holds on the daemon.
type namespaceResources struct {
	containers []ContainerSummary
	networks   []Network
	volumes    []Volume
}

// names lists the resources for a message, "container x, network y, …".
func (r namespaceResources) names() []string {
	var found []string
	for _, c := range r.containers {
		found = append(found, "container "+strings.TrimPrefix(firstName(c.Names), "/"))
	}
	for _, n := range r.networks {
		found = append(found, "network "+n.Name)
	}
	for _, v := range r.volumes {
		found = append(found, "volume "+v.Name)
	}
	return found
}

// listNamespace lists the namespace's containers, networks and volumes.
func (b *Backend) listNamespace(ctx context.Context) (namespaceResources, error) {
	var r namespaceResources
	var err error
	if r.containers, err = b.client.ListContainers(ctx, b.filter()); err != nil {
		return r, err
	}
	if r.networks, err = b.client.ListNetworks(ctx, b.filter()); err != nil {
		return r, err
	}
	r.volumes, err = b.client.ListVolumes(ctx, b.filter())
	return r, err
}

// removeNamespace removes the given resources: containers (forcibly) first,
// then networks, then volumes.
func (b *Backend) removeNamespace(ctx context.Context, r namespaceResources) error {
	var errs []error
	for _, c := range r.containers {
		if err := b.removeContainer(ctx, c.ID); err != nil {
			errs = append(errs, err)
		}
	}
	for _, n := range r.networks {
		b.leaveNetwork(ctx, n.ID)
		if err := b.client.RemoveNetwork(ctx, n.ID); err != nil && !IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	for _, v := range r.volumes {
		if err := b.removeVolume(ctx, v.Name, true); err != nil && !IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// checkLeftovers lists the namespace's containers, networks and volumes. With
// none it returns nil; otherwise it removes them when cfg.Clean is set and
// fails, naming them, when it is not.
func (b *Backend) checkLeftovers(ctx context.Context) error {
	r, err := b.listNamespace(ctx)
	if err != nil {
		return err
	}
	found := r.names()
	if len(found) == 0 {
		return nil
	}
	if !b.cfg.Clean {
		return fmt.Errorf("docker namespace %q already has %d resources from an earlier run (%s); "+
			"remove them, or start with -docker-clean (MUDFLAPS_DOCKER_CLEAN=1) to have mudflaps remove them",
			b.cfg.Namespace, len(found), strings.Join(found, ", "))
	}
	b.log.Warn("removing leftover docker resources", "namespace", b.cfg.Namespace, "resources", strings.Join(found, ", "))
	return b.removeNamespace(ctx, r)
}

func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// ---- apps ----

// CreateApp creates the app's bridge network — not internal: machines can
// reach the outside, as on Fly — and joins to it mudflaps' own container,
// when it runs in one, and the shared containers.
func (b *Backend) CreateApp(ctx context.Context, app flaps.App) error {
	b.closeApp(app.Name, false) // a new app, even if one had its name
	id, err := b.client.CreateNetwork(ctx, b.networkName(app.Name), b.labels(LabelApp, app.Name))
	if err != nil {
		return err
	}
	if err := b.joinNetwork(ctx, id); err != nil {
		b.leaveNetwork(ctx, id)
		_ = b.client.RemoveNetwork(ctx, id)
		return fmt.Errorf("joining the app network: %w", err)
	}
	return nil
}

// DestroyApp removes everything the app has on the daemon: its containers
// (forcibly, waiting for those already being removed), then its volumes and
// its network; and its machines' /.fly/api sockets.
//
// From its start no operation of the app's machines runs any more: those
// queued are dropped, and the one under way ends before the containers go.
// So nothing creates a container behind it — nor, in place of a volume it
// removed, an empty volume without labels. If it fails, the app stays and its
// machines take operations again; those dropped meanwhile are lost.
func (b *Backend) DestroyApp(ctx context.Context, app string) (err error) {
	b.closeApp(app, true)
	defer func() {
		if err != nil {
			b.closeApp(app, false)
		}
	}()
	if err := b.jobs.flush(ctx, machineKey(app, "")); err != nil {
		return err
	}
	if b.api != nil {
		b.api.closeApp(app)
	}
	b.forgetApp(app)
	b.reboots.forgetApp(app)
	containers, err := b.client.ListContainers(ctx, b.filter(LabelApp, app))
	if err != nil {
		return err
	}
	for _, c := range containers {
		if err := b.removeContainer(ctx, c.ID); err != nil {
			return err
		}
	}
	volumes, err := b.client.ListVolumes(ctx, b.filter(LabelApp, app))
	if err != nil {
		return err
	}
	for _, v := range volumes {
		if err := b.removeVolume(ctx, v.Name, true); err != nil && !IsNotFound(err) {
			return err
		}
	}
	networks, err := b.client.ListNetworks(ctx, b.filter(LabelApp, app))
	if err != nil {
		return err
	}
	for _, n := range networks {
		b.leaveNetwork(ctx, n.ID)
		if err := b.client.RemoveNetwork(ctx, n.ID); err != nil && !IsNotFound(err) {
			return err
		}
	}
	return nil
}

// closeApp marks the app as being destroyed (its machines' queued operations
// are dropped) or, with closed false, as taking operations.
func (b *Backend) closeApp(app string, closed bool) {
	b.closedMu.Lock()
	defer b.closedMu.Unlock()
	if closed {
		b.closed[app] = true
	} else {
		delete(b.closed, app)
	}
}

func (b *Backend) appClosed(app string) bool {
	b.closedMu.Lock()
	defer b.closedMu.Unlock()
	return b.closed[app]
}

// ---- volumes ----

// CreateVolume creates the Docker volume behind a volume. Docker volumes have
// no size: the size stays a record in the store, and extending one only
// changes that record.
func (b *Backend) CreateVolume(ctx context.Context, app string, v flaps.Volume) error {
	return b.client.CreateVolume(ctx, b.volumeName(app, v.ID), b.labels(LabelApp, app, LabelVolume, v.ID))
}

// DestroyVolume removes the Docker volume. One a container still uses is
// refused by the daemon; once it is gone, no container that mounts it is
// created any more (see createContainer).
func (b *Backend) DestroyVolume(ctx context.Context, app string, v flaps.Volume) error {
	err := b.removeVolume(ctx, b.volumeName(app, v.ID), false)
	if err != nil && !IsNotFound(err) {
		return err
	}
	b.snaps.mu.Lock()
	delete(b.snaps.images, app+"/"+v.ID)
	b.snaps.mu.Unlock()
	return nil
}
