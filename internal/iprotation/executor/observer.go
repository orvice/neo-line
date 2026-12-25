// Package executor runs manual public-IPv4 rotations asynchronously and
// verifies their effect. It owns the only path that may send the rotation POST.
//
// The safety model has three parts:
//
//   - At most one POST per operation. The durable execution state moves
//     PENDING_DISPATCH -> DISPATCHING with a compare-and-set before the request
//     is built, so concurrent replicas, restarts and lease takeovers cannot each
//     send one. A marker that is stuck in DISPATCHING is resolved by read-only
//     observation and never resent.
//   - Success means verified. The provider's 2xx is only "accepted"; the
//     operation reaches CHANGED only when the address changed and every
//     configured verification (DDNS convergence, business HTTPS/TLS) passed.
//     Observation and verification retry; the POST never does.
//   - Every terminal outcome is distinct: failed (definite, address unchanged),
//     unchanged (confirmed unchanged), outcome_unknown (may have taken effect),
//     service_unrecovered (address changed, a check failed), recovery_failed
//     (could not resolve), changed (all checks passed).
package executor

import (
	"context"
	"net/netip"
)

// Observer performs the read-only observations a rotation is verified with. It
// never triggers a change, so it is safe to retry.
type Observer interface {
	// ResolveIPv4 returns the IPv4 addresses hostname currently resolves to.
	ResolveIPv4(ctx context.Context, hostname string) ([]netip.Addr, error)
	// CheckHTTPS fetches rawURL over HTTPS with certificate verification and
	// returns nil only for a completed handshake and a 2xx response.
	CheckHTTPS(ctx context.Context, rawURL string) error
}
