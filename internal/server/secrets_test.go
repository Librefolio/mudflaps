package server

import (
	"fmt"
	"net/http"
	"slices"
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
	// As on Fly, the answer lists only the secrets the call named, by name:
	// those it set with their values, in clear, and digests, those it unset
	// by name alone; and the version twice, as version and Version.
	value := func(sec flaps.AppSecret) string {
		if sec.Value == nil {
			return "<null>"
		}
		return *sec.Value
	}
	var got []string
	for _, sec := range upd.Secrets {
		got = append(got, fmt.Sprintf("%s=%s digest:%t times:%t", sec.Name, value(sec), sec.Digest != "", sec.CreatedAt != nil || sec.UpdatedAt != nil))
	}
	want := []string{"A=alpha digest:true times:false", "B=beta digest:true times:false", "MISSING=<null> digest:false times:false", "OLD=<null> digest:false times:false"}
	if !slices.Equal(got, want) {
		t.Fatalf("bulk secrets = %v, want %v", got, want)
	}
	if upd.VersionAgain != upd.Version || !strings.Contains(string(body), fmt.Sprintf(`"Version":%d`, upd.Version)) {
		t.Fatalf("bulk answer = %s, want Version equal to version", body)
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
	// Only the secrets this call named: B, untouched, is not there.
	if len(upd.Secrets) != 1 || upd.Secrets[0].Name != "A" || value(upd.Secrets[0]) != "alpha2" {
		t.Fatalf("secrets after setting A alone = %+v, want A alone with its new value", upd.Secrets)
	}

	if code, _ := h.do(http.MethodPost, "/v1/apps/nope/secrets", flaps.UpdateAppSecretsRequest{Values: map[string]*string{"A": strPtr("a")}}, nil); code != http.StatusNotFound {
		t.Fatalf("bulk update on a missing app = %d, want 404", code)
	}
}
