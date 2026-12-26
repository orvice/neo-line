package store_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/FishOps/internal/bootstrap"
	"github.com/orvice/FishOps/internal/grafanawebhook"
	"github.com/orvice/FishOps/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// testMongoURI returns the MongoDB URI the integration tests should use.
// FISHOPS_TEST_MONGO_URI is the current name; the pre-rename
// NEOLINE_TEST_MONGO_URI is still honoured so an existing CI or developer shell
// keeps running the real-MongoDB matrix instead of silently skipping it.
func testMongoURI() string {
	if uri := os.Getenv("FISHOPS_TEST_MONGO_URI"); uri != "" {
		return uri
	}
	return os.Getenv("NEOLINE_TEST_MONGO_URI")
}

// newAcceptanceStore connects to FISHOPS_TEST_MONGO_URI and returns a store over a
// throwaway database plus the raw database handle, so an end-to-end acceptance test
// can also read the webhook collections and audit logs.
//
// It exists in the external store_test package because that is the only place
// store.NewStoreForTest is visible: the acceptance matrix needs both the wide store
// and packages that themselves import store, which the internal package cannot
// provide without an import cycle.
func newAcceptanceStore(t *testing.T) (*store.MongoStore, *mongo.Database) {
	t.Helper()
	uri := testMongoURI()
	if uri == "" {
		t.Skip("FISHOPS_TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	db := client.Database("neoline_acceptance_" + strings.ReplaceAll(uuid.NewString(), "-", ""))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	st := store.NewStoreForTest(client, db)

	// Run the real startup index path, including the automation cursor's.
	if err := st.EnsureIPRotationIndexes(ctx); err != nil {
		t.Fatalf("ensure ip rotation indexes: %v", err)
	}
	if err := bootstrap.EnsureIPRotationPolicyIndexes(ctx, st); err != nil {
		t.Fatalf("ensure ip rotation policy indexes: %v", err)
	}
	if err := st.EnsureAuditIndexes(ctx); err != nil {
		t.Fatalf("ensure audit indexes: %v", err)
	}
	if err := st.EnsureNotifyGroupIndexes(ctx); err != nil {
		t.Fatalf("ensure notify group indexes: %v", err)
	}
	if err := st.EnsureServerIndexes(ctx); err != nil {
		t.Fatalf("ensure server indexes: %v", err)
	}
	// The webhook receiver owns its own collections; its indexes must exist too, or
	// the semantic deduplication the duplicate-delivery scenario asserts would rely
	// on an unindexed collection.
	if err := grafanawebhook.NewMongoStore(db).EnsureIndexes(ctx); err != nil {
		t.Fatalf("ensure webhook indexes: %v", err)
	}
	return st, db
}
