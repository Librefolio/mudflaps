package docker

import (
	"context"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// watchRetry is how long the watcher waits before reopening a broken event
// stream.
const watchRetry = time.Second

// watch follows the daemon's container events for the namespace until the
// backend closes, reopening the stream when it breaks. A container that dies
// or is killed for running out of memory gets its machine re-checked (see
// checkExit); so does every started machine whenever the stream opens, for the
// exits of the time without one (a daemon that restarts takes its containers
// down, and may be back before the pings notice).
func (b *Backend) watch() {
	defer b.watchers.Done()
	for b.ctx.Err() == nil {
		err := b.client.Events(b.ctx, []string{"container"}, b.filter(), b.resync, func(ev Event) {
			if ev.Action != "die" && ev.Action != "oom" {
				return
			}
			app, machineID := ev.Actor.Attributes[LabelApp], ev.Actor.Attributes[LabelMachine]
			if app == "" || machineID == "" {
				return
			}
			b.enqueue(app, machineID, "exit", func(ctx context.Context) error {
				return b.checkExit(ctx, app, machineID)
			})
		})
		if err != nil {
			b.log.Warn("docker event stream broke; reopening", "err", err)
		}
		select {
		case <-b.ctx.Done():
		case <-time.After(watchRetry):
		}
	}
}

// checkExit runs on the machine's queue after every operation asked before
// the event: it settles a machine whose container stopped on its own. One that
// runs — again, or still — or that an operation moved out of started (a stop,
// an update, a destroy) is left alone. If the machine's restart policy applies,
// it settles in stopped and boots again after a pause (see rebootLater);
// otherwise in stopped after a clean exit, and in failed after a non-zero exit
// code or an OOM kill.
func (b *Backend) checkExit(ctx context.Context, app, machineID string) error {
	m, err := b.store.GetMachine(app, machineID)
	if err != nil || m.State != flaps.StateStarted {
		return nil
	}
	in, err := b.inspectMachine(ctx, app, machineID)
	if IsNotFound(err) {
		// Removed behind mudflaps' back: how it ended is not known.
		b.move(app, machineID, flaps.StateStarted, flaps.StateStopped, b.event(flaps.EventExit))
		return nil
	}
	if err != nil {
		return err
	}
	if in.State.Running {
		return nil
	}
	crashed := in.State.ExitCode != 0 || in.State.OOMKilled
	plan := b.reboots.decide(machineKey(app, machineID), m.Config.Restart, crashed, in.State.FinishedAt.Sub(in.State.StartedAt))
	state := flaps.StateStopped
	if crashed && !plan.again {
		state = flaps.StateFailed
	}
	ev := b.event(flaps.EventExit)
	exitedAt := in.State.FinishedAt
	if exitedAt.IsZero() {
		exitedAt = b.clk.Now()
	}
	ev.Request = &flaps.EventRequest{
		ExitEvent: &flaps.ExitEvent{
			Restarting:  plan.again,
			GuestSignal: -1,
			ExitCode:    in.State.ExitCode,
			Signal:      -1,
			OOMKilled:   in.State.OOMKilled,
			ExitedAt:    exitedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		},
		RestartCount: plan.count,
	}
	if b.move(app, machineID, flaps.StateStarted, state, ev) && plan.again {
		b.rebootLater(app, machineID, plan.delay)
	}
	return nil
}
