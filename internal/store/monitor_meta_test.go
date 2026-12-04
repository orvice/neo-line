package store

import "testing"

func TestBuildMonitorMeta(t *testing.T) {
	servers := map[string]Server{
		"s1": {ID: "s1", Name: "web", Environment: "prod", Region: "ap-east"},
		"s2": {ID: "s2", Name: "legacy"}, // older config without optional fields
	}
	monitors := []Monitor{
		{ID: "m1", ServerID: "s1", Name: "https", Kind: "https"},
		{ID: "m2", ServerID: "s2", Name: "old"}, // no kind either
		{ID: "m3", ServerID: "gone", Name: "orphan"},
	}
	got := buildMonitorMeta(servers, monitors)
	want := []MonitorMeta{
		{ServerID: "s1", ServerName: "web", ServerEnvironment: "prod", ServerRegion: "ap-east", MonitorID: "m1", MonitorName: "https", Kind: "https"},
		{ServerID: "s2", ServerName: "legacy", MonitorID: "m2", MonitorName: "old"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
