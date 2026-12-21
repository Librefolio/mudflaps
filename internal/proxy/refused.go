package proxy

import (
	"context"
	"errors"
	"net"
	"syscall"
	"time"
)

// refusedRetryInterval is how often a refused connection is tried again.
const refusedRetryInterval = 250 * time.Millisecond

// dialFunc dials a machine.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// retryRefused dials again while the machine refuses the connection, for up
// to d (see Config.RefusedRetry), then gives up with the refusal. It waits in
// real time, since it waits on the network.
func retryRefused(dial dialFunc, d time.Duration) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		deadline := time.Now().Add(d)
		for {
			conn, err := dial(ctx, network, addr)
			left := time.Until(deadline)
			if err == nil || !errors.Is(err, syscall.ECONNREFUSED) || left <= 0 {
				return conn, err
			}
			t := time.NewTimer(min(refusedRetryInterval, left))
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, err
			case <-t.C:
			}
		}
	}
}
