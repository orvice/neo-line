// Package bootstrap wires DDNS IP tracking runtime components for the
// neo-line server entrypoint.
package bootstrap

import (
	"context"
	"fmt"

	"github.com/orvice/neo-line/internal/store"
)

// EnsureServerIPHistoryIndexes creates the MongoDB indexes backing DDNS IP
// tracking, including the retention TTL index on server_ip_history. Zero
// retentionDays keeps the default retention window.
func EnsureServerIPHistoryIndexes(ctx context.Context, mongoStore *store.MongoStore, retentionDays int) error {
	if err := mongoStore.EnsureServerIPHistoryIndexes(ctx, retentionDays); err != nil {
		return fmt.Errorf("ensure server ip history indexes: %w", err)
	}
	return nil
}
