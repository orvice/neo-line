package store

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// cacheKeyPrefix namespaces ephemeral cache entries in the shared Redis instance.
// It keeps the pre-rename spelling: changing it would orphan the live status-page
// cache, and during a rolling upgrade the old and new replicas would each write
// their own namespace instead of sharing one.
const cacheKeyPrefix = "neo-line:cache:"

// CacheGet returns the raw bytes stored under key. found is false on a cache miss
// (including when Redis is unreachable), so callers can transparently fall back to
// the source of truth instead of failing the request.
func (s *MongoStore) CacheGet(ctx context.Context, key string) ([]byte, bool, error) {
	data, err := s.sessionClient.Get(ctx, cacheKeyPrefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// CacheSet stores data under key with a TTL. A non-nil error is advisory; callers
// treat caching as best-effort and never block on it.
func (s *MongoStore) CacheSet(ctx context.Context, key string, data []byte, ttl time.Duration) error {
	return s.sessionClient.Set(ctx, cacheKeyPrefix+key, data, ttl).Err()
}

// CacheIncr atomically increments the integer stored under key (creating it at
// 1) and returns the new value. It backs cache version counters: bumping the
// counter orphans every entry keyed by the previous version at once.
func (s *MongoStore) CacheIncr(ctx context.Context, key string) (int64, error) {
	return s.sessionClient.Incr(ctx, cacheKeyPrefix+key).Result()
}
