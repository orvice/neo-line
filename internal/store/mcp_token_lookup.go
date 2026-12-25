package store

import (
	"context"
	"errors"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// McpTokenIDResolver resolves a plaintext MCP token to the stored token id.
//
// It is a narrow optional capability rather than a Store method: the MCP
// authorization layer discovers it by type assertion, so unrelated backends and
// storetest.Memory need no change. Callers must treat a missing resolver as
// "no identity", which denies any operation that needs per-token authorization.
type McpTokenIDResolver interface {
	ResolveMcpTokenID(ctx context.Context, plaintext string) (string, error)
}

// McpTokenIdentityResolver resolves a plaintext MCP token to its stored record,
// so the Kubernetes authorization layer can read the token's k8s_permission and
// allowed_clusters without a second lookup and without ever seeing the secret
// again.
//
// Like McpTokenIDResolver this is an optional capability. A backend that does
// not implement it yields no identity, and the Kubernetes surface therefore
// denies the caller: fail-closed by construction rather than by convention.
type McpTokenIdentityResolver interface {
	ResolveMcpTokenIdentity(ctx context.Context, plaintext string) (McpToken, error)
}

var (
	_ McpTokenIDResolver       = (*MongoStore)(nil)
	_ McpTokenIdentityResolver = (*MongoStore)(nil)
)

// ResolveMcpTokenID returns the stored token id whose hash matches plaintext.
//
// It is the identity half of ValidateMcpToken: authentication already proved the
// token is live, and this maps it to the id that per-token authorizations (such
// as server_ip_refresh_grants) are keyed by. An unknown token reports
// mongo.ErrNoDocuments and never invents an identity.
func (s *MongoStore) ResolveMcpTokenID(ctx context.Context, plaintext string) (string, error) {
	if plaintext == "" {
		return "", mongo.ErrNoDocuments
	}
	var token McpToken
	err := s.mcpTokens().FindOne(ctx, bson.M{"token_hash": hashMcpToken(plaintext)}).Decode(&token)
	if err != nil {
		return "", err
	}
	return token.ID, nil
}

// ResolveMcpTokenIdentity returns the stored token record whose hash matches
// plaintext. The record never contains the plaintext secret, so it is safe to
// carry into authorization and audit code.
//
// A token document written before k8s_permission existed decodes with an empty
// value, which the Kubernetes layer treats as none. That mapping is deliberately
// left to the caller (k8s.McpTokenPermission) so this layer stays a plain read.
func (s *MongoStore) ResolveMcpTokenIdentity(ctx context.Context, plaintext string) (McpToken, error) {
	if plaintext == "" {
		return McpToken{}, mongo.ErrNoDocuments
	}
	var token McpToken
	err := s.mcpTokens().FindOne(ctx, bson.M{"token_hash": hashMcpToken(plaintext)}).Decode(&token)
	if err != nil {
		return McpToken{}, err
	}
	return token, nil
}

// ErrMcpTokenK8sPermissionInvalid reports a Kubernetes permission value the
// store refuses to persist.
var ErrMcpTokenK8sPermissionInvalid = errors.New("invalid kubernetes permission for mcp token")

// validMcpTokenK8sPermission is the closed set of persisted values. An empty
// string is rejected on write: a caller granting access must say what it grants,
// so a missing field can never look like a deliberate grant.
func validMcpTokenK8sPermission(value string) bool {
	switch value {
	case "none", "read", "write":
		return true
	default:
		return false
	}
}

// UpdateMcpTokenK8sAccess sets a token's Kubernetes permission and cluster
// allowlist. Both are replaced together: granting a permission while leaving a
// stale cluster list, or vice versa, would leave the token in a state an operator
// did not intend.
//
// permission must be one of none/read/write. clusters is trimmed and
// de-duplicated; an empty list is stored as "no clusters", never as a wildcard.
func (s *MongoStore) UpdateMcpTokenK8sAccess(ctx context.Context, id, permission string, clusters []string) (McpToken, error) {
	permission = strings.ToLower(strings.TrimSpace(permission))
	if !validMcpTokenK8sPermission(permission) {
		return McpToken{}, ErrMcpTokenK8sPermissionInvalid
	}
	normalized := make([]string, 0, len(clusters))
	seen := make(map[string]struct{}, len(clusters))
	for _, c := range clusters {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		normalized = append(normalized, c)
	}

	res := s.mcpTokens().FindOneAndUpdate(
		ctx,
		bson.M{"id": id},
		buildK8sAccessUpdate(permission, normalized),
		k8sAccessFindOneAndUpdateOptions(),
	)
	if err := res.Err(); err != nil {
		if IsNotFound(err) {
			return McpToken{}, ErrMcpTokenNotFound
		}
		return McpToken{}, err
	}
	var token McpToken
	if err := res.Decode(&token); err != nil {
		return McpToken{}, err
	}
	return token, nil
}

// k8sAccessFindOneAndUpdateOptions returns the driver options for the token
// Kubernetes-access update.
//
// SetReturnDocument(options.After) is required, not cosmetic: the driver defaults
// to returning the document as it was *before* the update, so without it the
// caller receives the token's previous permission and cluster list even though the
// database was updated. Every other FindOneAndUpdate in this package sets it for
// the same reason.
//
// It is a named function so a unit test can assert the option directly, which is
// the only way to catch this without a live MongoDB.
func k8sAccessFindOneAndUpdateOptions() *options.FindOneAndUpdateOptionsBuilder {
	return options.FindOneAndUpdate().SetReturnDocument(options.After)
}

// buildK8sAccessUpdate builds the $set/$unset pair. An empty allowlist is unset
// rather than stored as an empty array so a later read cannot distinguish it from
// a historical document — both mean "no clusters", which is the safe reading.
func buildK8sAccessUpdate(permission string, clusters []string) bson.M {
	set := bson.M{"k8s_permission": permission}
	update := bson.M{"$set": set}
	if len(clusters) == 0 {
		update["$unset"] = bson.M{"allowed_clusters": ""}
		return update
	}
	set["allowed_clusters"] = clusters
	return update
}
