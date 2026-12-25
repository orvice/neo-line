package iprotation

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestTransitions(t *testing.T) {
	all := []Status{StatusAccepted, StatusChanged, StatusUnchanged, StatusOutcomeUnknown, StatusRecoveryFailed}
	allowed := map[[2]Status]bool{
		{StatusAccepted, StatusChanged}:              true,
		{StatusAccepted, StatusUnchanged}:            true,
		{StatusAccepted, StatusOutcomeUnknown}:       true,
		{StatusOutcomeUnknown, StatusChanged}:        true,
		{StatusOutcomeUnknown, StatusUnchanged}:      true,
		{StatusOutcomeUnknown, StatusRecoveryFailed}: true,
	}
	for _, from := range all {
		for _, to := range all {
			if got, want := CanTransition(from, to), allowed[[2]Status{from, to}]; got != want {
				t.Errorf("CanTransition(%s,%s)=%v want %v", from, to, got, want)
			}
		}
	}
	if CanTransition("bogus", StatusChanged) {
		t.Error("unknown status must not transition")
	}
}

func TestInFlightAndTerminalPartition(t *testing.T) {
	inFlight := map[Status]bool{StatusAccepted: true, StatusOutcomeUnknown: true}
	for _, s := range []Status{StatusAccepted, StatusChanged, StatusUnchanged, StatusOutcomeUnknown, StatusRecoveryFailed} {
		if s.IsInFlight() != inFlight[s] {
			t.Errorf("%s IsInFlight=%v", s, s.IsInFlight())
		}
		if s.IsTerminal() == s.IsInFlight() {
			t.Errorf("%s must be exactly one of in-flight/terminal", s)
		}
		if s.IsTerminal() && len(transitions[s]) != 0 {
			t.Errorf("terminal %s has outgoing transitions", s)
		}
	}
	if Status("bogus").IsTerminal() || Status("bogus").Valid() {
		t.Error("unknown status must be neither terminal nor valid")
	}
}

func TestParsePublicIPv4(t *testing.T) {
	good := map[string]string{
		"203.0.113.10":  "203.0.113.10",
		"198.51.100.7":  "198.51.100.7",
		"192.0.2.1":     "192.0.2.1",
		"8.8.8.8":       "8.8.8.8",
		"100.63.255.1":  "100.63.255.1",
		"172.32.0.1":    "172.32.0.1",
		"223.255.255.1": "223.255.255.1",
	}
	for in, want := range good {
		got, err := CanonicalIPv4(in)
		if err != nil || got != want {
			t.Errorf("CanonicalIPv4(%q)=%q,%v want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", " 203.0.113.10", "203.0.113.10 ", "203.0.113.010", "203.0.113", "203.0.113.256",
		"::1", "2001:db8::1", "::ffff:203.0.113.10", "203.0.113.10/24", "203.0.113.10:80",
		"fe80::1%eth0", "example.com",
		"0.0.0.0", "10.1.2.3", "100.64.0.1", "100.127.255.255", "127.0.0.1", "169.254.1.1",
		"172.16.0.1", "172.31.255.255", "192.0.0.5", "192.168.1.1", "198.18.0.1", "198.19.255.255",
		"224.0.0.1", "239.255.255.255", "240.0.0.1", "255.255.255.255",
	}
	for _, in := range bad {
		if _, err := ParsePublicIPv4(in); !errors.Is(err, ErrInvalidIPv4) {
			t.Errorf("ParsePublicIPv4(%q) err=%v, want ErrInvalidIPv4", in, err)
		}
	}
}

func TestIdempotencyKey(t *testing.T) {
	for _, k := range []string{"abcdefgh", "A1_b2-c3d4", strings.Repeat("a", 128)} {
		if err := ValidateIdempotencyKey(k); err != nil {
			t.Errorf("%q: %v", k, err)
		}
	}
	for _, k := range []string{"", "short", strings.Repeat("a", 129), "has space 1234", "emoji-😀-12345", "slash/12345678"} {
		if err := ValidateIdempotencyKey(k); err == nil {
			t.Errorf("%q accepted", k)
		}
	}
}

func TestRequestHash(t *testing.T) {
	base := RequestHash("srv1", "203.0.113.10", "why")
	if base != RequestHash("srv1", "203.0.113.10", "why") {
		t.Error("hash not deterministic")
	}
	for name, h := range map[string]string{
		"server": RequestHash("srv2", "203.0.113.10", "why"),
		"ip":     RequestHash("srv1", "203.0.113.11", "why"),
		"reason": RequestHash("srv1", "203.0.113.10", "other"),
		// Length prefixing: moving a byte between fields must change the hash.
		"shift": RequestHash("srv1203.0.113.10", "", "why"),
	} {
		if h == base {
			t.Errorf("%s change did not change hash", name)
		}
	}
	if len(base) != 64 {
		t.Errorf("hash length %d", len(base))
	}
}

func TestRedact(t *testing.T) {
	const secret = "s3cr3t-credential-value"
	cases := []struct {
		name, in string
		secrets  []string
		absent   []string
	}{
		{"url", "POST https://api.example.test/v1/rotate?token=abc123def456 failed", nil, []string{"https://", "api.example.test", "abc123def456"}},
		{"bearer", "Authorization: Bearer abcdef123456 rejected", nil, []string{"abcdef123456"}},
		{"kv", `api_key=ABCD1234 password: hunter2xyz "secret":"zzzz9999"`, nil, []string{"ABCD1234", "hunter2xyz", "zzzz9999"}},
		{"blob", "key 0123456789abcdef0123456789abcdef0123 leaked", nil, []string{"0123456789abcdef0123456789abcdef0123"}},
		{"explicit", "upstream said " + secret + " is bad", []string{secret}, []string{secret}},
		{"control", "a\r\nb\x00c\t d", nil, []string{"\r", "\n", "\x00", "\t"}},
	}
	for _, c := range cases {
		got := Redact(c.in, c.secrets...)
		for _, a := range c.absent {
			if strings.Contains(got, a) {
				t.Errorf("%s: %q still contains %q", c.name, got, a)
			}
		}
	}
	if got := Redact("  plain   words\n here "); got != "plain words here" {
		t.Errorf("collapse: %q", got)
	}
	if got := Redact("keep 203.0.113.10 as is"); got != "keep 203.0.113.10 as is" {
		t.Errorf("IPs must survive: %q", got)
	}
}

func TestRedactSummaryAndReasonCaps(t *testing.T) {
	long := strings.Repeat("字", 1000)
	if n := len([]rune(RedactSummary(long))); n != MaxSummaryLen {
		t.Errorf("summary runes=%d", n)
	}
	if n := len([]rune(SanitizeReason(long))); n != MaxReasonLen {
		t.Errorf("reason runes=%d", n)
	}
	if got := SanitizeReason("rotate via https://x.test/hook?token=abcdefghij"); strings.Contains(got, "x.test") {
		t.Errorf("reason leaks URL: %q", got)
	}
}

func TestValidateResult(t *testing.T) {
	prev := netip.MustParseAddr("203.0.113.10")
	next := netip.MustParseAddr("203.0.113.11")
	ok := []Result{
		{Outcome: OutcomeChanged, NewIP: next},
		{Outcome: OutcomeUnchanged, ErrorCode: ErrCodeIPNotChanged},
		{Outcome: OutcomeUnknown, ErrorCode: ErrCodeProviderTimeout},
	}
	for _, r := range ok {
		if err := ValidateResult(r, prev); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := []Result{
		{},
		{Outcome: "weird"},
		{Outcome: OutcomeChanged},              // missing IP
		{Outcome: OutcomeChanged, NewIP: prev}, // same IP is "unchanged"
		{Outcome: OutcomeChanged, NewIP: netip.MustParseAddr("10.0.0.1")}, // private
		{Outcome: OutcomeChanged, NewIP: netip.MustParseAddr("2001:db8::1")},
		{Outcome: OutcomeUnchanged, NewIP: next},
		{Outcome: OutcomeUnknown, ErrorCode: "nope"},
	}
	for _, r := range bad {
		if err := ValidateResult(r, prev); !errors.Is(err, ErrInvalidResult) {
			t.Errorf("%+v accepted (err=%v)", r, err)
		}
	}
}

func TestConfigValidation(t *testing.T) {
	host, err := ParseEndpointURL("https://hooks.example.test:8443/rotate?token=abc")
	if err != nil || host != "hooks.example.test:8443" {
		t.Errorf("host=%q err=%v", host, err)
	}
	if h, err := ParseEndpointURL("http://127.0.0.1:9000/x"); err != nil || h != "127.0.0.1:9000" {
		t.Errorf("local simulator url: %q %v", h, err)
	}
	for _, bad := range []string{"", "ftp://x.test/", "https://", "https://user:pw@x.test/", "/relative", "https://x.test/a b", "mailto:a@b.test", "https:x.test"} {
		if _, err := ParseEndpointURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}

	if v, err := NormalizeTimeout(0); err != nil || v != 15 {
		t.Errorf("default timeout %d %v", v, err)
	}
	for _, v := range []uint32{1, 60} {
		if got, err := NormalizeTimeout(v); err != nil || got != v {
			t.Errorf("timeout %d: %d %v", v, got, err)
		}
	}
	if _, err := NormalizeTimeout(61); err == nil {
		t.Error("61 accepted")
	}

	if c, err := NormalizeSuccessStatusCodes(nil); err != nil || len(c) != 1 || c[0] != 200 {
		t.Errorf("default codes %v %v", c, err)
	}
	if c, err := NormalizeSuccessStatusCodes([]uint32{202, 200, 202}); err != nil || len(c) != 2 || c[0] != 200 || c[1] != 202 {
		t.Errorf("codes %v %v", c, err)
	}
	for _, bad := range [][]uint32{{199}, {300}, {500}, {200, 404}} {
		if _, err := NormalizeSuccessStatusCodes(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}

	if ValidateResponseIPField("") != nil || ValidateResponseIPField("data.new_ip") != nil {
		t.Error("valid field rejected")
	}
	if ValidateResponseIPField("a b") == nil || ValidateResponseIPField(strings.Repeat("a", 65)) == nil {
		t.Error("invalid field accepted")
	}
	if ValidateCredentialRef("") != nil || ValidateCredentialRef("tw1-token") != nil {
		t.Error("valid ref rejected")
	}
	if ValidateCredentialRef("a/b") == nil {
		t.Error("invalid ref accepted")
	}
}

// A compile-time check that the Provider contract can be satisfied by a fake.
type fakeProvider struct{}

func (fakeProvider) Submit(context.Context, SubmitRequest) (Result, error) { return Result{}, nil }
func (fakeProvider) Query(context.Context, QueryRequest) (Result, error)   { return Result{}, nil }

var _ Provider = fakeProvider{}

func TestValidateStoredEndpoint(t *testing.T) {
	for _, ok := range []string{"https://x.test/", "https://x.test:8443/api/ip/rotate", "https://x.test/v1/servers/tw1/rotate-public-ip", "http://127.0.0.1:9100/vn"} {
		if host, err := ValidateStoredEndpoint(ok); err != nil || host == "" {
			t.Errorf("%s: host=%q err=%v", ok, host, err)
		}
	}
	for _, bad := range []string{
		"https://x.test/rotate?token=abc", "https://x.test/rotate?", "https://x.test/rotate#frag",
		"https://x.test/rotate;sid=abc", "https://x.test/hook/tok_9f8e7d6c5b4a3e2d1c0b",
		"https://x.test/3f2b1c9e-7a64-4d2b-9c1e-5a8d0b6e4f12", "https://x.test/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	} {
		_, err := ValidateStoredEndpoint(bad)
		if !errors.Is(err, ErrEndpointCarriesSecret) {
			t.Errorf("%s: err=%v", bad, err)
		} else if strings.Contains(err.Error(), "abc") || strings.Contains(err.Error(), "tok_") {
			t.Errorf("error echoes input: %v", err)
		}
	}
	if _, err := ValidateStoredEndpoint("https://u:p@x.test/"); !errors.Is(err, ErrInvalidEndpointURL) {
		t.Errorf("userinfo: %v", err)
	}
}
