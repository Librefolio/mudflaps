package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
)

// TestMachineSecretsFollowTheVersion: through the API, a machine's version is
// given the secrets of the moment it is made — at the create, launched or not,
// at the update, or at its promotion when updates wait — and neither a restart
// nor a stop and start changes them.
func TestMachineSecretsFollowTheVersion(t *testing.T) {
	for name, delay := range map[string]time.Duration{"at once": 0, "promoted later": 3 * time.Second} {
		t.Run(name, func(t *testing.T) {
			clk := clock.NewFake(time.Time{})
			s := New(Options{Version: "test", Clock: clk, UpdatePromoteDelay: delay})
			ts := httptest.NewServer(s.Handler())
			t.Cleanup(ts.Close)
			h := &harness{t: t, ts: ts, clk: clk}
			var m flaps.Machine
			set := func(value string) {
				t.Helper()
				if code, body := h.do(http.MethodPost, "/v1/apps/demo/secrets/TOKEN", flaps.SetAppSecretRequest{Value: value}, nil); code != http.StatusCreated {
					t.Fatalf("set secret: %d %s", code, body)
				}
			}
			want := func(when, value string) {
				t.Helper()
				if got, err := s.store.SecretValues("demo", m.ID); err != nil || got["TOKEN"] != value {
					t.Fatalf("%s: values = %v, %v; want TOKEN=%s", when, got, err, value)
				}
			}

			h.createStartedMachine("demo") // makes the app
			set("one")
			m = h.machineIn("demo", flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}, SkipLaunch: true})
			set("two")
			h.settle("demo", m.ID, "start", flaps.StateStarted)
			want("started after a create without launch", "one")
			h.settle("demo", m.ID, "restart", flaps.StateStarted)
			h.settle("demo", m.ID, "stop", flaps.StateStopped)
			h.settle("demo", m.ID, "start", flaps.StateStarted)
			want("after a restart, a stop and a start", "one")

			if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil); code != http.StatusOK {
				t.Fatalf("update: %d %s", code, body)
			}
			set("three")
			h.clk.Advance(time.Hour)
			if delay == 0 {
				want("after an update", "two")
			} else {
				want("after a promotion", "three")
			}
		})
	}
}
