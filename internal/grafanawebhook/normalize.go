package grafanawebhook

import (
	"context"
	"errors"
	"time"
)

// Clock 提供当前时间，测试可注入固定时钟。
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// Normalizer 把一个 Grafana 分组载荷归一化为一批脱敏事件。
//
// 它按条处理：单条告警缺少 startsAt 或无法确定身份时只拒绝该条，不影响
// 同组其他合法告警——Grafana 会把多个规则打进同一分组，整批拒绝会让
// 合法告警丢失。被拒绝的条目以稳定原因码返回，供调用方记录指标。
type Normalizer struct {
	sourceID   string
	classifier *Classifier
	mapper     *Mapper
	sanitizer  *Sanitizer
	clock      Clock
}

// NormalizerOption 配置 Normalizer。
type NormalizerOption func(*Normalizer)

// WithClock 注入时钟，主要用于确定性测试。
func WithClock(clock Clock) NormalizerOption {
	return func(n *Normalizer) {
		if clock != nil {
			n.clock = clock
		}
	}
}

// WithClassifier 覆盖默认分类器（仍建议保留默认白名单）。
func WithClassifier(c *Classifier) NormalizerOption {
	return func(n *Normalizer) {
		if c != nil {
			n.classifier = c
		}
	}
}

// WithSanitizer 覆盖默认脱敏器。
func WithSanitizer(s *Sanitizer) NormalizerOption {
	return func(n *Normalizer) {
		if s != nil {
			n.sanitizer = s
		}
	}
}

// WithMapper 覆盖默认映射解析器。传 nil 表示所有事件都是 unmapped，
// 这在只需要解析与分类、不做映射的场景下是合法配置。
func WithMapper(m *Mapper) NormalizerOption {
	return func(n *Normalizer) {
		n.mapper = m
	}
}

// NewNormalizer 构造归一化器。sourceID 是接收端的稳定来源标识，参与
// episode_id 计算；不同 Grafana 实例必须使用不同 sourceID，避免指纹碰撞。
func NewNormalizer(sourceID string, opts ...NormalizerOption) *Normalizer {
	n := &Normalizer{
		sourceID:   sourceID,
		classifier: NewClassifier(),
		sanitizer:  NewSanitizer(),
		clock:      realClock{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(n)
		}
	}
	return n
}

// NormalizeResult 是一次归一化的结果。Events 只包含被接受的告警；
// Rejected 逐条说明被拒绝的告警及原因码。
type NormalizeResult struct {
	Events          []NormalizedAlertEvent
	Rejected        []ParseError
	GroupKey        string
	Receiver        string
	TruncatedAlerts int
}

// Normalize 归一化整个分组载荷。payloadSHA256 由调用方用 PayloadDigest 计算，
// 这里不做二次摘要以避免把原始字节留在内存里更久。
//
// 返回的 error 只表示整体不可用（例如分组内没有任何可接受的告警时返回
// ErrNoAcceptableAlerts），单条拒绝走 Rejected。
func (n *Normalizer) Normalize(ctx context.Context, payload Payload, payloadSHA256 string) (NormalizeResult, error) {
	if n == nil {
		return NormalizeResult{}, errors.New("grafanawebhook: nil normalizer")
	}
	// 零值 Normalizer 也必须可用：clock 为 nil 时用真实时钟，且不写回
	// 结构体（本类型被设计为可并发复用，任何字段写入都会引入数据竞争）。
	clock := n.clock
	if clock == nil {
		clock = realClock{}
	}
	classifier := n.classifier
	if classifier == nil {
		classifier = NewClassifier()
	}
	sanitizer := n.sanitizer
	if sanitizer == nil {
		sanitizer = NewSanitizer()
	}
	receivedAt := normalizeTime(clock.Now())
	result := NormalizeResult{
		GroupKey:        payload.GroupKey,
		Receiver:        payload.Receiver,
		TruncatedAlerts: payload.TruncatedAlerts,
	}
	for i := range payload.Alerts {
		event, err := n.normalizeAlert(ctx, classifier, sanitizer, i, payload, payload.Alerts[i], payloadSHA256, receivedAt)
		if err != nil {
			result.Rejected = append(result.Rejected, ParseError{Index: i, Reason: reasonOf(err)})
			continue
		}
		result.Events = append(result.Events, event)
	}
	if len(result.Events) == 0 {
		return result, ErrNoAcceptableAlerts
	}
	return result, nil
}

// ErrNoAcceptableAlerts 表示分组内没有任何一条告警可被接受。
var ErrNoAcceptableAlerts = errors.New("grafana webhook payload has no acceptable alerts")

// normalizeAlert 处理单条告警。返回的 error 必须是带原因码的 ParseError。
func (n *Normalizer) normalizeAlert(ctx context.Context, classifier *Classifier, sanitizer *Sanitizer, index int, payload Payload, alert RawAlert, payloadSHA256 string, receivedAt time.Time) (NormalizedAlertEvent, error) {
	startsAt := normalizeTime(alert.StartsAt.Time)
	if startsAt.IsZero() {
		return NormalizedAlertEvent{}, ParseError{Index: index, Reason: ReasonMissingStartsAt}
	}

	fingerprint, synthetic := Fingerprint(alert)
	if fingerprint == "" {
		return NormalizedAlertEvent{}, ParseError{Index: index, Reason: ReasonMissingIdentity}
	}

	signalKind, state, signalReason, err := classifier.Classify(withGroupStatus(payload, alert))
	if err != nil {
		return NormalizedAlertEvent{}, ParseError{Index: index, Reason: ReasonInvalidStatus}
	}

	episodeID := EpisodeID(n.sourceID, fingerprint, startsAt)
	endsAt := timePtrOrNil(normalizeTime(alert.EndsAt.Time))
	eventID := EventID(episodeID, state, endsAt)

	labels := sanitizer.Labels(alert.Labels)
	resolution := n.resolveMapping(ctx, alert.Labels)

	alertName := labels["alertname"]
	ruleName := firstNonEmpty(labels["rule_name"], alertName)

	event := NormalizedAlertEvent{
		EventID:              eventID,
		DedupKey:             DedupKey(episodeID, state),
		EpisodeID:            episodeID,
		SourceID:             n.sourceID,
		Fingerprint:          fingerprint,
		FingerprintSynthetic: synthetic,
		GroupKey:             payload.GroupKey,
		Receiver:             payload.Receiver,
		RuleUID:              labels["rule_uid"],
		AlertName:            alertName,
		RuleName:             ruleName,
		Severity:             labels["severity"],
		SignalKind:           signalKind,
		State:                state,
		SignalReason:         signalReason,
		StartsAt:             startsAt,
		EndsAt:               endsAt,
		ReceivedAt:           receivedAt,
		LastSeenAt:           receivedAt,
		DeliveryCount:        1,
		MappingStatus:        resolution.MappingStatus,
		MappingSource:        resolution.MappingSource,
		MappingLabelKey:      resolution.LabelKey,
		MappingLabelValue:    sanitizer.SafeLabelValue(resolution.LabelValue),
		MatchedLabels:        labels,
		Summary:              sanitizer.Summary(alert.Annotations, payload.Message),
		Values:               sanitizer.Values(alert.Values),
		PayloadSHA256:        payloadSHA256,
	}
	if resolution.MappingStatus == MappingResolved {
		event.ServerID = resolution.ServerID
		// monitor_id 只有在 server_id 可信解析后才被采纳，避免未映射的
		// 外部标签被误当作自动化输入。
		event.MonitorID = labels["monitor_id"]
	}
	return event, nil
}

// withGroupStatus 在单条告警省略 status 时回退到分组级 status。Grafana 的
// 部分代理实现会省略该字段；回退可避免整条告警因缺少字段而被拒。
func withGroupStatus(payload Payload, alert RawAlert) RawAlert {
	if normalizeToken(alert.Status) == "" && normalizeToken(payload.Status) != "" {
		alert.Status = payload.Status
	}
	return alert
}

// resolveMapping 在没有 mapper 时一律返回 unmapped，保证 fail-closed。
func (n *Normalizer) resolveMapping(ctx context.Context, labels map[string]string) Resolution {
	if n.mapper == nil {
		return Resolution{MappingStatus: MappingUnmapped, Reason: ReasonNoCandidate}
	}
	return n.mapper.Resolve(ctx, labels)
}

// reasonOf 从错误中提取稳定原因码。
func reasonOf(err error) string {
	var parseErr ParseError
	if errors.As(err, &parseErr) && parseErr.Reason != "" {
		return parseErr.Reason
	}
	return ReasonInvalidStatus
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
