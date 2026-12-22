package server

import (
	"slices"
	"strings"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// The states of a deleted volume, as Fly reports them: the delete answers
// destroyed; then a GET reads waiting_for_detach and the list
// scheduling_destroy, until VolumeDestroyDelay has passed, and both read
// pending_destroy after it.
const (
	volumeDestroyed          = "destroyed"
	volumeWaitingForDetach   = "waiting_for_detach"
	volumeSchedulingDestroy  = "scheduling_destroy"
	volumePendingDestroy     = "pending_destroy"
	destroyedVolumeRetention = 24 * time.Hour
)

// destroyedVolume returns a deleted volume the store still keeps, in the
// state a GET (or, with list, the list) reads now.
func (s *Server) destroyedVolume(app, vol string) (flaps.Volume, bool) {
	now := s.clk.Now()
	d, ok := s.store.DestroyedVolume(app, vol, now)
	if !ok {
		return flaps.Volume{}, false
	}
	d.Volume.State = volumeWaitingForDetach
	if !now.Before(d.DeletedAt.Add(d.DetachDelay)) {
		d.Volume.State = volumePendingDestroy
	}
	return d.Volume, true
}

// withDestroyedVolumes adds to an app's volumes the deleted ones the store
// still keeps, in the state the list reads now, sorted by ID.
func (s *Server) withDestroyedVolumes(app string, vols []flaps.Volume) []flaps.Volume {
	now := s.clk.Now()
	kept := s.store.DestroyedVolumes(app, now)
	if len(kept) == 0 {
		return vols
	}
	for _, d := range kept {
		d.Volume.State = volumeSchedulingDestroy
		if !now.Before(d.DeletedAt.Add(d.DetachDelay)) {
			d.Volume.State = volumePendingDestroy
		}
		vols = append(vols, d.Volume)
	}
	slices.SortFunc(vols, func(a, b flaps.Volume) int { return strings.Compare(a.ID, b.ID) })
	return vols
}

// keepDestroyedVolume records a volume just deleted, so that reads still show
// it for destroyedVolumeRetention, when the app has a VolumeDestroyDelay.
func (s *Server) keepDestroyedVolume(app string, v flaps.Volume) {
	delay, _ := s.delay(app, store.VolumeDestroyDelay)
	if delay <= 0 {
		return
	}
	now := s.clk.Now()
	if err := s.store.KeepDestroyedVolume(app, v, now, delay, now.Add(destroyedVolumeRetention)); err != nil {
		s.log.Debug("destroyed volume not kept", "app", app, "volume", v.ID, "err", err)
	}
}
