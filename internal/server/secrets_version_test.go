package server

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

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

// TestSecretsVersionRate: a version ahead comes on its own, for reads and
// updates alike.
func TestSecretsVersionRate(t *testing.T) {
	h := newHarnessWith(t, Options{SecretsVersionRate: 8})
	m := h.createStartedMachine("demo")
	ahead := h.setSecret("demo", "TOKEN") + 80
	update := func() int {
		t.Helper()
		code, _ := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{
			Config: &flaps.MachineConfig{Image: "nginx:2"}, MinSecretsVersion: &ahead,
		}, nil)
		return code
	}
	read := func() int {
		t.Helper()
		code, _ := h.do(http.MethodGet, fmt.Sprintf("/v1/apps/demo/secrets?min_version=%d", ahead), nil, nil)
		return code
	}
	h.clk.Advance(9 * time.Second)
	if r, u := read(), update(); r != http.StatusInternalServerError || u != http.StatusPreconditionFailed {
		t.Fatalf("before the version comes: read %d, update %d; want 500 and 412", r, u)
	}
	h.clk.Advance(time.Second)
	if r, u := read(), update(); r != http.StatusOK || u != http.StatusOK {
		t.Fatalf("once the version is there: read %d, update %d; want 200 twice", r, u)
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
