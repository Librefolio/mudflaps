package flaps

// MachineEvent is one entry of a machine's event history (the spec's
// MachineEvent). Timestamp is in Unix milliseconds.
type MachineEvent struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	Source    string `json:"source"`
	Timestamp int64  `json:"timestamp"`
	// Request details an exit; other events carry none.
	Request *EventRequest `json:"request,omitempty"`

	// Version is the machine's version (its instance_id) when the event was
	// recorded; AddEvent sets it. Internal: not part of the wire contract.
	Version string `json:"-"`
}

// EventRequest is the detail of an exit event, in Fly's shape.
type EventRequest struct {
	ExitEvent *ExitEvent `json:"exit_event,omitempty"`
	// RestartCount is how many times the restart policy had started the
	// machine again, before this exit, since it was last started on request.
	RestartCount int `json:"restart_count"`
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

// The event types mudflaps records: the operation that brought the machine to
// the event's status, or "exit" when its main process ended on its own.
const (
	EventLaunch  = "launch"
	EventStart   = "start"
	EventStop    = "stop"
	EventRestart = "restart"
	EventSuspend = "suspend"
	EventUpdate  = "update"
	EventExit    = "exit"
)

// EventSourceFlyd is the source of events a backend records: the component
// that runs the machine, as flyd does on Fly.
const EventSourceFlyd = "flyd"

const (
	// MaxMachineEvents bounds how many events a machine keeps: the most the
	// events route lists.
	MaxMachineEvents = 50
	// MaxInlineEvents bounds how many of them a machine carries when it is
	// itself read (see Machine.MarshalJSON).
	MaxInlineEvents = 20
)

// AddEvent records ev as the machine's newest event, of its current version.
// Events are kept newest first, as flaps lists them, and only the latest
// MaxMachineEvents survive.
func (m *Machine) AddEvent(ev MachineEvent) {
	ev.Version = m.InstanceID
	m.Events = append([]MachineEvent{ev}, m.Events...)
	if len(m.Events) > MaxMachineEvents {
		m.Events = m.Events[:MaxMachineEvents]
	}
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
// asked of the machine since.
func (m *Machine) AwaitingRestart() bool {
	if m.State != StateStopped || len(m.Events) == 0 {
		return false
	}
	last := m.Events[0]
	return last.Type == EventExit && last.Request != nil && last.Request.ExitEvent != nil && last.Request.ExitEvent.Restarting
}
