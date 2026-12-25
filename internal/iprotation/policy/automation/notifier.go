package automation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/notify"
	"github.com/orvice/neo-line/internal/store"
)

// NotifyGroupResolver resolves the policy's NotifyGroup ids to delivery channels.
type NotifyGroupResolver interface {
	GetNotifyGroup(ctx context.Context, id string) (store.NotifyGroup, error)
}

// NotificationPayload is the webhook JSON body of one automation notification.
//
// It contains identifiers and a redacted summary only. There is deliberately no
// field for an endpoint URL, a credential, a request body or the raw webhook
// payload: a notification must be safe to forward to a chat channel.
type NotificationPayload struct {
	EventType   string `json:"event_type"`
	ServerID    string `json:"server_id"`
	EpisodeID   string `json:"episode_id,omitempty"`
	EventID     string `json:"event_id,omitempty"`
	Mode        string `json:"mode"`
	Outcome     string `json:"outcome"`
	ReasonCode  string `json:"reason_code,omitempty"`
	Summary     string `json:"summary,omitempty"`
	ApprovalID  string `json:"approval_id,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	OccurredAt  string `json:"occurred_at"`
}

// Event type constants, part of the notification contract.
const (
	EventTypeRotationNotified       = "ip_rotation_automation_notified"
	EventTypeRotationApprovalNeeded = "ip_rotation_automation_approval_required"
)

// NotifyGroupNotifier delivers decision notifications through the existing notify
// transport adapters and NotifyGroup model.
type NotifyGroupNotifier struct {
	groups   NotifyGroupResolver
	notifier *notify.Notifier
	log      *slog.Logger
}

// NewNotifyGroupNotifier builds the notifier.
func NewNotifyGroupNotifier(groups NotifyGroupResolver, n *notify.Notifier, logger *slog.Logger) *NotifyGroupNotifier {
	if logger == nil {
		logger = slog.Default().With("component", "iprotation-automation-notify")
	}
	return &NotifyGroupNotifier{groups: groups, notifier: n, log: logger}
}

// NotifyDecision renders the redacted payload and fans it out to every channel of
// every referenced group.
//
// Delivery is best-effort: a failing channel is logged and the remaining channels
// still receive it, because one broken webhook must not silence the others. A
// group that no longer resolves is skipped rather than treated as an error — the
// policy may legitimately outlive a group, and DeleteNotifyGroup pulls the id.
func (n *NotifyGroupNotifier) NotifyDecision(ctx context.Context, req NotificationRequest) error {
	if n == nil || n.notifier == nil {
		return nil
	}
	channels := n.resolve(ctx, req.NotifyGroupIDs)
	if len(channels) == 0 {
		n.log.Warn("automation notification has no resolvable channels",
			"server_id", req.ServerID, "notify_group_ids", req.NotifyGroupIDs)
		return nil
	}
	payload := NotificationPayload{
		EventType:   eventTypeFor(req.Outcome),
		ServerID:    req.ServerID,
		EpisodeID:   req.EpisodeID,
		EventID:     req.EventID,
		Mode:        string(req.Mode),
		Outcome:     string(req.Outcome),
		ReasonCode:  string(req.ReasonCode),
		Summary:     iprotation.RedactSummary(req.Summary),
		ApprovalID:  req.ApprovalID,
		OperationID: req.OperationID,
		OccurredAt:  req.OccurredAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	delivery := notify.Delivery{WebhookJSON: body, HumanText: humanText(payload)}
	var firstErr error
	for _, ch := range channels {
		if err := n.notifier.Deliver(ch, delivery); err != nil {
			n.log.Warn("automation notification delivery failed",
				"server_id", req.ServerID, "channel_type", ch.Type, "error", err.Error())
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (n *NotifyGroupNotifier) resolve(ctx context.Context, ids []string) []store.AlertChannel {
	var out []store.AlertChannel
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		group, err := n.groups.GetNotifyGroup(ctx, id)
		if err != nil {
			n.log.Warn("notify group could not be resolved", "notify_group_id", id, "error", err.Error())
			continue
		}
		out = append(out, group.Channels...)
	}
	return out
}

func eventTypeFor(outcome policy.Outcome) string {
	if outcome == policy.OutcomeApprovalPending {
		return EventTypeRotationApprovalNeeded
	}
	return EventTypeRotationNotified
}

func humanText(p NotificationPayload) string {
	var b strings.Builder
	switch p.Outcome {
	case string(policy.OutcomeApprovalPending):
		fmt.Fprintf(&b, "[neo-line] 换 IP 审批待处理：server %s\n", p.ServerID)
	case string(policy.OutcomeNotified):
		fmt.Fprintf(&b, "[neo-line] 告警已命中自动化策略（仅通知）：server %s\n", p.ServerID)
	default:
		fmt.Fprintf(&b, "[neo-line] 自动化策略决策：server %s（%s）\n", p.ServerID, p.Outcome)
	}
	if p.Summary != "" {
		fmt.Fprintf(&b, "摘要：%s\n", p.Summary)
	}
	if p.EpisodeID != "" {
		fmt.Fprintf(&b, "告警周期：%s\n", p.EpisodeID)
	}
	if p.ApprovalID != "" {
		fmt.Fprintf(&b, "审批单：%s\n", p.ApprovalID)
	}
	if p.OperationID != "" {
		fmt.Fprintf(&b, "操作：%s\n", p.OperationID)
	}
	b.WriteString("本条通知不含端点、凭据或原始告警载荷。")
	return b.String()
}
