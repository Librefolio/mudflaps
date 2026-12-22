// Package store is a thread-safe, in-memory store of apps and machines. It owns
// the canonical state; callers receive deep copies so that concurrent reads and
// writes never share mutable memory.
package store

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/id"
)

// Sentinel errors returned by the store.
var (
	ErrAppNotFound      = errors.New("app not found")
	ErrAppExists        = errors.New("app already exists")
	ErrMachineNotFound  = errors.New("machine not found")
	ErrMachineMoved     = errors.New("the machine has changed state meanwhile")
	ErrVolumeNotFound   = errors.New("volume not found")
	ErrSecretNotFound   = errors.New("secret not found")
	ErrIPNotFound       = errors.New("ip assignment not found")
	ErrCertNotFound     = errors.New("certificate not found")
	ErrSnapshotNotFound = errors.New("snapshot not found")
	// ErrIdempotencyMismatch means an idempotency key already created an app
	// with a different name.
	ErrIdempotencyMismatch = errors.New("idempotency key was used to create a different app")
)

// VolumeHeldError means a machine would mount a volume another machine holds.
type VolumeHeldError struct {
	VolumeID  string
	MachineID string
}

// Error names the volume and the machine holding it.
func (e *VolumeHeldError) Error() string {
	return "volume " + e.VolumeID + " is attached to machine " + e.MachineID
}

// Store holds apps and their machines.
type Store struct {
	mu   sync.RWMutex
	apps map[string]*appEntry
	// idempotency maps an app-create idempotency key to the app it created.
	idempotency map[string]*appEntry
	// lastAppID numbers apps; orgIDs numbers organizations by slug; networks
	// numbers private networks by "org/network", each owning one /48.
	lastAppID int64
	orgIDs    map[string]int64
	networks  map[string]int
	// lastMachineIP numbers machines' private IPs, unique across networks.
	lastMachineIP uint32
	// allHosts is the backend's view of every host at once (see
	// SetAllHostsStatus); "" until it says something.
	allHosts flaps.HostStatus
	// secretsWrites counts the changes to any app's secrets, and secretsDrift
	// is how the secrets version moves besides them (see secretsVersion).
	secretsWrites uint64
	secretsDrift  secretsDrift
	// appDelays holds, by app name, the delays set for one app (see
	// SetAppDelays).
	appDelays map[string]Delays
}

type appEntry struct {
	app      flaps.App
	machines map[string]*flaps.Machine
	volumes  map[string]*flaps.Volume
	secrets  map[string]*flaps.AppSecret
	// secretValues holds the secrets' values for backends that run real
	// workloads. Memory only: the API never returns them.
	secretValues map[string]string
	// versionSecrets holds, by machine ID, the values each machine's current
	// version runs with (see takeSecrets).
	versionSecrets map[string]map[string]string
	ips            map[string]*flaps.IPAssignment
	certs          map[string]*flaps.CertificateDetailResponse
	// snapshots outlive their volume until they expire.
	snapshots map[string]*storedSnapshot
	// destroyed are deleted volumes still shown (see KeepDestroyedVolume).
	destroyed map[string]*DestroyedVolume
	// hosts is what each source said about the hosts of the app's machines
	// and volumes, by machineHostKey/volumeHostKey (see host.go).
	hosts map[string]hostStatus
}

// storedSnapshot is a snapshot with the volume it was taken from and the
// moment it expires.
type storedSnapshot struct {
	snap      flaps.VolumeSnapshot
	volumeID  string
	expiresAt time.Time
}

// New returns an empty store.
func New() *Store {
	return &Store{
		apps:        make(map[string]*appEntry),
		idempotency: make(map[string]*appEntry),
		orgIDs:      make(map[string]int64),
		networks:    make(map[string]int),
	}
}

// CreateApp records a new app. It returns ErrAppExists if the name is taken.
func (s *Store) CreateApp(app flaps.App) (flaps.App, error) {
	created, _, err := s.CreateAppIdempotent(app, "")
	return created, err
}

// CreateAppIdempotent is CreateApp with an optional idempotency key. When the
// key already created an app that still exists, it returns that app with
// created false instead of failing on the name, provided app.Name is that
// app's name; a different name returns ErrIdempotencyMismatch. An empty key
// behaves like CreateApp.
func (s *Store) CreateAppIdempotent(app flaps.App, key string) (_ flaps.App, created bool, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.idempotentApp(key); e != nil {
		if app.Name != e.app.Name {
			return flaps.App{}, false, ErrIdempotencyMismatch
		}
		return e.view(), false, nil
	}
	if _, ok := s.apps[app.Name]; ok {
		return flaps.App{}, false, ErrAppExists
	}
	s.identify(&app)
	e := &appEntry{
		app:       app,
		machines:  make(map[string]*flaps.Machine),
		volumes:   make(map[string]*flaps.Volume),
		secrets:   make(map[string]*flaps.AppSecret),
		ips:       make(map[string]*flaps.IPAssignment),
		certs:     make(map[string]*flaps.CertificateDetailResponse),
		snapshots: make(map[string]*storedSnapshot),
		hosts:     make(map[string]hostStatus),
	}
	s.apps[app.Name] = e
	if key != "" {
		s.idempotency[key] = e
	}
	return e.view(), true, nil
}

// identify fills in what the platform assigns a new app: its IDs, the
// organization's number and name, the network and its CIDR, and the initial
// status. Callers must hold s.mu.
func (s *Store) identify(app *flaps.App) {
	s.lastAppID++
	app.ID = id.App()
	app.InternalNumericID = s.lastAppID
	org := &app.Organization
	if org.Slug != "" {
		if _, ok := s.orgIDs[org.Slug]; !ok {
			s.orgIDs[org.Slug] = int64(len(s.orgIDs) + 1)
		}
		org.InternalNumericID = s.orgIDs[org.Slug]
		if org.Name == "" {
			org.Name = org.Slug
		}
	}
	if app.Network == "" {
		app.Network = "default"
	}
	key := org.Slug + "/" + app.Network
	if _, ok := s.networks[key]; !ok {
		s.networks[key] = len(s.networks) + 1
	}
	app.NetworkCIDR = fmt.Sprintf("fdaa:0:%x::/48", s.networks[key])
	if app.Status == "" {
		app.Status = "deployed"
	}
}

// privateIP allocates a machine's 6PN address inside the app network's /48:
// the network prefix, then a:7b (a host-like group, as in Fly's addresses),
// then a counter in the last 32 bits. Callers must hold s.mu.
func (s *Store) privateIP(cidr string) string {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is6() {
		return ""
	}
	s.lastMachineIP++
	b := prefix.Masked().Addr().As16()
	b[6], b[7] = 0x0a, 0x7b
	binary.BigEndian.PutUint32(b[12:], s.lastMachineIP)
	return netip.AddrFrom16(b).String()
}

// view returns the app as read: its record plus the counts computed from the
// entry. Callers must hold s.mu.
func (e *appEntry) view() flaps.App {
	app := e.app
	app.MachineCount = len(e.machines)
	app.VolumeCount = len(e.volumes)
	return app
}

// AppByIdempotencyKey returns the app an idempotency key created, or
// ErrAppNotFound if the key is unknown or its app has since been deleted.
func (s *Store) AppByIdempotencyKey(key string) (flaps.App, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e := s.idempotentApp(key)
	if e == nil {
		return flaps.App{}, ErrAppNotFound
	}
	return e.view(), nil
}

// idempotentApp returns the live app key created, or nil; callers must hold
// s.mu. An app deleted (and perhaps recreated under the same name) no longer
// answers for the key.
func (s *Store) idempotentApp(key string) *appEntry {
	if key == "" {
		return nil
	}
	if e, ok := s.idempotency[key]; ok && s.apps[e.app.Name] == e {
		return e
	}
	return nil
}

// GetApp returns the named app.
func (s *Store) GetApp(name string) (flaps.App, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[name]
	if !ok {
		return flaps.App{}, ErrAppNotFound
	}
	return e.view(), nil
}

// ListApps returns every app, sorted by name.
func (s *Store) ListApps() []flaps.App {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]flaps.App, 0, len(s.apps))
	for _, e := range s.apps {
		out = append(out, e.view())
	}
	slices.SortFunc(out, func(a, b flaps.App) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// DeleteApp removes an app and all of its machines, and forgets the
// idempotency key that created it.
func (s *Store) DeleteApp(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[name]
	if !ok {
		return ErrAppNotFound
	}
	delete(s.apps, name)
	delete(s.appDelays, name)
	for key, keyed := range s.idempotency {
		if keyed == e {
			delete(s.idempotency, key)
		}
	}
	return nil
}

// CreateMachine stores a machine under an app. The caller supplies a fully
// populated machine; the store keeps a private copy and returns a fresh copy.
func (s *Store) CreateMachine(app string, m flaps.Machine) (flaps.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.Machine{}, ErrAppNotFound
	}
	if err := e.checkMounts(&m, nil); err != nil {
		return flaps.Machine{}, err
	}
	if m.PrivateIP == "" {
		m.PrivateIP = s.privateIP(e.app.NetworkCIDR)
	}
	m.HostStatus = s.effectiveHost(e.hosts[machineHostKey(m.ID)])
	stored := cloneMachine(&m)
	e.machines[m.ID] = stored
	e.takeSecrets(stored)
	e.syncAttachments(stored)
	e.markInitialized(stored)
	return *cloneMachine(stored), nil
}

// GetMachine returns a copy of a machine.
func (s *Store) GetMachine(app, id string) (flaps.Machine, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, err := s.lookup(app, id)
	if err != nil {
		return flaps.Machine{}, err
	}
	return *cloneMachine(m), nil
}

// ListMachines returns copies of every machine under an app, sorted by ID.
func (s *Store) ListMachines(app string) ([]flaps.Machine, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return nil, ErrAppNotFound
	}
	out := make([]flaps.Machine, 0, len(e.machines))
	for _, m := range e.machines {
		out = append(out, *cloneMachine(m))
	}
	slices.SortFunc(out, func(a, b flaps.Machine) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// DeleteMachine removes a machine from an app.
func (s *Store) DeleteMachine(app, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return ErrAppNotFound
	}
	if _, ok := e.machines[id]; !ok {
		return ErrMachineNotFound
	}
	delete(e.machines, id)
	delete(e.hosts, machineHostKey(id))
	delete(e.versionSecrets, id)
	e.detachAll(id)
	return nil
}

// UpdateMachine applies fn to the live machine under the store lock and returns
// a copy of the result. fn sees the canonical machine and may mutate it in
// place; if fn returns an error the mutation is still visible only if fn made
// it before returning, so fn should treat its error as all-or-nothing. If fn
// makes the machine mount a volume another machine holds, the whole mutation
// is undone and a *VolumeHeldError returned. host_status belongs to the store
// (see SetMachineHostStatus): what fn writes there is dropped.
func (s *Store) UpdateMachine(app, id string, fn func(m *flaps.Machine) error) (flaps.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(app, id)
	if err != nil {
		return flaps.Machine{}, err
	}
	before := cloneMachine(m)
	if err := fn(m); err != nil {
		return flaps.Machine{}, err
	}
	e := s.apps[app]
	if err := e.checkMounts(m, mountedVolumes(before)); err != nil {
		*m = *before
		return flaps.Machine{}, err
	}
	// A pending update's config is checked when the update arrives, so that
	// it is refused then rather than when it is promoted.
	if p := m.Pending; p != nil && p.Request.Config != nil && (before.Pending == nil || before.Pending.InstanceID != p.InstanceID) {
		if err := e.checkMounts(&flaps.Machine{ID: m.ID, Config: p.Request.Config}, mountedVolumes(before)); err != nil {
			*m = *before
			return flaps.Machine{}, err
		}
	}
	if m.InstanceID != before.InstanceID {
		e.takeSecrets(m)
	}
	e.syncAttachments(m)
	e.markInitialized(m)
	m.HostStatus = before.HostStatus
	return *cloneMachine(m), nil
}

// SetMachineState is how a backend settles a machine: it moves the machine to
// state, keeps its current version's state in step, and records ev (whose
// Status it sets to state) as the newest event. It returns ErrMachineNotFound
// or ErrAppNotFound when the machine is gone — for a backend, a cancellation.
func (s *Store) SetMachineState(app, id string, state flaps.MachineState, ev flaps.MachineEvent) error {
	_, err := s.UpdateMachine(app, id, func(m *flaps.Machine) error {
		settleIn(m, state, ev)
		return nil
	})
	return err
}

// MoveMachineState is SetMachineState for a machine still in state from; it
// returns ErrMachineMoved, changing nothing, when the machine has left it — for
// a change nobody asked for, which must not undo one somebody did.
func (s *Store) MoveMachineState(app, id string, from, to flaps.MachineState, ev flaps.MachineEvent) error {
	_, err := s.UpdateMachine(app, id, func(m *flaps.Machine) error {
		if m.State != from {
			return ErrMachineMoved
		}
		settleIn(m, to, ev)
		return nil
	})
	return err
}

func settleIn(m *flaps.Machine, state flaps.MachineState, ev flaps.MachineEvent) {
	m.SetState(state)
	ev.Status = string(state)
	m.AddEvent(ev)
}

// checkMounts returns a *VolumeHeldError if m mounts a volume of the app that
// another machine holds. Volumes in already (those m mounted before the
// change) are not checked again, so a state change never fails on a mount
// that was accepted earlier. Callers must hold s.mu.
func (e *appEntry) checkMounts(m *flaps.Machine, already map[string]bool) error {
	for volID := range mountedVolumes(m) {
		if already[volID] {
			continue
		}
		v, ok := e.volumes[volID]
		if ok && v.AttachedMachine != nil && *v.AttachedMachine != m.ID {
			return &VolumeHeldError{VolumeID: volID, MachineID: *v.AttachedMachine}
		}
	}
	return nil
}

// mountedVolumes returns the volume IDs m's config mounts.
func mountedVolumes(m *flaps.Machine) map[string]bool {
	mounted := map[string]bool{}
	if m.Config != nil {
		for _, mt := range m.Config.Mounts {
			mounted[mt.Volume] = true
		}
	}
	return mounted
}

// syncAttachments makes the app's volumes' attached_machine_id agree with m's
// config.mounts: a mounted volume that is free (or already m's) is attached to
// m, and a volume attached to m that it no longer mounts is released. A volume
// another machine holds (checkMounts refuses such a new mount) is left with
// that machine, and a mount naming no volume of the app is ignored. Callers
// must hold s.mu.
func (e *appEntry) syncAttachments(m *flaps.Machine) {
	mounted := mountedVolumes(m)
	for volID, v := range e.volumes {
		holder := ""
		if v.AttachedMachine != nil {
			holder = *v.AttachedMachine
		}
		switch {
		case mounted[volID] && holder == "":
			machineID := m.ID
			v.AttachedMachine = &machineID
		case !mounted[volID] && holder == m.ID:
			v.AttachedMachine = nil
		}
	}
}

// markInitialized marks the volumes attached to m initialized once m is
// started: on Fly a volume gets its filesystem the first time a machine boots
// on it, and keeps it. Callers must hold s.mu.
func (e *appEntry) markInitialized(m *flaps.Machine) {
	if m.State != flaps.StateStarted {
		return
	}
	for _, v := range e.volumes {
		if v.AttachedMachine != nil && *v.AttachedMachine == m.ID {
			v.Initialized = true
		}
	}
}

// detachAll releases every volume attached to the machine. Callers must hold
// s.mu.
func (e *appEntry) detachAll(machineID string) {
	for _, v := range e.volumes {
		if v.AttachedMachine != nil && *v.AttachedMachine == machineID {
			v.AttachedMachine = nil
		}
	}
}

// lookup finds a machine without locking; callers must hold s.mu.
func (s *Store) lookup(app, id string) (*flaps.Machine, error) {
	e, ok := s.apps[app]
	if !ok {
		return nil, ErrAppNotFound
	}
	m, ok := e.machines[id]
	if !ok {
		return nil, ErrMachineNotFound
	}
	return m, nil
}

// cloneMachine deep-copies a machine so that stored and returned values never
// share mutable maps, slices, or pointers.
func cloneMachine(m *flaps.Machine) *flaps.Machine {
	c := *m
	if m.Config != nil {
		cfg := *m.Config
		cfg.Env = cloneStringMap(m.Config.Env)
		cfg.Metadata = cloneStringMap(m.Config.Metadata)
		cfg.Extra = m.Config.Extra.Clone()
		if m.Config.Guest != nil {
			g := *m.Config.Guest
			g.Extra = g.Extra.Clone()
			cfg.Guest = &g
		}
		if m.Config.Restart != nil {
			r := *m.Config.Restart
			r.Extra = r.Extra.Clone()
			cfg.Restart = &r
		}
		if m.Config.Services != nil {
			svcs := make([]flaps.Service, len(m.Config.Services))
			for i, svc := range m.Config.Services {
				svc.Ports = clonePorts(svc.Ports)
				svc.Extra = svc.Extra.Clone()
				svcs[i] = svc
			}
			cfg.Services = svcs
		}
		if m.Config.Mounts != nil {
			mounts := make([]flaps.MachineMount, len(m.Config.Mounts))
			for i, mt := range m.Config.Mounts {
				mt.Extra = mt.Extra.Clone()
				mounts[i] = mt
			}
			cfg.Mounts = mounts
		}
		c.Config = &cfg
	}
	if m.ImageRef != nil {
		ir := *m.ImageRef
		ir.Labels = cloneStringMap(m.ImageRef.Labels)
		c.ImageRef = &ir
	}
	if m.Versions != nil {
		c.Versions = append([]flaps.MachineVersion(nil), m.Versions...)
	}
	c.Events = slices.Clone(m.Events)
	for i, ev := range c.Events {
		if ev.Request == nil {
			continue
		}
		req := *ev.Request
		req.ExitEvent = clonePtr(req.ExitEvent)
		req.RestartCount = clonePtr(req.RestartCount)
		c.Events[i].Request = &req
	}
	if m.MinSecretsVersion != nil {
		v := *m.MinSecretsVersion
		c.MinSecretsVersion = &v
	}
	if m.Pending != nil {
		p := *m.Pending
		p.Launch = slices.Clone(p.Launch)
		p.Request.Config = cloneMachine(&flaps.Machine{Config: p.Request.Config}).Config
		if v := p.Request.MinSecretsVersion; v != nil {
			msv := *v
			p.Request.MinSecretsVersion = &msv
		}
		c.Pending = &p
	}
	return &c
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// clonePorts deep-copies a service's ports, including each port's Handlers
// slice and Extra members, so a returned machine never aliases the stored one's
// nested slices or maps.
func clonePorts(in []flaps.Port) []flaps.Port {
	if in == nil {
		return nil
	}
	out := make([]flaps.Port, len(in))
	for i, p := range in {
		if p.Handlers != nil {
			p.Handlers = append([]string(nil), p.Handlers...)
		}
		p.Extra = p.Extra.Clone()
		out[i] = p
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ---- volumes ----

// CreateVolume stores a volume under an app, keyed by its ID.
func (s *Store) CreateVolume(app string, v flaps.Volume) (flaps.Volume, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.Volume{}, ErrAppNotFound
	}
	v.HostStatus = s.effectiveHost(e.hosts[volumeHostKey(v.ID)])
	stored := cloneVolume(&v)
	e.volumes[v.ID] = stored
	return *cloneVolume(stored), nil
}

// ZonePolicy says which of an app's volumes a new volume must not share a zone
// with.
type ZonePolicy int

// The zone policies, after Fly's require_unique_zone / unique_zone_app_wide.
const (
	AnyZone           ZonePolicy = iota // no constraint: the first zone
	UniqueZoneForName                   // no other volume with the same name
	UniqueZoneAppWide                   // no other volume of the app
)

// CreateVolumeInZone stores a volume like CreateVolume, first placing it in the
// lowest-numbered zone ("local-1", "local-2", …) its policy allows. Zones never
// run out.
func (s *Store) CreateVolumeInZone(app string, v flaps.Volume, policy ZonePolicy) (flaps.Volume, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.Volume{}, ErrAppNotFound
	}
	taken := map[string]bool{}
	for _, other := range e.volumes {
		if policy == UniqueZoneAppWide || (policy == UniqueZoneForName && other.Name == v.Name) {
			taken[other.Zone] = true
		}
	}
	for n := 1; ; n++ {
		if zone := fmt.Sprintf("local-%d", n); !taken[zone] {
			v.Zone = zone
			break
		}
	}
	v.HostStatus = s.effectiveHost(e.hosts[volumeHostKey(v.ID)])
	stored := cloneVolume(&v)
	e.volumes[v.ID] = stored
	return *cloneVolume(stored), nil
}

// GetVolume returns a copy of a volume.
func (s *Store) GetVolume(app, id string) (flaps.Volume, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, err := s.lookupVolume(app, id)
	if err != nil {
		return flaps.Volume{}, err
	}
	return *cloneVolume(v), nil
}

// ListVolumes returns copies of every volume under an app, sorted by ID.
func (s *Store) ListVolumes(app string) ([]flaps.Volume, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return nil, ErrAppNotFound
	}
	out := make([]flaps.Volume, 0, len(e.volumes))
	for _, v := range e.volumes {
		out = append(out, *cloneVolume(v))
	}
	slices.SortFunc(out, func(a, b flaps.Volume) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// UpdateVolume applies fn to a stored volume and returns a copy. Like
// UpdateMachine, it keeps the volume's host_status.
func (s *Store) UpdateVolume(app, id string, fn func(v *flaps.Volume) error) (flaps.Volume, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.lookupVolume(app, id)
	if err != nil {
		return flaps.Volume{}, err
	}
	host := v.HostStatus
	if err := fn(v); err != nil {
		return flaps.Volume{}, err
	}
	v.HostStatus = host
	return *cloneVolume(v), nil
}

// DeleteVolume removes a volume and returns a copy of what was removed. A
// volume attached to a machine is refused with a *VolumeHeldError.
func (s *Store) DeleteVolume(app, id string) (flaps.Volume, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.lookupVolume(app, id)
	if err != nil {
		return flaps.Volume{}, err
	}
	if v.AttachedMachine != nil {
		return flaps.Volume{}, &VolumeHeldError{VolumeID: id, MachineID: *v.AttachedMachine}
	}
	out := *cloneVolume(v)
	delete(s.apps[app].volumes, id)
	delete(s.apps[app].hosts, volumeHostKey(id))
	return out, nil
}

// lookupVolume finds a volume without locking; callers must hold s.mu.
func (s *Store) lookupVolume(app, id string) (*flaps.Volume, error) {
	e, ok := s.apps[app]
	if !ok {
		return nil, ErrAppNotFound
	}
	v, ok := e.volumes[id]
	if !ok {
		return nil, ErrVolumeNotFound
	}
	return v, nil
}

func cloneVolume(v *flaps.Volume) *flaps.Volume {
	c := *v
	if v.AttachedMachine != nil {
		am := *v.AttachedMachine
		c.AttachedMachine = &am
	}
	return &c
}

// ---- volume snapshots ----

// CreateSnapshot records a snapshot of a volume, kept until expiresAt.
func (s *Store) CreateSnapshot(app, volumeID string, snap flaps.VolumeSnapshot, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.lookupVolume(app, volumeID); err != nil {
		return err
	}
	e := s.apps[app]
	if snap.RetentionDays != nil {
		days := *snap.RetentionDays
		snap.RetentionDays = &days
	}
	e.snapshots[snap.ID] = &storedSnapshot{snap: snap, volumeID: volumeID, expiresAt: expiresAt}
	return nil
}

// ListSnapshots returns a volume's snapshots that have not expired by now,
// oldest first, dropping the expired ones.
func (s *Store) ListSnapshots(app, volumeID string, now time.Time) ([]flaps.VolumeSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.lookupVolume(app, volumeID); err != nil {
		return nil, err
	}
	e := s.apps[app]
	e.pruneSnapshots(now)
	out := []flaps.VolumeSnapshot{}
	for _, st := range e.snapshots {
		if st.volumeID == volumeID {
			out = append(out, cloneSnapshot(st.snap))
		}
	}
	slices.SortFunc(out, func(a, b flaps.VolumeSnapshot) int {
		if c := strings.Compare(a.CreatedAt, b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// GetSnapshot returns one of the app's snapshots that has not expired by now,
// even if its volume is gone.
func (s *Store) GetSnapshot(app, snapshotID string, now time.Time) (flaps.VolumeSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.VolumeSnapshot{}, ErrAppNotFound
	}
	e.pruneSnapshots(now)
	st, ok := e.snapshots[snapshotID]
	if !ok {
		return flaps.VolumeSnapshot{}, ErrSnapshotNotFound
	}
	return cloneSnapshot(st.snap), nil
}

// pruneSnapshots drops the snapshots that expired by now. Callers must hold
// s.mu for writing.
func (e *appEntry) pruneSnapshots(now time.Time) {
	for id, st := range e.snapshots {
		if !now.Before(st.expiresAt) {
			delete(e.snapshots, id)
		}
	}
}

func cloneSnapshot(snap flaps.VolumeSnapshot) flaps.VolumeSnapshot {
	if snap.RetentionDays != nil {
		days := *snap.RetentionDays
		snap.RetentionDays = &days
	}
	return snap
}

// ---- secrets (apply-only: reads return a digest, never the value) ----
//
// The values themselves stay in memory, for backends that inject them into the
// workloads they run (SecretValues); no API response carries them and nothing
// writes them to disk.

// MoveSecretsVersion makes the secrets version grow by perSecond from now on,
// besides the one of each change, as Fly's does.
func (s *Store) MoveSecretsVersion(clk clock.Clock, perSecond float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secretsDrift = secretsDrift{clk: clk, start: clk.Now(), perSecond: perSecond}
}

// secretsDrift is the growth of the secrets version on its own since start:
// none, for the zero value.
type secretsDrift struct {
	clk       clock.Clock
	start     time.Time
	perSecond float64
}

func (d secretsDrift) elapsed() time.Duration {
	if d.clk == nil {
		return 0
	}
	return d.clk.Now().Sub(d.start)
}

func (d secretsDrift) now() uint64 { return uint64(d.elapsed().Seconds() * d.perSecond) }

// until is how long the growth takes to reach by, rounded up to a millisecond;
// ok is false if it never does, or not within the longest time.Duration.
func (d secretsDrift) until(by uint64) (wait time.Duration, ok bool) {
	ms := math.Ceil(float64(by) / d.perSecond * 1000) // +Inf if it does not grow
	if ms >= float64(math.MaxInt64/time.Millisecond) {
		return 0, false
	}
	return max(0, time.Duration(ms)*time.Millisecond-d.elapsed()), true
}

// secretsVersion is the secrets version now. As on Fly there is one for all
// apps: a change to any app's secrets moves it by one. Callers hold s.mu.
func (s *Store) secretsVersion() uint64 {
	return s.secretsWrites + s.secretsDrift.now()
}

// SecretsVersionIn returns how long the secrets version takes to reach version
// with no further change to any secrets, zero if it already has; ok is false if
// it never does.
func (s *Store) SecretsVersionIn(version uint64) (wait time.Duration, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if version <= s.secretsVersion() {
		return 0, true
	}
	return s.secretsDrift.until(version - s.secretsWrites)
}

// nextSecretsVersion is the version of a change to an app's secrets. Callers
// hold s.mu for writing.
func (s *Store) nextSecretsVersion() uint64 {
	s.secretsWrites++
	return s.secretsVersion()
}

// SetSecret records (or replaces) a secret under a new secrets version. It
// returns the stored metadata (never a value) and that version.
func (s *Store) SetSecret(app, name, value, now string) (flaps.AppSecret, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.AppSecret{}, 0, ErrAppNotFound
	}
	sec := e.setSecret(name, value, now)
	return *cloneSecret(sec), s.nextSecretsVersion(), nil
}

// setSecret stores one secret's metadata and value; callers hold s.mu and take
// the next version.
func (e *appEntry) setSecret(name, value, now string) *flaps.AppSecret {
	created := now
	if existing, ok := e.secrets[name]; ok && existing.CreatedAt != nil {
		created = *existing.CreatedAt
	}
	updated := now
	sec := &flaps.AppSecret{Name: name, Digest: secretDigest(value), CreatedAt: &created, UpdatedAt: &updated}
	e.secrets[name] = sec
	if e.secretValues == nil {
		e.secretValues = make(map[string]string)
	}
	e.secretValues[name] = value
	return sec
}

// secretDigest digests a value so a change is observable through the API
// without returning it.
func secretDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

// takeSecrets gives a machine whose version is new the secret values the app
// has now, or none with SkipSecrets. The version keeps them for as long as it
// lasts, as on Fly: however often it boots, secrets set later reach the
// machine only with its next version. Callers hold s.mu.
func (e *appEntry) takeSecrets(m *flaps.Machine) {
	if m.SkipSecrets {
		delete(e.versionSecrets, m.ID)
		return
	}
	if e.versionSecrets == nil {
		e.versionSecrets = make(map[string]map[string]string)
	}
	e.versionSecrets[m.ID] = maps.Clone(e.secretValues)
}

// SecretValues returns a copy of the secret values a machine's current version
// runs with — for a backend to inject into it.
func (s *Store) SecretValues(app, machineID string) (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, err := s.lookup(app, machineID); err != nil {
		return nil, err
	}
	return maps.Clone(s.apps[app].versionSecrets[machineID]), nil
}

// SecretsVersion returns the secrets version now, for an app that exists: the
// same for all of them.
func (s *Store) SecretsVersion(app string) (uint64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.apps[app]; !ok {
		return 0, ErrAppNotFound
	}
	return s.secretsVersion(), nil
}

// GetSecret returns a secret's metadata (never a value).
func (s *Store) GetSecret(app, name string) (flaps.AppSecret, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.AppSecret{}, ErrAppNotFound
	}
	sec, ok := e.secrets[name]
	if !ok {
		return flaps.AppSecret{}, ErrSecretNotFound
	}
	return *cloneSecret(sec), nil
}

// ListSecrets returns every secret's metadata (never values), sorted by name.
func (s *Store) ListSecrets(app string) ([]flaps.AppSecret, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return nil, ErrAppNotFound
	}
	out := make([]flaps.AppSecret, 0, len(e.secrets))
	for _, sec := range e.secrets {
		out = append(out, *cloneSecret(sec))
	}
	slices.SortFunc(out, func(a, b flaps.AppSecret) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// UpdateSecrets applies a batch atomically under one version bump: each name
// maps to the value to store, or to nil to delete that secret (deleting one
// that does not exist is a no-op). It returns every secret's metadata after the
// change, sorted by name, and the new version.
func (s *Store) UpdateSecrets(app string, values map[string]*string, now string) ([]flaps.AppSecret, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return nil, 0, ErrAppNotFound
	}
	for name, value := range values {
		if value == nil {
			delete(e.secrets, name)
			delete(e.secretValues, name)
			continue
		}
		e.setSecret(name, *value, now)
	}
	version := s.nextSecretsVersion()
	out := make([]flaps.AppSecret, 0, len(e.secrets))
	for _, sec := range e.secrets {
		out = append(out, *cloneSecret(sec))
	}
	slices.SortFunc(out, func(a, b flaps.AppSecret) int { return strings.Compare(a.Name, b.Name) })
	return out, version, nil
}

// DeleteSecret removes a secret and bumps the version, returning the new version.
func (s *Store) DeleteSecret(app, name string) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return 0, ErrAppNotFound
	}
	if _, ok := e.secrets[name]; !ok {
		return 0, ErrSecretNotFound
	}
	delete(e.secrets, name)
	delete(e.secretValues, name)
	return s.nextSecretsVersion(), nil
}

func cloneSecret(sec *flaps.AppSecret) *flaps.AppSecret {
	c := *sec
	if sec.CreatedAt != nil {
		v := *sec.CreatedAt
		c.CreatedAt = &v
	}
	if sec.UpdatedAt != nil {
		v := *sec.UpdatedAt
		c.UpdatedAt = &v
	}
	c.Value = nil // apply-only: never surface a value
	return &c
}

// ---- ip assignments ----

// AssignIP stores an IP assignment (keyed by IP).
func (s *Store) AssignIP(app string, ip flaps.IPAssignment) (flaps.IPAssignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.IPAssignment{}, ErrAppNotFound
	}
	stored := ip
	e.ips[ip.IP] = &stored
	return stored, nil
}

// ListIPs returns every IP assignment for an app, sorted by address.
func (s *Store) ListIPs(app string) ([]flaps.IPAssignment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return nil, ErrAppNotFound
	}
	out := make([]flaps.IPAssignment, 0, len(e.ips))
	for _, ip := range e.ips {
		out = append(out, *ip)
	}
	slices.SortFunc(out, func(a, b flaps.IPAssignment) int { return strings.Compare(a.IP, b.IP) })
	return out, nil
}

// DeleteIP removes an IP assignment.
func (s *Store) DeleteIP(app, ip string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return ErrAppNotFound
	}
	if _, ok := e.ips[ip]; !ok {
		return ErrIPNotFound
	}
	delete(e.ips, ip)
	return nil
}

// ---- certificates ----

// SetCertificate stores (or replaces) a certificate, keyed by hostname.
func (s *Store) SetCertificate(app string, cert flaps.CertificateDetailResponse) (flaps.CertificateDetailResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.CertificateDetailResponse{}, ErrAppNotFound
	}
	stored := cloneCertificate(cert)
	e.certs[cert.Hostname] = &stored
	return cloneCertificate(stored), nil
}

// cloneCertificate deep-copies a certificate: its entries, and each entry's
// issued list, are slices. An empty list stays empty, not nil.
func cloneCertificate(c flaps.CertificateDetailResponse) flaps.CertificateDetailResponse {
	c.Certificates = slices.Clone(c.Certificates)
	for i := range c.Certificates {
		c.Certificates[i].Issued = slices.Clone(c.Certificates[i].Issued)
	}
	return c
}

// GetCertificate returns a certificate by hostname.
func (s *Store) GetCertificate(app, hostname string) (flaps.CertificateDetailResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return flaps.CertificateDetailResponse{}, ErrAppNotFound
	}
	c, ok := e.certs[hostname]
	if !ok {
		return flaps.CertificateDetailResponse{}, ErrCertNotFound
	}
	return cloneCertificate(*c), nil
}

// ListCertificates returns every certificate for an app, sorted by hostname.
func (s *Store) ListCertificates(app string) ([]flaps.CertificateDetailResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return nil, ErrAppNotFound
	}
	out := make([]flaps.CertificateDetailResponse, 0, len(e.certs))
	for _, c := range e.certs {
		out = append(out, cloneCertificate(*c))
	}
	slices.SortFunc(out, func(a, b flaps.CertificateDetailResponse) int { return strings.Compare(a.Hostname, b.Hostname) })
	return out, nil
}

// AppForHostname returns the app that has a certificate for hostname, as Fly's
// proxy routes a custom domain to the app holding its certificate.
func (s *Store) AppForHostname(hostname string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for name, e := range s.apps {
		if _, ok := e.certs[hostname]; ok {
			return name, true
		}
	}
	return "", false
}

// DeleteCertificate removes a certificate by hostname.
func (s *Store) DeleteCertificate(app, hostname string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return ErrAppNotFound
	}
	if _, ok := e.certs[hostname]; !ok {
		return ErrCertNotFound
	}
	delete(e.certs, hostname)
	return nil
}

// ---- org-scoped listing ----

// ListMachinesByOrg returns an overview of every machine across the apps the
// org slug owns, sorted by ID.
func (s *Store) ListMachinesByOrg(org string) []flaps.OrgMachine {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []flaps.OrgMachine{}
	for _, e := range s.apps {
		if e.app.Organization.Slug != org {
			continue
		}
		for _, m := range e.machines {
			out = append(out, orgMachine(e.app.Name, cloneMachine(m)))
		}
	}
	slices.SortFunc(out, func(a, b flaps.OrgMachine) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// orgMachine builds the overview of a machine (a copy the caller owns).
func orgMachine(app string, m *flaps.Machine) flaps.OrgMachine {
	om := flaps.OrgMachine{
		ID:        m.ID,
		Name:      m.Name,
		AppName:   app,
		State:     m.State,
		Region:    m.Region,
		PrivateIP: m.PrivateIP,
		Version:   m.InstanceID,
		CreatedAt: m.CreatedAt,
		UpdatedAt: m.UpdatedAt,
	}
	if m.Config != nil {
		om.Config = &flaps.MachineOverviewConfig{Image: m.Config.Image, Guest: m.Config.Guest, Metadata: m.Config.Metadata}
	}
	return om
}

// ListVolumesByOrg returns every volume across the apps the org slug owns,
// with its app's name, sorted by ID.
func (s *Store) ListVolumesByOrg(org string) []flaps.OrgVolume {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []flaps.OrgVolume{}
	for _, e := range s.apps {
		if e.app.Organization.Slug != org {
			continue
		}
		for _, v := range e.volumes {
			out = append(out, flaps.OrgVolume{Volume: *cloneVolume(v), AppName: e.app.Name})
		}
	}
	slices.SortFunc(out, func(a, b flaps.OrgVolume) int { return strings.Compare(a.ID, b.ID) })
	return out
}
