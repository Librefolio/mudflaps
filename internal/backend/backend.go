// Package backend defines the contract between the API layer and whatever
// realizes machines, volumes and apps behind it.
//
// The server owns the Machines-API semantics: request validation, leases,
// status codes, and the canonical state in internal/store — including the
// transient state a request sets synchronously (starting, stopping, …). A
// Backend does the work behind each operation and, for lifecycle calls,
// settles the machine into its resting state by writing to that same store
// once the work is done.
//
// The memory backend (internal/machine.Advancer) does no real work: it only
// moves states after short delays on the injected clock. A backend that runs
// real workloads implements the same interface.
//
// A backend settles a machine with store.SetMachineState, which also records
// the machine event (flaps.MachineEvent), or in a store update of its own, with
// Machine.AddEvent. The events are Fly's: the server records what the API asks
// of a machine, a backend what then happens to it — the exit of its process,
// its boots, its suspension. Both backends thus report the same history. The
// secret values a machine runs with, for a backend that injects them, come from
// store.SecretValues: those the app had when the machine's version was made, or
// none with skip_secrets.
package backend

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// ErrExecNotFound is what Exec returns when the command's executable does not
// exist in the machine. Fly refuses such an exec with 412 and this message
// rather than running it.
var ErrExecNotFound = errors.New("exec request failed: No such file or directory (os error 2)")

// The backends' names, for server.Options.Backend.
const (
	// Memory names the in-memory backend, the default.
	Memory = "memory"
	// Docker names the backend that runs machines as Docker containers.
	Docker = "docker"
)

// Addresser is implemented by backends whose machines can be reached over the
// network, which the proxy needs: MachineAddr returns the host (an IP or a
// name) where the machine's ports listen, as seen from mudflaps.
type Addresser interface {
	MachineAddr(ctx context.Context, app, machineID string) (string, error)
}

// APIServer is implemented by backends that expose the Machines API to the
// machines themselves, as Fly does with the /.fly/api socket. The server
// hands its HTTP handler over once it is built; the backend serves it,
// restricted to each machine's own app.
type APIServer interface {
	SetAPIHandler(h http.Handler)
}

// Snapshotter is implemented by backends whose volumes hold real data. The
// server keeps the snapshots' records and expiry in the store; the backend
// keeps their bytes. Without it, a snapshot is a record only (the memory
// backend).
type Snapshotter interface {
	// SnapshotVolume copies the volume's data, whether a machine uses it or
	// not, into snapshot snapshotID, and returns the data's size in bytes and
	// the stored snapshot's digest. The backend drops the copy at expiresAt
	// (on its clock), when the app is destroyed, and when it closes.
	SnapshotVolume(ctx context.Context, app string, v flaps.Volume, snapshotID string, expiresAt time.Time) (size int64, digest string, err error)
	// RestoreVolume fills v, just provisioned by CreateVolume, with the data
	// of a snapshot SnapshotVolume took for the same app.
	RestoreVolume(ctx context.Context, app string, v flaps.Volume, snapshotID string) error
}

// Backend realizes machine lifecycle operations and the resources around them.
// Methods are called concurrently from request handlers and must be safe for
// concurrent use.
//
// The seven lifecycle methods (Create … Destroy) return at once and do their
// work asynchronously: the server answers the client without waiting. A
// failure surfaces as the machine's state (`failed`), as it does on Fly when an
// accepted machine cannot boot, not as an error. A machine can be removed from
// the store while its work is pending (its app was deleted); the backend treats
// that as cancellation, not as an error.
type Backend interface {
	// Create boots a newly recorded machine (the server has stored it in
	// `creating`). The backend moves it through `starting` to `started`, or to
	// `failed` when it cannot boot.
	Create(app, machineID string)
	// Start boots a stopped or suspended machine (stored in `starting`) to
	// `started` or `failed`.
	Start(app, machineID string)
	// Stop halts a machine (stored in `stopping`), as how says, and settles it
	// in `stopped`.
	Stop(app, machineID string, how flaps.StopOptions)
	// Restart reboots a machine (stored in `restarting`) to `started` or
	// `failed`, stopping it as how says.
	Restart(app, machineID string, how flaps.StopOptions)
	// Suspend suspends a machine (stored in `suspending`) and settles it in
	// `suspended`.
	Suspend(app, machineID string)
	// Update moves the machine to the version the server has just minted: the
	// new config and instance_id are stored and the machine is in
	// `replacing`. The backend replaces whatever ran the previous version;
	// with launch it boots the new one and settles in `started` or `failed`,
	// without (skip_launch) it boots nothing and settles in `stopped`.
	Update(app, machineID string, launch bool)
	// Destroy tears a machine down (stored in `destroying`) and removes it
	// from the store once it is gone.
	Destroy(app, machineID string)

	// Signal delivers a signal (a validated name such as "SIGTERM") to the
	// machine's main process.
	Signal(ctx context.Context, app, machineID, signal string) error
	// Exec runs a command in the machine and returns its result, or
	// ErrExecNotFound when its executable does not exist. The request is known
	// to name a command.
	Exec(ctx context.Context, app, machineID string, req flaps.MachineExecRequest) (flaps.ExecResponse, error)
	// Ps lists the machine's processes.
	Ps(ctx context.Context, app, machineID string) ([]flaps.ProcessStat, error)

	// CreateVolume provisions a volume the server has just recorded. On error
	// the server drops the record and answers 500.
	CreateVolume(ctx context.Context, app string, v flaps.Volume) error
	// DestroyVolume releases a volume before the server drops its record. On
	// error the record stays and the server answers 500.
	DestroyVolume(ctx context.Context, app string, v flaps.Volume) error

	// CreateApp provisions what an app needs (for example its private
	// network) after the server has recorded it. On error the server drops
	// the record and answers 500.
	CreateApp(ctx context.Context, app flaps.App) error
	// DestroyApp releases everything the backend holds for an app — its
	// machines, volumes and network — before the server drops the app and
	// its machines from the store. On error the app stays and the server
	// answers 500.
	DestroyApp(ctx context.Context, app string) error
}
