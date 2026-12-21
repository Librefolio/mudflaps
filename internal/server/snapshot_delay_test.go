package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// TestSnapshotListedCreatedAtOnce: by default a snapshot is listed created at
// once, with Fly's null state.
func TestSnapshotListedCreatedAtOnce(t *testing.T) {
	h := newHarness(t)
	h.createStartedMachine("demo")
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/volumes/"+vol.ID+"/snapshots", nil, nil); code != http.StatusOK {
		t.Fatalf("snapshot: %d %s", code, body)
	}
	_, body := h.do(http.MethodGet, "/v1/apps/demo/volumes/"+vol.ID+"/snapshots", nil, nil)
	if !strings.Contains(string(body), `"status":"created"`) || !strings.Contains(string(body), `"state":null`) {
		t.Fatalf("list = %s, want one created snapshot with state null", body)
	}
}

// TestSnapshotDelay: with a SnapshotDelay a snapshot goes through Fly's
// phases in the list: waiting, running, both a running and a created row
// with the same id, then created alone, with created_at halfway.
func TestSnapshotDelay(t *testing.T) {
	const d = 40 * time.Second
	h := newHarnessWith(t, Options{SnapshotDelay: d})
	h.createStartedMachine("demo")
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	taken := h.clk.Now()
	code, body := h.do(http.MethodPost, "/v1/apps/demo/volumes/"+vol.ID+"/snapshots", nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"state":"prepare"`) {
		t.Fatalf("snapshot: %d %s", code, body)
	}
	var id string
	list := func(want ...string) []flaps.VolumeSnapshot {
		t.Helper()
		_, body := h.do(http.MethodGet, "/v1/apps/demo/volumes/"+vol.ID+"/snapshots", nil, nil)
		var snaps []flaps.VolumeSnapshot
		h.mustJSON(body, &snaps)
		var got []string
		for _, s := range snaps {
			got = append(got, s.Status)
			if id == "" {
				id = s.ID
			}
			if s.ID != id {
				t.Fatalf("list = %s, want every row with id %s", body, id)
			}
			if s.Status != "created" && (s.CreatedAt != zeroCreatedAt || s.Size != 0 || s.RetentionDays != nil) {
				t.Fatalf("list = %s, want a %s row with created_at zero, size 0 and no retention_days", body, s.Status)
			}
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("list statuses = %v, want %v (%s)", got, want, body)
		}
		return snaps
	}

	list("waiting")
	h.clk.Advance(d/5 - time.Millisecond)
	list("waiting")
	h.clk.Advance(time.Millisecond)
	list("running")
	h.clk.Advance(d - d/5 - time.Millisecond)
	list("running")
	h.clk.Advance(time.Millisecond)
	snaps := list("running", "created")
	if want := taken.Add(d / 2).UTC().Format(time.RFC3339Nano); snaps[1].CreatedAt != want || snaps[1].RetentionDays == nil {
		t.Fatalf("created row = %+v, want created_at %s and retention_days", snaps[1], want)
	}
	h.clk.Advance(d/8 - time.Millisecond)
	list("running", "created")
	h.clk.Advance(time.Millisecond)
	list("created")
}

// TestNegativeSnapshotDelay: a delay cannot be negative.
func TestNegativeSnapshotDelay(t *testing.T) {
	if _, err := Open(Options{SnapshotDelay: -time.Second}); err == nil || !strings.Contains(err.Error(), "snapshot delay") {
		t.Fatalf("Open with a negative delay: %v, want an error", err)
	}
}
