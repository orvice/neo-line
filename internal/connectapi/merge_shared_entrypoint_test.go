package connectapi

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// TestSharedEntrypointMountsAllThreeServices guards the conflict resolution that
// merged the Grafana alert branch (PR #43) with the IP tracking / IP rotation
// branches already on main. Both sides added a service to the same mux in
// Register, and both changed Register's signature — the IP branches adding
// positional parameters, the alert branch adding a variadic Option. A careless
// resolution drops one service silently: the binary still compiles and the other
// services still answer, so only a mounted-route assertion catches it.
//
// An unmounted service answers Unimplemented. Every service below must instead
// answer something a handler or the shared interceptor produced.
func TestSharedEntrypointMountsAllThreeServices(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin": {
			Token:     "admin",
			Role:      store.RoleAdmin,
			Email:     "admin@example.com",
			ExpiresAt: time.Now().Add(time.Hour),
		},
	}}
	r := gin.New()
	Register(r, st, nil, nil, nil, nil, WithGrafanaAlertQuery(grafanawebhook.NewMemoryStore()))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	base := srv.URL + BasePath
	ctx := context.Background()

	assertMounted := func(name string, err error) {
		if err == nil {
			return
		}
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			t.Fatalf("%s is not mounted: %v", name, err)
		}
	}

	_, err := neolinev1connect.NewGrafanaAlertServiceClient(srv.Client(), base).
		ListAlertEvents(ctx, withAuth(&pb.ListAlertEventsRequest{}, "admin"))
	assertMounted("GrafanaAlertService", err)

	_, err = neolinev1connect.NewServerIPHistoryServiceClient(srv.Client(), base).
		ListServerIPHistory(ctx, withAuth(&pb.ListServerIPHistoryRequest{}, "admin"))
	assertMounted("ServerIPHistoryService", err)

	_, err = neolinev1connect.NewIPRotationServiceClient(srv.Client(), base).
		GetIPRotationConfig(ctx, withAuth(&pb.GetIPRotationConfigRequest{}, "admin"))
	assertMounted("IPRotationService", err)

	// The pre-existing surface must survive the merge too.
	_, err = neolinev1connect.NewAuthServiceClient(srv.Client(), base).
		GetCurrentUser(ctx, withAuth(&pb.GetCurrentUserRequest{}, "admin"))
	assertMounted("AuthService", err)
}

// TestSharedEntrypointRefusesAnonymousCalls pins that the three merged services
// sit behind the same auth interceptor as the rest of the surface: no added
// service may become anonymously reachable through the shared mux.
func TestSharedEntrypointRefusesAnonymousCalls(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin": {
			Token:     "admin",
			Role:      store.RoleAdmin,
			Email:     "admin@example.com",
			ExpiresAt: time.Now().Add(time.Hour),
		},
	}}
	r := gin.New()
	Register(r, st, nil, nil, nil, nil, WithGrafanaAlertQuery(grafanawebhook.NewMemoryStore()))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	base := srv.URL + BasePath
	ctx := context.Background()

	_, alertErr := neolinev1connect.NewGrafanaAlertServiceClient(srv.Client(), base).
		ListAlertEvents(ctx, connect.NewRequest(&pb.ListAlertEventsRequest{}))
	_, historyErr := neolinev1connect.NewServerIPHistoryServiceClient(srv.Client(), base).
		ListServerIPHistory(ctx, connect.NewRequest(&pb.ListServerIPHistoryRequest{}))
	_, rotationErr := neolinev1connect.NewIPRotationServiceClient(srv.Client(), base).
		GetIPRotationConfig(ctx, connect.NewRequest(&pb.GetIPRotationConfigRequest{}))

	cases := map[string]error{
		"GrafanaAlertService":    alertErr,
		"ServerIPHistoryService": historyErr,
		"IPRotationService":      rotationErr,
	}
	for name, err := range cases {
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s anonymously: %v, want unauthenticated", name, err)
		}
	}
}
