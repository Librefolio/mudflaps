// Package id generates identifiers that mimic the shapes used by Fly's
// Machines API: short hex machine IDs and ULID-like uppercase instance IDs.
package id

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
)

// crockford is the uppercase alphabet used for instance IDs. It mirrors the
// look of Fly instance IDs, which resemble ULIDs.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Machine returns a 14-character hex identifier, matching the shape of Fly
// machine IDs (for example "148ed19d1d4986").
func Machine() string {
	b := make([]byte, 7)
	mustRead(b)
	return hex.EncodeToString(b)
}

// Instance returns a 26-character uppercase identifier, matching the shape of
// Fly instance IDs. Each call is unique, which is what lets an update mint a
// fresh instance ID for a new machine version.
func Instance() string {
	b := make([]byte, 26)
	mustRead(b)
	out := make([]byte, 26)
	for i := range b {
		out[i] = crockford[int(b[i])%len(crockford)]
	}
	return string(out)
}

// Event returns the identifier of a machine event recorded at ms, in Unix
// milliseconds: a ULID, as Fly's are, which sorts by time. If after, the
// previous event's, is of the same millisecond, it is the next one after it.
func Event(ms int64, after string) string {
	const timeLen = 10
	out := []byte(Instance())
	for i := timeLen - 1; i >= 0; i-- {
		out[i] = crockford[ms&31]
		ms >>= 5
	}
	if len(after) != len(out) || after[:timeLen] != string(out[:timeLen]) {
		return string(out)
	}
	copy(out, after)
	for i := len(out) - 1; i >= timeLen; i-- {
		if n := strings.IndexByte(crockford, out[i]); n < len(crockford)-1 {
			out[i] = crockford[n+1]
			break
		}
		out[i] = crockford[0]
	}
	return string(out)
}

// App returns a 16-character lowercase hex identifier for an app. Fly's app
// IDs are opaque strings; this one only has to be unique.
func App() string {
	b := make([]byte, 8)
	mustRead(b)
	return hex.EncodeToString(b)
}

// Volume returns a "vol_"-prefixed identifier, matching the shape of Fly volume
// IDs (for example "vol_0abc12de34fg56hi").
func Volume() string {
	b := make([]byte, 8)
	mustRead(b)
	return "vol_" + hex.EncodeToString(b)
}

// Snapshot returns a "vs_"-prefixed identifier, matching the shape of Fly
// volume snapshot IDs.
func Snapshot() string {
	b := make([]byte, 8)
	mustRead(b)
	return "vs_" + hex.EncodeToString(b)
}

// Nonce returns a random hex string suitable for use as a lease nonce.
func Nonce() string {
	b := make([]byte, 16)
	mustRead(b)
	return hex.EncodeToString(b)
}

func mustRead(b []byte) {
	if _, err := rand.Read(b); err != nil {
		// crypto/rand.Read never fails on the platforms we target; if it
		// somehow does there is nothing sensible to recover to.
		panic("mudflaps: entropy source unavailable: " + err.Error())
	}
}
