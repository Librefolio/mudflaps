package proxy

import (
	"context"
	"errors"
	"net"
	"syscall"
	"time"

	"github.com/intentius/mudflaps/internal/store"
)

// refusedRetryInterval is how often a refused connection is tried again.
const refusedRetryInterval = 250 * time.Millisecond

// dialFunc dials a machine.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// refusedRetryKey is the context key of a request's refused retry.
type refusedRetryKey struct{}

// withRefusedRetry has a request to app tried again on a refused connection for
// as long as is set for the app, or else for every app (Config.RefusedRetry).
func (p *Proxy) withRefusedRetry(ctx context.Context, app string) context.Context {
	d, ok := p.store.AppDelay(app, store.ProxyRefusedRetry)
	if !ok {
		d = p.cfg.RefusedRetry
	}
	return context.WithValue(ctx, refusedRetryKey{}, d)
}

// retryRefused dials again while the machine refuses the connection, for as
// long as the request's context says (see withRefusedRetry), then gives up with
// the refusal. It waits in real time, since it waits on the network.
func retryRefused(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		d, _ := ctx.Value(refusedRetryKey{}).(time.Duration)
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
