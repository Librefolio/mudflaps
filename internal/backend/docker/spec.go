package docker

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// containerPlan is everything needed to (re)create a machine's container.
type containerPlan struct {
	name  string
	spec  ContainerSpec
	files []planFile
}

// planFile is one config.files entry, resolved to its bytes.
type planFile struct {
	path string
	mode int64
	data []byte
}

// initConfig is the part of config.init the backend applies.
type initConfig struct {
	Exec       []string `json:"exec"`
	Entrypoint []string `json:"entrypoint"`
	Cmd        []string `json:"cmd"`
	TTY        bool     `json:"tty"`
}

// fileConfig is one config.files entry.
type fileConfig struct {
	GuestPath   string `json:"guest_path"`
	RawValue    string `json:"raw_value"`
	SecretName  string `json:"secret_name"`
	ImageConfig string `json:"image_config"`
	Mode        int64  `json:"mode"`
}

// stopConfig is config.stop_config.
type stopConfig struct {
	Signal  string `json:"signal"`
	Timeout string `json:"timeout"`
}

// plan turns a machine into the container that runs it. secrets are the app's
// secret values (nil when the machine skips them); later sources win for the
// environment: the FLY_* variables, then config.env, then the secrets.
func (b *Backend) plan(app string, m flaps.Machine, secrets map[string]string) (containerPlan, error) {
	cfg := m.Config
	if cfg == nil || cfg.Image == "" {
		return containerPlan{}, fmt.Errorf("machine %s has no config.image", m.ID)
	}
	env := map[string]string{
		"FLY_APP_NAME":        app,
		"FLY_MACHINE_ID":      m.ID,
		"FLY_ALLOC_ID":        m.ID,
		"FLY_REGION":          m.Region,
		"FLY_PRIVATE_IP":      m.PrivateIP,
		"FLY_IMAGE_REF":       cfg.Image,
		"FLY_MACHINE_VERSION": m.InstanceID,
	}
	if cfg.Guest != nil && cfg.Guest.MemoryMB > 0 {
		env["FLY_VM_MEMORY_MB"] = strconv.Itoa(cfg.Guest.MemoryMB)
	}
	for k, v := range cfg.Env {
		env[k] = v
	}
	for k, v := range secrets {
		env[k] = v
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	envList := make([]string, 0, len(keys))
	for _, k := range keys {
		envList = append(envList, k+"="+env[k])
	}

	spec := ContainerSpec{
		Image:    cfg.Image,
		Env:      envList,
		Hostname: m.ID,
		Labels: b.labels(LabelApp, app, LabelMachine, m.ID, LabelInstance, m.InstanceID,
			LabelRegion, m.Region),
		HostConfig: HostConfig{
			NetworkMode: b.networkName(app),
			// config.restart is applied by the backend (see reboot.go): Docker
			// would start the same container again.
			RestartPolicy: RestartPolicy{Name: "no"},
		},
		NetworkingConfig: &NetworkingConfig{EndpointsConfig: map[string]EndpointSettings{
			b.networkName(app): {Aliases: networkAliases(app, m)},
		}},
	}

	var init initConfig
	if raw, ok := cfg.Extra["init"]; ok {
		if err := json.Unmarshal(raw, &init); err != nil {
			return containerPlan{}, fmt.Errorf("config.init: %w", err)
		}
	}
	switch {
	case len(init.Exec) > 0:
		// exec replaces the image's entrypoint and command alike.
		spec.Entrypoint, spec.Cmd = init.Exec, nil
	default:
		spec.Entrypoint, spec.Cmd = init.Entrypoint, init.Cmd
	}
	spec.Tty = init.TTY

	if g := cfg.Guest; g != nil {
		spec.HostConfig.Memory = int64(g.MemoryMB) * 1024 * 1024
		spec.HostConfig.NanoCPUs = int64(g.CPUs) * 1_000_000_000
	}
	for _, mt := range cfg.Mounts {
		if mt.Volume == "" || mt.Path == "" {
			continue
		}
		spec.HostConfig.Mounts = append(spec.HostConfig.Mounts,
			Mount{Type: "volume", Source: b.volumeName(app, mt.Volume), Target: mt.Path})
	}

	if raw, ok := cfg.Extra["stop_config"]; ok {
		var sc stopConfig
		if err := json.Unmarshal(raw, &sc); err != nil {
			return containerPlan{}, fmt.Errorf("config.stop_config: %w", err)
		}
		spec.StopSignal = sc.Signal
		if sc.Timeout != "" {
			secs, err := durationSeconds(sc.Timeout)
			if err != nil {
				return containerPlan{}, fmt.Errorf("config.stop_config.timeout: %w", err)
			}
			spec.StopTimeout = &secs
		}
	}

	files, err := planFiles(cfg, secrets)
	if err != nil {
		return containerPlan{}, err
	}
	return containerPlan{name: b.containerName(app, m.ID), spec: spec, files: files}, nil
}

// networkAliases are the names other containers on the app's network can
// resolve the machine by, after Fly's private DNS: the machine ID,
// <id>.vm.<app>.internal, <region>.<app>.internal and <app>.internal.
func networkAliases(app string, m flaps.Machine) []string {
	aliases := []string{m.ID, m.ID + ".vm." + app + ".internal", app + ".internal"}
	if m.Region != "" {
		aliases = append(aliases, m.Region+"."+app+".internal")
	}
	return aliases
}

// durationSeconds parses a Go duration ("10s", "1m30s") into whole seconds,
// rounding up.
func durationSeconds(s string) (int, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	return wholeSeconds(d), nil
}

// wholeSeconds is d in seconds, rounded up.
func wholeSeconds(d time.Duration) int { return int(math.Ceil(d.Seconds())) }

// planFiles resolves config.files: a raw_value is base64 content, a
// secret_name names an app secret holding base64 content. image_config is not
// supported by this backend.
func planFiles(cfg *flaps.MachineConfig, secrets map[string]string) ([]planFile, error) {
	raw, ok := cfg.Extra["files"]
	if !ok {
		return nil, nil
	}
	var entries []fileConfig
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("config.files: %w", err)
	}
	var out []planFile
	for _, f := range entries {
		if !path.IsAbs(f.GuestPath) {
			return nil, fmt.Errorf("config.files: guest_path %q is not absolute", f.GuestPath)
		}
		var encoded string
		switch {
		case f.RawValue != "":
			encoded = f.RawValue
		case f.SecretName != "":
			v, ok := secrets[f.SecretName]
			if !ok {
				return nil, fmt.Errorf("config.files: %s: no secret %q", f.GuestPath, f.SecretName)
			}
			encoded = v
		case f.ImageConfig != "":
			return nil, fmt.Errorf("config.files: %s: image_config is not supported by the docker backend", f.GuestPath)
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("config.files: %s: content is not base64: %w", f.GuestPath, err)
		}
		mode := f.Mode
		if mode == 0 {
			mode = 0o644
		}
		out = append(out, planFile{path: f.GuestPath, mode: mode, data: data})
	}
	return out, nil
}

// tarFiles packs files into a tar archive rooted at "/", with their parent
// directories.
func tarFiles(files []planFile) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, f := range files {
		rel := strings.TrimPrefix(f.path, "/")
		for dir := path.Dir(rel); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}
	sorted := make([]string, 0, len(dirs))
	for d := range dirs {
		sorted = append(sorted, d)
	}
	slices.Sort(sorted) // parents sort before their children
	for _, d := range sorted {
		if err := tw.WriteHeader(&tar.Header{Name: d + "/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		hdr := &tar.Header{Name: strings.TrimPrefix(f.path, "/"), Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}
