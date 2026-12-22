package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// Controller changes machine states on the proxy's behalf, with the effect of
// the API's start, stop and suspend. The server implements it.
type Controller interface {
	// StartMachine starts a stopped machine or resumes a suspended one; one
	// already started or on its way is left alone.
	StartMachine(app, machineID string) error
	// StopMachine stops a started machine, or suspends it when suspend is set.
	StopMachine(app, machineID string, suspend bool) error
}

// Defaults for the autostart and autostop timings.
const (
	// DefaultIdle is how often the autostop pass runs, and how long a
	// machine must go without traffic to be stopped: Fly's proxy runs its
	// stop loop "every few minutes".
	DefaultIdle = 5 * time.Minute
	// DefaultWakeTimeout bounds waiting for a woken machine's port.
	DefaultWakeTimeout = 60 * time.Second
)

// wakePoll paces the checks while a machine wakes.
const wakePoll = 50 * time.Millisecond

// policy is a machine's autostart/autostop settings, from its HTTP service.
type policy struct {
	autostart   bool
	autostop    string // "off", "stop" or "suspend"
	minMachines int
}

// policyOf reads the HTTP service's autostart (default true, as Fly's proxy
// starts machines of services that say nothing), autostop ("off", "stop",
// "suspend", or the legacy booleans; default off) and min_machines_running.
func policyOf(m flaps.Machine) policy {
	p := policy{autostart: true, autostop: "off"}
	svc, ok := httpService(m)
	if !ok {
		return p
	}
	var b bool
	if json.Unmarshal(svc.Extra["autostart"], &b) == nil {
		p.autostart = b
	}
	var s string
	switch {
	case json.Unmarshal(svc.Extra["autostop"], &s) == nil && (s == "stop" || s == "suspend"):
		p.autostop = s
	case json.Unmarshal(svc.Extra["autostop"], &b) == nil && b:
		p.autostop = "stop"
	}
	var n int
	if json.Unmarshal(svc.Extra["min_machines_running"], &n) == nil {
		p.minMachines = n
	}
	return p
}

// ---- autostart ----

// wake is one machine waking up; requests that need the same machine wait for
// the same wake.
type wake struct {
	done chan struct{}
	err  error
}

// startable is whether the proxy may start a machine in this state.
func startable(s flaps.MachineState) bool {
	switch s {
	case flaps.StateStopped, flaps.StateSuspended, flaps.StateCreated, flaps.StateFailed:
		return true
	}
	return false
}

// booting is whether a machine is already on its way to started.
func booting(s flaps.MachineState) bool {
	switch s {
	case flaps.StateCreating, flaps.StateStarting, flaps.StateRestarting, flaps.StateReplacing, flaps.StateUpdating:
		return true
	}
	return false
}

// pickToWake chooses the machine to wake: one already booting first, then a
// suspended one (resuming is faster), then any other startable one whose
// service allows autostart, and last one that waits for its restart policy to
// start it again.
func pickToWake(machines []flaps.Machine) (flaps.Machine, bool) {
	var best flaps.Machine
	rank := 0
	for _, m := range machines {
		r := 0
		switch {
		case booting(m.State):
			r = 4
		case m.AwaitingRestart():
			r = 1
		case !policyOf(m).autostart:
			continue
		case m.State == flaps.StateSuspended:
			r = 3
		case startable(m.State):
			r = 2
		}
		if r > rank {
			best, rank = m, r
		}
	}
	return best, rank > 0
}

// wakeMachine starts the machine — once, however many requests ask — and
// waits until it is started and its port answers.
func (p *Proxy) wakeMachine(ctx context.Context, t target) error {
	key := t.app + "/" + t.machine.ID
	p.mu.Lock()
	w, waiting := p.wakes[key]
	if !waiting {
		w = &wake{done: make(chan struct{})}
		p.wakes[key] = w
	}
	p.mu.Unlock()
	if !waiting {
		w.err = p.doWake(t)
		p.mu.Lock()
		delete(p.wakes, key)
		p.mu.Unlock()
		close(w.done)
	}
	select {
	case <-w.done:
		return w.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Proxy) doWake(t target) error {
	if p.ctl == nil {
		return proxyError(http.StatusServiceUnavailable, "PR04: no candidate machines found: no machine of app %s is started", t.app)
	}
	// A machine between a crash and its restart is waited for, not started: a
	// request does not shorten that pause on Fly.
	if !booting(t.machine.State) && !t.machine.AwaitingRestart() {
		if err := p.ctl.StartMachine(t.app, t.machine.ID); err != nil {
			return proxyError(http.StatusServiceUnavailable, "PM07: machine state change failed: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.cfg.WakeTimeout)
	defer cancel()
	for {
		m, err := p.store.GetMachine(t.app, t.machine.ID)
		switch {
		case err != nil:
			return proxyError(http.StatusServiceUnavailable, "PM08: non-startable machine state: %v", err)
		case m.State == flaps.StateFailed:
			return proxyError(http.StatusServiceUnavailable, "PM07: machine state change failed: machine %s failed to start", m.ID)
		case m.State == flaps.StateStarted && p.portAnswers(ctx, t):
			return nil
		}
		select {
		case <-ctx.Done():
			return proxyError(http.StatusServiceUnavailable, "PM03: machine wake timeout: machine %s did not answer on port %d within %s",
				t.machine.ID, t.port, p.cfg.WakeTimeout)
		case <-time.After(wakePoll):
		}
	}
}

// portAnswers reports whether the machine accepts connections on its port.
func (p *Proxy) portAnswers(ctx context.Context, t target) bool {
	host, err := p.addr.MachineAddr(ctx, t.app, t.machine.ID)
	if err != nil {
		return false
	}
	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(t.port)))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// ---- activity ----

// activity is what the autostop pass knows about a machine's traffic.
type activity struct {
	active int       // requests (and upgraded connections) in flight
	last   time.Time // when traffic was last seen, or the machine first noticed
}

// begin and end bracket a request forwarded to a machine.
func (p *Proxy) begin(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.activity[key]
	if a == nil {
		a = &activity{}
		p.activity[key] = a
	}
	a.active++
	a.last = p.clk.Now()
}

func (p *Proxy) end(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.activity[key]; a != nil {
		a.active--
		a.last = p.clk.Now()
	}
}

// ---- autostop ----

// runAutostop runs the autostop pass every cfg.Idle until ctx ends.
func (p *Proxy) runAutostop(ctx context.Context) {
	if p.ctl == nil {
		return
	}
	var schedule func()
	schedule = func() {
		p.clk.AfterFunc(p.cfg.Idle, func() {
			if ctx.Err() != nil {
				return
			}
			p.autostopPass()
			schedule()
		})
	}
	schedule()
}

// autostopPass stops or suspends, per app and region, at most one started
// machine whose service asks for autostop, that has had no traffic for
// cfg.Idle and none in flight — while the app keeps more started machines
// than its min_machines_running. Fly applies the minimum to the primary
// region only; mudflaps has no primary region and counts the whole app.
func (p *Proxy) autostopPass() {
	now := p.clk.Now()
	for _, app := range p.store.ListApps() {
		machines, err := p.candidates(app.Name)
		if err != nil {
			continue
		}
		started := 0
		for _, m := range machines {
			if m.State == flaps.StateStarted {
				started++
			}
		}
		stoppedIn := map[string]bool{} // regions that already lost a machine this pass
		for _, m := range machines {
			if m.State != flaps.StateStarted {
				continue
			}
			pol := policyOf(m)
			key := app.Name + "/" + m.ID
			p.mu.Lock()
			a := p.activity[key]
			if a == nil {
				a = &activity{last: now} // first noticed: idle from now on
				p.activity[key] = a
			}
			idle := a.active == 0 && now.Sub(a.last) >= p.cfg.Idle
			p.mu.Unlock()
			if pol.autostop == "off" || !idle || stoppedIn[m.Region] || started <= pol.minMachines {
				continue
			}
			if err := p.ctl.StopMachine(app.Name, m.ID, pol.autostop == "suspend"); err != nil {
				if !errors.Is(err, context.Canceled) {
					p.log.Debug("autostop failed", "app", app.Name, "machine", m.ID, "err", err)
				}
				continue
			}
			p.log.Info("autostop", "app", app.Name, "machine", m.ID, "action", pol.autostop)
			stoppedIn[m.Region] = true
			started--
			p.mu.Lock()
			delete(p.activity, key)
			p.mu.Unlock()
		}
	}
}
