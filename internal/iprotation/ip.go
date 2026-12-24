package iprotation

import (
	"errors"
	"net/netip"
	"strings"
)

// ErrInvalidIPv4 is returned for anything that is not an acceptable public
// IPv4 literal.
var ErrInvalidIPv4 = errors.New("invalid public IPv4 address")

var nonPublicPrefixes = mustPrefixes(
	"0.0.0.0/8",      // "this" network
	"10.0.0.0/8",     // private
	"100.64.0.0/10",  // carrier-grade NAT
	"127.0.0.0/8",    // loopback
	"169.254.0.0/16", // link-local
	"172.16.0.0/12",  // private
	"192.0.0.0/24",   // IETF protocol assignments
	"192.168.0.0/16", // private
	"198.18.0.0/15",  // benchmarking
	"224.0.0.0/4",    // multicast
	"240.0.0.0/4",    // reserved, includes broadcast
)

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(cidrs))
	for i, c := range cidrs {
		out[i] = netip.MustParsePrefix(c)
	}
	return out
}

// ParsePublicIPv4 parses a dotted-quad IPv4 literal and rejects addresses that
// can never be a Server's public address (private, loopback, link-local,
// CGNAT, multicast, reserved). IPv6, IPv4-mapped IPv6, zones, ports, CIDRs and
// zero-padded octets are rejected, so the canonical form is unique.
//
// The documentation ranges 192.0.2.0/24, 198.51.100.0/24 and 203.0.113.0/24
// are deliberately accepted: this feature is developed and tested only against
// local simulators using fictional addresses from those ranges.
func ParsePublicIPv4(s string) (netip.Addr, error) {
	if s != strings.TrimSpace(s) || s == "" {
		return netip.Addr{}, ErrInvalidIPv4
	}
	addr, err := netip.ParseAddr(s)
	if err != nil || !addr.Is4() {
		return netip.Addr{}, ErrInvalidIPv4
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return netip.Addr{}, ErrInvalidIPv4
		}
	}
	return addr, nil
}

// CanonicalIPv4 returns the canonical text of a valid public IPv4 literal.
func CanonicalIPv4(s string) (string, error) {
	addr, err := ParsePublicIPv4(s)
	if err != nil {
		return "", err
	}
	return addr.String(), nil
}
