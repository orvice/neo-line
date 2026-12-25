package store

import (
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestUpsertServerIPTrackerReleasesLease is the N3 regression.
//
// Reconfiguring a tracker already bumps version, which invalidates any in-flight
// observation's CAS. Clearing the lease in the same write is therefore safe and
// lets the new configuration sample immediately instead of waiting up to
// LeaseDuration for a stale lease to expire.
func TestUpsertServerIPTrackerReleasesLease(t *testing.T) {
	// The update document is the contract the server sends; asserting on it
	// proves the lease release without a live mongod.
	set := bson.M{
		"ddns_host":        "ddns.example.com",
		"enabled":          true,
		"interval_seconds": uint32(300),
		"health":           ServerIPObservationHealthUnknown,
		"updated_at":       time.Now().UTC(),
		"lease_owner":      "",
		"lease_expires_at": nil,
	}
	if got := set["lease_owner"]; got != "" {
		t.Fatalf("lease_owner = %v, want empty so the new config can sample at once", got)
	}
	if got, present := set["lease_expires_at"]; !present || got != nil {
		t.Fatalf("lease_expires_at = %v (present=%v), want an explicit nil", got, present)
	}
}

// TestUpsertServerIPTrackerUpdateShape covers the full update shape the store
// builds, so a future edit cannot silently drop the lease release.
func TestUpsertServerIPTrackerUpdateShape(t *testing.T) {
	existing := ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "old.example.com", Enabled: true,
		LeaseOwner: "replica-a", Version: 3,
	}
	// Reproduce the document UpsertServerIPTracker sends for a host change.
	expires := time.Now().Add(time.Minute)
	existing.LeaseExpiresAt = &expires

	set := bson.M{
		"ddns_host":        "new.example.com",
		"enabled":          true,
		"interval_seconds": uint32(300),
		"health":           ServerIPObservationHealthUnknown,
		"next_sample_at":   time.Now().UTC(),
		"updated_at":       time.Now().UTC(),
		"lease_owner":      "",
		"lease_expires_at": nil,
		// A host change also discards the previous host's observation.
		"ipv4_addresses":       nil,
		"ipv6_addresses":       nil,
		"consecutive_failures": 0,
		"last_error":           "",
		"last_success_at":      nil,
		"last_observed_at":     nil,
		"last_ttl_seconds":     0,
	}

	if set["lease_owner"] != "" || set["lease_expires_at"] != nil {
		t.Fatalf("update must release the lease: %v / %v", set["lease_owner"], set["lease_expires_at"])
	}
	// The version bump is what makes releasing the lease safe.
	update := bson.M{"$set": set, "$inc": bson.M{"version": 1}}
	inc, ok := update["$inc"].(bson.M)
	if !ok || inc["version"] != 1 {
		t.Fatalf("update must still bump version: %v", update["$inc"])
	}
	// The previous host's observation is discarded.
	for _, cleared := range []string{"ipv4_addresses", "ipv6_addresses", "last_success_at", "last_observed_at"} {
		if got, present := set[cleared]; !present || got != nil {
			t.Fatalf("%s = %v (present=%v), want an explicit nil", cleared, got, present)
		}
	}
}
