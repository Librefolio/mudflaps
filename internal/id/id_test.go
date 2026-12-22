package id

import "testing"

// TestEvent: an event's id starts with its time, as a ULID does, and one of the
// same millisecond as the previous is the next after it.
func TestEvent(t *testing.T) {
	// The id and the time of an event captured on Fly on 2026-12-22.
	if got := Event(1797953839652, ""); len(got) != 26 || got[:10] != "01MAF6CRH4" {
		t.Fatalf("id = %s, want 26 characters after 01MAF6CRH4", got)
	}
	for after, want := range map[string]string{
		"01MAF6CRH40000000000000000": "01MAF6CRH40000000000000001",
		"01MAF6CRH4000000000000009Z": "01MAF6CRH400000000000000A0",
		"01MAF6CRH4000000000000HZZZ": "01MAF6CRH4000000000000J000",
	} {
		if got := Event(1797953839652, after); got != want {
			t.Errorf("the id after %s = %s, want %s", after, got, want)
		}
	}
	earlier := "01MAF6CRH3ZZZZZZZZZZZZZZZZ"
	if got := Event(1797953839652, earlier); got[:10] != "01MAF6CRH4" || got <= earlier {
		t.Errorf("the id after one of an earlier millisecond = %s", got)
	}
}
