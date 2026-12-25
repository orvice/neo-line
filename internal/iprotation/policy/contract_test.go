package policy

import (
	"strings"
	"testing"

	neolinev1 "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// TestEnumMappingsAreExhaustive is the contract between the persisted strings and
// the generated protobuf enums: every non-zero enum value must have exactly one
// domain mapping, the zero value must be UNSPECIFIED, and every value must
// round-trip. A mismatch means an API client can name a state the domain cannot
// persist, or the domain can persist a state no client can read.
func TestEnumMappingsAreExhaustive(t *testing.T) {
	check := func(name string, desc protoreflect.EnumDescriptor, mapped int) {
		t.Helper()
		vals := desc.Values()
		if got := string(vals.ByNumber(0).Name()); !strings.HasSuffix(got, "_UNSPECIFIED") {
			t.Errorf("%s: zero value is %s", name, got)
		}
		if vals.Len()-1 != mapped {
			t.Errorf("%s: proto has %d real values, domain maps %d", name, vals.Len()-1, mapped)
		}
	}
	check("mode", neolinev1.IPRotationPolicyMode(0).Descriptor(), len(modeToProto))
	check("outcome", neolinev1.IPRotationPolicyOutcome(0).Descriptor(), len(outcomeToProto))
	check("reason code", neolinev1.IPRotationPolicyReasonCode(0).Descriptor(), len(reasonCodeToProto))
	check("approval status", neolinev1.IPRotationApprovalStatus(0).Descriptor(), len(approvalStatusToProto))
	check("auto auth state", neolinev1.IPRotationAutoAuthorizationState(0).Descriptor(), len(autoAuthStateToProto))

	for s, p := range modeToProto {
		if ModeFromProto(p) != s || !s.Valid() {
			t.Errorf("mode %s does not round-trip", s)
		}
	}
	for s, p := range outcomeToProto {
		if OutcomeFromProto(p) != s || !s.Valid() {
			t.Errorf("outcome %s does not round-trip", s)
		}
	}
	for s, p := range reasonCodeToProto {
		if ReasonCodeFromProto(p) != s || !s.Valid() {
			t.Errorf("reason code %s does not round-trip", s)
		}
	}
	for s, p := range approvalStatusToProto {
		if ApprovalStatusFromProto(p) != s || !s.Valid() {
			t.Errorf("approval status %s does not round-trip", s)
		}
	}
	for s, p := range autoAuthStateToProto {
		if AutoAuthorizationStateFromProto(p) != s || !s.Valid() {
			t.Errorf("auto auth state %s does not round-trip", s)
		}
	}
	// Unknown values on either side must fall back to the zero value rather than
	// inventing a state.
	if ModeFromProto(0) != "" || Mode("bogus").Proto() != 0 {
		t.Error("unknown modes must map to the zero value")
	}
	if OutcomeFromProto(0) != "" || Outcome("bogus").Proto() != 0 {
		t.Error("unknown outcomes must map to the zero value")
	}
	if ReasonCodeFromProto(0) != "" || ReasonCode("bogus").Proto() != 0 {
		t.Error("unknown reason codes must map to the zero value")
	}
	if ApprovalStatusFromProto(0) != "" || ApprovalStatus("bogus").Proto() != 0 {
		t.Error("unknown approval statuses must map to the zero value")
	}
	if AutoAuthorizationStateFromProto(0) != "" || AutoAuthorizationState("bogus").Proto() != 0 {
		t.Error("unknown auto auth states must map to the zero value")
	}
	// DISABLED must be the first real mode value, so a client that only knows the
	// zero value cannot accidentally select an acting mode.
	if got := neolinev1.IPRotationPolicyMode(1); got != neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_DISABLED {
		t.Errorf("mode value 1 = %v, want DISABLED", got)
	}
}

// Every enum value must keep its wire number: these numbers are persisted inside
// approval, claim and decision documents, so renumbering would silently
// reinterpret history after an upgrade.
func TestEnumWireNumbersAreStable(t *testing.T) {
	expectNumbers := func(name string, desc protoreflect.EnumDescriptor, want []string) {
		t.Helper()
		if desc.Values().Len() != len(want) {
			t.Fatalf("%s: %d values, want %d", name, desc.Values().Len(), len(want))
		}
		for i, n := range want {
			v := desc.Values().ByNumber(protoreflect.EnumNumber(i))
			if v == nil || string(v.Name()) != n {
				t.Errorf("%s value %d = %v, want %s", name, i, v, n)
			}
		}
	}
	expectNumbers("mode", neolinev1.IPRotationPolicyMode(0).Descriptor(), []string{
		"IP_ROTATION_POLICY_MODE_UNSPECIFIED",
		"IP_ROTATION_POLICY_MODE_DISABLED",
		"IP_ROTATION_POLICY_MODE_NOTIFY_ONLY",
		"IP_ROTATION_POLICY_MODE_REQUIRE_APPROVAL",
		"IP_ROTATION_POLICY_MODE_AUTOMATIC",
	})
	expectNumbers("approval status", neolinev1.IPRotationApprovalStatus(0).Descriptor(), []string{
		"IP_ROTATION_APPROVAL_STATUS_UNSPECIFIED",
		"IP_ROTATION_APPROVAL_STATUS_PENDING",
		"IP_ROTATION_APPROVAL_STATUS_APPROVED",
		"IP_ROTATION_APPROVAL_STATUS_REJECTED",
		"IP_ROTATION_APPROVAL_STATUS_EXPIRED",
		"IP_ROTATION_APPROVAL_STATUS_CANCELLED",
	})
	expectNumbers("auto auth state", neolinev1.IPRotationAutoAuthorizationState(0).Descriptor(), []string{
		"IP_ROTATION_AUTO_AUTHORIZATION_STATE_UNSPECIFIED",
		"IP_ROTATION_AUTO_AUTHORIZATION_STATE_ACTIVE",
		"IP_ROTATION_AUTO_AUTHORIZATION_STATE_MISSING",
		"IP_ROTATION_AUTO_AUTHORIZATION_STATE_REVOKED",
		"IP_ROTATION_AUTO_AUTHORIZATION_STATE_EXPIRED",
		"IP_ROTATION_AUTO_AUTHORIZATION_STATE_REVISION_MISMATCH",
	})
}

// The read surface must not carry authorization material. ADR-0006 forbids
// storing an inline credential or a capability URL, so no policy message may
// expose one — and the write-only carrier trick used for the rotation config is
// deliberately not repeated here: a policy has nothing write-only to carry.
func TestPolicyMessagesCarryNoSecretFields(t *testing.T) {
	forbidden := []string{"endpoint_url", "credential", "secret", "password", "token", "header", "body", "request_hash", "raw", "response_body", "authorization_url"}
	allowedExact := map[string]bool{
		"page_token":      true,
		"next_page_token": true,
	}
	msgs := neolinev1.File_neoline_v1_ip_rotation_policy_proto.Messages()
	for i := 0; i < msgs.Len(); i++ {
		md := msgs.Get(i)
		fields := md.Fields()
		for j := 0; j < fields.Len(); j++ {
			name := string(fields.Get(j).Name())
			if allowedExact[name] {
				continue
			}
			for _, bad := range forbidden {
				if strings.Contains(name, bad) {
					t.Errorf("%s.%s looks like secret material", md.Name(), name)
				}
			}
		}
	}
	// The approval summary and the decision summary are the only free text that
	// reaches storage, and both are documented as redacted.
	for _, name := range []string{"IPRotationApprovalRequest", "IPRotationPolicyDecision"} {
		md := msgs.ByName(protoreflect.Name(name))
		if md == nil {
			t.Fatalf("%s missing", name)
		}
		if md.Fields().ByName("summary") == nil && md.Fields().ByName("alert_summary") == nil {
			t.Errorf("%s carries no redacted summary field", name)
		}
	}
	// The decision audit must record the alert identity, so a decision can always
	// be traced back to exactly one lifecycle.
	dec := msgs.ByName("IPRotationPolicyDecision")
	for _, want := range []string{"server_id", "episode_id", "event_id", "outcome", "reason_code", "policy_revision"} {
		if dec.Fields().ByName(protoreflect.Name(want)) == nil {
			t.Errorf("IPRotationPolicyDecision.%s missing", want)
		}
	}
}

// The service surface is the frozen contract T2–T5 build on. It must contain the
// read-only dry run and must NOT contain anything that could send a provider
// request or let a caller bypass the approval path.
func TestPolicyServiceSurface(t *testing.T) {
	svc := neolinev1.File_neoline_v1_ip_rotation_policy_proto.Services().ByName("IPRotationPolicyService")
	if svc == nil {
		t.Fatal("IPRotationPolicyService missing")
	}
	got := map[string]bool{}
	for i := 0; i < svc.Methods().Len(); i++ {
		got[string(svc.Methods().Get(i).Name())] = true
	}
	for _, want := range []string{
		"GetIPRotationPolicy", "ListIPRotationPolicies", "UpsertIPRotationPolicy",
		"DeleteIPRotationPolicy", "PauseIPRotationPolicy",
		"GetIPRotationGlobalPause", "SetIPRotationGlobalPause",
		"GrantIPRotationAutoAuthorization", "RevokeIPRotationAutoAuthorization",
		"GetIPRotationAutoAuthorization",
		"ListIPRotationApprovals", "GetIPRotationApproval",
		"ApproveIPRotationApproval", "RejectIPRotationApproval",
		"DryRunIPRotationPolicy",
		"ListIPRotationPolicyDecisions", "GetIPRotationPolicyDecision",
		"ListIPRotationPolicyEpisodes",
	} {
		if !got[want] {
			t.Errorf("rpc %s missing", want)
		}
		delete(got, want)
	}
	for extra := range got {
		t.Errorf("unexpected rpc %s", extra)
	}
	// The dry run must be present exactly once and must not be named like a
	// mutation; a "DryRun" that wrote anything would defeat its purpose.
	dry := svc.Methods().ByName("DryRunIPRotationPolicy")
	if dry == nil {
		t.Fatal("DryRunIPRotationPolicy missing")
	}
	if dry.Input().Name() != "DryRunIPRotationPolicyRequest" || dry.Output().Name() != "DryRunIPRotationPolicyResponse" {
		t.Errorf("dry run signature: %s -> %s", dry.Input().Name(), dry.Output().Name())
	}
	// The approval decision is its own RPC pair, so the RBAC interceptor can gate
	// `execute` separately from `configure`.
	for _, m := range []string{"ApproveIPRotationApproval", "RejectIPRotationApproval"} {
		if svc.Methods().ByName(protoreflect.Name(m)) == nil {
			t.Errorf("%s missing", m)
		}
	}
}

// The automation provenance added to IPRotationAuthorization is additive: the
// field numbers of the manual snapshot must not move, because stored operations
// already carry them.
func TestAuthorizationProvenanceIsAdditive(t *testing.T) {
	md := (&neolinev1.IPRotationAuthorization{}).ProtoReflect().Descriptor()
	for name, num := range map[string]protoreflect.FieldNumber{
		"actor": 1, "authorized_at": 2, "trigger": 3, "reason": 4, "provider_kind": 5,
		"config_revision": 6, "endpoint_host": 7, "server_host": 8, "expected_current_ip": 9,
		"authorized_by": 10, "source": 11, "confirmation_id": 12, "ddns_hostname": 13,
		"verify_https_host": 14, "verification_timeout_seconds": 15,
	} {
		f := md.Fields().ByName(protoreflect.Name(name))
		if f == nil {
			t.Errorf("IPRotationAuthorization.%s missing", name)
			continue
		}
		if f.Number() != num {
			t.Errorf("IPRotationAuthorization.%s number = %d, want %d", name, f.Number(), num)
		}
	}
	for name, num := range map[string]protoreflect.FieldNumber{
		"policy_revision": 16, "alert_episode_id": 17, "alert_event_id": 18, "approval_id": 19,
	} {
		f := md.Fields().ByName(protoreflect.Name(name))
		if f == nil {
			t.Errorf("IPRotationAuthorization.%s missing", name)
			continue
		}
		if f.Number() != num {
			t.Errorf("IPRotationAuthorization.%s number = %d, want %d", name, f.Number(), num)
		}
	}
}

// The policy messages must survive a round-trip through the wire format, because
// T3's Connect handlers and T5's docs both rely on the generated code, not on a
// hand-written mapper.
func TestPolicyMessagesRoundTrip(t *testing.T) {
	msgs := []proto.Message{
		&neolinev1.IPRotationPolicy{
			ServerId: "tw1",
			Mode:     neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_AUTOMATIC,
			Match: &neolinev1.IPRotationPolicyMatchRules{
				AlertNames: []string{"HighCPU"}, RuleUids: []string{"r1"},
				MatchLabels: map[string]string{"node": "tw1"},
			},
			MaxEventAgeSeconds: 300, ApprovalTtlSeconds: 900,
			NotifyGroupIds: []string{"ntf_a"}, RequireIpTrackerHealthy: true,
			Paused: false, Revision: 4,
		},
		&neolinev1.IPRotationApprovalRequest{
			Id: "iprap_1", ServerId: "tw1", EpisodeId: "gaep_1", EventId: "gaev_1",
			PolicyRevision: 4, ConfigRevision: 2, ExpectedCurrentIp: "203.0.113.9",
			Status:    neolinev1.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_PENDING,
			Decidable: true,
		},
		&neolinev1.IPRotationAutoAuthorization{
			ServerId: "tw1", GrantedBy: "admin@example.test", BoundConfigRevision: 2,
			State:    neolinev1.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_ACTIVE,
			Revision: 1,
		},
		&neolinev1.IPRotationPolicyDecision{
			Id: "iprpd_1", ServerId: "tw1", EpisodeId: "gaep_1", EventId: "gaev_1",
			Mode:       neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
			Outcome:    neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_NOTIFIED,
			ReasonCode: neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_ALLOWED,
			Summary:    "redacted summary",
		},
		&neolinev1.IPRotationPolicyEpisodeClaim{
			Id: "iprec_1", ServerId: "tw1", EpisodeId: "gaep_1", EventId: "gaev_1",
			Outcome: neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_APPROVAL_PENDING,
		},
		&neolinev1.IPRotationGlobalPause{Paused: true, PausedBy: "admin@example.test", Revision: 2},
	}
	for _, m := range msgs {
		raw, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("%s marshal: %v", m.ProtoReflect().Descriptor().Name(), err)
		}
		clone := m.ProtoReflect().New().Interface()
		if err := proto.Unmarshal(raw, clone); err != nil {
			t.Fatalf("%s unmarshal: %v", m.ProtoReflect().Descriptor().Name(), err)
		}
		if !proto.Equal(m, clone) {
			t.Errorf("%s did not round-trip", m.ProtoReflect().Descriptor().Name())
		}
	}
}
