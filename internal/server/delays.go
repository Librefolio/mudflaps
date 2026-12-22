package server

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/intentius/mudflaps/internal/store"
)

// delay returns how long an operation on app takes: what is set for the app,
// or else for every app; ok is false if neither is. An operation takes it when
// it is requested and keeps it, so a delay set or withdrawn meanwhile does not
// touch what is under way.
func (s *Server) delay(app string, name store.Delay) (d time.Duration, ok bool) {
	if d, ok := s.store.AppDelay(app, name); ok {
		return d, true
	}
	d, ok = s.delays[name]
	return d, ok
}

// optionDelays are the delays opts sets for every app.
func optionDelays(opts Options) store.Delays {
	delays := store.Delays{
		store.UpdatePromoteDelay: opts.UpdatePromoteDelay,
		store.VolumeDestroyDelay: opts.VolumeDestroyDelay,
		store.SnapshotDelay:      opts.SnapshotDelay,
		store.SecretsWait:        opts.SecretsWait,
	}
	// Unset, these two are not the same as zero.
	if d := opts.CertificateIssueDelay; d != nil {
		delays[store.CertificateIssueDelay] = *d
	}
	if d := opts.CreatedSettleDelay; d != nil {
		delays[store.CreatedSettleDelay] = *d
	}
	return delays
}

// injectDelays handles PUT /_mudflaps/apps/{app}/delays: from now on the
// operations on this app take the delays in the body, by name and as Go
// durations, in place of the ones mudflaps runs with. They replace those set
// before. The app need not exist yet: a client that creates an app and its
// machine in one go can still have the delays on. They go with the app.
func (s *Server) injectDelays(w http.ResponseWriter, r *http.Request) {
	var req map[store.Delay]string
	if !decodeJSON(w, r, &req) {
		return
	}
	delays := store.Delays{}
	for _, name := range slices.Sorted(maps.Keys(req)) {
		if !slices.Contains(store.AppDelayNames, name) {
			s.writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown delay %q: it must be one of %v", name, store.AppDelayNames))
			return
		}
		d, err := time.ParseDuration(req[name])
		if err != nil || d < 0 {
			s.writeError(w, http.StatusBadRequest, fmt.Sprintf("%s must be a duration, such as 3s, and not negative", name))
			return
		}
		delays[name] = d
	}
	s.store.SetAppDelays(r.PathValue("app"), delays)
	s.appDelays(w, r)
}

// withdrawDelays handles DELETE /_mudflaps/apps/{app}/delays: the app is back
// to the delays mudflaps runs with.
func (s *Server) withdrawDelays(w http.ResponseWriter, r *http.Request) {
	s.store.SetAppDelays(r.PathValue("app"), nil)
	s.appDelays(w, r)
}

// appDelays handles GET /_mudflaps/apps/{app}/delays, and answers the other
// two: the delays set for this app alone.
func (s *Server) appDelays(w http.ResponseWriter, r *http.Request) {
	out := map[store.Delay]string{}
	for name, d := range s.store.AppDelays(r.PathValue("app")) {
		out[name] = d.String()
	}
	writeJSON(w, http.StatusOK, out)
}
