package httppost

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
)

// All endpoints below are local httptest simulators and all addresses are from
// the documentation ranges; no real provider is ever contacted.

const (
	testCredential = "cred-s3cr3t-value-for-tests"
	testTokenPath  = "tok_path_secret_abc123"
)

var prevIP = netip.MustParseAddr("192.0.2.10")

type sim struct {
	*httptest.Server
	hits     atomic.Int32
	mu       sync.Mutex
	lastReq  *http.Request
	lastBody []byte
}

func newSim(t *testing.T, h http.HandlerFunc) *sim {
	t.Helper()
	s := &sim{}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.lastReq, s.lastBody = r, b
		s.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *sim) policy() Policy {
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	return Policy{AllowPrivateDestinations: true, RootCAs: pool}
}

// plainEndpoint is what a stored config holds: a location with no authorization.
func (s *sim) plainEndpoint() string { return s.URL + "/rotate" }

// endpoint carries a token in path and query. Only BindingConfig-level tests use
// it, to prove the Provider scrubs such a value even if one ever reached it.
func (s *sim) endpoint() string { return s.URL + "/" + testTokenPath + "?key=querysecret99" }

func bindingFor(t *testing.T, serverID string, s *sim, mutate func(*BindingConfig)) (Binding, Policy) {
	t.Helper()
	cfg := BindingConfig{
		ServerID:        serverID,
		EndpointURL:     NewSecret(s.endpoint()),
		Credential:      NewSecret(testCredential),
		TimeoutSeconds:  2,
		ResponseIPField: "ip",
		Revision:        3,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	pol := s.policy()
	b, err := NewBinding(cfg, pol)
	if err != nil {
		t.Fatalf("NewBinding: %v", err)
	}
	return b, pol
}

func submit(t *testing.T, p *Provider, serverID string) iprotation.Result {
	t.Helper()
	res, err := p.Submit(context.Background(), iprotation.SubmitRequest{
		OperationID: "op-1", ServerID: serverID, IdempotencyKey: "idem-key-0001", PreviousIP: prevIP,
	})
	if err != nil {
		t.Fatalf("Submit error: %v", err)
	}
	if err := iprotation.ValidateResult(res, prevIP); err != nil {
		t.Fatalf("result invalid: %v (%+v)", err, res)
	}
	return res
}

func newProvider(t *testing.T, serverID string, s *sim, mutate func(*BindingConfig)) *Provider {
	t.Helper()
	b, pol := bindingFor(t, serverID, s, mutate)
	p, err := NewProvider(b, pol)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func assertSafe(t *testing.T, res iprotation.Result, extra ...string) {
	t.Helper()
	for _, bad := range append([]string{testCredential, testTokenPath, "querysecret99", "https://", "http://", "127.0.0.1"}, extra...) {
		if strings.Contains(res.Summary, bad) {
			t.Fatalf("summary leaks %q: %q", bad, res.Summary)
		}
	}
}

func TestSubmitChangedSendsSingleBoundPost(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ip":"198.51.100.20"}`)
	})
	p := newProvider(t, "tw1", s, nil)
	res := submit(t, p, "tw1")
	if res.Outcome != iprotation.OutcomeChanged || res.NewIP.String() != "198.51.100.20" || res.HTTPStatus != 200 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := s.hits.Load(); got != 1 {
		t.Fatalf("provider hit %d times, want 1", got)
	}
	r := s.lastReq
	if r.Method != http.MethodPost || r.URL.Path != "/"+testTokenPath || r.URL.RawQuery != "key=querysecret99" {
		t.Fatalf("bad request line: %s %s", r.Method, r.URL)
	}
	if r.Header.Get("Authorization") != "Bearer "+testCredential {
		t.Fatalf("credential header missing")
	}
	if r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("content-type = %q", r.Header.Get("Content-Type"))
	}
	for _, h := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		if r.Header.Get(h) != "" {
			t.Fatalf("%s header must not be set: net/http would treat the POST as replayable", h)
		}
	}
	var body map[string]string
	if err := json.Unmarshal(s.lastBody, &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"operation_id": "op-1", "server_id": "tw1", "idempotency_key": "idem-key-0001", "previous_ip": "192.0.2.10"}
	if fmt.Sprint(body) != fmt.Sprint(want) {
		t.Fatalf("body = %v, want %v", body, want)
	}
}

func TestSubmitNestedResponseField(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":{"ip":"198.51.100.21"}}`)
	})
	p := newProvider(t, "tw1", s, func(c *BindingConfig) { c.ResponseIPField = "data.ip" })
	if res := submit(t, p, "tw1"); res.Outcome != iprotation.OutcomeChanged || res.NewIP.String() != "198.51.100.21" {
		t.Fatalf("unexpected: %+v", res)
	}
}

func TestSubmitAcceptedWithoutReportedIPIsUnknown(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"status":"ok"}`) })
	p := newProvider(t, "tw1", s, func(c *BindingConfig) { c.ResponseIPField = "" })
	res := submit(t, p, "tw1")
	if res.Outcome != iprotation.OutcomeUnknown || res.ErrorCode != iprotation.ErrCodeResultUnverifiable || res.HTTPStatus != 200 {
		t.Fatalf("a 200 without a reported address must not be a success: %+v", res)
	}
}

func TestSubmitSameIPIsUnchanged(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"192.0.2.10"}`) })
	res := submit(t, newProvider(t, "tw1", s, nil), "tw1")
	if res.Outcome != iprotation.OutcomeUnchanged || res.ErrorCode != iprotation.ErrCodeIPNotChanged {
		t.Fatalf("unexpected: %+v", res)
	}
}

func TestSubmitBadResponseBodies(t *testing.T) {
	for name, body := range map[string]string{
		"not json":     `<html>ok</html>`,
		"missing":      `{"other":"1.2.3.4"}`,
		"wrong type":   `{"ip":12}`,
		"private ip":   `{"ip":"10.0.0.1"}`,
		"ipv6":         `{"ip":"2001:db8::1"}`,
		"padded octet": `{"ip":"198.051.100.1"}`,
		"array":        `[{"ip":"198.51.100.1"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
			res := submit(t, newProvider(t, "tw1", s, nil), "tw1")
			if res.Outcome != iprotation.OutcomeUnknown || res.ErrorCode != iprotation.ErrCodeInvalidProviderResponse {
				t.Fatalf("unexpected: %+v", res)
			}
			assertSafe(t, res)
		})
	}
}

func TestSubmitRejectionIsUnchangedAndRedacted(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				// A hostile or careless provider echoing secrets back.
				_, _ = io.WriteString(w, "denied for "+r.URL.String()+" auth="+r.Header.Get("Authorization")+" Bearer "+testCredential)
			})
			res := submit(t, newProvider(t, "tw1", s, nil), "tw1")
			if res.Outcome != iprotation.OutcomeUnchanged || res.ErrorCode != iprotation.ErrCodeProviderRejected || res.HTTPStatus != uint32(status) {
				t.Fatalf("unexpected: %+v", res)
			}
			assertSafe(t, res, "denied", "auth=")
			if s.hits.Load() != 1 {
				t.Fatalf("hits = %d", s.hits.Load())
			}
		})
	}
}

func TestSubmitServerErrorIsUnknown(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	res := submit(t, newProvider(t, "tw1", s, nil), "tw1")
	if res.Outcome != iprotation.OutcomeUnknown || res.HTTPStatus != 502 {
		t.Fatalf("unexpected: %+v", res)
	}
	if s.hits.Load() != 1 {
		t.Fatalf("5xx must not be retried, hits = %d", s.hits.Load())
	}
}

func TestSubmitUnconfiguredSuccessCodeIsUnknown(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) })
	res := submit(t, newProvider(t, "tw1", s, nil), "tw1") // default success codes: [200]
	if res.Outcome != iprotation.OutcomeUnknown || res.HTTPStatus != 202 {
		t.Fatalf("unexpected: %+v", res)
	}
	s2 := newSim(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) })
	p := newProvider(t, "tw1", s2, func(c *BindingConfig) { c.SuccessStatusCodes = []uint32{200, 202}; c.ResponseIPField = "" })
	if res := submit(t, p, "tw1"); res.ErrorCode != iprotation.ErrCodeResultUnverifiable {
		t.Fatalf("unexpected: %+v", res)
	}
}

func TestSubmitTimeoutIsUnknownAndNotRetried(t *testing.T) {
	release := make(chan struct{})
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	p := newProvider(t, "tw1", s, func(c *BindingConfig) { c.TimeoutSeconds = 1 })
	start := time.Now()
	res := submit(t, p, "tw1")
	if res.Outcome != iprotation.OutcomeUnknown || res.ErrorCode != iprotation.ErrCodeProviderTimeout {
		t.Fatalf("unexpected: %+v", res)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("timeout not enforced, took %s", d)
	}
	assertSafe(t, res)
	time.Sleep(100 * time.Millisecond)
	if s.hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", s.hits.Load())
	}
}

func TestSubmitDisconnectIsUnknownAndNotRetried(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close() // request fully read, no response sent
		}
	})
	res := submit(t, newProvider(t, "tw1", s, nil), "tw1")
	if res.Outcome != iprotation.OutcomeUnknown || res.ErrorCode != iprotation.ErrCodeProviderUnreachable {
		t.Fatalf("unexpected: %+v", res)
	}
	assertSafe(t, res)
	time.Sleep(100 * time.Millisecond)
	if s.hits.Load() != 1 {
		t.Fatalf("a lost connection must not trigger a resend, hits = %d", s.hits.Load())
	}
}

func TestSubmitDisconnectMidBodyIsUnknown(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"ip":`)
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	})
	res := submit(t, newProvider(t, "tw1", s, nil), "tw1")
	if res.Outcome != iprotation.OutcomeUnknown {
		t.Fatalf("unexpected: %+v", res)
	}
}

func TestSubmitDoesNotFollowRedirects(t *testing.T) {
	target := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.30"}`) })
	for _, code := range []int{301, 302, 307, 308} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/elsewhere", code)
			})
			res := submit(t, newProvider(t, "tw1", s, nil), "tw1")
			if res.Outcome != iprotation.OutcomeUnchanged || res.ErrorCode != iprotation.ErrCodeProviderRejected || res.HTTPStatus != uint32(code) {
				t.Fatalf("unexpected: %+v", res)
			}
			assertSafe(t, res, target.URL)
			if target.hits.Load() != 0 {
				t.Fatalf("redirect target was contacted")
			}
		})
	}
}

func TestSubmitResponseSizeLimit(t *testing.T) {
	big := `{"ip":"198.51.100.40","pad":"` + strings.Repeat("a", 4096) + `"}`
	for name, chunked := range map[string]bool{"content-length": false, "chunked": true} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, func(w http.ResponseWriter, r *http.Request) {
				if chunked {
					w.(http.Flusher).Flush()
				} else {
					w.Header().Set("Content-Length", fmt.Sprint(len(big)))
				}
				_, _ = io.WriteString(w, big)
			})
			b, pol := bindingFor(t, "tw1", s, nil)
			pol.MaxResponseBytes = 1024
			p, _ := NewProvider(b, pol)
			res := submit(t, p, "tw1")
			if res.Outcome != iprotation.OutcomeUnknown || res.ErrorCode != iprotation.ErrCodeInvalidProviderResponse {
				t.Fatalf("oversized body must not be trusted: %+v", res)
			}
		})
	}
}

func TestSubmitTLSVerificationFailureSendsNothing(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.50"}`) })
	b, pol := bindingFor(t, "tw1", s, nil)
	pol.RootCAs = x509.NewCertPool() // does not trust the simulator
	p, _ := NewProvider(b, pol)
	res := submit(t, p, "tw1")
	if res.Outcome != iprotation.OutcomeUnchanged || res.ErrorCode != iprotation.ErrCodeProviderUnreachable {
		t.Fatalf("unexpected: %+v", res)
	}
	if !strings.Contains(res.Summary, "TLS") {
		t.Fatalf("summary should name the TLS failure: %q", res.Summary)
	}
	assertSafe(t, res)
	if s.hits.Load() != 0 {
		t.Fatal("request must not be sent when TLS verification fails")
	}
}

func TestSubmitConnectionRefusedSendsNothing(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {})
	b, pol := bindingFor(t, "tw1", s, nil)
	s.Close()
	p, _ := NewProvider(b, pol)
	res := submit(t, p, "tw1")
	if res.Outcome != iprotation.OutcomeUnchanged || res.ErrorCode != iprotation.ErrCodeProviderUnreachable {
		t.Fatalf("unexpected: %+v", res)
	}
	assertSafe(t, res)
}

func TestDefaultPolicyBlocksInternalDestinations(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.60"}`) })
	// Literal internal IP is rejected when the binding is built.
	if _, err := NewBinding(BindingConfig{ServerID: "tw1", EndpointURL: NewSecret(s.URL)}, Policy{}); err != ErrEndpointNotPermitted {
		t.Fatalf("literal loopback endpoint: err = %v", err)
	}
	// A hostname that resolves to loopback passes validation but is refused at
	// dial time, before any byte is sent.
	port := s.URL[strings.LastIndex(s.URL, ":")+1:]
	pol := s.policy()
	pol.AllowPrivateDestinations = false
	b, err := NewBinding(BindingConfig{ServerID: "tw1", EndpointURL: NewSecret("https://localhost:" + port), TimeoutSeconds: 2}, pol)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := NewProvider(b, pol)
	res := submit(t, p, "tw1")
	if res.Outcome != iprotation.OutcomeUnchanged || !strings.Contains(res.Summary, "not a permitted address") {
		t.Fatalf("unexpected: %+v", res)
	}
	if s.hits.Load() != 0 {
		t.Fatal("internal destination was contacted")
	}
}

func TestDefaultPolicyRequiresHTTPS(t *testing.T) {
	if _, err := NewBinding(BindingConfig{ServerID: "tw1", EndpointURL: NewSecret("http://provider.example.test/rotate")}, Policy{}); err != ErrInsecureEndpoint {
		t.Fatalf("err = %v", err)
	}
	if _, err := NewBinding(BindingConfig{ServerID: "tw1", EndpointURL: NewSecret("https://provider.example.test/rotate")}, Policy{}); err != nil {
		t.Fatalf("https endpoint rejected: %v", err)
	}
}

func TestBindingValidation(t *testing.T) {
	ok := BindingConfig{ServerID: "tw1", EndpointURL: NewSecret("https://provider.example.test/rotate")}
	cases := map[string]func(*BindingConfig){
		"no server":        func(c *BindingConfig) { c.ServerID = "" },
		"userinfo":         func(c *BindingConfig) { c.EndpointURL = NewSecret("https://u:p@provider.example.test/") },
		"ftp":              func(c *BindingConfig) { c.EndpointURL = NewSecret("ftp://provider.example.test/") },
		"header injection": func(c *BindingConfig) { c.Credential = NewSecret("abc\r\nX-Evil: 1") },
		"space credential": func(c *BindingConfig) { c.Credential = NewSecret("a b") },
		"timeout":          func(c *BindingConfig) { c.TimeoutSeconds = 600 },
		"status code":      func(c *BindingConfig) { c.SuccessStatusCodes = []uint32{500} },
		"response field":   func(c *BindingConfig) { c.ResponseIPField = "a b" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := ok
			mutate(&c)
			if _, err := NewBinding(c, Policy{}); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestDestinationAllowed(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0",
		"224.0.0.1", "255.255.255.255", "198.18.0.1", "::1", "fe80::1", "fc00::1", "::", "::ffff:127.0.0.1",
		"::ffff:10.0.0.1", "64:ff9b::7f00:1", "2002:7f00:1::1", "ff02::1",
	}
	for _, s := range blocked {
		if destinationAllowed(netip.MustParseAddr(s)) {
			t.Errorf("%s must be blocked", s)
		}
	}
	for _, s := range []string{"198.51.100.7", "203.0.113.9", "8.8.8.8", "2606:4700::1111"} {
		if !destinationAllowed(netip.MustParseAddr(s)) {
			t.Errorf("%s must be allowed", s)
		}
	}
}

func TestServersAreIsolated(t *testing.T) {
	tw := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.71"}`) })
	vn := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"203.0.113.72"}`) })
	pTW := newProvider(t, "tw1", tw, func(c *BindingConfig) { c.Credential = NewSecret("tw-credential-aaaa") })
	pVN := newProvider(t, "vn1", vn, func(c *BindingConfig) { c.Credential = NewSecret("vn-credential-bbbb") })

	if res := submit(t, pTW, "tw1"); res.NewIP.String() != "198.51.100.71" {
		t.Fatalf("tw1: %+v", res)
	}
	if res := submit(t, pVN, "vn1"); res.NewIP.String() != "203.0.113.72" {
		t.Fatalf("vn1: %+v", res)
	}
	if tw.lastReq.Header.Get("Authorization") != "Bearer tw-credential-aaaa" || vn.lastReq.Header.Get("Authorization") != "Bearer vn-credential-bbbb" {
		t.Fatal("credentials crossed between servers")
	}
	// A provider refuses a request for another Server: nothing is sent.
	before := vn.hits.Load()
	if _, err := pTW.Submit(context.Background(), iprotation.SubmitRequest{OperationID: "op", ServerID: "vn1", IdempotencyKey: "idem-key-0002", PreviousIP: prevIP}); err != ErrServerMismatch {
		t.Fatalf("err = %v", err)
	}
	if _, err := pTW.Query(context.Background(), iprotation.QueryRequest{OperationID: "op", ServerID: "vn1", PreviousIP: prevIP}); err != ErrServerMismatch {
		t.Fatalf("query err = %v", err)
	}
	if vn.hits.Load() != before || tw.hits.Load() != 1 {
		t.Fatal("cross-server request reached a provider")
	}
}

func TestQueryNeverContactsProvider(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {})
	p := newProvider(t, "tw1", s, nil)
	res, err := p.Query(context.Background(), iprotation.QueryRequest{OperationID: "op-1", ServerID: "tw1", PreviousIP: prevIP})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != iprotation.OutcomeUnknown || res.ErrorCode != iprotation.ErrCodeResultUnverifiable {
		t.Fatalf("unexpected: %+v", res)
	}
	if err := iprotation.ValidateResult(res, prevIP); err != nil {
		t.Fatal(err)
	}
	if s.hits.Load() != 0 {
		t.Fatal("Query must not call the side-effecting endpoint")
	}
}

func TestSubmitRejectsInvalidRequest(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {})
	p := newProvider(t, "tw1", s, nil)
	for _, req := range []iprotation.SubmitRequest{
		{ServerID: "tw1", IdempotencyKey: "idem-key-0001", PreviousIP: prevIP},
		{OperationID: "op", ServerID: "tw1", PreviousIP: prevIP},
		{OperationID: "op", ServerID: "tw1", IdempotencyKey: "idem-key-0001"},
	} {
		if _, err := p.Submit(context.Background(), req); err == nil {
			t.Fatalf("expected error for %+v", req)
		}
	}
	if s.hits.Load() != 0 {
		t.Fatal("invalid request reached provider")
	}
}

func TestSecretsNeverFormatted(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.80"}`) })
	var logs bytes.Buffer
	b, pol := bindingFor(t, "tw1", s, nil)
	pol.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p, _ := NewProvider(b, pol)
	res := submit(t, p, "tw1")

	jsonRes, _ := json.Marshal(res)
	jsonBinding, _ := json.Marshal(b)
	jsonSecret, _ := json.Marshal(NewSecret(testCredential))
	var out strings.Builder
	for _, v := range []any{b, &b, p.Binding(), NewSecret(testCredential), BindingConfig{EndpointURL: NewSecret(s.endpoint()), Credential: NewSecret(testCredential)}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			fmt.Fprintf(&out, verb+"\n", v)
		}
	}
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "binding", b, "secret", NewSecret(testCredential), "cfg", BindingConfig{Credential: NewSecret(testCredential)})

	all := out.String() + logs.String() + string(jsonRes) + string(jsonBinding) + string(jsonSecret)
	for _, bad := range []string{testCredential, testTokenPath, "querysecret99", "https://127.0.0.1"} {
		if strings.Contains(all, bad) {
			t.Fatalf("secret %q leaked:\n%s", bad, all)
		}
	}
	if !strings.Contains(logs.String(), `"server_id":"tw1"`) || !strings.Contains(logs.String(), "endpoint_host") {
		t.Fatalf("expected a call log line with ids and host only: %s", logs.String())
	}
	if !strings.Contains(out.String(), "tw1") {
		t.Fatal("binding should still identify the server")
	}
}

func TestExtractIPv4Paths(t *testing.T) {
	if _, ok := extractIPv4([]byte(`{"a.b":"198.51.100.1"}`), "a.b"); !ok {
		t.Fatal("literal dotted key should match")
	}
	if _, ok := extractIPv4([]byte(`{"a":{"b":"198.51.100.1"}}`), "a.b"); !ok {
		t.Fatal("nested path should match")
	}
	if _, ok := extractIPv4([]byte(`{"a":{"b":"198.51.100.1"}}`), "a.c"); ok {
		t.Fatal("missing nested key matched")
	}
}
