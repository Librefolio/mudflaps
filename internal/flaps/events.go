package flaps

import (
	"slices"
	"time"

	"github.com/intentius/mudflaps/internal/id"
)

// MachineEvent is one entry of a machine's event history (the spec's
// MachineEvent). Timestamp is in Unix milliseconds.
type MachineEvent struct {
	// ID sorts events by time, and those of one millisecond in the order they
	// were recorded, as Fly's does; AddEvent sets it when it is empty.
	ID        string `json:"id"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	Source    string `json:"source"`
	Timestamp int64  `json:"timestamp"`
	// Request is the event's detail, for the types that have one.
	Request *EventRequest `json:"request,omitempty"`

	// Version is the machine's version (its instance_id) when the event was
	// recorded; AddEvent sets it. Internal: not part of the wire contract.
	Version string `json:"-"`
}

// EventRequest is the detail of an event, in Fly's shape: each type of event
// has members of its own, and "start" "started" has none ({}).
type EventRequest struct {
	// Of an exit. RestartCount is how many times the restart policy had
	// started the machine again, before this exit, since it was last started
	// on request, but for a start that only cut a pause short.
	ExitEvent    *ExitEvent `json:"exit_event,omitempty"`
	RestartCount *int       `json:"restart_count,omitempty"`

	// Of a stop: always empty where it was measured.
	Reason *string `json:"reason,omitempty"`

	// Of a promotion: the version the new one takes over from, empty for a new
	// machine. The local version was empty in every event measured.
	PreviousVersion      *string `json:"previous_version,omitempty"`
	PreviousLocalVersion *string `json:"previous_local_version,omitempty"`

	// Of an update, on the version it replaces.
	NewVersion    string `json:"new_version,omitempty"`
	PersistRootfs string `json:"persist_rootfs,omitempty"`
}

// ExitEvent is how a machine's main process ended.
type ExitEvent struct {
	// RequestedStop is whether the API asked for the stop; false when the
	// process ended on its own.
	RequestedStop bool `json:"requested_stop"`
	// Restarting is whether the restart policy starts the machine again.
	Restarting bool `json:"restarting"`
	// The guest's own code, signal and error, and the signal and error next
	// to exit_code: on Fly 0, -1 and "" even when a process exits with a code
	// of its own, which is in ExitCode.
	GuestExitCode int    `json:"guest_exit_code"`
	GuestSignal   int    `json:"guest_signal"`
	GuestError    string `json:"guest_error"`
	ExitCode      int    `json:"exit_code"`
	Signal        int    `json:"signal"`
	Error         string `json:"error"`
	OOMKilled     bool   `json:"oom_killed"`
	// ExitedAt is in RFC 3339 with milliseconds.
	ExitedAt string `json:"exited_at"`
}

// The event types, as Fly names them.
const (
	EventLaunch     = "launch"
	EventPromote    = "promote"
	EventStart      = "start"
	EventStop       = "stop"
	EventRestart    = "restart"
	EventSuspension = "suspension"
	EventUpdate     = "update"
	EventExit       = "exit"
	// EventMetadataUpdate is a write of the machine's metadata; its status is
	// the state the machine is in.
	EventMetadataUpdate = "metadata_update"
)

// EventStatusPending is the status of the first steps of a version; every other
// status is a MachineState.
const EventStatusPending = "pending"

const (
	// EventSourceFlyd is the source of what happens to a machine: the
	// component that runs it, flyd on Fly.
	EventSourceFlyd = "flyd"
	// EventSourceUser is the source of what the API asks of a machine, also
	// when the machine itself asks, through /.fly/api.
	EventSourceUser = "user"
)

const (
	// MaxMachineEvents bounds how many events a machine keeps: the most the
	// events route lists.
	MaxMachineEvents = 50
	// MaxInlineEvents bounds how many of them a machine carries when it is
	// itself read (see Machine.MarshalJSON).
	MaxInlineEvents = 5
)

// NewEvent returns an event of something that happened to a machine at a time.
func NewEvent(at time.Time, eventType, status string, req *EventRequest) MachineEvent {
	return MachineEvent{Type: eventType, Status: status, Source: EventSourceFlyd, Timestamp: at.UnixMilli(), Request: req}
}

// RequestEvent returns the event of something the API asked of a machine.
func RequestEvent(at time.Time, eventType, status string, req *EventRequest) MachineEvent {
	ev := NewEvent(at, eventType, status, req)
	ev.Source = EventSourceUser
	return ev
}

// StartedEvent returns the event every boot of a machine ends with.
func StartedEvent(at time.Time) MachineEvent {
	return NewEvent(at, EventStart, string(StateStarted), &EventRequest{})
}

// ExitRequest is the detail of an exit; the caller fills in what it knows of it
// in exit.
func ExitRequest(exit ExitEvent, exitedAt time.Time, restartCount int) *EventRequest {
	exit.GuestSignal, exit.Signal = -1, -1
	exit.ExitedAt = exitedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00")
	return &EventRequest{ExitEvent: &exit, RestartCount: &restartCount}
}

// UpdateRequestEvent returns the event of an update on the version it replaces.
// mudflaps never keeps a root filesystem across versions.
func UpdateRequestEvent(at time.Time, newVersion string) MachineEvent {
	return RequestEvent(at, EventUpdate, string(StateReplacing),
		&EventRequest{NewVersion: newVersion, PersistRootfs: "PERSIST_ROOTFS_NEVER"})
}

// PromoteEvent returns the event of a version taking over from the machine's
// previous one, or, pending and with no previous version, of a new machine's.
func PromoteEvent(at time.Time, status, previousVersion string) MachineEvent {
	local := ""
	return NewEvent(at, EventPromote, status, &EventRequest{PreviousVersion: &previousVersion, PreviousLocalVersion: &local})
}

// LaunchEvents returns the events that version starts with when an update makes
// it, oldest first: they are recorded on it before it is the machine's.
func (m *Machine) LaunchEvents(at time.Time, version string) []MachineEvent {
	next := Machine{InstanceID: version, Events: slices.Clone(m.Events[:min(len(m.Events), 1)])}
	next.AddEvent(NewEvent(at, EventLaunch, EventStatusPending, nil))
	next.AddEvent(RequestEvent(at, EventLaunch, string(StateCreated), nil))
	return []MachineEvent{next.Events[1], next.Events[0]}
}

// AddEvent records ev as the machine's newest event, of its current version.
// Events are kept newest first, as flaps lists them, and only the latest
// MaxMachineEvents survive.
func (m *Machine) AddEvent(ev MachineEvent) {
	ev.Version = m.InstanceID
	if ev.ID == "" {
		after := ""
		if len(m.Events) > 0 {
			after = m.Events[0].ID
		}
		ev.ID = id.Event(ev.Timestamp, after)
	}
	m.Events = append([]MachineEvent{ev}, m.Events...)
	if len(m.Events) > MaxMachineEvents {
		m.Events = m.Events[:MaxMachineEvents]
	}
}

// RestReplaced ends the replacement of a machine whose new version its update
// does not launch: it rests in stopped, with an update event. One that a start
// was asked for meanwhile stays starting, with no event: it never rested, and
// that start boots the new version.
func (m *Machine) RestReplaced(at time.Time) {
	if m.State == StateStarting {
		return
	}
	m.SetState(StateStopped)
	m.AddEvent(NewEvent(at, EventUpdate, string(StateStopped), nil))
}

// lifecycleEvents returns the events of what the machine went through, newest
// first. A write of its metadata, which may come at any moment, is not one.
func (m *Machine) lifecycleEvents() []MachineEvent {
	return slices.DeleteFunc(slices.Clone(m.Events), func(ev MachineEvent) bool {
		return ev.Type == EventMetadataUpdate
	})
}

// AddRequestedExit records ev, the exit of the process that a stop or a restart
// has ended, unless the machine was not running: then nothing exited. An exit
// that no recorded request asked for (the proxy's autostop, see the server's
// StopMachine) keeps no detail, because Fly's is not known.
func (m *Machine) AddRequestedExit(ev MachineEvent) {
	events := m.lifecycleEvents()
	// When metadata writes have pushed every other event out, it was running for
	// all that is known.
	running := len(m.Events) == MaxMachineEvents && len(events) < len(m.Events)
	for _, before := range events {
		if before.Source != EventSourceUser {
			running = before.Status == string(StateStarted) || before.Status == string(StateSuspended)
			break
		}
	}
	if !running {
		return
	}
	if len(events) == 0 || events[0].Source != EventSourceUser {
		ev.Request = nil
	}
	m.AddEvent(ev)
}

// VersionEvents returns the events recorded since the machine took its current
// version, newest first.
func (m *Machine) VersionEvents() []MachineEvent {
	events := []MachineEvent{}
	for _, ev := range m.Events {
		if ev.Version == m.InstanceID {
			events = append(events, ev)
		}
	}
	return events
}

// AwaitingRestart reports whether the machine is stopped only until its restart
// policy starts it again: its process ended on its own, and nothing has been
// asked of the machine since but a stop, which is ignored there and leaves no
// event.
func (m *Machine) AwaitingRestart() bool {
	events := m.lifecycleEvents()
	return m.State == StateStopped && len(events) > 0 && events[0].restarts()
}

// PauseCutShort reports whether the machine is starting because a start came
// while it awaited its restart (see AwaitingRestart), and nothing has happened
// to it since.
func (m *Machine) PauseCutShort() bool {
	events := m.lifecycleEvents()
	for len(events) > 0 && events[0].Type == EventStart && events[0].Source == EventSourceUser {
		events = events[1:]
	}
	return m.State == StateStarting && len(events) > 0 && events[0].restarts()
}

// restarts reports whether ev is an exit that a restart policy answers.
func (ev MachineEvent) restarts() bool {
	return ev.Type == EventExit && ev.Request != nil && ev.Request.ExitEvent != nil && ev.Request.ExitEvent.Restarting
}
