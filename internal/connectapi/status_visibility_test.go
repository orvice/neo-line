package connectapi

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// statusEnv serves the real Connect handlers (auth + audit interceptors
// included) over HTTP, backed by the in-memory store wrapped exactly like
// production wraps MongoStore.
type statusEnv struct {
	mem     *storetest.Memory
	status  neolinev1connect.StatusServiceClient
	server  neolinev1connect.ServerServiceClient
	monitor neolinev1connect.MonitorServiceClient
	auth    neolinev1connect.AuthServiceClient
}

func newStatusEnv(t *testing.T) *statusEnv {
	t.Helper()
	mem := storetest.NewMemory()
	seedStatusFixture(mem)
	mem.AddSession("admin-token", store.RoleAdmin, time.Now().Add(time.Hour))
	mem.AddSession("viewer-token", "viewer", time.Now().Add(time.Hour))
	mem.AddSession("expired-token", "viewer", time.Now().Add(-time.Minute))
	mem.AddUser("viewer@example.com", "pw", "viewer")

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, store.WithStatusViewInvalidation(mem), nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	base := srv.URL + BasePath
	return &statusEnv{
		mem:     mem,
		status:  neolinev1connect.NewStatusServiceClient(srv.Client(), base),
		server:  neolinev1connect.NewServerServiceClient(srv.Client(), base),
		monitor: neolinev1connect.NewMonitorServiceClient(srv.Client(), base),
		auth:    neolinev1connect.NewAuthServiceClient(srv.Client(), base),
	}
}

// seedStatusFixture covers every visibility combination plus the pre-existing
// display rules (disabled server, disabled monitor, ungrouped monitor, legacy
// record without a visibility field).
//
//	sA public            mA1 public, mA2 login_required, mA3 public+disabled, mA4 public+ungrouped
//	sB login_required    mB1 public (overridden by server), mB2 login_required
//	sC public+disabled   mC1 public
//	sD legacy (no field) mD1 legacy (no field)
func seedStatusFixture(mem *storetest.Memory) {
	grouped := []string{"g1"}
	mem.Seed(
		[]store.Server{
			{ID: "sA", Name: "A", Enabled: true, Visibility: store.VisibilityPublic},
			{ID: "sB", Name: "B", Enabled: true, Visibility: store.VisibilityLoginRequired},
			{ID: "sC", Name: "C", Enabled: false, Visibility: store.VisibilityPublic},
			{ID: "sD", Name: "D", Enabled: true},
		},
		[]store.Monitor{
			{ID: "mA1", ServerID: "sA", Name: "a1", Enabled: true, GroupIDs: grouped, Visibility: store.VisibilityPublic},
			{ID: "mA2", ServerID: "sA", Name: "a2", Enabled: true, GroupIDs: grouped, Visibility: store.VisibilityLoginRequired},
			{ID: "mA3", ServerID: "sA", Name: "a3", Enabled: false, GroupIDs: grouped, Visibility: store.VisibilityPublic},
			{ID: "mA4", ServerID: "sA", Name: "a4", Enabled: true, Visibility: store.VisibilityPublic},
			{ID: "mB1", ServerID: "sB", Name: "b1", Enabled: true, GroupIDs: grouped, Visibility: store.VisibilityPublic},
			{ID: "mB2", ServerID: "sB", Name: "b2", Enabled: true, GroupIDs: grouped, Visibility: store.VisibilityLoginRequired},
			{ID: "mC1", ServerID: "sC", Name: "c1", Enabled: true, GroupIDs: grouped, Visibility: store.VisibilityPublic},
			{ID: "mD1", ServerID: "sD", Name: "d1", Enabled: true, GroupIDs: grouped},
		},
		[]store.MonitorGroup{{ID: "g1", Name: "Group 1"}, {ID: "g2", Name: "Empty group"}},
	)
}

var (
	publicMonitors = []string{"mA1", "mD1"}
	memberMonitors = []string{"mA1", "mA2", "mB1", "mB2", "mD1"}
)

func (e *statusEnv) overview(t *testing.T, token string) (*pb.GetStatusOverviewResponse, error) {
	t.Helper()
	req := connect.NewRequest(&pb.GetStatusOverviewRequest{})
	if token != "" {
		req.Header().Set("Authorization", "Bearer "+token)
	}
	res, err := e.status.GetStatusOverview(context.Background(), req)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (e *statusEnv) mustOverview(t *testing.T, token string) *pb.GetStatusOverviewResponse {
	t.Helper()
	res, err := e.overview(t, token)
	if err != nil {
		t.Fatalf("GetStatusOverview(%q): %v", token, err)
	}
	return res
}

func monitorIDs(res *pb.GetStatusOverviewResponse) []string {
	var ids []string
	for _, g := range res.GetGroups() {
		for _, s := range g.GetServers() {
			for _, m := range s.GetMonitors() {
				ids = append(ids, m.GetId())
			}
		}
	}
	slices.Sort(ids)
	return ids
}

func serverIDs(res *pb.GetStatusOverviewResponse) []string {
	var ids []string
	for _, g := range res.GetGroups() {
		for _, s := range g.GetServers() {
			ids = append(ids, s.GetId())
		}
	}
	slices.Sort(ids)
	return ids
}

func assertMonitors(t *testing.T, label string, res *pb.GetStatusOverviewResponse, want []string) {
	t.Helper()
	if got := monitorIDs(res); !slices.Equal(got, want) {
		t.Fatalf("%s monitors = %v, want %v", label, got, want)
	}
}

func assertCode(t *testing.T, err error, want connect.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %v error, got success", want)
	}
	if got := connect.CodeOf(err); got != want {
		t.Fatalf("code = %v (%v), want %v", got, err, want)
	}
}

func adminReq[T any](msg *T) *connect.Request[T] { return withToken(msg, "admin-token") }

func TestStatusOverviewGuestSeesOnlyPublic(t *testing.T) {
	e := newStatusEnv(t)
	res := e.mustOverview(t, "")

	assertMonitors(t, "guest", res, publicMonitors)
	// sB is restricted, sC is disabled: neither server may appear at all.
	if got := serverIDs(res); !slices.Equal(got, []string{"sA", "sD"}) {
		t.Fatalf("guest servers = %v, want [sA sD]", got)
	}
	// Existing display rules still hold: both groups render, even the empty one.
	if len(res.GetGroups()) != 2 {
		t.Fatalf("groups = %d, want 2", len(res.GetGroups()))
	}
	for _, g := range res.GetGroups() {
		for _, s := range g.GetServers() {
			if s.GetVisibility() != pb.Visibility_VISIBILITY_PUBLIC {
				t.Fatalf("guest server %s visibility = %v", s.GetId(), s.GetVisibility())
			}
		}
	}
}

func TestStatusOverviewGuestResponseLeaksNothingRestricted(t *testing.T) {
	e := newStatusEnv(t)
	raw := e.mustOverview(t, "").String()
	for _, secret := range []string{"mA2", "mB1", "mB2", "sB", `"b1"`, `"b2"`, `"a2"`} {
		if strings.Contains(raw, secret) {
			t.Fatalf("anonymous response mentions restricted item %s:\n%s", secret, raw)
		}
	}
}

func TestStatusOverviewValidSessionsSeeRestricted(t *testing.T) {
	e := newStatusEnv(t)
	for _, token := range []string{"viewer-token", "admin-token"} {
		res := e.mustOverview(t, token)
		assertMonitors(t, token, res, memberMonitors)
		if got := serverIDs(res); !slices.Equal(got, []string{"sA", "sB", "sD"}) {
			t.Fatalf("%s servers = %v, want [sA sB sD]", token, got)
		}
	}
}

func TestStatusOverviewReportsEffectiveVisibility(t *testing.T) {
	e := newStatusEnv(t)
	res := e.mustOverview(t, "viewer-token")
	want := map[string]pb.Visibility{
		"mA1": pb.Visibility_VISIBILITY_PUBLIC,
		"mA2": pb.Visibility_VISIBILITY_LOGIN_REQUIRED,
		"mB1": pb.Visibility_VISIBILITY_LOGIN_REQUIRED, // public monitor, restricted server
		"mB2": pb.Visibility_VISIBILITY_LOGIN_REQUIRED,
		"mD1": pb.Visibility_VISIBILITY_PUBLIC, // legacy record
	}
	for _, g := range res.GetGroups() {
		for _, s := range g.GetServers() {
			for _, m := range s.GetMonitors() {
				if m.GetVisibility() != want[m.GetId()] {
					t.Errorf("monitor %s visibility = %v, want %v", m.GetId(), m.GetVisibility(), want[m.GetId()])
				}
			}
		}
	}
}

func TestStatusOverviewRejectsBadCredentials(t *testing.T) {
	e := newStatusEnv(t)
	for name, token := range map[string]string{
		"unknown token": "nope",
		"expired token": "expired-token",
	} {
		t.Run(name, func(t *testing.T) {
			// Warm both views first so a cache hit would be the easy leak.
			e.mustOverview(t, "")
			e.mustOverview(t, "viewer-token")
			res, err := e.overview(t, token)
			assertCode(t, err, connect.CodeUnauthenticated)
			if res != nil {
				t.Fatal("rejected credentials must not return a body")
			}
		})
	}

	t.Run("malformed header", func(t *testing.T) {
		req := connect.NewRequest(&pb.GetStatusOverviewRequest{})
		req.Header().Set("Authorization", "Basic dXNlcjpwdw==")
		_, err := e.status.GetStatusOverview(context.Background(), req)
		assertCode(t, err, connect.CodeUnauthenticated)
	})
	t.Run("empty bearer", func(t *testing.T) {
		req := connect.NewRequest(&pb.GetStatusOverviewRequest{})
		req.Header().Set("Authorization", "Bearer ")
		_, err := e.status.GetStatusOverview(context.Background(), req)
		assertCode(t, err, connect.CodeUnauthenticated)
	})
}

func TestStatusOverviewCachesAreIsolatedPerAudience(t *testing.T) {
	// Member view cached first must not be served to a visitor, and the other
	// way round must not hide items from a member.
	e := newStatusEnv(t)
	assertMonitors(t, "member", e.mustOverview(t, "viewer-token"), memberMonitors)
	assertMonitors(t, "guest after member", e.mustOverview(t, ""), publicMonitors)
	assertMonitors(t, "member after guest", e.mustOverview(t, "admin-token"), memberMonitors)

	var public, member int
	for _, k := range e.mem.CacheKeys() {
		switch {
		case strings.Contains(k, ":public:"):
			public++
		case strings.Contains(k, ":member:"):
			member++
		}
	}
	if public != 1 || member != 1 {
		t.Fatalf("cache entries public=%d member=%d, want 1 each (keys %v)", public, member, e.mem.CacheKeys())
	}
}

func TestStatusOverviewServesHotCacheWithoutChanges(t *testing.T) {
	e := newStatusEnv(t)
	e.mustOverview(t, "")
	builds := e.mem.Builds
	e.mustOverview(t, "")
	if e.mem.Builds != builds {
		t.Fatal("second identical request should be served from the cache")
	}
}

func TestHotCacheDropsMonitorImmediatelyWhenTightened(t *testing.T) {
	e := newStatusEnv(t)
	ctx := context.Background()
	assertMonitors(t, "warm guest", e.mustOverview(t, ""), publicMonitors) // hot cache
	e.mustOverview(t, "")                                                  // confirm hit path

	_, err := e.monitor.UpdateMonitor(ctx, adminReq(&pb.UpdateMonitorRequest{
		ServerId: "sA", MonitorId: "mA1",
		Monitor: &pb.Monitor{Name: "a1", Enabled: true, GroupIds: []string{"g1"}, Visibility: pb.Visibility_VISIBILITY_LOGIN_REQUIRED},
	}))
	if err != nil {
		t.Fatalf("UpdateMonitor: %v", err)
	}

	assertMonitors(t, "guest after tightening", e.mustOverview(t, ""), []string{"mD1"})
	assertMonitors(t, "member after tightening", e.mustOverview(t, "viewer-token"), memberMonitors)
}

func TestHotCacheDropsServerImmediatelyWhenTightened(t *testing.T) {
	e := newStatusEnv(t)
	ctx := context.Background()
	e.mustOverview(t, "")
	e.mustOverview(t, "viewer-token")

	_, err := e.server.UpdateServer(ctx, adminReq(&pb.UpdateServerRequest{
		Id:     "sA",
		Server: &pb.Server{Name: "A", Enabled: true, Visibility: pb.Visibility_VISIBILITY_LOGIN_REQUIRED},
	}))
	if err != nil {
		t.Fatalf("UpdateServer: %v", err)
	}

	guest := e.mustOverview(t, "")
	assertMonitors(t, "guest after server tightening", guest, []string{"mD1"})
	if got := serverIDs(guest); !slices.Equal(got, []string{"sD"}) {
		t.Fatalf("guest servers = %v, want [sD]", got)
	}

	// And loosening is picked up just as fast.
	_, err = e.server.UpdateServer(ctx, adminReq(&pb.UpdateServerRequest{
		Id:     "sA",
		Server: &pb.Server{Name: "A", Enabled: true, Visibility: pb.Visibility_VISIBILITY_PUBLIC},
	}))
	if err != nil {
		t.Fatalf("UpdateServer: %v", err)
	}
	assertMonitors(t, "guest after loosening", e.mustOverview(t, ""), publicMonitors)
}

func TestHotCacheDropsDeletedAndNewRestrictedItems(t *testing.T) {
	e := newStatusEnv(t)
	ctx := context.Background()
	e.mustOverview(t, "")

	// A monitor created restricted never shows up for guests.
	if _, err := e.monitor.CreateMonitor(ctx, adminReq(&pb.CreateMonitorRequest{
		ServerId: "sA",
		Monitor:  &pb.Monitor{Id: "mNew", Name: "new", Enabled: true, GroupIds: []string{"g1"}, Visibility: pb.Visibility_VISIBILITY_LOGIN_REQUIRED},
	})); err != nil {
		t.Fatalf("CreateMonitor: %v", err)
	}
	assertMonitors(t, "guest after restricted create", e.mustOverview(t, ""), publicMonitors)
	assertMonitors(t, "member after restricted create", e.mustOverview(t, "viewer-token"), []string{"mA1", "mA2", "mB1", "mB2", "mD1", "mNew"})

	if _, err := e.monitor.DeleteMonitor(ctx, adminReq(&pb.DeleteMonitorRequest{ServerId: "sA", MonitorId: "mA1"})); err != nil {
		t.Fatalf("DeleteMonitor: %v", err)
	}
	assertMonitors(t, "guest after delete", e.mustOverview(t, ""), []string{"mD1"})
}

func TestLoginThenLogoutRefreshesViews(t *testing.T) {
	e := newStatusEnv(t)
	ctx := context.Background()

	assertMonitors(t, "before login", e.mustOverview(t, ""), publicMonitors)

	login, err := e.auth.Login(ctx, connect.NewRequest(&pb.LoginRequest{Email: "viewer@example.com", Password: "pw"}))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	token := login.Msg.GetToken()
	assertMonitors(t, "after login", e.mustOverview(t, token), memberMonitors)

	if _, err := e.auth.Logout(ctx, withToken(&pb.LogoutRequest{}, token)); err != nil {
		t.Fatalf("Logout: %v", err)
	}

	// The member view is hot in the cache, yet the revoked token gets nothing.
	_, err = e.overview(t, token)
	assertCode(t, err, connect.CodeUnauthenticated)
	assertMonitors(t, "after logout (anonymous)", e.mustOverview(t, ""), publicMonitors)
}

func TestSessionExpiryMidwayStopsRestrictedAccess(t *testing.T) {
	e := newStatusEnv(t)
	e.mem.AddSession("short", "viewer", time.Now().Add(150*time.Millisecond))
	assertMonitors(t, "live session", e.mustOverview(t, "short"), memberMonitors)

	time.Sleep(250 * time.Millisecond)
	_, err := e.overview(t, "short")
	assertCode(t, err, connect.CodeUnauthenticated)
	assertMonitors(t, "anonymous after expiry", e.mustOverview(t, ""), publicMonitors)
}

func TestVisibilityPersistsAndDefaultsThroughAPI(t *testing.T) {
	e := newStatusEnv(t)
	ctx := context.Background()

	t.Run("old client omits the field on create", func(t *testing.T) {
		srv, err := e.server.CreateServer(ctx, adminReq(&pb.CreateServerRequest{Server: &pb.Server{Id: "sNew", Name: "n", Enabled: true}}))
		if err != nil {
			t.Fatal(err)
		}
		if srv.Msg.GetServer().GetVisibility() != pb.Visibility_VISIBILITY_PUBLIC {
			t.Fatalf("server default = %v, want public", srv.Msg.GetServer().GetVisibility())
		}
		mon, err := e.monitor.CreateMonitor(ctx, adminReq(&pb.CreateMonitorRequest{ServerId: "sNew", Monitor: &pb.Monitor{Id: "mNew", Name: "n", Enabled: true}}))
		if err != nil {
			t.Fatal(err)
		}
		if mon.Msg.GetMonitor().GetVisibility() != pb.Visibility_VISIBILITY_PUBLIC {
			t.Fatalf("monitor default = %v, want public", mon.Msg.GetMonitor().GetVisibility())
		}
	})

	t.Run("explicit restricted is saved and echoed", func(t *testing.T) {
		if _, err := e.server.CreateServer(ctx, adminReq(&pb.CreateServerRequest{Server: &pb.Server{Id: "sR", Name: "r", Enabled: true, Visibility: pb.Visibility_VISIBILITY_LOGIN_REQUIRED}})); err != nil {
			t.Fatal(err)
		}
		got, err := e.server.GetServer(ctx, adminReq(&pb.GetServerRequest{Id: "sR"}))
		if err != nil {
			t.Fatal(err)
		}
		if got.Msg.GetServer().GetVisibility() != pb.Visibility_VISIBILITY_LOGIN_REQUIRED {
			t.Fatalf("got %v", got.Msg.GetServer().GetVisibility())
		}
		if _, err := e.monitor.CreateMonitor(ctx, adminReq(&pb.CreateMonitorRequest{ServerId: "sA", Monitor: &pb.Monitor{Id: "mR", Name: "r", Enabled: true, Visibility: pb.Visibility_VISIBILITY_LOGIN_REQUIRED}})); err != nil {
			t.Fatal(err)
		}
		mon, err := e.monitor.GetMonitor(ctx, adminReq(&pb.GetMonitorRequest{ServerId: "sA", MonitorId: "mR"}))
		if err != nil {
			t.Fatal(err)
		}
		if mon.Msg.GetMonitor().GetVisibility() != pb.Visibility_VISIBILITY_LOGIN_REQUIRED {
			t.Fatalf("got %v", mon.Msg.GetMonitor().GetVisibility())
		}
	})

	t.Run("old client omits the field on update and keeps the setting", func(t *testing.T) {
		if _, err := e.server.UpdateServer(ctx, adminReq(&pb.UpdateServerRequest{Id: "sR", Server: &pb.Server{Name: "renamed", Enabled: true}})); err != nil {
			t.Fatal(err)
		}
		got, _ := e.server.GetServer(ctx, adminReq(&pb.GetServerRequest{Id: "sR"}))
		if got.Msg.GetServer().GetName() != "renamed" || got.Msg.GetServer().GetVisibility() != pb.Visibility_VISIBILITY_LOGIN_REQUIRED {
			t.Fatalf("server after omit-update = %v", got.Msg.GetServer())
		}
		if _, err := e.monitor.UpdateMonitor(ctx, adminReq(&pb.UpdateMonitorRequest{ServerId: "sA", MonitorId: "mR", Monitor: &pb.Monitor{Name: "renamed", Enabled: true}})); err != nil {
			t.Fatal(err)
		}
		mon, _ := e.monitor.GetMonitor(ctx, adminReq(&pb.GetMonitorRequest{ServerId: "sA", MonitorId: "mR"}))
		if mon.Msg.GetMonitor().GetName() != "renamed" || mon.Msg.GetMonitor().GetVisibility() != pb.Visibility_VISIBILITY_LOGIN_REQUIRED {
			t.Fatalf("monitor after omit-update = %v", mon.Msg.GetMonitor())
		}
	})

	t.Run("legacy record reads as public and survives an omit-update", func(t *testing.T) {
		got, err := e.server.GetServer(ctx, adminReq(&pb.GetServerRequest{Id: "sD"}))
		if err != nil {
			t.Fatal(err)
		}
		if got.Msg.GetServer().GetVisibility() != pb.Visibility_VISIBILITY_PUBLIC {
			t.Fatalf("legacy server = %v, want public", got.Msg.GetServer().GetVisibility())
		}
		mon, err := e.monitor.GetMonitor(ctx, adminReq(&pb.GetMonitorRequest{ServerId: "sD", MonitorId: "mD1"}))
		if err != nil {
			t.Fatal(err)
		}
		if mon.Msg.GetMonitor().GetVisibility() != pb.Visibility_VISIBILITY_PUBLIC {
			t.Fatalf("legacy monitor = %v, want public", mon.Msg.GetMonitor().GetVisibility())
		}
	})

	t.Run("unknown enum value is rejected", func(t *testing.T) {
		_, err := e.server.UpdateServer(ctx, adminReq(&pb.UpdateServerRequest{Id: "sA", Server: &pb.Server{Name: "A", Enabled: true, Visibility: pb.Visibility(42)}}))
		assertCode(t, err, connect.CodeInvalidArgument)
		_, err = e.monitor.CreateMonitor(ctx, adminReq(&pb.CreateMonitorRequest{ServerId: "sA", Monitor: &pb.Monitor{Name: "x", Visibility: pb.Visibility(42)}}))
		assertCode(t, err, connect.CodeInvalidArgument)
	})

	t.Run("only admins can change visibility", func(t *testing.T) {
		_, err := e.server.UpdateServer(ctx, withToken(&pb.UpdateServerRequest{Id: "sA", Server: &pb.Server{Name: "A", Enabled: true, Visibility: pb.Visibility_VISIBILITY_PUBLIC}}, "viewer-token"))
		assertCode(t, err, connect.CodePermissionDenied)
		_, err = e.monitor.UpdateMonitor(ctx, connect.NewRequest(&pb.UpdateMonitorRequest{ServerId: "sA", MonitorId: "mA1", Monitor: &pb.Monitor{Name: "a1"}}))
		assertCode(t, err, connect.CodeUnauthenticated)
	})
}
