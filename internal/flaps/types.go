// Package flaps defines the wire types for the subset of the Fly.io Machines
// API ("flaps") that mudflaps emulates.
//
// The conformance oracle for these shapes is github.com/superfly/fly-go
// (machine_types.go, volume_types.go, flaps/flaps.go, flaps/flaps_machines.go,
// flaps/flaps_machines_wait.go) together with the published OpenAPI document at
// https://docs.fly.io/api/machines/openapi.json. mudflaps deliberately does not
// import fly-go so that the build stays self-contained and offline; instead the
// JSON struct tags below are hand-mirrored against it. Those tags are the
// contract: a client such as fly-go must be able to marshal into and unmarshal
// out of these types unchanged, so the tags (instance_id, metadata, config, and
// so on) must match the real wire format exactly.
package flaps

import (
	"encoding/json"
	"strings"
	"time"
)

// MachineState is the lifecycle state of a machine. Fly models three groups of
// states: persistent resting states, transient in-flight states, and terminal
// states a machine never leaves.
type MachineState string

// Persistent states: a machine rests in one of these until acted upon.
const (
	StateCreated   MachineState = "created"
	StateStarted   MachineState = "started"
	StateStopped   MachineState = "stopped"
	StateSuspended MachineState = "suspended"
	StateFailed    MachineState = "failed"
)

// UnpullableImage is a sentinel image reference. A machine whose config.image is
// this value (with or without a `:tag` or `@digest`) never reaches `started`:
// its boot transition settles into StateFailed instead, modeling a machine that
// flaps accepted but that could not pull its image at boot ("Unable to pull
// image, not found, canceling deploy" — a common real-world deploy failure).
//
// Real flaps has no such magic value; mudflaps models the Machines-API *state*
// layer, not an image registry, so a boot-time pull failure can't arise on its
// own. This sentinel is the injection point that lets a Machines-API client
// (e.g. an IaC applier that polls .../wait for `started`) exercise its
// deploy-failure path offline and deterministically. See issue #61.
const UnpullableImage = "mudflaps/unpullable"

// FailsToBoot reports whether a machine with this config should settle into
// StateFailed rather than StateStarted on its next boot transition — i.e. its
// image is the UnpullableImage sentinel (bare, or with a `:tag`/`@digest`).
// Safe on a nil receiver.
func (c *MachineConfig) FailsToBoot() bool {
	if c == nil {
		return false
	}
	img := c.Image
	return img == UnpullableImage ||
		strings.HasPrefix(img, UnpullableImage+":") ||
		strings.HasPrefix(img, UnpullableImage+"@")
}

// Transient states: a machine passes through these while an operation runs.
const (
	StateCreating   MachineState = "creating"
	StateStarting   MachineState = "starting"
	StateStopping   MachineState = "stopping"
	StateRestarting MachineState = "restarting"
	StateSuspending MachineState = "suspending"
	StateUpdating   MachineState = "updating"
	StateReplacing  MachineState = "replacing"
	StateDestroying MachineState = "destroying"
)

// Terminal states: a machine never leaves these.
const (
	StateDestroyed MachineState = "destroyed"
	StateReplaced  MachineState = "replaced"
)

// Machine is a single Fly machine.
type Machine struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	State      MachineState   `json:"state"`
	Region     string         `json:"region"`
	InstanceID string         `json:"instance_id"`
	PrivateIP  string         `json:"private_ip,omitempty"`
	Config     *MachineConfig `json:"config,omitempty"`
	ImageRef   *ImageRef      `json:"image_ref,omitempty"`
	CreatedAt  string         `json:"created_at"`
	UpdatedAt  string         `json:"updated_at"`

	// Versions records the instance-ID history for this machine. It is an
	// internal bookkeeping field used to model version churn (an update mints a
	// new instance_id and marks the prior version replaced) and is not part of
	// the wire contract.
	Versions []MachineVersion `json:"-"`

	// Cordoned tracks whether the machine is cordoned (excluded from proxy
	// routing). Surfaced to match fly-go's Machine, which emits `cordoned`;
	// real networking isn't modeled.
	Cordoned bool `json:"cordoned"`

	// HostStatus is the health of the host the machine runs on (see
	// HostStatusOK). When it is not "ok" the config cannot be fully read, so
	// it is answered as IncompleteConfig instead of Config (see MarshalJSON).
	HostStatus       HostStatus     `json:"host_status,omitempty"`
	IncompleteConfig *MachineConfig `json:"incomplete_config,omitempty"`

	// Version is the same value as InstanceID (the spec deprecates the
	// latter); MarshalJSON fills it in.
	Version string `json:"version,omitempty"`
	// LeaseNonce is set only on the create response of a machine created with
	// lease_ttl: the nonce of the lease taken on it.
	LeaseNonce string `json:"nonce,omitempty"`
	// Checks reports the health checks the config defines; MarshalJSON
	// derives them from the config and state (see checks.go).
	Checks []CheckStatus `json:"checks,omitempty"`
	// Events is the machine's recent history, newest first (see AddEvent).
	Events []MachineEvent `json:"events,omitempty"`

	// MinSecretsVersion and SkipSecrets come from the create or update request
	// and say which app secrets the machine's version runs with (see the
	// store's SecretValues). Internal: not part of the wire contract.
	MinSecretsVersion *uint64 `json:"-"`
	SkipSecrets       bool    `json:"-"`

	// Pending is an update accepted but not promoted yet: until then the
	// machine keeps its version and config (see the server's
	// UpdatePromoteDelay). Internal.
	Pending *PendingUpdate `json:"-"`

	// SettleDelay is how long after its creation a machine created with
	// skip_launch moves from created to stopped, before which it cannot be
	// started, or nil if it stays created (see the server's
	// CreatedSettleDelay). Internal.
	SettleDelay *time.Duration `json:"-"`
}

// PendingUpdate is an update waiting to be promoted: the version it makes, the
// request it applies, and the machine's state when it arrived.
type PendingUpdate struct {
	InstanceID string
	Request    CreateMachineRequest
	From       MachineState
	// Launch are the events the version starts with, oldest first.
	Launch []MachineEvent
}

// HostStatus is the health of the host behind a machine or volume.
type HostStatus string

// The HostStatus values the Machines API defines.
const (
	HostStatusOK          HostStatus = "ok"
	HostStatusUnknown     HostStatus = "unknown"
	HostStatusUnreachable HostStatus = "unreachable"
)

// Valid reports whether h is one of the defined host statuses.
func (h HostStatus) Valid() bool {
	return h == HostStatusOK || h == HostStatusUnknown || h == HostStatusUnreachable
}

// MarshalJSON encodes a machine as flaps does: version mirrors instance_id,
// checks come from the config, only the newest MaxInlineEvents events of its
// version are carried, and while its host status is set and not "ok" the config
// is answered as incomplete_config and config is left out.
func (m Machine) MarshalJSON() ([]byte, error) {
	type machine Machine
	m.Version = m.InstanceID
	m.Checks = checkStatuses(m.Config, m.State, m.UpdatedAt)
	events := m.VersionEvents()
	m.Events = events[:min(len(events), MaxInlineEvents)]
	if m.HostStatus != "" && m.HostStatus != HostStatusOK && m.Config != nil {
		m.IncompleteConfig, m.Config = m.Config, nil
	}
	return json.Marshal(machine(m))
}

// SetState writes a state onto the machine, keeping its current version's entry
// in step.
func (m *Machine) SetState(state MachineState) {
	m.State = state
	if n := len(m.Versions); n > 0 {
		m.Versions[n-1].State = state
	}
}

// MachineVersion is one entry in a machine's instance-ID history.
type MachineVersion struct {
	InstanceID string       `json:"instance_id"`
	State      MachineState `json:"state"`
}

// MachineConfig is the desired configuration of a machine. Only the fields
// mudflaps acts on are modelled; every other member a client sends (files,
// init, stop_config, checks, …) is kept in Extra and written back unchanged.
// The nested config types below do the same.
type MachineConfig struct {
	Image    string            `json:"image,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Guest    *MachineGuest     `json:"guest,omitempty"`
	Services []Service         `json:"services,omitempty"`
	Restart  *Restart          `json:"restart,omitempty"`
	Mounts   []MachineMount    `json:"mounts,omitempty"`

	// Extra holds the config members not modelled above.
	Extra Extra `json:"-"`
}

// MachineMount attaches a volume to a machine at a path. Field names mirror
// fly-go's MachineMount so a create body round-trips through GET unchanged —
// without this, mounts would be dropped on unmarshal and a mounting machine
// would look drifted on every reconcile.
type MachineMount struct {
	Volume                 string `json:"volume,omitempty"`
	Path                   string `json:"path,omitempty"`
	Name                   string `json:"name,omitempty"`
	Encrypted              bool   `json:"encrypted,omitempty"`
	SizeGb                 int    `json:"size_gb,omitempty"`
	SizeGbLimit            int    `json:"size_gb_limit,omitempty"`
	AddSizeGb              int    `json:"add_size_gb,omitempty"`
	ExtendThresholdPercent int    `json:"extend_threshold_percent,omitempty"`

	// Extra holds the mount members not modelled above.
	Extra Extra `json:"-"`
}

// MachineGuest is the resource allocation for a machine.
type MachineGuest struct {
	CPUKind  string `json:"cpu_kind,omitempty"`
	CPUs     int    `json:"cpus,omitempty"`
	MemoryMB int    `json:"memory_mb,omitempty"`

	// Extra holds the guest members not modelled above (gpus, kernel_args, …).
	Extra Extra `json:"-"`
}

// Service is a single exposed service on a machine.
type Service struct {
	Protocol     string `json:"protocol,omitempty"`
	InternalPort int    `json:"internal_port,omitempty"`
	Ports        []Port `json:"ports,omitempty"`

	// Extra holds the service members not modelled above (autostop,
	// autostart, min_machines_running, checks, concurrency, …). autostop
	// is stored in the form the client sent and answered like real flaps
	// (see Service.MarshalJSON).
	Extra Extra `json:"-"`
}

// Port is a published port on a service.
type Port struct {
	Port     int      `json:"port,omitempty"`
	Handlers []string `json:"handlers,omitempty"`

	// Extra holds the port members not modelled above (force_https,
	// tls_options, http_options, start_port, end_port, …).
	Extra Extra `json:"-"`
}

// Restart is a machine's restart policy.
type Restart struct {
	Policy     string `json:"policy,omitempty"`
	MaxRetries int    `json:"max_retries,omitempty"`

	// Extra holds the restart members not modelled above.
	Extra Extra `json:"-"`
}

// ImageRef describes the resolved image backing a machine.
type ImageRef struct {
	Registry   string            `json:"registry,omitempty"`
	Repository string            `json:"repository,omitempty"`
	Tag        string            `json:"tag,omitempty"`
	Digest     string            `json:"digest,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

// CreateMachineRequest is the body of POST /v1/apps/{app}/machines. It is also
// used for updates (POST /v1/apps/{app}/machines/{id}).
type CreateMachineRequest struct {
	Name       string         `json:"name,omitempty"`
	Region     string         `json:"region,omitempty"`
	Config     *MachineConfig `json:"config,omitempty"`
	SkipLaunch bool           `json:"skip_launch,omitempty"`
	LeaseNonce string         `json:"lease_nonce,omitempty"`
	// LeaseTTL (seconds), on create, takes a lease on the new machine and
	// returns its nonce in the response.
	LeaseTTL int `json:"lease_ttl,omitempty"`
	// CurrentVersion, on update, rejects the update with 409 unless it is
	// still the machine's version.
	CurrentVersion string `json:"current_version,omitempty"`
	// MinSecretsVersion is the lowest app secrets version the machine may run
	// with; SkipSecrets runs it without the app's secrets.
	MinSecretsVersion *uint64 `json:"min_secrets_version,omitempty"`
	SkipSecrets       bool    `json:"skip_secrets,omitempty"`
}

// App is a Fly application as exposed by flaps (the spec's App schema; fly-go's
// flaps.App).
type App struct {
	ID                string              `json:"id"`
	Name              string              `json:"name"`
	InternalNumericID int64               `json:"internal_numeric_id"`
	Organization      AppOrganizationInfo `json:"organization"`
	Status            string              `json:"status"`
	// Network is the name of the organization's private network the app is
	// attached to; NetworkCIDR is that network's IPv6 range.
	Network     string `json:"network"`
	NetworkCIDR string `json:"network_cidr"`
	// MachineCount and VolumeCount are computed when the app is read.
	MachineCount int `json:"machine_count"`
	VolumeCount  int `json:"volume_count"`
}

// AppOrganizationInfo identifies the organization that owns an app.
type AppOrganizationInfo struct {
	Name              string `json:"name"`
	Slug              string `json:"slug"`
	InternalNumericID int64  `json:"internal_numeric_id"`
}

// CreateAppRequest is the body of POST /v1/apps. Name is the spec's field;
// AppName is the older spelling, still accepted.
type CreateAppRequest struct {
	Name    string `json:"name,omitempty"`
	AppName string `json:"app_name,omitempty"`
	OrgSlug string `json:"org_slug,omitempty"`
	// Network names the organization's private network to attach the app to;
	// empty or "default" selects the default network.
	Network string `json:"network,omitempty"`
	// EnableSubdomains requests a wildcard certificate on Fly. mudflaps
	// accepts it without modeling the certificate.
	EnableSubdomains bool `json:"enable_subdomains,omitempty"`
	// IdempotencyKey makes a retried create return the app the first request
	// created instead of failing on its own name.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// ListAppsResponse is the body of GET /v1/apps.
type ListAppsResponse struct {
	Apps []App `json:"apps"`
	// NextCursor is set while more apps remain (only with ?limit=).
	NextCursor string `json:"next_cursor,omitempty"`
	// TotalApps counts the matching apps across all pages.
	TotalApps int `json:"total_apps"`
}

// MachineLease is the envelope returned by the lease endpoints.
type MachineLease struct {
	Status  string            `json:"status"`
	Code    string            `json:"code,omitempty"`
	Message string            `json:"message,omitempty"`
	Data    *MachineLeaseData `json:"data,omitempty"`
}

// MachineLeaseData is the lease itself: an owner holds it via a nonce until it
// expires.
type MachineLeaseData struct {
	Nonce     string `json:"nonce"`
	ExpiresAt int64  `json:"expires_at"`
	Owner     string `json:"owner,omitempty"`
	Version   string `json:"version,omitempty"`
}

// AcquireLeaseRequest is the body of POST .../lease.
type AcquireLeaseRequest struct {
	TTL         int    `json:"ttl,omitempty"`
	Description string `json:"description,omitempty"`
}

// WaitResponse is returned by a successful GET .../wait: the state the wait
// ended in, and the machine's newest event and version then. A machine that is
// gone has neither.
type WaitResponse struct {
	OK      bool         `json:"ok"`
	State   MachineState `json:"state,omitempty"`
	EventID string       `json:"event_id,omitempty"`
	Version string       `json:"version,omitempty"`
}

// MachineStartResponse is returned by POST .../start, matching fly-go.
type MachineStartResponse struct {
	Message       string `json:"message,omitempty"`
	Status        string `json:"status,omitempty"`
	PreviousState string `json:"previous_state,omitempty"`
}

// IPAssignment is an allocated IP address. Fields mirror fly-go; created_at is
// a string here (marshals to the same RFC3339 a time.Time would).
type IPAssignment struct {
	IP          string `json:"ip"`
	Region      string `json:"region"`
	ServiceName string `json:"service_name"`
	Shared      bool   `json:"shared"`
	CreatedAt   string `json:"created_at"`
}

// ListIPAssignmentsResponse is the GET .../ip_assignments response.
type ListIPAssignmentsResponse struct {
	IPs []IPAssignment `json:"ips"`
}

// AssignIPRequest is the body of POST .../ip_assignments.
type AssignIPRequest struct {
	Type         string `json:"type"`
	Region       string `json:"region"`
	Organization string `json:"org_slug"`
	Network      string `json:"network"`
	ServiceName  string `json:"service_name"`
}

// CreateCertificateRequest is the body of POST .../certificates.
type CreateCertificateRequest struct {
	Hostname string `json:"hostname"`
}

// CertificateSummary is one entry in the certificates list.
type CertificateSummary struct {
	Hostname          string `json:"hostname"`
	Status            string `json:"status"`
	Configured        bool   `json:"configured"`
	AcmeRequested     bool   `json:"acme_requested"`
	HasFlyCertificate bool   `json:"has_fly_certificate"`
}

// ListCertificatesResponse is the GET .../certificates response.
type ListCertificatesResponse struct {
	Certificates []CertificateSummary `json:"certificates"`
	// NextCursor is set while more certificates remain.
	NextCursor string `json:"next_cursor,omitempty"`
	// TotalCount counts the matching certificates across all pages.
	TotalCount int `json:"total_count"`
}

// Certificate statuses, at the top of a certificate and on each of its
// entries: an ACME certificate waits for its DNS to validate, then is active.
const (
	CertificatePendingValidation = "pending_validation"
	CertificateActive            = "active"
)

// CertificateDetailResponse is the GET/POST .../certificates[/{hostname}]
// response. mudflaps models the shape, not real ACME issuance: when it issues
// certificates, it does so after a delay, without validating DNS.
type CertificateDetailResponse struct {
	Hostname      string `json:"hostname"`
	Configured    bool   `json:"configured"`
	AcmeRequested bool   `json:"acme_requested"`
	Status        string `json:"status"`
	// Certificates are the certificates the hostname has: none while its
	// ACME certificate is pending.
	Certificates []CertificateDetail `json:"certificates"`

	// RequestedAt is when the ACME certificate was requested; its issuance is
	// measured from it. Internal: not part of the wire contract.
	RequestedAt time.Time `json:"-"`
	// IssueDelay is how long after RequestedAt it is issued, or nil if it
	// never is. Internal too.
	IssueDelay *time.Duration `json:"-"`
}

// CertificateDetail is one certificate of a hostname: Fly's own (source
// "fly", from ACME) or one uploaded ("custom").
type CertificateDetail struct {
	Source    string           `json:"source"`
	Status    string           `json:"status"`
	CreatedAt string           `json:"created_at,omitempty"`
	ExpiresAt string           `json:"expires_at,omitempty"`
	Issuer    string           `json:"issuer,omitempty"`
	Issued    []IssuedCertInfo `json:"issued"`
}

// IssuedCertInfo is one key type a certificate was issued with.
type IssuedCertInfo struct {
	Type                 string `json:"type"`
	ExpiresAt            string `json:"expires_at"`
	CertificateAuthority string `json:"certificate_authority,omitempty"`
}

// AppSecret is a secret's metadata. Reads never carry the value (`value` is
// null); the answer of a bulk POST .../secrets carries the values it set.
type AppSecret struct {
	Name      string  `json:"name"`
	Value     *string `json:"value,omitempty"`
	Digest    string  `json:"digest,omitempty"`
	UpdatedAt *string `json:"updated_at,omitempty"`
	CreatedAt *string `json:"created_at,omitempty"`
}

// ListAppSecretsResp is the GET .../secrets response.
type ListAppSecretsResp struct {
	Secrets []AppSecret `json:"secrets"`
}

// SetAppSecretRequest is the body of POST .../secrets/{name}.
type SetAppSecretRequest struct {
	Value string `json:"value"`
}

// SetAppSecretResp is the POST .../secrets/{name} response.
type SetAppSecretResp struct {
	AppSecret
	Version uint64 `json:"version"`
}

// UpdateAppSecretsRequest is the body of POST .../secrets: secrets to set by
// name, where a null value deletes that secret.
type UpdateAppSecretsRequest struct {
	Values map[string]*string `json:"values"`
}

// UpdateAppSecretsResp is the POST .../secrets response: the secrets the call
// named (those it set with their values, as on Fly) and the single new
// secrets version, which Fly sends twice, as version and Version.
type UpdateAppSecretsResp struct {
	Secrets      []AppSecret `json:"secrets"`
	Version      uint64      `json:"version"`
	VersionAgain uint64      `json:"Version"`
}

// DeleteAppSecretResp is the DELETE .../secrets/{name} response.
type DeleteAppSecretResp struct {
	Version uint64 `json:"version"`
}

// Volume is a Fly volume. Field names mirror fly-go's Volume; created_at is a
// string here (marshals to the same RFC3339 a time.Time would).
type Volume struct {
	ID                 string  `json:"id"`
	Name               string  `json:"name"`
	State              string  `json:"state"`
	SizeGb             int     `json:"size_gb"`
	Region             string  `json:"region"`
	Zone               string  `json:"zone"`
	Encrypted          bool    `json:"encrypted"`
	AttachedMachine    *string `json:"attached_machine_id"`
	AttachedAllocation *string `json:"attached_alloc_id"`
	SnapshotRetention  int     `json:"snapshot_retention"`
	AutoBackupEnabled  bool    `json:"auto_backup_enabled"`
	CreatedAt          string  `json:"created_at"`
	// HostStatus is the health of the host holding the volume.
	HostStatus HostStatus `json:"host_status,omitempty"`

	// Initialized says the volume has a filesystem: a machine has started
	// with it attached, or it was restored from a snapshot. Fly refuses to
	// snapshot a volume attached to a machine that never started on it.
	// Internal: not part of the wire contract.
	Initialized bool `json:"-"`
}

// Volume defaults Fly applies when a create request leaves them out.
const (
	DefaultSnapshotRetention = 5
	DefaultAutoBackupEnabled = true
)

// CreateVolumeRequest is the body of POST .../volumes.
type CreateVolumeRequest struct {
	Name      string `json:"name"`
	Region    string `json:"region"`
	SizeGb    *int   `json:"size_gb"`
	Encrypted *bool  `json:"encrypted"`
	// SnapshotRetention is in days (default DefaultSnapshotRetention);
	// AutoBackupEnabled turns daily snapshots on (default true).
	SnapshotRetention *int  `json:"snapshot_retention"`
	AutoBackupEnabled *bool `json:"auto_backup_enabled"`
	// RequireUniqueZone (default true) places the volume in a zone no other
	// volume of the app with the same name uses; with UniqueZoneAppWide, no
	// other volume of the app at all.
	RequireUniqueZone *bool `json:"require_unique_zone"`
	UniqueZoneAppWide *bool `json:"unique_zone_app_wide"`
	// SnapshotID restores the new volume from one of the app's snapshots.
	SnapshotID *string `json:"snapshot_id"`
}

// VolumeSnapshot is one snapshot of a volume (fly-go's VolumeSnapshot).
// created_at is a string here (marshals to the same RFC3339 a time.Time
// would).
type VolumeSnapshot struct {
	ID            string `json:"id"`
	Size          int    `json:"size"`
	VolumeSize    int    `json:"volume_size"`
	Digest        string `json:"digest"`
	CreatedAt     string `json:"created_at"`
	Status        string `json:"status"`
	RetentionDays *int   `json:"retention_days"`
	// State is always null in Fly's list; the phase is in Status.
	State *string `json:"state"`

	// Delay is how long the list shows the snapshot being taken (see the
	// server's snapshotPhases). Internal.
	Delay time.Duration `json:"-"`
}

// CreateVolumeSnapshotResponse is what Fly answers to POST
// .../volumes/{vol}/snapshots, a body the spec does not document and fly-go
// ignores: the backup record of the snapshot it starts. graph_id is the
// snapshot's ID, the one GET .../snapshots lists.
type CreateVolumeSnapshotResponse struct {
	Msg VolumeBackupMsg `json:"Msg"`
}

// VolumeBackupMsg wraps the backup record of CreateVolumeSnapshotResponse.
type VolumeBackupMsg struct {
	Backup VolumeBackup `json:"backup"`
}

// VolumeBackup is the backup record of a snapshot being taken. Its numbers are
// strings, as Fly sends them.
type VolumeBackup struct {
	ID              string  `json:"id"`
	AppID           string  `json:"app_id"`
	VolumeID        string  `json:"volume_id"`
	State           string  `json:"state"`
	Type            string  `json:"type"`
	Message         string  `json:"message"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	FinishedAt      *string `json:"finished_at"`
	GraphID         string  `json:"graph_id"`
	SizeBytes       string  `json:"size_bytes"`
	RetentionDays   string  `json:"retention_days"`
	Digest          string  `json:"digest"`
	VolumeSizeBytes string  `json:"volume_size_bytes"`
}

// ExtendVolumeRequest is the body of PUT .../volumes/{vol}/extend.
type ExtendVolumeRequest struct {
	SizeGb int `json:"size_gb"`
}

// ExtendVolumeResponse is the PUT .../volumes/{vol}/extend response.
type ExtendVolumeResponse struct {
	Volume       Volume `json:"volume"`
	NeedsRestart bool   `json:"needs_restart"`
}

// UpdateVolumeRequest is the body of PUT .../volumes/{vol}.
type UpdateVolumeRequest struct {
	SnapshotRetention *int  `json:"snapshot_retention"`
	AutoBackupEnabled *bool `json:"auto_backup_enabled"`
}

// OrgMachine is one machine in an organization-wide listing: an overview with
// the app it belongs to and a reduced config.
type OrgMachine struct {
	ID        string                 `json:"id"`
	Name      string                 `json:"name"`
	AppName   string                 `json:"app_name"`
	State     MachineState           `json:"state"`
	Region    string                 `json:"region"`
	PrivateIP string                 `json:"private_ip,omitempty"`
	Version   string                 `json:"version"`
	CreatedAt string                 `json:"created_at"`
	UpdatedAt string                 `json:"updated_at"`
	Config    *MachineOverviewConfig `json:"config,omitempty"`
}

// MachineOverviewConfig is the part of a machine config an overview shows.
type MachineOverviewConfig struct {
	Image    string            `json:"image,omitempty"`
	Guest    *MachineGuest     `json:"guest,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// OrgMachinesResponse is the GET /v1/orgs/{org}/machines response.
type OrgMachinesResponse struct {
	Machines      []OrgMachine `json:"machines"`
	NextCursor    string       `json:"next_cursor,omitempty"`
	LastMachineID string       `json:"last_machine_id,omitempty"`
	LastUpdatedAt string       `json:"last_updated_at,omitempty"`
	ErrorRegions  []string     `json:"error_regions"`
}

// OrgVolume is one volume in an organization-wide listing.
type OrgVolume struct {
	Volume
	AppName string `json:"app_name"`
}

// OrgVolumesResponse is the GET /v1/orgs/{org}/volumes response.
type OrgVolumesResponse struct {
	Volumes      []OrgVolume `json:"volumes"`
	NextCursor   string      `json:"next_cursor,omitempty"`
	LastVolumeID string      `json:"last_volume_id,omitempty"`
}

// Region is a Fly region. The capitalized JSON tags on RegionData match fly-go's
// GetRegions response exactly (they are the wire contract).
type Region struct {
	Code             string  `json:"code"`
	Name             string  `json:"name"`
	Latitude         float32 `json:"latitude,omitempty"`
	Longitude        float32 `json:"longitude,omitempty"`
	GatewayAvailable bool    `json:"gateway_available,omitempty"`
	// Deprecated regions take no new machines or volumes.
	Deprecated bool `json:"deprecated"`
}

// RegionData is the GET /v1/platform/regions response.
type RegionData struct {
	Regions []Region `json:"Regions"`
	Nearest string   `json:"Nearest,omitempty"`
}

// StopMachineInput is the optional body of POST .../stop. Timeout is a duration
// string ("0s", "10s") to match fly-go, whose Timeout is a Duration that
// marshals as a string and is sent on every Stop call, zero when it is not set.
type StopMachineInput struct {
	Signal  string `json:"signal,omitempty"`
	Timeout string `json:"timeout,omitempty"`
}

// StopOptions is how a stop or a restart ends a machine's process: with Signal,
// killing it if it is still there after Timeout. An empty member leaves it to
// config.stop_config.
type StopOptions struct {
	Signal  string
	Timeout time.Duration
}

// SignalRequest is the body of POST .../signal. The signal names mirror the
// Machines API enum (SIGTERM, SIGKILL, …). mudflaps validates the name; a
// backend that runs the machine delivers the signal.
type SignalRequest struct {
	Signal string `json:"signal"`
}

// MachineExecRequest is the body of POST .../exec. `cmd` is the deprecated
// single-string form; `command` is the argv form. mudflaps cannot actually run
// a command, so it returns a deterministic ExecResponse.
type MachineExecRequest struct {
	Cmd       string   `json:"cmd,omitempty"`
	Command   []string `json:"command,omitempty"`
	Container string   `json:"container,omitempty"`
	Stdin     string   `json:"stdin,omitempty"`
	Timeout   int      `json:"timeout,omitempty"`
}

// CommandLine returns the requested command as one string: Cmd when set,
// otherwise Command joined with spaces. An empty result means the request names
// no command.
func (r MachineExecRequest) CommandLine() string {
	if r.Cmd != "" {
		return r.Cmd
	}
	return strings.Join(r.Command, " ")
}

// ExecResponse is the result of POST .../exec (fly-go flydv1.ExecResponse).
type ExecResponse struct {
	ExitCode   int    `json:"exit_code"`
	ExitSignal int    `json:"exit_signal"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
}

// ListenSocket is one socket a process listens on (part of ProcessStat).
type ListenSocket struct {
	Address string `json:"address"`
	Proto   string `json:"proto"`
}

// ProcessStat is one row of GET .../ps. mudflaps returns a deterministic set —
// it does not run real processes.
type ProcessStat struct {
	Command       string         `json:"command"`
	CPU           int            `json:"cpu"`
	Directory     string         `json:"directory"`
	ListenSockets []ListenSocket `json:"listen_sockets"`
	PID           int            `json:"pid"`
	RSS           int            `json:"rss"`
	Rtime         int            `json:"rtime"`
	Stime         int            `json:"stime"`
}

// ErrorStatus is the machine-readable classification some flaps errors carry
// in their `status` member: a word from the spec's main.statusCode enum, never
// the HTTP status code. Most errors carry none.
type ErrorStatus string

// The ErrorStatus values the Machines API defines.
const (
	ErrorStatusUnknown                 ErrorStatus = "unknown"
	ErrorStatusInsufficientCapacity    ErrorStatus = "insufficient_capacity"
	ErrorStatusVolumePlacementCapacity ErrorStatus = "volume_placement_capacity"
	ErrorStatusNameTaken               ErrorStatus = "name_taken"
)

// NameTakenMessage is the error text flaps sends with ErrorStatusNameTaken;
// older clients match on it.
const NameTakenMessage = "Name has already been taken"

// ErrorResponse is the JSON body mudflaps returns for any non-2xx status, as
// flaps does: an "error" message and, only for a classified failure, a status
// word.
type ErrorResponse struct {
	Error  string      `json:"error"`
	Status ErrorStatus `json:"status,omitempty"`
}
