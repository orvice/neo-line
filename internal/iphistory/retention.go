package iphistory

import (
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// Retention is the history retention window. MongoDB enforces it with a TTL
// index on observed_at, and this type carries the same window into the runtime
// so operators and tests read one number.
//
// Expiry never removes the tracker document: the last valid observation stays
// available after its history rows expire.
type Retention struct {
	// Days is the retention window. Zero or negative keeps
	// store.DefaultIPHistoryRetentionDays (365 days).
	Days int
}

// DaysOrDefault returns the effective retention in days.
func (r Retention) DaysOrDefault() int {
	return store.ResolveIPHistoryRetentionDays(r.Days)
}

// Cutoff returns the oldest observed_at a history row may carry. Rows strictly
// before it are expired, matching the TTL index window exactly.
func (r Retention) Cutoff(now time.Time) time.Time {
	return store.ServerIPHistoryRetentionCutoff(now, r.Days)
}

// Expired reports whether a row observed at observedAt has fallen outside the
// retention window at now.
func (r Retention) Expired(observedAt, now time.Time) bool {
	return observedAt.Before(r.Cutoff(now))
}
