// Package iphistory implements the read-only DDNS observation engine behind
// neo-line's public IP tracking feature.
//
// It samples the IPv4/IPv6 address set published by one DDNS hostname per
// Server and records changes. It is completely independent of
// internal/scheduler and internal/probe: an observation never changes a
// Server, its monitors, its health status or its address on the cloud, and it
// never triggers a server IP rotation.
package iphistory

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

const (
	// defaultResolverTimeout bounds one A/AAAA exchange when the caller does
	// not set one. It is deliberately short: sampling runs in the background
	// and a slow server must not hold a tracker lease.
	defaultResolverTimeout = 5 * time.Second
	// defaultResolvConfPath is read when no DNS server is configured.
	defaultResolvConfPath = "/etc/resolv.conf"
	// defaultDNSPort is used for a nameserver configured without a port.
	defaultDNSPort = "53"
	// ednsUDPSize advertises a large enough EDNS0 buffer that multi-address
	// answers rarely truncate; truncated answers are retried over TCP anyway.
	ednsUDPSize = 1232
)

// DNSObservation is one successful DDNS lookup. Addresses are normalized:
// each family is validated, deduplicated and sorted, so the same set returned
// in a different order is indistinguishable.
type DNSObservation struct {
	IPv4 []string
	IPv6 []string
	// MinTTLSeconds is the smallest TTL among the returned records. It drives
	// the next sample time; zero means the server published no TTL hint.
	MinTTLSeconds uint32
}

// DNSResolver resolves the A and AAAA records of a DDNS hostname. Production
// uses SystemResolver; tests inject a fake so no test ever touches real DNS.
type DNSResolver interface {
	Lookup(ctx context.Context, host string) (DNSObservation, error)
}

var (
	// ErrDNSLookupFailed is returned when a lookup could not produce a usable
	// answer: a transport error, a timeout, or an unexpected DNS rcode. The
	// manager records it as a failed observation and keeps the last valid
	// address set.
	ErrDNSLookupFailed = errors.New("ddns lookup failed")
	// ErrNoDNSAddress is returned when both A and AAAA answered without a
	// single usable address. Treating it as success would erase the last valid
	// observation, so it is a failure.
	ErrNoDNSAddress = errors.New("ddns lookup returned no address")
	// ErrInvalidDNSServer is returned when a configured nameserver is neither
	// an IP address nor an ip:port pair.
	ErrInvalidDNSServer = errors.New("invalid dns server address")
)

// ResolverConfig configures SystemResolver.
type ResolverConfig struct {
	// Servers overrides the nameservers used for lookups. Each entry is an IP
	// or ip:port; an empty list reads ResolvConfPath.
	Servers []string
	// Timeout bounds one DNS exchange per nameserver. Zero keeps
	// defaultResolverTimeout.
	Timeout time.Duration
	// ResolvConfPath overrides the resolv.conf location (tests).
	ResolvConfPath string
}

// SystemResolver resolves DDNS records with miekg/dns, which reports record
// TTLs that net.Resolver hides.
type SystemResolver struct {
	servers []string
	timeout time.Duration
}

// NewSystemResolver builds a resolver from configuration. It fails when no
// nameserver can be determined, so a broken environment is visible at startup
// instead of as a silent sampling failure.
func NewSystemResolver(cfg ResolverConfig) (*SystemResolver, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultResolverTimeout
	}
	servers, err := resolveDNSServers(cfg)
	if err != nil {
		return nil, err
	}
	return &SystemResolver{servers: servers, timeout: timeout}, nil
}

// resolveDNSServers normalizes the configured nameservers, falling back to the
// system resolver configuration.
func resolveDNSServers(cfg ResolverConfig) ([]string, error) {
	if len(cfg.Servers) > 0 {
		servers := make([]string, 0, len(cfg.Servers))
		for _, raw := range cfg.Servers {
			addr, err := normalizeDNSServer(raw)
			if err != nil {
				return nil, err
			}
			servers = append(servers, addr)
		}
		return servers, nil
	}
	path := cfg.ResolvConfPath
	if path == "" {
		path = defaultResolvConfPath
	}
	conf, err := dns.ClientConfigFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(conf.Servers) == 0 {
		return nil, fmt.Errorf("%w: %s lists no nameserver", ErrInvalidDNSServer, path)
	}
	port := conf.Port
	if port == "" {
		port = defaultDNSPort
	}
	servers := make([]string, 0, len(conf.Servers))
	for _, server := range conf.Servers {
		addr, err := normalizeDNSServer(net.JoinHostPort(server, port))
		if err != nil {
			return nil, err
		}
		servers = append(servers, addr)
	}
	return servers, nil
}

// normalizeDNSServer accepts a bare IP or an ip:port pair and always returns a
// dialable host:port with the port defaulted to 53.
func normalizeDNSServer(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: address is empty", ErrInvalidDNSServer)
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return net.JoinHostPort(addr.String(), defaultDNSPort), nil
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %q", ErrInvalidDNSServer, raw)
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return "", fmt.Errorf("%w: %q", ErrInvalidDNSServer, raw)
	}
	if port == "" {
		port = defaultDNSPort
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return "", fmt.Errorf("%w: %q has an invalid port", ErrInvalidDNSServer, raw)
	}
	return net.JoinHostPort(addr.String(), strconv.Itoa(portNum)), nil
}

// Lookup queries A and AAAA concurrently and merges them into one observation.
//
// Semantics:
//   - A stack answering NOERROR with zero records is a legal empty set: a pure
//     IPv4 host simply has no AAAA record.
//   - NXDOMAIN means the name has no record of that type, so it is treated as
//     an empty set for that stack.
//   - Any transport error, timeout, SERVFAIL, REFUSED or other rcode on either
//     stack fails the whole lookup. A partial answer is never reported as
//     success, because it would look like the other family disappeared.
//   - Both stacks empty fails with ErrNoDNSAddress.
func (r *SystemResolver) Lookup(ctx context.Context, host string) (DNSObservation, error) {
	name := strings.TrimSpace(host)
	if name == "" {
		return DNSObservation{}, fmt.Errorf("%w: host is empty", ErrDNSLookupFailed)
	}
	fqdn := dns.Fqdn(strings.ToLower(name))

	var (
		wg         sync.WaitGroup
		ipv4, ipv6 []string
		ttl4, ttl6 uint32
		err4, err6 error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		ipv4, ttl4, err4 = r.lookupFamily(ctx, fqdn, dns.TypeA)
	}()
	go func() {
		defer wg.Done()
		ipv6, ttl6, err6 = r.lookupFamily(ctx, fqdn, dns.TypeAAAA)
	}()
	wg.Wait()

	if err4 != nil || err6 != nil {
		return DNSObservation{}, errors.Join(err4, err6)
	}
	if len(ipv4) == 0 && len(ipv6) == 0 {
		return DNSObservation{}, fmt.Errorf("%w: %s has neither an A nor an AAAA record", ErrNoDNSAddress, name)
	}
	return DNSObservation{
		IPv4:          ipv4,
		IPv6:          ipv6,
		MinTTLSeconds: combineMinTTL(ipv4, ipv6, ttl4, ttl6),
	}, nil
}

// combineMinTTL takes the smallest TTL among the families that returned
// records; an empty family contributes nothing.
func combineMinTTL(ipv4, ipv6 []string, ttl4, ttl6 uint32) uint32 {
	switch {
	case len(ipv4) > 0 && len(ipv6) > 0:
		if ttl4 < ttl6 {
			return ttl4
		}
		return ttl6
	case len(ipv4) > 0:
		return ttl4
	default:
		return ttl6
	}
}

// lookupFamily queries one record type, trying each nameserver in turn.
func (r *SystemResolver) lookupFamily(ctx context.Context, fqdn string, qtype uint16) ([]string, uint32, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(fqdn, qtype)
	msg.SetEdns0(ednsUDPSize, false)

	var lastErr error
	for _, server := range r.servers {
		resp, err := r.exchange(ctx, msg, server)
		if err != nil {
			lastErr = err
			continue
		}
		switch resp.Rcode {
		case dns.RcodeSuccess:
			addresses, ttl := collectAddresses(resp, qtype)
			return addresses, ttl, nil
		case dns.RcodeNameError:
			// The name does not exist for this record type: a legal empty set
			// for a single-stack host. Both stacks empty is caught by Lookup.
			return nil, 0, nil
		default:
			lastErr = fmt.Errorf("%w: %s query for %s answered %s",
				ErrDNSLookupFailed, dns.TypeToString[qtype], fqdn, dns.RcodeToString[resp.Rcode])
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: no dns server configured", ErrDNSLookupFailed)
	}
	return nil, 0, lastErr
}

// exchange sends one query over UDP, retrying over TCP when the answer is
// truncated.
func (r *SystemResolver) exchange(ctx context.Context, msg *dns.Msg, server string) (*dns.Msg, error) {
	udp := &dns.Client{Timeout: r.timeout, Net: "udp"}
	resp, _, err := udp.ExchangeContext(ctx, msg, server)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrDNSLookupFailed, server, err)
	}
	if !resp.Truncated {
		return resp, nil
	}
	tcp := &dns.Client{Timeout: r.timeout, Net: "tcp"}
	resp, _, err = tcp.ExchangeContext(ctx, msg, server)
	if err != nil {
		return nil, fmt.Errorf("%w: %s tcp retry: %w", ErrDNSLookupFailed, server, err)
	}
	return resp, nil
}

// collectAddresses extracts the records of the queried type, ignoring CNAMEs
// (a CNAME chain still ends in A/AAAA records in the answer section) and any
// record of the other family.
func collectAddresses(resp *dns.Msg, qtype uint16) ([]string, uint32) {
	var (
		addresses []string
		minTTL    uint32
		haveTTL   bool
	)
	for _, rr := range resp.Answer {
		var addr netip.Addr
		var ttl uint32
		switch rec := rr.(type) {
		case *dns.A:
			if qtype != dns.TypeA || rec.A == nil {
				continue
			}
			parsed, ok := netip.AddrFromSlice(rec.A.To4())
			if !ok {
				continue
			}
			addr, ttl = parsed, rec.Hdr.Ttl
		case *dns.AAAA:
			if qtype != dns.TypeAAAA || rec.AAAA == nil {
				continue
			}
			parsed, ok := netip.AddrFromSlice(rec.AAAA.To16())
			if !ok || !parsed.Is6() || parsed.Is4In6() {
				continue
			}
			addr, ttl = parsed, rec.Hdr.Ttl
		default:
			continue
		}
		addresses = append(addresses, addr.String())
		if !haveTTL || ttl < minTTL {
			minTTL, haveTTL = ttl, true
		}
	}
	return canonicalAddressSet(addresses), minTTL
}

// canonicalAddressSet validates addresses, drops duplicates and sorts them so
// an unordered or duplicated answer never looks like a change.
func canonicalAddressSet(addresses []string) []string {
	seen := make(map[string]struct{}, len(addresses))
	out := make([]string, 0, len(addresses))
	for _, raw := range addresses {
		addr, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil || addr.Zone() != "" {
			continue
		}
		canonical := addr.String()
		if _, ok := seen[canonical]; ok {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	sort.Strings(out)
	return out
}
