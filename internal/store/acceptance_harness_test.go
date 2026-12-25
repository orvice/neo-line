package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/bootstrap"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/iprotation/httppost"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/notify"
	"github.com/orvice/neo-line/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// This file is the ZOO-16 (KON-324) end-to-end acceptance harness.
//
// It drives the real production chain, with only three deliberate fakes:
//
//	POST /api/webhooks/grafana   real Gin handler + real authenticator
//	  -> grafanawebhook.Processor real normalizer / classifier / mapper / store
//	  -> MongoDB                  real, throwaway database
//	  -> WakeupSinkSlot           real late-bound sink (does no work)
//	  -> automation.Consumer      real cursor scan
//	  -> automation.Engine        real guard pipeline
//	  -> automation.ApprovalService real approval CAS + compensation
//	  -> executor.Service         real at-most-once dispatch + real guard slot
//	  -> httppost.Provider        real provider, pointed at a local httptest server
//
// The fakes are the fake provider endpoint (which counts POSTs), the DNS/HTTPS
// observer, and the notification sender. Nothing here reaches Grafana, a real
// provider, a production credential or the network.
//
// Every scenario asserts the fake provider's POST count: "no rotation happened" is
// exactly "no POST was sent".

// Acceptance-matrix constants. Addresses are RFC 5737 documentation ranges only.
const (
	accOldIP         = "203.0.113.9"   // TEST-NET-3, the confirmed starting address
	accNewIP         = "203.0.113.77"  // the address a successful rotation reports
	accOtherIP       = "203.0.113.200" // "the address changed underneath us"
	accWebhookToken  = "test-secret-webhook-token-2f9a"
	accCredential    = "test-secret-credential-4b7c"
	accCredentialRef = "acc-test-ref"
	accSourceID      = "e2e-acceptance"
)

// accProviderMode selects how the fake endpoint answers.
type accProviderMode int

const (
	accProviderOK accProviderMode = iota
	// accProviderServerError answers 500: the POST was sent but the result is
	// unknown, which is what drives the outcome_unknown lock.
	accProviderServerError
)

// accHarness is the whole stack under test.
type accHarness struct {
	t      *testing.T
	store  *store.MongoStore
	db     *mongo.Database
	alerts *grafanawebhook.MongoStore

	webhook   *gin.Engine
	processor *grafanawebhook.Processor
	sinkSlot  *bootstrap.WakeupSinkSlot
	guardSlot *bootstrap.AutomationGuardSlot

	engine    *automation.Engine
	approvals *automation.ApprovalService
	consumer  *automation.Consumer
	exec      *executor.Service

	observer *accObserver
	provider *httptest.Server
	notifier *notify.RecordingSender

	mu           sync.Mutex
	posts        int
	providerMode accProviderMode
	responseIP   string
	clockOffset  time.Duration
}

// newAccHarness builds the complete stack over a fresh throwaway database.
func newAccHarness(t *testing.T) *accHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	st, db := newAcceptanceStore(t)

	h := &accHarness{t: t, store: st, db: db, responseIP: accNewIP, providerMode: accProviderOK}
	h.observer = &accObserver{dns: map[string][]string{}, httpsErr: map[string]error{}}
	h.notifier = &notify.RecordingSender{}
	h.alerts = grafanawebhook.NewMongoStore(db)

	h.provider = httptest.NewTLSServer(http.HandlerFunc(h.serveProvider))
	t.Cleanup(h.provider.Close)

	// The executor is built first (the engine needs it as a submitter) with the
	// late-bound guard slot, exactly as cmd/server/main.go does.
	h.guardSlot = bootstrap.NewAutomationGuardSlot()
	h.exec = h.newExecutor()

	h.buildWebhook()
	h.buildAutomation()
	return h
}

// newExecutor builds a real executor wired to the fake provider. Calling it again
// yields an independent replica: separate dispatchMu, same store, provider and
// clock, so cross-replica safety is exercised through MongoDB CAS.
func (h *accHarness) newExecutor() *executor.Service {
	policy := httppost.Policy{
		// Simulator-only switches: the fake endpoint is loopback over TLS with a
		// self-signed certificate.
		AllowInsecureHTTP:        true,
		AllowPrivateDestinations: true,
		RootCAs:                  h.provider.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
	}
	creds := accCredentials{accCredentialRef: accCredential}
	return executor.New(
		h.store,
		accProviderFactory{configs: h.store, policy: policy, creds: creds},
		h.observer,
		func(_ context.Context, ref string) error {
			if ref == "" {
				return nil
			}
			if _, ok := creds[ref]; !ok {
				return httppost.ErrCredentialUnavailable
			}
			return nil
		},
		nil,
		executor.Config{
			PollInterval:             time.Second,
			ConfirmationTTL:          2 * time.Minute,
			DispatchLease:            time.Minute,
			BatchSize:                50,
			AllowPrivateDestinations: true,
			Clock:                    h.now,
		},
		executor.WithAutomationGuard(h.guardSlot),
	)
}

// buildWebhook mounts the real HTTP handler at the real path.
func (h *accHarness) buildWebhook() {
	h.sinkSlot = bootstrap.NewWakeupSinkSlot()
	h.processor = grafanawebhook.NewProcessor(
		h.alerts,
		grafanawebhook.NewNormalizer(accSourceID, grafanawebhook.WithMapper(
			grafanawebhook.NewMapper(h.alerts, h.alerts),
		)),
		grafanawebhook.WithProcessorClock(accClock(h.now)),
		grafanawebhook.WithProcessorSink(h.sinkSlot),
	)
	metrics, err := grafanawebhook.NewMetrics(prometheus.NewRegistry())
	if err != nil {
		h.t.Fatalf("webhook metrics: %v", err)
	}
	handler := grafanawebhook.NewHandler(grafanawebhook.HandlerConfig{
		// Bearer-only auth: without HMAC there is no trusted timestamp, so the
		// transport replay guard is intentionally not required (the handler
		// documents why: it cannot tell a replay from a legitimate Grafana retry).
		// Duplicate deliveries are deduplicated semantically by the store, which is
		// exactly what the duplicate-delivery scenario asserts.
		Auth:      grafanawebhook.NewAuthenticator(grafanawebhook.AuthenticatorConfig{BearerToken: accWebhookToken}).WithClock(accClock(h.now)),
		Processor: h.processor,
		Metrics:   metrics,
		Audit:     grafanawebhook.NewStoreAuditSink(grafanawebhook.NewMongoAuditWriter(h.db), "test-se"),
		Clock:     accClock(h.now),
	})
	h.webhook = gin.New()
	h.webhook.POST(grafanawebhook.WebhookPath, handler.Handle)
}

// buildAutomation wires the engine, approval service and consumer through the real
// bootstrap composition function.
func (h *accHarness) buildAutomation() {
	logger := accLogger(h.t)
	rt, err := bootstrap.InitIPRotationAutomation(
		bootstrap.IPRotationAutomationConfig{BatchSize: 100},
		h.store, h.alerts, h.alerts, h.exec, h.guardSlot, h.sinkSlot, logger,
	)
	if err != nil {
		h.t.Fatalf("init automation: %v", err)
	}
	if rt == nil {
		h.t.Fatal("automation runtime is nil")
	}
	// The bootstrap builds a real HTTP notifier. These tests must never open a
	// socket, so the engine is rebuilt over the same ports with a recording
	// sender; every other component stays identical.
	h.engine = automation.New(
		h.alerts, h.store, h.store, automation.NewExecutorSubmitter(h.exec),
		automation.WithEventScanner(h.alerts),
		automation.WithNotifier(accNotifier{sender: h.notifier}),
		automation.WithTrackerReader(h.store),
		automation.WithClock(h.now),
		automation.WithLogger(logger),
	)
	h.approvals = automation.NewApprovalService(
		h.store, h.alerts, h.store, h.store, automation.NewExecutorSubmitter(h.exec),
		automation.WithTrackerReader(h.store),
		automation.WithClock(h.now),
		automation.WithLogger(logger),
	)
	h.consumer = automation.NewConsumer(h.engine, h.alerts, h.store, logger, automation.ConsumerConfig{
		BatchSize: 100, Clock: h.now,
	})
	// Re-point the late-bound slots at this pair, exactly as the bootstrap does.
	h.guardSlot.Set(h.engine.NewGuard())
	h.sinkSlot.Set(automation.NewWakeupSink(h.consumer))
}

// serveProvider is the fake rotation endpoint: it counts the POST and answers.
func (h *accHarness) serveProvider(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.posts++
	mode := h.providerMode
	ip := h.responseIP
	h.mu.Unlock()
	if mode == accProviderServerError {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"simulated upstream failure"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"data":{"ip":"` + ip + `"}}`))
}

func (h *accHarness) setProviderMode(m accProviderMode) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.providerMode = m
}

func (h *accHarness) postCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.posts
}

// now is the stack clock: real time plus any test offset, so a test can age an
// event or expire an approval without sleeping.
func (h *accHarness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Now().UTC().Add(h.clockOffset)
}

func (h *accHarness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clockOffset += d
}

// seedServer creates a Server with an enabled, complete rotation config and a
// confirmed current address.
func (h *accHarness) seedServer(serverID string, mutate func(*store.IPRotationConfig)) {
	h.t.Helper()
	h.seedServerNamed(serverID, serverID, mutate)
}

// seedServerNamed creates a Server whose stored id and display name differ, which is
// how a protected host (tw1 / vn1 / ph1) is given the wire identity a fixture
// resolves to.
func (h *accHarness) seedServerNamed(serverID, name string, mutate func(*store.IPRotationConfig)) {
	h.t.Helper()
	ctx := context.Background()
	if _, err := h.store.CreateServer(ctx, store.Server{
		ID: serverID, Name: name, Host: name + ".example.test", Enabled: true,
	}); err != nil {
		h.t.Fatalf("create server %s: %v", serverID, err)
	}
	cfg := store.IPRotationConfig{
		ServerID: serverID, Enabled: true, ProviderKind: "http_post",
		EndpointURL:   h.provider.URL + "/rotate",
		EndpointHost:  strings.TrimPrefix(h.provider.URL, "https://"),
		CredentialRef: accCredentialRef, TimeoutSeconds: 5, SuccessStatusCodes: []uint32{200},
		ResponseIPField:            "data.ip",
		VerificationTimeoutSeconds: 60, VerificationIntervalSeconds: 5,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	if _, err := h.store.UpsertIPRotationConfig(ctx, cfg); err != nil {
		h.t.Fatalf("upsert config %s: %v", serverID, err)
	}
	if _, err := h.store.SetIPRotationCurrentIP(ctx, serverID, accOldIP); err != nil {
		h.t.Fatalf("set current ip %s: %v", serverID, err)
	}
}

// renameServer updates a Server's display name, so a test can label the fixture's
// wire identity as the protected host it represents.
func (h *accHarness) renameServer(serverID, name string) {
	h.t.Helper()
	ctx := context.Background()
	srv, err := h.store.GetServer(ctx, serverID)
	if err != nil {
		h.t.Fatalf("get server %s: %v", serverID, err)
	}
	srv.Name = name
	srv.Host = name + ".example.test"
	if _, err := h.store.UpdateServer(ctx, serverID, srv); err != nil {
		h.t.Fatalf("rename server %s: %v", serverID, err)
	}
}

// seedMapping registers the node alias the firing fixture uses.
func (h *accHarness) seedMapping(node, serverID string) {
	h.t.Helper()
	if _, err := h.alerts.UpsertServerMapping(context.Background(), grafanawebhook.ServerMapping{
		LabelKey: "node", LabelValue: node, ServerID: serverID,
	}); err != nil {
		h.t.Fatalf("upsert mapping %s->%s: %v", node, serverID, err)
	}
}

func (h *accHarness) seedPolicy(p policy.Policy) policy.Policy {
	h.t.Helper()
	created, err := h.store.UpsertIPRotationPolicy(context.Background(), p, 0)
	if err != nil {
		h.t.Fatalf("upsert policy %s: %v", p.ServerID, err)
	}
	return created
}

func (h *accHarness) seedGrant(serverID, grantedBy string) policy.AutoAuthorization {
	h.t.Helper()
	g, err := h.store.GrantIPRotationAutoAuthorization(context.Background(), serverID, grantedBy, nil, "acceptance matrix")
	if err != nil {
		h.t.Fatalf("grant %s: %v", serverID, err)
	}
	return g
}

// accServerID is the Server id the firing fixture resolves to directly via
// labels.server_id. It is the id every rotation fixture in the repository uses, so
// the matrix seeds it and exercises the direct whitelist path.
const accServerID = "srv_11111111-1111-1111-1111-111111111111"

// accActingPolicy is the minimal policy that can act on the firing fixture.
func accActingPolicy(serverID string, mode policy.Mode) policy.Policy {
	return policy.Policy{
		ServerID: serverID, Mode: mode,
		Match:              policy.MatchRules{AlertNames: []string{"NeoLineMonitorDown"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
	}
}

// deliver posts raw JSON to the real webhook and returns the status code.
func (h *accHarness) deliver(body []byte, authorize bool) int {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, grafanawebhook.WebhookPath, strings.NewReader(string(body)))
	req.RemoteAddr = "192.0.2.10:12345"
	req.Header.Set("Content-Type", "application/json")
	if authorize {
		req.Header.Set("Authorization", "Bearer "+accWebhookToken)
	}
	recorder := httptest.NewRecorder()
	h.webhook.ServeHTTP(recorder, req)
	return recorder.Code
}

// deliverFixture posts a repository fixture and requires 202.
func (h *accHarness) deliverFixture(name string) {
	h.t.Helper()
	if code := h.deliver(accFixture(h.t, name), true); code != http.StatusAccepted {
		h.t.Fatalf("%s: webhook status = %d, want 202", name, code)
	}
}

// deliverFiring posts the standard firing fixture.
//
// It is the server_id-direct fixture, which resolves to the fixed id
// srv_11111111-... — the same Server every rotation fixture in the repository uses.
// The Server is seeded with that exact id, so this exercises the labels.server_id
// whitelist path rather than the alias table.
func (h *accHarness) deliverFiring() { h.deliverFixture("firing_server_id.json") }

// deliverResolved posts the resolved fixture of the same episode as deliverFiring:
// same fingerprint and same startsAt, so the same episode_id.
func (h *accHarness) deliverResolved() { h.deliverFixture("resolved_same_episode.json") }

func (h *accHarness) consumeOnce()  { h.consumer.RunOnce(context.Background()) }
func (h *accHarness) dispatchOnce() { h.exec.RunOnce(context.Background()) }

// settle runs the consumer then the executor: the normal order of operations.
func (h *accHarness) settle() {
	h.consumeOnce()
	h.dispatchOnce()
}

// events returns every recorded alert event.
func (h *accHarness) events() []grafanawebhook.NormalizedAlertEvent {
	h.t.Helper()
	out, _, err := h.alerts.ListAlertEvents(context.Background(), grafanawebhook.AlertEventFilter{}, 200, "")
	if err != nil {
		h.t.Fatalf("list alert events: %v", err)
	}
	return out
}

// firingEventID returns the event id of the single actionable firing event.
func (h *accHarness) firingEventID() string {
	h.t.Helper()
	for _, e := range h.events() {
		if e.IsActionableAlert() {
			return e.EventID
		}
	}
	h.t.Fatal("no actionable firing event was recorded")
	return ""
}

// episodeIDOf returns the episode id of an event id.
func (h *accHarness) episodeIDOf(eventID string) string {
	h.t.Helper()
	e, err := h.alerts.GetAlertEvent(context.Background(), eventID)
	if err != nil {
		h.t.Fatalf("get event %s: %v", eventID, err)
	}
	return e.EpisodeID
}

func (h *accHarness) decisions() []policy.Decision {
	h.t.Helper()
	out, _, err := h.store.ListIPRotationPolicyDecisions(context.Background(), "", "", 200, "")
	if err != nil {
		h.t.Fatalf("list decisions: %v", err)
	}
	return out
}

func (h *accHarness) operations() []store.IPRotationOperation {
	h.t.Helper()
	cur, err := h.db.Collection("ip_rotation_operations").Find(context.Background(), bson.M{})
	if err != nil {
		h.t.Fatalf("find operations: %v", err)
	}
	var out []store.IPRotationOperation
	if err := cur.All(context.Background(), &out); err != nil {
		h.t.Fatalf("decode operations: %v", err)
	}
	return out
}

func (h *accHarness) operationCount() int { return len(h.operations()) }

func (h *accHarness) approvalsList() []policy.Approval {
	h.t.Helper()
	out, _, err := h.store.ListIPRotationApprovals(context.Background(), store.IPRotationApprovalFilter{}, 200, "")
	if err != nil {
		h.t.Fatalf("list approvals: %v", err)
	}
	return out
}

func (h *accHarness) notificationCount() int { return len(h.notifier.Deliveries()) }

// assertNoPost is the central assertion: a refused action must leave the provider
// untouched.
func (h *accHarness) assertNoPost(scenario string) {
	h.t.Helper()
	if got := h.postCount(); got != 0 {
		h.t.Fatalf("%s: fake provider received %d POST(s), want 0", scenario, got)
	}
}

// assertOnePost asserts the one allowed rotation happened exactly once.
func (h *accHarness) assertOnePost(scenario string) {
	h.t.Helper()
	if got := h.postCount(); got != 1 {
		h.t.Fatalf("%s: fake provider received %d POST(s), want exactly 1", scenario, got)
	}
}

// assertNoLeak scans every durable artefact an operator or auditor can read and
// fails if any carries a credential, a full endpoint URL or a raw webhook header.
func (h *accHarness) assertNoLeak(scenario string) {
	h.t.Helper()
	ctx := context.Background()
	var haystack strings.Builder

	for _, d := range h.decisions() {
		haystack.WriteString(d.Summary + "|" + d.ExpectedCurrentIP + "\n")
	}
	for _, a := range h.approvalsList() {
		haystack.WriteString(a.AlertSummary + "|" + a.DecisionReason + "\n")
	}
	for _, op := range h.operations() {
		haystack.WriteString(op.Summary + "|" + op.Authorization.Reason + "|" + op.Authorization.EndpointHost + "\n")
	}
	for _, d := range h.notifier.Deliveries() {
		haystack.Write(d.WebhookJSON)
		haystack.WriteString(d.HumanText + "\n")
	}
	if cur, err := h.db.Collection("audit_logs").Find(ctx, bson.M{}); err == nil {
		var docs []bson.M
		if err := cur.All(ctx, &docs); err == nil {
			for _, doc := range docs {
				raw, _ := bson.MarshalExtJSON(doc, false, false)
				haystack.Write(raw)
				haystack.WriteString("\n")
			}
		}
	}

	rendered := haystack.String()
	forbidden := []string{
		accCredential,         // the fictional provider credential
		accWebhookToken,       // the inbound bearer token
		"Bearer ",             // an authorization header value
		h.provider.URL,        // the complete endpoint URL
		"/rotate",             // the endpoint path
		"test-secret",         // any test secret prefix
		"X-Grafana-Signature", // a sensitive inbound header name
		"super-secret-token",  // a sensitive header value from the fixtures
		"tok_live_abcdef",     // another fixture secret
	}
	for _, bad := range forbidden {
		if strings.Contains(rendered, bad) {
			h.t.Fatalf("%s: durable artefacts leaked %q", scenario, bad)
		}
	}
}

// --- helpers ---

type accClock func() time.Time

func (f accClock) Now() time.Time { return f() }

// accObserver answers DNS and HTTPS checks from maps: no test resolves a real name
// or opens a real TLS connection.
type accObserver struct {
	mu       sync.Mutex
	dns      map[string][]string
	httpsErr map[string]error
}

func (o *accObserver) ResolveIPv4(_ context.Context, hostname string) ([]netip.Addr, error) {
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

func (o *accObserver) CheckHTTPS(_ context.Context, rawURL string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.httpsErr[rawURL]
}

func (o *accObserver) setDNS(host string, ips ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dns[host] = ips
}

// accProviderFactory adapts httppost.Factory to the executor's ProviderFactory.
type accProviderFactory struct {
	configs store.Store
	policy  httppost.Policy
	creds   httppost.CredentialResolver
}

func (f accProviderFactory) ProviderFor(ctx context.Context, serverID string, wantRevision uint64) (iprotation.Provider, error) {
	factory := &httppost.Factory{Configs: f.configs, Credentials: f.creds, Policy: f.policy}
	return factory.ProviderFor(ctx, serverID, wantRevision)
}

type accCredentials map[string]string

func (c accCredentials) Resolve(_ context.Context, ref string) (httppost.Secret, error) {
	v, ok := c[ref]
	if !ok {
		return httppost.Secret{}, httppost.ErrCredentialUnavailable
	}
	return httppost.NewSecret(v), nil
}

// accNotifier adapts notify.RecordingSender to automation.Notifier, so the matrix
// can assert notification content without opening a socket.
type accNotifier struct {
	sender *notify.RecordingSender
}

func (n accNotifier) NotifyDecision(_ context.Context, req automation.NotificationRequest) error {
	body, err := json.Marshal(map[string]string{
		"server_id": req.ServerID, "episode_id": req.EpisodeID, "event_id": req.EventID,
		"mode": string(req.Mode), "outcome": string(req.Outcome),
		"reason_code": string(req.ReasonCode), "summary": req.Summary,
		"approval_id": req.ApprovalID, "operation_id": req.OperationID,
	})
	if err != nil {
		return err
	}
	return n.sender.Send(store.AlertChannel{Type: "webhook", Target: "https://notify.invalid/test"},
		notify.Delivery{WebhookJSON: body, HumanText: req.Summary})
}

// accFixture loads one of the repository's existing simulated Grafana payloads.
//
// Reusing internal/grafanawebhook/testdata keeps the matrix honest: these are the
// same payloads the receiver's own tests use, so the run proves the real normalizer,
// classifier and mapper handle them rather than a hand-written shortcut.
func accFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "grafanawebhook", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

// accMutateFixture loads a fixture and lets the caller adjust it, which is how the
// matrix builds the specific shapes it needs without duplicating whole payloads.
func accMutateFixture(t *testing.T, name string, mutate func(payload, alert map[string]any)) []byte {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(accFixture(t, name), &payload); err != nil {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
	alerts, _ := payload["alerts"].([]any)
	if len(alerts) == 0 {
		t.Fatalf("fixture %s has no alerts", name)
	}
	alert, _ := alerts[0].(map[string]any)
	if alert == nil {
		t.Fatalf("fixture %s alert is not an object", name)
	}
	mutate(payload, alert)
	out, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode mutated fixture: %v", err)
	}
	return out
}

// accLogger discards logs unless E2E_VERBOSE is set.
func accLogger(t *testing.T) *slog.Logger {
	t.Helper()
	if os.Getenv("E2E_VERBOSE") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
