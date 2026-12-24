package store

import (
	bfredis "butterfly.orx.me/core/store/redis"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Database exposes the underlying MongoDB handle for feature packages that own
// their own collections and must not join the Store interface.
//
// It exists so out-of-tree feature modules (currently
// internal/grafanawebhook) can create their own isolated collections without
// widening the Store interface, which would raise the conflict surface with
// parallel feature branches. Callers must treat the handle as read-only
// topology: they may use it to reach their own collections, but must not
// reconfigure the client or touch collections owned by this package.
//
// Returns nil when the store was not initialised with a MongoDB client.
func (s *MongoStore) Database() *mongo.Database {
	if s == nil {
		return nil
	}
	return s.database
}

// RedisClient exposes the shared session Redis client for feature packages that
// need their own key namespace.
//
// Like Database, it exists to avoid widening the Store interface. Callers must
// use their own key prefix; the shared prefixes owned by this package are
// neo-line:cache: and neo-line:cert-dist:.
//
// Returns nil when no session client was configured.
func (s *MongoStore) RedisClient() *bfredis.Client {
	if s == nil {
		return nil
	}
	return s.sessionClient
}
