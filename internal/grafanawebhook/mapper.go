package grafanawebhook

import (
	"context"
	"errors"
	"sort"
	"strings"
)

// labelServerID 是直连白名单标签：它的值必须是 servers 中真实存在的 id。
const labelServerID = "server_id"

// Mapper 把告警标签解析为可信 server_id。
//
// 解析只允许两条白名单路径，且两条路径都必须实查 servers：
//
//  1. labels.server_id 直连 —— 值必须形如 servers.id 且确实存在。
//  2. grafana_server_mappings 显式别名表 —— 例如 labels.node=tw1 映射到某
//     台 Server，映射目标同样必须存在于 servers。
//
// 明确禁止的行为：按 Server.Name / Server.Host 模糊匹配、按标签值猜测、
// 自动创建 Server。任何不确定都返回空 server_id 与明确的 mapping_status，
// 让事件只能用于追溯，不能作为自动化输入。
type Mapper struct {
	servers  ServerLookup
	mappings ServerMappingLookup
	// aliasKeys 是允许查别名表的标签键，按顺序尝试，先命中者优先。
	// 顺序固定以保证同一载荷的解析结果可复现。
	aliasKeys []string
}

// 默认参与别名映射的标签键。node 对应线上如 tw1 的节点别名；
// monitor_id 允许把外部 exporter 的监控项直接绑定到已有 Monitor 所属 Server
// 的映射行上（仍需显式登记）。
var defaultAliasKeys = []string{"node", "instance", "monitor_id"}

// MapperOption 配置 Mapper。
type MapperOption func(*Mapper)

// WithAliasKeys 覆盖参与别名映射的标签键顺序（会替换默认顺序）。
func WithAliasKeys(keys ...string) MapperOption {
	return func(m *Mapper) {
		cleaned := make([]string, 0, len(keys))
		for _, k := range keys {
			if key := normalizeToken(k); key != "" {
				cleaned = append(cleaned, key)
			}
		}
		m.aliasKeys = cleaned
	}
}

// NewMapper 构造映射解析器。servers 与 mappings 都必须非 nil，否则所有
// 解析都会返回 mapping_status=unmapped，从而在结构上阻止自动化输入。
func NewMapper(servers ServerLookup, mappings ServerMappingLookup, opts ...MapperOption) *Mapper {
	m := &Mapper{
		servers:   servers,
		mappings:  mappings,
		aliasKeys: append([]string(nil), defaultAliasKeys...),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// Resolution 是一次映射解析的完整结论。ServerID 为空时 Status 必定不是
// MappingResolved；Reason 是脱敏原因码，只描述“为什么没解析成功”。
type Resolution struct {
	ServerID      string
	MappingStatus MappingStatus
	MappingSource string
	LabelKey      string
	LabelValue    string
	// Reason 是稳定的机器可读原因码，供审计与指标使用。
	Reason string
}

// 稳定的映射失败原因码。
const (
	ReasonNoCandidate      = "no_whitelist_label"
	ReasonMappingNotFound  = "mapping_not_found"
	ReasonMappingLookupErr = "mapping_lookup_error"
	ReasonServerNotFound   = "server_not_found"
	ReasonServerLookupErr  = "server_lookup_error"
	ReasonConflict         = "conflicting_candidates"
)

// Resolve 依据标签解析可信 server_id。
//
// 解析流程：
//  1. 收集全部候选（直连 + 别名表命中的每一项）。
//  2. 若候选指向多于一个不同 server_id → ambiguous（无法安全裁决）。
//  3. 若没有任何候选 → unmapped。
//  4. 对唯一候选实查 servers；不存在 → missing_server。
//  5. 存在 → resolved。
//
// 返回值永远不返回 error：映射失败是业务结论而不是调用失败，调用方据
// Resolution 落库即可。真实的查询错误会被折叠为对应的原因码，同时保持
// fail-closed（不解析为 resolved）。
func (m *Mapper) Resolve(ctx context.Context, labels map[string]string) Resolution {
	if m == nil {
		return Resolution{MappingStatus: MappingUnmapped, Reason: ReasonNoCandidate}
	}
	type candidate struct {
		serverID string
		source   string
		labelKey string
		labelVal string
	}
	var candidates []candidate
	var failures []Resolution

	// 路径 1：labels.server_id 直连。
	if raw := strings.TrimSpace(labelValue(labels, labelServerID)); raw != "" {
		candidates = append(candidates, candidate{
			serverID: raw,
			source:   MappingSourceLabelServerID,
			labelKey: labelServerID,
			labelVal: raw,
		})
	}

	// 路径 2：显式别名表。别名键按固定顺序尝试；只要命中就参与候选，
	// 从而让“两个别名指向不同 Server”暴露为冲突而不是静默取第一个。
	for _, key := range m.aliasKeys {
		if key == labelServerID {
			continue
		}
		value := strings.TrimSpace(labelValue(labels, key))
		if value == "" {
			continue
		}
		if m.mappings == nil {
			continue
		}
		serverID, found, err := m.mappings.LookupServerMapping(ctx, key, value)
		if err != nil {
			failures = append(failures, Resolution{
				MappingStatus: MappingUnmapped,
				MappingSource: MappingSourceTable,
				LabelKey:      key,
				LabelValue:    value,
				Reason:        ReasonMappingLookupErr,
			})
			continue
		}
		if !found || strings.TrimSpace(serverID) == "" {
			continue
		}
		candidates = append(candidates, candidate{
			serverID: strings.TrimSpace(serverID),
			source:   MappingSourceTable,
			labelKey: key,
			labelVal: value,
		})
	}

	if len(candidates) == 0 {
		if len(failures) > 0 {
			// 查询本身失败时优先报告查询错误，便于运维定位配置/存储问题。
			return failures[0]
		}
		return Resolution{MappingStatus: MappingUnmapped, Reason: ReasonNoCandidate}
	}

	// 去重并检测冲突：不同 server_id 即冲突，同 id 多来源不算冲突。
	distinct := make(map[string]candidate, len(candidates))
	for _, c := range candidates {
		if existing, ok := distinct[c.serverID]; ok {
			// 直连标签优先作为记录来源，因为它更贴近 Grafana 原始语义。
			if existing.source == MappingSourceTable && c.source == MappingSourceLabelServerID {
				distinct[c.serverID] = c
			}
			continue
		}
		distinct[c.serverID] = c
	}
	if len(distinct) > 1 {
		keys := make([]string, 0, len(distinct))
		for id := range distinct {
			keys = append(keys, id)
		}
		sort.Strings(keys)
		first := distinct[keys[0]]
		return Resolution{
			MappingStatus: MappingAmbiguous,
			MappingSource: first.source,
			LabelKey:      first.labelKey,
			LabelValue:    first.labelVal,
			Reason:        ReasonConflict,
		}
	}

	var chosen candidate
	for _, c := range distinct {
		chosen = c
	}

	// 两条路径都必须实查 servers，绝不相信标签或映射表自称的 id。
	if m.servers == nil {
		return Resolution{
			MappingStatus: MappingMissingServer,
			MappingSource: chosen.source,
			LabelKey:      chosen.labelKey,
			LabelValue:    chosen.labelVal,
			Reason:        ReasonServerLookupErr,
		}
	}
	exists, err := m.servers.ServerExists(ctx, chosen.serverID)
	if err != nil {
		return Resolution{
			MappingStatus: MappingMissingServer,
			MappingSource: chosen.source,
			LabelKey:      chosen.labelKey,
			LabelValue:    chosen.labelVal,
			Reason:        ReasonServerLookupErr,
		}
	}
	if !exists {
		return Resolution{
			MappingStatus: MappingMissingServer,
			MappingSource: chosen.source,
			LabelKey:      chosen.labelKey,
			LabelValue:    chosen.labelVal,
			Reason:        ReasonServerNotFound,
		}
	}
	return Resolution{
		ServerID:      chosen.serverID,
		MappingStatus: MappingResolved,
		MappingSource: chosen.source,
		LabelKey:      chosen.labelKey,
		LabelValue:    chosen.labelVal,
	}
}

// labelValue 按大小写不敏感查找标签值。Grafana 标签名通常是小写，但外部
// exporter 可能发送 Server_ID 之类的变体；映射是安全边界，宁可多匹配一种
// 大小写，也不允许因为大小写差异而静默降级为 unmapped。
func labelValue(labels map[string]string, key string) string {
	if v, ok := labels[key]; ok {
		return v
	}
	for k, v := range labels {
		if normalizeToken(k) == key {
			return v
		}
	}
	return ""
}

// ErrServerNotFound 供 ServerLookup 实现方表达“不存在”之外的语义歧义，
// 本包不会把它当作解析成功。
var ErrServerNotFound = errors.New("server not found")
