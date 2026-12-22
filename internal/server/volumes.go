package server

import (
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"strconv"
	"time"

	"github.com/intentius/mudflaps/internal/backend"
	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/id"
	"github.com/intentius/mudflaps/internal/store"
)

// listVolumes answers the app's volumes sorted by ID, all at once unless
// ?limit= (1–1000) asks for pages; the next page's cursor is then in the
// fly-next-cursor header.
func (s *Server) listVolumes(w http.ResponseWriter, r *http.Request) {
	p, err := parsePage(r, 0, 1000, false, true)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid limit or cursor: limit must be between 1 and 1000, and a cursor requires it")
		return
	}
	vols, err := s.store.ListVolumes(r.PathValue("app"))
	if errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	vols = s.withDestroyedVolumes(r.PathValue("app"), vols)
	page, next := paginate(vols, func(v flaps.Volume) string { return v.ID }, p)
	if next != "" {
		w.Header().Set(NextCursorHeader, next)
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) createVolume(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if _, err := s.store.GetApp(app); errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	var req flaps.CreateVolumeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Name == "" {
		s.writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if msg := deprecatedRegion(req.Region); msg != "" {
		s.writeError(w, http.StatusBadRequest, msg)
		return
	}
	size := 1
	if req.SizeGb != nil {
		size = *req.SizeGb
	}
	if req.SnapshotID != nil && *req.SnapshotID != "" {
		// Restoring from a snapshot: the volume is at least as large as the
		// one the snapshot was taken from.
		snap, err := s.store.GetSnapshot(app, *req.SnapshotID, s.clk.Now())
		if err != nil {
			s.writeError(w, http.StatusNotFound, "snapshot not found")
			return
		}
		size = max(size, snap.VolumeSize)
	}
	retention := flaps.DefaultSnapshotRetention
	if req.SnapshotRetention != nil {
		retention = *req.SnapshotRetention
	}
	autoBackup := flaps.DefaultAutoBackupEnabled
	if req.AutoBackupEnabled != nil {
		autoBackup = *req.AutoBackupEnabled
	}
	v := flaps.Volume{
		ID:                id.Volume(),
		Name:              req.Name,
		State:             "created",
		SizeGb:            size,
		Region:            defaultString(req.Region, "local"),
		Encrypted:         req.Encrypted == nil || *req.Encrypted, // encrypted by default, like Fly
		SnapshotRetention: retention,
		AutoBackupEnabled: autoBackup,
		CreatedAt:         s.clk.Now().UTC().Format(time.RFC3339Nano),
		HostStatus:        flaps.HostStatusOK,
		// A volume restored from a snapshot has the snapshot's filesystem.
		Initialized: req.SnapshotID != nil && *req.SnapshotID != "",
	}
	policy := store.UniqueZoneForName // require_unique_zone defaults to true
	switch {
	case req.RequireUniqueZone != nil && !*req.RequireUniqueZone:
		policy = store.AnyZone
	case req.UniqueZoneAppWide != nil && *req.UniqueZoneAppWide:
		policy = store.UniqueZoneAppWide
	}
	created, err := s.store.CreateVolumeInZone(app, v, policy)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.backend.CreateVolume(r.Context(), app, created); err != nil {
		_, _ = s.store.DeleteVolume(app, created.ID)
		s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
		return
	}
	if snap, ok := s.backend.(backend.Snapshotter); ok && req.SnapshotID != nil && *req.SnapshotID != "" {
		if err := snap.RestoreVolume(r.Context(), app, created, *req.SnapshotID); err != nil {
			_ = s.backend.DestroyVolume(r.Context(), app, created)
			_, _ = s.store.DeleteVolume(app, created.ID)
			s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, created)
}

func (s *Server) getVolume(w http.ResponseWriter, r *http.Request) {
	v, err := s.store.GetVolume(r.PathValue("app"), r.PathValue("vol"))
	if d, ok := s.destroyedVolume(r.PathValue("app"), r.PathValue("vol")); ok && errors.Is(err, store.ErrVolumeNotFound) {
		writeJSON(w, http.StatusOK, d)
		return
	}
	if s.handleVolumeLookup(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) updateVolume(w http.ResponseWriter, r *http.Request) {
	app, vol := r.PathValue("app"), r.PathValue("vol")
	var req flaps.UpdateVolumeRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	updated, err := s.store.UpdateVolume(app, vol, func(v *flaps.Volume) error {
		if req.SnapshotRetention != nil {
			v.SnapshotRetention = *req.SnapshotRetention
		}
		if req.AutoBackupEnabled != nil {
			v.AutoBackupEnabled = *req.AutoBackupEnabled
		}
		return nil
	})
	if s.handleVolumeLookup(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// extendVolume handles PUT .../volumes/{vol}/extend: grow a volume, never
// shrink it. As on Fly, needs_restart is true when the volume is attached to a
// machine that is not started: a started machine's filesystem grows online.
func (s *Server) extendVolume(w http.ResponseWriter, r *http.Request) {
	app, vol := r.PathValue("app"), r.PathValue("vol")
	var req flaps.ExtendVolumeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var current int
	updated, err := s.store.UpdateVolume(app, vol, func(v *flaps.Volume) error {
		if err := checkHost("volume", v.HostStatus); err != nil {
			return err
		}
		current = v.SizeGb
		if req.SizeGb <= v.SizeGb {
			return errVolumeNotLarger
		}
		v.SizeGb = req.SizeGb
		return nil
	})
	if s.handleHostDown(w, err) {
		return
	}
	if errors.Is(err, errVolumeNotLarger) {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("size_gb must be larger than the volume's current size (%d GB)", current))
		return
	}
	if s.handleVolumeLookup(w, err) {
		return
	}
	// The machine is read after the volume, outside UpdateVolume's lock. One
	// that is gone meanwhile no longer holds the volume.
	needsRestart := false
	if updated.AttachedMachine != nil {
		m, err := s.store.GetMachine(app, *updated.AttachedMachine)
		needsRestart = err == nil && m.State != flaps.StateStarted
	}
	writeJSON(w, http.StatusOK, flaps.ExtendVolumeResponse{Volume: updated, NeedsRestart: needsRestart})
}

// listVolumeSnapshots handles GET .../volumes/{vol}/snapshots: the volume's
// snapshots that have not expired, oldest first.
func (s *Server) listVolumeSnapshots(w http.ResponseWriter, r *http.Request) {
	now := s.clk.Now()
	snaps, err := s.store.ListSnapshots(r.PathValue("app"), r.PathValue("vol"), now)
	if s.handleVolumeLookup(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, snapshotPhases(snaps, now))
}

// createVolumeSnapshot handles POST .../volumes/{vol}/snapshots: take a
// snapshot now, kept for the volume's snapshot_retention days. It answers 200
// with the backup record Fly sends (the spec documents no body), whose
// graph_id is the snapshot's ID. A backend.Snapshotter copies the data and
// gives the size and digest; otherwise the snapshot is a record only.
//
// A volume attached to a machine that has never started on it has no
// filesystem yet, and Fly refuses it with 400. Whether Fly refuses a volume no
// machine mounts is not known; mudflaps takes its snapshot.
func (s *Server) createVolumeSnapshot(w http.ResponseWriter, r *http.Request) {
	app, vol := r.PathValue("app"), r.PathValue("vol")
	v, err := s.store.GetVolume(app, vol)
	if s.handleVolumeLookup(w, err) || s.handleHostDown(w, checkHost("volume", v.HostStatus)) {
		return
	}
	if v.AttachedMachine != nil && !v.Initialized {
		s.writeError(w, http.StatusBadRequest, "invalid_argument: unable to perform backup against uninitialized volume")
		return
	}
	now := s.clk.Now()
	days := v.SnapshotRetention
	expiresAt := now.Add(time.Duration(days) * 24 * time.Hour)
	snap := flaps.VolumeSnapshot{
		ID:            id.Snapshot(),
		VolumeSize:    v.SizeGb,
		Digest:        id.Nonce(),
		CreatedAt:     now.UTC().Format(time.RFC3339Nano),
		Status:        "created",
		RetentionDays: &days,
	}
	snap.Delay, _ = s.delay(app, store.SnapshotDelay)
	if b, ok := s.backend.(backend.Snapshotter); ok {
		size, digest, err := b.SnapshotVolume(r.Context(), app, v, snap.ID, expiresAt)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
			return
		}
		snap.Size, snap.Digest = int(size), digest
	}
	err = s.store.CreateSnapshot(app, vol, snap, expiresAt)
	if s.handleVolumeLookup(w, err) {
		return
	}
	a, err := s.store.GetApp(app)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	// As on Fly, the record is that of a backup just started ("prepare",
	// sizes still 0), even though mudflaps has already taken it. Its numeric
	// IDs are mudflaps' own.
	writeJSON(w, http.StatusOK, flaps.CreateVolumeSnapshotResponse{Msg: flaps.VolumeBackupMsg{Backup: flaps.VolumeBackup{
		ID:              numericID(snap.ID),
		AppID:           strconv.FormatInt(a.InternalNumericID, 10),
		VolumeID:        numericID(v.ID),
		State:           "prepare",
		Type:            "BACKUP_TYPE_ON_DEMAND",
		CreatedAt:       snap.CreatedAt,
		UpdatedAt:       snap.CreatedAt,
		GraphID:         snap.ID,
		SizeBytes:       "0",
		RetentionDays:   "0",
		VolumeSizeBytes: "0",
	}}})
}

// numericID gives an ID a stable decimal number, for the records where Fly
// shows its internal numeric IDs.
func numericID(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(h.Sum64()>>1, 10)
}

// errVolumeNotLarger rejects an extend that would not grow the volume.
var errVolumeNotLarger = errors.New("volume would not grow")

func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request) {
	app, vol := r.PathValue("app"), r.PathValue("vol")
	v, err := s.store.GetVolume(app, vol)
	if d, ok := s.destroyedVolume(app, vol); ok && errors.Is(err, store.ErrVolumeNotFound) {
		// Deleted already: Fly answers it again, and nothing is destroyed twice.
		d.State = volumeDestroyed
		writeJSON(w, http.StatusOK, d)
		return
	}
	if s.handleVolumeLookup(w, err) {
		return
	}
	// A volume attached to a machine, or on a host that is not ok, is refused
	// before the backend sees it.
	if v.AttachedMachine != nil {
		s.handleVolumeHeld(w, &store.VolumeHeldError{VolumeID: v.ID, MachineID: *v.AttachedMachine})
		return
	}
	if s.handleHostDown(w, checkHost("volume", v.HostStatus)) {
		return
	}
	// Release the backend's volume first: on failure the record stays, so the
	// client can retry instead of losing track of the volume.
	if err := s.backend.DestroyVolume(r.Context(), app, v); err != nil {
		s.writeError(w, http.StatusInternalServerError, "backend: "+err.Error())
		return
	}
	deleted, err := s.store.DeleteVolume(app, vol)
	if s.handleVolumeHeld(w, err) || s.handleVolumeLookup(w, err) {
		return
	}
	s.keepDestroyedVolume(app, deleted)
	deleted.State = volumeDestroyed // as Fly answers
	writeJSON(w, http.StatusOK, deleted)
}

// handleVolumeLookup writes a 404 for app/volume not-found and reports whether
// it wrote a response.
func (s *Server) handleVolumeLookup(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrAppNotFound):
		s.writeError(w, http.StatusNotFound, "app not found")
	case errors.Is(err, store.ErrVolumeNotFound):
		s.writeError(w, http.StatusNotFound, "volume not found")
	default:
		s.writeError(w, http.StatusInternalServerError, err.Error())
	}
	return true
}
