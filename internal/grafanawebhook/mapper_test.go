package grafanawebhook

import (
	"context"
	"errors"
	"testing"
)

func TestMapperResolvesLabelServerIDAfterLookup(t *testing.T) {
	mapper := NewMapper(newFakeServers(serverTW1), newFakeMappings(nil))
	resolution := mapper.Resolve(context.Background(), map[string]string{
		"server_id": serverTW1,
		"node":      "tw1",
	})
	if resolution.MappingStatus != MappingResolved {
		t.Fatalf("mapping_status = %q, want resolved", resolution.MappingStatus)
	}
	if resolution.ServerID != serverTW1 {
		t.Fatalf("server_id = %q, want %q", resolution.ServerID, serverTW1)
	}
	if resolution.MappingSource != MappingSourceLabelServerID {
		t.Fatalf("mapping_source = %q, want %q", resolution.MappingSource, MappingSourceLabelServerID)
	}
	if resolution.LabelKey != "server_id" {
		t.Fatalf("mapping_label_key = %q, want server_id", resolution.LabelKey)
	}
}

func TestMapperResolvesNodeAliasThroughTable(t *testing.T) {
	mappings := newFakeMappings(map[string]string{"node=tw1": serverTW1})
	mapper := NewMapper(newFakeServers(serverTW1), mappings)
	resolution := mapper.Resolve(context.Background(), map[string]string{"node": "tw1"})
	if resolution.MappingStatus != MappingResolved {
		t.Fatalf("mapping_status = %q, want resolved", resolution.MappingStatus)
	}
	if resolution.ServerID != serverTW1 {
		t.Fatalf("server_id = %q, want %q", resolution.ServerID, serverTW1)
	}
	if resolution.MappingSource != MappingSourceTable {
		t.Fatalf("mapping_source = %q, want %q", resolution.MappingSource, MappingSourceTable)
	}
	if resolution.LabelKey != "node" || resolution.LabelValue != "tw1" {
		t.Fatalf("matched label = %q=%q, want node=tw1", resolution.LabelKey, resolution.LabelValue)
	}
}

func TestMapperRejectsServerIDThatDoesNotExist(t *testing.T) {
	mapper := NewMapper(newFakeServers(serverTW1), newFakeMappings(nil))
	resolution := mapper.Resolve(context.Background(), map[string]string{"server_id": "srv_ghost"})
	if resolution.MappingStatus != MappingMissingServer {
		t.Fatalf("mapping_status = %q, want missing_server", resolution.MappingStatus)
	}
	if resolution.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", resolution.ServerID)
	}
	if resolution.Reason != ReasonServerNotFound {
		t.Fatalf("reason = %q, want %q", resolution.Reason, ReasonServerNotFound)
	}
}

func TestMapperRejectsAliasTargetThatDoesNotExist(t *testing.T) {
	mappings := newFakeMappings(map[string]string{"node=tw9": "srv_deleted"})
	mapper := NewMapper(newFakeServers(serverTW1), mappings)
	resolution := mapper.Resolve(context.Background(), map[string]string{"node": "tw9"})
	if resolution.MappingStatus != MappingMissingServer {
		t.Fatalf("mapping_status = %q, want missing_server", resolution.MappingStatus)
	}
	if resolution.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", resolution.ServerID)
	}
}

func TestMapperReturnsUnmappedWithoutWhitelistLabels(t *testing.T) {
	mapper := NewMapper(newFakeServers(serverTW1), newFakeMappings(nil))
	resolution := mapper.Resolve(context.Background(), map[string]string{"alertname": "X", "host": "edge-tw1"})
	if resolution.MappingStatus != MappingUnmapped {
		t.Fatalf("mapping_status = %q, want unmapped", resolution.MappingStatus)
	}
	if resolution.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", resolution.ServerID)
	}
	if resolution.Reason != ReasonNoCandidate {
		t.Fatalf("reason = %q, want %q", resolution.Reason, ReasonNoCandidate)
	}
}

func TestMapperReturnsUnmappedForUnknownAlias(t *testing.T) {
	mappings := newFakeMappings(map[string]string{"node=tw1": serverTW1})
	mapper := NewMapper(newFakeServers(serverTW1), mappings)
	resolution := mapper.Resolve(context.Background(), map[string]string{"node": "tw-unknown"})
	if resolution.MappingStatus != MappingUnmapped {
		t.Fatalf("mapping_status = %q, want unmapped", resolution.MappingStatus)
	}
	if resolution.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", resolution.ServerID)
	}
}

func TestMapperDetectsConflictingCandidates(t *testing.T) {
	mappings := newFakeMappings(map[string]string{"node=tw2": serverTW2})
	mapper := NewMapper(newFakeServers(serverTW1, serverTW2), mappings)
	// labels.server_id 指向 tw1，而 labels.node=tw2 的别名指向 tw2。
	resolution := mapper.Resolve(context.Background(), map[string]string{
		"server_id": serverTW1,
		"node":      "tw2",
	})
	if resolution.MappingStatus != MappingAmbiguous {
		t.Fatalf("mapping_status = %q, want ambiguous", resolution.MappingStatus)
	}
	if resolution.ServerID != "" {
		t.Fatalf("server_id = %q, want empty on conflict", resolution.ServerID)
	}
	if resolution.Reason != ReasonConflict {
		t.Fatalf("reason = %q, want %q", resolution.Reason, ReasonConflict)
	}
}

func TestMapperAcceptsAgreeingCandidates(t *testing.T) {
	mappings := newFakeMappings(map[string]string{"node=tw1": serverTW1})
	mapper := NewMapper(newFakeServers(serverTW1), mappings)
	resolution := mapper.Resolve(context.Background(), map[string]string{
		"server_id": serverTW1,
		"node":      "tw1",
	})
	if resolution.MappingStatus != MappingResolved {
		t.Fatalf("mapping_status = %q, want resolved", resolution.MappingStatus)
	}
	// 直连标签优先作为记录来源。
	if resolution.MappingSource != MappingSourceLabelServerID {
		t.Fatalf("mapping_source = %q, want %q", resolution.MappingSource, MappingSourceLabelServerID)
	}
}

func TestMapperNeverMatchesByNameOrHost(t *testing.T) {
	// 只有标签里出现 name/host 且恰好等于某台 Server 的展示名或主机名时，
	// 也绝不允许解析成功。这里用 labels.server_id 之外的全部字段做穷举。
	mapper := NewMapper(newFakeServers(serverTW1), newFakeMappings(map[string]string{"node=tw1": serverTW1}))
	for _, labels := range []map[string]string{
		{"name": "edge-tw1"},
		{"host": "edge-tw1.example.com"},
		{"instance": "edge-tw1.example.com:443"},
		{"server": serverTW1},
		{"server_id": ""},
		{"node": ""},
	} {
		resolution := mapper.Resolve(context.Background(), labels)
		if resolution.MappingStatus == MappingResolved {
			t.Fatalf("labels %v must not resolve, got server_id %q", labels, resolution.ServerID)
		}
	}
}

func TestMapperFailsClosedWithoutDependencies(t *testing.T) {
	cases := []struct {
		name     string
		mapper   *Mapper
		labels   map[string]string
		wantStat MappingStatus
	}{
		{
			name:     "nil mapper",
			mapper:   nil,
			labels:   map[string]string{"server_id": serverTW1},
			wantStat: MappingUnmapped,
		},
		{
			name:     "nil server lookup",
			mapper:   NewMapper(nil, newFakeMappings(nil)),
			labels:   map[string]string{"server_id": serverTW1},
			wantStat: MappingMissingServer,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolution := tc.mapper.Resolve(context.Background(), tc.labels)
			if resolution.MappingStatus != tc.wantStat {
				t.Fatalf("mapping_status = %q, want %q", resolution.MappingStatus, tc.wantStat)
			}
			if resolution.ServerID != "" {
				t.Fatalf("server_id = %q, want empty", resolution.ServerID)
			}
		})
	}
}

func TestMapperFailsClosedOnLookupErrors(t *testing.T) {
	servers := newFakeServers(serverTW1)
	servers.err = errors.New("mongo unavailable")
	mapper := NewMapper(servers, newFakeMappings(nil))
	resolution := mapper.Resolve(context.Background(), map[string]string{"server_id": serverTW1})
	if resolution.MappingStatus == MappingResolved {
		t.Fatal("lookup error must never resolve")
	}
	if resolution.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", resolution.ServerID)
	}
	if resolution.Reason != ReasonServerLookupErr {
		t.Fatalf("reason = %q, want %q", resolution.Reason, ReasonServerLookupErr)
	}

	mappings := newFakeMappings(map[string]string{"node=tw1": serverTW1})
	mappings.err = errors.New("mongo unavailable")
	mapper = NewMapper(newFakeServers(serverTW1), mappings)
	resolution = mapper.Resolve(context.Background(), map[string]string{"node": "tw1"})
	if resolution.MappingStatus == MappingResolved {
		t.Fatal("mapping lookup error must never resolve")
	}
	if resolution.Reason != ReasonMappingLookupErr {
		t.Fatalf("reason = %q, want %q", resolution.Reason, ReasonMappingLookupErr)
	}
}

func TestMapperAliasKeyOrderIsDeterministic(t *testing.T) {
	mappings := newFakeMappings(map[string]string{
		"node=tw1":     serverTW1,
		"instance=abc": serverTW2,
	})
	mapper := NewMapper(newFakeServers(serverTW1, serverTW2), mappings, WithAliasKeys("node", "instance"))
	labels := map[string]string{"node": "tw1", "instance": "abc"}
	// 两个别名指向不同 Server，必须判为冲突而不是随机取一个。
	resolution := mapper.Resolve(context.Background(), labels)
	if resolution.MappingStatus != MappingAmbiguous {
		t.Fatalf("mapping_status = %q, want ambiguous", resolution.MappingStatus)
	}
}

func TestMapperHonorsCustomAliasKeys(t *testing.T) {
	mappings := newFakeMappings(map[string]string{"site=tw1": serverTW1})
	mapper := NewMapper(newFakeServers(serverTW1), mappings, WithAliasKeys("site"))
	if resolution := mapper.Resolve(context.Background(), map[string]string{"site": "tw1"}); resolution.MappingStatus != MappingResolved {
		t.Fatalf("mapping_status = %q, want resolved", resolution.MappingStatus)
	}
	// 默认别名键已被替换，node 不再参与映射。
	if resolution := mapper.Resolve(context.Background(), map[string]string{"node": "tw1"}); resolution.MappingStatus == MappingResolved {
		t.Fatal("node must not resolve after alias keys are replaced")
	}
}

func TestNormalizeMarksUnmappedServerAsNotActionable(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "unknown_node.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.MappingStatus != MappingUnmapped {
		t.Fatalf("mapping_status = %q, want unmapped", event.MappingStatus)
	}
	if event.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", event.ServerID)
	}
	if event.IsActionableAlert() {
		t.Fatal("unmapped event must never be actionable")
	}
	if event.ShouldNotify() {
		t.Fatal("unmapped event must never notify")
	}
}

func TestNormalizeMarksDeletedServer(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "missing_server_deleted.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.MappingStatus != MappingMissingServer {
		t.Fatalf("mapping_status = %q, want missing_server", event.MappingStatus)
	}
	if event.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", event.ServerID)
	}
	if event.IsActionableAlert() {
		t.Fatal("missing server must never be actionable")
	}
}

func TestNormalizeMarksAmbiguousConflict(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "ambiguous_conflict.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.MappingStatus != MappingAmbiguous {
		t.Fatalf("mapping_status = %q, want ambiguous", event.MappingStatus)
	}
	if event.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", event.ServerID)
	}
	if event.MonitorID != "" {
		t.Fatalf("monitor_id = %q, want empty when mapping is ambiguous", event.MonitorID)
	}
	if event.IsActionableAlert() {
		t.Fatal("ambiguous event must never be actionable")
	}
}

func TestNormalizeResolvesNodeAliasFixture(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "firing_node_alias.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.MappingStatus != MappingResolved {
		t.Fatalf("mapping_status = %q, want resolved", event.MappingStatus)
	}
	if event.ServerID != serverTW1 {
		t.Fatalf("server_id = %q, want %q", event.ServerID, serverTW1)
	}
	if event.MappingSource != MappingSourceTable {
		t.Fatalf("mapping_source = %q, want %q", event.MappingSource, MappingSourceTable)
	}
	if !event.IsActionableAlert() {
		t.Fatal("node alias with resolved server must be actionable")
	}
}

func TestNormalizeWithoutMapperIsUnmapped(t *testing.T) {
	normalizer := NewNormalizer("grafana-main", WithClock(fixedClock{t: testNow}))
	payload, digest := loadFixture(t, "firing_server_id.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.MappingStatus != MappingUnmapped {
		t.Fatalf("mapping_status = %q, want unmapped", event.MappingStatus)
	}
	if event.ServerID != "" {
		t.Fatalf("server_id = %q, want empty", event.ServerID)
	}
	if event.MonitorID != "" {
		t.Fatalf("monitor_id = %q, want empty without trusted mapping", event.MonitorID)
	}
}
