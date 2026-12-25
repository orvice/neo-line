package mcpserver

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/iprotation/executor"
)

// TestBothIPToolFamiliesRegisterTogether guards the merge of the DDNS IP
// tracking branch with the public-IP rotation branch: each side registered its
// own tools through the same constructor, so a bad conflict resolution can
// silently drop one family. Both must be present when both engines are wired,
// and each must disappear only when its own engine is absent.
func TestBothIPToolFamiliesRegisterTogether(t *testing.T) {
	ipHistoryTools := []string{"get_server_ip", "list_server_ip_history", "refresh_server_ip"}
	ipRotationTools := []string{
		"get_ip_rotation",
		"list_ip_rotation_operations",
		"preflight_ip_rotation",
		"submit_ip_rotation",
		"resolve_ip_rotation_operation",
	}

	cases := []struct {
		name      string
		ipHistory bool
		rotation  bool
		want      []string
		absent    []string
	}{
		{
			name:      "both wired",
			ipHistory: true,
			rotation:  true,
			want:      append(append([]string{}, ipHistoryTools...), ipRotationTools...),
		},
		{
			name:      "only history wired",
			ipHistory: true,
			want:      ipHistoryTools,
			absent:    ipRotationTools,
		},
		{
			name:     "only rotation wired",
			rotation: true,
			want:     ipRotationTools,
			absent:   ipHistoryTools,
		},
		{
			name:   "neither wired",
			absent: append(append([]string{}, ipHistoryTools...), ipRotationTools...),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			var historyMgr *iphistory.Manager
			if tc.ipHistory {
				st := newIPTestStore()
				historyMgr = iphistory.NewManager(st, &ipResolver{}, iphistory.Config{})
				historyMgr.SetReplicaID("replica-merge-test")
			}
			var rotationExec *executor.Service
			if tc.rotation {
				rotationExec = executorStub()
			}

			srv := NewServer(nil, nil, nil, historyMgr, rotationExec)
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

			for _, name := range tc.want {
				if !registered[name] {
					t.Errorf("%s is missing although its engine is wired", name)
				}
			}
			for _, name := range tc.absent {
				if registered[name] {
					t.Errorf("%s is registered although its engine is absent", name)
				}
			}
		})
	}
}
