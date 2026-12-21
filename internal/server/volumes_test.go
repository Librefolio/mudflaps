package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// createVolume creates a volume through the API and returns it.
func (h *harness) createVolume(app string, req any) flaps.Volume {
	h.t.Helper()
	code, body := h.do(http.MethodPost, "/v1/apps/"+app+"/volumes", req, nil)
	if code != http.StatusOK {
		h.t.Fatalf("create volume: %d %s", code, body)
	}
	var v flaps.Volume
	h.mustJSON(body, &v)
	return v
}

func (h *harness) getVolume(app, id string) flaps.Volume {
	h.t.Helper()
	code, body := h.do(http.MethodGet, "/v1/apps/"+app+"/volumes/"+id, nil, nil)
	if code != http.StatusOK {
		h.t.Fatalf("get volume: %d %s", code, body)
	}
	var v flaps.Volume
	h.mustJSON(body, &v)
	return v
}

// TestVolumeAttachedMachineOverHTTP: attached_machine_id is null until a
// machine mounts the volume, names that machine while it exists, and clears
// once the machine is destroyed.
func TestVolumeAttachedMachineOverHTTP(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	if vol.AttachedMachine != nil {
		t.Fatalf("new volume attached to %q", *vol.AttachedMachine)
	}

	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines", flaps.CreateMachineRequest{Config: &flaps.MachineConfig{
		Image:  "nginx",
		Mounts: []flaps.MachineMount{{Volume: vol.ID, Path: "/data"}},
	}}, nil)
	if code != http.StatusOK {
		t.Fatalf("create machine: %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)
	if got := h.getVolume("demo", vol.ID).AttachedMachine; got == nil || *got != m.ID {
		t.Fatalf("attached_machine_id = %v, want %s", got, m.ID)
	}

	// An update that drops the mount releases the volume.
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx:2"}}, nil); code != http.StatusOK {
		t.Fatalf("update machine: %d %s", code, body)
	}
	if got := h.getVolume("demo", vol.ID).AttachedMachine; got != nil {
		t.Fatalf("attached_machine_id after dropping the mount = %s, want null", *got)
	}
	// Mount it again, then destroy the machine: once reaped the volume is free.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID, flaps.CreateMachineRequest{Config: &flaps.MachineConfig{
		Image:  "nginx:3",
		Mounts: []flaps.MachineMount{{Volume: vol.ID, Path: "/data"}},
	}}, nil); code != http.StatusOK {
		t.Fatalf("update machine: %d %s", code, body)
	}
	if got := h.getVolume("demo", vol.ID).AttachedMachine; got == nil || *got != m.ID {
		t.Fatalf("attached_machine_id after remounting = %v, want %s", got, m.ID)
	}
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("destroy: %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	if got := h.getVolume("demo", vol.ID).AttachedMachine; got != nil {
		t.Fatalf("attached_machine_id after destroy = %s, want null", *got)
	}
}

func boolPtr(b bool) *bool { return &b }
func intPtr(n int) *int    { return &n }

// TestCreateVolumeOptions: snapshot_retention and auto_backup_enabled default
// like Fly and are always on the wire; require_unique_zone (default true)
// keeps same-named volumes in different zones.
func TestCreateVolumeOptions(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}

	def := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	if def.SnapshotRetention != flaps.DefaultSnapshotRetention || !def.AutoBackupEnabled {
		t.Fatalf("defaults = retention %d, auto backup %v; want %d and true", def.SnapshotRetention, def.AutoBackupEnabled, flaps.DefaultSnapshotRetention)
	}
	code, body := h.do(http.MethodPost, "/v1/apps/demo/volumes", flaps.CreateVolumeRequest{
		Name: "logs", SnapshotRetention: intPtr(14), AutoBackupEnabled: boolPtr(false),
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("create volume: %d %s", code, body)
	}
	raw := decodeAny(t, body).(map[string]any)
	if raw["snapshot_retention"] != float64(14) || raw["auto_backup_enabled"] != false {
		t.Fatalf("volume = %s, want snapshot_retention 14 and an explicit auto_backup_enabled false", body)
	}
	if _, ok := raw["attached_alloc_id"]; !ok {
		t.Fatalf("volume = %s, want attached_alloc_id on the wire", body)
	}

	// Zones: a second "data" lands elsewhere by default; opting out allows the
	// same zone; app-wide uniqueness avoids every zone in use.
	second := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	if second.Zone == def.Zone {
		t.Fatalf("two data volumes share zone %s", def.Zone)
	}
	shared := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data", RequireUniqueZone: boolPtr(false)})
	if shared.Zone != def.Zone {
		t.Fatalf("require_unique_zone false placed the volume in %s, want %s", shared.Zone, def.Zone)
	}
	wide := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "cache", UniqueZoneAppWide: boolPtr(true)})
	for _, v := range []flaps.Volume{def, second, shared} {
		if wide.Zone == v.Zone {
			t.Fatalf("unique_zone_app_wide placed the volume in %s, already used by %s", wide.Zone, v.ID)
		}
	}
}

func TestExtendVolume(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data", SizeGb: intPtr(3)})
	path := "/v1/apps/demo/volumes/" + vol.ID + "/extend"

	code, body := h.do(http.MethodPut, path, flaps.ExtendVolumeRequest{SizeGb: 10}, nil)
	if code != http.StatusOK {
		t.Fatalf("extend = %d %s", code, body)
	}
	var res flaps.ExtendVolumeResponse
	h.mustJSON(body, &res)
	if res.Volume.SizeGb != 10 || res.NeedsRestart {
		t.Fatalf("extend unattached volume = %+v, want 10 GB without restart", res)
	}
	if got := h.getVolume("demo", vol.ID).SizeGb; got != 10 {
		t.Fatalf("size after extend = %d, want 10", got)
	}

	// Never smaller, never the same size; an empty body asks for 0 GB.
	for _, size := range []int{5, 10, 0} {
		if code, body := h.do(http.MethodPut, path, flaps.ExtendVolumeRequest{SizeGb: size}, nil); code != http.StatusBadRequest {
			t.Fatalf("extend to %d = %d %s, want 400", size, code, body)
		}
	}
	if code, _ := h.do(http.MethodPut, "/v1/apps/demo/volumes/vol_nope/extend", flaps.ExtendVolumeRequest{SizeGb: 20}, nil); code != http.StatusNotFound {
		t.Fatalf("extend a missing volume = %d, want 404", code)
	}

	// As on Fly, an attached volume needs a restart unless its machine is
	// started: false while it runs, true once it is stopped (or before it has
	// booted).
	m := h.machineIn("demo", flaps.CreateMachineRequest{Config: &flaps.MachineConfig{
		Image: "nginx", Mounts: []flaps.MachineMount{{Volume: vol.ID, Path: "/data"}},
	}})
	extend := func(size int, wantRestart bool, when string) {
		t.Helper()
		code, body := h.do(http.MethodPut, path, flaps.ExtendVolumeRequest{SizeGb: size}, nil)
		if code != http.StatusOK {
			t.Fatalf("extend %s = %d %s", when, code, body)
		}
		var res flaps.ExtendVolumeResponse
		h.mustJSON(body, &res)
		if res.Volume.SizeGb != size || res.NeedsRestart != wantRestart {
			t.Fatalf("extend %s = %+v, want %d GB with needs_restart %v", when, res, size, wantRestart)
		}
	}
	extend(20, true, "while the machine is creating")
	h.settle("demo", m.ID, "", flaps.StateStarted)
	extend(30, false, "while the machine is started")
	h.settle("demo", m.ID, "stop", flaps.StateStopped)
	extend(40, true, "while the machine is stopped")
}

// snapshot takes a snapshot of a volume and returns the backup record the
// answer carries.
func (h *harness) snapshot(app, volID string) flaps.VolumeBackup {
	h.t.Helper()
	code, body := h.do(http.MethodPost, "/v1/apps/"+app+"/volumes/"+volID+"/snapshots", nil, nil)
	if code != http.StatusOK {
		h.t.Fatalf("create snapshot = %d %s, want 200", code, body)
	}
	var res flaps.CreateVolumeSnapshotResponse
	h.mustJSON(body, &res)
	return res.Msg.Backup
}

func (h *harness) snapshots(app, volID string) []flaps.VolumeSnapshot {
	h.t.Helper()
	code, body := h.do(http.MethodGet, "/v1/apps/"+app+"/volumes/"+volID+"/snapshots", nil, nil)
	if code != http.StatusOK {
		h.t.Fatalf("list snapshots = %d %s", code, body)
	}
	var out []flaps.VolumeSnapshot
	h.mustJSON(body, &out)
	return out
}

// TestVolumeSnapshots: snapshots are listed oldest first, expire after the
// volume's snapshot_retention days on the clock, and can seed a new volume.
func TestVolumeSnapshots(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	short := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data", SizeGb: intPtr(3)})            // 5 days
	long := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "keep", SnapshotRetention: intPtr(10)}) // 10 days

	if got := h.snapshots("demo", short.ID); len(got) != 0 {
		t.Fatalf("new volume has snapshots: %+v", got)
	}
	// As on Fly, the answer is the backup record of the snapshot just
	// started; its graph_id is the snapshot's ID.
	backup := h.snapshot("demo", short.ID)
	if listed := h.snapshots("demo", short.ID); len(listed) != 1 || backup.GraphID != listed[0].ID ||
		backup.State != "prepare" || backup.Type != "BACKUP_TYPE_ON_DEMAND" || backup.ID == "" || backup.AppID == "" ||
		backup.VolumeID == "" || backup.CreatedAt != listed[0].CreatedAt || backup.FinishedAt != nil || backup.SizeBytes != "0" {
		t.Fatalf("snapshot answer = %+v, want the backup record of %+v", backup, listed)
	}
	h.clk.Advance(time.Hour)
	h.snapshot("demo", short.ID)
	h.snapshot("demo", long.ID)

	snaps := h.snapshots("demo", short.ID)
	if len(snaps) != 2 || snaps[0].CreatedAt >= snaps[1].CreatedAt {
		t.Fatalf("snapshots = %+v, want two, oldest first", snaps)
	}
	if s := snaps[0]; s.ID == "" || s.Status != "created" || s.VolumeSize != 3 || s.RetentionDays == nil || *s.RetentionDays != flaps.DefaultSnapshotRetention {
		t.Fatalf("snapshot = %+v, want status created, volume_size 3, retention 5", s)
	}

	// A new volume from a snapshot is at least the snapshot's volume size.
	restored := h.createVolume("demo", map[string]any{"name": "restored", "snapshot_id": snaps[0].ID})
	if restored.SizeGb != 3 {
		t.Fatalf("restored volume size = %d, want 3", restored.SizeGb)
	}
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/volumes", map[string]any{"name": "x", "snapshot_id": "vs_nope"}, nil); code != http.StatusNotFound {
		t.Fatalf("restore from a missing snapshot = %d %s, want 404", code, body)
	}

	// Retention: after 5 days (and a bit) the short volume's snapshots are
	// gone and can no longer seed a volume; the 10-day ones remain.
	h.clk.Advance(5 * 24 * time.Hour)
	if got := h.snapshots("demo", short.ID); len(got) != 0 {
		t.Fatalf("snapshots past retention = %+v, want none", got)
	}
	if code, _ := h.do(http.MethodPost, "/v1/apps/demo/volumes", map[string]any{"name": "x", "snapshot_id": snaps[0].ID}, nil); code != http.StatusNotFound {
		t.Fatalf("restore from an expired snapshot = %d, want 404", code)
	}
	if got := h.snapshots("demo", long.ID); len(got) != 1 {
		t.Fatalf("10-day snapshots after 5 days = %+v, want one", got)
	}
	h.clk.Advance(5 * 24 * time.Hour)
	if got := h.snapshots("demo", long.ID); len(got) != 0 {
		t.Fatalf("10-day snapshots after 10 days = %+v, want none", got)
	}

	if code, _ := h.do(http.MethodPost, "/v1/apps/demo/volumes/vol_nope/snapshots", nil, nil); code != http.StatusNotFound {
		t.Fatalf("snapshot a missing volume = %d, want 404", code)
	}
}

// TestSnapshotOfAnUninitializedVolume: a volume attached to a machine that has
// never started on it (created with skip_launch) has no filesystem, and its
// snapshot answers 400 as on Fly. Once the machine has started the snapshot is
// taken, and the volume stays initialized after the machine is gone. A volume
// restored from a snapshot is initialized from the start.
func TestSnapshotOfAnUninitializedVolume(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	launch := func(volID string) flaps.Machine {
		t.Helper()
		code, body := h.do(http.MethodPost, "/v1/apps/demo/machines", flaps.CreateMachineRequest{SkipLaunch: true, Config: &flaps.MachineConfig{
			Image: "nginx", Mounts: []flaps.MachineMount{{Volume: volID, Path: "/data"}},
		}}, nil)
		if code != http.StatusOK {
			t.Fatalf("create machine: %d %s", code, body)
		}
		var m flaps.Machine
		h.mustJSON(body, &m)
		return m
	}
	refused := func(volID string) {
		t.Helper()
		code, body := h.do(http.MethodPost, "/v1/apps/demo/volumes/"+volID+"/snapshots", nil, nil)
		if code != http.StatusBadRequest || !strings.Contains(string(body), "invalid_argument: unable to perform backup against uninitialized volume") {
			t.Fatalf("snapshot of an uninitialized volume = %d %s, want 400 invalid_argument", code, body)
		}
	}

	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	m := launch(vol.ID)
	refused(vol.ID)
	h.clk.Advance(time.Hour)
	refused(vol.ID) // time alone does not initialize it
	if got := h.snapshots("demo", vol.ID); len(got) != 0 {
		t.Fatalf("a refused snapshot was recorded: %+v", got)
	}

	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	h.snapshot("demo", vol.ID)

	// Initialized for good: a new machine that never starts mounts it.
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+m.ID+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("destroy: %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	launch(vol.ID)
	h.snapshot("demo", vol.ID)

	// A restored volume has the snapshot's filesystem.
	restored := h.createVolume("demo", map[string]any{"name": "restored", "snapshot_id": h.snapshots("demo", vol.ID)[0].ID})
	launch(restored.ID)
	h.snapshot("demo", restored.ID)
}

// TestMountingAHeldVolumeIsRefused: a machine cannot be created or updated to
// mount a volume another machine holds; the request answers 412 and changes
// nothing.
func TestMountingAHeldVolumeIsRefused(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	mounting := &flaps.MachineConfig{Image: "nginx", Mounts: []flaps.MachineMount{{Volume: vol.ID, Path: "/data"}}}

	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines", flaps.CreateMachineRequest{Config: mounting}, nil)
	if code != http.StatusOK {
		t.Fatalf("first machine: %d %s", code, body)
	}
	var holder flaps.Machine
	h.mustJSON(body, &holder)

	code, body = h.do(http.MethodPost, "/v1/apps/demo/machines", flaps.CreateMachineRequest{Config: mounting}, nil)
	if code != http.StatusPreconditionFailed {
		t.Fatalf("second machine on the held volume = %d %s, want 412", code, body)
	}
	if e := decodeFlyGoError(t, body); e.Status != "" {
		t.Fatalf("412 body = %s, want no status word", body)
	}

	code, body = h.do(http.MethodPost, "/v1/apps/demo/machines", flaps.CreateMachineRequest{Config: &flaps.MachineConfig{Image: "nginx"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("free machine: %d %s", code, body)
	}
	var other flaps.Machine
	h.mustJSON(body, &other)
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodPost, "/v1/apps/demo/machines/"+other.ID, flaps.CreateMachineRequest{Config: mounting}, nil); code != http.StatusPreconditionFailed {
		t.Fatalf("update onto the held volume = %d %s, want 412", code, body)
	}
	_, body = h.do(http.MethodGet, "/v1/apps/demo/machines/"+other.ID, nil, nil)
	var after flaps.Machine
	h.mustJSON(body, &after)
	if after.InstanceID != other.InstanceID || len(after.Config.Mounts) != 0 {
		t.Fatalf("refused update changed the machine: %s", body)
	}
	if got := h.getVolume("demo", vol.ID).AttachedMachine; got == nil || *got != holder.ID {
		t.Fatalf("volume holder = %v, want %s", got, holder.ID)
	}
	var machines []flaps.Machine
	_, body = h.do(http.MethodGet, "/v1/apps/demo/machines", nil, nil)
	h.mustJSON(body, &machines)
	if len(machines) != 2 {
		t.Fatalf("machines = %d, want 2 (the refused create stored nothing)", len(machines))
	}
}

// TestDeletingAnAttachedVolumeIsRefused: a volume attached to a machine cannot
// be deleted (412); once the machine is gone it can.
func TestDeletingAnAttachedVolumeIsRefused(t *testing.T) {
	h, rec := newRecordingHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app: %d %s", code, body)
	}
	vol := h.createVolume("demo", flaps.CreateVolumeRequest{Name: "data"})
	code, body := h.do(http.MethodPost, "/v1/apps/demo/machines", flaps.CreateMachineRequest{Config: &flaps.MachineConfig{
		Image: "nginx", Mounts: []flaps.MachineMount{{Volume: vol.ID, Path: "/data"}},
	}}, nil)
	if code != http.StatusOK {
		t.Fatalf("create machine: %d %s", code, body)
	}
	var m flaps.Machine
	h.mustJSON(body, &m)
	h.clk.Advance(time.Hour)

	code, body = h.do(http.MethodDelete, "/v1/apps/demo/volumes/"+vol.ID, nil, nil)
	if code != http.StatusPreconditionFailed {
		t.Fatalf("delete an attached volume = %d %s, want 412", code, body)
	}
	if e := decodeFlyGoError(t, body); !strings.Contains(e.Error, m.ID) {
		t.Fatalf("412 body = %s, want it to name the machine", body)
	}
	h.getVolume("demo", vol.ID) // still there
	for _, call := range rec.log() {
		if strings.HasPrefix(call, "DestroyVolume") {
			t.Fatalf("the backend was asked to destroy an attached volume: %v", rec.log())
		}
	}

	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/machines/"+m.ID+"?force=true", nil, nil); code != http.StatusOK {
		t.Fatalf("destroy machine: %d %s", code, body)
	}
	h.clk.Advance(time.Hour)
	if code, body := h.do(http.MethodDelete, "/v1/apps/demo/volumes/"+vol.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("delete the released volume = %d %s, want 200", code, body)
	}
}
