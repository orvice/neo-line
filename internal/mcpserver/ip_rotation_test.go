package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/iprotation/executor"
)

// TestIPRotationToolsRequireAHumanConfirmer proves an MCP token cannot authorize
// a rotation by itself: both the preflight and the submit refuse a call that
// does not name the human who accepts the impact.
func TestIPRotationToolsRequireAHumanConfirmer(t *testing.T) {
	ctx := context.Background()
	client, cleanup := connectIPRotationServer(t)
	t.Cleanup(cleanup)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"preflight_ip_rotation", map[string]any{"server_id": "tw1"}},
		{"preflight_ip_rotation", map[string]any{"server_id": "tw1", "confirmed_by": "   "}},
		{"submit_ip_rotation", map[string]any{"server_id": "tw1", "confirmation_id": "iprc_x"}},
		{"submit_ip_rotation", map[string]any{
			"server_id": "tw1", "idempotency_key": "key-00000001",
			"expected_current_ip": "203.0.113.10", "confirmation_id": "iprc_x",
		}},
	} {
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
		text := ""
		if err != nil {
			text = err.Error()
		} else if res.IsError {
			text = toolText(res)
		} else {
			t.Fatalf("%s %v: an MCP token authorized a rotation without a human confirmer", tc.tool, tc.args)
		}
		if !strings.Contains(text, "confirmed_by") {
			t.Fatalf("%s %v: refusal does not name confirmed_by: %s", tc.tool, tc.args, text)
		}
	}
}

// TestIPRotationToolsAreAbsentWithoutExecutor proves the tools are only
// registered when the executor is wired, so a deployment that disabled rotation
// does not advertise an unusable surface.
func TestIPRotationToolsAreAbsentWithoutExecutor(t *testing.T) {
	ctx := context.Background()
	srv := NewServer(nil, nil, nil, nil)
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	for _, name := range []string{"get_ip_rotation", "preflight_ip_rotation", "submit_ip_rotation"} {
		if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"server_id": "tw1"}}); err == nil {
			t.Errorf("%s is registered without an executor", name)
		}
	}
}

func connectIPRotationServer(t *testing.T) (*mcp.ClientSession, func()) {
	t.Helper()
	ctx := context.Background()
	// The tools are registered whenever the executor is non-nil; the handler
	// guards below run before touching the store, which is all these tests need.
	srv := NewServer(nil, nil, nil, executorStub())
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	return session, func() { _ = session.Close() }
}

func toolText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if text, ok := c.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

// executorStub returns a non-nil executor whose store is nil. The tests only
// exercise the confirmed_by guard, which runs before any store call.
func executorStub() *executor.Service {
	return &executor.Service{}
}
