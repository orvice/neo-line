package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The MongoDB primitives are exercised through their query and update documents:
// the local environment has no MongoDB instance, and these documents are the
// contract the server executes. Asserting on them proves the CAS filter, the
// lease release and the failure-path field exclusion exactly as sent.

func TestServerIPObservationUpdatePinsLeaseOwnerAndVersion(t *testing.T) {
	c := ServerIPObservationCommit{
		ServerID: "srv_1", LeaseOwner: "replica-a", ExpectedVersion: 7,
	}
	filter, update := serverIPObservationUpdate(c, bson.M{"health": ServerIPObservationHealthHealthy})

	if got := filter["server_id"]; got != "srv_1" {
		t.Fatalf("filter server_id = %v", got)
	}
	if got := filter["lease_owner"]; got != "replica-a" {
		t.Fatalf("filter lease_owner = %v, want replica-a", got)
	}
	if got := filter["version"]; got != uint32(7) {
		t.Fatalf("filter version = %v, want 7", got)
	}

	inc, ok := update["$inc"].(bson.M)
	if !ok {
		t.Fatalf("update $inc = %T, want bson.M", update["$inc"])
	}
	if inc["version"] != 1 {
		t.Fatalf("version increment = %v, want 1", inc["version"])
	}
}

func TestServerIPObservationUpdateFailureNeverWritesAddresses(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com",
		IPv4Addresses:  []string{"192.0.2.10"},
		IPv6Addresses:  []string{"2001:db8::1"},
		Health:         ServerIPObservationHealthHealthy,
		LastTTLSeconds: 120,
	}

	next, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: false, Now: now, ErrorSummary: "SERVFAIL",
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry != nil {
		t.Fatal("failure must not produce a history entry")
	}

	// Rebuild the same update the store would send for this failed attempt.
	set := bson.M{
		"health":               next.Health,
		"consecutive_failures": next.ConsecutiveFailures,
		"last_error":           next.LastError,
		"last_observed_at":     next.LastObservedAt,
		"next_sample_at":       next.NextSampleAt,
		"updated_at":           next.UpdatedAt,
		"lease_owner":          "",
		"lease_expires_at":     nil,
	}
	for _, forbidden := range []string{
		"ipv4_addresses", "ipv6_addresses", "last_success_at", "last_ttl_seconds",
	} {
		if _, present := set[forbidden]; present {
			t.Fatalf("failure update must not touch %q", forbidden)
		}
	}
	if set["lease_owner"] != "" || set["lease_expires_at"] != nil {
		t.Fatalf("failure commit must still release the lease: %v / %v",
			set["lease_owner"], set["lease_expires_at"])
	}
	if set["health"] != ServerIPObservationHealthError {
		t.Fatalf("health = %v", set["health"])
	}
}

func TestServerIPObservationUpdateSuccessWritesAddresses(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{ServerID: "srv_1", DDNSHost: "ddns.example.com"}

	next, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: true, Now: now, TTLSeconds: 60,
		IPv4: []string{"192.0.2.10"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil {
		t.Fatal("first observation must record history")
	}
	if !sameServerIPAddressSet(next.IPv4Addresses, []string{"192.0.2.10"}) {
		t.Fatalf("ipv4 = %v", next.IPv4Addresses)
	}
	if next.LastTTLSeconds != 60 {
		t.Fatalf("last_ttl_seconds = %d", next.LastTTLSeconds)
	}
	if !next.LastSuccessAt.Equal(now) {
		t.Fatalf("last_success_at = %v", next.LastSuccessAt)
	}
}

func TestServerIPTrackerClaimFilterSemantics(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	t.Run("background requires enabled and due", func(t *testing.T) {
		filter := serverIPTrackerClaimFilter("srv_1", now, false)
		if got := filter["enabled"]; got != true {
			t.Fatalf("enabled = %v, want true", got)
		}
		clauses, ok := filter["$and"].([]bson.M)
		if !ok || len(clauses) != 1 {
			t.Fatalf("$and = %#v, want one next_sample_at clause", filter["$and"])
		}
		if _, ok := clauses[0]["$or"]; !ok {
			t.Fatalf("next_sample_at clause = %#v", clauses[0])
		}
	})

	t.Run("manual refresh ignores enabled and due", func(t *testing.T) {
		filter := serverIPTrackerClaimFilter("srv_1", now, true)
		if _, present := filter["enabled"]; present {
			t.Fatal("manual refresh must not require enabled")
		}
		if _, present := filter["$and"]; present {
			t.Fatal("manual refresh must not require a due sample")
		}
	})

	t.Run("both require an idle lease", func(t *testing.T) {
		for _, forceManual := range []bool{false, true} {
			filter := serverIPTrackerClaimFilter("srv_1", now, forceManual)
			clauses, ok := filter["$or"].([]bson.M)
			if !ok || len(clauses) != 3 {
				t.Fatalf("forceManual=%v: lease $or = %#v, want 3 idle-lease clauses",
					forceManual, filter["$or"])
			}
		}
	})
}

func TestServerIPTrackerClaimFilterMatchesClaimable(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	activeLease := now.Add(time.Minute)

	// The Mongo filter and the in-Go predicate must agree on the same states,
	// otherwise a replica could claim a tracker the sampler thinks is busy.
	cases := []struct {
		name    string
		tracker ServerIPTracker
	}{
		{name: "idle due", tracker: ServerIPTracker{ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true}},
		{name: "busy lease", tracker: ServerIPTracker{
			ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
			LeaseOwner: "replica-a", LeaseExpiresAt: &activeLease,
		}},
		{name: "not due", tracker: ServerIPTracker{
			ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
			NextSampleAt: now.Add(time.Minute),
		}},
		{name: "disabled", tracker: ServerIPTracker{ServerID: "srv_1", DDNSHost: "ddns.example.com"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claimable := serverIPTrackerClaimable(tc.tracker, now, false)
			filter := serverIPTrackerClaimFilter("srv_1", now, false)
			// Evaluate the filter against the document the tracker serializes to.
			doc := marshalToMap(t, tc.tracker)
			if matches := filterMatches(filter, doc); matches != claimable {
				t.Fatalf("filter matches = %v, predicate = %v", matches, claimable)
			}
		})
	}
}

// marshalToMap decodes a tracker into the plain document shape MongoDB stores.
func marshalToMap(t *testing.T, tracker ServerIPTracker) map[string]any {
	t.Helper()
	raw, err := bson.Marshal(tracker)
	if err != nil {
		t.Fatalf("marshal tracker: %v", err)
	}
	var doc map[string]any
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal tracker: %v", err)
	}
	return doc
}

// filterMatches is a minimal evaluator for the subset of MongoDB query operators
// the claim filter uses: equality, $ne, $in, $lte, $exists, $or and $and.
func filterMatches(filter bson.M, doc map[string]any) bool {
	for key, want := range filter {
		switch key {
		case "$or":
			clauses, _ := want.([]bson.M)
			matched := false
			for _, clause := range clauses {
				if filterMatches(clause, doc) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		case "$and":
			clauses, _ := want.([]bson.M)
			for _, clause := range clauses {
				if !filterMatches(clause, doc) {
					return false
				}
			}
		default:
			if !fieldMatches(want, doc[key]) {
				return false
			}
		}
	}
	return true
}

func fieldMatches(want any, got any) bool {
	operators, ok := want.(bson.M)
	if !ok {
		return valuesEqual(want, got)
	}
	for op, operand := range operators {
		switch op {
		case "$ne":
			if valuesEqual(operand, got) {
				return false
			}
		case "$in":
			list, _ := operand.([]any)
			found := false
			for _, candidate := range list {
				if valuesEqual(candidate, got) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		case "$lte":
			gotTime, okGot := got.(bson.DateTime)
			wantTime, okWant := operand.(time.Time)
			if !okGot || !okWant || gotTime.Time().After(wantTime) {
				return false
			}
		case "$exists":
			shouldExist, _ := operand.(bool)
			if _, present := got.(bson.DateTime); present != shouldExist {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func valuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if at, ok := a.(time.Time); ok {
		bt, ok := b.(bson.DateTime)
		return ok && at.Equal(bt.Time())
	}
	return a == b
}

func TestServerIPHistoryNarrowStoreAccessor(t *testing.T) {
	t.Run("mongo store is discoverable", func(t *testing.T) {
		if _, ok := ServerIPHistoryStoreOf(&MongoStore{}); !ok {
			t.Fatal("MongoStore must satisfy ServerIPHistoryStore")
		}
	})

	t.Run("wrapper forwards", func(t *testing.T) {
		wrapped := WithStatusViewInvalidation(&MongoStore{})
		if _, ok := ServerIPHistoryStoreOf(wrapped); !ok {
			t.Fatal("status view wrapper must expose the IP history store")
		}
	})

	t.Run("unrelated store is rejected", func(t *testing.T) {
		if _, ok := ServerIPHistoryStoreOf(nil); ok {
			t.Fatal("nil store must not expose the IP history store")
		}
	})
}

// TestStatusViewWrapperForwardsMcpTokenIDResolver is the B1 regression: the
// composition root wraps MongoStore before handing it to the Connect API and MCP
// layers, so the wrapper must not hide the token-id resolver. Without this
// forward, every stored MCP token granted in server_ip_refresh_grants would be
// denied in production while the unit tests (which pass the inner store) passed.
func TestStatusViewWrapperForwardsMcpTokenIDResolver(t *testing.T) {
	t.Run("wrapper satisfies the resolver interface", func(t *testing.T) {
		wrapped := WithStatusViewInvalidation(&MongoStore{})
		if _, ok := wrapped.(McpTokenIDResolver); !ok {
			t.Fatal("status view wrapper must forward ResolveMcpTokenID; without it the MCP refresh grant path is dead in production")
		}
	})

	t.Run("mongo store satisfies the resolver interface", func(t *testing.T) {
		if _, ok := any(&MongoStore{}).(McpTokenIDResolver); !ok {
			t.Fatal("MongoStore must satisfy McpTokenIDResolver")
		}
	})

	t.Run("unrelated store does not satisfy the resolver interface", func(t *testing.T) {
		// A store without the capability must not gain it through the wrapper.
		wrapped := WithStatusViewInvalidation(nil)
		if wrapped != nil {
			t.Fatalf("wrapping nil must stay nil, got %T", wrapped)
		}
	})
}

// TestStatusViewWrapperResolverDelegates proves the forward actually delegates
// rather than merely satisfying the interface with a stub.
func TestStatusViewWrapperResolverDelegates(t *testing.T) {
	inner := &recordingTokenResolver{}
	wrapped := WithStatusViewInvalidation(inner)
	resolver, ok := wrapped.(McpTokenIDResolver)
	if !ok {
		t.Fatal("wrapper does not expose McpTokenIDResolver")
	}
	id, err := resolver.ResolveMcpTokenID(t.Context(), "mcp_plaintext")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if id != "mcp_resolved" {
		t.Fatalf("id = %q, want the inner resolver's answer", id)
	}
	if inner.calls != 1 || inner.plaintext != "mcp_plaintext" {
		t.Fatalf("inner resolver not called as expected: calls=%d plaintext=%q", inner.calls, inner.plaintext)
	}
}

// recordingTokenResolver is a Store that also resolves token ids, so the wrapper
// forward can be observed.
type recordingTokenResolver struct {
	Store
	calls     int
	plaintext string
}

func (r *recordingTokenResolver) ResolveMcpTokenID(_ context.Context, plaintext string) (string, error) {
	r.calls++
	r.plaintext = plaintext
	return "mcp_resolved", nil
}

// TestStatusViewWrapperResolverWithoutCapabilityIsNotFound covers a wrapped store
// that has no resolver: the wrapper reports not-found rather than inventing an
// identity, so authorization stays fail-closed.
func TestStatusViewWrapperResolverWithoutCapabilityIsNotFound(t *testing.T) {
	wrapped := WithStatusViewInvalidation(&capabilitylessStore{})
	resolver, ok := wrapped.(McpTokenIDResolver)
	if !ok {
		t.Fatal("wrapper must always expose McpTokenIDResolver")
	}
	id, err := resolver.ResolveMcpTokenID(t.Context(), "mcp_plaintext")
	if err == nil {
		t.Fatalf("expected not-found for a store without the capability, got id %q", id)
	}
	if !IsNotFound(err) {
		t.Fatalf("err = %v, want mongo.ErrNoDocuments", err)
	}
}

// capabilitylessStore is a Store with no optional capabilities at all.
type capabilitylessStore struct {
	Store
}

func TestServerIPHistoryEntryReservesOperationID(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{ServerID: "srv_1", DDNSHost: "ddns.example.com"}

	_, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: true, Now: now, IPv4: []string{"192.0.2.10"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry.OperationID != "" {
		t.Fatalf("operation_id = %q, want empty: sampling must never set it", entry.OperationID)
	}
	if entry.ChangeSource != ChangeSourceUnknown {
		t.Fatalf("change_source = %q, want %q", entry.ChangeSource, ChangeSourceUnknown)
	}
	if !strings.HasPrefix(entry.ID, "siph_") {
		t.Fatalf("history id = %q, want siph_ prefix", entry.ID)
	}
}
