package store

import (
	"strings"
	"testing"
)

// The repository was renamed neo-line -> FishOps. The identifiers below are
// published or persisted contracts, so they must keep their old spelling: a
// well-meaning "finish the rename" change to any of them silently breaks a live
// deployment (lost sessions, an orphaned database, a renamed Prometheus series,
// rejected RPC calls, or a second admin account). This test is the tripwire.
func TestRenameRetainsPublishedIdentifiers(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
		why  string
	}{
		{
			name: "default site name",
			got:  DefaultSiteName,
			want: "FishOps",
			why:  "this one is the product name and must follow the rename",
		},
		{
			name: "mongo database",
			got:  DefaultDatabaseName,
			want: "neo_line",
			why:  "changing it points the service at an empty database",
		},
		{
			name: "session key prefix",
			got:  sessionKeyPrefix,
			want: "neo-line:session:",
			why:  "changing it logs every user out and splits sessions across replicas",
		},
		{
			name: "cache key prefix",
			got:  cacheKeyPrefix,
			want: "neo-line:cache:",
			why:  "changing it orphans the status-page cache",
		},
		{
			name: "cert distribution rate limit prefix",
			got:  certDistributionRateLimitPrefix,
			want: "neo-line:cert-dist:",
			why:  "changing it resets live rate-limit counters",
		},
		{
			name: "certificate access token prefix",
			got:  certAccessTokenSecretPrefix,
			want: "nlct_",
			why:  "already-issued server tokens stop resolving",
		},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q: %s", tc.name, tc.got, tc.want, tc.why)
		}
	}
}

// TestDefaultSiteNameIsTheOnlyRenamedDefault makes the intent explicit: exactly
// one store-level default follows the product rename, and it is the display
// name. Everything else is a contract.
func TestDefaultSiteNameIsTheOnlyRenamedDefault(t *testing.T) {
	if !strings.Contains(DefaultSiteName, "FishOps") {
		t.Fatalf("DefaultSiteName = %q, want the new product name", DefaultSiteName)
	}
	if strings.Contains(DefaultDatabaseName, "fishops") {
		t.Fatalf("the MongoDB database name must not follow the product rename, got %q", DefaultDatabaseName)
	}
	for name, value := range map[string]string{
		"session":             sessionKeyPrefix,
		"cache":               cacheKeyPrefix,
		"cert-dist ratelimit": certDistributionRateLimitPrefix,
		"cert access token":   certAccessTokenSecretPrefix,
	} {
		if strings.Contains(strings.ToLower(value), "fishops") {
			t.Fatalf("%s prefix %q must keep the pre-rename spelling", name, value)
		}
	}
}
