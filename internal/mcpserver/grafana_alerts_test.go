package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/store"
)

const alertMCPToken = "alert-test-token-abcdef"

// alertStore is the in-memory store.Store stub for the alert tool tests. It
// serves MCP token validation and records audit entries; any other method would
// panic through the embedded nil interface, which proves the tool never reached
// unrelated storage.
type alertStore struct {
	store.Store

	mu     sync.Mutex
	audits []store.AuditLog
}

func (s *alertStore) ValidateMcpToken(_ context.Context, plaintext string) (bool, error) {
	return plaintext == alertMCPToken, nil
}

func (s *alertStore) CountMcpTokens(context.Context) (int64, error) { return 1, nil }

func (s *alertStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, entry)
	return nil
}

func (s *alertStore) auditsFor(action string) []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.AuditLog
	for _, entry := range s.audits {
		if entry.Action == action {
			out = append(out, entry)
		}
	}
	return out
}

var alertFixtureTime = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

const (
	alertServerTW1 = "srv_11111111-1111-1111-1111-111111111111"
	alertServerTW2 = "srv_22222222-2222-2222-2222-222222222222"
)

// alertEnv is a live MCP endpoint backed by an in-memory grafanawebhook store.
type alertEnv struct {
	st     *alertStore
	alerts *grafanawebhook.MemoryStore
	url    string
}

func newAlertEnv(t *testing.T) *alertEnv {
	t.Helper()
	t.Setenv("MCP_AUTH_TOKEN", alertMCPToken)
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")

	mem := grafanawebhook.NewMemoryStore(grafanawebhook.WithMemoryServers(alertServerTW1, alertServerTW2))
	seedMCPAlertEvents(t, mem)
	st := &alertStore{}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil, WithGrafanaAlertQuery(mem))
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return &alertEnv{st: st, alerts: mem, url: ts.URL + "/api/mcp"}
}

// alertClient connects an MCP client that always presents the valid token.
func (e *alertEnv) alertClient(t *testing.T) *client {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+alertMCPToken)
		return http.DefaultTransport.RoundTrip(req)
	})}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := mc.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: e.url, HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return &client{session: session}
}

func seedMCPAlertEvents(t *testing.T, mem *grafanawebhook.MemoryStore) {
	t.Helper()
	ctx := context.Background()
	for _, event := range mcpAlertFixtureEvents() {
		if _, err := mem.ApplyEvent(ctx, event); err != nil {
			t.Fatalf("seed ApplyEvent(%s): %v", event.EventID, err)
		}
	}
}

// mcpAlertFixtureEvents mirrors the Connect fixture so both surfaces are proven
// against the same history: two TW1 episodes (one resolved) plus one unmapped.
//
// ReceivedAt is set explicitly, one minute apart in delivery order, for the same
// reason as the Connect fixture: a zero ReceivedAt is stamped with the store's
// own clock, which made the received-window assertion depend on the wall clock
// rather than on the fixture's fixed instant.
func mcpAlertFixtureEvents() []grafanawebhook.NormalizedAlertEvent {
	base := alertFixtureTime
	firing := mcpAlertEvent("fp-tw1-down", alertServerTW1, grafanawebhook.StateFiring, grafanawebhook.SignalMetricAlert, base)
	nodata := mcpAlertEvent("fp-tw1-nodata", alertServerTW1, grafanawebhook.StateNoData, grafanawebhook.SignalNoData, base.Add(time.Hour))
	unmapped := mcpAlertEvent("fp-unmapped", "", grafanawebhook.StateFiring, grafanawebhook.SignalMetricAlert, base.Add(2*time.Hour))
	resolved := mcpAlertEvent("fp-tw1-down", alertServerTW1, grafanawebhook.StateResolved, grafanawebhook.SignalMetricAlert, base)
	endsAt := base.Add(90 * time.Minute)
	resolved.EndsAt = &endsAt
	events := []grafanawebhook.NormalizedAlertEvent{firing, nodata, unmapped, resolved}
	for i := range events {
		events[i].ReceivedAt = base.Add(time.Duration(i) * time.Minute)
	}
	return events
}

func mcpAlertEvent(fingerprint, serverID string, state grafanawebhook.LifecycleState, kind grafanawebhook.SignalKind, startsAt time.Time) grafanawebhook.NormalizedAlertEvent {
	episodeID := grafanawebhook.EpisodeID("grafana", fingerprint, startsAt)
	event := grafanawebhook.NormalizedAlertEvent{
		EventID:       grafanawebhook.EventID(episodeID, state, nil),
		DedupKey:      grafanawebhook.DedupKey(episodeID, state),
		EpisodeID:     episodeID,
		SourceID:      "grafana",
		Fingerprint:   fingerprint,
		AlertName:     "NeoLineMonitorDown",
		Severity:      "critical",
		SignalKind:    kind,
		State:         state,
		StartsAt:      startsAt,
		MappingStatus: grafanawebhook.MappingResolved,
		ServerID:      serverID,
		MonitorID:     "mon_aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		MatchedLabels: map[string]string{"alertname": "NeoLineMonitorDown", "node": "tw1"},
		Summary:       "TCP 443 on tw1 is down",
		Values:        map[string]float64{"A": 0, "B": 3},
		PayloadSHA256: "5f2b8b3c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2",
	}
	if serverID == "" {
		event.MappingStatus = grafanawebhook.MappingUnmapped
		event.MonitorID = ""
	}
	if state == grafanawebhook.StateResolved {
		endsAt := startsAt.Add(90 * time.Minute)
		event.EventID = grafanawebhook.EventID(episodeID, state, &endsAt)
	}
	return event
}

// --- registration ---

func TestAlertToolsAreRegistered(t *testing.T) {
	e := newAlertEnv(t)
	names := e.alertClient(t).toolNames(t)
	for _, want := range []string{"list_alert_events", "get_alert_event", "list_active_alerts", "list_server_alerts"} {
		if !names[want] {
			t.Errorf("tool %q is not registered", want)
		}
	}
}

// TestAlertToolsAreAbsentWithoutQuery proves the tools are not advertised when
// no backend is wired: a tool that can only fail would mislead a client.
func TestAlertToolsAreAbsentWithoutQuery(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", alertMCPToken)
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, &alertStore{}, nil, nil, nil, nil)
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+alertMCPToken)
		return http.DefaultTransport.RoundTrip(req)
	})}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := mc.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/api/mcp", HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	names := (&client{session: session}).toolNames(t)
	for _, unwanted := range []string{"list_alert_events", "get_alert_event", "list_active_alerts", "list_server_alerts"} {
		if names[unwanted] {
			t.Errorf("tool %q must not be registered without a query backend", unwanted)
		}
	}
	if !names["list_servers"] {
		t.Error("existing tools must stay registered")
	}
}

// TestAlertToolsExposeNoWriteSurface pins the read-only promise: no tool name
// registered here may imply a mutation, a mapping change, or a replay.
func TestAlertToolsExposeNoWriteSurface(t *testing.T) {
	e := newAlertEnv(t)
	names := e.alertClient(t).toolNames(t)
	for name := range names {
		if !strings.Contains(name, "alert") && !strings.Contains(name, "event") {
			continue
		}
		for _, prefix := range []string{"create_", "update_", "delete_", "set_", "rotate_", "replay_", "map_"} {
			if strings.HasPrefix(name, prefix) {
				t.Errorf("alert surface must be read-only, found %q", name)
			}
		}
	}
}

// --- list_alert_events ---

func TestMCPListAlertEvents(t *testing.T) {
	e := newAlertEnv(t)
	out := e.alertClient(t).mustCall(t, "list_alert_events", nil)

	events, ok := out["events"].([]any)
	if !ok {
		t.Fatalf("events missing: %v", out)
	}
	if len(events) != 4 {
		t.Fatalf("events = %d, want 4", len(events))
	}
	first := events[0].(map[string]any)
	for _, key := range []string{"event_id", "dedup_key", "episode_id", "signal_kind", "state", "starts_at", "received_at", "payload_sha256"} {
		if str(first, key) == "" {
			t.Errorf("event is missing %s: %v", key, first)
		}
	}
}

func TestMCPListAlertEventsFilters(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	for _, tc := range []struct {
		name string
		args map[string]any
		want int
	}{
		{name: "by server", args: map[string]any{"server_id": alertServerTW1}, want: 3},
		{name: "unknown server", args: map[string]any{"server_id": "srv_nope"}, want: 0},
		{name: "state firing", args: map[string]any{"state": "firing"}, want: 2},
		{name: "state resolved", args: map[string]any{"state": "resolved"}, want: 1},
		{name: "signal no_data", args: map[string]any{"signal_kind": "no_data"}, want: 1},
		{name: "mapping unmapped", args: map[string]any{"mapping_status": "unmapped"}, want: 1},
		{name: "fingerprint", args: map[string]any{"fingerprint": "fp-tw1-down"}, want: 2},
		{name: "received window", args: map[string]any{
			"start_time": alertFixtureTime.Add(-time.Hour).Format(time.RFC3339),
			"end_time":   alertFixtureTime.Add(24 * time.Hour).Format(time.RFC3339),
		}, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := c.mustCall(t, "list_alert_events", tc.args)
			events, _ := out["events"].([]any)
			if got := len(events); got != tc.want {
				t.Fatalf("events = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestMCPListAlertEventsPaginates(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	first := c.mustCall(t, "list_alert_events", map[string]any{"page_size": 2})
	if got := len(first["events"].([]any)); got != 2 {
		t.Fatalf("first page events = %d, want 2", got)
	}
	token := str(first, "next_page_token")
	if token == "" {
		t.Fatal("first page must return next_page_token")
	}
	second := c.mustCall(t, "list_alert_events", map[string]any{"page_size": 2, "page_token": token})
	if got := len(second["events"].([]any)); got != 2 {
		t.Fatalf("second page events = %d, want 2", got)
	}
	if got := str(second, "next_page_token"); got != "" {
		t.Fatalf("last page next_page_token = %q, want empty", got)
	}

	seen := map[string]bool{}
	for _, page := range []map[string]any{first, second} {
		for _, raw := range page["events"].([]any) {
			id := str(raw.(map[string]any), "event_id")
			if seen[id] {
				t.Fatalf("event %s repeated across pages", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 4 {
		t.Fatalf("distinct events = %d, want 4", len(seen))
	}
}

func TestMCPListAlertEventsClampsPageSize(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)
	for _, size := range []int{1000, 201, 1 << 20} {
		out := c.mustCall(t, "list_alert_events", map[string]any{"page_size": size})
		if got := len(out["events"].([]any)); got != 4 {
			t.Fatalf("page_size %d returned %d events, want all 4", size, got)
		}
	}
}

func TestMCPListAlertEventsRejectsBadInput(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "bad page token", args: map[string]any{"page_token": "bogus"}},
		{name: "unknown state", args: map[string]any{"state": "exploded"}},
		{name: "unknown signal", args: map[string]any{"signal_kind": "low_traffic"}},
		{name: "unknown mapping", args: map[string]any{"mapping_status": "guessed"}},
		{name: "bad start_time", args: map[string]any{"start_time": "yesterday"}},
		{name: "bad end_time", args: map[string]any{"end_time": "2026-13-45"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, errText := c.call(t, "list_alert_events", tc.args); errText == "" {
				t.Fatalf("expected %s to be rejected", tc.name)
			}
		})
	}
}

// --- get_alert_event ---

func TestMCPGetAlertEvent(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	list := c.mustCall(t, "list_alert_events", map[string]any{"state": "resolved"})
	events := list["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("resolved events = %d, want 1", len(events))
	}
	wantID := str(events[0].(map[string]any), "event_id")

	out := c.mustCall(t, "get_alert_event", map[string]any{"event_id": wantID})
	event, ok := out["event"].(map[string]any)
	if !ok {
		t.Fatalf("event missing: %v", out)
	}
	if got := str(event, "event_id"); got != wantID {
		t.Fatalf("event_id = %q, want %q", got, wantID)
	}
	if str(event, "ends_at") == "" {
		t.Fatal("resolved event must carry ends_at")
	}
}

func TestMCPGetAlertEventNotFound(t *testing.T) {
	e := newAlertEnv(t)
	_, errText := e.alertClient(t).call(t, "get_alert_event", map[string]any{"event_id": "gaev_nope"})
	if !strings.Contains(errText, "not found") {
		t.Fatalf("error = %q, want a not-found message", errText)
	}
}

func TestMCPGetAlertEventRequiresEventID(t *testing.T) {
	e := newAlertEnv(t)
	if _, errText := e.alertClient(t).call(t, "get_alert_event", nil); errText == "" {
		t.Fatal("missing event_id must be rejected")
	}
}

// --- list_active_alerts ---

func TestMCPListActiveAlerts(t *testing.T) {
	e := newAlertEnv(t)
	out := e.alertClient(t).mustCall(t, "list_active_alerts", nil)

	alerts, ok := out["alerts"].([]any)
	if !ok {
		t.Fatalf("alerts missing: %v", out)
	}
	if len(alerts) != 2 {
		t.Fatalf("active alerts = %d, want 2", len(alerts))
	}
	for _, raw := range alerts {
		alert := raw.(map[string]any)
		if str(alert, "state") == "resolved" {
			t.Fatalf("active alerts must exclude resolved episodes: %v", alert)
		}
	}
}

func TestMCPListActiveAlertsFilters(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)
	for _, tc := range []struct {
		name string
		args map[string]any
		want int
	}{
		{name: "by server", args: map[string]any{"server_id": alertServerTW1}, want: 1},
		{name: "by signal", args: map[string]any{"signal_kind": "no_data"}, want: 1},
		{name: "by severity", args: map[string]any{"severity": "critical"}, want: 2},
		{name: "unknown severity", args: map[string]any{"severity": "none"}, want: 0},
		// The two active episodes start one and two hours in; a bound at 90m
		// selects only the later one.
		{name: "starts window", args: map[string]any{"start_time": alertFixtureTime.Add(90 * time.Minute).Format(time.RFC3339)}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := c.mustCall(t, "list_active_alerts", tc.args)
			if got := len(out["alerts"].([]any)); got != tc.want {
				t.Fatalf("active alerts = %d, want %d", got, tc.want)
			}
		})
	}
	if _, errText := c.call(t, "list_active_alerts", map[string]any{"signal_kind": "nope"}); errText == "" {
		t.Fatal("unknown signal_kind must be rejected")
	}
	if _, errText := c.call(t, "list_active_alerts", map[string]any{"page_token": "bogus"}); errText == "" {
		t.Fatal("invalid page_token must be rejected")
	}
}

func TestMCPListActiveAlertsPaginates(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	first := c.mustCall(t, "list_active_alerts", map[string]any{"page_size": 1})
	if got := len(first["alerts"].([]any)); got != 1 {
		t.Fatalf("first page alerts = %d, want 1", got)
	}
	token := str(first, "next_page_token")
	if token == "" {
		t.Fatal("first page must return next_page_token")
	}
	second := c.mustCall(t, "list_active_alerts", map[string]any{"page_size": 1, "page_token": token})
	if got := len(second["alerts"].([]any)); got != 1 {
		t.Fatalf("second page alerts = %d, want 1", got)
	}
	if str(first["alerts"].([]any)[0].(map[string]any), "episode_id") == str(second["alerts"].([]any)[0].(map[string]any), "episode_id") {
		t.Fatal("pages must not repeat an episode")
	}
}

// --- list_server_alerts ---

func TestMCPListServerAlerts(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	out := c.mustCall(t, "list_server_alerts", map[string]any{"server_id": alertServerTW1})
	alerts, ok := out["alerts"].([]any)
	if !ok {
		t.Fatalf("alerts missing: %v", out)
	}
	if len(alerts) != 2 {
		t.Fatalf("server alerts = %d, want 2", len(alerts))
	}
	var resolved int
	for _, raw := range alerts {
		alert := raw.(map[string]any)
		if got := str(alert, "server_id"); got != alertServerTW1 {
			t.Fatalf("server alerts must only contain %s, got %s", alertServerTW1, got)
		}
		if str(alert, "state") == "resolved" {
			resolved++
		}
	}
	if resolved != 1 {
		t.Fatalf("resolved episodes = %d, want 1", resolved)
	}
}

func TestMCPListServerAlertsEmptyServerMatchesNothing(t *testing.T) {
	e := newAlertEnv(t)
	out := e.alertClient(t).mustCall(t, "list_server_alerts", map[string]any{"server_id": ""})
	alerts, _ := out["alerts"].([]any)
	if len(alerts) != 0 {
		t.Fatalf("empty server_id returned %d episodes, want 0", len(alerts))
	}
}

func TestMCPListServerAlertsFiltersAndPaging(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	for _, tc := range []struct {
		name string
		args map[string]any
		want int
	}{
		{name: "resolved state", args: map[string]any{"server_id": alertServerTW1, "state": "resolved"}, want: 1},
		{name: "firing state", args: map[string]any{"server_id": alertServerTW1, "state": "firing"}, want: 0},
		{name: "metric signal", args: map[string]any{"server_id": alertServerTW1, "signal_kind": "metric_alert"}, want: 1},
		{name: "other server", args: map[string]any{"server_id": alertServerTW2}, want: 0},
		{name: "starts window", args: map[string]any{
			"server_id":  alertServerTW1,
			"start_time": alertFixtureTime.Add(30 * time.Minute).Format(time.RFC3339),
		}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := c.mustCall(t, "list_server_alerts", tc.args)
			if got := len(out["alerts"].([]any)); got != tc.want {
				t.Fatalf("server alerts = %d, want %d", got, tc.want)
			}
		})
	}

	first := c.mustCall(t, "list_server_alerts", map[string]any{"server_id": alertServerTW1, "page_size": 1})
	if got := len(first["alerts"].([]any)); got != 1 {
		t.Fatalf("first page alerts = %d, want 1", got)
	}
	token := str(first, "next_page_token")
	if token == "" {
		t.Fatal("first page must return next_page_token")
	}
	second := c.mustCall(t, "list_server_alerts", map[string]any{"server_id": alertServerTW1, "page_size": 1, "page_token": token})
	if got := len(second["alerts"].([]any)); got != 1 {
		t.Fatalf("second page alerts = %d, want 1", got)
	}
	if _, errText := c.call(t, "list_server_alerts", map[string]any{"server_id": alertServerTW1, "state": "exploded"}); errText == "" {
		t.Fatal("unknown state must be rejected")
	}
}

// --- sanitization ---

func TestMCPAlertToolsNeverLeakRawPayloadOrSecrets(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	var rendered strings.Builder
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{name: "list_alert_events", args: nil},
		{name: "list_active_alerts", args: nil},
		{name: "list_server_alerts", args: map[string]any{"server_id": alertServerTW1}},
	} {
		out := c.mustCall(t, call.name, call.args)
		rendered.WriteString(mustJSON(t, out))
	}
	list := c.mustCall(t, "list_alert_events", nil)
	eventID := str(list["events"].([]any)[0].(map[string]any), "event_id")
	rendered.WriteString(mustJSON(t, c.mustCall(t, "get_alert_event", map[string]any{"event_id": eventID})))

	out := rendered.String()
	for _, forbidden := range []string{
		"authorization", "Bearer ", "tok_live_", "hunter2",
		"orgId", "externalURL", "generatorURL", "dashboardURL",
		"raw_payload", "raw_body", "request_headers",
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("MCP alert response leaks %q:\n%s", forbidden, out)
		}
	}
}

func TestMCPAlertNoDataIsNeverFiring(t *testing.T) {
	e := newAlertEnv(t)
	out := e.alertClient(t).mustCall(t, "list_alert_events", map[string]any{"signal_kind": "no_data"})
	events, _ := out["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("no_data events = %d, want 1", len(events))
	}
	event := events[0].(map[string]any)
	if got := str(event, "state"); got == "firing" {
		t.Fatalf("no_data reported as firing: %v", event)
	}
	if got := str(event, "state"); got != "no_data" {
		t.Fatalf("state = %q, want no_data", got)
	}
}

// --- audit ---

func TestMCPAlertToolsAreAudited(t *testing.T) {
	e := newAlertEnv(t)
	c := e.alertClient(t)

	list := c.mustCall(t, "list_alert_events", nil)
	eventID := str(list["events"].([]any)[0].(map[string]any), "event_id")
	c.mustCall(t, "get_alert_event", map[string]any{"event_id": eventID})
	c.mustCall(t, "list_active_alerts", nil)
	c.mustCall(t, "list_server_alerts", map[string]any{"server_id": alertServerTW1})

	for _, action := range []string{"list_alert_events", "get_alert_event", "list_active_alerts", "list_server_alerts"} {
		entries := e.st.auditsFor(action)
		if len(entries) != 1 {
			t.Fatalf("%s audit entries = %d, want 1", action, len(entries))
		}
		entry := entries[0]
		if entry.Source != "mcp" {
			t.Errorf("%s audit source = %q, want mcp", action, entry.Source)
		}
		if !entry.Success {
			t.Errorf("%s audited as failure: %v", action, entry)
		}
		if entry.TokenPrefix == "" {
			t.Errorf("%s audit entry is missing the token prefix", action)
		}
		if entry.ResourceType != "grafana_alert_event" {
			t.Errorf("%s resource type = %q, want grafana_alert_event", action, entry.ResourceType)
		}
	}
}

func TestMCPAlertToolFailuresAreAudited(t *testing.T) {
	e := newAlertEnv(t)
	if _, errText := e.alertClient(t).call(t, "get_alert_event", map[string]any{"event_id": "gaev_nope"}); errText == "" {
		t.Fatal("missing event must fail")
	}
	entries := e.st.auditsFor("get_alert_event")
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	if entries[0].Success {
		t.Fatal("a failed lookup must be audited as a failure")
	}
	if entries[0].ResourceID != "gaev_nope" {
		t.Fatalf("resource id = %q, want gaev_nope", entries[0].ResourceID)
	}
}

// --- authentication ---

func TestMCPAlertToolsRejectUnauthenticated(t *testing.T) {
	e := newAlertEnv(t)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_alert_events","arguments":{}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()

	// The MCP router is mounted under /api/mcp; use the same engine shape as
	// production by re-serving through the test server's handler.
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, e.st, nil, nil, nil, nil, WithGrafanaAlertQuery(e.alerts))
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for an unauthenticated alert tool call", w.Code)
	}
	if strings.Contains(w.Body.String(), "event_id") {
		t.Fatalf("401 body must not echo alert data: %s", w.Body.String())
	}
}

func TestMCPAlertToolsRejectWrongToken(t *testing.T) {
	e := newAlertEnv(t)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_alert_events","arguments":{}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer wrong-token")
	w := httptest.NewRecorder()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, e.st, nil, nil, nil, nil, WithGrafanaAlertQuery(e.alerts))
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for a wrong token", w.Code)
	}
}
