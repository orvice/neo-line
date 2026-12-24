package iphistory

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// localDNS starts an in-process DNS server on a loopback UDP/TCP port and
// returns its address. No test ever reaches a real resolver: the server lives
// in this process and answers from the handler.
func localDNS(t *testing.T, handler dns.HandlerFunc) string {
	t.Helper()
	pc, tcpLn := listenDNSPair(t)

	addr := pc.LocalAddr().String()
	udpSrv := &dns.Server{PacketConn: pc, Handler: handler}
	started := make(chan struct{})
	udpSrv.NotifyStartedFunc = func() { close(started) }
	go func() { _ = udpSrv.ActivateAndServe() }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("udp dns server did not start")
	}

	tcpSrv := &dns.Server{Listener: tcpLn, Handler: handler}
	tcpStarted := make(chan struct{})
	tcpSrv.NotifyStartedFunc = func() { close(tcpStarted) }
	go func() { _ = tcpSrv.ActivateAndServe() }()
	select {
	case <-tcpStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("tcp dns server did not start")
	}

	t.Cleanup(func() {
		_ = udpSrv.Shutdown()
		_ = tcpSrv.Shutdown()
	})
	return addr
}

// listenDNSPair reserves one port for both transports. The resolver retries a
// truncated answer over TCP on the same address, so the two listeners must
// share a port; because UDP and TCP ports are allocated independently, the
// pair is retried until both are free.
func listenDNSPair(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 64; attempt++ {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			lastErr = err
			continue
		}
		addr := pc.LocalAddr().String()
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			lastErr = err
			_ = pc.Close()
			continue
		}
		return pc, ln
	}
	t.Fatalf("reserve a dns udp/tcp port pair: %v", lastErr)
	return nil, nil
}

// answerA builds a NOERROR reply to req carrying A records with the given TTL.
func answerA(req *dns.Msg, ttl uint32, ips ...string) *dns.Msg {
	m := new(dns.Msg)
	m.SetReply(req)
	m.Authoritative = true
	name := req.Question[0].Name
	for _, ip := range ips {
		m.Answer = append(m.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl},
			A:   net.ParseIP(ip).To4(),
		})
	}
	return m
}

// answerAAAA builds a NOERROR reply to req carrying AAAA records with the TTL.
func answerAAAA(req *dns.Msg, ttl uint32, ips ...string) *dns.Msg {
	m := new(dns.Msg)
	m.SetReply(req)
	m.Authoritative = true
	name := req.Question[0].Name
	for _, ip := range ips {
		m.Answer = append(m.Answer, &dns.AAAA{
			Hdr:  dns.RR_Header{Name: name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: ttl},
			AAAA: net.ParseIP(ip).To16(),
		})
	}
	return m
}

// emptyAnswer builds a NOERROR reply to req with no record.
func emptyAnswer(req *dns.Msg) *dns.Msg {
	m := new(dns.Msg)
	m.SetReply(req)
	m.Authoritative = true
	return m
}

// rcodeAnswer builds a reply to req with the given rcode.
func rcodeAnswer(req *dns.Msg, rcode int) *dns.Msg {
	m := new(dns.Msg)
	m.SetReply(req)
	m.Rcode = rcode
	m.Authoritative = true
	return m
}

// zoneHandler answers A and AAAA from separate closures, so a test can script
// a healthy stack next to a failing one.
func zoneHandler(a, aaaa func(*dns.Msg) *dns.Msg) dns.HandlerFunc {
	return func(w dns.ResponseWriter, req *dns.Msg) {
		resp := emptyAnswer(req)
		if len(req.Question) > 0 {
			switch req.Question[0].Qtype {
			case dns.TypeA:
				if a != nil {
					resp = a(req)
				}
			case dns.TypeAAAA:
				if aaaa != nil {
					resp = aaaa(req)
				}
			}
		}
		_ = w.WriteMsg(resp)
	}
}

// newLocalResolver builds a SystemResolver pointed at an in-process server.
func newLocalResolver(t *testing.T, handler dns.HandlerFunc) *SystemResolver {
	t.Helper()
	addr := localDNS(t, handler)
	resolver, err := NewSystemResolver(ResolverConfig{Servers: []string{addr}, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("new resolver: %v", err)
	}
	return resolver
}

func TestSystemResolverNormalizesAndSortsAddresses(t *testing.T) {
	// The server answers out of order with a duplicate; the observation must be
	// sorted and deduplicated so an unordered answer is never a change.
	resolver := newLocalResolver(t, zoneHandler(
		func(req *dns.Msg) *dns.Msg {
			return answerA(req, 120, "192.0.2.20", "192.0.2.10", "192.0.2.20")
		},
		func(req *dns.Msg) *dns.Msg {
			return answerAAAA(req, 90, "2001:db8::2", "2001:db8::1", "2001:db8::2")
		},
	))

	obs, err := resolver.Lookup(context.Background(), "ddns.example.com")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if want := []string{"192.0.2.10", "192.0.2.20"}; !reflect.DeepEqual(obs.IPv4, want) {
		t.Fatalf("ipv4 = %v, want %v", obs.IPv4, want)
	}
	if want := []string{"2001:db8::1", "2001:db8::2"}; !reflect.DeepEqual(obs.IPv6, want) {
		t.Fatalf("ipv6 = %v, want %v", obs.IPv6, want)
	}
	// The smallest TTL across both families drives the schedule.
	if obs.MinTTLSeconds != 90 {
		t.Fatalf("min ttl = %d, want 90", obs.MinTTLSeconds)
	}
}

func TestSystemResolverSingleStackEmptyRecordIsLegal(t *testing.T) {
	t.Run("ipv4 only host has no aaaa", func(t *testing.T) {
		resolver := newLocalResolver(t, zoneHandler(
			func(req *dns.Msg) *dns.Msg { return answerA(req, 300, "192.0.2.10") },
			func(req *dns.Msg) *dns.Msg { return emptyAnswer(req) },
		))
		obs, err := resolver.Lookup(context.Background(), "v4.example.com")
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if !reflect.DeepEqual(obs.IPv4, []string{"192.0.2.10"}) {
			t.Fatalf("ipv4 = %v", obs.IPv4)
		}
		if len(obs.IPv6) != 0 {
			t.Fatalf("ipv6 = %v, want empty", obs.IPv6)
		}
		if obs.MinTTLSeconds != 300 {
			t.Fatalf("min ttl = %d, want 300 (the empty family contributes nothing)", obs.MinTTLSeconds)
		}
	})

	t.Run("ipv6 only host has no a", func(t *testing.T) {
		resolver := newLocalResolver(t, zoneHandler(
			func(req *dns.Msg) *dns.Msg { return emptyAnswer(req) },
			func(req *dns.Msg) *dns.Msg { return answerAAAA(req, 60, "2001:db8::1") },
		))
		obs, err := resolver.Lookup(context.Background(), "v6.example.com")
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if len(obs.IPv4) != 0 {
			t.Fatalf("ipv4 = %v, want empty", obs.IPv4)
		}
		if !reflect.DeepEqual(obs.IPv6, []string{"2001:db8::1"}) {
			t.Fatalf("ipv6 = %v", obs.IPv6)
		}
	})

	t.Run("nxdomain on one stack is an empty set", func(t *testing.T) {
		resolver := newLocalResolver(t, zoneHandler(
			func(req *dns.Msg) *dns.Msg { return answerA(req, 120, "192.0.2.10") },
			func(req *dns.Msg) *dns.Msg { return rcodeAnswer(req, dns.RcodeNameError) },
		))
		obs, err := resolver.Lookup(context.Background(), "v4.example.com")
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if !reflect.DeepEqual(obs.IPv4, []string{"192.0.2.10"}) {
			t.Fatalf("ipv4 = %v", obs.IPv4)
		}
	})
}

func TestSystemResolverBothStacksEmptyFails(t *testing.T) {
	t.Run("noerror empty", func(t *testing.T) {
		resolver := newLocalResolver(t, zoneHandler(
			func(req *dns.Msg) *dns.Msg { return emptyAnswer(req) },
			func(req *dns.Msg) *dns.Msg { return emptyAnswer(req) },
		))
		if _, err := resolver.Lookup(context.Background(), "empty.example.com"); !errors.Is(err, ErrNoDNSAddress) {
			t.Fatalf("err = %v, want ErrNoDNSAddress", err)
		}
	})

	t.Run("nxdomain on both stacks", func(t *testing.T) {
		resolver := newLocalResolver(t, zoneHandler(
			func(req *dns.Msg) *dns.Msg { return rcodeAnswer(req, dns.RcodeNameError) },
			func(req *dns.Msg) *dns.Msg { return rcodeAnswer(req, dns.RcodeNameError) },
		))
		if _, err := resolver.Lookup(context.Background(), "gone.example.com"); !errors.Is(err, ErrNoDNSAddress) {
			t.Fatalf("err = %v, want ErrNoDNSAddress", err)
		}
	})
}

func TestSystemResolverPartialFailureFailsWholeLookup(t *testing.T) {
	cases := map[string]struct {
		a    func(*dns.Msg) *dns.Msg
		aaaa func(*dns.Msg) *dns.Msg
	}{
		"aaaa servfail": {
			a:    func(req *dns.Msg) *dns.Msg { return answerA(req, 120, "192.0.2.10") },
			aaaa: func(req *dns.Msg) *dns.Msg { return rcodeAnswer(req, dns.RcodeServerFailure) },
		},
		"a refused": {
			a:    func(req *dns.Msg) *dns.Msg { return rcodeAnswer(req, dns.RcodeRefused) },
			aaaa: func(req *dns.Msg) *dns.Msg { return answerAAAA(req, 120, "2001:db8::1") },
		},
		"a nxdomain but aaaa servfail": {
			a:    func(req *dns.Msg) *dns.Msg { return rcodeAnswer(req, dns.RcodeNameError) },
			aaaa: func(req *dns.Msg) *dns.Msg { return rcodeAnswer(req, dns.RcodeServerFailure) },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resolver := newLocalResolver(t, zoneHandler(tc.a, tc.aaaa))
			obs, err := resolver.Lookup(context.Background(), "partial.example.com")
			if err == nil {
				t.Fatalf("partial failure must fail the lookup, got %+v", obs)
			}
			if !errors.Is(err, ErrDNSLookupFailed) {
				t.Fatalf("err = %v, want ErrDNSLookupFailed", err)
			}
			if len(obs.IPv4) != 0 || len(obs.IPv6) != 0 {
				t.Fatalf("failed lookup must not return addresses: %+v", obs)
			}
		})
	}
}

func TestSystemResolverTimeoutFailsLookup(t *testing.T) {
	// A packet listener that never answers makes both exchanges time out.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer pc.Close()
	resolver, err := NewSystemResolver(ResolverConfig{
		Servers: []string{pc.LocalAddr().String()},
		Timeout: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new resolver: %v", err)
	}
	start := time.Now()
	_, err = resolver.Lookup(context.Background(), "slow.example.com")
	if err == nil {
		t.Fatal("timeout must fail the lookup")
	}
	if !errors.Is(err, ErrDNSLookupFailed) {
		t.Fatalf("err = %v, want ErrDNSLookupFailed", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("lookup took %v, the timeout was not applied", elapsed)
	}
}

func TestSystemResolverDropsWrongFamilyAndCNAME(t *testing.T) {
	// A server that answers the A query with a CNAME plus A records, and the
	// AAAA query with an address-mapped AAAA (::ffff:...), which is not IPv6.
	resolver := newLocalResolver(t, zoneHandler(
		func(req *dns.Msg) *dns.Msg {
			m := answerA(req, 120, "192.0.2.10")
			m.Answer = append([]dns.RR{&dns.CNAME{
				Hdr:    dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 120},
				Target: "target.example.net.",
			}}, m.Answer...)
			return m
		},
		func(req *dns.Msg) *dns.Msg {
			return answerAAAA(req, 120, "::ffff:192.0.2.10")
		},
	))
	obs, err := resolver.Lookup(context.Background(), "alias.example.com")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if !reflect.DeepEqual(obs.IPv4, []string{"192.0.2.10"}) {
		t.Fatalf("ipv4 = %v", obs.IPv4)
	}
	if len(obs.IPv6) != 0 {
		t.Fatalf("ipv6 = %v, want empty: an IPv4-mapped AAAA is not IPv6", obs.IPv6)
	}
}

func TestNormalizeDNSServer(t *testing.T) {
	valid := map[string]string{
		"1.1.1.1":              "1.1.1.1:53",
		"8.8.8.8:5353":         "8.8.8.8:5353",
		"2001:4860:4860::8888": "[2001:4860:4860::8888]:53",
		"[2001:db8::1]:53":     "[2001:db8::1]:53",
		"  192.0.2.1  ":        "192.0.2.1:53",
	}
	for in, want := range valid {
		got, err := normalizeDNSServer(in)
		if err != nil {
			t.Fatalf("normalizeDNSServer(%q): %v", in, err)
		}
		if got != want {
			t.Fatalf("normalizeDNSServer(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"", "   ", "dns.example.com", "dns.example.com:53", "1.1.1.1:notaport", "not an ip"} {
		if got, err := normalizeDNSServer(in); err == nil {
			t.Fatalf("normalizeDNSServer(%q) = %q, want error", in, got)
		} else if !errors.Is(err, ErrInvalidDNSServer) {
			t.Fatalf("normalizeDNSServer(%q) err = %v, want ErrInvalidDNSServer", in, err)
		}
	}
}

func TestNewSystemResolverFromResolvConf(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/resolv.conf"
	if err := writeFile(path, "nameserver 192.0.2.53\nnameserver 2001:db8::53\n"); err != nil {
		t.Fatalf("write resolv.conf: %v", err)
	}
	resolver, err := NewSystemResolver(ResolverConfig{ResolvConfPath: path})
	if err != nil {
		t.Fatalf("new resolver: %v", err)
	}
	want := []string{"192.0.2.53:53", "[2001:db8::53]:53"}
	if !reflect.DeepEqual(resolver.servers, want) {
		t.Fatalf("servers = %v, want %v", resolver.servers, want)
	}
}

func TestNewSystemResolverRejectsMissingResolvConf(t *testing.T) {
	if _, err := NewSystemResolver(ResolverConfig{ResolvConfPath: t.TempDir() + "/absent.conf"}); err == nil {
		t.Fatal("a missing resolv.conf must be reported")
	}
}

func TestCanonicalAddressSet(t *testing.T) {
	t.Run("dedupes and sorts", func(t *testing.T) {
		got := canonicalAddressSet([]string{"2001:db8::2", "2001:DB8::1", "2001:db8::2"})
		want := []string{"2001:db8::1", "2001:db8::2"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("drops invalid and zoned addresses", func(t *testing.T) {
		got := canonicalAddressSet([]string{"not-an-ip", "fe80::1%eth0", "192.0.2.1"})
		if !reflect.DeepEqual(got, []string{"192.0.2.1"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("canonicalizes ipv4 mapped ipv6", func(t *testing.T) {
		got := canonicalAddressSet([]string{"::ffff:192.0.2.1"})
		if !reflect.DeepEqual(got, []string{"::ffff:192.0.2.1"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("empty stays nil", func(t *testing.T) {
		if got := canonicalAddressSet(nil); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	})
}

func TestCombineMinTTL(t *testing.T) {
	cases := []struct {
		name       string
		ipv4, ipv6 []string
		ttl4, ttl6 uint32
		want       uint32
	}{
		{name: "both families takes the smaller", ipv4: []string{"192.0.2.1"}, ipv6: []string{"2001:db8::1"}, ttl4: 300, ttl6: 60, want: 60},
		{name: "both families reversed", ipv4: []string{"192.0.2.1"}, ipv6: []string{"2001:db8::1"}, ttl4: 60, ttl6: 300, want: 60},
		{name: "ipv4 only", ipv4: []string{"192.0.2.1"}, ttl4: 120, ttl6: 30, want: 120},
		{name: "ipv6 only", ipv6: []string{"2001:db8::1"}, ttl4: 30, ttl6: 120, want: 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := combineMinTTL(tc.ipv4, tc.ipv6, tc.ttl4, tc.ttl6); got != tc.want {
				t.Fatalf("combineMinTTL = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSystemResolverIsSafeForConcurrentUse(t *testing.T) {
	resolver := newLocalResolver(t, zoneHandler(
		func(req *dns.Msg) *dns.Msg { return answerA(req, 120, "192.0.2.10") },
		func(req *dns.Msg) *dns.Msg { return emptyAnswer(req) },
	))

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			obs, err := resolver.Lookup(context.Background(), "concurrent.example.com")
			if err != nil {
				errs <- err
				return
			}
			if len(obs.IPv4) != 1 {
				errs <- errors.New("unexpected address count")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent lookup: %v", err)
	}
}

// writeFile is a tiny helper kept next to the resolver tests.
func writeFile(path, contents string) error {
	return os.WriteFile(path, []byte(contents), 0o600)
}
