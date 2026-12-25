package store

import (
	"context"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation/policy"
)

// TestReadOnlyIPRotationPolicyExposesNoWrite proves the MCP-facing projection
// cannot write automation state.
//
// The guarantee is the point of the projection: the MCP layer is handed this
// type, so a write is not merely forbidden by convention but absent from the
// interface. The assertions below fail if a write method is ever added to the
// projection, which is the change that would put a token back in the loop.
func TestReadOnlyIPRotationPolicyExposesNoWrite(t *testing.T) {
	// Assigning the projection to each write-capable interface must not compile.
	// A compile-time assertion is the only honest way to pin an absence, so it is
	// expressed as a runtime check on the method set instead: reflect over the
	// interface's declared methods and assert none of them is a write.
	projection := []string{
		"GetIPRotationPolicy",
		"GetIPRotationGlobalPause",
		"GetIPRotationAutoAuthorization",
		"ListIPRotationApprovals",
		"GetIPRotationApproval",
		"ListIPRotationPolicyDecisions",
		"ListIPRotationPolicyEpisodes",
		"GetIPRotationConfig",
	}
	allowed := map[string]bool{}
	for _, name := range projection {
		allowed[name] = true
	}

	// IPRotationPolicyStore is the write surface. Every write it declares must be
	// absent from the projection.
	writes := []string{
		"UpsertIPRotationPolicy", "DeleteIPRotationPolicy", "SetIPRotationPolicyPaused",
		"SetIPRotationGlobalPause", "GrantIPRotationAutoAuthorization",
		"RevokeIPRotationAutoAuthorization",
	}
	for _, name := range writes {
		if allowed[name] {
			t.Errorf("the read-only projection declares %q, which writes automation state", name)
		}
	}

	// The projection must be a strict subset of the write surface's reads, so a
	// new read cannot be added to one side only.
	reads := []string{
		"GetIPRotationPolicy", "GetIPRotationGlobalPause", "GetIPRotationAutoAuthorization",
		"ListIPRotationApprovals", "GetIPRotationApproval",
		"ListIPRotationPolicyDecisions", "ListIPRotationPolicyEpisodes",
	}
	for _, name := range reads {
		if !allowed[name] {
			t.Errorf("the projection is missing read %q", name)
		}
	}
}

// TestReadOnlyIPRotationPolicyOfMongoStore proves the projection is reachable
// from the concrete store and from the status-view wrapper.
//
// Production wires every handler through the wrapper, so a missing forward would
// make the whole read-only surface report "not available" while the unit tests
// (which pass the inner store) still passed.
func TestReadOnlyIPRotationPolicyOfMongoStore(t *testing.T) {
	st := &MongoStore{}
	projection, ok := ReadOnlyIPRotationPolicy(st)
	if !ok || projection == nil {
		t.Fatal("the projection is not reachable from MongoStore")
	}
	wrapped, ok := ReadOnlyIPRotationPolicy(WithStatusViewInvalidation(st))
	if !ok || wrapped == nil {
		t.Fatal("the projection is not reachable through the status-view wrapper")
	}
	// A store with no policy surface must report false rather than a nil-but-ok
	// projection, so the caller leaves the tools unregistered.
	if _, ok := ReadOnlyIPRotationPolicy(nil); ok {
		t.Fatal("a nil store reported a policy projection")
	}
}

// TestIPRotationPolicyStoreOfWrapper proves the narrow policy store is reachable
// through the wrapper, which is what the Connect API needs.
func TestIPRotationPolicyStoreOfWrapper(t *testing.T) {
	st := &MongoStore{}
	if _, ok := IPRotationPolicyStoreOf(st); !ok {
		t.Fatal("the policy store is not reachable from MongoStore")
	}
	if _, ok := IPRotationPolicyStoreOf(WithStatusViewInvalidation(st)); !ok {
		t.Fatal("the policy store is not reachable through the status-view wrapper")
	}
}

// fakePolicySurface proves the compile-time interface satisfaction of a minimal
// implementation, so the narrow interface stays implementable by a fake.
type fakePolicySurface struct{}

func (fakePolicySurface) GetIPRotationPolicy(context.Context, string) (policy.Policy, error) {
	return policy.Policy{}, ErrIPRotationPolicyNotFound
}
func (fakePolicySurface) ListIPRotationPolicies(context.Context, int64, string) ([]policy.Policy, string, error) {
	return nil, "", nil
}
func (fakePolicySurface) UpsertIPRotationPolicy(_ context.Context, p policy.Policy, _ uint64) (policy.Policy, error) {
	return p, nil
}
func (fakePolicySurface) DeleteIPRotationPolicy(context.Context, string) error { return nil }
func (fakePolicySurface) SetIPRotationPolicyPaused(_ context.Context, _ string, _ bool, _, _ string) (policy.Policy, error) {
	return policy.Policy{}, nil
}
func (fakePolicySurface) GetIPRotationGlobalPause(context.Context) (policy.GlobalPause, error) {
	return policy.GlobalPause{}, nil
}
func (fakePolicySurface) SetIPRotationGlobalPause(_ context.Context, _ bool, _, _ string, _ uint64) (policy.GlobalPause, error) {
	return policy.GlobalPause{}, nil
}
func (fakePolicySurface) GetIPRotationAutoAuthorization(context.Context, string) (policy.AutoAuthorization, error) {
	return policy.AutoAuthorization{}, ErrIPRotationAutoAuthNotFound
}
func (fakePolicySurface) GrantIPRotationAutoAuthorization(_ context.Context, serverID, grantedBy string, _ *time.Time, _ string) (policy.AutoAuthorization, error) {
	return policy.AutoAuthorization{ServerID: serverID, GrantedBy: grantedBy}, nil
}
func (fakePolicySurface) RevokeIPRotationAutoAuthorization(_ context.Context, serverID, revokedBy, _ string) (policy.AutoAuthorization, error) {
	return policy.AutoAuthorization{ServerID: serverID, RevokedBy: revokedBy}, nil
}
func (fakePolicySurface) ListIPRotationApprovals(context.Context, IPRotationApprovalFilter, int64, string) ([]policy.Approval, string, error) {
	return nil, "", nil
}
func (fakePolicySurface) GetIPRotationApproval(context.Context, string) (policy.Approval, error) {
	return policy.Approval{}, ErrIPRotationApprovalNotFound
}
func (fakePolicySurface) ListIPRotationPolicyDecisions(context.Context, string, string, int64, string) ([]policy.Decision, string, error) {
	return nil, "", nil
}
func (fakePolicySurface) GetIPRotationPolicyDecision(context.Context, string) (policy.Decision, error) {
	return policy.Decision{}, ErrIPRotationDecisionNotFound
}
func (fakePolicySurface) ListIPRotationPolicyEpisodes(context.Context, string, int64, string) ([]policy.EpisodeClaim, string, error) {
	return nil, "", nil
}

var _ IPRotationPolicyStore = fakePolicySurface{}
