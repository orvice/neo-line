package sshjob

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// keyPrefix keeps the pre-rename spelling: changing it would strand in-flight
// SSH jobs recorded by the old replicas, and during a rolling upgrade the old and
// new replicas would not see each other's jobs.
const keyPrefix = "neo-line:ssh-job:"

// RedisStoreOptions tune retention. Zero values select the defaults.
type RedisStoreOptions struct {
	// Retention is how long a finished job's metadata and output are kept.
	Retention time.Duration
	// MaxOutputEntries bounds the approximate length of one output stream.
	MaxOutputEntries int64
	// RunningTTL is the safety TTL applied to output of a running job so a
	// crashed owner cannot leave keys behind forever. It must exceed the
	// longest allowed job timeout plus Retention.
	RunningTTL time.Duration
}

// RedisStore implements [Store] on Redis using the key layout documented in
// the FishOps feature docs.
type RedisStore struct {
	rdb  redis.UniversalClient
	opts RedisStoreOptions
}

// NewRedisStore wraps an existing Redis client.
func NewRedisStore(rdb redis.UniversalClient, opts RedisStoreOptions) *RedisStore {
	if opts.Retention <= 0 {
		opts.Retention = DefaultConfig().RetentionTTL
	}
	if opts.MaxOutputEntries <= 0 {
		opts.MaxOutputEntries = 50000
	}
	if opts.RunningTTL <= 0 {
		opts.RunningTTL = DefaultConfig().MaxTimeout + opts.Retention
	}
	return &RedisStore{rdb: rdb, opts: opts}
}

func metaKey(id string) string            { return keyPrefix + id + ":meta" }
func outKey(id string) string             { return keyPrefix + id + ":out" }
func ctrlChannel(id string) string        { return keyPrefix + id + ":ctrl" }
func activeKey(server string) string      { return keyPrefix + "active:" + server }
func serverIndexKey(server string) string { return keyPrefix + "server:" + server + ":index" }

const globalIndexKey = keyPrefix + "index"

var createScript = redis.NewScript(`
if redis.call('HLEN', KEYS[2]) >= tonumber(ARGV[1]) then return 0 end
redis.call('HSET', KEYS[1], unpack(ARGV, 6))
redis.call('HSET', KEYS[2], ARGV[2], ARGV[3])
redis.call('EXPIRE', KEYS[1], ARGV[4])
redis.call('ZADD', KEYS[3], ARGV[3], ARGV[2])
redis.call('ZADD', KEYS[4], ARGV[3], ARGV[2])
redis.call('ZREMRANGEBYSCORE', KEYS[3], '-inf', ARGV[5])
redis.call('ZREMRANGEBYSCORE', KEYS[4], '-inf', ARGV[5])
return 1
`)

var finishScript = redis.NewScript(`
if redis.call('HGET', KEYS[1], 'status') ~= 'running' then return 0 end
redis.call('HSET', KEYS[1], unpack(ARGV, 4))
redis.call('HDEL', KEYS[3], ARGV[1])
redis.call('XADD', KEYS[2], 'MAXLEN', '~', ARGV[3], '*', 'stream', 'ctl', 'data', 'done')
redis.call('EXPIRE', KEYS[1], ARGV[2])
redis.call('EXPIRE', KEYS[2], ARGV[2])
return 1
`)

// heartbeat returns -1 when the job is not running, 1 when a cancel is
// pending, 0 otherwise.
var heartbeatScript = redis.NewScript(`
if redis.call('HGET', KEYS[1], 'status') ~= 'running' then return -1 end
redis.call('HSET', KEYS[1], unpack(ARGV))
if redis.call('HGET', KEYS[1], 'cancel_requested') == '1' then return 1 end
return 0
`)

var cancelScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
if redis.call('HGET', KEYS[1], 'status') == 'running' then
  redis.call('HSET', KEYS[1], 'cancel_requested', '1')
end
return 1
`)

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func metaFields(m Meta) []any {
	return []any{
		"job_id", m.JobID,
		"server_id", m.ServerID,
		"host", m.Host,
		"command", m.Command,
		"status", string(m.Status),
		"exit_code", strconv.Itoa(m.ExitCode),
		"error", m.Error,
		"owner_instance", m.OwnerInstance,
		"created_at", fmtTime(m.CreatedAt),
		"started_at", fmtTime(m.StartedAt),
		"finished_at", fmtTime(m.FinishedAt),
		"heartbeat_at", fmtTime(m.HeartbeatAt),
		"timeout_seconds", strconv.Itoa(m.TimeoutSeconds),
		"stdout_bytes", strconv.FormatInt(m.StdoutBytes, 10),
		"stderr_bytes", strconv.FormatInt(m.StderrBytes, 10),
		"truncated", boolStr(m.Truncated),
		"cancel_requested", boolStr(m.CancelRequested),
	}
}

func metaFromHash(h map[string]string) Meta {
	atoi := func(s string) int { n, _ := strconv.Atoi(s); return n }
	atoi64 := func(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
	return Meta{
		JobID:           h["job_id"],
		ServerID:        h["server_id"],
		Host:            h["host"],
		Command:         h["command"],
		Status:          Status(h["status"]),
		ExitCode:        atoi(h["exit_code"]),
		Error:           h["error"],
		OwnerInstance:   h["owner_instance"],
		CreatedAt:       parseTime(h["created_at"]),
		StartedAt:       parseTime(h["started_at"]),
		FinishedAt:      parseTime(h["finished_at"]),
		HeartbeatAt:     parseTime(h["heartbeat_at"]),
		TimeoutSeconds:  atoi(h["timeout_seconds"]),
		StdoutBytes:     atoi64(h["stdout_bytes"]),
		StderrBytes:     atoi64(h["stderr_bytes"]),
		Truncated:       h["truncated"] == "1",
		CancelRequested: h["cancel_requested"] == "1",
	}
}

func score(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

func (s *RedisStore) Create(ctx context.Context, meta Meta, maxActive int) error {
	meta.Status = StatusRunning
	ttl := time.Duration(meta.TimeoutSeconds)*time.Second + s.opts.Retention
	cutoff := meta.CreatedAt.Add(-(s.opts.RunningTTL + s.opts.Retention))
	args := []any{maxActive, meta.JobID, score(meta.CreatedAt), int64(ttl / time.Second), score(cutoff)}
	args = append(args, metaFields(meta)...)
	n, err := createScript.Run(ctx, s.rdb,
		[]string{metaKey(meta.JobID), activeKey(meta.ServerID), globalIndexKey, serverIndexKey(meta.ServerID)},
		args...).Int()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrTooManyJobs
	}
	return nil
}

func (s *RedisStore) GetMeta(ctx context.Context, jobID string) (Meta, error) {
	h, err := s.rdb.HGetAll(ctx, metaKey(jobID)).Result()
	if err != nil {
		return Meta{}, err
	}
	if len(h) == 0 {
		return Meta{}, ErrNotFound
	}
	return metaFromHash(h), nil
}

func (s *RedisStore) AppendOutput(ctx context.Context, jobID, stream string, data []byte) error {
	pipe := s.rdb.Pipeline()
	pipe.XAdd(ctx, &redis.XAddArgs{
		Stream: outKey(jobID),
		MaxLen: s.opts.MaxOutputEntries,
		Approx: true,
		Values: map[string]any{"stream": stream, "data": data},
	})
	pipe.Expire(ctx, outKey(jobID), s.opts.RunningTTL)
	_, err := pipe.Exec(ctx)
	return err
}

func (s *RedisStore) ReadOutput(ctx context.Context, jobID, cursor string, limit int, wait time.Duration) ([]Entry, bool, error) {
	if limit <= 0 {
		limit = 1
	}
	if cursor == "" {
		cursor = "0-0"
	}
	block := time.Duration(-1)
	if wait > 0 {
		block = wait
		if block < time.Millisecond {
			block = time.Millisecond
		}
	}
	streams, err := s.rdb.XRead(ctx, &redis.XReadArgs{
		Streams: []string{outKey(jobID), cursor},
		Count:   int64(limit + 1),
		Block:   block,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var out []Entry
	more := false
	for _, st := range streams {
		for _, msg := range st.Messages {
			if len(out) == limit {
				more = true
				break
			}
			e := Entry{ID: msg.ID}
			if v, ok := msg.Values["stream"].(string); ok {
				e.Stream = v
			}
			switch v := msg.Values["data"].(type) {
			case string:
				e.Data = []byte(v)
			case []byte:
				e.Data = v
			}
			out = append(out, e)
		}
	}
	return out, more, nil
}

func (s *RedisStore) Finish(ctx context.Context, jobID string, final Final) (bool, error) {
	serverID, err := s.rdb.HGet(ctx, metaKey(jobID), "server_id").Result()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	args := []any{
		jobID, int64(s.opts.Retention / time.Second), s.opts.MaxOutputEntries,
		"status", string(final.Status),
		"exit_code", strconv.Itoa(final.ExitCode),
		"error", final.Error,
		"finished_at", fmtTime(final.FinishedAt),
		"stdout_bytes", strconv.FormatInt(final.StdoutBytes, 10),
		"stderr_bytes", strconv.FormatInt(final.StderrBytes, 10),
		"truncated", boolStr(final.Truncated),
	}
	n, err := finishScript.Run(ctx, s.rdb,
		[]string{metaKey(jobID), outKey(jobID), activeKey(serverID)}, args...).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (s *RedisStore) Heartbeat(ctx context.Context, jobID string, at time.Time, c Counters) (HeartbeatState, error) {
	n, err := heartbeatScript.Run(ctx, s.rdb, []string{metaKey(jobID)},
		"heartbeat_at", fmtTime(at),
		"stdout_bytes", strconv.FormatInt(c.StdoutBytes, 10),
		"stderr_bytes", strconv.FormatInt(c.StderrBytes, 10),
		"truncated", boolStr(c.Truncated),
	).Int()
	if err != nil {
		return HeartbeatOK, err
	}
	switch n {
	case -1:
		return HeartbeatGone, nil
	case 1:
		return HeartbeatCancel, nil
	}
	return HeartbeatOK, nil
}

func (s *RedisStore) RequestCancel(ctx context.Context, jobID string) (bool, error) {
	n, err := cancelScript.Run(ctx, s.rdb, []string{metaKey(jobID)}).Int()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if err := s.rdb.Publish(ctx, ctrlChannel(jobID), "cancel").Err(); err != nil {
		return true, err
	}
	return true, nil
}

func (s *RedisStore) SubscribeCancel(ctx context.Context, jobID string) (<-chan struct{}, func(), error) {
	ps := s.rdb.Subscribe(ctx, ctrlChannel(jobID))
	// Wait for the server's subscription confirmation so no cancel published
	// after this call returns can be missed.
	if _, err := ps.Receive(ctx); err != nil {
		_ = ps.Close()
		return nil, nil, err
	}
	out := make(chan struct{}, 1)
	go func() {
		for msg := range ps.Channel() {
			if msg.Payload == "cancel" {
				select {
				case out <- struct{}{}:
				default:
				}
			}
		}
	}()
	return out, func() { _ = ps.Close() }, nil
}

func (s *RedisStore) ActiveJobs(ctx context.Context, serverID string) ([]string, error) {
	ids, err := s.rdb.HKeys(ctx, activeKey(serverID)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return ids, err
}

func (s *RedisStore) ReleaseActive(ctx context.Context, serverID, jobID string) error {
	return s.rdb.HDel(ctx, activeKey(serverID), jobID).Err()
}

func (s *RedisStore) ListIDs(ctx context.Context, serverID string, offset, count int) ([]string, error) {
	key := globalIndexKey
	if serverID != "" {
		key = serverIndexKey(serverID)
	}
	ids, err := s.rdb.ZRevRange(ctx, key, int64(offset), int64(offset+count-1)).Result()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	pipe := s.rdb.Pipeline()
	exists := make([]*redis.IntCmd, len(ids))
	for i, id := range ids {
		exists[i] = pipe.Exists(ctx, metaKey(id))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	live := make([]string, 0, len(ids))
	var stale []any
	for i, id := range ids {
		if exists[i].Val() == 0 {
			stale = append(stale, id)
			continue
		}
		live = append(live, id)
	}
	if len(stale) > 0 {
		// Lazy cleanup of expired members; best effort.
		_ = s.rdb.ZRem(ctx, key, stale...).Err()
		if serverID != "" {
			_ = s.rdb.ZRem(ctx, globalIndexKey, stale...).Err()
		}
	}
	return live, nil
}
