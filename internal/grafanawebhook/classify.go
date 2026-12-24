package grafanawebhook

import (
	"fmt"
	"strings"
)

// Grafana 内置的无数据与采集错误告警名。Grafana Unified Alerting 在数据源
// 无数据或求值失败时会生成这两类告警；它们代表“观测缺口”，与“指标正常”
// 完全不同，因此必须与 firing 严格隔离。
const (
	alertNameDatasourceNoData = "DatasourceNoData"
	alertNameDatasourceError  = "DatasourceError"

	// labelGrafanaStateReason 是 Grafana 附加的状态原因标签。
	labelGrafanaStateReason = "grafana_state_reason"

	// noValuePlaceholder 是 Grafana 在标签缺失时使用的占位值。
	noValuePlaceholder = "[no value]"
)

// 已知的 grafana_state_reason 取值。
const (
	stateReasonNoData = "nodata"
	stateReasonError  = "error"
)

// Classifier 把原始告警归一化为 (signal_kind, state) 组合。
//
// 默认识别 Grafana 标准的 DatasourceNoData / DatasourceError 告警名、
// grafana_state_reason 标签与 [no value] 占位符；调用方可以追加自定义
// 告警名白名单以适配线上自定义规则。分类结果只可能是冻结的四态之一，
// 且 firing 仅在原始状态为 firing 且信号为 metric_alert 时产生。
type Classifier struct {
	noDataAlertNames map[string]struct{}
	errorAlertNames  map[string]struct{}
}

// ClassifierOption 配置 Classifier 的扩展白名单。
type ClassifierOption func(*Classifier)

// WithNoDataAlertNames 追加被视为无数据的告警名（大小写不敏感）。
// 适用于线上用自定义规则表达“数据缺失”的场景。
func WithNoDataAlertNames(names ...string) ClassifierOption {
	return func(c *Classifier) {
		for _, name := range names {
			if key := normalizeToken(name); key != "" {
				c.noDataAlertNames[key] = struct{}{}
			}
		}
	}
}

// WithCollectionErrorAlertNames 追加被视为采集错误的告警名（大小写不敏感）。
func WithCollectionErrorAlertNames(names ...string) ClassifierOption {
	return func(c *Classifier) {
		for _, name := range names {
			if key := normalizeToken(name); key != "" {
				c.errorAlertNames[key] = struct{}{}
			}
		}
	}
}

// NewClassifier 构造分类器。默认白名单始终生效，选项只能追加不能移除，
// 避免误配置把 DatasourceNoData 变成可执行的低流量告警。
func NewClassifier(opts ...ClassifierOption) *Classifier {
	c := &Classifier{
		noDataAlertNames: map[string]struct{}{normalizeToken(alertNameDatasourceNoData): {}},
		errorAlertNames:  map[string]struct{}{normalizeToken(alertNameDatasourceError): {}},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Classify 返回该告警的信号类型与生命周期状态。
//
// 判定顺序刻意固定：先识别信号类型（无数据 / 采集错误优先于任何 firing
// 语义），再依据原始状态决定生命周期。这样即使 Grafana 把无数据告警的
// status 写成 "firing"，也不可能落入 state=firing。
func (c *Classifier) Classify(alert RawAlert) (SignalKind, LifecycleState, string, error) {
	if c == nil {
		c = NewClassifier()
	}
	signal, reason := c.detectSignal(alert)
	rawStatus := normalizeToken(alert.Status)

	switch rawStatus {
	case "resolved":
		// 结束态保留原始信号类型：无数据告警结束时是 (no_data, resolved)，
		// 而不是 (metric_alert, resolved)，避免下游把它当成服务恢复。
		return signal, StateResolved, reason, nil
	case "firing", "":
		switch signal {
		case SignalNoData:
			return SignalNoData, StateNoData, reason, nil
		case SignalCollectionError:
			return SignalCollectionError, StateCollectionError, reason, nil
		default:
			if rawStatus == "" {
				return "", "", "", fmt.Errorf("%w: alert status is empty", ErrInvalidPayload)
			}
			return SignalMetricAlert, StateFiring, reason, nil
		}
	case "no_data", "nodata":
		return SignalNoData, StateNoData, firstNonEmpty(reason, "status="+rawStatus), nil
	case "error":
		return SignalCollectionError, StateCollectionError, firstNonEmpty(reason, "status="+rawStatus), nil
	default:
		return "", "", "", fmt.Errorf("%w: unknown alert status %q", ErrInvalidPayload, alert.Status)
	}
}

// detectSignal 判断信号类型。返回的 reason 是脱敏后的分类依据，用于解释
// 判定结果，不包含任何原始载荷内容。
func (c *Classifier) detectSignal(alert RawAlert) (SignalKind, string) {
	name := normalizeToken(labelValue(alert.Labels, "alertname"))
	if _, ok := c.noDataAlertNames[name]; ok {
		return SignalNoData, "alertname=" + alertNameDatasourceNoData
	}
	if _, ok := c.errorAlertNames[name]; ok {
		return SignalCollectionError, "alertname=" + alertNameDatasourceError
	}

	switch normalizeToken(labelValue(alert.Labels, labelGrafanaStateReason)) {
	case stateReasonNoData:
		return SignalNoData, labelGrafanaStateReason + "=" + stateReasonNoData
	case stateReasonError:
		return SignalCollectionError, labelGrafanaStateReason + "=" + stateReasonError
	}

	if hasNoValuePlaceholder(alert.Labels) || hasNoValuePlaceholder(alert.Annotations) {
		return SignalNoData, "label value " + noValuePlaceholder
	}
	return SignalMetricAlert, ""
}

// hasNoValuePlaceholder 报告是否存在 Grafana 的 [no value] 占位值。
func hasNoValuePlaceholder(values map[string]string) bool {
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), noValuePlaceholder) {
			return true
		}
	}
	return false
}

// normalizeToken 归一化比较用的字符串：去空白并转小写。
func normalizeToken(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
