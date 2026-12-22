package docker

import (
	"archive/tar"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	posixpath "path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDaemon is an in-memory Docker Engine for tests: the subset of the API
// the client and the backend use, with enough state to check what they did.
type fakeDaemon struct {
	t  *testing.T
	ts *httptest.Server

	mu            sync.Mutex
	apiVersion    string
	minAPIVersion string
	images        map[string]bool // present locally
	pullable      map[string]bool // a pull of these succeeds
	containers    map[string]*fakeContainer
	networks      map[string]*fakeNetwork
	volumes       map[string]*fakeVolume
	execs         map[string]*fakeExec
	subscribers   []chan Event
	calls         []string
	stops         []string // "signal/timeout" of every stop
	seq           int
	// pingStatus, when set, is what /_ping answers; inspectStatus, by
	// container or volume name, what an inspect of it answers.
	pingStatus    int
	inspectStatus map[string]int
	// removeStatus, when set, is what removing a container answers.
	removeStatus int
	// helpers is the spec of every helper container created.
	helpers []ContainerSpec
}

type fakeContainer struct {
	ID       string
	Name     string
	Platform string
	Spec     ContainerSpec
	State    ContainerState
	Files    map[string]fakeFile
	Signals  []string
	Stops    []string // "signal/timeout" of each stop
	// Removing marks a removal someone else started: removing it again
	// answers 409 until finishRemoval.
	Removing bool
}

type fakeFile struct {
	Mode int64
	Data []byte
}

type fakeNetwork struct {
	ID      string
	Name    string
	Labels  map[string]string
	Members map[string]bool // containers connected after creation
	// Endpoints is how each member was connected, by container ID.
	Endpoints map[string]EndpointSettings
}

type fakeVolume struct {
	Name   string
	Labels map[string]string
	Files  map[string]fakeFile // by path inside the volume
}

type fakeExec struct {
	Container  string
	Cmd        []string
	WorkingDir string
	User       string
	Env        []string
	ExitCode   int
	Running    bool
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	fd := &fakeDaemon{
		t:             t,
		apiVersion:    "1.56",
		minAPIVersion: "1.40",
		images:        map[string]bool{},
		pullable:      map[string]bool{},
		containers:    map[string]*fakeContainer{},
		networks:      map[string]*fakeNetwork{},
		volumes:       map[string]*fakeVolume{},
		execs:         map[string]*fakeExec{},
		inspectStatus: map[string]int{},
	}
	fd.ts = httptest.NewServer(http.HandlerFunc(fd.serve))
	t.Cleanup(func() {
		// Event streams never end on their own: cut them so Close returns.
		fd.ts.CloseClientConnections()
		fd.ts.Close()
	})
	return fd
}

// host is the address the client dials.
func (fd *fakeDaemon) host() string { return "tcp://" + strings.TrimPrefix(fd.ts.URL, "http://") }

// client returns a negotiated client for the fake.
func (fd *fakeDaemon) client() *Client {
	fd.t.Helper()
	c, err := NewClient(fd.host())
	if err != nil {
		fd.t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.Negotiate(fd.t.Context()); err != nil {
		fd.t.Fatalf("Negotiate: %v", err)
	}
	return c
}

func (fd *fakeDaemon) nextID(prefix string) string {
	fd.seq++
	return fmt.Sprintf("%s%063d", prefix, fd.seq)
}

// volumeAt finds the volume mounted in c that holds the absolute path p, with
// the mount and p's path inside the volume ("" for its root). Callers hold
// fd.mu.
func (fd *fakeDaemon) volumeAt(c *fakeContainer, p string) (*fakeVolume, Mount, string) {
	for _, m := range c.Spec.HostConfig.Mounts {
		if m.Type != "volume" {
			continue
		}
		if p == m.Target || strings.HasPrefix(p, m.Target+"/") {
			if v := fd.volumes[m.Source]; v != nil {
				return v, m, strings.TrimPrefix(strings.TrimPrefix(p, m.Target), "/")
			}
		}
	}
	return nil, Mount{}, ""
}

// volumeFiles returns a copy of a volume's files.
func (fd *fakeDaemon) volumeFiles(name string) map[string]string {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	v := fd.volumes[name]
	if v == nil {
		return nil
	}
	out := map[string]string{}
	for p, f := range v.Files {
		out[p] = string(f.Data)
	}
	return out
}

// failPing makes /_ping answer status (0: answer again).
func (fd *fakeDaemon) failPing(status int) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	fd.pingStatus = status
}

// failInspect makes inspecting the container or volume name answer status
// (0: answer again).
func (fd *fakeDaemon) failInspect(name string, status int) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if status == 0 {
		delete(fd.inspectStatus, name)
	} else {
		fd.inspectStatus[name] = status
	}
}

// callLog returns the "METHOD /path" of every request, without the version.
func (fd *fakeDaemon) callLog() []string {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return slices.Clone(fd.calls)
}

// container returns a copy of a container by name or ID (nil if absent).
func (fd *fakeDaemon) container(ref string) *fakeContainer {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	c := fd.find(ref)
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

// exec returns a copy of an exec instance (nil if absent).
func (fd *fakeDaemon) exec(id string) *fakeExec {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	e, ok := fd.execs[id]
	if !ok {
		return nil
	}
	cp := *e
	return &cp
}

// lastExec returns a copy of the newest exec instance (nil if none): IDs are
// zero-padded, so the newest is the greatest.
func (fd *fakeDaemon) lastExec() *fakeExec {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if len(fd.execs) == 0 {
		return nil
	}
	cp := *fd.execs[slices.Max(slices.Collect(maps.Keys(fd.execs)))]
	return &cp
}

// crash makes a running container exit as if its process died; oom marks it
// killed for running out of memory. Like Docker, a restart policy that applies
// starts it again.
func (fd *fakeDaemon) crash(ref string, exitCode int, oom bool) {
	fd.crashAfter(ref, exitCode, oom, time.Second)
}

// crashAfter is crash for a process that ran for ran.
func (fd *fakeDaemon) crashAfter(ref string, exitCode int, oom bool, ran time.Duration) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	c := fd.find(ref)
	if c == nil {
		fd.t.Fatalf("crash: no container %s", ref)
	}
	if oom {
		fd.emit(c, "oom", nil)
	}
	c.State = ContainerState{Status: "exited", ExitCode: exitCode, OOMKilled: oom, StartedAt: fakeExit.Add(-ran), FinishedAt: fakeExit}
	fd.emit(c, "die", map[string]string{"exitCode": fmt.Sprint(exitCode)})
	p := c.Spec.HostConfig.RestartPolicy.Name
	if p == "always" || p == "unless-stopped" || (p == "on-failure" && exitCode != 0) {
		c.State = ContainerState{Status: "running", Running: true}
		fd.emit(c, "start", nil)
	}
}

// fakeExit is when every crashed container's process ended.
var fakeExit = time.Date(2025, time.March, 4, 5, 6, 7, 89e6, time.UTC)

// startRemoval starts removing a container on someone else's behalf, as
// docker rm -f does while the daemon kills it; finishRemoval completes it.
func (fd *fakeDaemon) startRemoval(ref string) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	c := fd.find(ref)
	if c == nil {
		fd.t.Fatalf("startRemoval: no container %s", ref)
	}
	c.Removing = true
}

func (fd *fakeDaemon) finishRemoval(ref string) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if c := fd.find(ref); c != nil {
		delete(fd.containers, c.ID)
		fd.emit(c, "destroy", nil)
	}
}

// serveWaitRemoved answers POST /containers/{id}/wait?condition=removed once
// the container is gone, or 404 when there is none.
func (fd *fakeDaemon) serveWaitRemoved(w http.ResponseWriter, r *http.Request, ref string) {
	fd.mu.Lock()
	fd.calls = append(fd.calls, r.Method+" /containers/"+ref+"/wait")
	known := fd.find(ref) != nil
	fd.mu.Unlock()
	if !known {
		fakeError(w, 404, "No such container: "+ref)
		return
	}
	for {
		fd.mu.Lock()
		gone := fd.find(ref) == nil
		fd.mu.Unlock()
		if gone {
			writeJSONFake(w, 200, map[string]int{"StatusCode": 0})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// network finds a network by ID or name; callers hold fd.mu.
func (fd *fakeDaemon) network(ref string) *fakeNetwork {
	for id, n := range fd.networks {
		if id == ref || n.Name == ref {
			return n
		}
	}
	return nil
}

// endpoint returns how a container was connected to a network.
func (fd *fakeDaemon) endpoint(network, container string) (EndpointSettings, bool) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	n, c := fd.network(network), fd.find(container)
	if n == nil || c == nil || !n.Members[c.ID] {
		return EndpointSettings{}, false
	}
	return n.Endpoints[c.ID], true
}

// networkMembers returns the containers connected to a network after creation.
func (fd *fakeDaemon) networkMembers(ref string) []string {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	n := fd.network(ref)
	if n == nil {
		return nil
	}
	var out []string
	for id := range n.Members {
		out = append(out, id)
	}
	return out
}

func (fd *fakeDaemon) find(ref string) *fakeContainer {
	if c, ok := fd.containers[ref]; ok {
		return c
	}
	for _, c := range fd.containers {
		if c.Name == ref || strings.HasPrefix(c.ID, ref) && len(ref) >= 12 {
			return c
		}
	}
	return nil
}

// emit sends an event about c to every subscriber; callers hold fd.mu.
func (fd *fakeDaemon) emit(c *fakeContainer, action string, extra map[string]string) {
	ev := Event{Type: "container", Action: action, TimeNano: time.Now().UnixNano()}
	ev.Actor.ID = c.ID
	ev.Actor.Attributes = map[string]string{"name": c.Name}
	for k, v := range c.Spec.Labels {
		ev.Actor.Attributes[k] = v
	}
	for k, v := range extra {
		ev.Actor.Attributes[k] = v
	}
	for _, ch := range fd.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
}

var versionPrefix = regexp.MustCompile(`^/v[0-9]+\.[0-9]+`)

func (fd *fakeDaemon) serve(w http.ResponseWriter, r *http.Request) {
	path := versionPrefix.ReplaceAllString(r.URL.Path, "")
	if path == "/events" {
		fd.mu.Lock()
		fd.calls = append(fd.calls, r.Method+" "+path)
		fd.mu.Unlock()
		fd.serveEvents(w, r)
		return
	}
	if seg := strings.Split(strings.Trim(path, "/"), "/"); r.Method == http.MethodPost && len(seg) == 3 &&
		seg[0] == "containers" && seg[2] == "wait" && r.URL.Query().Get("condition") == "removed" {
		fd.serveWaitRemoved(w, r, seg[1])
		return
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	fd.calls = append(fd.calls, r.Method+" "+path)
	q := r.URL.Query()
	seg := strings.Split(strings.Trim(path, "/"), "/")

	switch {
	case path == "/_ping" && fd.pingStatus != 0:
		fakeError(w, fd.pingStatus, "fake daemon: down")
	case path == "/_ping":
		w.Header().Set("API-Version", fd.apiVersion)
		_, _ = io.WriteString(w, "OK")
	case path == "/version":
		writeJSONFake(w, 200, map[string]string{"ApiVersion": fd.apiVersion, "MinAPIVersion": fd.minAPIVersion, "Version": "fake", "Os": "linux", "Arch": "amd64"})

	case r.Method == http.MethodPost && path == "/networks/create":
		var in struct {
			Name   string
			Labels map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, n := range fd.networks {
			if n.Name == in.Name {
				fakeError(w, 409, "network with name "+in.Name+" already exists")
				return
			}
		}
		n := &fakeNetwork{ID: fd.nextID("n"), Name: in.Name, Labels: in.Labels}
		fd.networks[n.ID] = n
		writeJSONFake(w, 201, map[string]string{"Id": n.ID})
	case r.Method == http.MethodGet && path == "/networks":
		out := []Network{}
		for _, n := range fd.networks {
			if matchLabels(n.Labels, q.Get("filters")) {
				out = append(out, Network{ID: n.ID, Name: n.Name, Labels: n.Labels})
			}
		}
		writeJSONFake(w, 200, out)
	case r.Method == http.MethodPost && len(seg) == 3 && seg[0] == "networks" && (seg[2] == "connect" || seg[2] == "disconnect"):
		n := fd.network(seg[1])
		if n == nil {
			fakeError(w, 404, "network "+seg[1]+" not found")
			return
		}
		var in struct {
			Container      string
			EndpointConfig EndpointSettings
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		c := fd.find(in.Container)
		if c == nil {
			fakeError(w, 404, "No such container: "+in.Container)
			return
		}
		if n.Members == nil {
			n.Members, n.Endpoints = map[string]bool{}, map[string]EndpointSettings{}
		}
		switch {
		case seg[2] == "connect":
			n.Members[c.ID], n.Endpoints[c.ID] = true, in.EndpointConfig
		case !n.Members[c.ID]:
			fakeError(w, 500, "container "+c.ID+" is not connected to network "+n.Name)
			return
		default:
			delete(n.Members, c.ID)
			delete(n.Endpoints, c.ID)
		}
		w.WriteHeader(200)
	case r.Method == http.MethodGet && len(seg) == 2 && seg[0] == "networks":
		n := fd.network(seg[1])
		if n == nil {
			fakeError(w, 404, "network "+seg[1]+" not found")
			return
		}
		out := Network{ID: n.ID, Name: n.Name, Labels: n.Labels, Containers: map[string]NetworkMember{}}
		for _, c := range fd.containers {
			if (c.State.Running && c.Spec.HostConfig.NetworkMode == n.Name) || n.Members[c.ID] {
				out.Containers[c.ID] = NetworkMember{Name: c.Name}
			}
		}
		writeJSONFake(w, 200, out)
	case r.Method == http.MethodDelete && len(seg) == 2 && seg[0] == "networks":
		for id, n := range fd.networks {
			if id == seg[1] || n.Name == seg[1] {
				for _, c := range fd.containers {
					if c.Spec.HostConfig.NetworkMode == n.Name || n.Members[c.ID] {
						fakeError(w, 403, "error while removing network: network "+n.Name+" has active endpoints")
						return
					}
				}
				delete(fd.networks, id)
				w.WriteHeader(204)
				return
			}
		}
		fakeError(w, 404, "network "+seg[1]+" not found")

	case r.Method == http.MethodPost && path == "/volumes/create":
		var in struct {
			Name   string
			Labels map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		fd.volumes[in.Name] = &fakeVolume{Name: in.Name, Labels: in.Labels, Files: map[string]fakeFile{}}
		writeJSONFake(w, 201, map[string]any{"Name": in.Name, "Labels": in.Labels})
	case r.Method == http.MethodGet && path == "/volumes":
		out := []Volume{}
		for _, v := range fd.volumes {
			if matchLabels(v.Labels, q.Get("filters")) {
				out = append(out, Volume{Name: v.Name, Labels: v.Labels})
			}
		}
		writeJSONFake(w, 200, map[string]any{"Volumes": out})
	case r.Method == http.MethodGet && len(seg) == 2 && seg[0] == "volumes":
		v, ok := fd.volumes[seg[1]]
		switch {
		case fd.inspectStatus[seg[1]] != 0:
			fakeError(w, fd.inspectStatus[seg[1]], "fake daemon: inspect failed")
		case !ok:
			fakeError(w, 404, "get "+seg[1]+": no such volume")
		default:
			writeJSONFake(w, 200, Volume{Name: v.Name, Labels: v.Labels})
		}
	case r.Method == http.MethodDelete && len(seg) == 2 && seg[0] == "volumes":
		v, ok := fd.volumes[seg[1]]
		if !ok {
			fakeError(w, 404, "get "+seg[1]+": no such volume")
			return
		}
		if q.Get("force") != "true" {
			for _, c := range fd.containers {
				for _, m := range c.Spec.HostConfig.Mounts {
					if m.Source == v.Name {
						fakeError(w, 409, "remove "+v.Name+": volume is in use")
						return
					}
				}
			}
		}
		delete(fd.volumes, seg[1])
		w.WriteHeader(204)

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		ref := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
		if !fd.images[ref] {
			fakeError(w, 404, "No such image: "+ref)
			return
		}
		writeJSONFake(w, 200, map[string]string{"Id": "sha256:fake"})
	case r.Method == http.MethodPost && path == "/images/create":
		ref := q.Get("fromImage")
		if tag := q.Get("tag"); tag != "" {
			ref += ":" + tag
		}
		w.WriteHeader(200)
		if !fd.pullable[ref] {
			_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"errorDetail":{"message":"pull access denied for `+ref+`"},"error":"pull access denied"}`+"\n")
			return
		}
		fd.images[ref] = true
		_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"status":"Downloaded newer image"}`+"\n")

	case r.Method == http.MethodPost && path == "/containers/create":
		var spec ContainerSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			fakeError(w, 400, err.Error())
			return
		}
		name := q.Get("name")
		if fd.find(name) != nil {
			fakeError(w, 409, `Conflict. The container name "/`+name+`" is already in use`)
			return
		}
		if !fd.images[spec.Image] {
			fakeError(w, 404, "No such image: "+spec.Image)
			return
		}
		// Like Docker, a named volume that does not exist is created, empty
		// and without labels.
		for _, m := range spec.HostConfig.Mounts {
			if m.Type == "volume" && fd.volumes[m.Source] == nil {
				fd.volumes[m.Source] = &fakeVolume{Name: m.Source, Files: map[string]fakeFile{}}
			}
		}
		c := &fakeContainer{ID: fd.nextID("c"), Name: name, Platform: q.Get("platform"), Spec: spec,
			State: ContainerState{Status: "created"}, Files: map[string]fakeFile{}}
		if spec.Labels[LabelHelper] != "" {
			fd.helpers = append(fd.helpers, spec)
		}
		fd.containers[c.ID] = c
		fd.emit(c, "create", nil)
		writeJSONFake(w, 201, map[string]any{"Id": c.ID, "Warnings": []string{}})
	case r.Method == http.MethodGet && path == "/containers/json":
		out := []ContainerSummary{}
		for _, c := range fd.containers {
			if matchLabels(c.Spec.Labels, q.Get("filters")) {
				out = append(out, ContainerSummary{ID: c.ID, Names: []string{"/" + c.Name}, Labels: c.Spec.Labels, State: c.State.Status})
			}
		}
		writeJSONFake(w, 200, out)
	case len(seg) >= 2 && seg[0] == "containers":
		c := fd.find(seg[1])
		if c == nil {
			fakeError(w, 404, "No such container: "+seg[1])
			return
		}
		fd.serveContainer(w, r, c, seg[2:])

	case len(seg) == 3 && seg[0] == "exec" && seg[2] == "start" && r.Method == http.MethodPost:
		e, ok := fd.execs[seg[1]]
		if !ok {
			fakeError(w, 404, "No such exec instance")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
		w.WriteHeader(200)
		if strings.HasPrefix(e.Cmd[0], "/nonexistent") {
			// What runc reports, on stdout, for an executable that is not there.
			_, _ = w.Write(fakeFrame(streamStdout, []byte(`OCI runtime exec failed: exec failed: unable to start container process: exec: "`+e.Cmd[0]+`": stat `+e.Cmd[0]+": no such file or directory\r\n")))
			e.ExitCode = 127
			return
		}
		_, _ = w.Write(fakeFrame(streamStdout, []byte("ran: "+strings.Join(e.Cmd, " ")+"\n")))
		if slices.Contains(e.Cmd, "--stderr") {
			_, _ = w.Write(fakeFrame(streamStderr, []byte("to stderr\n")))
		}
		if e.Cmd[0] == "false" {
			e.ExitCode = 1
		}
	case len(seg) == 3 && seg[0] == "exec" && seg[2] == "json":
		e, ok := fd.execs[seg[1]]
		if !ok {
			fakeError(w, 404, "No such exec instance")
			return
		}
		writeJSONFake(w, 200, ExecInspect{Running: e.Running, ExitCode: e.ExitCode})
	default:
		fakeError(w, 404, "fake daemon: no route for "+r.Method+" "+path)
	}
}

func (fd *fakeDaemon) serveContainer(w http.ResponseWriter, r *http.Request, c *fakeContainer, rest []string) {
	q := r.URL.Query()
	op := ""
	if len(rest) > 0 {
		op = rest[0]
	}
	switch {
	case r.Method == http.MethodGet && op == "json" && fd.inspectStatus[c.Name] != 0:
		fakeError(w, fd.inspectStatus[c.Name], "fake daemon: inspect failed")
	case r.Method == http.MethodGet && op == "json":
		var out ContainerInspect
		out.ID, out.Name, out.State = c.ID, "/"+c.Name, c.State
		out.Config.Labels = c.Spec.Labels
		out.HostConfig.RestartPolicy = c.Spec.HostConfig.RestartPolicy
		if c.State.Running && c.Spec.HostConfig.NetworkMode != "" {
			out.NetworkSettings.Networks = map[string]EndpointAddress{
				c.Spec.HostConfig.NetworkMode: {IPAddress: fakeIP(c.ID)},
			}
		}
		writeJSONFake(w, 200, out)
	case op == "start":
		if c.State.Running {
			w.WriteHeader(304)
			return
		}
		c.State = ContainerState{Status: "running", Running: true}
		fd.emit(c, "start", nil)
		w.WriteHeader(204)
	case op == "stop" || op == "restart":
		c.Stops = append(c.Stops, q.Get("signal")+"/"+q.Get("t"))
		fd.stops = append(fd.stops, q.Get("signal")+"/"+q.Get("t"))
		if c.State.Running {
			c.State = ContainerState{Status: "exited", ExitCode: 143, FinishedAt: fakeExit}
			fd.emit(c, "die", map[string]string{"exitCode": "143"})
		}
		if op == "restart" {
			c.State = ContainerState{Status: "running", Running: true}
			fd.emit(c, "start", nil)
		}
		w.WriteHeader(204)
	case op == "kill":
		if !c.State.Running {
			fakeError(w, 409, "container "+c.ID+" is not running")
			return
		}
		c.Signals = append(c.Signals, q.Get("signal"))
		w.WriteHeader(204)
	case op == "pause":
		c.State.Paused, c.State.Status = true, "paused"
		fd.emit(c, "pause", nil)
		w.WriteHeader(204)
	case op == "unpause":
		c.State.Paused, c.State.Status = false, "running"
		fd.emit(c, "unpause", nil)
		w.WriteHeader(204)
	case r.Method == http.MethodDelete && op == "" && fd.removeStatus != 0:
		fakeError(w, fd.removeStatus, "fake daemon: removal failed")
	case r.Method == http.MethodDelete && op == "" && c.Removing:
		fakeError(w, 409, "removal of container "+c.ID+" is already in progress")
	case r.Method == http.MethodDelete && op == "":
		if c.State.Running && q.Get("force") != "true" {
			fakeError(w, 409, "cannot remove a running container")
			return
		}
		delete(fd.containers, c.ID)
		fd.emit(c, "destroy", nil)
		w.WriteHeader(204)
	case op == "top":
		if !c.State.Running {
			fakeError(w, 409, "container "+c.ID+" is not running")
			return
		}
		cmd := strings.Join(append(slices.Clone(c.Spec.Entrypoint), c.Spec.Cmd...), " ")
		writeJSONFake(w, 200, Top{
			Titles:    []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"},
			Processes: [][]string{{"root", "4242", "4200", "0", "10:00", "?", "00:00:01", cmd}},
		})
	case r.Method == http.MethodPut && op == "archive":
		tr := tar.NewReader(r.Body)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				fakeError(w, 400, err.Error())
				return
			}
			if hdr.Typeflag != tar.TypeReg {
				continue
			}
			data, _ := io.ReadAll(tr)
			full := posixpath.Join("/", q.Get("path"), hdr.Name)
			if v, m, rel := fd.volumeAt(c, full); v != nil {
				if m.ReadOnly {
					fakeError(w, 403, "fake daemon: "+m.Target+" is read-only")
					return
				}
				v.Files[rel] = fakeFile{Mode: hdr.Mode, Data: data}
				continue
			}
			c.Files[full] = fakeFile{Mode: hdr.Mode, Data: data}
		}
		w.WriteHeader(200)
	case r.Method == http.MethodGet && op == "archive":
		// Only a volume's mount point can be read: the archive holds the
		// directory (named after it) and the volume's files.
		target := posixpath.Clean(q.Get("path"))
		v, _, rel := fd.volumeAt(c, target)
		if v == nil || rel != "" {
			fakeError(w, 404, "fake daemon: no archive of "+target)
			return
		}
		top := posixpath.Base(target)
		w.Header().Set("Content-Type", "application/x-tar")
		tw := tar.NewWriter(w)
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: top + "/", Mode: 0o755, Uid: 1000, Gid: 1000})
		for _, name := range slices.Sorted(maps.Keys(v.Files)) {
			f := v.Files[name]
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: top + "/" + name, Mode: f.Mode, Size: int64(len(f.Data)), Uid: 1000, Gid: 1000})
			_, _ = tw.Write(f.Data)
		}
		_ = tw.Close()
	case r.Method == http.MethodPost && op == "exec":
		if !c.State.Running {
			fakeError(w, 409, "container "+c.ID+" is not running")
			return
		}
		var in struct {
			Cmd        []string
			WorkingDir string
			User       string
			Env        []string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		id := fd.nextID("e")
		fd.execs[id] = &fakeExec{Container: c.ID, Cmd: in.Cmd, WorkingDir: in.WorkingDir, User: in.User, Env: in.Env}
		writeJSONFake(w, 201, map[string]string{"Id": id})
	default:
		fakeError(w, 404, "fake daemon: no container route for "+r.Method+" "+op)
	}
}

func (fd *fakeDaemon) serveEvents(w http.ResponseWriter, r *http.Request) {
	filters := r.URL.Query().Get("filters")
	ch := make(chan Event, 64)
	fd.mu.Lock()
	fd.subscribers = append(fd.subscribers, ch)
	fd.mu.Unlock()
	defer func() {
		fd.mu.Lock()
		fd.subscribers = slices.DeleteFunc(fd.subscribers, func(c chan Event) bool { return c == ch })
		fd.mu.Unlock()
	}()
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	enc := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if !matchLabels(ev.Actor.Attributes, filters) {
				continue
			}
			_ = enc.Encode(ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// matchLabels applies the label part of an Engine API filters parameter.
func matchLabels(labels map[string]string, filters string) bool {
	if filters == "" {
		return true
	}
	var f map[string][]string
	if json.Unmarshal([]byte(filters), &f) != nil {
		return false
	}
	for _, want := range f["label"] {
		k, v, hasValue := strings.Cut(want, "=")
		got, ok := labels[k]
		if !ok || (hasValue && got != v) {
			return false
		}
	}
	return true
}

func writeJSONFake(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fakeError(w http.ResponseWriter, code int, msg string) {
	writeJSONFake(w, code, map[string]string{"message": msg})
}

// fakeIP is the address the fake gives a running container on its network.
func fakeIP(id string) string {
	return "172.30.0." + fmt.Sprint(int(id[len(id)-1]-'0')+10)
}

// fakeFrame encodes one multiplexed stream frame.
func fakeFrame(stream byte, payload []byte) []byte {
	frame := make([]byte, 8+len(payload))
	frame[0] = stream
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:], payload)
	return frame
}
