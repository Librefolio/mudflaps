package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// setDelays sets delays for app alone, as a client does.
func (h *harness) setDelays(app string, delays map[string]string) {
	h.t.Helper()
	if code, body := h.do(http.MethodPut, "/_mudflaps/apps/"+app+"/delays", delays, nil); code != http.StatusOK {
		h.t.Fatalf("set the delays of %s = %d %s", app, code, body)
	}
}

// ok performs a request that must succeed and decodes its answer into dst.
func (h *harness) ok(method, path string, body, dst any) {
	h.t.Helper()
	code, raw := h.do(method, path, body, nil)
	if code/100 != 2 {
		h.t.Fatalf("%s %s = %d %s", method, path, code, raw)
	}
	if dst != nil {
		h.mustJSON(raw, dst)
	}
}

// TestDelaysRoute: a PUT replaces an app's delays, a DELETE withdraws them, and
// a body that is not right changes nothing.
func TestDelaysRoute(t *testing.T) {
	h := newHarness(t)
	const path = "/_mudflaps/apps/demo/delays"
	is := func(method string, body any, want string) {
		t.Helper()
		if code, raw := h.do(method, path, body, nil); code != http.StatusOK || strings.TrimSpace(string(raw)) != want {
			t.Fatalf("%s %v = %d %s, want 200 %s", method, body, code, raw, want)
		}
	}
	is(http.MethodGet, nil, `{}`)
	all := map[string]string{}
	for _, name := range store.AppDelayNames {
		all[string(name)] = "3.5s"
	}
	h.setDelays("demo", all)
	var got map[string]string
	h.ok(http.MethodGet, path, nil, &got)
	if fmt.Sprint(got) != fmt.Sprint(all) {
		t.Fatalf("delays = %v, want %v", got, all)
	}
	is(http.MethodPut, map[string]string{"secrets_wait": "29s", "snapshot_delay": "0"}, `{"secrets_wait":"29s","snapshot_delay":"0s"}`)
	for body, want := range map[string]any{
		"unknown delay":  map[string]string{"secrets_wait": "1s", "start_delay": "3s"},
		"not negative":   map[string]string{"secrets_wait": "-1s"},
		"must be a dur":  map[string]string{"secrets_wait": "29"},
		"invalid JSON b": map[string]int{"secrets_wait": 29},
	} {
		if code, raw := h.do(http.MethodPut, path, want, nil); code != http.StatusBadRequest || !strings.Contains(string(raw), body) {
			t.Fatalf("PUT %v = %d %s, want 400 with %q", want, code, raw, body)
		}
	}
	is(http.MethodGet, nil, `{"secrets_wait":"29s","snapshot_delay":"0s"}`)
	is(http.MethodDelete, nil, `{}`)
	is(http.MethodGet, nil, `{}`)

	_, health := h.do(http.MethodGet, "/_mudflaps/health", nil, nil)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if route := method + " /_mudflaps/apps/{app}/delays"; !strings.Contains(string(health), route) {
			t.Fatalf("health does not list %s: %s", route, health)
		}
	}
}

// TestDelaysOfOneApp: every delay holds for the app it is set for, from before
// the app exists, and for no other. What is under way keeps its delay when the
// app's are withdrawn, and what was done before does not take on a new one.
func TestDelaysOfOneApp(t *testing.T) {
	h := newHarness(t)
	h.setDelays("slow", map[string]string{
		"update_promote_delay": "3s", "created_settle_delay": "3s", "volume_destroy_delay": "3s",
		"snapshot_delay": "3s", "certificate_issue_delay": "3s", "secrets_wait": "3s",
	})

	// observed is what a client reads of the app's operations.
	type observed struct{ update, created, start, volume, snapshot, cert string }
	type operations struct{ app, updated, created, deleted, snapshotted string }
	run := func(app string) operations {
		t.Helper()
		m := h.createStartedMachine(app)
		var created flaps.Machine
		h.ok(http.MethodPost, "/v1/apps/"+app+"/machines", flaps.CreateMachineRequest{
			Config: &flaps.MachineConfig{Image: "nginx"}, SkipLaunch: true,
		}, &created)
		h.ok(http.MethodPost, "/v1/apps/"+app+"/machines/"+m.ID, flaps.CreateMachineRequest{
			Config: &flaps.MachineConfig{Image: "nginx:2"}, SkipLaunch: true,
		}, nil)
		gone, kept := h.createVolume(app, flaps.CreateVolumeRequest{Name: "gone"}), h.createVolume(app, flaps.CreateVolumeRequest{Name: "kept"})
		h.ok(http.MethodDelete, "/v1/apps/"+app+"/volumes/"+gone.ID, nil, nil)
		h.ok(http.MethodPost, "/v1/apps/"+app+"/volumes/"+kept.ID+"/snapshots", nil, nil)
		h.ok(http.MethodPost, "/v1/apps/"+app+"/certificates/acme", flaps.CreateCertificateRequest{Hostname: app + ".example.com"}, nil)
		return operations{app, m.ID, created.ID, gone.ID, kept.ID}
	}
	observe := func(o operations) observed {
		t.Helper()
		var m, c flaps.Machine
		h.ok(http.MethodGet, "/v1/apps/"+o.app+"/machines/"+o.updated, nil, &m)
		h.ok(http.MethodGet, "/v1/apps/"+o.app+"/machines/"+o.created, nil, &c)
		seen := observed{update: m.Config.Image, created: string(c.State), start: "accepted", volume: "gone"}
		if c.State == flaps.StateCreated && o.app == "slow" { // elsewhere it would start
			code, _ := h.do(http.MethodPost, "/v1/apps/"+o.app+"/machines/"+o.created+"/start", nil, nil)
			seen.start = fmt.Sprint(code)
		}
		if code, raw := h.do(http.MethodGet, "/v1/apps/"+o.app+"/volumes/"+o.deleted, nil, nil); code == http.StatusOK {
			var v flaps.Volume
			h.mustJSON(raw, &v)
			seen.volume = v.State
		}
		var snaps []flaps.VolumeSnapshot
		h.ok(http.MethodGet, "/v1/apps/"+o.app+"/volumes/"+o.snapshotted+"/snapshots", nil, &snaps)
		seen.snapshot = snaps[len(snaps)-1].Status
		var cert flaps.CertificateDetailResponse
		h.ok(http.MethodGet, "/v1/apps/"+o.app+"/certificates/"+o.app+".example.com", nil, &cert)
		seen.cert = cert.Status
		return seen
	}
	is := func(o operations, want observed) {
		t.Helper()
		if got := observe(o); got != want {
			t.Fatalf("%s = %+v, want %+v", o.app, got, want)
		}
	}
	quick := observed{update: "nginx:2", created: "created", start: "accepted", volume: "gone", snapshot: "created", cert: "pending_validation"}
	taking := observed{update: "nginx", created: "created", start: "412", volume: "waiting_for_detach", snapshot: "waiting", cert: "pending_validation"}
	done := observed{update: "nginx:2", created: "stopped", start: "accepted", volume: "pending_destroy", snapshot: "created", cert: "active"}

	fast := run("fast") // first: booting a machine moves the clock
	slow := run("slow")
	is(slow, taking)
	is(fast, quick)
	h.ok(http.MethodDelete, "/_mudflaps/apps/slow/delays", nil, nil)
	h.setDelays("fast", map[string]string{
		"created_settle_delay": "1h", "volume_destroy_delay": "1h", "snapshot_delay": "1h", "certificate_issue_delay": "0s",
	})
	is(slow, taking)
	is(fast, quick)
	h.clk.Advance(3 * time.Second)
	is(slow, done)
	is(fast, quick)

	// Asking again for a certificate does not restart its issuance.
	for _, o := range []operations{slow, fast} {
		h.ok(http.MethodPost, "/v1/apps/"+o.app+"/certificates/acme", flaps.CreateCertificateRequest{Hostname: o.app + ".example.com"}, nil)
	}
	is(slow, done)
	is(fast, quick)
}

// TestDelaysGoWithTheApp: an app created again under the same name has none.
func TestDelaysGoWithTheApp(t *testing.T) {
	h := newHarness(t)
	h.createStartedMachine("demo")
	h.setDelays("demo", map[string]string{"secrets_wait": "1h"})
	h.ok(http.MethodDelete, "/v1/apps/demo?force=true", nil, nil)
	var got map[string]string
	h.ok(http.MethodGet, "/_mudflaps/apps/demo/delays", nil, &got)
	if len(got) != 0 {
		t.Fatalf("delays after the app is deleted = %v, want none", got)
	}
}

// TestDelaysOverTheOptions: a delay set for an app wins over the one mudflaps
// runs with, zero included; the others still hold.
func TestDelaysOverTheOptions(t *testing.T) {
	h := newHarnessWith(t, Options{SecretsWait: time.Hour, UpdatePromoteDelay: time.Hour})
	h.ts.Client().Timeout = 10 * time.Second // a read held for the hour would hang the test
	t.Cleanup(h.ts.CloseClientConnections)
	m := h.createStartedMachine("demo")
	h.setDelays("demo", map[string]string{"secrets_wait": "0s"})
	if code, body := h.do(http.MethodGet, "/v1/apps/demo/secrets?min_version=9", nil, nil); code != http.StatusInternalServerError {
		t.Fatalf("read of a version ahead = %d %s, want 500 at once", code, body)
	}
	h.ok(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil)
	h.ok(http.MethodGet, "/v1/apps/demo/machines/"+m.ID, nil, &m)
	if m.State != flaps.StateReplacing || m.Config.Image == "nginx:2" {
		t.Fatalf("machine = %s %s, want its update still waiting", m.State, m.Config.Image)
	}
}
