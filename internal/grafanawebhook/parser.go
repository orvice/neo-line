package grafanawebhook

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// maxPayloadAlerts 是单次投递允许处理的最大告警条数。Grafana 分组投递通常
// 只有个位数条目；设置上限是为了避免超大批量载荷拖垮接收路径。
const maxPayloadAlerts = 256

// ErrEmptyPayload 表示请求体为空。
var ErrEmptyPayload = errors.New("grafana webhook payload is empty")

// ErrTooManyAlerts 表示单次投递的告警条数超过 maxPayloadAlerts。
var ErrTooManyAlerts = errors.New("grafana webhook payload has too many alerts")

// ErrInvalidPayload 表示请求体不是合法的 Grafana 分组载荷。
var ErrInvalidPayload = errors.New("grafana webhook payload is not valid JSON")

// Payload 是 Grafana Unified Alerting Webhook 分组载荷中本包关心的字段。
// 未列出的字段（externalURL、dashboardURL、panelURL、silenceURL、
// generatorURL 等）一律丢弃：它们可能带有内部主机名或查询参数，不属于
// 冻结契约的一部分。
type Payload struct {
	Receiver          string            `json:"receiver"`
	Status            string            `json:"status"`
	Alerts            []RawAlert        `json:"alerts"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	OrgID             int64             `json:"orgId"`
	Title             string            `json:"title"`
	State             string            `json:"state"`
	Message           string            `json:"message"`
}

// RawAlert 是分组载荷中的单条告警。字段命名与 Grafana 保持一致，
// 但 Values 保留原始 JSON，交由 sanitize.go 只提取纯数值。
type RawAlert struct {
	Status      string                     `json:"status"`
	Labels      map[string]string          `json:"labels"`
	Annotations map[string]string          `json:"annotations"`
	StartsAt    flexTime                   `json:"startsAt"`
	EndsAt      flexTime                   `json:"endsAt"`
	Fingerprint string                     `json:"fingerprint"`
	Values      map[string]json.RawMessage `json:"values"`
	ValueString string                     `json:"valueString"`
}

// flexTime 宽容解析 Grafana 的时间字段。Grafana 用 "0001-01-01T00:00:00Z"
// 表示“未结束”，个别代理会发送空字符串或 null；这几种情况都归一化为零值，
// 由调用方判定语义，而不是让整批载荷解析失败。
type flexTime struct {
	time.Time
}

func (t *flexTime) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
		t.Time = time.Time{}
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("time field must be a JSON string: %w", err)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		t.Time = time.Time{}
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("time field is not RFC3339: %w", err)
	}
	t.Time = parsed.UTC()
	return nil
}

// MarshalJSON 保证回写时始终是 UTC RFC3339Nano 或零值。
func (t flexTime) MarshalJSON() ([]byte, error) {
	if t.Time.IsZero() {
		return []byte(`""`), nil
	}
	return json.Marshal(t.Time.UTC().Format(time.RFC3339Nano))
}

// ParsePayload 解析并做结构校验，不涉及任何映射或存储。
//
// 解析失败只返回错误，不会返回部分结果；单条告警的语义问题（缺少
// startsAt 等）留到 Normalize 阶段按条拒绝，以便同一分组内其他合法告警
// 仍然被接收。
func ParsePayload(body []byte) (Payload, error) {
	var p Payload
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return Payload{}, ErrEmptyPayload
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	// 拒绝未知字段以外的宽松行为：Grafana 会持续新增字段，因此不启用
	// DisallowUnknownFields；但仍拒绝多个顶层 JSON 值拼接。
	if err := dec.Decode(&p); err != nil {
		return Payload{}, fmt.Errorf("%w: %v", ErrInvalidPayload, err)
	}
	// 拒绝多个顶层 JSON 值拼接：解码完一个对象后必须直接 EOF。
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Payload{}, fmt.Errorf("%w: trailing data after JSON object", ErrInvalidPayload)
	}
	if len(p.Alerts) == 0 {
		return Payload{}, fmt.Errorf("%w: no alerts in payload", ErrInvalidPayload)
	}
	if len(p.Alerts) > maxPayloadAlerts {
		return Payload{}, ErrTooManyAlerts
	}
	if p.TruncatedAlerts < 0 {
		p.TruncatedAlerts = 0
	}
	for i := range p.Alerts {
		if p.Alerts[i].Labels == nil {
			p.Alerts[i].Labels = map[string]string{}
		}
		if p.Alerts[i].Annotations == nil {
			p.Alerts[i].Annotations = map[string]string{}
		}
	}
	return p, nil
}

// PayloadDigest 返回载荷的 SHA-256 十六进制摘要，用于在不保存原文的前提下
// 追溯同一次投递。
func PayloadDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
