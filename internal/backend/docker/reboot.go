package docker

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
)

// The backend applies config.restart itself: Docker would start the same
// container again, root filesystem and all, while a machine that Fly starts
// again gets a fresh one. The pauses are those of Docker's own policies, which
// also fit what was measured on Fly (0.4 to 10.2 s over the third to the
// eighth crash in a row): the first is rebootDelayMin, each one doubles, up to
// rebootDelayMax, and a machine that ran for rebootSteady starts over.
const (
	rebootDelayMin = 100 * time.Millisecond
	rebootDelayMax = time.Minute
	rebootSteady   = 10 * time.Second
)

// reboots holds, by machine key, what the restart policy has done to each
// machine since it was last started, stopped or updated on request. A start
// that only cuts a pause short does not count.
type reboots struct {
	mu        sync.Mutex
	byMachine map[string]*rebootState
	closed    bool
}

type rebootState struct {
	count int           // how many times it has started the machine again
	delay time.Duration // the last pause
	timer clock.Timer   // ends the pause under way
}

// rebootPlan is what the policy does about an exit: whether it starts the
// machine again, after which pause, and how many times it already had.
type rebootPlan struct {
	again bool
	delay time.Duration
	count int
}

// decide applies a restart policy to the exit of a machine that ran for ran:
// "always" starts it again, "on-failure" only after a crash and at most
// max_retries times (0: no limit); anything else, or no policy, never.
func (r *reboots) decide(key string, policy *flaps.Restart, crashed bool, ran time.Duration) rebootPlan {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.byMachine[key]
	if st == nil {
		st = &rebootState{}
	}
	p := rebootPlan{count: st.count}
	if policy != nil {
		switch policy.Policy {
		case "always":
			p.again = true
		case "on-failure":
			p.again = crashed && (policy.MaxRetries == 0 || st.count < policy.MaxRetries)
		}
	}
	if !p.again || r.closed {
		return p
	}
	st.count++
	st.pause(ran)
	p.delay = st.delay
	if r.byMachine == nil {
		r.byMachine = map[string]*rebootState{}
	}
	r.byMachine[key] = st
	return p
}

// pause sets the next pause, after the machine ran for ran.
func (st *rebootState) pause(ran time.Duration) {
	if st.delay == 0 || ran >= rebootSteady {
		st.delay = rebootDelayMin
		return
	}
	st.delay = min(2*st.delay, rebootDelayMax)
}

// forget drops what is known of a machine, with the pause under way: an
// operation has taken it over. It returns how many times the policy had started
// the machine again.
func (r *reboots) forget(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	if st := r.byMachine[key]; st != nil {
		count = st.count
	}
	r.drop(key)
	return count
}

// cutShort ends the pause under way, if any, because the machine starts now; the
// count and the pauses go on from there.
func (r *reboots) cutShort(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.byMachine[key]; st != nil && st.timer != nil {
		st.timer.Stop()
	}
}

// forgetApp forgets every machine of an app.
func (r *reboots) forgetApp(app string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.byMachine {
		if strings.HasPrefix(key, machineKey(app, "")) {
			r.drop(key)
		}
	}
}

// close forgets every machine and lets no pause start or end any more.
func (r *reboots) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for key := range r.byMachine {
		r.drop(key)
	}
}

func (r *reboots) drop(key string) {
	if st := r.byMachine[key]; st != nil && st.timer != nil {
		st.timer.Stop()
	}
	delete(r.byMachine, key)
}

// rebootLater starts the machine again after a pause, unless an operation
// takes it over first.
func (b *Backend) rebootLater(app, machineID string, delay time.Duration) {
	key := machineKey(app, machineID)
	r := &b.reboots
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.byMachine[key]
	if st == nil {
		return
	}
	st.timer = b.clk.AfterFunc(delay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.byMachine[key] != st {
			return
		}
		b.enqueue(app, machineID, "reboot", func(ctx context.Context) error {
			return b.reboot(ctx, app, machineID)
		})
	})
}

// reboot ends a pause: the machine boots on a new container, with the secrets
// of its version, as a start would. It runs on the machine's queue; a machine
// that an operation has taken over meanwhile is left alone. If the daemon does
// not remove the old container, it is asked again at the pace of the pings.
func (b *Backend) reboot(ctx context.Context, app, machineID string) error {
	m, err := b.store.GetMachine(app, machineID)
	if err != nil || !m.AwaitingRestart() {
		return nil
	}
	if err := b.removeContainer(ctx, b.containerName(app, machineID)); err != nil {
		b.rebootLater(app, machineID, b.cfg.PingInterval)
		return err
	}
	if !b.move(app, machineID, flaps.StateStopped, flaps.StateStarting, b.event(flaps.EventRestart)) {
		return nil
	}
	return b.boot(ctx, app, machineID, flaps.EventStart)
}
