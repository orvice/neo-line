package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The in-memory cluster store's behaviour is part of the test contract: every
// other package's tests drive the cluster manager through it, so a divergence from
// MongoStore would make those tests assert the wrong thing.

// TestMemoryKubernetesClusterStoreLifecycle covers create, read, update, verify
// and delete through the wrapper the production wiring uses.
func TestMemoryKubernetesClusterStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	mem := storetest.NewMemory()
	wrapped := store.WithStatusViewInvalidation(mem)

	clusters, ok := store.KubernetesClusterStoreOf(wrapped)
	if !ok {
		t.Fatal("the wrapper must expose the cluster store")
	}

	created, err := clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		ServerHost: "https://air.example.test:6443", Kubeconfig: "MARKER-document",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Error("create must stamp the timestamps")
	}

	fetched, err := clusters.GetKubernetesCluster(ctx, "air")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if fetched.Kubeconfig != "MARKER-document" {
		t.Error("the store must keep the credential so the manager can rebuild the client")
	}

	// A duplicate id is reported as the sentinel, never a silent overwrite.
	if _, err := clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{ID: "air", Name: "Again"}); !errors.Is(err, store.ErrKubernetesClusterIDTaken) {
		t.Fatalf("duplicate create = %v, want ErrKubernetesClusterIDTaken", err)
	}

	// Update replaces the record and preserves the creation time.
	updated, err := clusters.UpdateKubernetesCluster(ctx, "air", store.KubernetesCluster{
		ID: "air", Name: "Air renamed", AuthType: store.KubernetesAuthKubeconfig, Enabled: false,
		ServerHost: "https://air.example.test:6443", Kubeconfig: "MARKER-rotated",
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.CreatedAt != created.CreatedAt {
		t.Error("update must preserve the creation time")
	}
	if updated.Name != "Air renamed" || updated.Enabled {
		t.Errorf("update = %+v", updated)
	}
	if updated.Kubeconfig != "MARKER-rotated" {
		t.Error("update must replace the credential")
	}

	// A verification stamp is recorded without touching the credential.
	verifiedAt := time.Now().UTC().Truncate(time.Second)
	if err := clusters.TouchKubernetesClusterVerifiedAt(ctx, "air", verifiedAt); err != nil {
		t.Fatalf("touch: %v", err)
	}
	touched, err := clusters.GetKubernetesCluster(ctx, "air")
	if err != nil {
		t.Fatalf("get after touch: %v", err)
	}
	if touched.LastVerifiedAt == nil || !touched.LastVerifiedAt.Equal(verifiedAt) {
		t.Errorf("last_verified_at = %v, want %v", touched.LastVerifiedAt, verifiedAt)
	}
	if touched.Kubeconfig != "MARKER-rotated" {
		t.Error("a verification stamp must not disturb the credential")
	}

	// Listing returns the record.
	listed, _, err := clusters.ListKubernetesClusters(ctx, 50, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "air" {
		t.Errorf("listed = %+v", listed)
	}

	// Delete removes it, and a second delete reports not-found.
	if err := clusters.DeleteKubernetesCluster(ctx, "air"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := clusters.DeleteKubernetesCluster(ctx, "air"); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Errorf("second delete = %v, want mongo.ErrNoDocuments", err)
	}
	if _, err := clusters.GetKubernetesCluster(ctx, "air"); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Errorf("get after delete = %v, want mongo.ErrNoDocuments", err)
	}
}

// TestMemoryKubernetesClusterStoreRequiresIdentity mirrors the MongoStore rule, so
// a test that forgets a name fails the same way in both backends.
func TestMemoryKubernetesClusterStoreRequiresIdentity(t *testing.T) {
	ctx := context.Background()
	clusters := storetest.NewMemory().KubernetesClusters()

	if _, err := clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{Name: "Air"}); !errors.Is(err, store.ErrKubernetesClusterIDRequired) {
		t.Errorf("missing id = %v, want ErrKubernetesClusterIDRequired", err)
	}
	if _, err := clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{ID: "air"}); !errors.Is(err, store.ErrKubernetesClusterNameRequired) {
		t.Errorf("missing name = %v, want ErrKubernetesClusterNameRequired", err)
	}
	if err := clusters.TouchKubernetesClusterVerifiedAt(ctx, "nope", time.Now()); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Errorf("touch unknown = %v, want mongo.ErrNoDocuments", err)
	}
}
