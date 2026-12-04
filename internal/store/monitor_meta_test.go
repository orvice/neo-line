package store

import (
	"reflect"
	"testing"
)

func TestBuildMetricMetadata(t *testing.T) {
	servers := []Server{
		{ID: "s1", Name: "web", Environment: "prod", Region: "ap-east", Tags: []string{"edge", "edge", "", "cn"}},
		{ID: "s2", Name: "legacy"},                        // older config without optional fields or tags
		{ID: "s3", Name: "idle", Tags: []string{"spare"}}, // tags without monitors
	}
	monitors := []Monitor{
		{ID: "m1", ServerID: "s1", Name: "https", Kind: "https", GroupIDs: []string{"g1", "g2", "g1", "gone"}},
		{ID: "m2", ServerID: "s1", Name: "tcp", Kind: "tcp", GroupIDs: []string{"g2"}}, // same server, different group set
		{ID: "m3", ServerID: "s1", Name: "ping"},                                       // ungrouped
		{ID: "m4", ServerID: "s2", Name: "old"},                                        // no kind either
		{ID: "m5", ServerID: "missing", Name: "orphan", GroupIDs: []string{"g1"}},
	}
	groups := map[string]string{"g1": "core", "g2": "edge-group"}

	got := buildMetricMetadata(servers, monitors, groups)

	wantMonitors := []MonitorMeta{
		{ServerID: "s1", ServerName: "web", ServerEnvironment: "prod", ServerRegion: "ap-east", MonitorID: "m1", MonitorName: "https", Kind: "https"},
		{ServerID: "s1", ServerName: "web", ServerEnvironment: "prod", ServerRegion: "ap-east", MonitorID: "m2", MonitorName: "tcp", Kind: "tcp"},
		{ServerID: "s1", ServerName: "web", ServerEnvironment: "prod", ServerRegion: "ap-east", MonitorID: "m3", MonitorName: "ping"},
		{ServerID: "s2", ServerName: "legacy", MonitorID: "m4", MonitorName: "old"},
	}
	if !reflect.DeepEqual(got.Monitors, wantMonitors) {
		t.Errorf("monitors = %+v, want %+v", got.Monitors, wantMonitors)
	}
	wantTags := []ServerTagMeta{
		{ServerID: "s1", Tag: "edge"},
		{ServerID: "s1", Tag: "cn"},
		{ServerID: "s3", Tag: "spare"},
	}
	if !reflect.DeepEqual(got.ServerTags, wantTags) {
		t.Errorf("server tags = %+v, want %+v", got.ServerTags, wantTags)
	}
	wantMembers := []MonitorGroupMeta{
		{ServerID: "s1", MonitorID: "m1", GroupID: "g1", GroupName: "core"},
		{ServerID: "s1", MonitorID: "m1", GroupID: "g2", GroupName: "edge-group"},
		{ServerID: "s1", MonitorID: "m2", GroupID: "g2", GroupName: "edge-group"},
	}
	if !reflect.DeepEqual(got.GroupMembers, wantMembers) {
		t.Errorf("group members = %+v, want %+v", got.GroupMembers, wantMembers)
	}
}
