package store

import (
	"slices"
	"strings"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// DestroyedVolume is a volume the API has deleted but still shows, as Fly
// does for a while: the volume as it was, when it was deleted, and how long
// after that it is detached.
type DestroyedVolume struct {
	Volume      flaps.Volume
	DeletedAt   time.Time
	DetachDelay time.Duration
	// until is when the store forgets it.
	until time.Time
}

// KeepDestroyedVolume records a deleted volume so that DestroyedVolume and
// DestroyedVolumes still return it until until. Everything else sees no such
// volume. Entries already past their until are dropped.
func (s *Store) KeepDestroyedVolume(app string, v flaps.Volume, deletedAt time.Time, detachDelay time.Duration, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.apps[app]
	if !ok {
		return ErrAppNotFound
	}
	if e.destroyed == nil {
		e.destroyed = map[string]*DestroyedVolume{}
	}
	for id, d := range e.destroyed {
		if !deletedAt.Before(d.until) {
			delete(e.destroyed, id)
		}
	}
	e.destroyed[v.ID] = &DestroyedVolume{Volume: *cloneVolume(&v), DeletedAt: deletedAt, DetachDelay: detachDelay, until: until}
	return nil
}

func (d *DestroyedVolume) clone() DestroyedVolume {
	c := *d
	c.Volume = *cloneVolume(&d.Volume)
	return c
}

// DestroyedVolume returns a copy of a deleted volume kept at now.
func (s *Store) DestroyedVolume(app, id string, now time.Time) (DestroyedVolume, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return DestroyedVolume{}, false
	}
	d, ok := e.destroyed[id]
	if !ok || !now.Before(d.until) {
		return DestroyedVolume{}, false
	}
	return d.clone(), true
}

// DestroyedVolumes returns copies of the app's deleted volumes kept at now,
// sorted by ID.
func (s *Store) DestroyedVolumes(app string, now time.Time) []DestroyedVolume {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.apps[app]
	if !ok {
		return nil
	}
	var out []DestroyedVolume
	for _, d := range e.destroyed {
		if now.Before(d.until) {
			out = append(out, d.clone())
		}
	}
	slices.SortFunc(out, func(a, b DestroyedVolume) int { return strings.Compare(a.Volume.ID, b.Volume.ID) })
	return out
}
