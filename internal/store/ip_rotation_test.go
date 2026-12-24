package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func validNewOp() IPRotationOperation {
	return IPRotationOperation{
		ServerID:       "srv_tw1",
		IdempotencyKey: "key-0000001",
		Authorization: IPRotationAuthorization{
			Actor:             "admin@example.test",
			ProviderKind:      string(iprotation.ProviderHTTPPost),
			ConfigRevision:    3,
			EndpointHost:      "sim.example.test:9000",
			ServerHost:        "tw1.example.test",
			ExpectedCurrentIP: "203.0.113.10",
			Reason:            "  planned   rotation ",
		},
	}
}

func TestNormalizeIPRotationConfig(t *testing.T) {
	base := IPRotationConfig{ServerID: "s1", EndpointURL: "https://sim.example.test:9000/rotate", CredentialRef: "tw1-token"}

	got, err := normalizeIPRotationConfig(base, IPRotationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderKind != "http_post" || got.TimeoutSeconds != 15 || len(got.SuccessStatusCodes) != 1 || got.SuccessStatusCodes[0] != 200 {
		t.Errorf("defaults not applied: %+v", got)
	}
	if got.EndpointHost != "sim.example.test:9000" {
		t.Errorf("EndpointHost=%q", got.EndpointHost)
	}

	t.Run("empty endpoint keeps the stored one", func(t *testing.T) {
		got, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", CredentialRef: "tw1-token"}, base)
		if err != nil {
			t.Fatal(err)
		}
		if got.EndpointURL != base.EndpointURL || got.EndpointHost != "sim.example.test:9000" {
			t.Errorf("endpoint not retained: %+v", got)
		}
	})
	t.Run("verify_https_url retained unless ClearVerifyHTTPSURL is set", func(t *testing.T) {
		withVerify := base
		withVerify.VerifyHTTPSURL = "https://tw1.example.test/health"
		withVerify.VerifyHTTPSHost = "tw1.example.test"

		kept, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", CredentialRef: "tw1-token"}, withVerify)
		if err != nil {
			t.Fatal(err)
		}
		if kept.VerifyHTTPSURL != withVerify.VerifyHTTPSURL || kept.VerifyHTTPSHost != "tw1.example.test" {
			t.Fatalf("verify_https_url not retained: %+v", kept)
		}

		cleared, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", CredentialRef: "tw1-token", ClearVerifyHTTPSURL: true}, withVerify)
		if err != nil {
			t.Fatal(err)
		}
		if cleared.VerifyHTTPSURL != "" || cleared.VerifyHTTPSHost != "" || cleared.VerifyHTTPSConfigured() {
			t.Fatalf("verify_https_url not cleared: url=%q host=%q", cleared.VerifyHTTPSURL, cleared.VerifyHTTPSHost)
		}
	})
	t.Run("credential_ref is stored as a name only", func(t *testing.T) {
		got, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", CredentialRef: "vn1-token"}, base)
		if err != nil {
			t.Fatal(err)
		}
		if got.CredentialRef != "vn1-token" || got.InlineCredential != "" {
			t.Errorf("ref: %+v", got)
		}
	})
	t.Run("an update without credential_ref clears it", func(t *testing.T) {
		got, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1"}, base)
		if err != nil {
			t.Fatal(err)
		}
		if got.CredentialRef != "" {
			t.Errorf("credential_ref must be set explicitly on every write, got %q", got.CredentialRef)
		}
	})
	t.Run("inline credentials are rejected", func(t *testing.T) {
		for name, existing := range map[string]IPRotationConfig{"new config": {}, "existing config": base} {
			c := base
			c.CredentialRef = ""
			c.InlineCredential = "inline-secret-value"
			_, err := normalizeIPRotationConfig(c, existing)
			if !errors.Is(err, ErrIPRotationInlineSecret) || !errors.Is(err, ErrIPRotationInvalidRequest) || !errors.Is(err, iprotation.ErrInlineSecretRejected) {
				t.Errorf("%s: err=%v", name, err)
			}
			if err != nil && strings.Contains(err.Error(), "inline-secret-value") {
				t.Errorf("%s: error echoes the secret: %v", name, err)
			}
		}
		// Rejected even when a credential_ref is supplied alongside.
		c := base
		c.InlineCredential = "inline-secret-value"
		if _, err := normalizeIPRotationConfig(c, IPRotationConfig{}); !errors.Is(err, ErrIPRotationInlineSecret) {
			t.Errorf("inline + ref: err=%v", err)
		}
	})
	t.Run("endpoints that carry authorization are rejected without echo", func(t *testing.T) {
		for name, raw := range map[string]string{
			"userinfo":    "https://user:pw-SECRET@x.test/rotate",
			"query token": "https://x.test/rotate?token=SECRETQUERY",
			"empty query": "https://x.test/rotate?",
			"fragment":    "https://x.test/rotate#SECRETFRAG",
			"token path":  "https://x.test/hook/tok_9f8e7d6c5b4a3e2d1c0b",
			"uuid path":   "https://x.test/hooks/3f2b1c9e-7a64-4d2b-9c1e-5a8d0b6e4f12/run",
			"opaque path": "https://x.test/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"matrix":      "https://x.test/rotate;jsessionid=SECRETPARAM",
		} {
			_, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", EndpointURL: raw}, IPRotationConfig{})
			if !errors.Is(err, ErrIPRotationInvalidRequest) {
				t.Errorf("%s: err=%v", name, err)
				continue
			}
			for _, leak := range []string{"SECRET", "tok_9f8e", "3f2b1c9e", "aaaaaaaa"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("%s: error echoes %q: %v", name, leak, err)
				}
			}
		}
	})
	t.Run("plain endpoints are accepted", func(t *testing.T) {
		for _, raw := range []string{"https://x.test/", "https://x.test/v1/servers/tw1/rotate-public-ip", "http://127.0.0.1:9100/vn", "https://x.test:8443/api/ip/rotate"} {
			if _, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", EndpointURL: raw}, IPRotationConfig{}); err != nil {
				t.Errorf("%s: %v", raw, err)
			}
		}
	})
	t.Run("legacy endpoint with a token is dropped, never kept", func(t *testing.T) {
		legacy := IPRotationConfig{ServerID: "s1", EndpointURL: "https://x.test/rotate?token=LEGACY"}
		got, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1"}, legacy)
		if err != nil {
			t.Fatalf("disabling a legacy config must work: %v", err)
		}
		if got.EndpointURL != "" || got.EndpointHost != "" {
			t.Errorf("legacy endpoint retained: %+v", got)
		}
		if _, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", Enabled: true}, legacy); !errors.Is(err, ErrIPRotationEndpointRequired) {
			t.Errorf("enabling with only a legacy endpoint: err=%v", err)
		}
		fixed, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", Enabled: true, EndpointURL: "https://x.test/rotate"}, legacy)
		if err != nil || fixed.EndpointURL != "https://x.test/rotate" {
			t.Errorf("replacing a legacy endpoint: %+v %v", fixed, err)
		}
	})
	t.Run("rejections", func(t *testing.T) {
		for name, c := range map[string]IPRotationConfig{
			"no server":      {EndpointURL: base.EndpointURL},
			"no endpoint":    {ServerID: "s1"},
			"bad endpoint":   {ServerID: "s1", EndpointURL: "ftp://x.test"},
			"bad ref":        {ServerID: "s1", EndpointURL: base.EndpointURL, CredentialRef: "a b"},
			"url as ref":     {ServerID: "s1", EndpointURL: base.EndpointURL, CredentialRef: "https://x.test/?k=v"},
			"bad kind":       {ServerID: "s1", EndpointURL: base.EndpointURL, ProviderKind: "ssh"},
			"timeout":        {ServerID: "s1", EndpointURL: base.EndpointURL, TimeoutSeconds: 61},
			"status codes":   {ServerID: "s1", EndpointURL: base.EndpointURL, SuccessStatusCodes: []uint32{500}},
			"response field": {ServerID: "s1", EndpointURL: base.EndpointURL, ResponseIPField: "a b"},
		} {
			if _, err := normalizeIPRotationConfig(c, IPRotationConfig{}); !errors.Is(err, ErrIPRotationInvalidRequest) {
				t.Errorf("%s: err=%v", name, err)
			}
		}
	})
}

// secretConfig is a fully populated config whose every secret-looking value is
// a recognisable marker, used by the leak tests below.
func secretConfig() IPRotationConfig {
	return IPRotationConfig{
		ServerID: "tw1", Enabled: true, ProviderKind: "http_post",
		EndpointURL: "https://provider.example.test/rotate", EndpointHost: "provider.example.test",
		CredentialRef: "tw1-token", InlineCredential: "INLINE-SECRET-MARKER", Revision: 3,
	}
}

func TestIPRotationConfigIsRedactedEverywhereItIsRendered(t *testing.T) {
	cfg := secretConfig()
	cfg.EndpointURL = "https://x.test/?token=SECRETURL" // as if a legacy value slipped in

	check := func(where, out string) {
		t.Helper()
		for _, leak := range []string{"SECRETURL", "INLINE-SECRET-MARKER", "token=", "https://x.test"} {
			if strings.Contains(out, leak) {
				t.Errorf("%s leaks %q: %s", where, leak, out)
			}
		}
	}
	// JSON (API responses, exports, normal queries).
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	check("json", string(b))
	if strings.Contains(string(b), "endpoint_url") || strings.Contains(string(b), "credential\"") {
		t.Errorf("json exposes secret field names: %s", b)
	}
	// fmt verbs.
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		check(verb, fmt.Sprintf(verb, cfg))
		check(verb+" pointer", fmt.Sprintf(verb, &cfg))
	}
	// slog (text and JSON handlers).
	var buf bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&buf, nil), slog.NewJSONHandler(&buf, nil)} {
		slog.New(h).Info("config", "cfg", cfg)
	}
	check("slog", buf.String())
	if !strings.Contains(buf.String(), "provider.example.test") || !strings.Contains(buf.String(), "tw1-token") {
		t.Errorf("slog should keep the safe fields: %s", buf.String())
	}
	// Audit metadata.
	meta := cfg.AuditMetadata()
	for k, v := range meta {
		check("audit "+k, k+"="+v)
	}
	if meta["credential_ref"] != "tw1-token" || meta["endpoint_host"] != "provider.example.test" {
		t.Errorf("audit metadata: %v", meta)
	}
}

func TestIPRotationConfigBSONHoldsNoInlineSecret(t *testing.T) {
	raw, err := bson.Marshal(secretConfig())
	if err != nil {
		t.Fatal(err)
	}
	var doc bson.M
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"credential", "inline_credential", "InlineCredential", "token", "api_token", "password"} {
		if _, has := doc[k]; has {
			t.Errorf("persisted document has secret field %q", k)
		}
	}
	if strings.Contains(string(raw), "INLINE-SECRET-MARKER") {
		t.Error("inline credential reached the persisted document")
	}
	if doc["credential_ref"] != "tw1-token" || doc["endpoint_url"] != "https://provider.example.test/rotate" {
		t.Errorf("expected reference and plain endpoint only: %v", doc)
	}
}

func TestIPRotationOperationRecordsCarryNoEndpointOrCredential(t *testing.T) {
	op, err := prepareIPRotationOperation(validNewOp(), time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := bson.Marshal(op)
	js, _ := json.Marshal(op)
	for _, out := range []string{string(raw), string(js), fmt.Sprintf("%+v", op)} {
		for _, bad := range []string{"endpoint_url", "credential", "https://", "token="} {
			if strings.Contains(out, bad) {
				t.Errorf("operation record contains %q", bad)
			}
		}
	}
}

func TestPrepareIPRotationOperation(t *testing.T) {
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)

	op, err := prepareIPRotationOperation(validNewOp(), now)
	if err != nil {
		t.Fatal(err)
	}
	if op.Status != "accepted" || op.PreviousIP != "203.0.113.10" || op.Authorization.Trigger != "manual" {
		t.Errorf("unexpected op: %+v", op)
	}
	if !strings.HasPrefix(op.ID, "iprop_") || !op.CreatedAt.Equal(now) || !op.Authorization.AuthorizedAt.Equal(now) {
		t.Errorf("id/time: %+v", op)
	}
	if op.Authorization.Reason != "planned rotation" {
		t.Errorf("reason=%q", op.Authorization.Reason)
	}
	if want := iprotation.RequestHash("srv_tw1", "203.0.113.10", "planned rotation"); op.RequestHash != want {
		t.Errorf("hash mismatch")
	}

	t.Run("terminal-only fields are dropped", func(t *testing.T) {
		in := validNewOp()
		in.Status, in.ResultIP, in.Summary, in.ErrorCode, in.ProviderHTTPStatus = "changed", "203.0.113.99", "x", "y", 200
		fin := now
		in.FinishedAt = &fin
		got, err := prepareIPRotationOperation(in, now)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "accepted" || got.ResultIP != "" || got.Summary != "" || got.ErrorCode != "" || got.ProviderHTTPStatus != 0 || got.FinishedAt != nil {
			t.Errorf("not cleaned: %+v", got)
		}
	})
	t.Run("equivalent requests hash equally", func(t *testing.T) {
		a, b := validNewOp(), validNewOp()
		b.Authorization.Reason = "planned rotation"
		b.Authorization.Actor = "other@example.test" // actor is not a request parameter
		pa, _ := prepareIPRotationOperation(a, now)
		pb, _ := prepareIPRotationOperation(b, now)
		if pa.RequestHash != pb.RequestHash {
			t.Error("hash should ignore actor and whitespace-only differences")
		}
	})
	t.Run("rejections", func(t *testing.T) {
		mut := map[string]func(*IPRotationOperation){
			"no server":     func(o *IPRotationOperation) { o.ServerID = "" },
			"short key":     func(o *IPRotationOperation) { o.IdempotencyKey = "abc" },
			"bad key chars": func(o *IPRotationOperation) { o.IdempotencyKey = "has space here" },
			"no actor":      func(o *IPRotationOperation) { o.Authorization.Actor = "  " },
			"auto trigger":  func(o *IPRotationOperation) { o.Authorization.Trigger = "schedule" },
			"bad provider":  func(o *IPRotationOperation) { o.Authorization.ProviderKind = "grafana" },
			"private ip":    func(o *IPRotationOperation) { o.Authorization.ExpectedCurrentIP = "10.0.0.1" },
			"ipv6":          func(o *IPRotationOperation) { o.Authorization.ExpectedCurrentIP = "2001:db8::1" },
			"no ip":         func(o *IPRotationOperation) { o.Authorization.ExpectedCurrentIP = "" },
		}
		for name, f := range mut {
			in := validNewOp()
			f(&in)
			if _, err := prepareIPRotationOperation(in, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
				t.Errorf("%s: err=%v", name, err)
			}
		}
	})
}

func TestValidateIPRotationCompletion(t *testing.T) {
	op := IPRotationOperation{ID: "iprop_1", ServerID: "s1", Status: "accepted", PreviousIP: "203.0.113.10"}
	unknown := op
	unknown.Status = "outcome_unknown"
	done := op
	done.Status = "changed"

	c, err := validateIPRotationCompletion(op, IPRotationCompletion{To: iprotation.StatusChanged, ResultIP: "203.0.113.11", Summary: "POST https://sim.test/x?token=abcdef failed with secretvalue", Secrets: []string{"secretvalue"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.Summary, "sim.test") || strings.Contains(c.Summary, "secretvalue") || c.Secrets != nil {
		t.Errorf("summary not redacted: %q", c.Summary)
	}
	if c.Now.IsZero() {
		t.Error("Now not defaulted")
	}

	ok := []struct {
		op IPRotationOperation
		c  IPRotationCompletion
	}{
		{op, IPRotationCompletion{To: iprotation.StatusUnchanged, ErrorCode: iprotation.ErrCodeIPNotChanged}},
		{op, IPRotationCompletion{To: iprotation.StatusOutcomeUnknown, ErrorCode: iprotation.ErrCodeProviderTimeout}},
		{unknown, IPRotationCompletion{To: iprotation.StatusChanged, ResultIP: "198.51.100.5"}},
		{unknown, IPRotationCompletion{To: iprotation.StatusRecoveryFailed, ErrorCode: iprotation.ErrCodeRecoveryExhausted}},
	}
	for i, tc := range ok {
		if _, err := validateIPRotationCompletion(tc.op, tc.c); err != nil {
			t.Errorf("ok[%d]: %v", i, err)
		}
	}

	if _, err := validateIPRotationCompletion(done, IPRotationCompletion{To: iprotation.StatusUnchanged}); !errors.Is(err, ErrIPRotationTransition) {
		t.Errorf("terminal op moved: %v", err)
	}
	if _, err := validateIPRotationCompletion(op, IPRotationCompletion{To: iprotation.StatusRecoveryFailed}); !errors.Is(err, ErrIPRotationTransition) {
		t.Errorf("accepted->recovery_failed allowed: %v", err)
	}
	for name, cc := range map[string]IPRotationCompletion{
		"changed without ip":    {To: iprotation.StatusChanged},
		"changed to same ip":    {To: iprotation.StatusChanged, ResultIP: "203.0.113.10"},
		"changed to private ip": {To: iprotation.StatusChanged, ResultIP: "192.168.0.1"},
		"unchanged with ip":     {To: iprotation.StatusUnchanged, ResultIP: "203.0.113.11"},
		"bad error code":        {To: iprotation.StatusUnchanged, ErrorCode: "boom"},
	} {
		if _, err := validateIPRotationCompletion(op, cc); !errors.Is(err, ErrIPRotationInvalidRequest) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
}

func TestIPRotationStateAfter(t *testing.T) {
	now := time.Now()
	op := IPRotationOperation{ID: "iprop_1", PreviousIP: "203.0.113.10"}
	cases := []struct {
		c         IPRotationCompletion
		state     string
		address   any
		hasAddr   bool
		hasObserv bool
	}{
		{IPRotationCompletion{To: iprotation.StatusChanged, ResultIP: "203.0.113.11", Now: now}, "confirmed", "203.0.113.11", true, true},
		{IPRotationCompletion{To: iprotation.StatusUnchanged, Now: now}, "confirmed", "203.0.113.10", true, true},
		{IPRotationCompletion{To: iprotation.StatusOutcomeUnknown, Now: now}, "unverified", nil, false, false},
		{IPRotationCompletion{To: iprotation.StatusRecoveryFailed, Now: now}, "unverified", nil, false, false},
	}
	for _, tc := range cases {
		set := ipRotationStateAfter(op, tc.c)
		if set["state"] != tc.state || set["last_operation_id"] != "iprop_1" {
			t.Errorf("%s: %+v", tc.c.To, set)
		}
		if _, has := set["address"]; has != tc.hasAddr || (has && set["address"] != tc.address) {
			t.Errorf("%s: address %+v", tc.c.To, set)
		}
		if _, has := set["observed_at"]; has != tc.hasObserv {
			t.Errorf("%s: observed_at %+v", tc.c.To, set)
		}
	}
}

// The storage constraints are properties of the index definitions. This test
// pins them; ip_rotation_integration_test.go proves MongoDB enforces them.
func TestIPRotationIndexDefinitions(t *testing.T) {
	byName := func(models []mongo.IndexModel) map[string]struct {
		keys    bson.D
		unique  bool
		partial any
	} {
		out := map[string]struct {
			keys    bson.D
			unique  bool
			partial any
		}{}
		for _, m := range models {
			var io options.IndexOptions
			for _, f := range m.Options.List() {
				if err := f(&io); err != nil {
					t.Fatal(err)
				}
			}
			out[*io.Name] = struct {
				keys    bson.D
				unique  bool
				partial any
			}{m.Keys.(bson.D), io.Unique != nil && *io.Unique, io.PartialFilterExpression}
		}
		return out
	}
	keysOf := func(d bson.D) string {
		var parts []string
		for _, e := range d {
			parts = append(parts, e.Key)
		}
		return strings.Join(parts, ",")
	}

	ops := byName(ipRotationOperationIndexes())
	for name, want := range map[string]string{
		"uniq_id":                     "id",
		"uniq_server_idempotency_key": "server_id,idempotency_key",
		"uniq_inflight_per_slot":      "slot_key",
	} {
		idx, ok := ops[name]
		if !ok || !idx.unique || keysOf(idx.keys) != want {
			t.Errorf("index %s: %+v", name, idx)
		}
	}
	if ops["server_created_desc"].unique {
		t.Error("history index must not be unique")
	}
	// The partial filter must cover exactly the in-flight statuses.
	pf, ok := ops["uniq_inflight_per_slot"].partial.(bson.M)
	if !ok {
		t.Fatalf("partial filter %T", ops["uniq_inflight_per_slot"].partial)
	}
	in := pf["status"].(bson.M)["$in"].([]string)
	if strings.Join(in, ",") != "accepted,outcome_unknown" {
		t.Errorf("in-flight filter = %v", in)
	}
	for _, st := range in {
		if !iprotation.Status(st).IsInFlight() {
			t.Errorf("%s is not in flight", st)
		}
	}

	for name, models := range map[string][]mongo.IndexModel{"configs": ipRotationConfigIndexes(), "states": ipRotationStateIndexes()} {
		idx := byName(models)["uniq_server"]
		if !idx.unique || keysOf(idx.keys) != "server_id" {
			t.Errorf("%s: %+v", name, idx)
		}
	}
}
