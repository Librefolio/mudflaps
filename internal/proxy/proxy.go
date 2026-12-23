// Package proxy is mudflaps' Fly Proxy: an HTTP front door that routes each
// request, by its Host header, to a machine of the app it names — the way
// Fly's edge routes <app>.fly.dev and custom domains — and forwards it as a
// stream (server-sent events, large uploads and protocol upgrades such as
// WebSocket pass through).
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/id"
	"github.com/intentius/mudflaps/internal/store"
)

// Config configures the proxy.
type Config struct {
	// Addr is the address the proxy listens on; empty turns it off.
	Addr string
	// Domain makes app <name> answer on <name>.<Domain> (default
	// "localhost"). Hostnames with a certificate on an app route to it too.
	Domain string
	// IdleConnTimeout closes a client connection after this long without
	// traffic in either direction (default 60s, as Fly's proxy).
	IdleConnTimeout time.Duration
	// Idle is the autostop period: each pass stops machines that have had no
	// traffic for this long (default DefaultIdle).
	Idle time.Duration
	// WakeTimeout bounds waiting for a woken machine (default
	// DefaultWakeTimeout).
	WakeTimeout time.Duration
	// RefusedRetry tries a machine that refuses the connection again for this
	// long before answering 502, as Fly's proxy does with a started machine
	// that does not listen yet (some 36 s there). Zero answers at once.
	RefusedRetry time.Duration
}

// DefaultDomain and DefaultIdleConnTimeout fill in a zero Config.
const (
	DefaultDomain          = "localhost"
	DefaultIdleConnTimeout = 60 * time.Second
)

// dialTimeout bounds connecting to a machine.
const dialTimeout = 5 * time.Second

// Proxy routes HTTP requests to machines.
type Proxy struct {
	cfg       Config
	store     *store.Store
	addr      backend.Addresser
	ctl       Controller
	clk       clock.Clock
	log       *slog.Logger
	transport *http.Transport

	mu       sync.Mutex
	rr       map[string]int       // round-robin position per app
	wakes    map[string]*wake     // machines waking, by app/id
	activity map[string]*activity // traffic per machine, by app/id
}

// New returns a proxy over the store's apps and machines, reaching machines
// where addr says they listen. ctl starts and stops machines for autostart and
// autostop (nil: neither); clk times autostop (nil: the real clock).
func New(cfg Config, st *store.Store, addr backend.Addresser, ctl Controller, clk clock.Clock, log *slog.Logger) *Proxy {
	if cfg.Domain == "" {
		cfg.Domain = DefaultDomain
	}
	if cfg.IdleConnTimeout <= 0 {
		cfg.IdleConnTimeout = DefaultIdleConnTimeout
	}
	if cfg.Idle <= 0 {
		cfg.Idle = DefaultIdle
	}
	if cfg.WakeTimeout <= 0 {
		cfg.WakeTimeout = DefaultWakeTimeout
	}
	if clk == nil {
		clk = clock.Real()
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Proxy{
		cfg:   cfg,
		store: st,
		addr:  addr,
		ctl:   ctl,
		clk:   clk,
		log:   log,
		transport: &http.Transport{
			Proxy:              nil,
			DialContext:        retryRefused((&net.Dialer{Timeout: dialTimeout}).DialContext),
			IdleConnTimeout:    cfg.IdleConnTimeout,
			DisableCompression: true,
		},
		rr:       map[string]int{},
		wakes:    map[string]*wake{},
		activity: map[string]*activity{},
	}
}

// Domain is the domain apps answer under.
func (p *Proxy) Domain() string { return p.cfg.Domain }

// ---- routing ----

// target is where one request goes.
type target struct {
	app     string
	machine flaps.Machine
	port    int  // the machine's internal port
	wake    bool // the machine must be started first
}

// errorResponse is a proxy failure: an HTTP status and a body that starts with
// Fly's proxy error code when there is one, or noAnswer and the reason.
type errorResponse struct {
	status int
	body   string
}

// noAnswer, as the status of a failure, closes the connection without an
// answer; the body goes to the log.
const noAnswer = 0

func (e *errorResponse) Error() string { return e.body }

func proxyError(status int, format string, args ...any) *errorResponse {
	return &errorResponse{status: status, body: fmt.Sprintf(format, args...)}
}

// appForHost resolves the Host header to an app: <app>.<domain>, or a
// hostname with a certificate on an app.
func (p *Proxy) appForHost(host string) (string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if name, ok := strings.CutSuffix(host, "."+p.cfg.Domain); ok && !strings.Contains(name, ".") {
		if _, err := p.store.GetApp(name); err == nil {
			return name, true
		}
	}
	return p.store.AppForHostname(host)
}

// httpService returns the machine's HTTP service: the first service with a
// port that has the "http" handler, preferring one published on port 80. ok
// is false when the machine has none.
func httpService(m flaps.Machine) (flaps.Service, bool) {
	if m.Config == nil {
		return flaps.Service{}, false
	}
	var found *flaps.Service
	for i, svc := range m.Config.Services {
		for _, port := range svc.Ports {
			if !slices.Contains(port.Handlers, "http") || svc.InternalPort == 0 {
				continue
			}
			if port.Port == 80 {
				return svc, true
			}
			if found == nil {
				found = &m.Config.Services[i]
			}
		}
	}
	if found == nil {
		return flaps.Service{}, false
	}
	return *found, true
}

// httpPort returns the internal port of the machine's HTTP service.
func httpPort(m flaps.Machine) (int, bool) {
	svc, ok := httpService(m)
	return svc.InternalPort, ok
}

// candidates returns the app's machines that serve HTTP and that the proxy
// may route to (not cordoned), in ID order.
func (p *Proxy) candidates(app string) ([]flaps.Machine, error) {
	machines, err := p.store.ListMachines(app)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(machines, func(m flaps.Machine) bool {
		_, ok := httpPort(m)
		return !ok || m.Cordoned
	}), nil
}

// hasService is whether any machine of app has a service, whatever its state
// and whether or not the proxy may route to it.
func (p *Proxy) hasService(app string) bool {
	machines, err := p.store.ListMachines(app)
	return err == nil && slices.ContainsFunc(machines, func(m flaps.Machine) bool {
		return m.Config != nil && len(m.Config.Services) > 0
	})
}

// pick chooses a started machine for app, round-robin.
func (p *Proxy) pick(app string, machines []flaps.Machine) (flaps.Machine, bool) {
	var started []flaps.Machine
	for _, m := range machines {
		if m.State == flaps.StateStarted {
			started = append(started, m)
		}
	}
	if len(started) == 0 {
		return flaps.Machine{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.rr[app] % len(started)
	p.rr[app] = i + 1
	return started[i], true
}

// route finds where the request goes.
func (p *Proxy) route(r *http.Request) (target, error) {
	app, ok := p.appForHost(r.Host)
	if !ok {
		return target{}, proxyError(http.StatusNotFound, "mudflaps proxy: no app answers for host %q", r.Host)
	}
	machines, err := p.candidates(app)
	if err != nil {
		return target{}, proxyError(http.StatusNotFound, "mudflaps proxy: no app answers for host %q", r.Host)
	}
	if len(machines) == 0 {
		if !p.hasService(app) {
			// Fly's proxy has nothing to connect to, and closes the connection.
			return target{}, proxyError(noAnswer, "app %s has no machine with a service", app)
		}
		return target{}, proxyError(http.StatusServiceUnavailable, "PR04: no candidate machines found: app %s has no machine with an HTTP service", app)
	}
	m, ok := p.pick(app, machines)
	wake := false
	if !ok {
		// Nothing runs: wake a machine, as Fly's proxy does for autostart.
		if m, ok = pickToWake(machines); !ok {
			return target{}, proxyError(http.StatusServiceUnavailable, "PR04: no candidate machines found: no machine of app %s is started", app)
		}
		wake = true
	}
	port, _ := httpPort(m)
	return target{app: app, machine: m, port: port, wake: wake}, nil
}

// ---- forwarding ----

// requestIDHeader names a request in every answer of Fly's proxy: a ULID and
// the region of the edge that took the request, here "local", mudflaps' default
// region.
const requestIDHeader = "Fly-Request-Id"

// ServeHTTP routes and forwards one request.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(requestIDHeader, id.Event(p.clk.Now().UnixMilli(), "")+"-local")
	t, err := p.route(r)
	if err != nil {
		p.fail(w, err)
		return
	}
	if t.wake {
		if err := p.wakeMachine(r.Context(), t); err != nil {
			p.fail(w, err)
			return
		}
	}
	key := t.app + "/" + t.machine.ID
	p.begin(key)
	defer p.end(key)
	host, err := p.addr.MachineAddr(r.Context(), t.app, t.machine.ID)
	if err != nil {
		p.fail(w, proxyError(http.StatusBadGateway, "PM05: machine connection failed: %v", err))
		return
	}
	p.forward(w, r, t, host)
}

// forward streams the request to host:port and the answer back.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, t target, host string) {
	dest := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(t.port))}
	rp := &httputil.ReverseProxy{
		Transport:     p.transport,
		FlushInterval: -1, // flush every write: server-sent events stream through
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(dest)
			pr.Out.Host = pr.In.Host // the app sees the host the client asked for
			setForwardedHeaders(pr, t.machine.Region)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Add("Via", "1.1 fly.io")
			resp.Header.Del(requestIDHeader) // the proxy's own stands (see ServeHTTP)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, syscall.ECONNREFUSED) {
				// Fly answers this 502 with no body; the code goes to the log.
				p.log.Debug("proxy error", "status", http.StatusBadGateway,
					"err", fmt.Sprintf("PC01: machine %s refused connection on port %d", t.machine.ID, t.port))
				setErrorHeaders(w)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if r.Context().Err() != nil {
				return // the client went away
			}
			p.fail(w, proxyError(http.StatusBadGateway, "PU02: failed to complete HTTP request to machine %s: %v", t.machine.ID, err))
		},
	}
	rp.ServeHTTP(w, r.WithContext(p.withRefusedRetry(r.Context(), t.app)))
}

// setForwardedHeaders adds the request headers Fly's proxy sets.
func setForwardedHeaders(pr *httputil.ProxyRequest, region string) {
	in, out := pr.In, pr.Out
	clientIP := in.RemoteAddr
	if h, _, err := net.SplitHostPort(clientIP); err == nil {
		clientIP = h
	}
	edgePort := ""
	edgeIP := ""
	if la, ok := in.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if h, port, err := net.SplitHostPort(la.String()); err == nil {
			edgeIP, edgePort = h, port
		}
	}
	xff := []string{}
	if prior := in.Header.Values("X-Forwarded-For"); len(prior) > 0 {
		xff = append(xff, strings.Join(prior, ", "))
	}
	xff = append(xff, clientIP)
	if edgeIP != "" {
		xff = append(xff, edgeIP)
	}
	out.Header.Set("X-Forwarded-For", strings.Join(xff, ", "))
	out.Header.Set("Fly-Client-IP", clientIP)
	out.Header.Set("X-Forwarded-Proto", "http")
	out.Header.Set("X-Forwarded-SSL", "off")
	out.Header.Set("Fly-Forwarded-Port", edgePort)
	if in.Header.Get("X-Forwarded-Port") == "" {
		out.Header.Set("X-Forwarded-Port", edgePort)
	} else {
		out.Header.Set("X-Forwarded-Port", in.Header.Get("X-Forwarded-Port"))
	}
	if region != "" {
		out.Header.Set("Fly-Region", region)
	}
	out.Header.Add("Via", "1.1 fly.io")
}

// fail writes a proxy error as plain text, or ends the handler so that the
// server closes the connection when there is no answer to give.
func (p *Proxy) fail(w http.ResponseWriter, err error) {
	var pe *errorResponse
	if !errors.As(err, &pe) {
		pe = proxyError(http.StatusBadGateway, "%v", err)
	}
	p.log.Debug("proxy error", "status", pe.status, "err", pe.body)
	if pe.status == noAnswer {
		panic(http.ErrAbortHandler)
	}
	setErrorHeaders(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(pe.status)
	_, _ = fmt.Fprintln(w, pe.body)
}

// setErrorHeaders sets the headers of an answer of the proxy's own, as Fly's
// proxy sends them.
func setErrorHeaders(w http.ResponseWriter) {
	w.Header().Set("Server", "Fly/mudflaps")
	w.Header().Set("Via", "1.1 fly.io")
}

// ---- serving ----

// Serve answers on ln, and runs the autostop pass, until ctx ends; then it
// shuts down: idle connections close at once, and connections still busy (or
// upgraded) are cut.
func (p *Proxy) Serve(ctx context.Context, ln net.Listener) error {
	p.runAutostop(ctx)
	il := &idleListener{Listener: ln, timeout: p.cfg.IdleConnTimeout, conns: map[*idleConn]struct{}{}}
	srv := &http.Server{
		Handler:           p,
		IdleTimeout:       p.cfg.IdleConnTimeout,
		ReadHeaderTimeout: p.cfg.IdleConnTimeout,
		ErrorLog:          slog.NewLogLogger(p.log.Handler(), slog.LevelDebug),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(il) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	il.closeAll()
	return nil
}
