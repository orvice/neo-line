package mcpserver

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/iprotation/executor"
)

// TestThreeWayToolFamiliesCoexist guards the conflict resolution that merged the
// Grafana alert webhook branch (PR #43) with the DDNS IP tracking and IP rotation
// branches already on main. All three families reach the server through the same
// constructor and Register wrapper, so a careless resolution can silently drop
// one of them: the IP branches took positional parameters, the alert branch took
// a variadic option, and both edited the same tail of NewServer.
//
// Each family must appear exactly when its own engine/option is supplied, and the
// alert tools must stay absent when no query is configured rather than being
// registered in an always-failing state.
func TestThreeWayToolFamiliesCoexist(t *testing.T) {
	alertTools := []string{
		"list_alert_events",
		"get_alert_event",
		"list_active_alerts",
		"list_server_alerts",
	}
	ipHistoryTools := []string{"get_server_ip", "list_server_ip_history", "refresh_server_ip"}
	ipRotationTools := []string{
		"get_ip_rotation",
		"list_ip_rotation_operations",
		"preflight_ip_rotation",
		"submit_ip_rotation",
		"resolve_ip_rotation_operation",
	}

	all := append(append(append([]string{}, alertTools...), ipHistoryTools...), ipRotationTools...)

	cases := []struct {
		name      string
		alerts    bool
		ipHistory bool
		rotation  bool
		absent    []string
	}{
		{
			name:      "all three wired",
			alerts:    true,
			ipHistory: true,
			rotation:  true,
		},
		{
			name:   "alerts alone",
			alerts: true,
			absent: append(append([]string{}, ipHistoryTools...), ipRotationTools...),
		},
		{
			name:      "ip families without alerts",
			ipHistory: true,
			rotation:  true,
			absent:    alertTools,
		},
		{
			name:   "nothing wired",
			absent: all,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			var historyMgr *iphistory.Manager
			if tc.ipHistory {
				st := newIPTestStore()
				historyMgr = iphistory.NewManager(st, &ipResolver{}, iphistory.Config{})
				historyMgr.SetReplicaID("replica-three-way-test")
			}
			var rotationExec *executor.Service
			if tc.rotation {
				rotationExec = executorStub()
			}

			var opts []ServerOption
			if tc.alerts {
				opts = append(opts, WithGrafanaAlertQuery(grafanawebhook.NewMemoryStore()))
			}

			srv := NewServer(nil, nil, nil, historyMgr, rotationExec, opts...)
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

			listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
			if err != nil {
				t.Fatal(err)
			}
			registered := make(map[string]bool, len(listed.Tools))
			for _, tool := range listed.Tools {
				registered[tool.Name] = true
			}

			want := map[string]bool{}
			if tc.alerts {
				for _, name := range alertTools {
					want[name] = true
				}
			}
			if tc.ipHistory {
				for _, name := range ipHistoryTools {
					want[name] = true
				}
			}
			if tc.rotation {
				for _, name := range ipRotationTools {
					want[name] = true
				}
			}
			for _, name := range all {
				if want[name] && !registered[name] {
					t.Errorf("%s is missing although its engine/option is wired", name)
				}
				if !want[name] && registered[name] {
					t.Errorf("%s is registered although its engine/option is absent", name)
				}
			}
		})
	}
}

// TestAlertToolsAreAuditedAsAlertResource pins the merged mcpResourceType order.
// The alert branch matched "alert" first because "list_server_alerts" contains
// "server"; the IP branch matched its own tools before the generic prefixes. The
// union must keep both: an alert tool must never be filed as a plain server read,
// and an IP tracking tool must never be filed as a server read either.
func TestAlertToolsAreAuditedAsAlertResource(t *testing.T) {
	cases := map[string]string{
		"list_server_alerts":     "grafana_alert_event",
		"get_alert_event":        "grafana_alert_event",
		"list_alert_events":      "grafana_alert_event",
		"list_active_alerts":     "grafana_alert_event",
		"get_server_ip":          resourceTypeIPHistory,
		"list_server_ip_history": resourceTypeIPHistory,
		"refresh_server_ip":      resourceTypeIPRefresh,
		"get_ip_rotation":        "ip_rotation",
		"list_servers":           "server",
		"get_server_health":      "server",
		"ssh_exec":               "ssh",
	}
	for tool, want := range cases {
		if got := mcpResourceType(tool); got != want {
			t.Errorf("mcpResourceType(%q) = %q, want %q", tool, got, want)
		}
	}
}
