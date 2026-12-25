package httppost

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
)

const (
	// DefaultMaxResponseBytes caps how much of a provider response is read.
	DefaultMaxResponseBytes int64 = 64 << 10

	maxResponseHeaderBytes = 16 << 10
	tlsHandshakeTimeout    = 10 * time.Second
	userAgent              = "neo-line-ip-rotation/1"
)

// ErrServerMismatch is returned when a request names a Server other than the
// one the Provider is bound to.
var ErrServerMismatch = errors.New("request server_id does not match the provider binding")

// Policy is code-level network policy. It is never read from MongoDB or from a
// request, so a stored config cannot weaken it. The zero value is the
// production policy: https only, public destinations only, system trust store.
type Policy struct {
	// AllowInsecureHTTP permits http:// endpoints. For local simulators only.
	AllowInsecureHTTP bool
	// AllowPrivateDestinations permits loopback / private / link-local
	// destinations. For local simulators only.
	AllowPrivateDestinations bool
	// RootCAs replaces the system trust store. For local simulators only;
	// certificate verification is never disabled.
	RootCAs *x509.CertPool
	// MaxResponseBytes overrides DefaultMaxResponseBytes.
	MaxResponseBytes int64
	// Logger receives one line per call with ids, outcome and the endpoint host
	// only. Nil disables logging.
	Logger *slog.Logger
}

func (p Policy) maxResponse() int64 {
	if p.MaxResponseBytes > 0 {
		return p.MaxResponseBytes
	}
	return DefaultMaxResponseBytes
}

// Provider is the HTTP POST iprotation.Provider for exactly one Binding.
//
// Safety properties:
//   - a single POST per Submit: no retry loop, keep-alives disabled so a stale
//     pooled connection is never replayed, a non-rewindable body and no
//     Idempotency-Key header (net/http treats those as replayable);
//   - redirects are never followed, proxies are never used;
//   - the dialed address must be public unless the policy says otherwise;
//   - TLS verification is always on (TLS 1.2+);
//   - the request is bounded by the config timeout and the response read by
//     MaxResponseBytes;
//   - results never contain provider text, URLs or credentials.
type Provider struct {
	binding Binding
	policy  Policy
	client  *http.Client
	log     *slog.Logger
}

var _ iprotation.Provider = (*Provider)(nil)

// NewProvider builds the Provider for a Binding.
func NewProvider(b Binding, policy Policy) (*Provider, error) {
	if b.serverID == "" || !b.endpoint.IsSet() {
		return nil, ErrServerIDRequired
	}
	timeout := time.Duration(b.timeoutSeconds) * time.Second
	dialer := &net.Dialer{Timeout: timeout, Control: guardControl(policy.AllowPrivateDestinations)}
	hsTimeout := tlsHandshakeTimeout
	if timeout < hsTimeout {
		hsTimeout = timeout
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: policy.RootCAs},
		TLSHandshakeTimeout:    hsTimeout,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxIdleConns:           -1,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &Provider{binding: b, policy: policy, client: client, log: policy.Logger}, nil
}

// Binding returns the Provider's binding (secrets stay redacted).
func (p *Provider) Binding() Binding { return p.binding }

// String prints only the Server and endpoint host.
func (p *Provider) String() string { return "httppost.Provider{" + p.binding.String() + "}" }

// Format makes every fmt verb (including %+v and %#v) print String(), so the
// resolved credential and endpoint inside the binding are never reflected.
func (p *Provider) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, p.String()) }

// LogValue implements slog.LogValuer.
func (p *Provider) LogValue() slog.Value { return p.binding.LogValue() }

type submitBody struct {
	OperationID    string `json:"operation_id"`
	ServerID       string `json:"server_id"`
	IdempotencyKey string `json:"idempotency_key"`
	PreviousIP     string `json:"previous_ip"`
}

// Submit sends the single rotation POST and classifies the answer. A transport
// failure after the connection was established is OutcomeUnknown, never a
// failure that invites a resend.
func (p *Provider) Submit(ctx context.Context, req iprotation.SubmitRequest) (iprotation.Result, error) {
	if req.ServerID != p.binding.serverID {
		return iprotation.Result{}, ErrServerMismatch
	}
	if req.OperationID == "" || req.IdempotencyKey == "" || !req.PreviousIP.IsValid() {
		return iprotation.Result{}, iprotation.ErrInvalidResult
	}
	body, err := json.Marshal(submitBody{
		OperationID:    req.OperationID,
		ServerID:       req.ServerID,
		IdempotencyKey: req.IdempotencyKey,
		PreviousIP:     req.PreviousIP.String(),
	})
	if err != nil {
		return iprotation.Result{}, err
	}

	timeout := time.Duration(p.binding.timeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.binding.endpoint.Reveal(), bytes.NewReader(body))
	if err != nil {
		return iprotation.Result{}, ErrEndpointNotPermitted
	}
	// Not rewindable => net/http can never transparently resend this POST.
	httpReq.GetBody = nil
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", userAgent)
	httpReq.Header.Set("X-NeoLine-Operation-Id", req.OperationID)
	if cred := p.binding.credential.Reveal(); cred != "" {
		httpReq.Header.Set("Authorization", "Bearer "+cred)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return p.finish(req, p.transportFailure(err, connected.Load())), nil
	}
	defer resp.Body.Close()
	return p.finish(req, p.classifyResponse(resp, req)), nil
}

// Query never contacts the provider: this provider kind has no read-only
// endpoint, and the only HTTP call it can make is the side-effecting POST,
// which must not be repeated to "check". The outcome stays unknown until the
// caller verifies the address independently.
func (p *Provider) Query(_ context.Context, req iprotation.QueryRequest) (iprotation.Result, error) {
	if req.ServerID != p.binding.serverID {
		return iprotation.Result{}, ErrServerMismatch
	}
	return p.summarize(iprotation.Result{
		Outcome:   iprotation.OutcomeUnknown,
		ErrorCode: iprotation.ErrCodeResultUnverifiable,
		Summary:   "provider has no read-only query; verify the public address independently",
	}), nil
}

func (p *Provider) transportFailure(err error, connected bool) iprotation.Result {
	timedOut := errors.Is(err, context.DeadlineExceeded)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		timedOut = true
	}
	if !connected {
		// No connection was ever established, so nothing was delivered and
		// the address is definitely unchanged.
		res := iprotation.Result{Outcome: iprotation.OutcomeUnchanged, ErrorCode: iprotation.ErrCodeProviderUnreachable}
		switch {
		case errors.Is(err, ErrDestinationBlocked):
			res.Summary = "provider destination is not a permitted address; request not sent"
		case isTLSError(err):
			res.Summary = "TLS handshake or certificate verification failed; request not sent"
		case timedOut:
			res.ErrorCode = iprotation.ErrCodeProviderTimeout
			res.Summary = "timed out connecting to provider; request not sent"
		default:
			res.Summary = "could not connect to provider; request not sent"
		}
		return res
	}
	// Connected: the POST may have been processed. Never claim otherwise.
	res := iprotation.Result{Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeProviderUnreachable}
	if timedOut {
		res.ErrorCode = iprotation.ErrCodeProviderTimeout
		res.Summary = "timed out waiting for provider response; result unknown"
	} else {
		res.Summary = "connection to provider was lost after the request was sent; result unknown"
	}
	return res
}

func isTLSError(err error) bool {
	var (
		certErr   *tls.CertificateVerificationError
		unknownCA x509.UnknownAuthorityError
		hostErr   x509.HostnameError
		invalid   x509.CertificateInvalidError
		recHdr    tls.RecordHeaderError
		alert     tls.AlertError
	)
	return errors.As(err, &certErr) || errors.As(err, &unknownCA) || errors.As(err, &hostErr) ||
		errors.As(err, &invalid) || errors.As(err, &recHdr) || errors.As(err, &alert)
}

func (p *Provider) classifyResponse(resp *http.Response, req iprotation.SubmitRequest) iprotation.Result {
	status := uint32(resp.StatusCode)
	res := iprotation.Result{HTTPStatus: status}
	_, success := p.binding.successCodes[status]
	switch {
	case success:
		return p.classifySuccess(resp, req, res)
	case status >= 300 && status < 400:
		res.Outcome = iprotation.OutcomeUnchanged
		res.ErrorCode = iprotation.ErrCodeProviderRejected
		res.Summary = fmt.Sprintf("provider responded with HTTP %d; redirects are not followed", status)
	case status >= 400 && status < 500:
		res.Outcome = iprotation.OutcomeUnchanged
		res.ErrorCode = iprotation.ErrCodeProviderRejected
		res.Summary = fmt.Sprintf("provider rejected the request with HTTP %d", status)
	case status >= 500 && status < 600:
		res.Outcome = iprotation.OutcomeUnknown
		res.ErrorCode = iprotation.ErrCodeResultUnverifiable
		res.Summary = fmt.Sprintf("provider failed with HTTP %d; result unknown", status)
	case status >= 200 && status < 300:
		res.Outcome = iprotation.OutcomeUnknown
		res.ErrorCode = iprotation.ErrCodeResultUnverifiable
		res.Summary = fmt.Sprintf("provider responded with HTTP %d, which is not a configured success code; result unknown", status)
	default:
		res.Outcome = iprotation.OutcomeUnknown
		res.ErrorCode = iprotation.ErrCodeInvalidProviderResponse
		res.Summary = "provider returned an unexpected HTTP status; result unknown"
	}
	return res
}

func (p *Provider) classifySuccess(resp *http.Response, req iprotation.SubmitRequest, res iprotation.Result) iprotation.Result {
	res.Outcome = iprotation.OutcomeUnknown
	max := p.policy.maxResponse()
	if resp.ContentLength > max {
		res.ErrorCode = iprotation.ErrCodeInvalidProviderResponse
		res.Summary = "provider response exceeds the size limit; result unknown"
		return res
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		res.ErrorCode = iprotation.ErrCodeProviderUnreachable
		if errors.Is(err, context.DeadlineExceeded) {
			res.ErrorCode = iprotation.ErrCodeProviderTimeout
		}
		res.Summary = "provider response could not be read completely; result unknown"
		return res
	}
	if int64(len(data)) > max {
		res.ErrorCode = iprotation.ErrCodeInvalidProviderResponse
		res.Summary = "provider response exceeds the size limit; result unknown"
		return res
	}
	if p.binding.responseIPField == "" {
		// HTTP success is acceptance, not proof the address changed.
		res.ErrorCode = iprotation.ErrCodeResultUnverifiable
		res.Summary = "provider accepted the request but did not report the new address; verify independently"
		return res
	}
	newIP, ok := extractIPv4(data, p.binding.responseIPField)
	if !ok {
		res.ErrorCode = iprotation.ErrCodeInvalidProviderResponse
		res.Summary = "provider response did not contain a valid public IPv4 address; result unknown"
		return res
	}
	if newIP == req.PreviousIP {
		res.Outcome = iprotation.OutcomeUnchanged
		res.ErrorCode = iprotation.ErrCodeIPNotChanged
		res.Summary = "provider reported the same public IPv4 address"
		return res
	}
	res.Outcome = iprotation.OutcomeChanged
	res.NewIP = newIP
	res.Summary = "provider reported a new public IPv4 address"
	return res
}

// finish validates and scrubs a result, then logs it.
func (p *Provider) finish(req iprotation.SubmitRequest, res iprotation.Result) iprotation.Result {
	res = p.summarize(res)
	if p.log != nil {
		p.log.Info("ip rotation provider call",
			slog.String("server_id", p.binding.serverID),
			slog.String("operation_id", req.OperationID),
			slog.String("endpoint_host", p.binding.host),
			slog.String("outcome", string(res.Outcome)),
			slog.String("error_code", string(res.ErrorCode)),
			slog.Uint64("http_status", uint64(res.HTTPStatus)),
		)
	}
	return res
}

// summarize applies the shared redaction to the summary as a last line of
// defence; summaries are already fixed strings.
func (p *Provider) summarize(res iprotation.Result) iprotation.Result {
	res.Summary = iprotation.RedactSummary(res.Summary, p.binding.secrets()...)
	return res
}

// extractIPv4 reads field from a JSON object body. The field is looked up as a
// literal top-level key first, then as a dotted path into nested objects. Only
// a string holding a canonical public IPv4 literal is accepted.
func extractIPv4(data []byte, field string) (addr netip.Addr, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return netip.Addr{}, false
	}
	var cur any = doc
	if v, found := doc[field]; found {
		cur = v
	} else {
		for _, part := range strings.Split(field, ".") {
			m, isMap := cur.(map[string]any)
			if !isMap {
				return netip.Addr{}, false
			}
			next, found := m[part]
			if !found {
				return netip.Addr{}, false
			}
			cur = next
		}
	}
	s, isStr := cur.(string)
	if !isStr {
		return netip.Addr{}, false
	}
	a, err := iprotation.ParsePublicIPv4(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return a, true
}
