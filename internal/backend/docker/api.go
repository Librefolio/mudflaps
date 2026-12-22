package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ---- networks ----

// Network is one entry of GET /networks, or GET /networks/{id}, which also
// lists the containers attached (by ID).
type Network struct {
	ID         string                   `json:"Id"`
	Name       string                   `json:"Name"`
	Labels     map[string]string        `json:"Labels"`
	Containers map[string]NetworkMember `json:"Containers,omitempty"`
}

// NetworkMember is a container attached to a network.
type NetworkMember struct {
	Name string `json:"Name"`
}

// CreateNetwork creates a bridge network and returns its ID. internal stays
// false: containers on it can reach the outside.
func (c *Client) CreateNetwork(ctx context.Context, name string, labels map[string]string) (string, error) {
	in := map[string]any{"Name": name, "Driver": "bridge", "Labels": labels, "Internal": false}
	var out struct {
		ID string `json:"Id"`
	}
	err := c.do(ctx, http.MethodPost, "/networks/create", nil, in, &out)
	return out.ID, err
}

// ConnectNetwork attaches a container to a network; endpoint, when not nil,
// configures the attachment (its aliases).
func (c *Client) ConnectNetwork(ctx context.Context, network, container string, endpoint *EndpointSettings) error {
	in := map[string]any{"Container": container}
	if endpoint != nil {
		in["EndpointConfig"] = endpoint
	}
	return c.do(ctx, http.MethodPost, "/networks/"+url.PathEscape(network)+"/connect", nil, in, nil)
}

// DisconnectNetwork detaches a container from a network; force detaches it
// even when it is not running.
func (c *Client) DisconnectNetwork(ctx context.Context, network, container string, force bool) error {
	return c.do(ctx, http.MethodPost, "/networks/"+url.PathEscape(network)+"/disconnect", nil,
		map[string]any{"Container": container, "Force": force}, nil)
}

// RemoveNetwork removes a network by ID or name.
func (c *Client) RemoveNetwork(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/networks/"+url.PathEscape(id), nil, nil, nil)
}

// InspectNetwork inspects a network by ID or name.
func (c *Client) InspectNetwork(ctx context.Context, id string) (Network, error) {
	var out Network
	err := c.do(ctx, http.MethodGet, "/networks/"+url.PathEscape(id), nil, nil, &out)
	return out, err
}

// ListNetworks lists the networks carrying every label given ("k=v" or "k").
func (c *Client) ListNetworks(ctx context.Context, labels []string) ([]Network, error) {
	var out []Network
	err := c.do(ctx, http.MethodGet, "/networks", labelFilters(labels, nil), nil, &out)
	return out, err
}

// ---- volumes ----

// Volume is one Docker volume.
type Volume struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// CreateVolume creates a local volume.
func (c *Client) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	in := map[string]any{"Name": name, "Driver": "local", "Labels": labels}
	return c.do(ctx, http.MethodPost, "/volumes/create", nil, in, nil)
}

// RemoveVolume removes a volume. Without force the daemon refuses a volume in
// use (409).
func (c *Client) RemoveVolume(ctx context.Context, name string, force bool) error {
	q := url.Values{"force": {strconv.FormatBool(force)}}
	return c.do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), q, nil, nil)
}

// InspectVolume inspects a volume by name.
func (c *Client) InspectVolume(ctx context.Context, name string) (Volume, error) {
	var out Volume
	err := c.do(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name), nil, nil, &out)
	return out, err
}

// ListVolumes lists the volumes carrying every label given.
func (c *Client) ListVolumes(ctx context.Context, labels []string) ([]Volume, error) {
	var out struct {
		Volumes []Volume `json:"Volumes"`
	}
	err := c.do(ctx, http.MethodGet, "/volumes", labelFilters(labels, nil), nil, &out)
	return out.Volumes, err
}

// ---- images ----

// BuildImage builds an image tagged tag for platform from a tar build context
// (a Dockerfile at its root), reading the daemon's progress stream to the end
// and returning the first error it reports. It uses the classic builder.
func (c *Client) BuildImage(ctx context.Context, tag, platform string, buildContext io.Reader) error {
	if c.version == "" {
		return errors.New("docker client: API version not negotiated")
	}
	q := url.Values{"t": {tag}, "rm": {"true"}, "forcerm": {"true"}, "version": {"1"}}
	if platform != "" {
		q.Set("platform", platform)
	}
	resp, err := c.send(ctx, http.MethodPost, "/v"+c.version+"/build", q, buildContext, "application/x-tar")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("build %s: %w", tag, err)
		}
		if msg.Error != "" {
			return fmt.Errorf("build %s: %s", tag, msg.Error)
		}
	}
}

// RemoveImage removes an image; force removes it even if tagged elsewhere.
func (c *Client) RemoveImage(ctx context.Context, ref string, force bool) error {
	return c.do(ctx, http.MethodDelete, "/images/"+ref, url.Values{"force": {strconv.FormatBool(force)}}, nil, nil)
}

// ImageExists reports whether the image is present locally.
func (c *Client) ImageExists(ctx context.Context, ref string) (bool, error) {
	err := c.do(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	switch {
	case err == nil:
		return true, nil
	case IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}

// PullImage pulls ref for platform ("" for the daemon's default). The daemon
// reports progress, and failures, as a stream of JSON messages; PullImage
// reads it to the end and returns the first error it carries.
func (c *Client) PullImage(ctx context.Context, ref, platform string) error {
	name, tag := splitRef(ref)
	q := url.Values{"fromImage": {name}}
	if tag != "" {
		q.Set("tag", tag)
	}
	if platform != "" {
		q.Set("platform", platform)
	}
	resp, err := c.call(ctx, http.MethodPost, "/images/create", q, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}
		if msg.Error != "" || msg.ErrorDetail.Message != "" {
			text := msg.ErrorDetail.Message
			if text == "" {
				text = msg.Error
			}
			return fmt.Errorf("pull %s: %s", ref, text)
		}
	}
}

// splitRef splits an image reference into the fromImage and tag the pull
// endpoint takes. A reference without a tag or digest gets "latest": an empty
// tag would make the daemon pull every tag of the repository.
func splitRef(ref string) (name, tag string) {
	if strings.Contains(ref, "@") {
		return ref, ""
	}
	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	return ref, "latest"
}

// ---- containers ----

// ContainerSpec is the body of POST /containers/create.
type ContainerSpec struct {
	Image            string            `json:"Image"`
	Env              []string          `json:"Env,omitempty"`
	Cmd              []string          `json:"Cmd,omitempty"`
	Entrypoint       []string          `json:"Entrypoint,omitempty"`
	Labels           map[string]string `json:"Labels,omitempty"`
	StopSignal       string            `json:"StopSignal,omitempty"`
	StopTimeout      *int              `json:"StopTimeout,omitempty"`
	Tty              bool              `json:"Tty,omitempty"`
	Hostname         string            `json:"Hostname,omitempty"`
	HostConfig       HostConfig        `json:"HostConfig"`
	NetworkingConfig *NetworkingConfig `json:"NetworkingConfig,omitempty"`
}

// HostConfig is the host-side part of a container spec.
type HostConfig struct {
	Memory        int64         `json:"Memory,omitempty"`
	NanoCPUs      int64         `json:"NanoCpus,omitempty"`
	RestartPolicy RestartPolicy `json:"RestartPolicy"`
	Mounts        []Mount       `json:"Mounts,omitempty"`
	NetworkMode   string        `json:"NetworkMode,omitempty"`
}

// RestartPolicy is Docker's restart policy: "no", "always", "on-failure" or
// "unless-stopped".
type RestartPolicy struct {
	Name              string `json:"Name"`
	MaximumRetryCount int    `json:"MaximumRetryCount,omitempty"`
}

// Mount mounts a volume (Type "volume") or a host path (Type "bind") into a
// container.
type Mount struct {
	Type          string         `json:"Type"`
	Source        string         `json:"Source"`
	Target        string         `json:"Target"`
	ReadOnly      bool           `json:"ReadOnly,omitempty"`
	VolumeOptions *VolumeOptions `json:"VolumeOptions,omitempty"`
}

// VolumeOptions refines a volume mount. Subpath (API 1.45+) mounts a
// directory inside the volume instead of its root; NoCopy keeps Docker from
// filling an empty volume with the image's files at the mount point.
type VolumeOptions struct {
	NoCopy  bool   `json:"NoCopy,omitempty"`
	Subpath string `json:"Subpath,omitempty"`
}

// NetworkingConfig attaches the container to networks at creation.
type NetworkingConfig struct {
	EndpointsConfig map[string]EndpointSettings `json:"EndpointsConfig"`
}

// EndpointSettings configures one network attachment. Of a container's
// endpoints, the one with the highest GwPriority (API 1.48+; default 0)
// gives it its default gateway — ties go to the network whose name sorts
// first.
type EndpointSettings struct {
	Aliases    []string `json:"Aliases,omitempty"`
	GwPriority int      `json:"GwPriority,omitempty"`
}

// CreateContainer creates a container and returns its ID.
func (c *Client) CreateContainer(ctx context.Context, name, platform string, spec ContainerSpec) (string, error) {
	q := url.Values{"name": {name}}
	if platform != "" {
		q.Set("platform", platform)
	}
	var out struct {
		ID string `json:"Id"`
	}
	err := c.do(ctx, http.MethodPost, "/containers/create", q, spec, &out)
	return out.ID, err
}

// StartContainer starts a container; one already running is not an error.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

// StopContainer stops a container with signal ("" for its stop signal),
// killing it after timeout seconds (nil for its stop timeout).
func (c *Client) StopContainer(ctx context.Context, id, signal string, timeout *int) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop", stopQuery(signal, timeout), nil, nil)
}

// RestartContainer stops (as StopContainer) and starts a container.
func (c *Client) RestartContainer(ctx context.Context, id, signal string, timeout *int) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/restart", stopQuery(signal, timeout), nil, nil)
}

func stopQuery(signal string, timeout *int) url.Values {
	q := url.Values{}
	if signal != "" {
		q.Set("signal", signal)
	}
	if timeout != nil {
		q.Set("t", strconv.Itoa(*timeout))
	}
	return q
}

// KillContainer sends a signal to a running container.
func (c *Client) KillContainer(ctx context.Context, id, signal string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/kill", url.Values{"signal": {signal}}, nil, nil)
}

// PauseContainer freezes a container's processes.
func (c *Client) PauseContainer(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/pause", nil, nil, nil)
}

// UnpauseContainer thaws a paused container.
func (c *Client) UnpauseContainer(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/unpause", nil, nil, nil)
}

// RemoveContainer removes a container; force kills it first if it runs.
// Anonymous volumes are kept: named volumes are never removed with it.
func (c *Client) RemoveContainer(ctx context.Context, id string, force bool) error {
	q := url.Values{"force": {strconv.FormatBool(force)}, "v": {"false"}}
	return c.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), q, nil, nil)
}

// WaitContainerRemoved returns once the container is removed. A container
// that does not exist (any more) answers 404.
func (c *Client) WaitContainerRemoved(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait", url.Values{"condition": {"removed"}}, nil, nil)
}

// ContainerState is the State of an inspected container.
type ContainerState struct {
	Status     string `json:"Status"`
	Running    bool   `json:"Running"`
	Paused     bool   `json:"Paused"`
	Restarting bool   `json:"Restarting"`
	OOMKilled  bool   `json:"OOMKilled"`
	ExitCode   int    `json:"ExitCode"`
	Error      string `json:"Error"`
	// StartedAt and FinishedAt are zero when it never did.
	StartedAt  time.Time `json:"StartedAt"`
	FinishedAt time.Time `json:"FinishedAt"`
}

// ContainerInspect is GET /containers/{id}/json, as far as mudflaps needs it.
type ContainerInspect struct {
	ID     string         `json:"Id"`
	Name   string         `json:"Name"`
	State  ContainerState `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		RestartPolicy RestartPolicy `json:"RestartPolicy"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]EndpointAddress `json:"Networks"`
	} `json:"NetworkSettings"`
}

// EndpointAddress is a container's address on one network, and the gateway
// priority of its endpoint there (API 1.48+).
type EndpointAddress struct {
	IPAddress         string `json:"IPAddress"`
	GlobalIPv6Address string `json:"GlobalIPv6Address"`
	GwPriority        int    `json:"GwPriority"`
}

// InspectContainer inspects a container by ID or name.
func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerInspect, error) {
	var out ContainerInspect
	err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &out)
	return out, err
}

// ContainerSummary is one entry of GET /containers/json.
type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Labels map[string]string `json:"Labels"`
	State  string            `json:"State"`
}

// ListContainers lists all containers (running or not) carrying every label
// given.
func (c *Client) ListContainers(ctx context.Context, labels []string) ([]ContainerSummary, error) {
	q := labelFilters(labels, nil)
	q.Set("all", "true")
	var out []ContainerSummary
	err := c.do(ctx, http.MethodGet, "/containers/json", q, nil, &out)
	return out, err
}

// Top is GET /containers/{id}/top: a ps table.
type Top struct {
	Titles    []string   `json:"Titles"`
	Processes [][]string `json:"Processes"`
}

// TopContainer lists a running container's processes with ps arguments psArgs.
func (c *Client) TopContainer(ctx context.Context, id, psArgs string) (Top, error) {
	q := url.Values{}
	if psArgs != "" {
		q.Set("ps_args", psArgs)
	}
	var out Top
	err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/top", q, nil, &out)
	return out, err
}

// CopyToContainer extracts a tar archive into a container at path; the
// container need not be running.
func (c *Client) CopyToContainer(ctx context.Context, id, path string, tar io.Reader) error {
	if c.version == "" {
		return errors.New("docker client: API version not negotiated")
	}
	resp, err := c.send(ctx, http.MethodPut, "/v"+c.version+"/containers/"+url.PathEscape(id)+"/archive",
		url.Values{"path": {path}}, tar, "application/x-tar")
	if err != nil {
		return err
	}
	return decodeBody(resp, nil)
}

// ArchiveFromContainer returns a tar archive of path in a container (a
// directory comes with its own name as the archive's top entry); the
// container need not be running. The caller closes it.
func (c *Client) ArchiveFromContainer(ctx context.Context, id, path string) (io.ReadCloser, error) {
	if c.version == "" {
		return nil, errors.New("docker client: API version not negotiated")
	}
	resp, err := c.send(ctx, http.MethodGet, "/v"+c.version+"/containers/"+url.PathEscape(id)+"/archive",
		url.Values{"path": {path}}, nil, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// ---- exec ----

// ExecConfig is what ExecCreate runs.
type ExecConfig struct {
	Cmd []string
	// WorkingDir is the directory the command starts in; empty is the
	// container's working directory.
	WorkingDir string
	// User runs the command as this user (a name or uid[:gid]); empty is
	// the container's user.
	User string
	// Env adds KEY=value variables to the container's for the command.
	Env []string
}

// ExecCreate prepares a command in a running container, attached to stdout and
// stderr, and returns the exec ID.
func (c *Client) ExecCreate(ctx context.Context, id string, cfg ExecConfig) (string, error) {
	in := map[string]any{"Cmd": cfg.Cmd, "AttachStdout": true, "AttachStderr": true, "Tty": false}
	if cfg.WorkingDir != "" {
		in["WorkingDir"] = cfg.WorkingDir
	}
	if cfg.User != "" {
		in["User"] = cfg.User
	}
	if len(cfg.Env) > 0 {
		in["Env"] = cfg.Env
	}
	var out struct {
		ID string `json:"Id"`
	}
	err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/exec", nil, in, &out)
	return out.ID, err
}

// ExecStart runs a prepared exec and returns what it wrote to stdout and
// stderr, read from the multiplexed stream until the command ends.
func (c *Client) ExecStart(ctx context.Context, execID string) (stdout, stderr []byte, err error) {
	resp, err := c.call(ctx, http.MethodPost, "/exec/"+url.PathEscape(execID)+"/start", nil, map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return demux(resp.Body)
}

// ExecInspect is GET /exec/{id}/json.
type ExecInspect struct {
	Running  bool `json:"Running"`
	ExitCode int  `json:"ExitCode"`
}

// InspectExec reports whether an exec still runs and its exit code.
func (c *Client) InspectExec(ctx context.Context, execID string) (ExecInspect, error) {
	var out ExecInspect
	err := c.do(ctx, http.MethodGet, "/exec/"+url.PathEscape(execID)+"/json", nil, nil, &out)
	return out, err
}

// ---- events ----

// Event is one message of GET /events.
type Event struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
	TimeNano int64 `json:"timeNano"`
}

// Events streams the daemon's events of the given types for objects carrying
// every label given, calling opened once it listens and fn for each event until
// ctx ends or the stream breaks. It returns nil when ctx ends.
func (c *Client) Events(ctx context.Context, types, labels []string, opened func(), fn func(Event)) error {
	resp, err := c.call(ctx, http.MethodGet, "/events", labelFilters(labels, map[string][]string{"type": types}), nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	opened()
	dec := json.NewDecoder(resp.Body)
	for {
		var ev Event
		if err := dec.Decode(&ev); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("docker events: %w", err)
		}
		fn(ev)
	}
}
