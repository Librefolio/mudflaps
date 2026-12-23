package proxy

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

// TestInterruptedReadStaysInterrupted: a read that begins after the server has
// interrupted reads, with a deadline in the past, fails at once, also after a
// write; and reads work again once the server sets another deadline.
func TestInterruptedReadStaysInterrupted(t *testing.T) {
	for name, set := range map[string]func(net.Conn, time.Time) error{
		"SetReadDeadline": net.Conn.SetReadDeadline,
		"SetDeadline":     net.Conn.SetDeadline,
	} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			il := &idleListener{Listener: ln, timeout: 2 * time.Second, conns: map[*idleConn]struct{}{}}
			defer func() { _ = il.Close() }()
			client, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			conn, err := il.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()

			_ = set(conn, time.Unix(1, 0))
			_, _ = conn.Write([]byte("x"))
			start := time.Now()
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("interrupted read: %v, want its deadline exceeded", err)
			}
			if took := time.Since(start); took > time.Second {
				t.Fatalf("the interrupted read ended after %v, want at once", took)
			}

			_ = set(conn, time.Time{})
			if conn.(*idleConn).interrupted {
				t.Fatal("reads are still interrupted once the deadline is cleared")
			}
			if _, err := client.Write([]byte("y")); err != nil {
				t.Fatal(err)
			}
			if n, err := conn.Read(make([]byte, 1)); n != 1 || err != nil {
				t.Fatalf("read after the interruption = %d, %v; want the byte sent", n, err)
			}
		})
	}
}
