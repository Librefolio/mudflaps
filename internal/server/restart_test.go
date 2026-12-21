package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// TestRestartReadsStarting: as on Fly, a restart answers {"ok": true} and the
// machine reads starting until it is started again, from started and from
// stopped alike.
func TestRestartReadsStarting(t *testing.T) {
	h := newHarness(t)
	m := h.createStartedMachine("demo")
	restart := func() {
		t.Helper()
		code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/restart", nil, nil)
		if code != http.StatusOK || strings.TrimSpace(string(body)) != `{"ok":true}` {
			t.Fatalf("restart = %d %s, want 200 {\"ok\":true}", code, body)
		}
		if got := h.getMachine("demo", m.ID).State; got != flaps.StateStarting {
			t.Fatalf("state right after the restart = %q, want starting", got)
		}
		h.clk.Advance(time.Hour)
		got := h.getMachine("demo", m.ID)
		if got.State != flaps.StateStarted || got.Events[0].Type != flaps.EventRestart {
			t.Fatalf("after the restart: state %q, last event %+v, want started and a restart", got.State, got.Events[0])
		}
	}
	restart()
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	restart()
}
