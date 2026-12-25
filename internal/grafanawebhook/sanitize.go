package grafanawebhook

import (
	"bytes"
	"encoding/json"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxSummaryLength 是 summary 字段允许保留的最大字符数。超长摘要按
// rune 边界截断，绝不产生非法 UTF-8。
const MaxSummaryLength = 512

// MaxLabelValueLength 是单个标签值允许保留的最大字符数。
const MaxLabelValueLength = 256

// maxValuesCount 是单条告警允许保留的纯数值条目上限。
const maxValuesCount = 32

// defaultLabelAllowlist 是允许进入事件的标签键。它只覆盖定位与分类所需字段：
// 任何可能承载凭据、内部 URL 或自由文本的标签默认都被丢弃。
//
// 映射所需的 node / server_id 也在其中，因为它们本身就是可信映射的输入。
var defaultLabelAllowlist = []string{
	"alertname",
	"severity",
	"rule_uid",
	"rule_name",
	"grafana_state_reason",
	"server_id",
	"node",
	"instance",
	"job",
	"service",
	"env",
	"environment",
	"region",
	"cluster",
	"namespace",
	"team",
	"monitor_id",
}

// sensitiveSubstrings 出现在标签键或值中即视为敏感，直接丢弃。匹配前统一
// 转小写，因此列表项也必须是纯小写。
var sensitiveSubstrings = []string{
	"authorization",
	"bearer ",
	"cookie",
	"secret",
	"password",
	"passwd",
	"api_key",
	"apikey",
	"api-key",
	"token",
	"private_key",
	"privatekey",
	"credential",
	"signature",
	"hmac",
	"session",
}

// Sanitizer 产出脱敏后的标签、摘要与数值。它不做任何 I/O，可安全并发复用。
type Sanitizer struct {
	labelAllowlist map[string]struct{}
	// extraSensitive 是调用方追加的敏感子串白名单，只能追加不能移除默认项。
	extraSensitive []string
}

// SanitizerOption 配置 Sanitizer。
type SanitizerOption func(*Sanitizer)

// WithLabelAllowlist 追加允许保留的标签键（大小写不敏感）。
func WithLabelAllowlist(keys ...string) SanitizerOption {
	return func(s *Sanitizer) {
		for _, k := range keys {
			if key := normalizeToken(k); key != "" {
				s.labelAllowlist[key] = struct{}{}
			}
		}
	}
}

// WithSensitiveSubstrings 追加视为敏感的值子串（大小写不敏感）。
func WithSensitiveSubstrings(subs ...string) SanitizerOption {
	return func(s *Sanitizer) {
		for _, sub := range subs {
			if key := normalizeToken(sub); key != "" {
				s.extraSensitive = append(s.extraSensitive, key)
			}
		}
	}
}

// NewSanitizer 构造脱敏器。默认白名单与默认敏感词始终生效。
func NewSanitizer(opts ...SanitizerOption) *Sanitizer {
	s := &Sanitizer{labelAllowlist: make(map[string]struct{}, len(defaultLabelAllowlist))}
	for _, k := range defaultLabelAllowlist {
		s.labelAllowlist[k] = struct{}{}
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Labels 返回白名单过滤且已脱敏的标签副本。返回空 map 而不是 nil，
// 便于调用方直接写入文档。
func (s *Sanitizer) Labels(labels map[string]string) map[string]string {
	if s == nil {
		s = NewSanitizer()
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		key := normalizeToken(k)
		if _, ok := s.labelAllowlist[key]; !ok {
			continue
		}
		// 键本身命中敏感词直接丢弃；值侧的检查由 cleanValue 负责。
		if s.isSensitive(k) {
			continue
		}
		if cleaned := s.cleanValue(v, MaxLabelValueLength); cleaned != "" {
			out[key] = cleaned
		}
	}
	return out
}

// Summary 返回截断并脱敏后的摘要。
//
// 优先使用 annotations.summary，其次 description，最后 message。任何 URL
// 都会被剥离 query 与 userinfo；命中敏感词的内容整体丢弃而不是部分打码，
// 因为部分打码仍可能泄露凭据片段。
func (s *Sanitizer) Summary(annotations map[string]string, fallback string) string {
	if s == nil {
		s = NewSanitizer()
	}
	for _, key := range []string{"summary", "description", "message"} {
		if v, ok := annotations[key]; ok {
			if cleaned := s.cleanText(v, MaxSummaryLength); cleaned != "" {
				return cleaned
			}
		}
	}
	return s.cleanText(fallback, MaxSummaryLength)
}

// Values 只保留纯数值条目。Grafana 的 values 可能是数字、数字字符串、
// 数组或对象，非数值一律丢弃；同时限制条目数并按 refId 排序取前
// maxValuesCount 条，避免超大批量载荷放大存储且保证结果稳定。
func (s *Sanitizer) Values(raw map[string]json.RawMessage) map[string]float64 {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]float64, len(raw))
	for _, key := range sortedKeys(raw) {
		if len(out) >= maxValuesCount {
			break
		}
		if value, ok := parseNumeric(raw[key]); ok {
			out[key] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseNumeric 从任意 JSON 形状中提取单个有限数值。数组取第一个可解析的
// 元素（Grafana 常把多帧结果放成数组），对象内的数字字段按需展开。
func parseNumeric(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	switch trimmed[0] {
	case '{', '[':
		var nested []json.RawMessage
		if trimmed[0] == '[' {
			if err := json.Unmarshal(trimmed, &nested); err != nil {
				return 0, false
			}
		} else {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return 0, false
			}
			for _, key := range sortedKeys(obj) {
				nested = append(nested, obj[key])
			}
		}
		for _, item := range nested {
			if value, ok := parseNumeric(item); ok {
				return value, true
			}
		}
		return 0, false
	case '"':
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return 0, false
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(str), 64)
		if err != nil || !isFinite(value) {
			return 0, false
		}
		return value, true
	case 'n':
		// null
		return 0, false
	default:
		var value float64
		if err := json.Unmarshal(trimmed, &value); err != nil || !isFinite(value) {
			return 0, false
		}
		return value, true
	}
}

// SafeLabelValue 返回可安全落库的标签值：命中敏感词时返回空串，否则剥离
// URL 机密并截断到 MaxLabelValueLength。
//
// 它用于那些必须记录“原始标签值”的字段（例如映射命中的 label_value）。
// 这些字段不经过白名单过滤，因此必须单独脱敏，否则会把凭据写进事件。
func (s *Sanitizer) SafeLabelValue(value string) string {
	if s == nil {
		s = NewSanitizer()
	}
	return s.cleanValue(value, MaxLabelValueLength)
}

// cleanText 清理自由文本：剥离 URL 的 query/userinfo、压缩空白、截断长度。
func (s *Sanitizer) cleanText(value string, maxLen int) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if s.isSensitive(value) {
		return ""
	}
	value = stripURLSecrets(value)
	value = collapseWhitespace(value)
	return truncateRunes(value, maxLen)
}

// cleanValue 清理单个标签值：不允许空白折叠之外的加工，但同样剥离 URL 机密。
// 命中敏感词时返回空串——标签值同样可能是凭据载体（例如 instance 里的
// 带 token URL），因此这里必须与 cleanText 保持同等严格。
func (s *Sanitizer) cleanValue(value string, maxLen int) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if s.isSensitive(value) {
		return ""
	}
	value = stripURLSecrets(value)
	return truncateRunes(value, maxLen)
}

// isSensitive 报告字符串是否命中敏感词。命中即整条丢弃，避免泄露片段。
func (s *Sanitizer) isSensitive(value string) bool {
	lower := strings.ToLower(value)
	for _, sub := range sensitiveSubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	for _, sub := range s.extraSensitive {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

// truncateRunes 按 rune 边界截断，避免切断多字节字符。
func truncateRunes(value string, maxLen int) string {
	if maxLen <= 0 || utf8.RuneCountInString(value) <= maxLen {
		return value
	}
	runes := []rune(value)
	return string(runes[:maxLen])
}

// collapseWhitespace 把连续空白压缩为单个空格，抑制多行错误堆栈撑爆摘要。
func collapseWhitespace(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	space := false
	for _, r := range value {
		switch r {
		case ' ', '\t', '\n', '\r':
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// stripURLSecrets 去掉字符串中所有 URL 的 query 与 userinfo，只保留
// scheme://host/path。实现按空白边界切分 token 就地替换，因此不会像
// strings.Fields 那样顺带压缩无关空白（标签值必须保持原样）。
// 解析失败的片段原样保留（它至少不是可解析的凭据载体），但调用方的
// 敏感词检查仍在此之前执行。
func stripURLSecrets(value string) string {
	if !strings.Contains(value, "://") {
		return value
	}
	var b strings.Builder
	b.Grow(len(value))
	i := 0
	for i < len(value) {
		idx := strings.Index(value[i:], "://")
		if idx < 0 {
			b.WriteString(value[i:])
			break
		}
		schemeEnd := i + idx
		start := schemeEnd
		for start > i && !isSpaceByte(value[start-1]) {
			start--
		}
		b.WriteString(value[i:start])

		end := schemeEnd + 3
		for end < len(value) && !isSpaceByte(value[end]) {
			end++
		}
		token := value[start:end]
		trimmed := strings.TrimRight(token, ".,;)]}\"'")
		suffix := token[len(trimmed):]
		if parsed, err := url.Parse(trimmed); err == nil {
			parsed.User = nil
			parsed.RawQuery = ""
			parsed.Fragment = ""
			b.WriteString(parsed.String())
		} else {
			b.WriteString(trimmed)
		}
		b.WriteString(suffix)
		i = end
	}
	return b.String()
}

// isSpaceByte 报告该字节是否为空白，用于确定 URL token 的边界。
func isSpaceByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

// sortedKeys 返回排序后的键，供需要稳定输出的场景使用。
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// isFinite 报告浮点数是否可用于落库（排除 NaN 与 Inf）。
func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}
