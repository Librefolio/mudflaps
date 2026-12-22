package server

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
)

// setSecret sets a secret of app and returns its version.
func (h *harness) setSecret(app, name string) uint64 {
	h.t.Helper()
	code, body := h.do(http.MethodPost, "/v1/apps/"+app+"/secrets/"+name, flaps.SetAppSecretRequest{Value: "x"}, nil)
	if code != http.StatusCreated {
		h.t.Fatalf("set %s = %d %s", name, code, body)
	}
	var set flaps.SetAppSecretResp
	h.mustJSON(body, &set)
	return set.Version
}

// gaveUp is the body of a read whose min_version is not reached, as captured
// from Fly.
const gaveUp = `{"error":"unavailable: 502 Bad Gateway"}`

// TestSecretsMinVersion: a read answers at once when the version is there, for
// any app's change, and otherwise gives up as Fly does.
func TestSecretsMinVersion(t *testing.T) {
	h := newHarness(t)
	h.createStartedMachine("demo")
	h.createStartedMachine("other")
	v := h.setSecret("demo", "TOKEN")
	for _, path := range []string{"/v1/apps/demo/secrets", "/v1/apps/demo/secrets/TOKEN"} {
		at := func(version any) (int, string) {
			code, body := h.do(http.MethodGet, fmt.Sprintf("%s?min_version=%v", path, version), nil, nil)
			return code, strings.TrimSpace(string(body))
		}
		// A min_version that is not a number is ignored.
		for _, there := range []any{0, v, "", "latest", -1} {
			if code, body := at(there); code != http.StatusOK || !strings.Contains(body, "TOKEN") {
				t.Fatalf("GET %s, min_version %v = %d %s, want the secrets", path, there, code, body)
			}
		}
		if code, body := at(v + 1); code != http.StatusInternalServerError || body != gaveUp {
			t.Fatalf("GET %s ahead of the version = %d %s, want 500 %s", path, code, body, gaveUp)
		}
		v = h.setSecret("other", "TOKEN")
		if code, body := at(v); code != http.StatusOK {
			t.Fatalf("GET %s at another app's version = %d %s, want 200", path, code, body)
		}
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/nope/secrets?min_version=1", nil, nil); code != http.StatusNotFound {
		t.Fatalf("a missing app = %d, want 404", code)
	}
}

// TestSecretsWait: with a SecretsWait the read is held until the version is
// there, or until the wait is over.
func TestSecretsWait(t *testing.T) {
	const wait = 29 * time.Second
	h := newHarnessWith(t, Options{SecretsWait: wait})
	// A read still held when the test fails would keep the server from closing.
	t.Cleanup(h.ts.CloseClientConnections)
	h.createStartedMachine("demo")
	h.createStartedMachine("other")
	v := h.setSecret("demo", "TOKEN")

	type answer struct {
		code int
		body string
	}
	read := func(version uint64) chan answer {
		done := make(chan answer, 1)
		go func() {
			code, body := h.do(http.MethodGet, fmt.Sprintf("/v1/apps/demo/secrets?min_version=%d", version), nil, nil)
			done <- answer{code, strings.TrimSpace(string(body))}
		}()
		return done
	}
	held := func(done chan answer) {
		t.Helper()
		select {
		case a := <-done:
			t.Fatalf("the read answered %d %s, want it held", a.code, a.body)
		case <-time.After(5 * waitPollInterval):
		}
	}
	answered := func(done chan answer) answer {
		t.Helper()
		select {
		case a := <-done:
			return a
		case <-time.After(10 * time.Second):
			t.Fatal("the read is still held")
			return answer{}
		}
	}

	if a := answered(read(v)); a.code != http.StatusOK {
		t.Fatalf("a version already there = %+v, want 200 at once", a)
	}
	done := read(v + 1)
	held(done)
	h.setSecret("other", "TOKEN")
	if a := answered(done); a.code != http.StatusOK || !strings.Contains(a.body, "TOKEN") {
		t.Fatalf("a version reached meanwhile = %+v, want 200", a)
	}
	done = read(v + 100)
	held(done)
	h.clk.Advance(wait - time.Millisecond)
	held(done)
	h.clk.Advance(time.Millisecond)
	if a := answered(done); a.code != http.StatusInternalServerError || a.body != gaveUp {
		t.Fatalf("a version never reached = %+v, want 500 %s", a, gaveUp)
	}
	done = read(v + 100)
	held(done)
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo?force=true", nil, nil); code != http.StatusAccepted {
		t.Fatalf("delete app = %d %s", code, body)
	}
	if a := answered(done); a.code != http.StatusNotFound {
		t.Fatalf("the app deleted meanwhile = %+v, want 404", a)
	}
}

// TestSecretsVersionRate: a version ahead comes on its own.
func TestSecretsVersionRate(t *testing.T) {
	h := newHarnessWith(t, Options{SecretsVersionRate: 8})
	h.createStartedMachine("demo")
	ahead := h.setSecret("demo", "TOKEN") + 80
	read := func() int {
		t.Helper()
		code, _ := h.do(http.MethodGet, fmt.Sprintf("/v1/apps/demo/secrets?min_version=%d", ahead), nil, nil)
		return code
	}
	h.clk.Advance(9 * time.Second)
	if code := read(); code != http.StatusInternalServerError {
		t.Fatalf("read before the version comes = %d, want 500", code)
	}
	h.clk.Advance(time.Second)
	if code := read(); code != http.StatusOK {
		t.Fatalf("read once the version is there = %d, want 200", code)
	}
}

// TestUpdateWaitsForItsSecrets: as on Fly, an update that asks for a secrets
// version still to come is accepted, and the machine reads replacing, its old
// version in place, until that version is there; the new version has the
// secrets of that moment. The promote delay is not added to the wait: the
// longer of the two counts.
func TestUpdateWaitsForItsSecrets(t *testing.T) {
	const secretsIn = 10 * time.Second // 80 versions, at 8 a second
	for _, c := range []struct{ promote, want time.Duration }{
		{0, secretsIn}, {3 * time.Second, secretsIn}, {15 * time.Second, 15 * time.Second},
	} {
		t.Run(c.promote.String(), func(t *testing.T) {
			clk := clock.NewFake(time.Time{})
			s := New(Options{Version: "test", Clock: clk, SecretsVersionRate: 8, UpdatePromoteDelay: c.promote})
			ts := httptest.NewServer(s.Handler())
			t.Cleanup(ts.Close)
			h := &harness{t: t, ts: ts, clk: clk}
			m := h.createStartedMachine("demo")
			ahead := h.setSecret("demo", "OLD") + 80
			code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{
				Config: &flaps.MachineConfig{Image: "nginx:2"}, MinSecretsVersion: &ahead,
			}, nil)
			var answer flaps.Machine
			h.mustJSON(body, &answer)
			if code != http.StatusOK || answer.State != flaps.StateCreated || answer.InstanceID == m.InstanceID {
				t.Fatalf("update = %d %s, want 200 with a new version, created", code, body)
			}
			h.setSecret("demo", "NEW")

			h.clk.Advance(c.want - time.Millisecond)
			if got := h.getMachine("demo", m.ID); got.State != flaps.StateReplacing || got.InstanceID != m.InstanceID || got.Config.Image != m.Config.Image {
				t.Fatalf("before the version comes: %s, instance %s, image %s; want replacing, the old ones", got.State, got.InstanceID, got.Config.Image)
			}
			if values, _ := s.store.SecretValues("demo", m.ID); values["NEW"] != "" {
				t.Fatal("the old version was given the new secret")
			}
			h.clk.Advance(time.Millisecond)
			if got := h.getMachine("demo", m.ID); got.InstanceID != answer.InstanceID || got.Config.Image != "nginx:2" {
				t.Fatalf("once the version is there: instance %s, image %s; want the new ones", got.InstanceID, got.Config.Image)
			}
			if values, _ := s.store.SecretValues("demo", m.ID); values["NEW"] == "" {
				t.Fatal("the new version lacks the secret set while it waited")
			}
			h.clk.Advance(time.Hour)
			if got := h.getMachine("demo", m.ID); got.State != flaps.StateStarted {
				t.Fatalf("in the end the machine is %s, want started", got.State)
			}
		})
	}
}

// TestSecretsToComeRefused: with a version that moves, a create does not wait
// for one to come, nor does an update that replaces nothing, nor any for one
// too far to ever come.
func TestSecretsToComeRefused(t *testing.T) {
	h := newHarnessWith(t, Options{SecretsVersionRate: 8, UpdatePromoteDelay: time.Second})
	started := h.createStartedMachine("demo")
	created := h.machineIn("demo", flaps.CreateMachineRequest{SkipLaunch: true})
	ahead, never := h.setSecret("demo", "TOKEN")+80, uint64(math.MaxUint64)
	for name, c := range map[string]struct {
		path string
		req  flaps.CreateMachineRequest
	}{
		"create":                      {"", flaps.CreateMachineRequest{MinSecretsVersion: &ahead}},
		"update of a created machine": {"/" + created.ID, flaps.CreateMachineRequest{MinSecretsVersion: &ahead, SkipLaunch: true}},
		"update to the last version":  {"/" + started.ID, flaps.CreateMachineRequest{MinSecretsVersion: &never}},
	} {
		c.req.Config = &flaps.MachineConfig{Image: "nginx:2"}
		code, body := h.do(http.MethodPost, "/v1/apps/demo/machines"+c.path, c.req, nil)
		if code != http.StatusPreconditionFailed || !strings.Contains(string(body), "min_secrets_version") {
			t.Errorf("%s = %d %s, want 412", name, code, body)
		}
	}
	for state, before := range map[flaps.MachineState]flaps.Machine{flaps.StateStarted: started, flaps.StateCreated: created} {
		if got := h.getMachine("demo", before.ID); got.InstanceID != before.InstanceID || got.State != state {
			t.Errorf("a refused update left the %s machine %s, at version %s; it was at %s", state, got.State, got.InstanceID, before.InstanceID)
		}
	}
}

// TestInvalidSecretsOptions: neither setting can be negative.
func TestInvalidSecretsOptions(t *testing.T) {
	for _, opts := range []Options{
		{SecretsWait: -time.Second}, {SecretsVersionRate: -1}, {SecretsVersionRate: math.NaN()}, {SecretsVersionRate: math.Inf(1)},
	} {
		if _, err := Open(opts); err == nil || !strings.Contains(err.Error(), "secrets") {
			t.Fatalf("Open(rate %v, wait %s) = %v, want an error", opts.SecretsVersionRate, opts.SecretsWait, err)
		}
	}
}
