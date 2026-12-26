package connectapi

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// alertEnv serves the real Connect handlers (audit + auth interceptors
// included) over HTTP, backed by an in-memory grafanawebhook store. That store
// is the same implementation the MCP tests use, so both surfaces are exercised
// against one frozen EventQuery.
type alertEnv struct {
	alerts neolinev1connect.GrafanaAlertServiceClient
	// store is exposed so a test can apply extra events without rebuilding the
	// fixture the other cases depend on.
	store *grafanawebhook.MemoryStore
}

const (
	alertAdminToken = "admin-token"
	alertViewerRole = "viewer"
	alertServerTW1  = "srv_11111111-1111-1111-1111-111111111111"
	alertServerTW2  = "srv_22222222-2222-2222-2222-222222222222"
)

// alertFixtureTime is a fixed, whole-second instant so page tokens and
// timestamps compare exactly.
var alertFixtureTime = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

func newAlertEnv(t *testing.T) *alertEnv {
	t.Helper()
	mem := grafanawebhook.NewMemoryStore(grafanawebhook.WithMemoryServers(alertServerTW1, alertServerTW2))
	seedAlertEvents(t, mem)

	sessions := &sessionStore{sessions: map[string]store.Session{
		alertAdminToken: {Token: alertAdminToken, UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin},
		"viewer-token":  {Token: "viewer-token", UserID: "u-viewer", Email: "viewer@example.com", Role: alertViewerRole},
	}}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, sessions, nil, nil, nil, nil, WithGrafanaAlertQuery(mem))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &alertEnv{
		alerts: neolinev1connect.NewGrafanaAlertServiceClient(srv.Client(), srv.URL+BasePath),
		store:  mem,
	}
}

// seedAlertEvents applies a small, ordered history: two firing episodes on TW1
// (one later resolved), one no_data episode on TW1, and one unmapped episode.
func seedAlertEvents(t *testing.T, store *grafanawebhook.MemoryStore) {
	t.Helper()
	ctx := context.Background()
	for _, event := range alertFixtureEvents() {
		if _, err := store.ApplyEvent(ctx, event); err != nil {
			t.Fatalf("seed ApplyEvent(%s): %v", event.EventID, err)
		}
	}
}

// alertFixtureEvents returns events in delivery order. The final resolved
// transition closes the first TW1 episode, leaving one TW1 episode active.
//
// ReceivedAt is set explicitly, one minute apart in delivery order. The store
// stamps a zero ReceivedAt with its own clock, which made the received-window
// assertions below depend on the wall clock: the fixture is anchored at
// alertFixtureTime, so a window around it covered nothing once real time moved
// past it. Deriving ReceivedAt from the fixture keeps the window assertions
// meaningful — they still filter on a real received_at range — while removing
// the dependency on when the suite happens to run.
func alertFixtureEvents() []grafanawebhook.NormalizedAlertEvent {
	base := alertFixtureTime
	firing := alertEvent("fp-tw1-down", alertServerTW1, grafanawebhook.StateFiring, grafanawebhook.SignalMetricAlert, base)
	nodata := alertEvent("fp-tw1-nodata", alertServerTW1, grafanawebhook.StateNoData, grafanawebhook.SignalNoData, base.Add(time.Hour))
	unmapped := alertEvent("fp-unmapped", "", grafanawebhook.StateFiring, grafanawebhook.SignalMetricAlert, base.Add(2*time.Hour))
	unmapped.MappingStatus = grafanawebhook.MappingUnmapped
	resolved := alertEvent("fp-tw1-down", alertServerTW1, grafanawebhook.StateResolved, grafanawebhook.SignalMetricAlert, base)
	endsAt := base.Add(90 * time.Minute)
	resolved.EndsAt = &endsAt
	events := []grafanawebhook.NormalizedAlertEvent{firing, nodata, unmapped, resolved}
	// Delivery order is the slice order, so the received stamp advances with the
	// index rather than following StartsAt (the resolved transition shares its
	// episode's start but arrives last).
	for i := range events {
		events[i].ReceivedAt = base.Add(time.Duration(i) * time.Minute)
	}
	return events
}

// alertEvent builds a fully-formed, already-sanitized event. The identifiers are
// computed by the frozen helpers so they match what the receiver would store.
func alertEvent(fingerprint, serverID string, state grafanawebhook.LifecycleState, kind grafanawebhook.SignalKind, startsAt time.Time) grafanawebhook.NormalizedAlertEvent {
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

// --- happy path ---

func TestGrafanaAlertListAlertEventsAdminSeesSanitizedHistory(t *testing.T) {
	e := newAlertEnv(t)
	res, err := e.alerts.ListAlertEvents(context.Background(), adminReq(&pb.ListAlertEventsRequest{}))
	if err != nil {
		t.Fatalf("ListAlertEvents: %v", err)
	}
	if got, want := len(res.Msg.GetEvents()), 4; got != want {
		t.Fatalf("events = %d, want %d", got, want)
	}
	first := res.Msg.GetEvents()[0]
	if first.GetEventId() == "" || first.GetEpisodeId() == "" || first.GetDedupKey() == "" {
		t.Fatalf("event identifiers missing: %v", first)
	}
	if first.GetSignalKind() == "" || first.GetState() == "" {
		t.Fatalf("signal_kind/state missing: %v", first)
	}
	if first.GetReceivedAt() == nil || first.GetStartsAt() == nil {
		t.Fatalf("timestamps missing: %v", first)
	}
	if got := first.GetMatchedLabels()["node"]; got != "tw1" {
		t.Fatalf("matched_labels[node] = %q, want tw1", got)
	}
	if got := first.GetValues()["B"]; got != 3 {
		t.Fatalf("values[B] = %v, want 3", got)
	}
	// Newest received first: the unmapped firing was applied last-but-one.
	if first.GetPayloadSha256() == "" {
		t.Fatal("payload_sha256 must be returned so a delivery stays traceable")
	}
}

func TestGrafanaAlertListAlertEventsFilters(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		request *pb.ListAlertEventsRequest
		want    int
	}{
		{
			name:    "by server",
			request: &pb.ListAlertEventsRequest{ServerId: alertServerTW1},
			want:    3,
		},
		{
			name:    "by unknown server",
			request: &pb.ListAlertEventsRequest{ServerId: "srv_nope"},
			want:    0,
		},
		{
			name:    "by state firing",
			request: &pb.ListAlertEventsRequest{State: string(grafanawebhook.StateFiring)},
			want:    2,
		},
		{
			name:    "by state resolved",
			request: &pb.ListAlertEventsRequest{State: string(grafanawebhook.StateResolved)},
			want:    1,
		},
		{
			name:    "by signal no_data",
			request: &pb.ListAlertEventsRequest{SignalKind: string(grafanawebhook.SignalNoData)},
			want:    1,
		},
		{
			name:    "by mapping unmapped",
			request: &pb.ListAlertEventsRequest{MappingStatus: string(grafanawebhook.MappingUnmapped)},
			want:    1,
		},
		{
			name:    "by fingerprint",
			request: &pb.ListAlertEventsRequest{Fingerprint: "fp-tw1-down"},
			want:    2,
		},
		{
			name:    "by alert name",
			request: &pb.ListAlertEventsRequest{AlertName: "NeoLineMonitorDown"},
			want:    4,
		},
		{
			name: "by received window covering everything",
			request: &pb.ListAlertEventsRequest{
				StartTime: timestamppb.New(alertFixtureTime.Add(-time.Hour)),
				EndTime:   timestamppb.New(alertFixtureTime.Add(24 * time.Hour)),
			},
			want: 4,
		},
		{
			name: "by received window excluding everything",
			request: &pb.ListAlertEventsRequest{
				StartTime: timestamppb.New(alertFixtureTime.Add(48 * time.Hour)),
			},
			want: 0,
		},
		{
			name: "combined filters",
			request: &pb.ListAlertEventsRequest{
				ServerId:   alertServerTW1,
				State:      string(grafanawebhook.StateFiring),
				SignalKind: string(grafanawebhook.SignalMetricAlert),
			},
			want: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := e.alerts.ListAlertEvents(ctx, adminReq(tc.request))
			if err != nil {
				t.Fatalf("ListAlertEvents: %v", err)
			}
			if got := len(res.Msg.GetEvents()); got != tc.want {
				t.Fatalf("events = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGrafanaAlertListAlertEventsPaginates(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	first, err := e.alerts.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{PageSize: 2}))
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if got := len(first.Msg.GetEvents()); got != 2 {
		t.Fatalf("first page events = %d, want 2", got)
	}
	token := first.Msg.GetNextPageToken()
	if token == "" {
		t.Fatal("first page must return a next_page_token when more events exist")
	}

	second, err := e.alerts.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{PageSize: 2, PageToken: token}))
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if got := len(second.Msg.GetEvents()); got != 2 {
		t.Fatalf("second page events = %d, want 2", got)
	}
	if got := second.Msg.GetNextPageToken(); got != "" {
		t.Fatalf("last page next_page_token = %q, want empty", got)
	}

	// Pages must not overlap.
	seen := map[string]bool{}
	for _, event := range append(first.Msg.GetEvents(), second.Msg.GetEvents()...) {
		if seen[event.GetEventId()] {
			t.Fatalf("event %s returned twice across pages", event.GetEventId())
		}
		seen[event.GetEventId()] = true
	}
	if len(seen) != 4 {
		t.Fatalf("distinct events across pages = %d, want 4", len(seen))
	}
}

func TestGrafanaAlertListAlertEventsClampsPageSize(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	// A page_size above the cap must be truncated to MaxPageSize, never passed
	// through and never wrapped into a negative int32.
	for _, size := range []uint32{1000, uint32(grafanawebhook.MaxPageSize) + 1, 1 << 31} {
		res, err := e.alerts.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{PageSize: size}))
		if err != nil {
			t.Fatalf("page_size %d: %v", size, err)
		}
		if got := len(res.Msg.GetEvents()); got != 4 {
			t.Fatalf("page_size %d returned %d events, want all 4", size, got)
		}
		if got := res.Msg.GetNextPageToken(); got != "" {
			t.Fatalf("page_size %d next_page_token = %q, want empty", size, got)
		}
	}
}

func TestGrafanaAlertListAlertEventsRejectsInvalidPageToken(t *testing.T) {
	e := newAlertEnv(t)
	_, err := e.alerts.ListAlertEvents(context.Background(), adminReq(&pb.ListAlertEventsRequest{PageToken: "bogus"}))
	assertCode(t, err, connect.CodeInvalidArgument)
}

func TestGrafanaAlertListAlertEventsRejectsUnknownEnums(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()
	for name, request := range map[string]*pb.ListAlertEventsRequest{
		"state":          {State: "exploded"},
		"signal_kind":    {SignalKind: "low_traffic"},
		"mapping_status": {MappingStatus: "guessed"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := e.alerts.ListAlertEvents(ctx, adminReq(request))
			assertCode(t, err, connect.CodeInvalidArgument)
		})
	}
}

func TestGrafanaAlertGetAlertEvent(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	list, err := e.alerts.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{State: string(grafanawebhook.StateResolved)}))
	if err != nil {
		t.Fatalf("ListAlertEvents: %v", err)
	}
	if len(list.Msg.GetEvents()) != 1 {
		t.Fatalf("resolved events = %d, want 1", len(list.Msg.GetEvents()))
	}
	want := list.Msg.GetEvents()[0]

	got, err := e.alerts.GetAlertEvent(ctx, adminReq(&pb.GetAlertEventRequest{EventId: want.GetEventId()}))
	if err != nil {
		t.Fatalf("GetAlertEvent: %v", err)
	}
	if got.Msg.GetEvent().GetEventId() != want.GetEventId() {
		t.Fatalf("event_id = %q, want %q", got.Msg.GetEvent().GetEventId(), want.GetEventId())
	}
	if got.Msg.GetEvent().GetEndsAt() == nil {
		t.Fatal("resolved event must carry ends_at")
	}
}

func TestGrafanaAlertGetAlertEventNotFound(t *testing.T) {
	e := newAlertEnv(t)
	_, err := e.alerts.GetAlertEvent(context.Background(), adminReq(&pb.GetAlertEventRequest{EventId: "gaev_does_not_exist"}))
	assertCode(t, err, connect.CodeNotFound)
}

func TestGrafanaAlertGetAlertEventRequiresEventID(t *testing.T) {
	e := newAlertEnv(t)
	_, err := e.alerts.GetAlertEvent(context.Background(), adminReq(&pb.GetAlertEventRequest{}))
	assertCode(t, err, connect.CodeInvalidArgument)
}

func TestGrafanaAlertListActiveAlertsExcludesResolved(t *testing.T) {
	e := newAlertEnv(t)
	res, err := e.alerts.ListActiveAlerts(context.Background(), adminReq(&pb.ListActiveAlertsRequest{}))
	if err != nil {
		t.Fatalf("ListActiveAlerts: %v", err)
	}
	// Two of the three episodes stay active: the TW1 no_data episode and the
	// unmapped firing. The TW1 firing episode was closed by resolved.
	if got, want := len(res.Msg.GetAlerts()), 2; got != want {
		t.Fatalf("active alerts = %d, want %d", got, want)
	}
	for _, alert := range res.Msg.GetAlerts() {
		if alert.GetState() == string(grafanawebhook.StateResolved) {
			t.Fatalf("active alerts must exclude resolved episodes, got %v", alert)
		}
	}
}

func TestGrafanaAlertListActiveAlertsFilters(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		request *pb.ListActiveAlertsRequest
		want    int
	}{
		{name: "by server", request: &pb.ListActiveAlertsRequest{ServerId: alertServerTW1}, want: 1},
		{name: "by signal no_data", request: &pb.ListActiveAlertsRequest{SignalKind: string(grafanawebhook.SignalNoData)}, want: 1},
		{name: "by severity", request: &pb.ListActiveAlertsRequest{Severity: "critical"}, want: 2},
		{name: "by unknown severity", request: &pb.ListActiveAlertsRequest{Severity: "none"}, want: 0},
		{name: "unknown signal", request: &pb.ListActiveAlertsRequest{SignalKind: "low_traffic"}, want: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := e.alerts.ListActiveAlerts(ctx, adminReq(tc.request))
			if tc.want < 0 {
				assertCode(t, err, connect.CodeInvalidArgument)
				return
			}
			if err != nil {
				t.Fatalf("ListActiveAlerts: %v", err)
			}
			if got := len(res.Msg.GetAlerts()); got != tc.want {
				t.Fatalf("active alerts = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGrafanaAlertListActiveAlertsPaginates(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	first, err := e.alerts.ListActiveAlerts(ctx, adminReq(&pb.ListActiveAlertsRequest{PageSize: 1}))
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if got := len(first.Msg.GetAlerts()); got != 1 {
		t.Fatalf("first page alerts = %d, want 1", got)
	}
	token := first.Msg.GetNextPageToken()
	if token == "" {
		t.Fatal("first page must return a next_page_token")
	}
	second, err := e.alerts.ListActiveAlerts(ctx, adminReq(&pb.ListActiveAlertsRequest{PageSize: 1, PageToken: token}))
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if got := len(second.Msg.GetAlerts()); got != 1 {
		t.Fatalf("second page alerts = %d, want 1", got)
	}
	if first.Msg.GetAlerts()[0].GetEpisodeId() == second.Msg.GetAlerts()[0].GetEpisodeId() {
		t.Fatal("pages must not repeat the same episode")
	}
	if _, err := e.alerts.ListActiveAlerts(ctx, adminReq(&pb.ListActiveAlertsRequest{PageToken: "bogus"})); err == nil {
		t.Fatal("invalid page_token must be rejected")
	} else {
		assertCode(t, err, connect.CodeInvalidArgument)
	}
}

func TestGrafanaAlertListServerAlertsIncludesResolved(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	res, err := e.alerts.ListServerAlerts(ctx, adminReq(&pb.ListServerAlertsRequest{ServerId: alertServerTW1}))
	if err != nil {
		t.Fatalf("ListServerAlerts: %v", err)
	}
	// TW1 has the closed firing episode and the active no_data episode.
	if got, want := len(res.Msg.GetAlerts()), 2; got != want {
		t.Fatalf("server alerts = %d, want %d", got, want)
	}
	var resolved int
	for _, alert := range res.Msg.GetAlerts() {
		if alert.GetServerId() != alertServerTW1 {
			t.Fatalf("server alerts must only contain %s, got %s", alertServerTW1, alert.GetServerId())
		}
		if alert.GetState() == string(grafanawebhook.StateResolved) {
			resolved++
		}
	}
	if resolved != 1 {
		t.Fatalf("resolved episodes = %d, want 1 (resolved must be included)", resolved)
	}
}

func TestGrafanaAlertListServerAlertsEmptyServerMatchesNothing(t *testing.T) {
	e := newAlertEnv(t)
	res, err := e.alerts.ListServerAlerts(context.Background(), adminReq(&pb.ListServerAlertsRequest{}))
	if err != nil {
		t.Fatalf("ListServerAlerts: %v", err)
	}
	if got := len(res.Msg.GetAlerts()); got != 0 {
		t.Fatalf("empty server_id returned %d episodes, want 0 (must never degrade to a full scan)", got)
	}
}

func TestGrafanaAlertListServerAlertsFilters(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		request *pb.ListServerAlertsRequest
		want    int
	}{
		{name: "by resolved state", request: &pb.ListServerAlertsRequest{ServerId: alertServerTW1, State: string(grafanawebhook.StateResolved)}, want: 1},
		{name: "by firing state", request: &pb.ListServerAlertsRequest{ServerId: alertServerTW1, State: string(grafanawebhook.StateFiring)}, want: 0},
		{name: "by metric signal", request: &pb.ListServerAlertsRequest{ServerId: alertServerTW1, SignalKind: string(grafanawebhook.SignalMetricAlert)}, want: 1},
		{name: "by other server", request: &pb.ListServerAlertsRequest{ServerId: alertServerTW2}, want: 0},
		{
			name: "by starts window",
			request: &pb.ListServerAlertsRequest{
				ServerId:  alertServerTW1,
				StartTime: timestamppb.New(alertFixtureTime.Add(30 * time.Minute)),
			},
			want: 1,
		},
		{name: "unknown state", request: &pb.ListServerAlertsRequest{ServerId: alertServerTW1, State: "exploded"}, want: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := e.alerts.ListServerAlerts(ctx, adminReq(tc.request))
			if tc.want < 0 {
				assertCode(t, err, connect.CodeInvalidArgument)
				return
			}
			if err != nil {
				t.Fatalf("ListServerAlerts: %v", err)
			}
			if got := len(res.Msg.GetAlerts()); got != tc.want {
				t.Fatalf("server alerts = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGrafanaAlertListServerAlertsPaginates(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	first, err := e.alerts.ListServerAlerts(ctx, adminReq(&pb.ListServerAlertsRequest{ServerId: alertServerTW1, PageSize: 1}))
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if got := len(first.Msg.GetAlerts()); got != 1 {
		t.Fatalf("first page alerts = %d, want 1", got)
	}
	token := first.Msg.GetNextPageToken()
	if token == "" {
		t.Fatal("first page must return a next_page_token")
	}
	second, err := e.alerts.ListServerAlerts(ctx, adminReq(&pb.ListServerAlertsRequest{ServerId: alertServerTW1, PageSize: 1, PageToken: token}))
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if got := len(second.Msg.GetAlerts()); got != 1 {
		t.Fatalf("second page alerts = %d, want 1", got)
	}
	if _, err := e.alerts.ListServerAlerts(ctx, adminReq(&pb.ListServerAlertsRequest{ServerId: alertServerTW1, PageToken: "bogus"})); err == nil {
		t.Fatal("invalid page_token must be rejected")
	} else {
		assertCode(t, err, connect.CodeInvalidArgument)
	}
}

// --- authorization ---

func TestGrafanaAlertRejectsAnonymous(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()
	cases := map[string]func() error{
		"ListAlertEvents": func() error {
			_, err := e.alerts.ListAlertEvents(ctx, connect.NewRequest(&pb.ListAlertEventsRequest{}))
			return err
		},
		"GetAlertEvent": func() error {
			_, err := e.alerts.GetAlertEvent(ctx, connect.NewRequest(&pb.GetAlertEventRequest{EventId: "gaev_x"}))
			return err
		},
		"ListActiveAlerts": func() error {
			_, err := e.alerts.ListActiveAlerts(ctx, connect.NewRequest(&pb.ListActiveAlertsRequest{}))
			return err
		},
		"ListServerAlerts": func() error {
			_, err := e.alerts.ListServerAlerts(ctx, connect.NewRequest(&pb.ListServerAlertsRequest{ServerId: alertServerTW1}))
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			assertCode(t, call(), connect.CodeUnauthenticated)
		})
	}
}

func TestGrafanaAlertRejectsNonAdminSession(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()
	cases := map[string]func() error{
		"ListAlertEvents": func() error {
			_, err := e.alerts.ListAlertEvents(ctx, withToken(&pb.ListAlertEventsRequest{}, "viewer-token"))
			return err
		},
		"GetAlertEvent": func() error {
			_, err := e.alerts.GetAlertEvent(ctx, withToken(&pb.GetAlertEventRequest{EventId: "gaev_x"}, "viewer-token"))
			return err
		},
		"ListActiveAlerts": func() error {
			_, err := e.alerts.ListActiveAlerts(ctx, withToken(&pb.ListActiveAlertsRequest{}, "viewer-token"))
			return err
		},
		"ListServerAlerts": func() error {
			_, err := e.alerts.ListServerAlerts(ctx, withToken(&pb.ListServerAlertsRequest{ServerId: alertServerTW1}, "viewer-token"))
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			assertCode(t, call(), connect.CodePermissionDenied)
		})
	}
}

func TestGrafanaAlertRejectsUnknownAndCertificateTokens(t *testing.T) {
	e := newAlertEnv(t)
	// An unknown session token and a certificate distribution token (nlct_*) are
	// both rejected: the alert surface accepts only a live admin session. Session
	// expiry itself is enforced by the store and covered by the status tests.
	for _, token := range []string{"nope", "nlct_abcdef123456"} {
		_, err := e.alerts.ListAlertEvents(context.Background(), withToken(&pb.ListAlertEventsRequest{}, token))
		assertCode(t, err, connect.CodeUnauthenticated)
	}
}

func TestGrafanaAlertCertificateTokenIsUnauthenticated(t *testing.T) {
	e := newAlertEnv(t)
	// A certificate distribution token (nlct_*) is a different credential class
	// and must never authorize an admin session procedure.
	_, err := e.alerts.ListServerAlerts(context.Background(), withToken(&pb.ListServerAlertsRequest{ServerId: alertServerTW1}, "nlct_0123456789abcdef"))
	assertCode(t, err, connect.CodeUnauthenticated)
}

func TestGrafanaAlertRequiresAdminRuleCoversEveryProcedure(t *testing.T) {
	for _, procedure := range []string{
		neolinev1connect.GrafanaAlertServiceListAlertEventsProcedure,
		neolinev1connect.GrafanaAlertServiceGetAlertEventProcedure,
		neolinev1connect.GrafanaAlertServiceListActiveAlertsProcedure,
		neolinev1connect.GrafanaAlertServiceListServerAlertsProcedure,
	} {
		if !requiresAdmin(procedure) {
			t.Errorf("%s must require the admin role", procedure)
		}
		if got := auditResourceType(procedure); got != "grafana_alert_event" {
			t.Errorf("%s resource type = %q, want grafana_alert_event", procedure, got)
		}
		if got := auditAction(procedure); got != "read" {
			t.Errorf("%s action = %q, want read", procedure, got)
		}
	}
}

// --- sanitization ---

func TestGrafanaAlertResponsesNeverLeakRawPayloadOrSecrets(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	var rendered strings.Builder
	list, err := e.alerts.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{}))
	if err != nil {
		t.Fatalf("ListAlertEvents: %v", err)
	}
	rendered.WriteString(list.Msg.String())

	active, err := e.alerts.ListActiveAlerts(ctx, adminReq(&pb.ListActiveAlertsRequest{}))
	if err != nil {
		t.Fatalf("ListActiveAlerts: %v", err)
	}
	rendered.WriteString(active.Msg.String())

	byServer, err := e.alerts.ListServerAlerts(ctx, adminReq(&pb.ListServerAlertsRequest{ServerId: alertServerTW1}))
	if err != nil {
		t.Fatalf("ListServerAlerts: %v", err)
	}
	rendered.WriteString(byServer.Msg.String())

	one, err := e.alerts.GetAlertEvent(ctx, adminReq(&pb.GetAlertEventRequest{EventId: list.Msg.GetEvents()[0].GetEventId()}))
	if err != nil {
		t.Fatalf("GetAlertEvent: %v", err)
	}
	rendered.WriteString(one.Msg.String())

	out := rendered.String()
	// Neither the raw payload nor any credential material may appear. The
	// seeded fixture carries sanitized values only; these markers prove no
	// extra field was bolted on.
	for _, forbidden := range []string{
		"authorization", "Bearer ", "tok_live_", "hunter2",
		"orgId", "externalURL", "generatorURL", "dashboardURL",
		"raw_payload", "raw_body", "request_headers",
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("response leaks %q:\n%s", forbidden, out)
		}
	}
}

func TestGrafanaAlertNoDataAndCollectionErrorAreNotFiring(t *testing.T) {
	e := newAlertEnv(t)
	ctx := context.Background()

	// Add a collection_error episode so both observation-gap kinds are covered.
	collectionError := alertEvent("fp-tw2-error", alertServerTW2,
		grafanawebhook.StateCollectionError, grafanawebhook.SignalCollectionError, alertFixtureTime.Add(3*time.Hour))
	if _, err := e.store.ApplyEvent(ctx, collectionError); err != nil {
		t.Fatalf("seed collection_error: %v", err)
	}

	res, err := e.alerts.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{}))
	if err != nil {
		t.Fatalf("ListAlertEvents: %v", err)
	}

	var sawNoData, sawCollectionError bool
	for _, event := range res.Msg.GetEvents() {
		switch event.GetSignalKind() {
		case string(grafanawebhook.SignalNoData):
			if event.GetState() == string(grafanawebhook.StateFiring) {
				t.Fatalf("no_data event reported as firing: %v", event)
			}
			if event.GetState() != string(grafanawebhook.StateNoData) {
				t.Fatalf("no_data state = %q, want no_data", event.GetState())
			}
			sawNoData = true
		case string(grafanawebhook.SignalCollectionError):
			if event.GetState() == string(grafanawebhook.StateFiring) {
				t.Fatalf("collection_error event reported as firing: %v", event)
			}
			if event.GetState() != string(grafanawebhook.StateCollectionError) {
				t.Fatalf("collection_error state = %q, want collection_error", event.GetState())
			}
			sawCollectionError = true
		}
	}
	if !sawNoData || !sawCollectionError {
		t.Fatalf("fixture must expose both gap kinds, got no_data=%v collection_error=%v", sawNoData, sawCollectionError)
	}

	// A collection_error episode is still active (it is not resolved) but must
	// never be presented as a threshold breach.
	active, err := e.alerts.ListActiveAlerts(ctx, adminReq(&pb.ListActiveAlertsRequest{
		ServerId: alertServerTW2,
	}))
	if err != nil {
		t.Fatalf("ListActiveAlerts: %v", err)
	}
	if got := len(active.Msg.GetAlerts()); got != 1 {
		t.Fatalf("TW2 active alerts = %d, want 1", got)
	}
	if got := active.Msg.GetAlerts()[0].GetState(); got != string(grafanawebhook.StateCollectionError) {
		t.Fatalf("active state = %q, want collection_error", got)
	}
}

func TestGrafanaAlertUnmappedEventKeepsNoServerAndStaysTraceable(t *testing.T) {
	e := newAlertEnv(t)
	res, err := e.alerts.ListAlertEvents(context.Background(), adminReq(&pb.ListAlertEventsRequest{
		MappingStatus: string(grafanawebhook.MappingUnmapped),
	}))
	if err != nil {
		t.Fatalf("ListAlertEvents: %v", err)
	}
	if got := len(res.Msg.GetEvents()); got != 1 {
		t.Fatalf("unmapped events = %d, want 1", got)
	}
	event := res.Msg.GetEvents()[0]
	if event.GetMappingStatus() != string(grafanawebhook.MappingUnmapped) {
		t.Fatalf("mapping_status = %q, want unmapped", event.GetMappingStatus())
	}
	// Unmapped events stay queryable for tracing but must never carry a server.
	if event.GetServerId() != "" {
		t.Fatalf("unmapped event server_id = %q, want empty", event.GetServerId())
	}
	if event.GetMonitorId() != "" {
		t.Fatalf("unmapped event monitor_id = %q, want empty", event.GetMonitorId())
	}
	if event.GetEventId() == "" || event.GetEpisodeId() == "" {
		t.Fatal("unmapped event must still be identifiable for tracing")
	}
}

// --- unavailable backend ---

func TestGrafanaAlertFailsClosedWithoutQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// No WithGrafanaAlertQuery: the procedures exist but have no backend.
	Register(r, &sessionStore{sessions: map[string]store.Session{
		alertAdminToken: {Token: alertAdminToken, Role: store.RoleAdmin},
	}}, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewGrafanaAlertServiceClient(srv.Client(), srv.URL+BasePath)

	_, err := client.ListAlertEvents(context.Background(), adminReq(&pb.ListAlertEventsRequest{}))
	assertCode(t, err, connect.CodeUnavailable)
}

// --- audit ---

func TestGrafanaAlertCallsAreAudited(t *testing.T) {
	// The audit interceptor writes through SaveAuditLog; sessionStore does not
	// implement it, so this test uses a store that records entries.
	mem := grafanawebhook.NewMemoryStore(grafanawebhook.WithMemoryServers(alertServerTW1))
	seedAlertEvents(t, mem)
	auditor := &recordingAuditStore{sessionStore: &sessionStore{sessions: map[string]store.Session{
		alertAdminToken: {Token: alertAdminToken, Role: store.RoleAdmin, Email: "admin@example.com"},
	}}}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, auditor, nil, nil, nil, nil, WithGrafanaAlertQuery(mem))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewGrafanaAlertServiceClient(srv.Client(), srv.URL+BasePath)

	if _, err := client.ListAlertEvents(context.Background(), adminReq(&pb.ListAlertEventsRequest{})); err != nil {
		t.Fatalf("ListAlertEvents: %v", err)
	}

	entries := auditor.entries()
	if len(entries) == 0 {
		t.Fatal("admin alert queries must be audited")
	}
	var found bool
	for _, entry := range entries {
		if entry.Source != "api" || entry.ResourceType != "grafana_alert_event" {
			continue
		}
		found = true
		if !entry.Success {
			t.Fatalf("successful query audited as failure: %v", entry)
		}
		if entry.Action != "read" {
			t.Fatalf("action = %q, want read", entry.Action)
		}
		if entry.ActorEmail != "admin@example.com" {
			t.Fatalf("actor = %q, want the admin session", entry.ActorEmail)
		}
	}
	if !found {
		t.Fatalf("no grafana_alert_event audit entry recorded: %v", entries)
	}
}

// recordingAuditStore adds SaveAuditLog on top of sessionStore so the audit
// interceptor's writes can be inspected.
type recordingAuditStore struct {
	*sessionStore
	mu      sync.Mutex
	records []store.AuditLog
}

func (s *recordingAuditStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, entry)
	return nil
}

func (s *recordingAuditStore) entries() []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.AuditLog(nil), s.records...)
}

// --- real MongoDB ---

// TestGrafanaAlertServiceAgainstMongo proves the admin read path works against
// the real store, not only the in-memory one. It is skipped unless
// TEST_MONGO_URI is set, and uses its own database so it never touches another
// test's data.
func TestGrafanaAlertServiceAgainstMongo(t *testing.T) {
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("ping mongo: %v", err)
	}
	db := client.Database("neoline_grafana_alert_rpc_test")
	t.Cleanup(func() { _ = db.Drop(context.Background()) })

	// The mapping path verifies servers, so the fixture server must exist.
	if _, err := db.Collection(grafanawebhook.CollectionServers).InsertOne(ctx,
		map[string]string{"id": alertServerTW1, "name": "edge-tw1", "host": "tw1.example.com"},
	); err != nil {
		t.Fatalf("seed servers: %v", err)
	}

	alertStore := grafanawebhook.NewMongoStore(db)
	if err := alertStore.EnsureIndexes(ctx); err != nil {
		t.Fatalf("EnsureIndexes: %v", err)
	}
	for _, event := range alertFixtureEvents() {
		if _, err := alertStore.ApplyEvent(ctx, event); err != nil {
			t.Fatalf("seed ApplyEvent(%s): %v", event.EventID, err)
		}
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, &sessionStore{sessions: map[string]store.Session{
		alertAdminToken: {Token: alertAdminToken, Role: store.RoleAdmin, Email: "admin@example.com"},
	}}, nil, nil, nil, nil, WithGrafanaAlertQuery(alertStore))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client2 := neolinev1connect.NewGrafanaAlertServiceClient(srv.Client(), srv.URL+BasePath)

	all, err := client2.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{}))
	if err != nil {
		t.Fatalf("ListAlertEvents: %v", err)
	}
	if got := len(all.Msg.GetEvents()); got != 4 {
		t.Fatalf("events = %d, want 4", got)
	}

	filtered, err := client2.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{
		ServerId: alertServerTW1,
		State:    string(grafanawebhook.StateResolved),
	}))
	if err != nil {
		t.Fatalf("filtered ListAlertEvents: %v", err)
	}
	if got := len(filtered.Msg.GetEvents()); got != 1 {
		t.Fatalf("filtered events = %d, want 1", got)
	}

	first, err := client2.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{PageSize: 3}))
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first.Msg.GetEvents()) != 3 || first.Msg.GetNextPageToken() == "" {
		t.Fatalf("first page = %d events, token %q", len(first.Msg.GetEvents()), first.Msg.GetNextPageToken())
	}
	second, err := client2.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{
		PageSize:  3,
		PageToken: first.Msg.GetNextPageToken(),
	}))
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(second.Msg.GetEvents()) != 1 || second.Msg.GetNextPageToken() != "" {
		t.Fatalf("second page = %d events, token %q", len(second.Msg.GetEvents()), second.Msg.GetNextPageToken())
	}

	one, err := client2.GetAlertEvent(ctx, adminReq(&pb.GetAlertEventRequest{
		EventId: all.Msg.GetEvents()[0].GetEventId(),
	}))
	if err != nil {
		t.Fatalf("GetAlertEvent: %v", err)
	}
	if one.Msg.GetEvent().GetEventId() != all.Msg.GetEvents()[0].GetEventId() {
		t.Fatal("GetAlertEvent returned a different event")
	}

	active, err := client2.ListActiveAlerts(ctx, adminReq(&pb.ListActiveAlertsRequest{}))
	if err != nil {
		t.Fatalf("ListActiveAlerts: %v", err)
	}
	if got := len(active.Msg.GetAlerts()); got != 2 {
		t.Fatalf("active alerts = %d, want 2", got)
	}
	for _, alert := range active.Msg.GetAlerts() {
		if alert.GetState() == string(grafanawebhook.StateResolved) {
			t.Fatalf("active alerts must exclude resolved: %v", alert)
		}
	}

	byServer, err := client2.ListServerAlerts(ctx, adminReq(&pb.ListServerAlertsRequest{ServerId: alertServerTW1}))
	if err != nil {
		t.Fatalf("ListServerAlerts: %v", err)
	}
	if got := len(byServer.Msg.GetAlerts()); got != 2 {
		t.Fatalf("server alerts = %d, want 2", got)
	}

	// An event that never existed must map to NotFound, and an invalid token to
	// InvalidArgument, on the real backend too.
	if _, err := client2.GetAlertEvent(ctx, adminReq(&pb.GetAlertEventRequest{EventId: "gaev_missing"})); err == nil {
		t.Fatal("missing event must fail")
	} else {
		assertCode(t, err, connect.CodeNotFound)
	}
	if _, err := client2.ListAlertEvents(ctx, adminReq(&pb.ListAlertEventsRequest{PageToken: "bogus"})); err == nil {
		t.Fatal("invalid page token must fail")
	} else {
		assertCode(t, err, connect.CodeInvalidArgument)
	}
}
