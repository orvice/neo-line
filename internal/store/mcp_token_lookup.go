package store

import (
	"context"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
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

var _ McpTokenIDResolver = (*MongoStore)(nil)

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
