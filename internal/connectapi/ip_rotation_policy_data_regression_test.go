package connectapi

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/configio"
)

// This file is the DataService regression for the automation surface.
//
// The requirement is a property of the export/import schema, not of one run: the
// export document must have no field that could carry a policy, an explicit
// auto-authorization, a pause or an approval, and an import document that tries
// to set one must be rejected as an unknown field rather than silently applied.
//
// Asserting the schema is what makes the guarantee durable. A test that only
// diffed one export would pass the day someone added the field and the fake
// store happened to be empty.

// TestExportSchemaHasNoAutomationFields asserts the export document cannot carry
// automation state.
func TestExportSchemaHasNoAutomationFields(t *testing.T) {
	forbidden := []string{
		"ip_rotation_policy", "ip_rotation_policies", "iprotationpolicy",
		"auto_authorization", "autoauth", "global_pause", "approval", "approvals",
		"policy_decision", "episode_claim",
	}
	fields := jsonFieldNames(reflect.TypeOf(configio.File{}), nil)
	for _, name := range fields {
		lower := strings.ToLower(name)
		for _, bad := range forbidden {
			if strings.Contains(lower, bad) {
				t.Errorf("the config export document gained field %q, which can carry automation state; "+
					"automation authorization must never be exported or silently imported", name)
			}
		}
	}
	// A sanity check that the walker actually saw the schema, so an empty result
	// cannot make this test vacuous.
	if len(fields) < 5 {
		t.Fatalf("walked only %d export fields; the schema assertion is not meaningful", len(fields))
	}
}

// TestExportAndImportLeavePolicyStateUntouched runs the real export/import round
// trip against the automation store and proves neither path touches a policy.
//
// It uses a store that answers the config surfaces but records any automation
// write, so a future change that started importing policies would be caught here
// rather than in production.
func TestExportAndImportLeavePolicyStateUntouched(t *testing.T) {
	ctx := context.Background()
	inner := newConfigRoundTripStore()
	st := &policyWatchStore{configRoundTripStore: inner, policies: newFakePolicyStore()}

	data, err := configio.Export(ctx, st, inner.now)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if strings.Contains(string(data), "ip_rotation") {
		t.Fatalf("the export document mentions ip_rotation: %s", data)
	}
	if strings.Contains(string(data), "authorization") {
		t.Fatalf("the export document mentions an authorization: %s", data)
	}

	// An import document that carries an automation policy alongside valid keys
	// must fail on the unknown field rather than apply it.
	doc := []byte(`{"version":1,"servers":[],"ip_rotation_policies":[{"server_id":"tw1","mode":"automatic"}]}`)
	report, err := configio.Import(ctx, st, doc, configio.Options{Mode: configio.ModeMerge})
	if err == nil && len(report.Errors) == 0 {
		t.Fatalf("an import carrying automation state was accepted silently: %+v", report)
	}

	if n := st.policyWrites(); n != 0 {
		t.Fatalf("import wrote automation state %d time(s), want 0", n)
	}
	if _, err := st.policies.GetIPRotationPolicy(ctx, "tw1"); err == nil {
		t.Fatal("an import created an automation policy")
	}
}

// jsonFieldNames collects every JSON field name in a type graph, recursing into
// structs and slices so a nested document cannot hide a forbidden field.
func jsonFieldNames(t reflect.Type, seen map[reflect.Type]bool) []string {
	if t == nil {
		return nil
	}
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	if seen == nil {
		seen = map[reflect.Type]bool{}
	}
	if seen[t] {
		return nil
	}
	seen[t] = true
	var out []string
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		out = append(out, name)
		out = append(out, jsonFieldNames(field.Type, seen)...)
	}
	return out
}

// policyWatchStore forwards the config surfaces to a minimal store and records
// any attempt to reach the automation policy surface through it.
type policyWatchStore struct {
	*configRoundTripStore
	policies *fakePolicyStore
}

func (s *policyWatchStore) IPRotationPolicy() *fakePolicyStore { return s.policies }

func (s *policyWatchStore) policyWrites() int { return s.policies.writeCount() }
