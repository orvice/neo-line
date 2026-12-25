package store

import (
	"context"
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The MCP token Kubernetes-access primitives are exercised through the update
// documents they produce, matching how the other Mongo primitives in this package
// are tested: the local environment has no MongoDB instance, and the document is
// the contract the server executes.

// TestK8sAccessUpdateSetsPermissionAndClusters pins the successful shape.
func TestK8sAccessUpdateSetsPermissionAndClusters(t *testing.T) {
	update := buildK8sAccessUpdate("write", []string{"air", "tiger"})

	set, ok := update["$set"].(bson.M)
	if !ok {
		t.Fatalf("$set = %T, want bson.M", update["$set"])
	}
	if got := set["k8s_permission"]; got != "write" {
		t.Errorf("k8s_permission = %v, want write", got)
	}
	clusters, ok := set["allowed_clusters"].([]string)
	if !ok || len(clusters) != 2 || clusters[0] != "air" || clusters[1] != "tiger" {
		t.Errorf("allowed_clusters = %v", set["allowed_clusters"])
	}
	if _, unset := update["$unset"]; unset {
		t.Error("a non-empty allowlist must not be unset")
	}
}

// TestK8sAccessUpdateWithNoClustersUnsetsTheField proves an empty allowlist is
// removed rather than stored as an empty array, so it is indistinguishable from a
// historical document — both mean "no clusters".
func TestK8sAccessUpdateWithNoClustersUnsetsTheField(t *testing.T) {
	update := buildK8sAccessUpdate("none", nil)

	set, ok := update["$set"].(bson.M)
	if !ok {
		t.Fatalf("$set = %T", update["$set"])
	}
	if got := set["k8s_permission"]; got != "none" {
		t.Errorf("k8s_permission = %v, want none", got)
	}
	if _, present := set["allowed_clusters"]; present {
		t.Error("an empty allowlist must not be written into $set")
	}
	unset, ok := update["$unset"].(bson.M)
	if !ok {
		t.Fatalf("$unset = %T, want bson.M", update["$unset"])
	}
	if _, present := unset["allowed_clusters"]; !present {
		t.Error("an empty allowlist must unset allowed_clusters")
	}
}

// TestValidK8sPermissionIsAClosedSet proves an empty or unknown value can never be
// persisted, so a missing field cannot look like a deliberate grant.
func TestValidK8sPermissionIsAClosedSet(t *testing.T) {
	for _, value := range []string{"none", "read", "write"} {
		if !validMcpTokenK8sPermission(value) {
			t.Errorf("%q must be accepted", value)
		}
	}
	for _, value := range []string{"", " ", "None", "READ", "admin", "rw", "*"} {
		if validMcpTokenK8sPermission(value) {
			t.Errorf("%q must be rejected", value)
		}
	}
}

// TestUpdateMcpTokenK8sAccessRejectsInvalidPermission proves validation happens
// before any database call, so a bad value never reaches the server.
func TestUpdateMcpTokenK8sAccessRejectsInvalidPermission(t *testing.T) {
	// A nil MongoStore would panic if the method touched the collection, so a
	// clean sentinel here also proves no query was attempted.
	var s *MongoStore
	_, err := s.UpdateMcpTokenK8sAccess(context.Background(), "tok_1", "superuser", []string{"air"})
	if !errors.Is(err, ErrMcpTokenK8sPermissionInvalid) {
		t.Fatalf("update: %v, want ErrMcpTokenK8sPermissionInvalid", err)
	}
}

// TestMcpTokenK8sFieldsAreOmittedWhenEmpty proves the bson tags keep a token
// without a grant indistinguishable from a historical document.
func TestMcpTokenK8sFieldsAreOmittedWhenEmpty(t *testing.T) {
	raw, err := bson.Marshal(McpToken{ID: "tok_1", Name: "plain"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded bson.M
	if err := bson.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, present := decoded["k8s_permission"]; present {
		t.Error("an empty k8s_permission must not be persisted")
	}
	if _, present := decoded["allowed_clusters"]; present {
		t.Error("an empty allowed_clusters must not be persisted")
	}

	// A granted token does persist both fields.
	raw, err = bson.Marshal(McpToken{ID: "tok_2", Name: "granted", K8sPermission: "read", AllowedClusters: []string{"air"}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := bson.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := decoded["k8s_permission"]; got != "read" {
		t.Errorf("k8s_permission = %v", got)
	}
	if _, present := decoded["allowed_clusters"]; !present {
		t.Error("a granted allowlist must be persisted")
	}
}

// TestHistoricalMcpTokenDocumentDecodesToEmptyGrant proves a document written
// before the fields existed decodes with no grant, which the Kubernetes layer then
// maps to none.
func TestHistoricalMcpTokenDocumentDecodesToEmptyGrant(t *testing.T) {
	legacy := bson.M{
		"id":         "tok_legacy",
		"name":       "legacy",
		"token_hash": "abc",
		"prefix":     "mcp_legacy",
	}
	raw, err := bson.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var token McpToken
	if err := bson.Unmarshal(raw, &token); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if token.K8sPermission != "" {
		t.Errorf("legacy permission = %q, want empty", token.K8sPermission)
	}
	if len(token.AllowedClusters) != 0 {
		t.Errorf("legacy clusters = %v, want none", token.AllowedClusters)
	}
}

// TestK8sAccessUpdateReturnsTheUpdatedDocument is the B1 regression.
//
// The Mongo driver's FindOneAndUpdate returns the document as it was *before* the
// update unless SetReturnDocument(options.After) is passed. Without it the token's
// new permission and cluster list are written but the caller is handed the old
// ones, so CreateMcpToken reports k8s_permission "none" and
// UpdateMcpTokenK8sAccess reports the previous grant even though both succeeded.
//
// The option is asserted directly because this package's tests run without a live
// MongoDB; the option is the contract the driver executes.
func TestK8sAccessUpdateReturnsTheUpdatedDocument(t *testing.T) {
	builder := k8sAccessFindOneAndUpdateOptions()
	if builder == nil {
		t.Fatal("the update options must not be nil")
	}
	// The builder exposes its setters as a slice, so applying them to a zero value
	// is what the driver itself does before the call.
	opts := &options.FindOneAndUpdateOptions{}
	for _, apply := range builder.Opts {
		if err := apply(opts); err != nil {
			t.Fatalf("apply option: %v", err)
		}
	}
	if opts.ReturnDocument == nil {
		t.Fatal("ReturnDocument must be set; the driver defaults to returning the pre-update document")
	}
	if got := *opts.ReturnDocument; got != options.After {
		t.Fatalf("ReturnDocument = %v, want options.After; the caller would receive the pre-update token", got)
	}
}
