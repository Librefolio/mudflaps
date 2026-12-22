package store

import (
	"maps"
	"time"
)

// Delay names a setting that makes an operation take the time it takes on Fly.
type Delay string

// The delays that can be set for one app. What each does is told where the
// server and the proxy take the same setting for every app: server.Options and
// proxy.Config.
const (
	UpdatePromoteDelay    Delay = "update_promote_delay"
	CreatedSettleDelay    Delay = "created_settle_delay"
	VolumeDestroyDelay    Delay = "volume_destroy_delay"
	SnapshotDelay         Delay = "snapshot_delay"
	CertificateIssueDelay Delay = "certificate_issue_delay"
	SecretsWait           Delay = "secrets_wait"
	ProxyRefusedRetry     Delay = "proxy_refused_retry"
)

// AppDelayNames lists the delays that can be set for one app.
var AppDelayNames = []Delay{
	UpdatePromoteDelay, CreatedSettleDelay, VolumeDestroyDelay, SnapshotDelay,
	CertificateIssueDelay, SecretsWait, ProxyRefusedRetry,
}

// Delays are the delays that are set, by name.
type Delays map[Delay]time.Duration

// SetAppDelays makes delays the ones set for app, in place of any set before.
// The app need not exist yet, so that they hold from its creation; they go
// with it when it is deleted.
func (s *Store) SetAppDelays(app string, delays Delays) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(delays) == 0 {
		delete(s.appDelays, app)
		return
	}
	if s.appDelays == nil {
		s.appDelays = map[string]Delays{}
	}
	s.appDelays[app] = maps.Clone(delays)
}

// AppDelays returns a copy of the delays set for app: none, for most.
func (s *Store) AppDelays(app string) Delays {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.appDelays[app])
}

// AppDelay returns one of the delays set for app, and whether it is set.
func (s *Store) AppDelay(app string, name Delay) (time.Duration, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.appDelays[app][name]
	return d, ok
}
