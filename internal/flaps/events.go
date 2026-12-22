package flaps

// MachineEvent is one entry of a machine's event history (the spec's
// MachineEvent). Timestamp is in Unix milliseconds.
type MachineEvent struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	Source    string `json:"source"`
	Timestamp int64  `json:"timestamp"`

	// Version is the machine's version (its instance_id) when the event was
	// recorded; AddEvent sets it. Internal: not part of the wire contract.
	Version string `json:"-"`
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
