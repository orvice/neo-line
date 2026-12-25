package iprotation

import (
	"strings"
	"testing"

	neolinev1 "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestEnumMappingsAreExhaustive(t *testing.T) {
	check := func(name string, desc protoreflect.EnumDescriptor, mapped int) {
		t.Helper()
		// Every non-zero enum value must be mapped, the zero value must be UNSPECIFIED.
		vals := desc.Values()
		if got := string(vals.ByNumber(0).Name()); !strings.HasSuffix(got, "_UNSPECIFIED") {
			t.Errorf("%s: zero value is %s", name, got)
		}
		if vals.Len()-1 != mapped {
			t.Errorf("%s: proto has %d real values, domain maps %d", name, vals.Len()-1, mapped)
		}
	}
	check("status", neolinev1.IPRotationOperationStatus(0).Descriptor(), len(statusToProto))
	check("ip state", neolinev1.IPRotationIPState(0).Descriptor(), len(ipStateToProto))
	check("trigger", neolinev1.IPRotationTrigger(0).Descriptor(), len(triggerToProto))
	check("provider kind", neolinev1.IPRotationProviderKind(0).Descriptor(), len(providerKindToProto))
	check("error code", neolinev1.IPRotationErrorCode(0).Descriptor(), len(errorCodeToProto))
	check("verification kind", neolinev1.IPRotationVerificationKind(0).Descriptor(), len(verificationKindToProto))
	check("verification state", neolinev1.IPRotationVerificationState(0).Descriptor(), len(verificationStateToProto))
	check("execution state", neolinev1.IPRotationExecutionState(0).Descriptor(), len(executionStateToProto))

	for s, p := range statusToProto {
		if StatusFromProto(p) != s || !s.Valid() {
			t.Errorf("status %s does not round-trip", s)
		}
	}
	for s, p := range ipStateToProto {
		if IPStateFromProto(p) != s {
			t.Errorf("ip state %s does not round-trip", s)
		}
	}
	for s, p := range triggerToProto {
		if TriggerFromProto(p) != s {
			t.Errorf("trigger %s does not round-trip", s)
		}
	}
	for s, p := range providerKindToProto {
		if ProviderKindFromProto(p) != s || !s.Valid() {
			t.Errorf("provider kind %s does not round-trip", s)
		}
	}
	for s, p := range errorCodeToProto {
		if ErrorCodeFromProto(p) != s || !s.Valid() {
			t.Errorf("error code %s does not round-trip", s)
		}
	}
	for s, p := range verificationKindToProto {
		if VerificationKindFromProto(p) != s || !s.Valid() {
			t.Errorf("verification kind %s does not round-trip", s)
		}
	}
	for s, p := range verificationStateToProto {
		if VerificationStateFromProto(p) != s || !s.Valid() {
			t.Errorf("verification state %s does not round-trip", s)
		}
	}
	for s, p := range executionStateToProto {
		if ExecutionStateFromProto(p) != s || !s.Valid() {
			t.Errorf("execution state %s does not round-trip", s)
		}
	}
	if StatusFromProto(0) != "" || Status("bogus").Proto() != 0 {
		t.Error("unknown values must map to the zero value")
	}
	// Manual stays first and stable; the two automated triggers were appended for
	// ZOO-16 and must keep their wire numbers so a stored operation keeps its
	// meaning across an upgrade.
	triggerValues := neolinev1.IPRotationTrigger(0).Descriptor().Values()
	for _, want := range []struct {
		name string
		num  int32
	}{
		{"IP_ROTATION_TRIGGER_UNSPECIFIED", 0},
		{"IP_ROTATION_TRIGGER_MANUAL", 1},
		{"IP_ROTATION_TRIGGER_AUTOMATIC", 2},
		{"IP_ROTATION_TRIGGER_APPROVAL", 3},
	} {
		v := triggerValues.ByName(protoreflect.Name(want.name))
		if v == nil {
			t.Fatalf("trigger value %s missing", want.name)
		}
		if int32(v.Number()) != want.num {
			t.Errorf("trigger %s has number %d, want %d (wire compatibility)", want.name, v.Number(), want.num)
		}
	}
	if TriggerManual.IsAutomated() {
		t.Error("manual must not be automated")
	}
	for _, tr := range []Trigger{TriggerAutomatic, TriggerApproval} {
		if !tr.IsAutomated() {
			t.Errorf("%s must be automated", tr)
		}
	}
}

// Redaction contract: messages that are returned to clients must not carry
// secret material. Secrets may only enter through IPRotationConfigSecrets and
// must never come back out.
func TestReadMessagesCarryNoSecretFields(t *testing.T) {
	forbidden := []string{"endpoint_url", "credential", "secret", "password", "token", "header", "body", "request_hash", "raw", "response_body"}
	allowedExact := map[string]bool{
		"credential_ref":  true, // reference name, not a secret
		"idempotency_key": true, // client-chosen identifier
		"page_token":      true, // pagination cursor
		"next_page_token": true,
	}
	for _, m := range []proto.Message{
		&neolinev1.IPRotationConfig{},
		&neolinev1.IPRotationCurrentIP{},
		&neolinev1.IPRotationAuthorization{},
		&neolinev1.IPRotationOperation{},
		&neolinev1.GetIPRotationConfigResponse{},
		&neolinev1.UpsertIPRotationConfigResponse{},
		&neolinev1.PreflightIPRotationResponse{},
		&neolinev1.SubmitIPRotationResponse{},
		&neolinev1.GetIPRotationOperationResponse{},
		&neolinev1.ListIPRotationOperationsResponse{},
	} {
		fields := m.ProtoReflect().Descriptor().Fields()
		for i := 0; i < fields.Len(); i++ {
			name := string(fields.Get(i).Name())
			if allowedExact[name] {
				continue
			}
			for _, bad := range forbidden {
				if strings.Contains(name, bad) {
					t.Errorf("%s.%s looks like secret material", m.ProtoReflect().Descriptor().Name(), name)
				}
			}
		}
	}

	// The write-only carrier exists and is only used by the upsert request. It
	// has an endpoint URL but, since ADR-0006, no way to submit an inline
	// credential: the only credential input is config.credential_ref. The
	// verification URL is write-only for the same reason.
	secrets := (&neolinev1.IPRotationConfigSecrets{}).ProtoReflect().Descriptor()
	if secrets.Fields().ByName(protoreflect.Name("endpoint_url")) == nil {
		t.Error("IPRotationConfigSecrets.endpoint_url missing")
	}
	allowedSecretFields := map[string]bool{
		"endpoint_url":           true,
		"verify_https_url":       true,
		"clear_verify_https_url": true,
	}
	for i := 0; i < secrets.Fields().Len(); i++ {
		if n := string(secrets.Fields().Get(i).Name()); !allowedSecretFields[n] {
			t.Errorf("IPRotationConfigSecrets.%s: inline secrets must not be accepted by the API", n)
		}
	}
	// The verification URL must never be readable, only its host.
	cfgFields := (&neolinev1.IPRotationConfig{}).ProtoReflect().Descriptor().Fields()
	if cfgFields.ByName("verify_https_url") != nil {
		t.Error("IPRotationConfig.verify_https_url must not be readable")
	}
	for _, want := range []string{"verify_https_configured", "verify_https_host", "ddns_hostname"} {
		if cfgFields.ByName(protoreflect.Name(want)) == nil {
			t.Errorf("IPRotationConfig.%s missing", want)
		}
	}
	for _, gone := range []string{"credential", "credential_configured"} {
		if cfgFields.ByName(protoreflect.Name(gone)) != nil {
			t.Errorf("IPRotationConfig.%s must not exist", gone)
		}
	}
	if cfgFields.ByName("credential_ref") == nil {
		t.Error("IPRotationConfig.credential_ref missing")
	}
	msgs := neolinev1.File_neoline_v1_ip_rotation_proto.Messages()
	for i := 0; i < msgs.Len(); i++ {
		md := msgs.Get(i)
		for j := 0; j < md.Fields().Len(); j++ {
			f := md.Fields().Get(j)
			if f.Message() != nil && f.Message().Name() == "IPRotationConfigSecrets" && md.Name() != "UpsertIPRotationConfigRequest" {
				t.Errorf("%s embeds IPRotationConfigSecrets; only the upsert request may", md.Name())
			}
		}
	}
}

func TestServiceSurface(t *testing.T) {
	svc := neolinev1.File_neoline_v1_ip_rotation_proto.Services().ByName("IPRotationService")
	if svc == nil {
		t.Fatal("IPRotationService missing")
	}
	got := map[string]bool{}
	for i := 0; i < svc.Methods().Len(); i++ {
		got[string(svc.Methods().Get(i).Name())] = true
	}
	for _, want := range []string{
		"GetIPRotationConfig", "UpsertIPRotationConfig", "DeleteIPRotationConfig", "SetIPRotationCurrentIP",
		"PreflightIPRotation", "SubmitIPRotation", "GetIPRotationOperation", "ListIPRotationOperations",
		"ResolveIPRotationOperation",
	} {
		if !got[want] {
			t.Errorf("rpc %s missing", want)
		}
		delete(got, want)
	}
	for extra := range got {
		t.Errorf("unexpected rpc %s (no automatic trigger / Grafana / CloudSigma surface in v1)", extra)
	}
}
