package store_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/httppost"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// End-to-end IP Rotation credential protection against a real (throwaway,
// local) MongoDB. Every endpoint is an httptest simulator and every value is
// fictional. The tests skip only when NEOLINE_TEST_MONGO_URI is unset, exactly
// like the other IP Rotation integration tests.

func newE2EStore(t *testing.T) (*store.MongoStore, *mongo.Database) {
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
	db := client.Database("neoline_iprot_e2e_" + strings.ReplaceAll(uuid.NewString(), "-", ""))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	s := store.NewStoreForTest(client, db)
	if err := s.EnsureIPRotationIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureAuditIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	return s, db
}

type e2eSim struct {
	*httptest.Server
	hits     atomic.Int32
	lastAuth atomic.Value // string
	ip       string
}

func newE2ESim(t *testing.T, ip string) *e2eSim {
	t.Helper()
	s := &e2eSim{ip: ip}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.lastAuth.Store(r.Header.Get("Authorization"))
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"ip":"`+s.ip+`"}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *e2eSim) auth() string {
	v, _ := s.lastAuth.Load().(string)
	return v
}

// dumpDatabase returns every document of every collection as extended JSON.
func dumpDatabase(t *testing.T, db *mongo.Database) string {
	t.Helper()
	ctx := context.Background()
	names, err := db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, name := range names {
		cur, err := db.Collection(name).Find(ctx, bson.M{})
		if err != nil {
			t.Fatal(err)
		}
		var docs []bson.M
		if err := cur.All(ctx, &docs); err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			b, err := bson.MarshalExtJSON(d, true, false)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s: %s\n", name, b)
		}
	}
	return out.String()
}

func assertNoneOf(t *testing.T, where, haystack string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if n != "" && strings.Contains(haystack, n) {
			t.Errorf("%s contains %q", where, n)
		}
	}
}

// TestIPRotationCredentialProtectionEndToEnd drives the full lifecycle for
// TW1 and VN1 through the real store and the HTTP POST provider.
func TestIPRotationCredentialProtectionEndToEnd(t *testing.T) {
	const (
		twSecret     = "TW1-resolved-credential-0001"
		vnSecret     = "VN1-resolved-credential-0002"
		inlineSecret = "INLINE-SECRET-MARKER-0003"
		queryToken   = "QUERYTOKEN-MARKER-0004"
		pathToken    = "tok_PATHTOKEN0005abcdefghij"
		userinfoPW   = "USERINFO-PW-MARKER-0006"
	)
	allSecrets := []string{twSecret, vnSecret, inlineSecret, queryToken, pathToken, userinfoPW}

	ctx := context.Background()
	s, db := newE2EStore(t)
	for _, id := range []string{"tw1", "vn1"} {
		if _, err := s.CreateServer(ctx, store.Server{ID: id, Name: id, Host: id + ".example.test", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	tw := newE2ESim(t, "198.51.100.91")
	vn := newE2ESim(t, "203.0.113.92")
	pool := x509.NewCertPool()
	pool.AddCert(tw.Certificate())
	pool.AddCert(vn.Certificate())

	// 1. Writes carrying an inline secret or an authorization-bearing URL are
	// rejected, with no echo of the value, and leave nothing in MongoDB.
	rejects := map[string]struct {
		cfg  store.IPRotationConfig
		want error
	}{
		"inline credential": {store.IPRotationConfig{ServerID: "tw1", Enabled: true, EndpointURL: tw.URL + "/rotate", InlineCredential: inlineSecret}, store.ErrIPRotationInlineSecret},
		"inline with ref":   {store.IPRotationConfig{ServerID: "tw1", Enabled: true, EndpointURL: tw.URL + "/rotate", CredentialRef: "tw1-token", InlineCredential: inlineSecret}, store.ErrIPRotationInlineSecret},
		"query token url":   {store.IPRotationConfig{ServerID: "tw1", Enabled: true, EndpointURL: tw.URL + "/rotate?token=" + queryToken}, iprotation.ErrEndpointCarriesSecret},
		"token path url":    {store.IPRotationConfig{ServerID: "vn1", Enabled: true, EndpointURL: vn.URL + "/" + pathToken}, iprotation.ErrEndpointCarriesSecret},
		"userinfo url":      {store.IPRotationConfig{ServerID: "vn1", Enabled: true, EndpointURL: "https://op:" + userinfoPW + "@" + strings.TrimPrefix(vn.URL, "https://") + "/rotate"}, nil},
	}
	for name, tc := range rejects {
		_, err := s.UpsertIPRotationConfig(ctx, tc.cfg)
		if err == nil {
			t.Errorf("%s: write was accepted", name)
			continue
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		assertNoneOf(t, name+" error", err.Error(), allSecrets...)
	}
	if n, _ := db.Collection("ip_rotation_configs").CountDocuments(ctx, bson.M{}); n != 0 {
		t.Fatalf("rejected writes left %d documents behind", n)
	}
	assertNoneOf(t, "database after rejected writes", dumpDatabase(t, db), allSecrets...)

	// 2. Protected references are accepted and stored as names only.
	twCfg, err := s.UpsertIPRotationConfig(ctx, store.IPRotationConfig{ServerID: "tw1", Enabled: true, EndpointURL: tw.URL + "/rotate", CredentialRef: "tw1-token", TimeoutSeconds: 3, ResponseIPField: "ip"})
	if err != nil {
		t.Fatal(err)
	}
	vnCfg, err := s.UpsertIPRotationConfig(ctx, store.IPRotationConfig{ServerID: "vn1", Enabled: true, EndpointURL: vn.URL + "/rotate", CredentialRef: "vn1-token", TimeoutSeconds: 3, ResponseIPField: "ip"})
	if err != nil {
		t.Fatal(err)
	}
	var rawTW bson.M
	if err := db.Collection("ip_rotation_configs").FindOne(ctx, bson.M{"server_id": "tw1"}).Decode(&rawTW); err != nil {
		t.Fatal(err)
	}
	if rawTW["credential_ref"] != "tw1-token" {
		t.Fatalf("stored credential_ref = %v", rawTW["credential_ref"])
	}
	for _, k := range []string{"credential", "inline_credential", "token", "api_token", "password"} {
		if _, has := rawTW[k]; has {
			t.Errorf("stored document has secret field %q", k)
		}
	}

	// 3. Execution-time resolution through the protected store; the secrets
	// exist only in this map (the stand-in for the deployment's secret store).
	secretsEnv := map[string]string{
		"NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN": twSecret,
		"NEOLINE_IP_ROTATION_CREDENTIAL_VN1_TOKEN": vnSecret,
	}
	var logs bytes.Buffer
	policy := httppost.Policy{
		AllowPrivateDestinations: true,
		RootCAs:                  pool,
		Logger:                   slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	factory := &httppost.Factory{
		Configs: s, // the real Mongo-backed store is the config source
		Credentials: httppost.EnvCredentialResolver{Lookup: func(k string) (string, bool) {
			v, ok := secretsEnv[k]
			return v, ok
		}},
		Policy: policy,
	}
	pTW, err := factory.ProviderFor(ctx, "tw1", twCfg.Revision)
	if err != nil {
		t.Fatal(err)
	}
	pVN, err := factory.ProviderFor(ctx, "vn1", vnCfg.Revision)
	if err != nil {
		t.Fatal(err)
	}
	prev := netip.MustParseAddr("192.0.2.10")
	var results []iprotation.Result
	for _, c := range []struct {
		p  *httppost.Provider
		id string
	}{{pTW, "tw1"}, {pVN, "vn1"}} {
		res, err := c.p.Submit(ctx, iprotation.SubmitRequest{OperationID: "op-" + c.id, ServerID: c.id, IdempotencyKey: "idem-key-" + c.id, PreviousIP: prev})
		if err != nil {
			t.Fatalf("%s submit: %v", c.id, err)
		}
		results = append(results, res)
	}
	if tw.auth() != "Bearer "+twSecret || vn.auth() != "Bearer "+vnSecret {
		t.Fatalf("credentials were not resolved per node (tw ok=%t, vn ok=%t)", tw.auth() == "Bearer "+twSecret, vn.auth() == "Bearer "+vnSecret)
	}
	if tw.hits.Load() != 1 || vn.hits.Load() != 1 {
		t.Fatalf("hits tw=%d vn=%d, each node must reach only its own endpoint", tw.hits.Load(), vn.hits.Load())
	}

	// 4. Operation history and audit record, written the way a caller would.
	for _, id := range []string{"tw1", "vn1"} {
		if _, err := s.SetIPRotationCurrentIP(ctx, id, prev.String()); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"tw1", "vn1"} {
		cfg, err := s.GetIPRotationConfig(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		op, _, err := s.CreateIPRotationOperation(ctx, store.IPRotationOperation{
			ServerID: id, IdempotencyKey: "idem-key-0000" + id,
			Authorization: store.IPRotationAuthorization{
				Actor: "admin@example.test", ProviderKind: "http_post", ConfigRevision: cfg.Revision,
				EndpointHost: cfg.EndpointHost, ServerHost: id + ".example.test", ExpectedCurrentIP: prev.String(),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// A provider-style summary that (wrongly) embeds secrets must be scrubbed.
		if _, err := s.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: id, To: iprotation.StatusChanged, ResultIP: results[i].NewIP.String(), ProviderHTTPStatus: 200,
			Summary: "ok via " + cfg.EndpointURL + "?token=" + queryToken + " using " + []string{twSecret, vnSecret}[i],
			Secrets: []string{[]string{twSecret, vnSecret}[i]},
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveAuditLog(ctx, store.AuditLog{
			Source: "api", Action: "ip_rotation.config.update", ResourceType: "ip_rotation_config", ResourceID: id,
			Success: true, Metadata: cfg.AuditMetadata(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 5. Every redaction surface: the Mongo documents, the ordinary query /
	// export views, fmt, slog and the audit trail.
	assertNoneOf(t, "mongo documents", dumpDatabase(t, db), allSecrets...)
	assertNoneOf(t, "mongo documents (url markers)", dumpDatabase(t, db), "?token=", "@127.0.0.1")

	var surfaces strings.Builder
	for _, id := range []string{"tw1", "vn1"} {
		cfg, err := s.GetIPRotationConfig(ctx, id) // ordinary query
		if err != nil {
			t.Fatal(err)
		}
		js, _ := json.Marshal(cfg) // export / API view
		surfaces.Write(js)
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			fmt.Fprintf(&surfaces, verb+"\n", cfg)
		}
		slog.New(slog.NewJSONHandler(&surfaces, nil)).Info("config", "cfg", cfg)
		slog.New(slog.NewTextHandler(&surfaces, nil)).Info("config", "cfg", cfg)
		for k, v := range cfg.AuditMetadata() {
			fmt.Fprintf(&surfaces, "%s=%s\n", k, v)
		}
		ops, _, err := s.ListIPRotationOperations(ctx, id, 10, "")
		if err != nil || len(ops) != 1 {
			t.Fatalf("%s operations: %d %v", id, len(ops), err)
		}
		opJSON, _ := json.Marshal(ops)
		surfaces.Write(opJSON)
		fmt.Fprintf(&surfaces, "%+v\n", ops)
		if ops[0].Status != "changed" {
			t.Errorf("%s operation status = %s", id, ops[0].Status)
		}
	}
	audits, _, err := s.ListAuditLogs(ctx, store.AuditLogFilter{ResourceType: "ip_rotation_config"}, 10, "")
	if err != nil || len(audits) != 2 {
		t.Fatalf("audit logs: %d %v", len(audits), err)
	}
	auditJSON, _ := json.Marshal(audits)
	surfaces.Write(auditJSON)
	surfaces.WriteString(logs.String())
	fmt.Fprintf(&surfaces, "%v %+v %#v\n", pTW, pTW, pTW)
	for _, r := range results {
		js, _ := json.Marshal(r)
		surfaces.Write(js)
		surfaces.WriteString(r.Summary)
	}
	all := surfaces.String()
	assertNoneOf(t, "query/export/log/audit surfaces", all, allSecrets...)
	assertNoneOf(t, "query/export/log/audit surfaces (endpoint)", all, tw.URL, vn.URL, "https://127.0.0.1", "token=")
	if !strings.Contains(all, "tw1-token") || !strings.Contains(all, `"server_id":"tw1"`) {
		t.Errorf("safe fields (reference name, ids) should remain visible")
	}

	// 6. Cross-node isolation, loaded from Mongo.
	if _, err := pTW.Submit(ctx, iprotation.SubmitRequest{OperationID: "op-x", ServerID: "vn1", IdempotencyKey: "idem-key-cross", PreviousIP: prev}); !errors.Is(err, httppost.ErrServerMismatch) {
		t.Fatalf("tw1 provider accepted vn1 request: %v", err)
	}
	if tw.hits.Load() != 1 || vn.hits.Load() != 1 {
		t.Fatal("cross-node submit reached an endpoint")
	}

	// 7. Missing reference fails closed for each node, without a request and
	// without falling back to the other node's credential.
	delete(secretsEnv, "NEOLINE_IP_ROTATION_CREDENTIAL_VN1_TOKEN")
	if _, err := factory.ProviderFor(ctx, "vn1", 0); !errors.Is(err, httppost.ErrCredentialUnavailable) {
		t.Fatalf("vn1 with missing credential: %v", err)
	}
	delete(secretsEnv, "NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN")
	if _, err := factory.ProviderFor(ctx, "tw1", 0); !errors.Is(err, httppost.ErrCredentialUnavailable) {
		t.Fatalf("tw1 with missing credential: %v", err)
	}
	// A reference that was never defined (dangling name stored in Mongo).
	if _, err := s.UpsertIPRotationConfig(ctx, store.IPRotationConfig{ServerID: "vn1", Enabled: true, CredentialRef: "vn1-undefined-ref"}); err != nil {
		t.Fatal(err)
	}
	if _, err := factory.ProviderFor(ctx, "vn1", 0); !errors.Is(err, httppost.ErrCredentialUnavailable) {
		t.Fatalf("vn1 with dangling reference: %v", err)
	}
	if tw.hits.Load() != 1 || vn.hits.Load() != 1 {
		t.Fatal("a request was sent without a resolvable credential")
	}
}

// TestIPRotationLegacySensitiveDataCleanup: documents written before the fix
// (inline credential, capability URL) are scrubbed, never used, and cannot be
// found again by any query, export or log.
func TestIPRotationLegacySensitiveDataCleanup(t *testing.T) {
	const (
		legacyCred = "LEGACY-INLINE-CRED-0007"
		legacyTok  = "LEGACY-URL-TOKEN-0008"
	)
	ctx := context.Background()
	s, db := newE2EStore(t)
	sim := newE2ESim(t, "198.51.100.77")
	pool := x509.NewCertPool()
	pool.AddCert(sim.Certificate())
	for _, id := range []string{"tw1", "vn1"} {
		if _, err := s.CreateServer(ctx, store.Server{ID: id, Name: id, Host: id + ".example.test", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	coll := db.Collection("ip_rotation_configs")
	for _, d := range []bson.M{
		{"server_id": "tw1", "enabled": true, "provider_kind": "http_post", "endpoint_url": sim.URL + "/rotate?token=" + legacyTok, "endpoint_host": "127.0.0.1", "credential": legacyCred, "revision": int64(3)},
		{"server_id": "vn1", "enabled": true, "provider_kind": "http_post", "endpoint_url": sim.URL + "/rotate", "endpoint_host": "127.0.0.1", "credential_ref": "vn1-token", "revision": int64(2)},
	} {
		if _, err := coll.InsertOne(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	factory := &httppost.Factory{
		Configs: s,
		Credentials: httppost.EnvCredentialResolver{Lookup: func(k string) (string, bool) {
			return "VN1-ok-credential", k == "NEOLINE_IP_ROTATION_CREDENTIAL_VN1_TOKEN"
		}},
		Policy: httppost.Policy{AllowPrivateDestinations: true, RootCAs: pool},
	}
	// Before cleanup the legacy capability URL is refused rather than used.
	if _, err := factory.ProviderFor(ctx, "tw1", 0); !errors.Is(err, httppost.ErrEndpointCarriesSecret) {
		t.Fatalf("legacy endpoint was usable: %v", err)
	}
	if sim.hits.Load() != 0 {
		t.Fatal("legacy endpoint was contacted")
	}

	n, err := s.ScrubLegacyIPRotationSecrets(ctx)
	if err != nil || n != 1 {
		t.Fatalf("scrub: n=%d err=%v", n, err)
	}
	assertNoneOf(t, "database after scrub", dumpDatabase(t, db), legacyCred, legacyTok, "?token=")
	cfg, err := s.GetIPRotationConfig(ctx, "tw1")
	if err != nil || cfg.Enabled || cfg.EndpointURL != "" || cfg.Revision != 4 {
		t.Fatalf("tw1 after scrub: %+v %v", cfg, err)
	}
	if _, err := factory.ProviderFor(ctx, "tw1", 0); !errors.Is(err, httppost.ErrConfigDisabled) {
		t.Fatalf("scrubbed config is still usable: %v", err)
	}
	// The other node is untouched and still works.
	vn, err := factory.ProviderFor(ctx, "vn1", 2)
	if err != nil {
		t.Fatalf("vn1 after scrub: %v", err)
	}
	if _, err := vn.Submit(ctx, iprotation.SubmitRequest{OperationID: "op-vn", ServerID: "vn1", IdempotencyKey: "idem-key-vn", PreviousIP: netip.MustParseAddr("192.0.2.10")}); err != nil {
		t.Fatal(err)
	}
	if sim.auth() != "Bearer VN1-ok-credential" {
		t.Fatalf("vn1 credential not sent")
	}
	// Re-enabling needs a clean endpoint; the old one is gone for good.
	if _, err := s.UpsertIPRotationConfig(ctx, store.IPRotationConfig{ServerID: "tw1", Enabled: true}); !errors.Is(err, store.ErrIPRotationEndpointRequired) {
		t.Fatalf("re-enable without endpoint: %v", err)
	}
	if _, err := s.UpsertIPRotationConfig(ctx, store.IPRotationConfig{ServerID: "tw1", Enabled: true, EndpointURL: sim.URL + "/rotate?token=" + legacyTok}); !errors.Is(err, iprotation.ErrEndpointCarriesSecret) {
		t.Fatalf("re-adding the capability URL: %v", err)
	}
}
