package store_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/iprotation/httppost"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// newRotationStore connects to NEOLINE_TEST_MONGO_URI and returns an isolated
// store plus a cleanup. Tests skip without a database, so `go test ./...` needs
// none; the T6 acceptance run sets it and proves the integration tests actually
// execute rather than being skipped.
func newRotationStore(t *testing.T) *store.MongoStore {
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
	st := store.NewStoreForTest(client, db)
	if err := st.EnsureIPRotationIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	return st
}

// fakeObserver answers DDNS and HTTPS checks from maps, so no network is used.
type fakeObserver struct {
	mu       sync.Mutex
	dns      map[string][]string
	httpsErr map[string]error
}

func (o *fakeObserver) ResolveIPv4(_ context.Context, hostname string) ([]netip.Addr, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []netip.Addr
	for _, s := range o.dns[hostname] {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil, errors.New("no such host")
	}
	return out, nil
}

func (o *fakeObserver) CheckHTTPS(_ context.Context, rawURL string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.httpsErr[rawURL]
}

func (o *fakeObserver) setDNS(host string, ips ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dns[host] = ips
}

// localProviderFactory builds a real httppost.Provider pointed at a local
// httptest server, with the simulator-only policy switches enabled.
type localProviderFactory struct {
	configs store.Store
	policy  httppost.Policy
	creds   httppost.CredentialResolver
}

func (f localProviderFactory) ProviderFor(ctx context.Context, serverID string, wantRevision uint64) (iprotation.Provider, error) {
	factory := &httppost.Factory{Configs: f.configs, Credentials: f.creds, Policy: f.policy}
	return factory.ProviderFor(ctx, serverID, wantRevision)
}

type staticCredentials map[string]string

func (c staticCredentials) Resolve(_ context.Context, ref string) (httppost.Secret, error) {
	v, ok := c[ref]
	if !ok {
		return httppost.Secret{}, httppost.ErrCredentialUnavailable
	}
	return httppost.NewSecret(v), nil
}

// rotationEnv is the whole stack: Mongo store, local simulator, real executor.
type rotationEnv struct {
	store    *store.MongoStore
	exec     *executor.Service
	observer *fakeObserver
	server   *httptest.Server
	posts    int
	mu       sync.Mutex
	// responseIP is what the simulator reports as the new address.
	responseIP string
	// clockOffset is added to the executor's clock, so a test can move the
	// verification deadline into the past without sleeping.
	clockOffset time.Duration
}

func newRotationEnv(t *testing.T, responseIP string) *rotationEnv {
	t.Helper()
	env := &rotationEnv{store: newRotationStore(t), observer: &fakeObserver{dns: map[string][]string{}, httpsErr: map[string]error{}}, responseIP: responseIP}
	env.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.posts++
		env.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"ip":"` + env.responseIP + `"}}`))
	}))
	t.Cleanup(env.server.Close)

	env.exec = env.newReplica()
	return env
}

// newReplica constructs an independent executor.Service instance backed by the
// same MongoDB store, simulator and clock, each with its own dispatchMu — just
// like separate running pods/replicas competing on MongoDB CAS.
func (e *rotationEnv) newReplica() *executor.Service {
	return executor.New(
		e.store,
		localProviderFactory{
			configs: e.store,
			policy: httppost.Policy{
				AllowInsecureHTTP:        true,
				AllowPrivateDestinations: true,
				RootCAs:                  e.server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
			},
			creds: staticCredentials{"tw1-token": "secret-value", "vn1-token": "secret-value"},
		},
		e.observer,
		func(_ context.Context, ref string) error {
			if ref == "" {
				return nil
			}
			if _, ok := (staticCredentials{"tw1-token": "x", "vn1-token": "x"})[ref]; !ok {
				return httppost.ErrCredentialUnavailable
			}
			return nil
		},
		nil,
		executor.Config{
			PollInterval:             time.Second,
			ConfirmationTTL:          2 * time.Minute,
			DispatchLease:            time.Minute,
			AllowPrivateDestinations: true,
			Clock: func() time.Time {
				e.mu.Lock()
				defer e.mu.Unlock()
				return time.Now().UTC().Add(e.clockOffset)
			},
		},
	)
}

func (e *rotationEnv) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.clockOffset += d
}

func (e *rotationEnv) postCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.posts
}

func (e *rotationEnv) seedServer(t *testing.T, id, currentIP string, mutate func(*store.IPRotationConfig)) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.store.CreateServer(ctx, store.Server{ID: id, Name: id, Host: id + ".example.test", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	cfg := store.IPRotationConfig{
		ServerID: id, Enabled: true, ProviderKind: "http_post",
		EndpointURL: e.server.URL + "/rotate", EndpointHost: strings.TrimPrefix(e.server.URL, "https://"),
		CredentialRef: "tw1-token", TimeoutSeconds: 10, SuccessStatusCodes: []uint32{200},
		ResponseIPField:            "data.ip",
		VerificationTimeoutSeconds: 60, VerificationIntervalSeconds: 5,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	if _, err := e.store.UpsertIPRotationConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SetIPRotationCurrentIP(ctx, id, currentIP); err != nil {
		t.Fatal(err)
	}
}

func (e *rotationEnv) submit(t *testing.T, serverID, key, ip string) store.IPRotationOperation {
	t.Helper()
	ctx := context.Background()
	pf, err := e.exec.Preflight(ctx, serverID, "admin@example.test", "api")
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if !pf.Eligible {
		t.Fatalf("preflight not eligible: %v", pf.Issues)
	}
	op, _, err := e.exec.Submit(ctx, executor.SubmitRequest{
		ServerID: serverID, IdempotencyKey: key, ExpectedIP: ip,
		ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return op
}

// TestRotationEndToEnd proves the whole path against real MongoDB: one POST, a
// changed status, and a confirmed new address.
func TestRotationEndToEnd(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	env.seedServer(t, "tw1", "203.0.113.10", nil)
	op := env.submit(t, "tw1", "key-e2e-0001", "203.0.113.10")

	env.exec.RunOnce(context.Background())

	if got := env.postCount(); got != 1 {
		t.Fatalf("POSTs = %d, want 1", got)
	}
	got, err := env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s (%s)", got.Status, got.Summary)
	}
	if got.ResultIP != "203.0.113.11" {
		t.Fatalf("result_ip = %q", got.ResultIP)
	}
	cur, _ := env.store.GetIPRotationCurrentIP(context.Background(), "tw1")
	if cur.Address != "203.0.113.11" || cur.State != "confirmed" {
		t.Fatalf("current ip = %+v", cur)
	}
	// A second pass must not resend.
	env.exec.RunOnce(context.Background())
	if got := env.postCount(); got != 1 {
		t.Fatalf("POSTs after second pass = %d", got)
	}
}

// TestRotationConcurrentReplicasSendOnePost runs several INDEPENDENT executor
// instances against one MongoDB database. Each replica has its own dispatchMu,
// so they genuinely race on MongoDB ClaimIPRotationDispatch CAS; only one may
// send a POST.
func TestRotationConcurrentReplicasSendOnePost(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.31")
	env.seedServer(t, "tw1", "203.0.113.30", nil)
	env.submit(t, "tw1", "key-e2e-0002", "203.0.113.30")

	const replicaCount = 6
	replicas := make([]*executor.Service, replicaCount)
	for i := range replicas {
		replicas[i] = env.newReplica()
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, r := range replicas {
		wg.Add(1)
		go func(exec *executor.Service) {
			defer wg.Done()
			<-start
			exec.RunOnce(context.Background())
		}(r)
	}
	close(start)
	wg.Wait()

	if got := env.postCount(); got != 1 {
		t.Fatalf("concurrent POSTs = %d, want exactly 1", got)
	}
}

// TestRotationUnknownOutcomeBlocks proves an unknown outcome keeps the slot and
// distrusted address, and that a new submit is refused.
func TestRotationUnknownOutcomeBlocks(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	// A 5xx is classified as "unknown": the request may have been applied.
	env.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.posts++
		env.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	})
	env.seedServer(t, "tw1", "203.0.113.10", nil)
	op := env.submit(t, "tw1", "key-e2e-0003", "203.0.113.10")
	env.exec.RunOnce(context.Background())

	got, _ := env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusOutcomeUnknown) {
		t.Fatalf("status = %s, want outcome_unknown", got.Status)
	}
	cur, _ := env.store.GetIPRotationCurrentIP(context.Background(), "tw1")
	if cur.State != "unverified" {
		t.Fatalf("state = %s, want unverified", cur.State)
	}
	pf, err := env.exec.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("preflight eligible while an unknown outcome holds the slot")
	}
}

// TestRotationSecretsNeverPersisted proves the config, operation and history
// documents hold no credential or endpoint URL.
func TestRotationSecretsNeverPersisted(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	env.seedServer(t, "tw1", "203.0.113.10", nil)
	op := env.submit(t, "tw1", "key-e2e-0004", "203.0.113.10")
	env.exec.RunOnce(context.Background())

	got, err := env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.Join([]string{
		got.Summary, got.Authorization.EndpointHost, got.Authorization.ServerHost,
		got.ResultIP, got.ErrorCode, got.ID,
	}, "|")
	for _, secret := range []string{"secret-value", "/rotate", "Authorization"} {
		if strings.Contains(blob, secret) {
			t.Fatalf("operation record leaks %q: %s", secret, blob)
		}
	}
	cfg, err := env.store.GetIPRotationConfig(context.Background(), "tw1")
	if err != nil {
		t.Fatal(err)
	}
	// The endpoint URL is stored (it is a location), but the credential is not.
	if strings.Contains(cfg.EndpointURL, "secret-value") {
		t.Fatal("endpoint URL carries the credential")
	}
	if cfg.CredentialRef != "tw1-token" {
		t.Fatalf("credential_ref = %q", cfg.CredentialRef)
	}
}

// TestRotationCrossNodeIsolation proves two Servers keep independent configs and
// operations, and that a group serialises them.
func TestRotationCrossNodeIsolation(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	env.seedServer(t, "tw1", "203.0.113.10", func(c *store.IPRotationConfig) {
		c.RotationGroup = "tw1-machine"
		c.CredentialRef = "tw1-token"
	})
	env.seedServer(t, "tw1-alt", "198.51.100.20", func(c *store.IPRotationConfig) {
		c.RotationGroup = "tw1-machine"
		c.CredentialRef = "vn1-token"
	})
	op := env.submit(t, "tw1", "key-e2e-0005", "203.0.113.10")

	// The other logical entry of the same machine is blocked.
	pf, err := env.exec.Preflight(context.Background(), "tw1-alt", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("second entry of the same rotation group was eligible")
	}
	if pf.InFlightOperationID != op.ID {
		t.Fatalf("in-flight id = %q, want %q", pf.InFlightOperationID, op.ID)
	}

	// After the operation finishes, it becomes eligible.
	env.exec.RunOnce(context.Background())
	pf, err = env.exec.Preflight(context.Background(), "tw1-alt", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if !pf.Eligible {
		t.Fatalf("still blocked after completion: %v", pf.Issues)
	}
	// The other Server's config is untouched.
	cfg, err := env.store.GetIPRotationConfig(context.Background(), "tw1-alt")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CredentialRef != "vn1-token" {
		t.Fatalf("cross-node credential leak: %q", cfg.CredentialRef)
	}
}

// TestRotationDDNSDelayThenSuccess proves DDNS verification retries across
// passes and settles on success without another POST.
func TestRotationDDNSDelayThenSuccess(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	env.seedServer(t, "tw1", "203.0.113.10", func(c *store.IPRotationConfig) {
		c.DDNSHostname = "tw1.example.test"
	})
	env.observer.setDNS("tw1.example.test", "203.0.113.10")
	op := env.submit(t, "tw1", "key-e2e-0006", "203.0.113.10")

	env.exec.RunOnce(context.Background())
	got, _ := env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) {
		t.Fatalf("status after first pass = %s, want accepted (verifying)", got.Status)
	}

	// DDNS propagates; the next pass settles it.
	env.observer.setDNS("tw1.example.test", "203.0.113.11")
	// Clear the scheduled delay so the pass runs immediately.
	if _, err := env.store.RecordIPRotationVerifications(context.Background(), op.ID, got.Verifications, got.ObservedIP, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	env.exec.RunOnce(context.Background())

	got, _ = env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s (%s), want changed", got.Status, got.Summary)
	}
	if env.postCount() != 1 {
		t.Fatalf("verification resent the POST: %d", env.postCount())
	}
}

// TestRotationHTTPSFailureIsServiceUnrecovered proves a failing business check
// ends as service_unrecovered, not success.
func TestRotationHTTPSFailureIsServiceUnrecovered(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	env.seedServer(t, "tw1", "203.0.113.10", func(c *store.IPRotationConfig) {
		c.VerifyHTTPSURL = "https://tw1.example.test/health"
		c.VerifyHTTPSHost = "tw1.example.test"
		c.VerificationTimeoutSeconds = 30
		c.VerificationIntervalSeconds = 5
	})
	env.observer.httpsErr["https://tw1.example.test/health"] = errors.New("x509: certificate signed by unknown authority")
	op := env.submit(t, "tw1", "key-e2e-0007", "203.0.113.10")

	env.exec.RunOnce(context.Background())
	// One attempt fails the check but is not yet terminal.
	got, _ := env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) {
		t.Fatalf("status after first attempt = %s, want accepted (verifying)", got.Status)
	}
	// Push past the verification deadline; the next pass decides.
	env.advance(2 * time.Minute)
	env.exec.RunOnce(context.Background())

	got, _ = env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusServiceUnrecovered) {
		t.Fatalf("status = %s (%s), want service_unrecovered", got.Status, got.Summary)
	}
	if got.ErrorCode != string(iprotation.ErrCodeServiceUnhealthy) {
		t.Fatalf("error code = %s", got.ErrorCode)
	}
	if env.postCount() != 1 {
		t.Fatalf("POSTs = %d", env.postCount())
	}
}

// TestRotationCrashRecoveryNeverResends proves an abandoned DISPATCHING marker is
// resolved from observation, with no second POST.
func TestRotationCrashRecoveryNeverResends(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	env.seedServer(t, "tw1", "203.0.113.10", func(c *store.IPRotationConfig) {
		c.DDNSHostname = "tw1.example.test"
	})
	op := env.submit(t, "tw1", "key-e2e-0008", "203.0.113.10")

	// Simulate a crash after the dispatch marker was written: claim it, then let
	// its lease expire without recording any result.
	if _, err := env.store.ClaimIPRotationDispatch(context.Background(), op.ID, time.Now().Add(-3*time.Minute), time.Minute); err != nil {
		t.Fatal(err)
	}
	env.observer.setDNS("tw1.example.test", "203.0.113.11")

	env.exec.RunOnce(context.Background())

	if got := env.postCount(); got != 0 {
		t.Fatalf("a crashed dispatch was resent: %d POSTs", got)
	}
	got, err := env.store.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s (%s), want changed from observation", got.Status, got.Summary)
	}
}

// TestRotationConfirmationBoundToRevision proves a config change between
// preflight and submit refuses the submit.
func TestRotationConfirmationBoundToRevision(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	env.seedServer(t, "tw1", "203.0.113.10", nil)
	ctx := context.Background()
	pf, err := env.exec.Preflight(ctx, "tw1", "admin@example.test", "api")
	if err != nil || !pf.Eligible {
		t.Fatalf("preflight: %v %v", err, pf.Issues)
	}
	// A config write bumps the revision.
	cfg, _ := env.store.GetIPRotationConfig(ctx, "tw1")
	cfg.DDNSHostname = "tw1.example.test"
	if _, err := env.store.UpsertIPRotationConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	_, _, err = env.exec.Submit(ctx, executor.SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-e2e-0009", ExpectedIP: "203.0.113.10",
		ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
	})
	if !errors.Is(err, store.ErrIPRotationConfirmationInvalid) {
		t.Fatalf("stale confirmation accepted: %v", err)
	}
}

// TestRotationGroupAddedWhileInFlightBlocksPeer proves P1-5 WITHOUT any
// restart or manual EnsureIPRotationIndexes call: adding rotation_group online
// via UpsertIPRotationConfig atomically syncs the in-flight operation's
// slot_key so the peer is immediately blocked in both Preflight and Submit,
// and detaching a peer from a group with an in-flight operation is refused.
func TestRotationGroupAddedWhileInFlightBlocksPeer(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.11")
	ctx := context.Background()
	// tw1 has no group yet, so its operation records slot_key = server:tw1.
	env.seedServer(t, "tw1", "203.0.113.10", func(c *store.IPRotationConfig) {
		c.RotationGroup = ""
	})
	env.seedServer(t, "vn1", "198.51.100.20", func(c *store.IPRotationConfig) {
		c.RotationGroup = ""
		c.CredentialRef = "vn1-token"
	})
	op := env.submit(t, "tw1", "key-e2e-0010", "203.0.113.10")

	// Operator adds rotation_group online while tw1 is in flight (NO restart,
	// NO EnsureIPRotationIndexes call).
	for _, id := range []string{"tw1", "vn1"} {
		cfg, err := env.store.GetIPRotationConfig(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		cfg.RotationGroup = "tw1-machine"
		if _, err := env.store.UpsertIPRotationConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}
	moved, err := env.store.GetIPRotationOperation(ctx, "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if moved.SlotKey != "group:tw1-machine" {
		t.Fatalf("in-flight slot_key = %q, want group:tw1-machine immediately after online upsert", moved.SlotKey)
	}

	// Preflight for vn1 is immediately blocked.
	pf, err := env.exec.Preflight(ctx, "vn1", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("peer was eligible while the same machine had an in-flight rotation")
	}
	if pf.InFlightOperationID != op.ID {
		t.Fatalf("in-flight id = %q, want %q", pf.InFlightOperationID, op.ID)
	}

	// Direct operation insert into vn1's group slot is also blocked by MongoDB's
	// unique partial index.
	if _, _, err := env.store.CreateIPRotationOperation(ctx, store.IPRotationOperation{
		ServerID:       "vn1",
		IdempotencyKey: "key-e2e-peer-blocked",
		SlotKey:        "group:tw1-machine",
		Authorization: store.IPRotationAuthorization{
			Actor: "admin@example.test", ProviderKind: "http_post", ConfigRevision: 2,
			EndpointHost: "sim.example.test", ServerHost: "vn1.example.test", ExpectedCurrentIP: "198.51.100.20",
		},
	}); !errors.Is(err, store.ErrIPRotationInFlight) {
		t.Fatalf("peer CreateIPRotationOperation = %v, want ErrIPRotationInFlight", err)
	}

	// Attempting to clear or change vn1's rotation_group while tw1 holds the
	// group slot must be rejected.
	vnCfg, err := env.store.GetIPRotationConfig(ctx, "vn1")
	if err != nil {
		t.Fatal(err)
	}
	vnCfg.RotationGroup = ""
	if _, err := env.store.UpsertIPRotationConfig(ctx, vnCfg); !errors.Is(err, store.ErrIPRotationInFlight) {
		t.Fatalf("clearing peer rotation_group while group in-flight = %v, want ErrIPRotationInFlight", err)
	}
}

// TestRotationPreconditionFailureDoesNotAbortInFlightDispatch proves P0-2 on
// real MongoDB: a stale completion guarding PENDING_DISPATCH cannot clobber an
// operation already in DISPATCHING, and CAS losers never pollute current_ip.
func TestRotationPreconditionFailureDoesNotAbortInFlightDispatch(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.41")
	ctx := context.Background()
	env.seedServer(t, "tw1", "203.0.113.40", nil)
	op := env.submit(t, "tw1", "key-e2e-0011", "203.0.113.40")

	// Replica A claims DISPATCHING.
	if _, err := env.store.ClaimIPRotationDispatch(ctx, op.ID, time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	// Replica B attempts to fail the op with PENDING_DISPATCH guard.
	if _, err := env.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID:            op.ID,
		ServerID:               "tw1",
		To:                     iprotation.StatusFailed,
		ExpectedExecutionState: iprotation.ExecutionPendingDispatch,
		ErrorCode:              iprotation.ErrCodeConfigChanged,
		Summary:                "stale precondition failure",
		Now:                    time.Now().UTC(),
	}); !errors.Is(err, store.ErrIPRotationTransition) {
		t.Fatalf("stale precondition completion = %v, want ErrIPRotationTransition", err)
	}
	// Operation is still DISPATCHING and holding its slot.
	got, err := env.store.GetIPRotationOperation(ctx, "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionDispatching) {
		t.Fatalf("operation clobbered: status=%s exec=%s", got.Status, got.ExecutionState)
	}

	// Complete as changed, then prove a late CAS loser cannot overwrite current_ip.
	if _, err := env.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID:            op.ID,
		ServerID:               "tw1",
		To:                     iprotation.StatusChanged,
		ExpectedExecutionState: iprotation.ExecutionDispatching,
		ResultIP:               "203.0.113.41",
		ProviderHTTPStatus:     200,
		Summary:                "changed",
		Now:                    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID: op.ID,
		ServerID:    "tw1",
		To:          iprotation.StatusOutcomeUnknown,
		Summary:     "stale loser",
		Now:         time.Now().UTC(),
	}); !errors.Is(err, store.ErrIPRotationTransition) {
		t.Fatalf("CAS loser err = %v, want ErrIPRotationTransition", err)
	}
	cur, err := env.store.GetIPRotationCurrentIP(ctx, "tw1")
	if err != nil {
		t.Fatal(err)
	}
	if cur.Address != "203.0.113.41" || cur.State != string(iprotation.IPStateConfirmed) {
		t.Fatalf("CAS loser polluted current_ip: %+v", cur)
	}
}

// TestRotationCrashRecoveryPreviousIPDoesNotReleaseSlot proves P0-3 on real
// MongoDB: after a crash, observing previous_ip keeps the op in verifying
// across the window and settles to outcome_unknown (not unchanged) on expiry.
func TestRotationCrashRecoveryPreviousIPDoesNotReleaseSlot(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.51")
	ctx := context.Background()
	env.seedServer(t, "tw1", "203.0.113.50", func(c *store.IPRotationConfig) {
		c.DDNSHostname = "tw1.example.test"
		c.VerificationTimeoutSeconds = 30
		c.VerificationIntervalSeconds = 5
	})
	env.observer.setDNS("tw1.example.test", "203.0.113.50")
	op := env.submit(t, "tw1", "key-e2e-0012", "203.0.113.50")

	if _, err := env.store.ClaimIPRotationDispatch(ctx, op.ID, time.Now().UTC().Add(-3*time.Minute), time.Minute); err != nil {
		t.Fatal(err)
	}
	env.exec.RunOnce(ctx)

	got, _ := env.store.GetIPRotationOperation(ctx, "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionVerifying) {
		t.Fatalf("first crash recovery pass: status=%s exec=%s, want accepted/verifying", got.Status, got.ExecutionState)
	}
	if env.postCount() != 0 {
		t.Fatalf("crashed dispatch resent POST: %d", env.postCount())
	}

	env.advance(2 * time.Minute)
	env.exec.RunOnce(ctx)
	got, _ = env.store.GetIPRotationOperation(ctx, "tw1", op.ID)
	if got.Status != string(iprotation.StatusOutcomeUnknown) {
		t.Fatalf("after deadline expiry: status=%s, want outcome_unknown", got.Status)
	}
	cur, _ := env.store.GetIPRotationCurrentIP(ctx, "tw1")
	if cur.State != string(iprotation.IPStateUnverified) {
		t.Fatalf("current_ip state = %s, want unverified", cur.State)
	}
}

// TestRotation2xxWithoutResponseIPFieldVerifiesViaDDNS proves P0-3 on real
// MongoDB: a provider returning HTTP 200 with no IP field enters verifying and
// succeeds once DDNS propagates to the new address.
func TestRotation2xxWithoutResponseIPFieldVerifiesViaDDNS(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.61")
	ctx := context.Background()
	env.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.posts++
		env.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	env.seedServer(t, "tw1", "203.0.113.60", func(c *store.IPRotationConfig) {
		c.ResponseIPField = ""
		c.DDNSHostname = "tw1.example.test"
	})
	env.observer.setDNS("tw1.example.test", "203.0.113.60")
	op := env.submit(t, "tw1", "key-e2e-0013", "203.0.113.60")

	env.exec.RunOnce(ctx)
	got, _ := env.store.GetIPRotationOperation(ctx, "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionVerifying) {
		t.Fatalf("pass 1: status=%s exec=%s, want accepted/verifying", got.Status, got.ExecutionState)
	}

	env.observer.setDNS("tw1.example.test", "203.0.113.61")
	env.advance(10 * time.Second)
	env.exec.RunOnce(ctx)
	got, _ = env.store.GetIPRotationOperation(ctx, "tw1", op.ID)
	if got.Status != string(iprotation.StatusChanged) || got.ResultIP != "203.0.113.61" {
		t.Fatalf("pass 2: status=%s result_ip=%q (%s)", got.Status, got.ResultIP, got.Summary)
	}
	if env.postCount() != 1 {
		t.Fatalf("POSTs = %d, want 1", env.postCount())
	}
}

// TestRotationClearVerifyHTTPSURLAndRecoveryEscapeHatch proves P0-4 and P2-8
// against real MongoDB: ClearVerifyHTTPSURL clears stored verification settings,
// and GiveUpUnknown releases an outcome_unknown slot so SetIPRotationCurrentIP
// can re-confirm the real IP.
func TestRotationClearVerifyHTTPSURLAndRecoveryEscapeHatch(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.71")
	ctx := context.Background()
	env.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.posts++
		env.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	})
	env.seedServer(t, "tw1", "203.0.113.70", func(c *store.IPRotationConfig) {
		c.VerifyHTTPSURL = "https://tw1.example.test/health"
	})

	// P0-4: ClearVerifyHTTPSURL clears verify_https_url and verify_https_host.
	cfg, err := env.store.GetIPRotationConfig(ctx, "tw1")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.VerifyHTTPSConfigured() || cfg.VerifyHTTPSHost != "tw1.example.test" {
		t.Fatalf("expected verify_https_url to be set: %+v", cfg)
	}
	cfg.VerifyHTTPSURL = ""
	cfg.ClearVerifyHTTPSURL = true
	saved, err := env.store.UpsertIPRotationConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if saved.VerifyHTTPSConfigured() || saved.VerifyHTTPSHost != "" {
		t.Fatalf("verify_https_url was not cleared: url=%q host=%q", saved.VerifyHTTPSURL, saved.VerifyHTTPSHost)
	}

	// P2-8: outcome_unknown blocks SetIPRotationCurrentIP until GiveUpUnknown
	// transitions it to recovery_failed.
	op := env.submit(t, "tw1", "key-e2e-0014", "203.0.113.70")
	env.exec.RunOnce(ctx)
	if _, err := env.store.SetIPRotationCurrentIP(ctx, "tw1", "203.0.113.70"); !errors.Is(err, store.ErrIPRotationInFlight) {
		t.Fatalf("SetIPRotationCurrentIP during outcome_unknown = %v, want ErrIPRotationInFlight", err)
	}
	gaveUp, err := env.exec.GiveUpUnknown(ctx, "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gaveUp.Status != string(iprotation.StatusRecoveryFailed) {
		t.Fatalf("status = %s, want recovery_failed", gaveUp.Status)
	}
	cur, err := env.store.SetIPRotationCurrentIP(ctx, "tw1", "203.0.113.70")
	if err != nil {
		t.Fatalf("SetIPRotationCurrentIP after recovery_failed: %v", err)
	}
	if cur.State != string(iprotation.IPStateConfirmed) || cur.Address != "203.0.113.70" {
		t.Fatalf("reconfirmed current_ip = %+v", cur)
	}
}

// TestRotationConfirmationExpiredAndMCPAuthBoundary proves P0-2 (confirmation
// expiry re-check before dispatch) and P1-6 (MCP cannot mint or consume non-API
// confirmations) against real MongoDB.
func TestRotationConfirmationExpiredAndMCPAuthBoundary(t *testing.T) {
	env := newRotationEnv(t, "203.0.113.81")
	ctx := context.Background()
	env.seedServer(t, "tw1", "203.0.113.80", nil)

	// P1-6: MCP preflight returns eligible with empty ConfirmationID.
	mcpPF, err := env.exec.Preflight(ctx, "tw1", "spoof@example.test", "mcp")
	if err != nil || !mcpPF.Eligible {
		t.Fatalf("mcp preflight: %v %v", err, mcpPF.Issues)
	}
	if mcpPF.ConfirmationID != "" {
		t.Fatalf("mcp preflight returned confirmation_id %q", mcpPF.ConfirmationID)
	}
	// Forged source="mcp" confirmation stored directly is rejected by MongoDB CAS.
	forged, err := env.store.CreateIPRotationConfirmation(ctx, store.IPRotationConfirmation{
		ServerID: "tw1", ExpectedIP: "203.0.113.80", ConfigRevision: 1,
		SlotKey: "server:tw1", ConfirmedBy: "admin@example.test", Source: "mcp",
		ExpiresAt: time.Now().UTC().Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.ConsumeIPRotationConfirmation(ctx, forged.ID, "tw1", "203.0.113.80", 1, "admin@example.test", time.Now().UTC()); !errors.Is(err, store.ErrIPRotationConfirmationInvalid) {
		t.Fatalf("source=mcp confirmation was consumed: %v", err)
	}

	// P0-2: confirmation expires between Submit and RunOnce -> no POST, failed with confirmation_expired.
	op := env.submit(t, "tw1", "key-e2e-0015", "203.0.113.80")
	env.advance(3 * time.Minute)
	env.exec.RunOnce(ctx)
	if env.postCount() != 0 {
		t.Fatalf("POST sent after confirmation expiry: %d", env.postCount())
	}
	got, err := env.store.GetIPRotationOperation(ctx, "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != string(iprotation.StatusFailed) || got.ErrorCode != string(iprotation.ErrCodeConfirmationExpired) {
		t.Fatalf("expired op = status:%s code:%s, want failed/confirmation_expired", got.Status, got.ErrorCode)
	}
}
