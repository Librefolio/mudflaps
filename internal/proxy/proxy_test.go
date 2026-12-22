package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// loopback is an Addresser for machines that are local httptest servers.
type loopback struct{}

func (loopback) MachineAddr(context.Context, string, string) (string, error) { return "127.0.0.1", nil }

// rig is a store, a proxy serving on a real listener, and helpers.
type rig struct {
	t   *testing.T
	st  *store.Store
	p   *Proxy
	url string // http://127.0.0.1:<port>
	cfg Config
}

func newRig(t *testing.T, cfg Config) *rig {
	t.Helper()
	return newRigWith(t, cfg, nil, nil)
}

// newRigWith is newRig with a controller (for autostart and autostop) and a
// clock; ctl may be built around the store the rig returns, via setStore.
func newRigWith(t *testing.T, cfg Config, ctl Controller, clk clock.Clock) *rig {
	t.Helper()
	st := store.New()
	if s, ok := ctl.(interface{ setStore(*store.Store) }); ok {
		s.setStore(st)
	}
	p := New(cfg, st, loopback{}, ctl, clk, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = p.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return &rig{t: t, st: st, p: p, url: "http://" + ln.Addr().String(), cfg: cfg}
}

// app creates an app.
func (r *rig) app(name string) {
	r.t.Helper()
	if _, err := r.st.CreateApp(flaps.App{Name: name}); err != nil {
		r.t.Fatal(err)
	}
}

// machine stores a machine of app whose HTTP service is the given backend.
func (r *rig) machine(app, id string, state flaps.MachineState, backend *httptest.Server) {
	r.t.Helper()
	r.machineWith(app, id, state, backend, "")
}

// machineWith is machine with extra JSON members for the HTTP service, such
// as `"autostop": "suspend"`.
func (r *rig) machineWith(app, id string, state flaps.MachineState, backend *httptest.Server, svcExtra string) {
	r.t.Helper()
	port := 1 // nothing listens there
	if backend != nil {
		_, p, _ := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
		port, _ = strconv.Atoi(p)
	}
	svc := flaps.Service{
		Protocol: "tcp", InternalPort: port,
		Ports: []flaps.Port{{Port: 80, Handlers: []string{"http"}}, {Port: 443, Handlers: []string{"tls", "http"}}},
	}
	if svcExtra != "" {
		if err := json.Unmarshal([]byte("{"+svcExtra+"}"), &svc.Extra); err != nil {
			r.t.Fatal(err)
		}
	}
	cfg := &flaps.MachineConfig{Image: "app", Services: []flaps.Service{svc}}
	if _, err := r.st.CreateMachine(app, flaps.Machine{ID: id, State: state, Region: "fra", Config: cfg}); err != nil {
		r.t.Fatal(err)
	}
}

// get sends a request with the given Host through the proxy.
func (r *rig) get(host, path string) (*http.Response, string) {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, r.url+path, nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatalf("GET %s%s: %v", host, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// named answers with its name and echoes what it received.
func named(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"Fly-Client-IP", "X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Port",
			"X-Forwarded-SSL", "Fly-Forwarded-Port", "Fly-Region", "Via"} {
			w.Header().Set("Echo-"+h, r.Header.Get(h))
		}
		w.Header().Set("Echo-Host", r.Host)
		w.Header().Set("Fly-Request-Id", "the app's")
		_, _ = fmt.Fprint(w, name)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRoutesByHost(t *testing.T) {
	r := newRig(t, Config{})
	r.app("web")
	r.app("other")
	r.machine("web", "m1", flaps.StateStarted, named(t, "web-m1"))
	r.machine("other", "o1", flaps.StateStarted, named(t, "other-o1"))
	if _, err := r.st.SetCertificate("other", flaps.CertificateDetailResponse{Hostname: "www.example.com"}); err != nil {
		t.Fatal(err)
	}

	if resp, body := r.get("web.localhost", "/"); resp.StatusCode != 200 || body != "web-m1" {
		t.Fatalf("web.localhost = %d %q", resp.StatusCode, body)
	}
	if resp, body := r.get("www.example.com", "/"); resp.StatusCode != 200 || body != "other-o1" {
		t.Fatalf("certificate host = %d %q", resp.StatusCode, body)
	}
	for _, unknown := range []string{"nope.localhost", "example.org", "a.b.localhost"} {
		if resp, body := r.get(unknown, "/"); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, unknown) {
			t.Fatalf("%s = %d %q, want 404 naming the host", unknown, resp.StatusCode, body)
		}
	}
}

func TestCustomDomain(t *testing.T) {
	r := newRig(t, Config{Domain: "fly.test"})
	r.app("web")
	r.machine("web", "m1", flaps.StateStarted, named(t, "web-m1"))
	if resp, body := r.get("web.fly.test:8080", "/"); resp.StatusCode != 200 || body != "web-m1" {
		t.Fatalf("web.fly.test = %d %q", resp.StatusCode, body)
	}
	if resp, _ := r.get("web.localhost", "/"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the default domain still answers: %d", resp.StatusCode)
	}
}

func TestSetsFlyHeaders(t *testing.T) {
	r := newRig(t, Config{})
	r.app("web")
	r.machine("web", "m1", flaps.StateStarted, named(t, "web-m1"))
	req, _ := http.NewRequest(http.MethodGet, r.url+"/", nil)
	req.Host = "web.localhost"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(r.url, "http://"))
	h := resp.Header
	for name, want := range map[string]string{
		"Echo-Fly-Client-IP":      "127.0.0.1",
		"Echo-X-Forwarded-For":    "203.0.113.7, 127.0.0.1, 127.0.0.1",
		"Echo-X-Forwarded-Proto":  "http",
		"Echo-X-Forwarded-SSL":    "off",
		"Echo-X-Forwarded-Port":   port,
		"Echo-Fly-Forwarded-Port": port,
		"Echo-Fly-Region":         "fra",
		"Echo-Via":                "1.1 fly.io",
		"Echo-Host":               "web.localhost",
		"Via":                     "1.1 fly.io",
	} {
		if got := h.Get(name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	if ids := h.Values("Fly-Request-Id"); len(ids) != 1 || !requestID.MatchString(ids[0]) {
		t.Fatalf("Fly-Request-Id = %q, want one of the proxy's own", ids)
	}
}

// requestID is the shape of the ids Fly's proxy gives requests.
var requestID = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}-[a-z]+$`)

// TestPicksStartedMachines: requests go round-robin to started machines;
// stopped and cordoned ones, and machines without an HTTP service, get none.
func TestPicksStartedMachines(t *testing.T) {
	r := newRig(t, Config{})
	r.app("web")
	r.machine("web", "a", flaps.StateStarted, named(t, "a"))
	r.machine("web", "b", flaps.StateStarted, named(t, "b"))
	r.machine("web", "c", flaps.StateStopped, named(t, "c"))
	r.machine("web", "d", flaps.StateStarted, named(t, "d"))
	if _, err := r.st.UpdateMachine("web", "d", func(m *flaps.Machine) error { m.Cordoned = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.CreateMachine("web", flaps.Machine{ID: "e", State: flaps.StateStarted, Config: &flaps.MachineConfig{Image: "worker"}}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for range 6 {
		_, body := r.get("web.localhost", "/")
		seen[body]++
	}
	if seen["a"] != 3 || seen["b"] != 3 || len(seen) != 2 {
		t.Fatalf("requests per machine = %v, want 3 each to a and b", seen)
	}

	r.app("idle")
	r.machine("idle", "s", flaps.StateStopped, named(t, "s"))
	if resp, body := r.get("idle.localhost", "/"); resp.StatusCode != http.StatusServiceUnavailable || !strings.HasPrefix(body, "PR04") {
		t.Fatalf("app without started machines = %d %q, want 503 PR04", resp.StatusCode, body)
	}
	r.app("down")
	r.machine("down", "x", flaps.StateStarted, nil) // nothing listens
	// As on Fly: a 502 with no body, and the proxy's headers.
	if resp, body := r.get("down.localhost", "/"); resp.StatusCode != http.StatusBadGateway || body != "" ||
		!strings.HasPrefix(resp.Header.Get("Server"), "Fly/") || resp.Header.Get("Via") != "1.1 fly.io" ||
		!requestID.MatchString(resp.Header.Get("Fly-Request-Id")) {
		t.Fatalf("refused connection = %d %q %v, want an empty 502 from Fly's proxy", resp.StatusCode, body, resp.Header)
	}
}

// TestStreams: server-sent events arrive as they are written, a large upload
// streams through, and an upgraded connection carries raw bytes both ways.
func TestStreams(t *testing.T) {
	r := newRig(t, Config{})
	r.app("web")
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			<-release
			_, _ = fmt.Fprint(w, "data: second\n\n")
		case "/upload":
			n, _ := io.Copy(io.Discard, req.Body)
			_, _ = fmt.Fprint(w, n)
		case "/upgrade":
			w.Header().Set("Connection", "Upgrade")
			w.Header().Set("Upgrade", "echo")
			w.WriteHeader(http.StatusSwitchingProtocols)
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			line, _ := brw.ReadString('\n')
			_, _ = brw.WriteString("echo: " + line)
			_ = brw.Flush()
		}
	}))
	t.Cleanup(backend.Close)
	r.machine("web", "m1", flaps.StateStarted, backend)

	// SSE: the first event arrives while the backend still holds the response.
	req, _ := http.NewRequest(http.MethodGet, r.url+"/sse", nil)
	req.Host = "web.localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	first, err := br.ReadString('\n')
	if err != nil || first != "data: first\n" {
		t.Fatalf("first event = %q, %v", first, err)
	}
	once.Do(func() { close(release) })
	rest, _ := io.ReadAll(br)
	_ = resp.Body.Close()
	if !strings.Contains(string(rest), "data: second") {
		t.Fatalf("rest of the stream = %q", rest)
	}

	// A 20 MB upload streams through.
	const size = 20 << 20
	up, _ := http.NewRequest(http.MethodPost, r.url+"/upload", io.LimitReader(zeros{}, size))
	up.Host = "web.localhost"
	up.ContentLength = size
	resp, err = http.DefaultClient.Do(up)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(n) != strconv.Itoa(size) {
		t.Fatalf("backend received %s bytes, want %d", n, size)
	}

	// An upgrade (WebSocket works the same way) carries raw bytes.
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprint(conn, "GET /upgrade HTTP/1.1\r\nHost: web.localhost\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	cr := bufio.NewReader(conn)
	status, _ := cr.ReadString('\n')
	if !strings.Contains(status, "101") {
		t.Fatalf("upgrade status = %q", status)
	}
	for {
		line, _ := cr.ReadString('\n')
		if line == "\r\n" || line == "" {
			break
		}
	}
	_, _ = fmt.Fprint(conn, "hello\n")
	echo, err := cr.ReadString('\n')
	if err != nil || echo != "echo: hello\n" {
		t.Fatalf("over the upgraded connection: %q, %v", echo, err)
	}
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// TestIdleConnectionsClose: a connection that carries nothing for the idle
// timeout is closed.
func TestIdleConnectionsClose(t *testing.T) {
	r := newRig(t, Config{IdleConnTimeout: 200 * time.Millisecond})
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	start := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("read data from an idle connection")
	}
	if waited := time.Since(start); waited < 150*time.Millisecond || waited > 3*time.Second {
		t.Fatalf("idle connection closed after %v, want about 200ms", waited)
	}
}
