package store

import (
	"context"
	"testing"
)

// The Kubernetes authorization layer discovers the token-identity capability by
// type assertion on whatever store it is handed. In production that store is the
// status-view wrapper, so a missing forward here would silently deny every MCP
// caller — the same failure mode the McpTokenIDResolver forward exists to prevent,
// and one unit tests passing the inner store cannot see.

// TestStatusViewWrapperForwardsMcpTokenIdentityResolver proves the wrapper exposes
// the identity capability.
func TestStatusViewWrapperForwardsMcpTokenIdentityResolver(t *testing.T) {
	t.Run("wrapper satisfies the identity resolver interface", func(t *testing.T) {
		wrapped := WithStatusViewInvalidation(&MongoStore{})
		if _, ok := wrapped.(McpTokenIdentityResolver); !ok {
			t.Fatal("status view wrapper must forward ResolveMcpTokenIdentity; without it every MCP caller resolves to no Kubernetes grant")
		}
	})

	t.Run("mongo store satisfies the identity resolver interface", func(t *testing.T) {
		if _, ok := any(&MongoStore{}).(McpTokenIdentityResolver); !ok {
			t.Fatal("MongoStore must satisfy McpTokenIdentityResolver")
		}
	})
}

// TestStatusViewWrapperIdentityResolverDelegates proves the forward delegates
// rather than satisfying the interface with a stub.
func TestStatusViewWrapperIdentityResolverDelegates(t *testing.T) {
	inner := &recordingIdentityResolver{}
	wrapped := WithStatusViewInvalidation(inner)
	resolver, ok := wrapped.(McpTokenIdentityResolver)
	if !ok {
		t.Fatal("wrapper does not expose McpTokenIdentityResolver")
	}
	token, err := resolver.ResolveMcpTokenIdentity(context.Background(), "mcp_plaintext")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if token.ID != "tok_inner" || token.K8sPermission != "read" {
		t.Fatalf("token = %+v, want the inner resolver's answer", token)
	}
	if inner.calls != 1 || inner.plaintext != "mcp_plaintext" {
		t.Fatalf("inner resolver not called as expected: calls=%d plaintext=%q", inner.calls, inner.plaintext)
	}
}

// TestStatusViewWrapperIdentityResolverWithoutCapabilityIsNotFound proves a store
// without the capability reports not-found rather than inventing a grant, so
// authorization stays fail-closed.
func TestStatusViewWrapperIdentityResolverWithoutCapabilityIsNotFound(t *testing.T) {
	wrapped := WithStatusViewInvalidation(&capabilitylessStore{})
	resolver, ok := wrapped.(McpTokenIdentityResolver)
	if !ok {
		t.Fatal("wrapper must always expose McpTokenIdentityResolver")
	}
	token, err := resolver.ResolveMcpTokenIdentity(context.Background(), "mcp_plaintext")
	if err == nil {
		t.Fatalf("expected not-found for a store without the capability, got %+v", token)
	}
	if !IsNotFound(err) {
		t.Fatalf("err = %v, want mongo.ErrNoDocuments", err)
	}
	if token.K8sPermission != "" || len(token.AllowedClusters) != 0 {
		t.Fatalf("a capability-less store must not invent a grant, got %+v", token)
	}
}

// recordingIdentityResolver is a Store that also resolves token identities.
type recordingIdentityResolver struct {
	Store
	calls     int
	plaintext string
}

func (r *recordingIdentityResolver) ResolveMcpTokenIdentity(_ context.Context, plaintext string) (McpToken, error) {
	r.calls++
	r.plaintext = plaintext
	return McpToken{ID: "tok_inner", Name: "inner", K8sPermission: "read", AllowedClusters: []string{"air"}}, nil
}
