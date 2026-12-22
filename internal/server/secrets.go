package server

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
	"github.com/intentius/mudflaps/internal/store"
)

// Secrets are apply-only on read: no read returns a secret value, only a
// digest. The answer of a bulk POST .../secrets carries the values it set, as
// on Fly. The store keeps the values in memory for backends that inject them
// into machines.

// awaitSecretsVersion holds a read of the secrets that asks for a min_version
// until the secrets version reaches it, and reports whether the read may
// answer. As on Fly, one not reached within the app's SecretsWait answers 500
// with the error of a proxy. A min_version that is not a number is ignored: what Fly
// answers to it has not been measured.
func (s *Server) awaitSecretsVersion(w http.ResponseWriter, r *http.Request) bool {
	want, err := strconv.ParseUint(r.URL.Query().Get("min_version"), 10, 64)
	if err != nil {
		return true
	}
	// Like a wait, the deadline is on the injected clock and the polling in
	// real time.
	wait, _ := s.delay(r.PathValue("app"), store.SecretsWait)
	deadline := s.clk.Now().Add(wait)
	for {
		version, err := s.store.SecretsVersion(r.PathValue("app"))
		if s.handleSecretLookup(w, err) {
			return false
		}
		if version >= want {
			return true
		}
		if !s.clk.Now().Before(deadline) {
			s.writeError(w, http.StatusInternalServerError, "unavailable: 502 Bad Gateway")
			return false
		}
		select {
		case <-r.Context().Done():
			return false
		case <-time.After(waitPollInterval):
		}
	}
}

func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request) {
	if !s.awaitSecretsVersion(w, r) {
		return
	}
	secs, err := s.store.ListSecrets(r.PathValue("app"))
	if errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	writeJSON(w, http.StatusOK, flaps.ListAppSecretsResp{Secrets: secs})
}

func (s *Server) getSecret(w http.ResponseWriter, r *http.Request) {
	if !s.awaitSecretsVersion(w, r) {
		return
	}
	sec, err := s.store.GetSecret(r.PathValue("app"), r.PathValue("name"))
	if s.handleSecretLookup(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, sec)
}

func (s *Server) setSecret(w http.ResponseWriter, r *http.Request) {
	app, name := r.PathValue("app"), r.PathValue("name")
	if _, err := s.store.GetApp(app); errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	var req flaps.SetAppSecretRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	now := s.clk.Now().UTC().Format(time.RFC3339Nano)
	sec, version, err := s.store.SetSecret(app, name, req.Value, now)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, flaps.SetAppSecretResp{AppSecret: sec, Version: version})
}

// updateSecrets handles POST .../secrets: set and delete many secrets at once.
// The batch is validated first and applied atomically under a single new
// secrets version; a null value deletes that secret. The answer lists the
// app's secrets, with the values this call set.
func (s *Server) updateSecrets(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if _, err := s.store.GetApp(app); errors.Is(err, store.ErrAppNotFound) {
		s.writeError(w, http.StatusNotFound, "app not found")
		return
	}
	var req flaps.UpdateAppSecretsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Values) == 0 {
		s.writeError(w, http.StatusBadRequest, "values is required")
		return
	}
	for name := range req.Values {
		if name == "" {
			s.writeError(w, http.StatusBadRequest, "secret names must not be empty")
			return
		}
	}
	now := s.clk.Now().UTC().Format(time.RFC3339Nano)
	secs, version, err := s.store.UpdateSecrets(app, req.Values, now)
	if s.handleSecretLookup(w, err) {
		return
	}
	// As on Fly, the answer lists only the secrets this call named, by name:
	// one it set with its value, in clear, and its digest; one it unset with
	// its name alone.
	digests := make(map[string]string, len(secs))
	for _, sec := range secs {
		digests[sec.Name] = sec.Digest
	}
	named := make([]flaps.AppSecret, 0, len(req.Values))
	for _, name := range slices.Sorted(maps.Keys(req.Values)) {
		sec := flaps.AppSecret{Name: name}
		if v := req.Values[name]; v != nil {
			value := *v
			sec.Value, sec.Digest = &value, digests[name]
		}
		named = append(named, sec)
	}
	writeJSON(w, http.StatusOK, flaps.UpdateAppSecretsResp{Secrets: named, Version: version, VersionAgain: version})
}

func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	version, err := s.store.DeleteSecret(r.PathValue("app"), r.PathValue("name"))
	if s.handleSecretLookup(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, flaps.DeleteAppSecretResp{Version: version})
}

func (s *Server) handleSecretLookup(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrAppNotFound):
		s.writeError(w, http.StatusNotFound, "app not found")
	case errors.Is(err, store.ErrSecretNotFound):
		s.writeError(w, http.StatusNotFound, "secret not found")
	default:
		s.writeError(w, http.StatusInternalServerError, err.Error())
	}
	return true
}
