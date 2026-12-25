package iprotation

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
)

// ErrDestinationBlocked is returned by dialers when the resolved address is
// not a permitted public destination. The address is intentionally omitted.
var ErrDestinationBlocked = errors.New("destination address is not permitted")

var blockedPrefixes = func() []netip.Prefix {
	cidrs := []string{
		"0.0.0.0/8",      // "this" network
		"100.64.0.0/10",  // carrier-grade NAT
		"192.0.0.0/24",   // IETF protocol assignments
		"198.18.0.0/15",  // benchmarking
		"240.0.0.0/4",    // reserved, includes broadcast
		"64:ff9b::/96",   // NAT64: can embed any IPv4, including internal ones
		"64:ff9b:1::/48", // local-use NAT64
		"100::/64",       // discard-only
		"2001::/32",      // Teredo
		"2002::/16",      // 6to4: embeds an IPv4
		"fec0::/10",      // deprecated site-local
		"::ffff:0:0/96",  // IPv4-mapped (also unmapped before checking)
		"::/128",         // unspecified
	}
	out := make([]netip.Prefix, len(cidrs))
	for i, c := range cidrs {
		out[i] = netip.MustParsePrefix(c)
	}
	return out
}()

// DestinationAllowed reports whether ip is a routable public unicast address.
// Loopback, private (RFC 1918 / ULA), link-local (including cloud metadata
// 169.254.169.254), multicast, unspecified and special-use ranges are refused
// so a configured hostname cannot be pointed at internal infrastructure.
func DestinationAllowed(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// DialGuardControl is a net.Dialer.Control hook. It runs after DNS resolution
// with the concrete address about to be connected, defeating DNS rebinding and
// hostnames that resolve to internal or metadata addresses.
func DialGuardControl(allowPrivate bool) func(network, address string, _ syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		if allowPrivate {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return ErrDestinationBlocked
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !DestinationAllowed(ip) {
			return ErrDestinationBlocked
		}
		return nil
	}
}
