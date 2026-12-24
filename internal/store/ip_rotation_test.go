package store

import (
	"encoding/json"
	"errors"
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
	base := IPRotationConfig{ServerID: "s1", EndpointURL: "https://sim.example.test:9000/rotate?token=abc", Credential: "topsecret-1"}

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

	t.Run("empty secrets keep stored values", func(t *testing.T) {
		got, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1"}, base)
		if err != nil {
			t.Fatal(err)
		}
		if got.EndpointURL != base.EndpointURL || got.Credential != base.Credential {
			t.Errorf("secrets not retained: %+v", got)
		}
	})
	t.Run("credential_ref replaces inline credential", func(t *testing.T) {
		got, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", CredentialRef: "tw1-token"}, base)
		if err != nil {
			t.Fatal(err)
		}
		if got.Credential != "" || got.CredentialRef != "tw1-token" {
			t.Errorf("ref/credential: %+v", got)
		}
	})
	t.Run("new inline credential replaces ref", func(t *testing.T) {
		got, err := normalizeIPRotationConfig(IPRotationConfig{ServerID: "s1", Credential: "newsecret"}, IPRotationConfig{EndpointURL: base.EndpointURL, CredentialRef: "old"})
		if err != nil {
			t.Fatal(err)
		}
		if got.Credential != "newsecret" || got.CredentialRef != "" {
			t.Errorf("ref/credential: %+v", got)
		}
	})
	t.Run("rejections", func(t *testing.T) {
		for name, c := range map[string]IPRotationConfig{
			"no server":      {EndpointURL: base.EndpointURL},
			"no endpoint":    {ServerID: "s1"},
			"bad endpoint":   {ServerID: "s1", EndpointURL: "ftp://x.test"},
			"userinfo":       {ServerID: "s1", EndpointURL: "https://u:p@x.test/"},
			"both secrets":   {ServerID: "s1", EndpointURL: base.EndpointURL, Credential: "a", CredentialRef: "b"},
			"bad ref":        {ServerID: "s1", EndpointURL: base.EndpointURL, CredentialRef: "a b"},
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

func TestIPRotationConfigJSONHidesSecrets(t *testing.T) {
	b, err := json.Marshal(IPRotationConfig{ServerID: "s1", EndpointURL: "https://x.test/?token=SECRETURL", Credential: "SECRETCRED", EndpointHost: "x.test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"SECRETURL", "SECRETCRED", "token="} {
		if strings.Contains(string(b), leak) {
			t.Errorf("json leaks %q: %s", leak, b)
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
		"uniq_inflight_per_server":    "server_id",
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
	pf, ok := ops["uniq_inflight_per_server"].partial.(bson.M)
	if !ok {
		t.Fatalf("partial filter %T", ops["uniq_inflight_per_server"].partial)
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
