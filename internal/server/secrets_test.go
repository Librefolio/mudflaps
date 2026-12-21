package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/intentius/mudflaps/internal/flaps"
)

func strPtr(s string) *string { return &s }

// TestUpdateSecretsInBulk covers POST .../secrets: a batch of sets and deletes
// lands atomically under one new version, and an invalid batch changes nothing.
func TestUpdateSecretsInBulk(t *testing.T) {
	h := newHarness(t)
	if code, body := h.do(http.MethodPost, "/v1/apps", flaps.CreateAppRequest{Name: "demo", OrgSlug: "personal"}, nil); code != http.StatusCreated {
		t.Fatalf("create app = %d %s", code, body)
	}
	code, body := h.do(http.MethodPost, "/v1/apps/demo/secrets/OLD", flaps.SetAppSecretRequest{Value: "x"}, nil)
	if code != http.StatusCreated {
		t.Fatalf("set OLD = %d %s", code, body)
	}
	var set flaps.SetAppSecretResp
	h.mustJSON(body, &set)

	code, body = h.do(http.MethodPost, "/v1/apps/demo/secrets", flaps.UpdateAppSecretsRequest{Values: map[string]*string{
		"A":       strPtr("alpha"),
		"B":       strPtr("beta"),
		"OLD":     nil, // delete
		"MISSING": nil, // deleting an absent secret is a no-op
	}}, nil)
	if code != http.StatusOK {
		t.Fatalf("bulk update = %d %s", code, body)
	}
	var upd flaps.UpdateAppSecretsResp
	h.mustJSON(body, &upd)
	if upd.Version != set.Version+1 {
		t.Fatalf("bulk version = %d, want exactly one bump over %d", upd.Version, set.Version)
	}
	// As on Fly, the answer carries the values the call set, in clear.
	value := func(sec flaps.AppSecret) string {
		if sec.Value == nil {
			return "<null>"
		}
		return *sec.Value
	}
	if len(upd.Secrets) != 2 || upd.Secrets[0].Name != "A" || upd.Secrets[1].Name != "B" || upd.Secrets[0].Digest == "" ||
		value(upd.Secrets[0]) != "alpha" || value(upd.Secrets[1]) != "beta" {
		t.Fatalf("bulk secrets = %+v, want A and B with digests and their values", upd.Secrets)
	}
	// Reads never carry a value.
	if _, body := h.do(http.MethodGet, "/v1/apps/demo/secrets", nil, nil); strings.Contains(string(body), "alpha") || strings.Contains(string(body), "beta") {
		t.Fatalf("a read leaked a value: %s", body)
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/demo/secrets/OLD", nil, nil); code != http.StatusNotFound {
		t.Fatalf("OLD after bulk delete = %d, want 404", code)
	}

	// An invalid batch is rejected whole: nothing set, no version spent.
	for _, bad := range []flaps.UpdateAppSecretsRequest{
		{Values: map[string]*string{"C": strPtr("c"), "": strPtr("nameless")}},
		{Values: map[string]*string{}},
	} {
		if code, body := h.do(http.MethodPost, "/v1/apps/demo/secrets", bad, nil); code != http.StatusBadRequest {
			t.Fatalf("bulk update %v = %d %s, want 400", bad.Values, code, body)
		}
	}
	if code, _ := h.do(http.MethodGet, "/v1/apps/demo/secrets/C", nil, nil); code != http.StatusNotFound {
		t.Fatal("a rejected batch set C")
	}
	_, body = h.do(http.MethodPost, "/v1/apps/demo/secrets", flaps.UpdateAppSecretsRequest{Values: map[string]*string{"A": strPtr("alpha2")}}, nil)
	upd = flaps.UpdateAppSecretsResp{}
	h.mustJSON(body, &upd)
	if upd.Version != set.Version+2 {
		t.Fatalf("version after rejected batches = %d, want %d", upd.Version, set.Version+2)
	}
	// Only the values this call set: B, untouched, has none.
	if len(upd.Secrets) != 2 || value(upd.Secrets[0]) != "alpha2" || upd.Secrets[1].Value != nil {
		t.Fatalf("secrets after setting A alone = %+v, want A's new value and none for B", upd.Secrets)
	}

	if code, _ := h.do(http.MethodPost, "/v1/apps/nope/secrets", flaps.UpdateAppSecretsRequest{Values: map[string]*string{"A": strPtr("a")}}, nil); code != http.StatusNotFound {
		t.Fatalf("bulk update on a missing app = %d, want 404", code)
	}
}
