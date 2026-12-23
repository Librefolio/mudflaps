package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// defaultExecTimeout bounds an exec whose request sets no timeout.
const defaultExecTimeout = 30 * time.Second

// serial runs jobs one at a time per key, in the order they were queued, each
// key on its own goroutine: operations on one machine never overlap, while
// different machines proceed in parallel.
type serial struct {
	mu     sync.Mutex
	queues map[string][]func()
	wg     sync.WaitGroup
}

func (s *serial) run(key string, job func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queues == nil {
		s.queues = map[string][]func(){}
	}
	jobs, running := s.queues[key]
	s.queues[key] = append(jobs, job)
	if running {
		return
	}
	s.wg.Add(1)
	go s.drain(key)
}

func (s *serial) drain(key string) {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		jobs := s.queues[key]
		if len(jobs) == 0 {
			delete(s.queues, key)
			s.mu.Unlock()
			return
		}
		job := jobs[0]
		s.queues[key] = jobs[1:]
		s.mu.Unlock()
		job()
	}
}

// flush waits until every queue whose key starts with prefix has run the jobs
// queued before the call, or ctx ends.
func (s *serial) flush(ctx context.Context, prefix string) error {
	s.mu.Lock()
	var done []chan struct{}
	for key, jobs := range s.queues {
		if strings.HasPrefix(key, prefix) {
			ch := make(chan struct{})
			s.queues[key] = append(jobs, func() { close(ch) })
			done = append(done, ch)
		}
	}
	s.mu.Unlock()
	for _, ch := range done {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// machineKey identifies a machine's queue; machineKey(app, "") prefixes the
// queues of all the app's machines.
func machineKey(app, machineID string) string { return app + "/" + machineID }

// enqueue runs op for a machine on its queue, with the backend's context —
// unless the machine's app is being destroyed by then (see DestroyApp).
func (b *Backend) enqueue(app, machineID, what string, op func(ctx context.Context) error) {
	b.jobs.run(machineKey(app, machineID), func() {
		if b.appClosed(app) {
			return
		}
		if err := op(b.ctx); err != nil && b.ctx.Err() == nil {
			b.log.Warn("docker machine operation failed", "op", what, "app", app, "machine", machineID, "err", err)
		}
	})
}

// settle moves the machine to state and records the event; a machine that is
// gone from the store (destroyed, app deleted) is a quiet cancellation.
func (b *Backend) settle(app, machineID string, state flaps.MachineState, eventType string) {
	b.written(app, machineID, b.store.SetMachineState(app, machineID, state, b.event(eventType)))
}

// settleStarted settles a machine whose boot, or resume, went well.
func (b *Backend) settleStarted(app, machineID string) {
	b.written(app, machineID, b.store.SetMachineState(app, machineID, flaps.StateStarted, flaps.StartedEvent(b.clk.Now())))
}

// record writes onto the machine what an operation did, with the same quiet
// cancellation as settle.
func (b *Backend) record(app, machineID string, fn func(m *flaps.Machine)) {
	_, err := b.store.UpdateMachine(app, machineID, func(m *flaps.Machine) error {
		fn(m)
		return nil
	})
	b.written(app, machineID, err)
}

// written logs a failed write of a machine that is still there.
func (b *Backend) written(app, machineID string, err error) {
	if err != nil && !errors.Is(err, store.ErrMachineNotFound) && !errors.Is(err, store.ErrAppNotFound) {
		b.log.Warn("docker settle failed", "app", app, "machine", machineID, "err", err)
	}
}

// event is a new event of the backend's; the store sets its status.
func (b *Backend) event(eventType string) flaps.MachineEvent {
	return flaps.NewEvent(b.clk.Now(), eventType, "", nil)
}

// requestedExit is the exit of a process that a stop or a restart has just
// ended, with what its container, stopped but still there, tells of it; count
// is how many times the restart policy had started the machine.
func (b *Backend) requestedExit(ctx context.Context, app, machineID string, count int) flaps.MachineEvent {
	ev := flaps.NewEvent(b.clk.Now(), flaps.EventExit, string(flaps.StateStopped), nil)
	if in, err := b.inspectMachine(ctx, app, machineID); err == nil {
		ev.Request = b.exitRequest(in.State, flaps.ExitEvent{RequestedStop: true}, count)
	}
	return ev
}

// exitRequest completes the detail of an exit with the state of the container
// that ended.
func (b *Backend) exitRequest(in ContainerState, exit flaps.ExitEvent, count int) *flaps.EventRequest {
	exit.ExitCode, exit.OOMKilled = in.ExitCode, in.OOMKilled
	at := in.FinishedAt
	if at.IsZero() {
		at = b.clk.Now()
	}
	return flaps.ExitRequest(exit, at, count)
}

// move is settle for a change nobody asked for: it reports false, changing
// nothing, when the machine is no longer in from — an operation has taken it
// over — or is gone.
func (b *Backend) move(app, machineID string, from, to flaps.MachineState, ev flaps.MachineEvent) bool {
	return b.store.MoveMachineState(app, machineID, from, to, ev) == nil
}

// settleFromContainer settles the machine on whatever state its container is
// actually in: the fallback when an operation fails part way.
func (b *Backend) settleFromContainer(ctx context.Context, app, machineID, eventType string) {
	state := flaps.StateStopped
	in, err := b.inspectMachine(ctx, app, machineID)
	switch {
	case err != nil:
	case in.State.Paused:
		state = flaps.StateSuspended
	case in.State.Running:
		state = flaps.StateStarted
	}
	b.settle(app, machineID, state, eventType)
}

// ---- lifecycle ----

// Create builds the machine's container — pulling its image when missing —
// and boots it. A pull or create failure, or the UnpullableImage sentinel,
// settles the machine in failed.
func (b *Backend) Create(app, machineID string) {
	b.enqueue(app, machineID, "create", func(ctx context.Context) error {
		b.reboots.forget(machineKey(app, machineID))
		return b.boot(ctx, app, machineID, flaps.EventLaunch)
	})
}

// Start resumes a suspended machine, keeping its root filesystem, and boots
// any other on a new container: as on Fly, a machine started again after a
// stop (or an exit) gets a fresh root filesystem, while its volumes keep their
// data. A machine with no container (after skip_launch) gets its first one. One
// that waits for its restart policy does not wait any longer: as on Fly, that
// restart comes at once, with its event, and is one of the policy's.
func (b *Backend) Start(app, machineID string) {
	b.enqueue(app, machineID, "start", func(ctx context.Context) error {
		if m, err := b.store.GetMachine(app, machineID); err == nil && m.PauseCutShort() {
			b.reboots.cutShort(machineKey(app, machineID))
			b.record(app, machineID, func(m *flaps.Machine) {
				m.AddEvent(flaps.NewEvent(b.clk.Now(), flaps.EventRestart, string(flaps.StateStarting), nil))
			})
		} else {
			b.reboots.forget(machineKey(app, machineID))
		}
		in, err := b.inspectMachine(ctx, app, machineID)
		switch {
		case IsNotFound(err):
			return b.boot(ctx, app, machineID, flaps.EventStart)
		case err != nil:
			b.settle(app, machineID, flaps.StateFailed, flaps.EventStart)
			return err
		case in.State.Paused:
			if err := b.client.UnpauseContainer(ctx, in.ID); err != nil {
				b.settleFromContainer(ctx, app, machineID, flaps.EventStart)
				return err
			}
		case in.State.Running:
		default:
			if err := b.removeContainer(ctx, in.ID); err != nil {
				b.settleFromContainer(ctx, app, machineID, flaps.EventStart)
				return err
			}
			return b.boot(ctx, app, machineID, flaps.EventStart)
		}
		b.settleStarted(app, machineID)
		return nil
	})
}

// stopContainer stops a machine's container, if there is one, as how says; what
// how leaves out is the container's own, set at its creation from
// config.stop_config.
func (b *Backend) stopContainer(ctx context.Context, name string, how flaps.StopOptions) error {
	var timeout *int
	if how.Timeout > 0 {
		secs := wholeSeconds(how.Timeout)
		timeout = &secs
	}
	if err := b.client.StopContainer(ctx, name, how.Signal, timeout); err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}

// Stop stops the container and settles in stopped.
func (b *Backend) Stop(app, machineID string, how flaps.StopOptions) {
	b.enqueue(app, machineID, "stop", func(ctx context.Context) error {
		count := b.reboots.forget(machineKey(app, machineID))
		if err := b.stopContainer(ctx, b.containerName(app, machineID), how); err != nil {
			b.settleFromContainer(ctx, app, machineID, flaps.EventStop)
			return err
		}
		exit := b.requestedExit(ctx, app, machineID, count)
		b.record(app, machineID, func(m *flaps.Machine) {
			m.SetState(flaps.StateStopped)
			m.AddRequestedExit(exit)
		})
		return nil
	})
}

// Restart replaces the container with a new one, as Fly boots a restarted
// machine afresh.
func (b *Backend) Restart(app, machineID string, how flaps.StopOptions) {
	b.enqueue(app, machineID, "restart", func(ctx context.Context) error {
		count := b.reboots.forget(machineKey(app, machineID))
		// As on Fly, a restart boots the machine afresh: the container is
		// stopped and replaced, so the root filesystem is the image's again;
		// the volumes keep their data.
		name := b.containerName(app, machineID)
		if err := b.stopContainer(ctx, name, how); err != nil {
			b.settleFromContainer(ctx, app, machineID, flaps.EventRestart)
			return err
		}
		exit := b.requestedExit(ctx, app, machineID, count)
		b.record(app, machineID, func(m *flaps.Machine) { m.AddRequestedExit(exit) })
		if err := b.removeContainer(ctx, name); err != nil {
			b.settleFromContainer(ctx, app, machineID, flaps.EventRestart)
			return err
		}
		b.record(app, machineID, func(m *flaps.Machine) {
			m.AddEvent(flaps.NewEvent(b.clk.Now(), flaps.EventRestart, string(flaps.StateStarting), nil))
		})
		return b.boot(ctx, app, machineID, flaps.EventRestart)
	})
}

// Suspend pauses the container (docker pause); Start resumes it.
func (b *Backend) Suspend(app, machineID string) {
	b.enqueue(app, machineID, "suspend", func(ctx context.Context) error {
		if err := b.client.PauseContainer(ctx, b.containerName(app, machineID)); err != nil {
			b.reboots.forget(machineKey(app, machineID))
			b.settleFromContainer(ctx, app, machineID, flaps.EventSuspension)
			return err
		}
		b.settle(app, machineID, flaps.StateSuspended, flaps.EventSuspension)
		return nil
	})
}

// Update replaces the container with one built from the new config: the old
// one is stopped as config.stop_config says and removed, its named volumes
// stay, and the new one boots on them. Without launch (skip_launch) nothing
// boots: the machine rests in stopped without a container, and its next start
// creates one from the new config. A start asked for meanwhile is next in the
// queue, and the machine does not read stopped before it.
func (b *Backend) Update(app, machineID string, launch bool) {
	b.enqueue(app, machineID, "update", func(ctx context.Context) error {
		b.reboots.forget(machineKey(app, machineID))
		name := b.containerName(app, machineID)
		if err := b.client.StopContainer(ctx, name, "", nil); err != nil && !IsNotFound(err) {
			b.log.Warn("docker update: stop of the old container failed", "app", app, "machine", machineID, "err", err)
		}
		if err := b.removeContainer(ctx, name); err != nil {
			b.settle(app, machineID, flaps.StateFailed, flaps.EventUpdate)
			return err
		}
		if !launch {
			b.record(app, machineID, func(m *flaps.Machine) { m.RestReplaced(b.clk.Now()) })
			return nil
		}
		return b.boot(ctx, app, machineID, flaps.EventUpdate)
	})
}

// Destroy removes the container, forcibly, and then the machine from the
// store, as the memory backend reaps it.
func (b *Backend) Destroy(app, machineID string) {
	b.enqueue(app, machineID, "destroy", func(ctx context.Context) error {
		b.reboots.forget(machineKey(app, machineID))
		if err := b.removeContainer(ctx, b.containerName(app, machineID)); err != nil {
			return err
		}
		if b.api != nil {
			b.api.close(app, machineID)
		}
		if err := b.store.DeleteMachine(app, machineID); err != nil &&
			!errors.Is(err, store.ErrMachineNotFound) && !errors.Is(err, store.ErrAppNotFound) {
			return err
		}
		return nil
	})
}

// boot creates the machine's container from its current record and starts
// it, settling in started — or, when that is not possible, in failed, with an
// event of type eventType, the operation that asked for the boot.
func (b *Backend) boot(ctx context.Context, app, machineID, eventType string) error {
	m, err := b.store.GetMachine(app, machineID)
	if err != nil {
		return nil // gone: nothing to boot
	}
	if m.Config.FailsToBoot() {
		// The failure-injection sentinel fails like a pull would, without
		// asking a registry.
		b.settle(app, machineID, flaps.StateFailed, eventType)
		return nil
	}
	if err := b.bootContainer(ctx, app, m); err != nil {
		b.settle(app, machineID, flaps.StateFailed, eventType)
		return err
	}
	b.settleStarted(app, machineID)
	return nil
}

func (b *Backend) bootContainer(ctx context.Context, app string, m flaps.Machine) error {
	secrets, err := b.store.SecretValues(app, m.ID)
	if err != nil {
		return err
	}
	plan, err := b.plan(app, m, secrets)
	if err != nil {
		return err
	}
	apiMount, err := b.ensureFlyAPI(ctx, app, m.ID)
	if err != nil {
		return err
	}
	if apiMount != nil {
		plan.spec.HostConfig.Mounts = append(plan.spec.HostConfig.Mounts, *apiMount)
	}
	if err := b.ensureImage(ctx, plan.spec.Image); err != nil {
		return err
	}
	var volumes []string
	for _, mt := range m.Config.Mounts {
		if mt.Volume != "" {
			volumes = append(volumes, mt.Volume)
			b.noteVolumeImage(app, mt.Volume, plan.spec.Image)
		}
	}
	cid, err := b.createContainer(ctx, app, volumes, plan.name, plan.spec)
	if IsConflict(err) {
		// A container of this machine survived an earlier attempt: replace it.
		if err := b.removeContainer(ctx, plan.name); err != nil {
			return err
		}
		cid, err = b.createContainer(ctx, app, volumes, plan.name, plan.spec)
	}
	if err != nil {
		return err
	}
	if len(plan.files) > 0 {
		archive, err := tarFiles(plan.files)
		if err != nil {
			return err
		}
		if err := b.client.CopyToContainer(ctx, cid, "/", archive); err != nil {
			return fmt.Errorf("config.files: %w", err)
		}
	}
	return b.client.StartContainer(ctx, cid)
}

// createContainer creates a container once it has checked that the app's
// volumes it mounts (by ID) still exist: for a named volume that is missing,
// Docker would create an empty one, without mudflaps' labels. Volume removals
// wait until the container exists — and then the daemon refuses to remove a
// volume in use.
func (b *Backend) createContainer(ctx context.Context, app string, volumes []string, name string, spec ContainerSpec) (string, error) {
	b.volumes.RLock()
	defer b.volumes.RUnlock()
	for _, id := range volumes {
		if _, err := b.inspectVolume(ctx, app, id); IsNotFound(err) {
			return "", fmt.Errorf("volume %s does not exist any more", id)
		} else if err != nil {
			return "", fmt.Errorf("volume %s: %w", id, err)
		}
	}
	return b.client.CreateContainer(ctx, name, b.cfg.Platform, spec)
}

// removeVolume removes a Docker volume once no container creation that
// checked it is under way (see createContainer).
func (b *Backend) removeVolume(ctx context.Context, name string, force bool) error {
	b.volumes.Lock()
	defer b.volumes.Unlock()
	return b.client.RemoveVolume(ctx, name, force)
}

// removeContainer removes a container forcibly. When the daemon is already
// removing it — for another operation of mudflaps, or for someone else — it
// waits for that removal instead of failing on the daemon's 409. A container
// that is gone counts as removed.
func (b *Backend) removeContainer(ctx context.Context, id string) error {
	err := b.client.RemoveContainer(ctx, id, true)
	if IsRemovalInProgress(err) {
		err = b.client.WaitContainerRemoved(ctx, id)
	}
	if IsNotFound(err) {
		return nil
	}
	return err
}

// ensureImage pulls the image for the configured platform unless it is
// already present.
func (b *Backend) ensureImage(ctx context.Context, ref string) error {
	ok, err := b.client.ImageExists(ctx, ref)
	if err != nil || ok {
		return err
	}
	return b.client.PullImage(ctx, ref, b.cfg.Platform)
}

// ---- exec, signal, ps ----

// Exec runs the command in the machine's running container and returns its
// output and exit code. The deprecated single-string cmd is split on spaces.
// stdin is not supported; the request's timeout (default 30s) bounds the run.
func (b *Backend) Exec(ctx context.Context, app, machineID string, req flaps.MachineExecRequest) (flaps.ExecResponse, error) {
	if req.Stdin != "" {
		return flaps.ExecResponse{}, errors.New("exec with stdin is not supported by the docker backend")
	}
	cmd := req.Command
	if len(cmd) == 0 {
		cmd = strings.Fields(req.Cmd)
	}
	timeout := defaultExecTimeout
	if req.Timeout > 0 {
		timeout = time.Duration(req.Timeout) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Fly runs the command as root in /, with HOME=/, whatever the image's
	// USER and WORKDIR.
	execID, err := b.client.ExecCreate(ctx, b.containerName(app, machineID), ExecConfig{Cmd: cmd, WorkingDir: "/", User: "0", Env: []string{"HOME=/"}})
	if err != nil {
		return flaps.ExecResponse{}, err
	}
	stdout, stderr, err := b.client.ExecStart(ctx, execID)
	if err != nil {
		if ctx.Err() != nil {
			return flaps.ExecResponse{}, fmt.Errorf("exec timed out after %s", timeout)
		}
		return flaps.ExecResponse{}, err
	}
	in, err := b.client.InspectExec(ctx, execID)
	if err != nil {
		return flaps.ExecResponse{}, err
	}
	if in.ExitCode == 127 && len(stderr) == 0 && execNotFound(stdout) {
		return flaps.ExecResponse{}, backend.ErrExecNotFound
	}
	return flaps.ExecResponse{ExitCode: in.ExitCode, Stdout: string(stdout), Stderr: string(stderr)}, nil
}

// execNotFound recognizes what the daemon writes when an exec's executable
// does not exist (exit 127): the runtime's start error, on stdout, such as
// `OCI runtime exec failed: exec failed: unable to start container process:
// exec: "/x": stat /x: no such file or directory`, or `… executable file not
// found in $PATH`. A command that runs and exits 127 itself (sh -c with a
// missing command) writes its own message to stderr instead.
func execNotFound(stdout []byte) bool {
	s := string(stdout)
	return strings.HasPrefix(s, "OCI runtime exec failed:") &&
		(strings.Contains(s, "no such file or directory") || strings.Contains(s, "executable file not found"))
}

// Signal sends the signal to the container's main process.
func (b *Backend) Signal(ctx context.Context, app, machineID, signal string) error {
	return b.client.KillContainer(ctx, b.containerName(app, machineID), signal)
}

// Ps lists the container's processes from docker top.
func (b *Backend) Ps(ctx context.Context, app, machineID string) ([]flaps.ProcessStat, error) {
	top, err := b.client.TopContainer(ctx, b.containerName(app, machineID), "-o pid,rss,args")
	if err != nil {
		return nil, err
	}
	col := func(names ...string) int {
		for i, t := range top.Titles {
			for _, n := range names {
				if strings.EqualFold(t, n) {
					return i
				}
			}
		}
		return -1
	}
	pidCol, rssCol, cmdCol := col("PID"), col("RSS"), col("COMMAND", "CMD")
	out := []flaps.ProcessStat{}
	for _, row := range top.Processes {
		p := flaps.ProcessStat{Directory: "/", ListenSockets: []flaps.ListenSocket{}}
		if pidCol >= 0 && pidCol < len(row) {
			p.PID, _ = strconv.Atoi(row[pidCol])
		}
		if rssCol >= 0 && rssCol < len(row) {
			kb, _ := strconv.Atoi(row[rssCol])
			p.RSS = kb * 1024
		}
		if cmdCol >= 0 && cmdCol < len(row) {
			p.Command = row[cmdCol]
		}
		out = append(out, p)
	}
	return out, nil
}

// cleanOnExitTimeout bounds the removal of the namespace's resources on Close.
const cleanOnExitTimeout = time.Minute

// Close stops the backend's background work — the event watcher and the
// operations already queued — and waits for it. Containers, networks and
// volumes stay, unless cfg.CleanOnExit asks to remove them all.
func (b *Backend) Close() error {
	b.cancel()
	b.watchers.Wait()
	b.reboots.close()
	b.jobs.wg.Wait()
	if b.api != nil {
		b.api.closeAll()
	}
	b.forgetSnapshots()
	_ = os.RemoveAll(b.dataRoot)
	if !b.cfg.CleanOnExit {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanOnExitTimeout)
	defer cancel()
	r, err := b.listNamespace(ctx)
	if err != nil {
		return err
	}
	if found := r.names(); len(found) > 0 {
		b.log.Info("removing the namespace's docker resources on exit", "namespace", b.cfg.Namespace, "resources", strings.Join(found, ", "))
	}
	return b.removeNamespace(ctx, r)
}
