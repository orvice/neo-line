package grafanawebhook

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"time"
)

// 确定性标识前缀。它们同时是 MongoDB 主键前缀与对外可见的 ID 形状，
// 一旦发布即视为契约，不得更改。
const (
	episodeIDPrefix = "gaep_"
	eventIDPrefix   = "gaev_"
	dedupKeyPrefix  = "gadk_"
	// idHashLength 是标识中保留的 SHA-256 十六进制字符数（96 bit）。
	idHashLength = 24
)

// digest 返回以 sep 连接的字段的 SHA-256 十六进制摘要，截断到 idHashLength。
func digest(fields ...string) string {
	h := sha256.New()
	for i, f := range fields {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))[:idHashLength]
}

// Fingerprint 返回该告警的稳定指纹。
//
// 优先使用 Grafana 提供的 fingerprint；缺失时按排序后的 labels 与
// rule_uid 计算确定性兜底指纹，保证同一规则同一标签组合在不同投递、
// 不同进程重启后都得到相同值。第二个返回值表示是否使用了兜底指纹。
//
// 若既无 fingerprint 又无任何可用于识别身份的标签，返回空字符串，由调用方
// 按 missing_identity 拒绝该条告警。
func Fingerprint(alert RawAlert) (string, bool) {
	if fp := strings.TrimSpace(alert.Fingerprint); fp != "" {
		return fp, false
	}
	keys := make([]string, 0, len(alert.Labels))
	for k := range alert.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	ruleUID := strings.TrimSpace(labelValue(alert.Labels, "rule_uid"))
	if ruleUID == "" {
		ruleUID = strings.TrimSpace(labelValue(alert.Annotations, "rule_uid"))
	}
	if len(keys) == 0 && ruleUID == "" {
		return "", false
	}

	parts := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		parts = append(parts, normalizeToken(k)+"="+alert.Labels[k])
	}
	if ruleUID != "" {
		parts = append(parts, "rule_uid="+ruleUID)
	}
	return "syn_" + digest(parts...), true
}

// EpisodeID 由 (sourceID, fingerprint, startsAt) 确定性生成。
//
// 同一告警周期的重复 firing 与最终 resolved 共享同一 episode_id，
// 因为 resolved 载荷的 startsAt 与 firing 完全相同。这是下游按生命周期
// 去重的唯一依据。
func EpisodeID(sourceID, fingerprint string, startsAt time.Time) string {
	return episodeIDPrefix + digest(
		strings.TrimSpace(sourceID),
		fingerprint,
		formatTime(startsAt),
	)
}

// DedupKey 由 (episodeID, state) 确定性生成，是语义级幂等的稳定键。
//
// 同一周期同一状态的任意次重复投递都会得到同一个 dedup_key，因此
// Stage 2 可以直接以它为唯一索引判定“这是重复投递”。它刻意不包含
// ends_at：同一 resolved 状态重复到达必须命中同一个键。
func DedupKey(episodeID string, state LifecycleState) string {
	return dedupKeyPrefix + digest(episodeID, string(state))
}

// EventID 由 (episodeID, state) 确定性生成；resolved 额外关联 endsAt，
// 使不同的结束时刻成为不同的事件记录，便于审计还原结束时间的变化。
//
// 注意：由于 resolved 关联 ends_at，同一周期若以不同 endsAt 重复投递
// resolved，会得到不同的 event_id。Stage 2 必须额外按 (episode_id, state)
// 判定重复（见 DedupKey），把“已是 resolved 又收到 resolved”一律记为
// deduplicated，从而保证不重复通知。
func EventID(episodeID string, state LifecycleState, endsAt *time.Time) string {
	fields := []string{episodeID, string(state)}
	if state == StateResolved && endsAt != nil && !endsAt.IsZero() {
		fields = append(fields, formatTime(*endsAt))
	}
	return eventIDPrefix + digest(fields...)
}

// formatTime 把时间归一化为 UTC 的 RFC3339Nano 字符串；零值返回空串。
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// normalizeTime 把任意时区的时间归一化为 UTC；零值保持零值。
func normalizeTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC()
}

// timePtrOrNil 把零值时间转为 nil，用于 EndsAt 的“未结束”语义。
func timePtrOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	normalized := t.UTC()
	return &normalized
}
