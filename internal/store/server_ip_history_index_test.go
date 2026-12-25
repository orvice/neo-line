package store

import (
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// indexSpec builds a live index specification as ListSpecifications returns it.
func indexSpec(t *testing.T, name string, keys bson.D, expireAfter *int32) mongo.IndexSpecification {
	t.Helper()
	raw, err := bson.Marshal(keys)
	if err != nil {
		t.Fatalf("marshal keys: %v", err)
	}
	return mongo.IndexSpecification{Name: name, KeysDocument: raw, ExpireAfterSeconds: expireAfter}
}

func int32Ptr(v int32) *int32 { return &v }

func TestPlanServerIPHistoryTTLIndex(t *testing.T) {
	observedAtAsc := bson.D{{Key: "observed_at", Value: 1}}
	defaultSeconds := int32(DefaultIPHistoryRetentionDays * ipHistorySecondsPerDay)

	t.Run("creates when absent", func(t *testing.T) {
		drop, create := planServerIPHistoryTTLIndex(nil, 0)
		if drop != "" || !create {
			t.Fatalf("drop = %q create = %v, want no drop and create", drop, create)
		}
	})

	t.Run("keeps matching TTL index", func(t *testing.T) {
		specs := []mongo.IndexSpecification{
			indexSpec(t, serverIPHistoryTTLIndexName, observedAtAsc, int32Ptr(defaultSeconds)),
		}
		drop, create := planServerIPHistoryTTLIndex(specs, 0)
		if drop != "" || create {
			t.Fatalf("drop = %q create = %v, want idempotent no-op", drop, create)
		}
	})

	t.Run("keeps matching TTL index under a different name", func(t *testing.T) {
		specs := []mongo.IndexSpecification{
			indexSpec(t, "legacy_ttl", observedAtAsc, int32Ptr(defaultSeconds)),
		}
		drop, create := planServerIPHistoryTTLIndex(specs, DefaultIPHistoryRetentionDays)
		if drop != "" || create {
			t.Fatalf("drop = %q create = %v, want idempotent no-op", drop, create)
		}
	})

	t.Run("replaces changed retention window", func(t *testing.T) {
		specs := []mongo.IndexSpecification{
			indexSpec(t, serverIPHistoryTTLIndexName, observedAtAsc, int32Ptr(90*ipHistorySecondsPerDay)),
		}
		drop, create := planServerIPHistoryTTLIndex(specs, DefaultIPHistoryRetentionDays)
		if drop != serverIPHistoryTTLIndexName || !create {
			t.Fatalf("drop = %q create = %v, want drop of the stale index and create", drop, create)
		}
	})

	t.Run("replaces non-TTL index on observed_at", func(t *testing.T) {
		// A plain index on observed_at would block creating the TTL index and
		// silently disable retention, so it must be replaced.
		specs := []mongo.IndexSpecification{
			indexSpec(t, "by_observed_at", observedAtAsc, nil),
		}
		drop, create := planServerIPHistoryTTLIndex(specs, 0)
		if drop != "by_observed_at" || !create {
			t.Fatalf("drop = %q create = %v, want replacement", drop, create)
		}
	})

	t.Run("ignores unrelated indexes", func(t *testing.T) {
		specs := []mongo.IndexSpecification{
			indexSpec(t, "uniq_id", bson.D{{Key: "id", Value: 1}}, nil),
			indexSpec(t, "by_server_observed_at", bson.D{
				{Key: "server_id", Value: 1}, {Key: "observed_at", Value: -1},
			}, nil),
		}
		drop, create := planServerIPHistoryTTLIndex(specs, 0)
		if drop != "" || !create {
			t.Fatalf("drop = %q create = %v, want create without dropping compound indexes", drop, create)
		}
	})

	t.Run("changed window applies custom days", func(t *testing.T) {
		specs := []mongo.IndexSpecification{
			indexSpec(t, serverIPHistoryTTLIndexName, observedAtAsc, int32Ptr(defaultSeconds)),
		}
		drop, create := planServerIPHistoryTTLIndex(specs, 30)
		if drop != serverIPHistoryTTLIndexName || !create {
			t.Fatalf("drop = %q create = %v, want replacement for a 30-day window", drop, create)
		}
	})
}

func TestIndexHasSingleKey(t *testing.T) {
	single, err := bson.Marshal(bson.D{{Key: "observed_at", Value: 1}})
	if err != nil {
		t.Fatal(err)
	}
	compound, err := bson.Marshal(bson.D{
		{Key: "server_id", Value: 1}, {Key: "observed_at", Value: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !indexHasSingleKey(single, "observed_at") {
		t.Fatal("single observed_at index not recognised")
	}
	if indexHasSingleKey(compound, "observed_at") {
		t.Fatal("compound index must not be treated as the retention index")
	}
	if indexHasSingleKey(single, "server_id") {
		t.Fatal("wrong field must not match")
	}
	if indexHasSingleKey(bson.Raw{}, "observed_at") {
		t.Fatal("empty specification must not match")
	}
}

func TestServerIPHistoryRetentionIs365DaysByDefault(t *testing.T) {
	// The retention window is a product requirement: one year by default.
	if got := ResolveIPHistoryRetentionDays(0); got != 365 {
		t.Fatalf("default retention = %d days, want 365", got)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	cutoff := ServerIPHistoryRetentionCutoff(now, 0)
	if now.Sub(cutoff) != 365*24*time.Hour {
		t.Fatalf("default cutoff window = %v, want 365 days", now.Sub(cutoff))
	}
}
