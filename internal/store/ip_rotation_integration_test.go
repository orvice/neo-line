package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/iprotation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// newIPRotationTestStore connects to the MongoDB named by NEOLINE_TEST_MONGO_URI
// (for example mongodb://127.0.0.1:27017) and uses a throwaway database. The
// tests skip when it is unset, so `go test ./...` needs no database.
func newIPRotationTestStore(t *testing.T) *MongoStore {
	t.Helper()
	uri := os.Getenv("NEOLINE_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("NEOLINE_TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("neoline_iprot_test_" + strings.ReplaceAll(uuid.NewString(), "-", ""))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	s := &MongoStore{client: client, database: db}
	if err := s.EnsureIPRotationIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	// Index creation must be idempotent: startup runs it on every boot.
	if err := s.EnsureIPRotationIndexes(ctx); err != nil {
		t.Fatalf("second EnsureIPRotationIndexes: %v", err)
	}
	return s
}

func seedServer(t *testing.T, s *MongoStore, id string) {
	t.Helper()
	if _, err := s.servers().InsertOne(context.Background(), Server{ID: id, Name: id, Host: id + ".example.test", Enabled: true}); err != nil {
		t.Fatal(err)
	}
}

func opFor(server, key, ip string) IPRotationOperation {
	return IPRotationOperation{
		ServerID:       server,
		IdempotencyKey: key,
		Authorization: IPRotationAuthorization{
			Actor: "admin@example.test", ProviderKind: "http_post", ConfigRevision: 1,
			EndpointHost: "sim.example.test", ServerHost: server + ".example.test", ExpectedCurrentIP: ip,
		},
	}
}

func TestIPRotationConfigIntegration(t *testing.T) {
	s := newIPRotationTestStore(t)
	ctx := context.Background()
	seedServer(t, s, "tw1")
	seedServer(t, s, "vn1")

	if _, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "ghost", EndpointURL: "https://x.test/"}); !errors.Is(err, ErrInvalidServerIDs) {
		t.Fatalf("unknown server: %v", err)
	}
	if _, err := s.GetIPRotationConfig(ctx, "tw1"); !IsNotFound(err) {
		t.Fatalf("expected not found, got %v", err)
	}

	c1, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "tw1", Enabled: true, EndpointURL: "https://tw1.sim.test/rotate", CredentialRef: "tw1-token"})
	if err != nil || c1.Revision != 1 {
		t.Fatalf("create: %+v %v", c1, err)
	}
	// Inline secrets and capability URLs are refused and leave nothing behind.
	if _, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "tw1", Enabled: true, InlineCredential: "TW1INLINE"}); !errors.Is(err, ErrIPRotationInlineSecret) {
		t.Fatalf("inline credential: %v", err)
	}
	if _, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "tw1", Enabled: true, EndpointURL: "https://tw1.sim.test/rotate?token=TW1SECRET"}); !errors.Is(err, iprotation.ErrEndpointCarriesSecret) {
		t.Fatalf("token url: %v", err)
	}
	// An update without an endpoint keeps the stored one and bumps the revision.
	c2, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "tw1", Enabled: false, TimeoutSeconds: 30, CredentialRef: "tw1-token"})
	if err != nil || c2.Revision != 2 || c2.EndpointURL != c1.EndpointURL || c2.CredentialRef != "tw1-token" || c2.Enabled {
		t.Fatalf("update: %+v %v", c2, err)
	}
	if !c2.CreatedAt.Equal(c1.CreatedAt.Truncate(time.Millisecond)) && !c2.CreatedAt.Equal(c1.CreatedAt) {
		t.Errorf("created_at changed: %v -> %v", c1.CreatedAt, c2.CreatedAt)
	}
	// Servers are independent.
	v, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "vn1", Enabled: true, EndpointURL: "http://127.0.0.1:9100/vn", CredentialRef: "vn1-token"})
	if err != nil || v.Revision != 1 || v.CredentialRef != "vn1-token" {
		t.Fatalf("vn1: %+v %v", v, err)
	}
	got, _ := s.GetIPRotationConfig(ctx, "tw1")
	if got.EndpointHost != "tw1.sim.test" || got.CredentialRef != "tw1-token" {
		t.Errorf("tw1 clobbered: %+v", got)
	}

	// Concurrent upserts: every write either wins a distinct revision or reports a conflict.
	var wg sync.WaitGroup
	var mu sync.Mutex
	revs := map[uint64]int{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "vn1", Enabled: true, CredentialRef: "vn1-token"})
			if err != nil && !errors.Is(err, ErrIPRotationConfigConflict) {
				t.Errorf("concurrent upsert: %v", err)
				return
			}
			if err == nil {
				mu.Lock()
				revs[c.Revision]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for r, n := range revs {
		if n != 1 {
			t.Errorf("revision %d assigned %d times", r, n)
		}
	}

	// The persisted documents hold a plain endpoint and a reference name, and
	// no secret field of any kind, for both Servers.
	for server, ref := range map[string]string{"tw1": "tw1-token", "vn1": "vn1-token"} {
		var raw bson.M
		if err := s.ipRotationConfigs().FindOne(ctx, bson.M{"server_id": server}).Decode(&raw); err != nil {
			t.Fatal(err)
		}
		if raw["credential_ref"] != ref {
			t.Errorf("%s: credential_ref = %v", server, raw["credential_ref"])
		}
		for _, k := range []string{"credential", "inline_credential", "token", "api_token", "password"} {
			if _, has := raw[k]; has {
				t.Errorf("%s: stored document has secret field %q", server, k)
			}
		}
		if u, _ := raw["endpoint_url"].(string); strings.ContainsAny(u, "?#@") || strings.Contains(u, "SECRET") {
			t.Errorf("%s: stored endpoint carries authorization: %q", server, u)
		}
	}

	if err := s.DeleteIPRotationConfig(ctx, "tw1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteIPRotationConfig(ctx, "tw1"); !IsNotFound(err) {
		t.Errorf("second delete: %v", err)
	}
}

func TestIPRotationOperationLifecycleIntegration(t *testing.T) {
	s := newIPRotationTestStore(t)
	ctx := context.Background()
	seedServer(t, s, "tw1")

	// No current IP yet: rotation cannot start and leaves no operation behind.
	if _, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa1", "203.0.113.10")); !errors.Is(err, ErrIPRotationCurrentIPUnverified) {
		t.Fatalf("unset ip: %v", err)
	}
	if _, err := s.FindInFlightIPRotationOperation(ctx, "tw1"); !IsNotFound(err) {
		t.Fatalf("rejected operation left in flight: %v", err)
	}

	if _, err := s.SetIPRotationCurrentIP(ctx, "tw1", "10.0.0.1"); !errors.Is(err, ErrIPRotationInvalidRequest) {
		t.Fatalf("private ip accepted: %v", err)
	}
	if _, err := s.SetIPRotationCurrentIP(ctx, "ghost", "203.0.113.10"); !errors.Is(err, ErrInvalidServerIDs) {
		t.Fatalf("unknown server: %v", err)
	}
	if cur, err := s.SetIPRotationCurrentIP(ctx, "tw1", "203.0.113.10"); err != nil || cur.State != "confirmed" {
		t.Fatalf("set ip: %+v %v", cur, err)
	}

	if _, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa2", "203.0.113.77")); !errors.Is(err, ErrIPRotationStaleCurrentIP) {
		t.Fatalf("stale ip: %v", err)
	}

	op, replayed, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa3", "203.0.113.10"))
	if err != nil || replayed || op.Status != "accepted" {
		t.Fatalf("create: %+v replayed=%v err=%v", op, replayed, err)
	}

	// Same key + same parameters: replay of the original, nothing new created.
	again, replayed, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa3", "203.0.113.10"))
	if err != nil || !replayed || again.ID != op.ID {
		t.Fatalf("replay: %+v replayed=%v err=%v", again, replayed, err)
	}
	// Same key + different parameters.
	diff := opFor("tw1", "key-aaaaaaa3", "203.0.113.10")
	diff.Authorization.Reason = "different"
	if _, _, err := s.CreateIPRotationOperation(ctx, diff); !errors.Is(err, ErrIPRotationIdempotencyConflict) {
		t.Fatalf("conflicting reuse: %v", err)
	}
	// New key while one is in flight.
	if _, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa4", "203.0.113.10")); !errors.Is(err, ErrIPRotationInFlight) {
		t.Fatalf("second in-flight: %v", err)
	}
	// Manual IP changes and config deletion are blocked while in flight.
	if _, err := s.SetIPRotationCurrentIP(ctx, "tw1", "203.0.113.50"); !errors.Is(err, ErrIPRotationInFlight) {
		t.Fatalf("set ip while in flight: %v", err)
	}
	if err := s.DeleteIPRotationConfig(ctx, "tw1"); !errors.Is(err, ErrIPRotationInFlight) {
		t.Fatalf("delete config while in flight: %v", err)
	}
	if n, _ := s.ipRotationOperations().CountDocuments(ctx, bson.M{"server_id": "tw1"}); n != 1 {
		t.Fatalf("operations stored = %d, want 1", n)
	}

	// accepted -> outcome_unknown keeps the slot and distrusts the IP.
	op, err = s.CompleteIPRotationOperation(ctx, IPRotationCompletion{
		OperationID: op.ID, ServerID: "tw1", To: iprotation.StatusOutcomeUnknown,
		ErrorCode: iprotation.ErrCodeProviderTimeout, Summary: "timeout calling https://sim.example.test/rotate?token=ABCDEF123456",
	})
	if err != nil || op.Status != "outcome_unknown" || op.FinishedAt != nil {
		t.Fatalf("to unknown: %+v %v", op, err)
	}
	if strings.Contains(op.Summary, "sim.example.test") || strings.Contains(op.Summary, "ABCDEF123456") {
		t.Errorf("summary leaks: %q", op.Summary)
	}
	if cur, _ := s.GetIPRotationCurrentIP(ctx, "tw1"); cur.State != "unverified" || cur.Address != "203.0.113.10" {
		t.Fatalf("ip after unknown: %+v", cur)
	}
	if _, err := s.FindInFlightIPRotationOperation(ctx, "tw1"); err != nil {
		t.Fatalf("unknown outcome must stay in flight: %v", err)
	}
	if _, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa5", "203.0.113.10")); !errors.Is(err, ErrIPRotationInFlight) {
		t.Fatalf("new op over unknown outcome: %v", err)
	}
	// Invalid moves are rejected and change nothing.
	if _, err := s.CompleteIPRotationOperation(ctx, IPRotationCompletion{OperationID: op.ID, ServerID: "tw1", To: iprotation.StatusAccepted}); !errors.Is(err, ErrIPRotationTransition) {
		t.Fatalf("to accepted: %v", err)
	}
	if _, err := s.CompleteIPRotationOperation(ctx, IPRotationCompletion{OperationID: op.ID, ServerID: "other", To: iprotation.StatusUnchanged}); !IsNotFound(err) {
		t.Fatalf("cross-server complete: %v", err)
	}

	// outcome_unknown -> changed resolves, frees the slot and confirms the new IP.
	op, err = s.CompleteIPRotationOperation(ctx, IPRotationCompletion{OperationID: op.ID, ServerID: "tw1", To: iprotation.StatusChanged, ResultIP: "203.0.113.11", ProviderHTTPStatus: 200})
	if err != nil || op.Status != "changed" || op.ResultIP != "203.0.113.11" || op.FinishedAt == nil {
		t.Fatalf("to changed: %+v %v", op, err)
	}
	if cur, _ := s.GetIPRotationCurrentIP(ctx, "tw1"); cur.State != "confirmed" || cur.Address != "203.0.113.11" || cur.LastOperationID != op.ID {
		t.Fatalf("ip after changed: %+v", cur)
	}
	if _, err := s.CompleteIPRotationOperation(ctx, IPRotationCompletion{OperationID: op.ID, ServerID: "tw1", To: iprotation.StatusUnchanged}); !errors.Is(err, ErrIPRotationTransition) {
		t.Fatalf("terminal moved: %v", err)
	}

	// The slot is free again; the old IP is now stale, the new one works.
	if _, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa6", "203.0.113.10")); !errors.Is(err, ErrIPRotationStaleCurrentIP) {
		t.Fatalf("old ip after change: %v", err)
	}
	// Replay of the finished operation still returns it, even though the IP moved on.
	if r, replayed, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa3", "203.0.113.10")); err != nil || !replayed || r.Status != "changed" {
		t.Fatalf("replay after finish: %+v %v %v", r, replayed, err)
	}
	op2, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa7", "203.0.113.11"))
	if err != nil {
		t.Fatalf("second rotation: %v", err)
	}
	if op2, err = s.CompleteIPRotationOperation(ctx, IPRotationCompletion{OperationID: op2.ID, ServerID: "tw1", To: iprotation.StatusUnchanged, ErrorCode: iprotation.ErrCodeIPNotChanged}); err != nil || op2.Status != "unchanged" {
		t.Fatalf("to unchanged: %+v %v", op2, err)
	}
	if cur, _ := s.GetIPRotationCurrentIP(ctx, "tw1"); cur.State != "confirmed" || cur.Address != "203.0.113.11" {
		t.Fatalf("ip after unchanged: %+v", cur)
	}

	// unknown -> recovery_failed leaves the IP unverified and blocks rotation until an admin confirms.
	op3, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa8", "203.0.113.11"))
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []iprotation.Status{iprotation.StatusOutcomeUnknown, iprotation.StatusRecoveryFailed} {
		if op3, err = s.CompleteIPRotationOperation(ctx, IPRotationCompletion{OperationID: op3.ID, ServerID: "tw1", To: to, ErrorCode: iprotation.ErrCodeRecoveryExhausted}); err != nil {
			t.Fatalf("to %s: %v", to, err)
		}
	}
	if op3.Status != "recovery_failed" || op3.FinishedAt == nil {
		t.Fatalf("op3: %+v", op3)
	}
	if _, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa9", "203.0.113.11")); !errors.Is(err, ErrIPRotationCurrentIPUnverified) {
		t.Fatalf("rotation on unverified ip: %v", err)
	}
	if _, err := s.SetIPRotationCurrentIP(ctx, "tw1", "203.0.113.12"); err != nil {
		t.Fatalf("manual confirm after recovery failure: %v", err)
	}
	if _, _, err := s.CreateIPRotationOperation(ctx, opFor("tw1", "key-aaaaaaa9", "203.0.113.12")); err != nil {
		t.Fatalf("rotation after confirm: %v", err)
	}

	// History: newest first, paginated, scoped to the server, and free of secrets.
	page, next, err := s.ListIPRotationOperations(ctx, "tw1", 2, "")
	if err != nil || len(page) != 2 || next == "" {
		t.Fatalf("page 1: %d %q %v", len(page), next, err)
	}
	rest, next2, err := s.ListIPRotationOperations(ctx, "tw1", 2, next)
	if err != nil || len(rest) != 2 || next2 != "" {
		t.Fatalf("page 2: %d %q %v", len(rest), next2, err)
	}
	if page[0].CreatedAt.Before(page[1].CreatedAt) {
		t.Error("not newest first")
	}
	if other, _, _ := s.ListIPRotationOperations(ctx, "vn1", 10, ""); len(other) != 0 {
		t.Errorf("leaked across servers: %d", len(other))
	}
	if _, err := s.GetIPRotationOperation(ctx, "vn1", op.ID); !IsNotFound(err) {
		t.Errorf("cross-server get: %v", err)
	}
	cur := s.ipRotationOperations()
	c, _ := cur.Find(ctx, bson.M{})
	var docs []bson.M
	_ = c.All(ctx, &docs)
	for _, d := range docs {
		for _, k := range []string{"endpoint_url", "credential", "api_token", "token"} {
			if _, has := d[k]; has {
				t.Errorf("operation document has secret field %q", k)
			}
		}
	}
}

func TestIPRotationConstraintsIntegration(t *testing.T) {
	s := newIPRotationTestStore(t)
	ctx := context.Background()
	coll := s.ipRotationOperations()
	mk := func(id, server, key, status string) IPRotationOperation {
		return IPRotationOperation{
			ID: id, ServerID: server, IdempotencyKey: key, Status: status,
			SlotKey: "server:" + server, RequestHash: "h", CreatedAt: time.Now(),
		}
	}

	// The in-flight index is partial: any number of terminal rows may coexist
	// with one in-flight row, per slot.
	for i, st := range []string{"changed", "unchanged", "recovery_failed", "accepted"} {
		if _, err := coll.InsertOne(ctx, mk(fmt.Sprintf("a%d", i), "s1", fmt.Sprintf("k%d", i), st)); err != nil {
			t.Fatalf("insert %s: %v", st, err)
		}
	}
	for _, st := range []string{"accepted", "outcome_unknown"} {
		if _, err := coll.InsertOne(ctx, mk("dup-"+st, "s1", "other-"+st, st)); !mongo.IsDuplicateKeyError(err) {
			t.Errorf("second in-flight (%s) allowed: %v", st, err)
		}
	}
	if _, err := coll.InsertOne(ctx, mk("b0", "s2", "k0", "outcome_unknown")); err != nil {
		t.Errorf("other server blocked: %v", err)
	}
	if _, err := coll.InsertOne(ctx, mk("a0", "s3", "x", "changed")); !mongo.IsDuplicateKeyError(err) {
		t.Errorf("duplicate id allowed: %v", err)
	}
	if _, err := coll.InsertOne(ctx, mk("c0", "s1", "k0", "changed")); !mongo.IsDuplicateKeyError(err) {
		t.Errorf("duplicate (server, key) allowed: %v", err)
	}

	// Two logical entries of one physical machine share a rotation group, so
	// only one of them may hold an in-flight operation at a time.
	shared := func(id, server, key, status string) IPRotationOperation {
		return IPRotationOperation{
			ID: id, ServerID: server, IdempotencyKey: key, Status: status,
			SlotKey: "group:tw1-machine", RequestHash: "h", CreatedAt: time.Now(),
		}
	}
	if _, err := coll.InsertOne(ctx, shared("g0", "tw1", "gkey0001", "accepted")); err != nil {
		t.Fatalf("first group member: %v", err)
	}
	if _, err := coll.InsertOne(ctx, shared("g1", "vn1", "gkey0002", "accepted")); !mongo.IsDuplicateKeyError(err) {
		t.Errorf("second member of the same rotation group was allowed: %v", err)
	}

	// Per-server config and state are unique.
	if _, err := s.ipRotationConfigs().InsertOne(ctx, IPRotationConfig{ServerID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ipRotationConfigs().InsertOne(ctx, IPRotationConfig{ServerID: "s1"}); !mongo.IsDuplicateKeyError(err) {
		t.Errorf("duplicate config allowed: %v", err)
	}
	if _, err := s.ipRotationStates().InsertOne(ctx, IPRotationCurrentIP{ServerID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ipRotationStates().InsertOne(ctx, IPRotationCurrentIP{ServerID: "s1"}); !mongo.IsDuplicateKeyError(err) {
		t.Errorf("duplicate state allowed: %v", err)
	}

	// Confirmations are single-use and unique by id.
	c, err := s.CreateIPRotationConfirmation(ctx, IPRotationConfirmation{
		ServerID: "s1", ExpectedIP: "203.0.113.10", ConfigRevision: 1,
		SlotKey: "server:s1", ConfirmedBy: "admin@example.test", Source: "api",
		ExpiresAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateIPRotationConfirmation(ctx, IPRotationConfirmation{ID: c.ID}); !mongo.IsDuplicateKeyError(err) {
		t.Errorf("duplicate confirmation id allowed: %v", err)
	}
	if _, err := s.ConsumeIPRotationConfirmation(ctx, c.ID, "s1", "203.0.113.10", 1, "admin@example.test", time.Now()); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if _, err := s.ConsumeIPRotationConfirmation(ctx, c.ID, "s1", "203.0.113.10", 1, "admin@example.test", time.Now()); !errors.Is(err, ErrIPRotationConfirmationInvalid) {
		t.Errorf("confirmation reused: %v", err)
	}
}

// Many concurrent submits for one Server: exactly one operation is created;
// replays of its key return it and every other key is told one is in flight.
func TestIPRotationConcurrentSubmitIntegration(t *testing.T) {
	s := newIPRotationTestStore(t)
	ctx := context.Background()
	seedServer(t, s, "tw1")
	if _, err := s.SetIPRotationCurrentIP(ctx, "tw1", "203.0.113.10"); err != nil {
		t.Fatal(err)
	}

	const workers = 24
	var wg sync.WaitGroup
	type res struct {
		id       string
		replayed bool
		err      error
	}
	results := make([]res, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			// Half the workers share one key (replays); the rest use their own.
			key := fmt.Sprintf("distinct-key-%02d", i)
			if i%2 == 0 {
				key = "shared-key-0001"
			}
			op, replayed, err := s.CreateIPRotationOperation(ctx, opFor("tw1", key, "203.0.113.10"))
			results[i] = res{op.ID, replayed, err}
		}(i)
	}
	close(start)
	wg.Wait()

	created := map[string]bool{}
	for i, r := range results {
		switch {
		case r.err == nil && !r.replayed:
			created[r.id] = true
		case r.err == nil && r.replayed:
		case errors.Is(r.err, ErrIPRotationInFlight):
		default:
			t.Errorf("worker %d: unexpected %v", i, r.err)
		}
	}
	if len(created) != 1 {
		t.Fatalf("created %d operations, want exactly 1", len(created))
	}
	if n, _ := s.ipRotationOperations().CountDocuments(ctx, bson.M{"server_id": "tw1"}); n != 1 {
		t.Fatalf("stored %d operations", n)
	}
}

// TestScrubLegacyIPRotationSecretsIntegration covers documents written before
// ADR-0006: inline credentials and capability URLs are removed and the config
// is disabled with a new revision; clean documents are untouched.
func TestScrubLegacyIPRotationSecretsIntegration(t *testing.T) {
	s := newIPRotationTestStore(t)
	ctx := context.Background()
	coll := s.ipRotationConfigs()
	docs := []bson.M{
		{"server_id": "legacy", "enabled": true, "provider_kind": "http_post", "endpoint_url": "https://x.test/rotate?token=LEGACYURL", "endpoint_host": "x.test", "credential": "LEGACYCRED", "revision": int64(5)},
		{"server_id": "credonly", "enabled": true, "provider_kind": "http_post", "endpoint_url": "https://x.test/rotate", "endpoint_host": "x.test", "credential": "LEGACYCRED2", "revision": int64(2)},
		{"server_id": "clean", "enabled": true, "provider_kind": "http_post", "endpoint_url": "https://x.test/rotate", "endpoint_host": "x.test", "credential_ref": "clean-token", "revision": int64(7)},
	}
	for _, d := range docs {
		if _, err := coll.InsertOne(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.ScrubLegacyIPRotationSecrets(ctx)
	if err != nil || n != 2 {
		t.Fatalf("scrub: n=%d err=%v", n, err)
	}
	get := func(id string) bson.M {
		var d bson.M
		if err := coll.FindOne(ctx, bson.M{"server_id": id}).Decode(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	legacy := get("legacy")
	for _, k := range []string{"credential", "endpoint_url", "endpoint_host"} {
		if _, has := legacy[k]; has {
			t.Errorf("legacy still has %q", k)
		}
	}
	if legacy["enabled"] != false || legacy["revision"] != int64(6) {
		t.Errorf("legacy not disabled/bumped: %v", legacy)
	}
	credOnly := get("credonly")
	if _, has := credOnly["credential"]; has || credOnly["endpoint_url"] != "https://x.test/rotate" || credOnly["enabled"] != false || credOnly["revision"] != int64(3) {
		t.Errorf("credonly: %v", credOnly)
	}
	if clean := get("clean"); clean["enabled"] != true || clean["revision"] != int64(7) || clean["credential_ref"] != "clean-token" {
		t.Errorf("clean doc changed: %v", clean)
	}
	// Idempotent.
	if n, err := s.ScrubLegacyIPRotationSecrets(ctx); err != nil || n != 0 {
		t.Fatalf("second scrub: n=%d err=%v", n, err)
	}
	// A scrubbed config cannot be re-enabled without a clean endpoint.
	seedServer(t, s, "legacy")
	if _, err := s.UpsertIPRotationConfig(ctx, IPRotationConfig{ServerID: "legacy", Enabled: true}); !errors.Is(err, ErrIPRotationEndpointRequired) {
		t.Fatalf("re-enable without endpoint: %v", err)
	}
}
