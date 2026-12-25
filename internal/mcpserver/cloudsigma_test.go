package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/cloudsigma"
	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// cloudSigmaToolNames are the three read-only tools this stage adds.
var cloudSigmaToolNames = []string{
	"get_cloudsigma_server",
	"get_cloudsigma_ip_info",
	"precheck_cloudsigma_ip_rotation",
}

// cloudSigmaEnv is a mock supplier plus a registry bound to it.
type cloudSigmaEnv struct {
	mock     *cloudsigmatest.Server
	registry *cloudsigma.Registry
	fixture  cloudsigmatest.Fixture
}

// newCloudSigmaEnv builds a registry over a mock with one enabled binding.
func newCloudSigmaEnv(t *testing.T, mutate func(*cloudsigmatest.Fixture)) *cloudSigmaEnv {
	t.Helper()
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	if mutate != nil {
		mutate(&fixture)
	}
	fixture.Install(mock)

	resolver, err := cloudsigma.NewEnvCredentialResolver("clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(key string) (string, bool) {
		switch {
		case strings.HasSuffix(key, "_EMAIL"):
			return fixture.CredentialEmail, true
		case strings.HasSuffix(key, "_PASSWORD"):
			return fixture.CredentialPassword, true
		default:
			return "", false
		}
	}
	bindings := `
bindings:
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "` + fixture.ServerUUID + `"
    credential_ref: "clark"
    enabled: true
`
	registry, err := cloudsigma.ParseRegistry([]byte(bindings), cloudsigma.RegistryOptions{
		Resolver:          resolver,
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
		Timeout:           5 * time.Second,
	})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	return &cloudSigmaEnv{mock: mock, registry: registry, fixture: fixture}
}

// callTool invokes a tool on a server through a real client session, so the
// middleware, the audit wrapper, and the handler all run.
//
// The token source is injected into the request context the same way the HTTP
// middleware does it. Passing an empty source models the anonymous case exactly as
// MCP_ALLOW_ANONYMOUS=true produces it.
func callCloudSigmaTool(t *testing.T, server *mcp.Server, tokenSource, toolName string, args map[string]any) (*mcp.CallToolResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if tokenSource != "" {
		ctx = context.WithValue(ctx, mcpContextTokenSourceKey, tokenSource)
	}

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	return clientSession.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: args})
}

// newServerWithCloudSigma builds an MCP server that carries the CloudSigma tools.
func newServerWithCloudSigma(t *testing.T, env *cloudSigmaEnv) *mcp.Server {
	t.Helper()
	return NewServer(nil, nil, nil, nil, nil, WithCloudSigma(env.registry))
}

// toolText renders a tool result body for assertions.
func cloudSigmaToolText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if result == nil {
		return ""
	}
	var b strings.Builder
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

// -----------------------------------------------------------------------------
// Registration.
// -----------------------------------------------------------------------------

// TestCloudSigmaToolsAreNotRegisteredWhenDisabled proves an unconfigured deployment
// does not advertise the capability.
func TestCloudSigmaToolsAreNotRegisteredWhenDisabled(t *testing.T) {
	disabled, err := cloudsigma.LoadRegistry("", cloudsigma.RegistryOptions{})
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	server := NewServer(nil, nil, nil, nil, nil, WithCloudSigma(disabled))

	for _, name := range cloudSigmaToolNames {
		_, err := callCloudSigmaTool(t, server, "env", name, map[string]any{"server_id": "srv-1"})
		if err == nil {
			t.Fatalf("%s was registered on a disabled deployment", name)
		}
	}
}

// TestCloudSigmaToolsAreRegisteredWhenEnabled proves the three tools appear.
func TestCloudSigmaToolsAreRegisteredWhenEnabled(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	present := make(map[string]bool, len(tools.Tools))
	for _, tool := range tools.Tools {
		present[tool.Name] = true
	}
	for _, name := range cloudSigmaToolNames {
		if !present[name] {
			t.Fatalf("tool %q is not registered", name)
		}
	}
}

// -----------------------------------------------------------------------------
// Authentication, including the anonymous bypass.
// -----------------------------------------------------------------------------

// TestCloudSigmaToolsRejectAnAnonymousContext is the core bypass test: even when the
// MCP endpoint is opened with MCP_ALLOW_ANONYMOUS=true, the three CloudSigma tools
// must refuse a context whose token source is "none".
func TestCloudSigmaToolsRejectAnAnonymousContext(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	for _, name := range cloudSigmaToolNames {
		result, err := callCloudSigmaTool(t, server, "none", name, map[string]any{"server_id": "srv-1"})
		if err == nil {
			// The SDK may surface a handler error either as an error or as an
			// IsError result; both are a refusal.
			if result == nil || !result.IsError {
				t.Fatalf("%s succeeded for an anonymous context: %s", name, cloudSigmaToolText(t, result))
			}
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("an anonymous call produced %d upstream request(s)", len(requests))
	}
}

// TestCloudSigmaToolsRejectAnAbsentTokenSource proves a context that never passed
// through the middleware is also refused, so an in-process caller cannot bypass
// auth by omitting the source entirely.
func TestCloudSigmaToolsRejectAnAbsentTokenSource(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	for _, name := range cloudSigmaToolNames {
		result, err := callCloudSigmaTool(t, server, "", name, map[string]any{"server_id": "srv-1"})
		if err == nil {
			if result == nil || !result.IsError {
				t.Fatalf("%s succeeded without a token source", name)
			}
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("an unauthenticated call produced %d upstream request(s)", len(requests))
	}
}

// TestCloudSigmaToolsRejectAnUnknownTokenSource proves only the two real
// authenticated sources are accepted.
func TestCloudSigmaToolsRejectAnUnknownTokenSource(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	for _, source := range []string{"anonymous", "public", "bypass", "NONE"} {
		result, err := callCloudSigmaTool(t, server, source, "get_cloudsigma_server", map[string]any{"server_id": "srv-1"})
		if err == nil {
			if result == nil || !result.IsError {
				t.Fatalf("token source %q was accepted", source)
			}
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a rejected token source produced %d upstream request(s)", len(requests))
	}
}

// TestAuthenticatedContextClassification pins the accepted sources.
func TestAuthenticatedContextClassification(t *testing.T) {
	accepted := []string{"env", "stored"}
	for _, source := range accepted {
		ctx := context.WithValue(context.Background(), mcpContextTokenSourceKey, source)
		if !authenticatedContext(ctx) {
			t.Fatalf("source %q should be authenticated", source)
		}
	}
	rejected := []string{"", "none", "anonymous", "NONE"}
	for _, source := range rejected {
		ctx := context.WithValue(context.Background(), mcpContextTokenSourceKey, source)
		if authenticatedContext(ctx) {
			t.Fatalf("source %q should be rejected", source)
		}
	}
	// A context with no value at all is rejected.
	if authenticatedContext(context.Background()) {
		t.Fatal("a context with no token source should be rejected")
	}
}

// -----------------------------------------------------------------------------
// Authenticated success paths.
// -----------------------------------------------------------------------------

// TestCloudSigmaToolsSucceedForAnAuthenticatedAdmin covers all three tools.
func TestCloudSigmaToolsSucceedForAnAuthenticatedAdmin(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	t.Run("server", func(t *testing.T) {
		result, err := callCloudSigmaTool(t, server, "stored", "get_cloudsigma_server", map[string]any{"server_id": "srv-1"})
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		if result.IsError {
			t.Fatalf("tool returned an error: %s", cloudSigmaToolText(t, result))
		}
		body := cloudSigmaToolText(t, result)
		if !strings.Contains(body, env.fixture.ServerUUID) {
			t.Fatalf("result does not describe the bound instance: %s", body)
		}
		assertNoCloudSigmaSecrets(t, "server result", body, env.fixture)
	})

	t.Run("ip", func(t *testing.T) {
		result, err := callCloudSigmaTool(t, server, "env", "get_cloudsigma_ip_info", map[string]any{"server_id": "srv-1"})
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		if result.IsError {
			t.Fatalf("tool returned an error: %s", cloudSigmaToolText(t, result))
		}
		body := cloudSigmaToolText(t, result)
		if !strings.Contains(body, env.fixture.DynamicIP) {
			t.Fatalf("result does not carry the running address: %s", body)
		}
		assertNoCloudSigmaSecrets(t, "ip result", body, env.fixture)
	})

	t.Run("precheck", func(t *testing.T) {
		result, err := callCloudSigmaTool(t, server, "stored", "precheck_cloudsigma_ip_rotation", map[string]any{"server_id": "srv-1"})
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		if result.IsError {
			t.Fatalf("tool returned an error: %s", cloudSigmaToolText(t, result))
		}
		body := cloudSigmaToolText(t, result)
		// The candidate semantics must reach the caller.
		if !strings.Contains(body, "candidate") {
			t.Fatalf("result does not carry the verdict: %s", body)
		}
		if !strings.Contains(body, "不是执行授权") {
			t.Fatalf("result does not carry the not-an-authorization wording: %s", body)
		}
		assertNoCloudSigmaSecrets(t, "precheck result", body, env.fixture)
	})

	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

// TestCloudSigmaPrecheckReturnsABlockedVerdictAsASuccessfulCall proves a negative
// verdict is a normal result, not an error.
func TestCloudSigmaPrecheckReturnsABlockedVerdictAsASuccessfulCall(t *testing.T) {
	// The default fixture attaches an ephemeral drive.
	env := newCloudSigmaEnv(t, nil)
	server := newServerWithCloudSigma(t, env)

	result, err := callCloudSigmaTool(t, server, "stored", "precheck_cloudsigma_ip_rotation", map[string]any{"server_id": "srv-1"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.IsError {
		t.Fatalf("a blocked verdict must not be a tool error: %s", cloudSigmaToolText(t, result))
	}
	body := cloudSigmaToolText(t, result)
	if !strings.Contains(body, "ephemeral_drive") {
		t.Fatalf("result does not name the blocker: %s", body)
	}
	if strings.Contains(body, `"change_allowed":true`) {
		t.Fatalf("result claims a change is allowed: %s", body)
	}
}

// -----------------------------------------------------------------------------
// Cross-instance and unbound guards.
// -----------------------------------------------------------------------------

// TestCloudSigmaToolsRejectUnboundServerIDsWithoutAnUpstreamRequest covers the越权
// case on the MCP surface.
func TestCloudSigmaToolsRejectUnboundServerIDsWithoutAnUpstreamRequest(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	for _, name := range cloudSigmaToolNames {
		for _, serverID := range []string{"srv-2", "srv-other", "srv-1-extra"} {
			result, err := callCloudSigmaTool(t, server, "stored", name, map[string]any{"server_id": serverID})
			if err == nil {
				if result == nil || !result.IsError {
					t.Fatalf("%s accepted unbound server %q", name, serverID)
				}
				body := cloudSigmaToolText(t, result)
				if !strings.Contains(body, "no enabled CloudSigma binding") {
					t.Fatalf("%s: body = %s, want a generic unbound message", name, body)
				}
			}
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("an unbound server id produced %d upstream request(s)", len(requests))
	}
}

// TestCloudSigmaToolInputHasNoCrossInstanceFields proves the tool schema cannot
// carry an instance override. The SDK validates arguments against the generated
// schema before the handler runs, so an attempt to add instance_uuid, region,
// credential_ref, or a URL is rejected outright rather than ignored — a stronger
// guarantee than the handler silently dropping it.
func TestCloudSigmaToolInputHasNoCrossInstanceFields(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	// Attach every override a caller might try.
	result, err := callCloudSigmaTool(t, server, "stored", "get_cloudsigma_server", map[string]any{
		"server_id":      "srv-1",
		"instance_uuid":  env.fixture.OtherServerUUID,
		"region":         "zrh",
		"credential_ref": "other",
		"url":            "https://evil.example/",
	})
	// The call must fail at argument validation, and the message must name the
	// rejected properties rather than accept them.
	if err == nil && (result == nil || !result.IsError) {
		t.Fatalf("the tool accepted cross-instance arguments: %s", cloudSigmaToolText(t, result))
	}
	combined := ""
	if err != nil {
		combined = err.Error()
	}
	combined += cloudSigmaToolText(t, result)
	if !strings.Contains(combined, "unexpected additional properties") {
		t.Fatalf("the refusal did not name the schema violation: %s", combined)
	}

	// Nothing reached the supplier.
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a rejected argument set produced %d upstream request(s)", len(requests))
	}

	// With only server_id, the bound instance is described, so the rejection is
	// about the extra fields and not about the tool being broken.
	ok, err := callCloudSigmaTool(t, server, "stored", "get_cloudsigma_server", map[string]any{"server_id": "srv-1"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if ok.IsError {
		t.Fatalf("tool returned an error: %s", cloudSigmaToolText(t, ok))
	}
	if body := cloudSigmaToolText(t, ok); !strings.Contains(body, env.fixture.ServerUUID) {
		t.Fatalf("result does not describe the bound instance: %s", body)
	}
	for _, path := range env.mock.Paths() {
		if !strings.HasPrefix(path, "servers/"+env.fixture.ServerUUID+"/") {
			t.Fatalf("the tool read an unexpected path: %s", path)
		}
	}
}

// TestCloudSigmaToolsRejectAnEmptyServerID proves a missing id is refused locally.
func TestCloudSigmaToolsRejectAnEmptyServerID(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	for _, name := range cloudSigmaToolNames {
		result, err := callCloudSigmaTool(t, server, "stored", name, map[string]any{"server_id": "   "})
		if err == nil {
			if result == nil || !result.IsError {
				t.Fatalf("%s accepted an empty server_id", name)
			}
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("an empty server id produced %d upstream request(s)", len(requests))
	}
}

// -----------------------------------------------------------------------------
// Upstream failure sanitization.
// -----------------------------------------------------------------------------

// TestCloudSigmaToolsSanitizeUpstreamFailures proves a supplier failure does not
// carry the upstream body or a credential across the MCP boundary.
func TestCloudSigmaToolsSanitizeUpstreamFailures(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
		cloudsigmatest.WriteRaw(w, http.StatusInternalServerError,
			`{"error":"`+env.fixture.CredentialPassword+` and `+env.fixture.VNCPassword+`"}`)
	})
	server := newServerWithCloudSigma(t, env)

	result, err := callCloudSigmaTool(t, server, "stored", "get_cloudsigma_server", map[string]any{"server_id": "srv-1"})
	body := cloudSigmaToolText(t, result)
	if err != nil && strings.Contains(err.Error(), env.fixture.CredentialPassword) {
		t.Fatalf("the error leaked the credential: %v", err)
	}
	assertNoCloudSigmaSecrets(t, "failure result", body, env.fixture)
	if strings.Contains(body, `"error":"`+env.fixture.CredentialPassword) {
		t.Fatalf("the upstream body reached the caller: %s", body)
	}
}

// TestSanitizeCloudSigmaErrorIsExhaustive walks every sentinel and asserts the
// message is a package-owned string.
func TestSanitizeCloudSigmaErrorIsExhaustive(t *testing.T) {
	cases := []error{
		cloudsigma.ErrUnauthorized,
		cloudsigma.ErrNotFound,
		cloudsigma.ErrUnsupportedEndpoint,
		cloudsigma.ErrUnconfirmed,
		cloudsigma.ErrResourceNotOwned,
		cloudsigma.ErrMalformedResponse,
		cloudsigma.ErrResponseTooLarge,
		cloudsigma.ErrTimeout,
		cloudsigma.ErrUpstreamError,
		cloudsigma.ErrNetwork,
		cloudsigma.ErrPolicyViolation,
		cloudsigma.ErrInvalidConfig,
	}
	for _, sentinel := range cases {
		err := sanitizeCloudSigmaError(sentinel)
		if err == nil {
			t.Fatalf("%v produced a nil error", sentinel)
		}
		// The message must not repeat the internal operation names or a URL.
		for _, forbidden := range []string{"http://", "https://", "Authorization", "Basic "} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("%v message contains %q: %v", sentinel, forbidden, err)
			}
		}
	}
	// An unknown error still maps to a fixed message.
	unknown := sanitizeCloudSigmaError(context.Canceled)
	if unknown == nil || strings.Contains(unknown.Error(), "context canceled") {
		t.Fatalf("an unknown error was echoed: %v", unknown)
	}
}

// TestCloudSigmaToolInputSchemaIsMinimal proves the registered schema exposes only
// server_id.
func TestCloudSigmaToolInputSchemaIsMinimal(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	server := newServerWithCloudSigma(t, env)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range tools.Tools {
		if !isCloudSigmaTool(tool.Name) {
			continue
		}
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("Marshal(%s schema): %v", tool.Name, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(schema, &decoded); err != nil {
			t.Fatalf("Unmarshal(%s schema): %v", tool.Name, err)
		}
		properties, _ := decoded["properties"].(map[string]any)
		if len(properties) != 1 {
			t.Fatalf("%s schema exposes %d properties, want only server_id: %s", tool.Name, len(properties), schema)
		}
		if _, ok := properties["server_id"]; !ok {
			t.Fatalf("%s schema has no server_id: %s", tool.Name, schema)
		}
	}
}

// TestCloudSigmaToolResourceTypeIsAudited covers the audit resource-type mapping.
func TestCloudSigmaToolResourceTypeIsAudited(t *testing.T) {
	for _, name := range cloudSigmaToolNames {
		if got := mcpResourceType(name); got != "cloudsigma" {
			t.Fatalf("mcpResourceType(%q) = %q, want cloudsigma", name, got)
		}
	}
	// A future CloudSigma write tool must not inherit the read-only audit class.
	if got := mcpResourceType("update_cloudsigma_server"); got == "cloudsigma" {
		t.Fatal("a hypothetical write tool inherited the cloudsigma audit type")
	}
	// Existing mappings are unchanged.
	cases := map[string]string{
		"ssh_exec":         "ssh",
		"get_server":       "server",
		"list_monitors":    "monitor",
		"create_mcp_token": "mcp_token",
	}
	for name, want := range cases {
		if got := mcpResourceType(name); got != want {
			t.Fatalf("mcpResourceType(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestCloudSigmaToolsWriteAuditEntries proves each call is audited with the
// cloudsigma resource type and no secret.
func TestCloudSigmaToolsWriteAuditEntries(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	audits := &memoryAuditStore{}
	server := NewServer(audits, nil, nil, nil, nil, WithCloudSigma(env.registry))

	result, err := callCloudSigmaTool(t, server, "stored", "precheck_cloudsigma_ip_rotation", map[string]any{"server_id": "srv-1"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool returned an error: %s", cloudSigmaToolText(t, result))
	}

	entries := audits.Entries()
	if len(entries) == 0 {
		t.Fatal("the tool call was not audited")
	}
	entry := entries[len(entries)-1]
	if entry.ResourceType != "cloudsigma" {
		t.Fatalf("resource_type = %q, want cloudsigma", entry.ResourceType)
	}
	if entry.ResourceID != "srv-1" {
		t.Fatalf("resource_id = %q, want srv-1", entry.ResourceID)
	}
	if entry.Action != "precheck_cloudsigma_ip_rotation" {
		t.Fatalf("action = %q", entry.Action)
	}
	if !entry.Success {
		t.Fatalf("a successful call was audited as failed: %+v", entry)
	}
	rendered, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("Marshal(audit): %v", err)
	}
	assertNoCloudSigmaSecrets(t, "audit entry", string(rendered), env.fixture)
}

// memoryAuditStore is a store.Store that only records audit entries. Any other
// method panics through the embedded nil interface, which proves a tool call did not
// reach an unrelated part of the store.
type memoryAuditStore struct {
	store.Store
	mu      chan struct{}
	entries []store.AuditLog
}

func (m *memoryAuditStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	if m.mu == nil {
		m.mu = make(chan struct{}, 1)
	}
	m.mu <- struct{}{}
	m.entries = append(m.entries, entry)
	<-m.mu
	return nil
}

func (m *memoryAuditStore) Entries() []store.AuditLog {
	return m.entries
}

// isCloudSigmaTool reports whether a tool name is one of the read-only trio.
func isCloudSigmaTool(name string) bool {
	for _, candidate := range cloudSigmaToolNames {
		if name == candidate {
			return true
		}
	}
	return false
}

// assertNoCloudSigmaSecrets fails if a rendered payload contains a planted secret.
func assertNoCloudSigmaSecrets(t *testing.T, what, rendered string, fixture cloudsigmatest.Fixture) {
	t.Helper()
	for name, secret := range map[string]string{
		"credential email":    fixture.CredentialEmail,
		"credential password": fixture.CredentialPassword,
		"vnc_password":        fixture.VNCPassword,
		"meta secret":         fixture.MetaSecret,
	} {
		if secret != "" && strings.Contains(rendered, secret) {
			t.Fatalf("%s leaked the %s: %s", what, name, rendered)
		}
	}
	for _, field := range []string{"vnc_password", "Authorization", "Basic "} {
		if strings.Contains(rendered, field) {
			t.Fatalf("%s contains %q: %s", what, field, rendered)
		}
	}
}

// TestCloudSigmaToolsOverHTTPRejectAnAnonymousOptIn is the end-to-end form of the
// bypass test: with MCP_ALLOW_ANONYMOUS=true, an anonymous HTTP call reaches the
// endpoint but the CloudSigma tool itself still refuses.
func TestCloudSigmaToolsOverHTTPRejectAnAnonymousOptIn(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	// No token store and no env token, so the middleware lets the call through.
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "true")

	gin.SetMode(gin.TestMode)
	router := gin.New()
	Register(router, nil, nil, nil, nil, nil, WithCloudSigma(env.registry))

	// Initialize a session, then call the tool in the same stream. The stateless
	// handler accepts a standalone tools/call, so one request is enough.
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_cloudsigma_server","arguments":{"server_id":"srv-1"}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// The middleware allowed the request (that is the point), so the response is a
	// JSON-RPC body. It must describe a refusal, not a successful read.
	response := w.Body.String()
	if w.Code == http.StatusUnauthorized {
		// A stricter deployment is also acceptable; the tool never ran.
		if requests := env.mock.Requests(); len(requests) != 0 {
			t.Fatalf("a 401 still produced %d upstream request(s)", len(requests))
		}
		return
	}
	if !strings.Contains(response, "authenticated MCP token") {
		t.Fatalf("an anonymous call was not refused by the tool: %s", response)
	}
	if strings.Contains(response, env.fixture.ServerUUID) {
		t.Fatalf("an anonymous call returned server data: %s", response)
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("an anonymous call produced %d upstream request(s)", len(requests))
	}
}

// TestCloudSigmaToolsOverHTTPAcceptAToken proves the authenticated HTTP path works
// end to end.
func TestCloudSigmaToolsOverHTTPAcceptAToken(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	t.Setenv("MCP_AUTH_TOKEN", "static-secret")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")

	gin.SetMode(gin.TestMode)
	router := gin.New()
	Register(router, nil, nil, nil, nil, nil, WithCloudSigma(env.registry))

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_cloudsigma_server","arguments":{"server_id":"srv-1"}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer static-secret")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	response := w.Body.String()
	if !strings.Contains(response, env.fixture.ServerUUID) {
		t.Fatalf("an authenticated call did not return the server: %s", response)
	}
	assertNoCloudSigmaSecrets(t, "http result", response, env.fixture)
	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

// TestMemoryAuditStoreSessionPathIsUnused documents that the CloudSigma tools never
// call GetSession: MCP authentication is owned by the HTTP middleware, and the
// handler only checks the resulting token source. A nil session store must therefore
// be fine, which the other tests already exercise.
func TestMemoryAuditStoreSessionPathIsUnused(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	// Passing nil for the store proves the tools do not touch it.
	server := NewServer(nil, nil, nil, nil, nil, WithCloudSigma(env.registry))
	result, err := callCloudSigmaTool(t, server, "stored", "get_cloudsigma_server", map[string]any{"server_id": "srv-1"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.IsError {
		t.Fatalf("tool returned an error with a nil store: %s", cloudSigmaToolText(t, result))
	}
}

// TestCloudSigmaToolsRejectAnUnauthorizedSupplier proves a 401 from the supplier is
// reported as a sanitized failure rather than data.
func TestCloudSigmaToolsRejectAnUnauthorizedSupplier(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	env.mock.HandleStatus("servers/"+env.fixture.ServerUUID+"/", http.StatusUnauthorized)
	server := newServerWithCloudSigma(t, env)

	result, err := callCloudSigmaTool(t, server, "stored", "get_cloudsigma_server", map[string]any{"server_id": "srv-1"})
	if err == nil {
		if result == nil || !result.IsError {
			t.Fatalf("a supplier 401 produced a success: %s", cloudSigmaToolText(t, result))
		}
		body := cloudSigmaToolText(t, result)
		if !strings.Contains(body, "rejected the configured credential") {
			t.Fatalf("body = %s, want the sanitized unauthorized message", body)
		}
	}
	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

var _ = mongo.ErrNoDocuments

// TestCloudSigmaAuditTypeWinsOverIPRotation guards a merge hazard: main's
// ip_rotation audit rule matches any tool name containing "ip_rotation", and
// precheck_cloudsigma_ip_rotation contains it. If the CloudSigma rule were placed
// after it, this read-only supplier tool would be filed under the rotation resource
// type — the type that can submit a rotation — which would misattribute reads as
// rotation activity in the audit trail.
func TestCloudSigmaAuditTypeWinsOverIPRotation(t *testing.T) {
	if got := mcpResourceType("precheck_cloudsigma_ip_rotation"); got != "cloudsigma" {
		t.Fatalf("mcpResourceType(precheck_cloudsigma_ip_rotation) = %q, want cloudsigma", got)
	}
	// The genuine rotation tools keep their own type.
	for _, name := range []string{
		"get_ip_rotation",
		"list_ip_rotation_operations",
		"preflight_ip_rotation",
		"submit_ip_rotation",
		"get_ip_rotation_operation",
		"resolve_ip_rotation_operation",
	} {
		if got := mcpResourceType(name); got != "ip_rotation" {
			t.Fatalf("mcpResourceType(%q) = %q, want ip_rotation", name, got)
		}
	}
	// And the CloudSigma read-only tools are unaffected.
	for _, name := range []string{"get_cloudsigma_server", "get_cloudsigma_ip_info"} {
		if got := mcpResourceType(name); got != "cloudsigma" {
			t.Fatalf("mcpResourceType(%q) = %q, want cloudsigma", name, got)
		}
	}
}

// TestCloudSigmaToolsRejectADisabledBindingWithoutAnUpstreamRequest pins finding 5
// on the MCP surface: a server id parked with enabled: false is refused by all
// three tools with no upstream request, while an enabled sibling still works.
func TestCloudSigmaToolsRejectADisabledBindingWithoutAnUpstreamRequest(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.SystemDriveOnly = true
	fixture.Install(mock)

	resolver, err := cloudsigma.NewEnvCredentialResolver("clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(key string) (string, bool) {
		switch {
		case strings.HasSuffix(key, "_EMAIL"):
			return fixture.CredentialEmail, true
		case strings.HasSuffix(key, "_PASSWORD"):
			return fixture.CredentialPassword, true
		default:
			return "", false
		}
	}
	bindings := `
bindings:
  - server_id: "srv-parked"
    region: "crk"
    instance_uuid: "` + fixture.ServerUUID + `"
    credential_ref: "clark"
    enabled: false
  - server_id: "srv-enabled"
    region: "crk"
    instance_uuid: "` + fixture.OtherServerUUID + `"
    credential_ref: "clark"
    enabled: true
`
	registry, err := cloudsigma.ParseRegistry([]byte(bindings), cloudsigma.RegistryOptions{
		Resolver:          resolver,
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
		Timeout:           5 * time.Second,
	})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	server := NewServer(nil, nil, nil, nil, nil, WithCloudSigma(registry))
	mock.Reset()

	for _, name := range cloudSigmaToolNames {
		result, err := callCloudSigmaTool(t, server, "stored", name, map[string]any{"server_id": "srv-parked"})
		if err == nil {
			if result == nil || !result.IsError {
				t.Fatalf("%s accepted a parked binding", name)
			}
			if body := cloudSigmaToolText(t, result); !strings.Contains(body, "no enabled CloudSigma binding") {
				t.Fatalf("%s: body = %s, want a generic unbound message", name, body)
			}
		}
	}
	if requests := mock.Requests(); len(requests) != 0 {
		t.Fatalf("a parked binding produced %d upstream request(s)", len(requests))
	}

	// The enabled sibling resolves to a service, which proves the registry did not
	// reject the whole file: only the parked entry is unreachable. The mock does not
	// serve the sibling's instance, so the read itself fails; that is a supplier
	// fact, not a binding refusal, and it is distinguishable by the message.
	result, err := callCloudSigmaTool(t, server, "stored", "get_cloudsigma_server", map[string]any{"server_id": "srv-enabled"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	body := cloudSigmaToolText(t, result)
	if strings.Contains(body, "no enabled CloudSigma binding") {
		t.Fatalf("the enabled sibling was refused as unbound: %s", body)
	}
}

// TestCloudSigmaToolsAbsentWhenAllBindingsDisabled proves a file whose every entry
// is parked leaves the feature off, so the tools are not advertised at all.
func TestCloudSigmaToolsAbsentWhenAllBindingsDisabled(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.Install(mock)

	resolver, err := cloudsigma.NewEnvCredentialResolver("clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(string) (string, bool) { return "x", true }
	bindings := `
bindings:
  - server_id: "srv-parked"
    region: "crk"
    instance_uuid: "` + fixture.ServerUUID + `"
    credential_ref: "clark"
    enabled: false
`
	registry, err := cloudsigma.ParseRegistry([]byte(bindings), cloudsigma.RegistryOptions{
		Resolver:          resolver,
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
	})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	if registry.Enabled() {
		t.Fatal("a file with only disabled bindings must leave the feature off")
	}

	server := NewServer(nil, nil, nil, nil, nil, WithCloudSigma(registry))
	for _, name := range cloudSigmaToolNames {
		if _, err := callCloudSigmaTool(t, server, "stored", name, map[string]any{"server_id": "srv-parked"}); err == nil {
			t.Fatalf("%s was registered although every binding is disabled", name)
		}
	}
}

// TestAllThreeIPToolFamiliesCoexist is the three-way counterpart of main's
// TestBothIPToolFamiliesRegisterTogether. Main's test guards ip_history against
// ip_rotation; this branch adds a third family, so the coexistence guarantee has
// to cover all three at once and confirm the audit classification of each.
func TestAllThreeIPToolFamiliesCoexist(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	// Wire all three engines: a history manager, a rotation executor, and the
	// CloudSigma registry.
	historyMgr := iphistory.NewManager(newIPTestStore(), &ipResolver{}, iphistory.Config{})
	historyMgr.SetReplicaID("replica-cloudsigma-coexistence")
	rotationExec := executorStub()

	server := NewServer(nil, nil, nil, historyMgr, rotationExec, WithCloudSigma(env.registry))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	registered := make(map[string]bool, len(tools.Tools))
	for _, tool := range tools.Tools {
		registered[tool.Name] = true
	}

	families := map[string][]string{
		"cloudsigma": {
			"get_cloudsigma_server",
			"get_cloudsigma_ip_info",
			"precheck_cloudsigma_ip_rotation",
		},
		"ip_history": {"get_server_ip", "list_server_ip_history", "refresh_server_ip"},
		"ip_rotation": {
			"get_ip_rotation",
			"list_ip_rotation_operations",
			"preflight_ip_rotation",
			"submit_ip_rotation",
			"resolve_ip_rotation_operation",
		},
	}
	for family, names := range families {
		for _, name := range names {
			if !registered[name] {
				t.Fatalf("%s tool %q is missing although its engine is wired", family, name)
			}
		}
	}

	// The audit classification must separate all three families, with the
	// CloudSigma precheck staying out of the rotation class.
	for name := range registered {
		want := ""
		switch {
		case isCloudSigmaTool(name):
			want = "cloudsigma"
		case name == "refresh_server_ip":
			want = resourceTypeIPRefresh
		case name == "get_server_ip", name == "list_server_ip_history":
			want = resourceTypeIPHistory
		case strings.Contains(name, "ip_rotation"):
			want = "ip_rotation"
		}
		if want == "" {
			continue
		}
		if got := mcpResourceType(name); got != want {
			t.Fatalf("mcpResourceType(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestCloudSigmaAuditTypeIsDistinctFromAllIPTypes pins the exact classification of
// the one tool whose name spans two families' patterns.
func TestCloudSigmaAuditTypeIsDistinctFromAllIPTypes(t *testing.T) {
	cases := map[string]string{
		// CloudSigma read-only: must not be filed as rotation or history.
		"precheck_cloudsigma_ip_rotation": "cloudsigma",
		"get_cloudsigma_server":           "cloudsigma",
		"get_cloudsigma_ip_info":          "cloudsigma",
		// History family.
		"get_server_ip":          resourceTypeIPHistory,
		"list_server_ip_history": resourceTypeIPHistory,
		"refresh_server_ip":      resourceTypeIPRefresh,
		// Rotation family.
		"get_ip_rotation":               "ip_rotation",
		"submit_ip_rotation":            "ip_rotation",
		"preflight_ip_rotation":         "ip_rotation",
		"list_ip_rotation_operations":   "ip_rotation",
		"resolve_ip_rotation_operation": "ip_rotation",
	}
	for name, want := range cases {
		if got := mcpResourceType(name); got != want {
			t.Fatalf("mcpResourceType(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestFourWayToolFamiliesCoexist is the four-way counterpart of main's
// TestThreeWayToolFamiliesCoexist. Main's test guards alert + history + rotation;
// this branch adds CloudSigma as a fourth family, so the coexistence guarantee has
// to be re-established with all four present at once.
//
// The CloudSigma tools are added through WithCloudSigma, the same variadic option
// pattern main uses for alerts, so a conflict resolution that dropped one option
// would show up here as a missing family.
func TestFourWayToolFamiliesCoexist(t *testing.T) {
	env := newCloudSigmaEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	historyMgr := iphistory.NewManager(newIPTestStore(), &ipResolver{}, iphistory.Config{})
	historyMgr.SetReplicaID("replica-four-way")
	rotationExec := executorStub()

	server := NewServer(nil, nil, nil, historyMgr, rotationExec,
		WithGrafanaAlertQuery(grafanawebhook.NewMemoryStore()),
		WithCloudSigma(env.registry))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	registered := make(map[string]bool, len(tools.Tools))
	for _, tool := range tools.Tools {
		registered[tool.Name] = true
	}

	families := map[string][]string{
		"grafana_alert": {"list_alert_events", "get_alert_event", "list_active_alerts", "list_server_alerts"},
		"ip_history":    {"get_server_ip", "list_server_ip_history", "refresh_server_ip"},
		"ip_rotation": {
			"get_ip_rotation",
			"list_ip_rotation_operations",
			"preflight_ip_rotation",
			"submit_ip_rotation",
			"resolve_ip_rotation_operation",
		},
		"cloudsigma": {
			"get_cloudsigma_server",
			"get_cloudsigma_ip_info",
			"precheck_cloudsigma_ip_rotation",
		},
	}
	for family, names := range families {
		for _, name := range names {
			if !registered[name] {
				t.Fatalf("%s tool %q is missing although all four engines are wired", family, name)
			}
		}
	}

	// Every family must keep its own audit classification, so a four-way merge
	// cannot quietly fold one family into another.
	expected := map[string]string{
		"list_alert_events":               "grafana_alert_event",
		"get_alert_event":                 "grafana_alert_event",
		"list_active_alerts":              "grafana_alert_event",
		"list_server_alerts":              "grafana_alert_event",
		"get_server_ip":                   resourceTypeIPHistory,
		"list_server_ip_history":          resourceTypeIPHistory,
		"refresh_server_ip":               resourceTypeIPRefresh,
		"get_ip_rotation":                 "ip_rotation",
		"submit_ip_rotation":              "ip_rotation",
		"preflight_ip_rotation":           "ip_rotation",
		"list_ip_rotation_operations":     "ip_rotation",
		"resolve_ip_rotation_operation":   "ip_rotation",
		"get_cloudsigma_server":           "cloudsigma",
		"get_cloudsigma_ip_info":          "cloudsigma",
		"precheck_cloudsigma_ip_rotation": "cloudsigma",
	}
	for name, want := range expected {
		if got := mcpResourceType(name); got != want {
			t.Fatalf("mcpResourceType(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestCloudSigmaAbsentWithoutItsOption proves the CloudSigma family appears only
// when its option is supplied, so the four-way merge cannot leave the tools
// registered on a deployment that never configured the feature.
func TestCloudSigmaAbsentWithoutItsOption(t *testing.T) {
	historyMgr := iphistory.NewManager(newIPTestStore(), &ipResolver{}, iphistory.Config{})
	historyMgr.SetReplicaID("replica-no-cloudsigma")

	// All the other engines wired, CloudSigma deliberately omitted.
	server := NewServer(nil, nil, nil, historyMgr, executorStub(),
		WithGrafanaAlertQuery(grafanawebhook.NewMemoryStore()))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range tools.Tools {
		if isCloudSigmaTool(tool.Name) {
			t.Fatalf("CloudSigma tool %q registered without WithCloudSigma", tool.Name)
		}
	}
}
