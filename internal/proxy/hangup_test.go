package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// raw sends a GET with the given Host on a connection of its own and returns
// all that comes back before the proxy closes the connection.
func (r *rig) raw(host string) string {
	r.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", host)
	got, err := io.ReadAll(conn)
	if err != nil {
		r.t.Fatalf("GET %s: read %q, then %v; want the proxy to close the connection", host, got, err)
	}
	return string(got)
}

// serving stores a machine of app with these services.
func (r *rig) serving(app, id string, state flaps.MachineState, services ...flaps.Service) {
	r.t.Helper()
	cfg := &flaps.MachineConfig{Image: "app", Services: services}
	if _, err := r.st.CreateMachine(app, flaps.Machine{ID: id, State: state, Region: "fra", Config: cfg}); err != nil {
		r.t.Fatal(err)
	}
}

// TestClosesWhenNothingServes: a request to an app with no machine, or whose
// machines have no service, gets no answer at all, as on Fly: the proxy closes
// the connection, and starts nothing.
func TestClosesWhenNothingServes(t *testing.T) {
	for name, machines := range map[string][]flaps.MachineState{
		"no machine":        nil,
		"one started":       {flaps.StateStarted},
		"one stopped":       {flaps.StateStopped},
		"one of each state": {flaps.StateStarted, flaps.StateStopped, flaps.StateSuspended},
	} {
		t.Run(name, func(t *testing.T) {
			ctl := &fakeCtl{}
			r := newRigWith(t, Config{}, ctl, nil)
			r.app("web")
			for i, state := range machines {
				r.serving("web", fmt.Sprint("m", i), state)
			}
			if got := r.raw("web.localhost"); got != "" {
				t.Fatalf("the proxy answered %q, want nothing", got)
			}
			if n := ctl.starts.Load(); n != 0 {
				t.Fatalf("the request started %d machines, want none", n)
			}
		})
	}
}

// TestAnswersWhenAServiceIsOutOfReach: an app that has a service, but none the
// proxy may route to, still gets an answer.
func TestAnswersWhenAServiceIsOutOfReach(t *testing.T) {
	web := flaps.Service{Protocol: "tcp", InternalPort: 1, Ports: []flaps.Port{{Port: 80, Handlers: []string{"http"}}}}
	for name, c := range map[string]struct {
		service  flaps.Service
		cordoned bool
	}{
		"cordoned": {web, true},
		"TCP only": {flaps.Service{Protocol: "tcp", InternalPort: 1, Ports: []flaps.Port{{Port: 5432}}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, Config{})
			r.app("web")
			r.serving("web", "a", flaps.StateStarted) // no service of its own
			r.serving("web", "b", flaps.StateStarted, c.service)
			if _, err := r.st.UpdateMachine("web", "b", func(m *flaps.Machine) error { m.Cordoned = c.cordoned; return nil }); err != nil {
				t.Fatal(err)
			}
			if resp, body := r.get("web.localhost", "/"); resp.StatusCode != http.StatusServiceUnavailable || !strings.HasPrefix(body, "PR04") {
				t.Fatalf("app with a service out of reach = %d %q, want 503 PR04", resp.StatusCode, body)
			}
		})
	}
}
