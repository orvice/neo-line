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
	if StatusFromProto(0) != "" || Status("bogus").Proto() != 0 {
		t.Error("unknown values must map to the zero value")
	}
	// Only manual triggering exists; there is no automatic value to select.
	if neolinev1.IPRotationTrigger(0).Descriptor().Values().Len() != 2 {
		t.Error("trigger enum gained a value; automatic triggering is out of scope")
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
	// credential: the only credential input is config.credential_ref.
	secrets := (&neolinev1.IPRotationConfigSecrets{}).ProtoReflect().Descriptor()
	if secrets.Fields().ByName(protoreflect.Name("endpoint_url")) == nil {
		t.Error("IPRotationConfigSecrets.endpoint_url missing")
	}
	for i := 0; i < secrets.Fields().Len(); i++ {
		if n := string(secrets.Fields().Get(i).Name()); n != "endpoint_url" {
			t.Errorf("IPRotationConfigSecrets.%s: inline secrets must not be accepted by the API", n)
		}
	}
	cfgFields := (&neolinev1.IPRotationConfig{}).ProtoReflect().Descriptor().Fields()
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
