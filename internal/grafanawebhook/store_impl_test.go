package grafanawebhook

import (
	"context"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// TestMemoryStoreContract 用内存实现跑完整套存储契约测试。
// 它不依赖任何外部服务，因此默认 `go test ./...` 即可覆盖存储语义。
func TestMemoryStoreContract(t *testing.T) {
	runStoreContract(t, func(t *testing.T) Store {
		t.Helper()
		return NewMemoryStore(WithMemoryServers(serverTW1, serverTW2, serverTW3))
	})
}

// TestMongoStoreContract 用真实 MongoDB 跑同一套契约测试。
//
// 受 TEST_MONGO_URI 门控：未设置时跳过，避免本地无 MongoDB 时阻塞
// 默认测试。每个子测试使用独立数据库并在结束时删除，互不干扰。
func TestMongoStoreContract(t *testing.T) {
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI not set")
	}
	runStoreContract(t, func(t *testing.T) Store {
		t.Helper()
		return newTestMongoStore(t, uri)
	})
}

// newTestMongoStore 为单个测试创建隔离数据库的 MongoStore。
func newTestMongoStore(t *testing.T, uri string) *MongoStore {
	t.Helper()
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Disconnect(context.Background())
	})
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("ping mongo: %v", err)
	}
	dbName := "neoline_grafanawebhook_test_" + digest(t.Name())
	db := client.Database(dbName)
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
	})
	// servers 集合需要预置测试用的 server_id，因为映射解析会实查它。
	if _, err := db.Collection(CollectionServers).InsertMany(ctx, []any{
		map[string]string{"id": serverTW1, "name": "edge-tw1", "host": "tw1.example.com"},
		map[string]string{"id": serverTW2, "name": "edge-tw2", "host": "tw2.example.com"},
		map[string]string{"id": serverTW3, "name": "edge-tw3", "host": "tw3.example.com"},
	}); err != nil {
		t.Fatalf("seed servers: %v", err)
	}
	store := NewMongoStore(db).WithNow(func() time.Time { return testNow })
	if err := store.EnsureIndexes(ctx); err != nil {
		t.Fatalf("EnsureIndexes: %v", err)
	}
	return store
}

// newTestMongoDatabase 为需要直接装配 Handler 的测试提供隔离数据库句柄。
//
// 与 newTestMongoStore 共用同一套隔离策略（独立库名 + 结束时 Drop），
// 但只返回 *mongo.Database，供 NewService 这类需要原始句柄的路径使用。
func newTestMongoDatabase(t *testing.T, uri string) *mongo.Database {
	t.Helper()
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Disconnect(context.Background())
	})
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("ping mongo: %v", err)
	}
	db := client.Database("neoline_grafanawebhook_db_" + digest(t.Name()))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
	})
	if err := NewMongoStore(db).EnsureIndexes(ctx); err != nil {
		t.Fatalf("EnsureIndexes: %v", err)
	}
	return db
}
