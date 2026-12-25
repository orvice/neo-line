package grafanawebhook

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// TestHTTPEndToEndAgainstMongo 在真实 MongoDB 上跑完整 HTTP 路径，
// 并回读 audit_logs 验证脱敏。
func TestHTTPEndToEndAgainstMongo(t *testing.T) {
	uri := mongoURI(t)
	gin.SetMode(gin.TestMode)

	store := newTestMongoStore(t, uri)
	db := store.db
	ctx := context.Background()

	if _, err := store.UpsertServerMapping(ctx, ServerMapping{
		LabelKey:   "node",
		LabelValue: "tw1",
		ServerID:   serverTW1,
	}); err != nil {
		t.Fatalf("UpsertServerMapping: %v", err)
	}

	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: testNow}),
		WithProcessorSink(sink),
	)
	metrics, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	auth := NewAuthenticator(AuthenticatorConfig{BearerToken: "s3cret-token"}).
		WithClock(func() time.Time { return testNow })

	handler := NewHandler(HandlerConfig{
		Auth:      auth,
		Processor: processor,
		Metrics:   metrics,
		Audit:     NewStoreAuditSink(NewMongoAuditWriter(db), tokenDisplayPrefix("s3cret-token")),
		Clock:     fixedClock{t: testNow},
	})
	engine := gin.New()
	engine.POST(WebhookPath, handler.Handle)

	send := func(body []byte, authorize bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(string(body)))
		req.RemoteAddr = "203.0.113.7:12345"
		if authorize {
			req.Header.Set("Authorization", "Bearer s3cret-token")
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		return recorder
	}

	// 1. 合法 firing 经 node 别名映射落库。
	if recorder := send(fixtureBody(t, "firing_node_alias.json"), true); recorder.Code != http.StatusAccepted {
		t.Fatalf("firing status = %d, want 202; body=%s", recorder.Code, recorder.Body.String())
	}
	if sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", sink.count())
	}

	// 2. 重复投递：语义去重，不重复通知。
	before := sink.count()
	if recorder := send(fixtureBody(t, "firing_node_alias.json"), true); recorder.Code != http.StatusAccepted {
		t.Fatalf("duplicate status = %d, want 202", recorder.Code)
	}
	if sink.count() != before {
		t.Fatal("duplicate delivery must not notify again")
	}

	// 3. 未授权请求：401 且不落库。
	if recorder := send(fixtureBody(t, "firing_server_id.json"), false); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want 401", recorder.Code)
	}

	// 4. 无数据与采集错误：落库但不通知，且绝不成为 firing。
	for _, fixture := range []string{"no_data_datasource.json", "collection_error_datasource.json"} {
		if recorder := send(fixtureBody(t, fixture), true); recorder.Code != http.StatusAccepted {
			t.Fatalf("%s status = %d, want 202", fixture, recorder.Code)
		}
	}
	if sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (only the metric firing notified)", sink.count())
	}

	// 5. audit_logs 必须有记录，且不含任何密钥或原始载荷。
	audits := readAuditDocs(t, db, 50)
	if len(audits) < 4 {
		t.Fatalf("audit docs = %d, want >= 4", len(audits))
	}
	rendered := renderAuditDocs(audits)
	for _, forbidden := range []string{
		"s3cret-token",
		"Bearer ",
		"tok_live_abcdef123456",
		"super-secret-token-value",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("audit leaked %q", forbidden)
		}
	}
	// source 必须是稳定值，供运维筛选。
	for _, doc := range audits {
		if doc["source"] != AuditSource {
			t.Fatalf("audit source = %v, want %q", doc["source"], AuditSource)
		}
	}

	// 6. 4 个集合确实有数据，且只读查询可用。
	active, _, err := store.ListActiveAlerts(ctx, ActiveAlertFilter{}, 0, "")
	if err != nil {
		t.Fatalf("ListActiveAlerts: %v", err)
	}
	// 别名 firing 是活动态；无数据/采集错误也是活动态。
	if len(active) != 3 {
		t.Fatalf("active episodes = %d, want 3", len(active))
	}
	for _, episode := range active {
		if episode.State == StateResolved {
			t.Fatalf("ListActiveAlerts returned resolved episode %q", episode.EpisodeID)
		}
	}
}

// TestHTTPMongoFailClosedEndToEnd 在真实 MongoDB 上验证写失败 → 503 → 恢复。
func TestHTTPMongoFailClosedEndToEnd(t *testing.T) {
	uri := mongoURI(t)
	gin.SetMode(gin.TestMode)

	store := newTestMongoStore(t, uri)
	db := store.db
	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: testNow}),
		WithProcessorSink(sink),
	)
	metrics, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	handler := NewHandler(HandlerConfig{
		Auth:      NewAuthenticator(AuthenticatorConfig{BearerToken: "s3cret-token"}).WithClock(func() time.Time { return testNow }),
		Processor: processor,
		Metrics:   metrics,
		Clock:     fixedClock{t: testNow},
	})
	engine := gin.New()
	engine.POST(WebhookPath, handler.Handle)
	body := fixtureBody(t, "firing_server_id.json")

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer s3cret-token")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		return recorder
	}

	// 制造真实的存储层写失败。
	installRejectAllValidator(t, store)
	failed := send()
	if failed.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 on store failure; body=%s", failed.Code, failed.Body.String())
	}
	if sink.count() != 0 {
		t.Fatalf("sink = %d, want 0", sink.count())
	}

	// 恢复后重投：精确通知一次。
	clearValidator(t, store)
	recovered := send()
	if recovered.Code != http.StatusAccepted {
		t.Fatalf("recovery status = %d, want 202; body=%s", recovered.Code, recovered.Body.String())
	}
	if sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", sink.count())
	}

	// 再次重投：幂等去重，不再通知。
	again := send()
	if again.Code != http.StatusAccepted {
		t.Fatalf("repeat status = %d, want 202", again.Code)
	}
	if sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (dedup must not notify again)", sink.count())
	}

	_ = db
}

// readAuditDocs 从 audit_logs 回读文档。
func readAuditDocs(t *testing.T, db *mongo.Database, limit int64) []map[string]any {
	t.Helper()
	ctx := t.Context()
	cursor, err := db.Collection(AuditCollection).Find(ctx, bson.M{},
		options.Find().SetSort(bson.D{{Key: "occurred_at", Value: -1}}).SetLimit(limit))
	if err != nil {
		t.Fatalf("find audit logs: %v", err)
	}
	defer cursor.Close(ctx)
	docs := make([]map[string]any, 0, limit)
	for cursor.Next(ctx) {
		var doc map[string]any
		if err := cursor.Decode(&doc); err != nil {
			t.Fatalf("decode audit doc: %v", err)
		}
		docs = append(docs, doc)
	}
	if err := cursor.Err(); err != nil {
		t.Fatalf("iterate audit logs: %v", err)
	}
	return docs
}

// renderAuditDocs 把审计文档渲染为字符串以便做泄露检查。
func renderAuditDocs(docs []map[string]any) string {
	var builder strings.Builder
	for _, doc := range docs {
		fmt.Fprintf(&builder, "%v\n", doc)
	}
	return builder.String()
}
