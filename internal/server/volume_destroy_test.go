package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/clock"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/machine"
	"github.com/intentius/mudflaps/internal/store"
)

// TestDeletedVolumeAnswersDestroyed: the delete answers the volume as
// destroyed, as on Fly; by default it is then gone.
func TestDeletedVolumeAnswersDestroyed(t *testing.T) {
	h := newHarness(t)
	h.createStartedMachine("demo")
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	code, body := h.do(http.MethodDelete, "/v1/apps/demo/volumes/"+vol.ID, nil, nil)
	var deleted flaps.Volume
	h.mustJSON(body, &deleted)
	if code != http.StatusOK || deleted.ID != vol.ID || deleted.State != "destroyed" {
		t.Fatalf("delete = %d %s, want 200 and the volume destroyed", code, body)
	}
	if code, body := h.do(http.MethodGet, "/v1/apps/demo/volumes/"+vol.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("GET after the delete = %d %s, want 404", code, body)
	}
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/volumes/"+vol.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("second delete = %d %s, want 404", code, body)
	}
}

// TestVolumeDestroyDelay: with a VolumeDestroyDelay a deleted volume reads as
// on Fly. A GET answers waiting_for_detach and the list scheduling_destroy
// until the delay, then both pending_destroy, until a day after the delete;
// a second delete answers destroyed and destroys nothing. A snapshot or an
// extend sees the volume gone.
func TestVolumeDestroyDelay(t *testing.T) {
	clk := clock.NewFake(time.Time{})
	opts := withDefaults(Options{Version: "test", Clock: clk, VolumeDestroyDelay: 10500 * time.Millisecond})
	st := store.New()
	rec := &recordingBackend{Backend: machine.NewAdvancer(st, clk, opts.Delays, nil)}
	ts := httptest.NewServer(newServer(opts, st, rec).Handler())
	t.Cleanup(ts.Close)
	h := &harness{t: t, ts: ts, clk: clk}

	h.createStartedMachine("demo")
	kept := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "kept"})
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	base := "/v1/apps/demo/volumes/" + vol.ID
	read := func(path string, want string) {
		t.Helper()
		code, body := h.do(http.MethodGet, path, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, code, body)
		}
		var v flaps.Volume
		h.mustJSON(body, &v)
		if v.ID != vol.ID || v.State != want || v.AttachedMachine != nil {
			t.Fatalf("GET %s = %s, want %s with no machine", path, body, want)
		}
	}
	list := func(want ...string) {
		t.Helper()
		_, body := h.do(http.MethodGet, "/v1/apps/demo/volumes", nil, nil)
		var vols []flaps.Volume
		h.mustJSON(body, &vols)
		var got []string
		for _, v := range vols {
			got = append(got, v.ID+":"+v.State)
		}
		slices.Sort(want) // the list is sorted by ID
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("list = %v, want %v", got, want)
		}
	}

	code, body := h.do(http.MethodDelete, base, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"state":"destroyed"`) {
		t.Fatalf("delete = %d %s, want 200 destroyed", code, body)
	}
	read(base, "waiting_for_detach")
	list(vol.ID+":scheduling_destroy", kept.ID+":created")
	code, body = h.do(http.MethodDelete, base, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"state":"destroyed"`) {
		t.Fatalf("second delete = %d %s, want 200 destroyed", code, body)
	}
	destroys := 0
	for _, call := range rec.log() {
		if strings.HasPrefix(call, "DestroyVolume") {
			destroys++
		}
	}
	if destroys != 1 {
		t.Fatalf("the backend destroyed the volume %d times, want once: %v", destroys, rec.log())
	}

	// Gone for everything else.
	if code, body := h.do(http.MethodPost, base+"/snapshots", nil, nil); code != http.StatusNotFound {
		t.Fatalf("snapshot of a destroyed volume = %d %s, want 404", code, body)
	}
	if code, body := h.do(http.MethodPut, base+"/extend", flaps.ExtendVolumeRequest{SizeGb: 2}, nil); code != http.StatusNotFound {
		t.Fatalf("extend of a destroyed volume = %d %s, want 404", code, body)
	}

	h.clk.Advance(10 * time.Second)
	read(base, "waiting_for_detach")
	h.clk.Advance(500 * time.Millisecond)
	read(base, "pending_destroy")
	list(vol.ID+":pending_destroy", kept.ID+":created")

	h.clk.Advance(24 * time.Hour)
	if code, body := h.do(http.MethodGet, base, nil, nil); code != http.StatusNotFound {
		t.Fatalf("GET a day after the delete = %d %s, want 404", code, body)
	}
	list(kept.ID + ":created")
}

// TestNegativeVolumeDestroyDelay: a delay cannot be negative.
func TestNegativeVolumeDestroyDelay(t *testing.T) {
	if _, err := Open(Options{VolumeDestroyDelay: -time.Second}); err == nil || !strings.Contains(err.Error(), "volume destroy delay") {
		t.Fatalf("Open with a negative delay: %v, want an error", err)
	}
}
