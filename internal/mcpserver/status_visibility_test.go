package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
)

// TestMCPStatusOverviewIsAnonymousView proves get_status_overview keeps its
// public semantics: even a fully authenticated MCP client only receives what an
// anonymous visitor of the status page may see.
func TestMCPStatusOverviewIsAnonymousView(t *testing.T) {
	const token = "visibility-token"
	t.Setenv("MCP_AUTH_TOKEN", token)

	mem := storetest.NewMemory()
	g := []string{"g1"}
	mem.Seed(
		[]store.Server{
			{ID: "pub", Name: "pub", Enabled: true, Visibility: store.VisibilityPublic},
			{ID: "priv", Name: "priv-server", Enabled: true, Visibility: store.VisibilityLoginRequired},
			{ID: "legacy", Name: "legacy", Enabled: true},
		},
		[]store.Monitor{
			{ID: "pub-pub", Name: "visible", ServerID: "pub", Enabled: true, GroupIDs: g, Visibility: store.VisibilityPublic},
			{ID: "pub-priv", Name: "hidden-monitor", ServerID: "pub", Enabled: true, GroupIDs: g, Visibility: store.VisibilityLoginRequired},
			{ID: "priv-pub", Name: "hidden-by-server", ServerID: "priv", Enabled: true, GroupIDs: g, Visibility: store.VisibilityPublic},
			{ID: "legacy-mon", Name: "legacy-mon", ServerID: "legacy", Enabled: true, GroupIDs: g},
		},
		[]store.MonitorGroup{{ID: "g1", Name: "g1"}},
	)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, mem, nil, nil, nil, nil)
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+token)
		return http.DefaultTransport.RoundTrip(req)
	})}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := mc.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/api/mcp", HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	out := (&client{session: session}).mustCall(t, "get_status_overview", nil)

	var ids []string
	for _, g := range out["groups"].([]any) {
		for _, s := range g.(map[string]any)["servers"].([]any) {
			for _, m := range s.(map[string]any)["monitors"].([]any) {
				ids = append(ids, m.(map[string]any)["id"].(string))
			}
		}
	}
	slices.Sort(ids)
	if want := []string{"legacy-mon", "pub-pub"}; !slices.Equal(ids, want) {
		t.Fatalf("MCP overview monitors = %v, want %v", ids, want)
	}
	raw := mustJSON(t, out)
	for _, secret := range []string{"hidden-monitor", "hidden-by-server", "priv-server", `"priv"`} {
		if strings.Contains(raw, secret) {
			t.Fatalf("MCP overview leaks %s: %s", secret, raw)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
