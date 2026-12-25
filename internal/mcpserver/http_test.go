package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func newRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, nil, nil, nil, nil, nil)
	return r
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`

func mcpRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	return req
}

func TestMCPDeniesAnonymousByDefault(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	r := newRouter()

	w := httptest.NewRecorder()
	r.ServeHTTP(w, mcpRequest(initBody))

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for anonymous request by default, got %d", w.Code)
	}
}

func TestMCPAllowsAnonymousWhenOptedIn(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "true")
	r := newRouter()

	w := httptest.NewRecorder()
	r.ServeHTTP(w, mcpRequest(initBody))

	if w.Code == http.StatusUnauthorized {
		t.Fatalf("expected request to pass with MCP_ALLOW_ANONYMOUS=true, got 401")
	}
}

func TestMCPRejectsMissingToken(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "secret")
	r := newRouter()

	w := httptest.NewRecorder()
	r.ServeHTTP(w, mcpRequest(initBody))

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", w.Code)
	}
}

func TestMCPAcceptsBearerToken(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "secret")
	r := newRouter()

	req := mcpRequest(initBody)
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code == http.StatusUnauthorized {
		t.Fatalf("expected bearer token to authorize, got 401")
	}
}

func TestMCPAcceptsHeaderToken(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "secret")
	r := newRouter()

	req := mcpRequest(initBody)
	req.Header.Set("X-MCP-Token", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code == http.StatusUnauthorized {
		t.Fatalf("expected X-MCP-Token to authorize, got 401")
	}
}

func TestMCPGetReturnsMethodNotAllowed(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "secret")
	r := newRouter()

	req := httptest.NewRequest(http.MethodGet, "/api/mcp", nil)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Accept", "text/event-stream")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET, got %d", w.Code)
	}
	if got := w.Header().Get("Allow"); got != "POST" {
		t.Fatalf("expected Allow: POST, got %q", got)
	}
}

func TestMCPStatelessJSONPost(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "secret")
	r := newRouter()

	post := func(body string) *httptest.ResponseRecorder {
		req := mcpRequest(body)
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// No Mcp-Session-Id is carried between calls: each POST stands alone.
	w := post(initBody)
	if w.Code != http.StatusOK {
		t.Fatalf("initialize: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("initialize: expected application/json, got %q", ct)
	}
	if !strings.Contains(w.Body.String(), `"serverInfo"`) {
		t.Fatalf("initialize: unexpected body %s", w.Body.String())
	}

	w = post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("tools/list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("tools/list: expected application/json, got %q", ct)
	}
	if !strings.Contains(w.Body.String(), `"list_servers"`) {
		t.Fatalf("tools/list: missing tool, body %s", w.Body.String())
	}
}
