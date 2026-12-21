package proxy

import (
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/intentius/mudflaps/internal/flaps"
)

// TestRefusedRetry: with RefusedRetry the proxy tries a machine that refuses
// the connection again until it listens, and answers the empty 502 only once
// the retry has run out, as Fly's proxy does.
func TestRefusedRetry(t *testing.T) {
	const retry = 2 * time.Second
	r := newRig(t, Config{RefusedRetry: retry})
	r.app("down")
	r.machine("down", "x", flaps.StateStarted, nil) // nothing listens
	start := time.Now()
	if resp, body := r.get("down.localhost", "/"); resp.StatusCode != http.StatusBadGateway || body != "" {
		t.Fatalf("refused connection = %d %q, want an empty 502", resp.StatusCode, body)
	}
	if took := time.Since(start); took < retry {
		t.Fatalf("the 502 came after %s, want at least %s", took, retry)
	}

	// A machine that starts listening within the retry gets the request.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	r.app("late")
	cfg := &flaps.MachineConfig{Image: "app", Services: []flaps.Service{{
		Protocol: "tcp", InternalPort: port, Ports: []flaps.Port{{Port: 80, Handlers: []string{"http"}}},
	}}}
	if _, err := r.st.CreateMachine("late", flaps.Machine{ID: "l", State: flaps.StateStarted, Region: "fra", Config: cfg}); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("late")) })}
	t.Cleanup(func() { _ = srv.Close() })
	go func() {
		time.Sleep(600 * time.Millisecond)
		late, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			return // the port was taken meanwhile: the request below fails and says so
		}
		_ = srv.Serve(late)
	}()
	if resp, body := r.get("late.localhost", "/"); resp.StatusCode != http.StatusOK || body != "late" {
		t.Fatalf("machine listening late = %d %q, want 200 late", resp.StatusCode, body)
	}
}
