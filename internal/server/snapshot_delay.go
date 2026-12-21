package server

import (
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// zeroCreatedAt is the created_at Fly's list gives a snapshot still being
// taken.
const zeroCreatedAt = "0001-01-01T00:00:00Z"

// snapshotPhases shows snapshots as Fly's list does while they are taken,
// when the server has a SnapshotDelay d. Measured on Fly (d about 35-39 s): a
// snapshot is listed at once as waiting, then running, with created_at zero,
// size 0 and no retention_days; at d a second row with the same id appears,
// created, with its data and a created_at about halfway; some 4 s later the
// running row is gone. Here the phases scale with d: waiting until d/5,
// running until d, both rows until d+d/8, and created_at is d/2 after the
// snapshot was taken. The data are taken at once all the same.
func (s *Server) snapshotPhases(snaps []flaps.VolumeSnapshot, now time.Time) []flaps.VolumeSnapshot {
	d := s.snapshotDelay
	if d <= 0 {
		return snaps
	}
	out := make([]flaps.VolumeSnapshot, 0, len(snaps))
	for _, snap := range snaps {
		taken, err := time.Parse(time.RFC3339Nano, snap.CreatedAt)
		if err != nil {
			out = append(out, snap)
			continue
		}
		pending := snap
		pending.CreatedAt, pending.Size, pending.Digest, pending.RetentionDays = zeroCreatedAt, 0, "", nil
		done := snap
		done.CreatedAt = taken.Add(d / 2).UTC().Format(time.RFC3339Nano)
		switch age := now.Sub(taken); {
		case age < d/5:
			pending.Status = "waiting"
			out = append(out, pending)
		case age < d:
			pending.Status = "running"
			out = append(out, pending)
		case age < d+d/8:
			pending.Status = "running"
			out = append(out, pending, done)
		default:
			out = append(out, done)
		}
	}
	return out
}
