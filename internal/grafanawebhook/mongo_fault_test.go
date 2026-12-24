package grafanawebhook

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// TestMongoStoreFailClosedOnWriteError 用真实 MongoDB 制造写失败，验证
// “持久化失败绝不误报成功”。
//
// 手法：给 grafana_alert_episodes 加一条校验规则（validator），让所有
// 新写入被服务端拒绝。这样 InsertOne / FindOneAndUpdate 都会返回错误，
// 而事件集合仍可写——正好覆盖“事件已写入但周期推进失败”这一最危险的
// 中间态：处理器必须报错，且绝不通知。
func TestMongoStoreFailClosedOnWriteError(t *testing.T) {
	uri := mongoURI(t)
	store := newTestMongoStore(t, uri)
	ctx := context.Background()

	// 用 collMod 给已存在的 episodes 集合加校验规则，拒绝一切写入。
	installRejectAllValidator(t, store)

	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: testNow}),
		WithProcessorSink(sink),
	)

	result, err := processor.ProcessPayload(ctx, fixtureBody(t, "firing_server_id.json"))
	if err == nil {
		t.Fatal("ProcessPayload must fail when MongoDB rejects the episode write")
	}
	if !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("error = %v, want ErrStoreUnavailable", err)
	}
	if result.Accepted != 0 {
		t.Fatalf("accepted = %d, want 0", result.Accepted)
	}
	if result.Failed != 1 {
		t.Fatalf("failed = %d, want 1", result.Failed)
	}
	if result.OK() {
		t.Fatal("OK() must be false")
	}
	if sink.count() != 0 {
		t.Fatalf("sink = %d, want 0 (must never notify before persisting)", sink.count())
	}

	// 周期确实没有落地。
	if _, err := store.GetEpisode(ctx, EpisodeID("grafana-main", "fp-monitor-down-tw1", mustParseTime(t, "2026-12-24T10:00:00Z"))); !errors.Is(err, ErrEpisodeNotFound) {
		t.Fatalf("GetEpisode error = %v, want ErrEpisodeNotFound", err)
	}
}

// TestMongoStoreRecoversAfterWriteError 验证故障解除后重投能正常落库并
// 只通知一次，且二次重投幂等去重。
func TestMongoStoreRecoversAfterWriteError(t *testing.T) {
	uri := mongoURI(t)
	store := newTestMongoStore(t, uri)
	ctx := context.Background()

	// 先制造故障。
	installRejectAllValidator(t, store)
	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: testNow}),
		WithProcessorSink(sink),
	)
	body := fixtureBody(t, "firing_server_id.json")
	if _, err := processor.ProcessPayload(ctx, body); err == nil {
		t.Fatal("first attempt must fail")
	}
	if sink.count() != 0 {
		t.Fatalf("sink = %d, want 0", sink.count())
	}

	// 解除故障：清空校验规则。
	clearValidator(t, store)

	recovered, err := processor.ProcessPayload(ctx, body)
	if err != nil {
		t.Fatalf("recovery attempt: %v", err)
	}
	if recovered.Created != 1 {
		t.Fatalf("created = %d, want 1", recovered.Created)
	}
	if recovered.Notified != 1 || sink.count() != 1 {
		t.Fatalf("notified = %d, sink = %d, want 1", recovered.Notified, sink.count())
	}

	// 二次重投：幂等去重，不再通知。
	again, err := processor.ProcessPayload(ctx, body)
	if err != nil {
		t.Fatalf("repeat attempt: %v", err)
	}
	if again.Deduplicated != 1 {
		t.Fatalf("deduplicated = %d, want 1", again.Deduplicated)
	}
	if again.Notified != 0 || sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", sink.count())
	}
}

// TestMongoStoreUniqueIndexEnforcesDedup 验证事件集合的唯一索引真的生效：
// 手工重复插入同一 event_id / dedup_key 必须被拒绝。
func TestMongoStoreUniqueIndexEnforcesDedup(t *testing.T) {
	uri := mongoURI(t)
	store := newTestMongoStore(t, uri)
	ctx := context.Background()

	event := mustEvent(t, "firing", serverTW1, testNow)
	if _, err := store.ApplyEvent(ctx, event); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}
	// 直接向 events 集合重复插入同一 event_id。
	if _, err := store.events().InsertOne(ctx, event); err == nil {
		t.Fatal("duplicate event_id must be rejected by the unique index")
	} else if !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("duplicate insert error = %v, want a duplicate key error", err)
	}

	// dedup_key 的唯一索引同样必须生效：换一个 event_id 但复用 dedup_key。
	clone := event
	clone.EventID = event.EventID + "_clone"
	if _, err := store.events().InsertOne(ctx, clone); err == nil {
		t.Fatal("duplicate dedup_key must be rejected by the unique index")
	} else if !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("duplicate dedup_key error = %v, want a duplicate key error", err)
	}
}

// mustParseTime 解析 RFC3339 时间，供测试构造确定性标识。
func mustParseTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse time %q: %v", value, err)
	}
	return parsed
}

// installRejectAllValidator 给 episodes 集合安装一条永不满足的校验规则，
// 使所有新写入被 MongoDB 服务端拒绝。这是最接近真实“写入故障”的手段：
// 失败发生在存储引擎，而不是测试替身里。
func installRejectAllValidator(t *testing.T, store *MongoStore) {
	t.Helper()
	if err := store.db.RunCommand(t.Context(), bson.D{
		{Key: "collMod", Value: CollectionEpisodes},
		{Key: "validator", Value: bson.M{"episode_id": bson.M{"$eq": "__never__"}}},
		{Key: "validationLevel", Value: "strict"},
	}).Err(); err != nil {
		t.Fatalf("install validator: %v", err)
	}
}

// clearValidator 解除校验规则，模拟存储故障恢复。
func clearValidator(t *testing.T, store *MongoStore) {
	t.Helper()
	if err := store.db.RunCommand(t.Context(), bson.D{
		{Key: "collMod", Value: CollectionEpisodes},
		{Key: "validator", Value: bson.M{}},
	}).Err(); err != nil {
		t.Fatalf("clear validator: %v", err)
	}
}
