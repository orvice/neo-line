package executor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
)

// NetObserver is the production Observer. It uses the system resolver for DDNS
// lookups and a certificate-verifying HTTPS client for the service check.
//
// It never sends anything state-changing: DDNS verification is a lookup and the
// service check is a GET. Both are safe to retry, which is why they are the only
// parts of a rotation that do.
type NetObserver struct {
	// Resolver overrides the DNS resolver; nil uses net.DefaultResolver.
	Resolver *net.Resolver
	// HTTPClient overrides the verification client; nil builds a strict one.
	HTTPClient *http.Client
	// Timeout bounds each observation. Default 10s.
	Timeout time.Duration
	// AllowPrivateDestinations permits loopback / private / link-local
	// destinations. Production must keep it false to block SSRF to internal
	// networks or cloud metadata endpoints; tests/local simulators may enable it.
	AllowPrivateDestinations bool
}

const (
	defaultObserveTimeout = 10 * time.Second
	maxVerifyBodyBytes    = 32 << 10
)

func (o NetObserver) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return defaultObserveTimeout
}

// ResolveIPv4 looks hostname up and returns only IPv4 answers.
func (o NetObserver) ResolveIPv4(ctx context.Context, hostname string) ([]netip.Addr, error) {
	if strings.TrimSpace(hostname) == "" {
		return nil, errors.New("observer: hostname is required")
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout())
	defer cancel()
	resolver := o.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addrs, err := resolver.LookupNetIP(ctx, "ip4", hostname)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if a.Is4() {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("observer: no IPv4 answer for %s", hostname)
	}
	return out, nil
}

// CheckHTTPS fetches rawURL over HTTPS and returns nil only when the TLS
// handshake verified and the response was 2xx. Redirects are never followed
// (3xx fails the check), proxies are never used, and dialed addresses must be
// public unless AllowPrivateDestinations is explicitly enabled.
func (o NetObserver) CheckHTTPS(ctx context.Context, rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("observer: url is required")
	}
	if _, err := iprotation.ValidateVerificationURL(rawURL); err != nil {
		return err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return iprotation.ErrInvalidVerificationURL
	}
	if ip, perr := netip.ParseAddr(u.Hostname()); perr == nil && !o.AllowPrivateDestinations && !iprotation.DestinationAllowed(ip) {
		return iprotation.ErrDestinationBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout())
	defer cancel()
	client := o.HTTPClient
	if client == nil {
		dialer := &net.Dialer{
			Timeout: o.timeout(),
			Control: iprotation.DialGuardControl(o.AllowPrivateDestinations),
		}
		client = &http.Client{
			Timeout: o.timeout(),
			Transport: &http.Transport{
				Proxy:             nil,
				DialContext:       dialer.DialContext,
				DisableKeepAlives: true,
				TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("observer: build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxVerifyBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("observer: https check returned status %d", resp.StatusCode)
	}
	return nil
}
