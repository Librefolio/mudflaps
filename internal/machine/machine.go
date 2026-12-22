// Package machine drives a machine through its lifecycle. It is an asynchronous
// advancer: a mutating request sets the machine's transient state immediately
// and schedules the move to the resting state on the injected clock. In
// production the delays are short real durations; in tests a fake clock fires
// them on demand so transitions are instant and deterministic.
//
// The Advancer is the memory backend (see internal/backend): nothing runs
// behind a machine, so lifecycle calls only move states, and exec, ps and
// signal answer deterministically (memory.go).
package machine

import (
	"log/slog"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// Delays controls how long each transient state lasts before the machine
// settles. Keep these short; they exist only to make transient states
// observable.
type Delays struct {
	Create  time.Duration
	Start   time.Duration
	Stop    time.Duration
	Restart time.Duration
	Destroy time.Duration
	Update  time.Duration
	Suspend time.Duration
}

// DefaultDelays are modest real-time delays used by the running server.
func DefaultDelays() Delays {
	return Delays{
		Create:  75 * time.Millisecond,
		Start:   75 * time.Millisecond,
		Stop:    75 * time.Millisecond,
		Restart: 75 * time.Millisecond,
		Destroy: 75 * time.Millisecond,
		Update:  75 * time.Millisecond,
		Suspend: 75 * time.Millisecond,
	}
}

// Advancer schedules lifecycle transitions against a store. It implements
// backend.Backend as the memory backend.
type Advancer struct {
	store  *store.Store
	clk    clock.Clock
	delays Delays
	log    *slog.Logger
}

// NewAdvancer returns an Advancer. A nil logger is replaced with a discarding
// default.
func NewAdvancer(s *store.Store, clk clock.Clock, delays Delays, log *slog.Logger) *Advancer {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Advancer{store: s, clk: clk, delays: delays, log: log}
}

// Create moves a freshly created machine creating -> starting -> started (or,
// for a machine whose image can't be pulled, creating -> starting -> failed;
// see settle).
func (a *Advancer) Create(app, machineID string) {
	a.clk.AfterFunc(a.delays.Create, func() {
		a.set(app, machineID, flaps.StateStarting, "")
		a.clk.AfterFunc(a.delays.Start, func() {
			a.settle(app, machineID, flaps.EventLaunch)
		})
	})
}

// Start moves a stopped machine starting -> started (or -> failed for an
// unpullable image). The transient state is set by the caller (the server)
// before scheduling.
func (a *Advancer) Start(app, machineID string) {
	a.clk.AfterFunc(a.delays.Start, func() {
		a.settle(app, machineID, flaps.EventStart)
	})
}

// Stop moves a machine stopping -> stopped, with the exit of its process.
func (a *Advancer) Stop(app, machineID string, _ flaps.StopOptions) {
	a.clk.AfterFunc(a.delays.Stop, func() {
		a.update(app, machineID, func(m *flaps.Machine) {
			m.SetState(flaps.StateStopped)
			m.AddRequestedExit(a.exit())
		})
	})
}

// Restart moves a machine restarting -> started (or -> failed for an unpullable
// image), with the exit of its process and its next boot.
func (a *Advancer) Restart(app, machineID string, _ flaps.StopOptions) {
	a.clk.AfterFunc(a.delays.Restart, func() {
		a.update(app, machineID, func(m *flaps.Machine) {
			m.AddRequestedExit(a.exit())
			m.AddEvent(flaps.NewEvent(a.clk.Now(), flaps.EventRestart, string(flaps.StateStarting), nil))
			a.boot(m, flaps.EventRestart)
		})
	})
}

// Suspend moves a machine suspending -> suspended. Resume is a normal Start.
func (a *Advancer) Suspend(app, machineID string) {
	a.clk.AfterFunc(a.delays.Suspend, func() {
		a.set(app, machineID, flaps.StateSuspended, flaps.EventSuspension)
	})
}

// Destroy reaps the machine: once the destroy delay elapses it is removed from
// the store (real flaps does not keep a destroyed machine around to be
// operated on). A `wait` for `destroyed` is satisfied by the machine being
// gone; see the server's wait handler.
func (a *Advancer) Destroy(app, machineID string) {
	a.clk.AfterFunc(a.delays.Destroy, func() {
		if err := a.store.DeleteMachine(app, machineID); err != nil {
			a.log.Debug("destroy reap skipped", "app", app, "machine", machineID, "err", err)
		}
	})
}

// Update settles a machine that is being replaced. The server performs the
// version churn synchronously (minting the new instance_id and marking the prior
// version replaced) as part of the update response; the advancer only boots the
// new version replacing -> started or, without launch (skip_launch), rests it
// replacing -> stopped, unless a start was asked for meanwhile.
func (a *Advancer) Update(app, machineID string, launch bool) {
	a.clk.AfterFunc(a.delays.Update, func() {
		if !launch {
			a.update(app, machineID, func(m *flaps.Machine) { m.RestReplaced(a.clk.Now()) })
			return
		}
		a.settle(app, machineID, flaps.EventUpdate)
	})
}

// settle boots a machine: see boot.
func (a *Advancer) settle(app, machineID, eventType string) {
	a.update(app, machineID, func(m *flaps.Machine) { a.boot(m, eventType) })
}

// boot drives a booting machine to its resting state: StateStarted normally,
// or StateFailed when its config marks it unpullable (see
// flaps.MachineConfig.FailsToBoot). This is the one place a machine can end in
// `failed` — modeling a boot-time image-pull failure so a client that waits for
// `started` observes a deploy that never comes up (issue #61). Reading the
// config inside the same mutation keeps the decision consistent with the very
// latest update (an update to a good image before this fires still boots).
// Every boot is recorded as Fly records it, "start" "started"; one that fails as
// an event of type eventType, the operation that asked for it.
func (a *Advancer) boot(m *flaps.Machine, eventType string) {
	if m.Config.FailsToBoot() {
		m.SetState(flaps.StateFailed)
		m.AddEvent(flaps.NewEvent(a.clk.Now(), eventType, string(flaps.StateFailed), nil))
		return
	}
	m.SetState(flaps.StateStarted)
	m.AddEvent(flaps.StartedEvent(a.clk.Now()))
}

// set writes a state onto a machine and records an event of type eventType
// unless it is empty (an intermediate step such as creating -> starting records
// none).
func (a *Advancer) set(app, machineID string, state flaps.MachineState, eventType string) {
	a.update(app, machineID, func(m *flaps.Machine) {
		m.SetState(state)
		if eventType != "" {
			m.AddEvent(flaps.NewEvent(a.clk.Now(), eventType, string(state), nil))
		}
	})
}

// exit is the exit of a machine's process that a stop or a restart asked for.
// Nothing runs behind a machine here: it ends cleanly, and at once.
func (a *Advancer) exit() flaps.MachineEvent {
	now := a.clk.Now()
	return flaps.NewEvent(now, flaps.EventExit, string(flaps.StateStopped),
		flaps.ExitRequest(flaps.ExitEvent{RequestedStop: true}, now, 0))
}

// update applies a transition to a machine in the store.
func (a *Advancer) update(app, machineID string, fn func(m *flaps.Machine)) {
	_, err := a.store.UpdateMachine(app, machineID, func(m *flaps.Machine) error {
		fn(m)
		return nil
	})
	if err != nil {
		// A machine can be deleted out from under a pending transition; that is
		// expected, not an error worth surfacing.
		a.log.Debug("state advance skipped", "app", app, "machine", machineID, "err", err)
	}
}
