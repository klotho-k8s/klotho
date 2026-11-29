package cleanup

import (
	"context"
	"fmt"
	"net"
	"time"
)

// DialTimeout bounds one reachability probe.
const DialTimeout = 3 * time.Second

// Gone makes a single probe: it reports whether the cluster looks gone right
// now. WatchNone is always gone (the caller asserted it). One probe is a
// snapshot; use Watch to require the outage to persist.
func Gone(ctx context.Context, h WatchHint) bool {
	switch h.Kind {
	case WatchTCP:
		d := net.Dialer{Timeout: DialTimeout}
		conn, err := d.DialContext(ctx, "tcp", h.Address)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	default:
		return true
	}
}

// Watch polls until the cluster has been continuously gone for the hint's grace
// window, then returns nil. It returns the context error if ctx ends first, or
// a timeout error when timeout (if > 0) elapses.
func Watch(ctx context.Context, h WatchHint, poll, timeout time.Duration, logf func(format string, args ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if poll <= 0 {
		poll = 5 * time.Second
	}
	grace := h.GraceDuration()
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	var goneSince time.Time
	for {
		if Gone(ctx, h) {
			if goneSince.IsZero() {
				goneSince = time.Now()
				logf("cluster API unreachable; confirming it stays gone for %s", grace)
			}
			if time.Since(goneSince) >= grace {
				return nil
			}
		} else if !goneSince.IsZero() {
			logf("cluster API reachable again; continuing to watch")
			goneSince = time.Time{}
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for the cluster API to go away", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}
