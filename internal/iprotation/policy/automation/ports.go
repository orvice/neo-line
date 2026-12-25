package automation

import (
	"context"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// AlertReader is the narrow read-only view of the recorded Grafana events and
// episodes the engine needs. grafanawebhook.Store and the Mongo webhook store
// both satisfy it.
type AlertReader interface {
	GetAlertEvent(ctx context.Context, eventID string) (grafanawebhook.NormalizedAlertEvent, error)
	GetEpisode(ctx context.Context, episodeID string) (grafanawebhook.AlertEpisode, error)
	ListActiveAlerts(ctx context.Context, filter grafanawebhook.ActiveAlertFilter, pageSize int32, pageToken string) ([]grafanawebhook.AlertEpisode, string, error)
}

// EventScanner lists recorded events in ingestion order. It is separate from
// AlertReader because only the background consumer needs it; the dry run and the
// approval path read one event by id.
type EventScanner interface {
	ListAlertEvents(ctx context.Context, filter grafanawebhook.AlertEventFilter, pageSize int32, pageToken string) ([]grafanawebhook.NormalizedAlertEvent, string, error)
}

// RotationReader is the read-only slice of the rotation store the guards need.
type RotationReader interface {
	GetServer(ctx context.Context, id string) (store.Server, error)
	GetIPRotationConfig(ctx context.Context, serverID string) (store.IPRotationConfig, error)
	GetIPRotationCurrentIP(ctx context.Context, serverID string) (store.IPRotationCurrentIP, error)
	FindIPRotationInFlightForSlot(ctx context.Context, slotKey string) (store.IPRotationOperation, error)
}

// TrackerReader reads the optional DDNS tracker health gate.
type TrackerReader interface {
	GetServerIPTracker(ctx context.Context, serverID string) (store.ServerIPTracker, error)
}

// PolicyStore is the policy persistence the engine writes through.
type PolicyStore interface {
	GetIPRotationPolicyEngineState(ctx context.Context, serverID string, now time.Time) (policy.EngineState, error)
	ClaimIPRotationPolicyEpisode(ctx context.Context, c policy.EpisodeClaim) (policy.EpisodeClaim, error)
	GetIPRotationPolicyEpisode(ctx context.Context, serverID, episodeID string) (policy.EpisodeClaim, error)
	CreateIPRotationApproval(ctx context.Context, a policy.Approval) (policy.Approval, error)
	GetIPRotationApproval(ctx context.Context, id string) (policy.Approval, error)
	FindIPRotationApprovalByEpisode(ctx context.Context, serverID, episodeID string) (policy.Approval, error)
	CancelPendingIPRotationApprovalForEpisode(ctx context.Context, serverID, episodeID, reason string) (policy.Approval, bool, error)
	ReleaseIPRotationPolicyEpisodeClaim(ctx context.Context, id string) error
	AppendIPRotationPolicyDecision(ctx context.Context, d policy.Decision) (policy.Decision, error)
	GetNotifyGroup(ctx context.Context, id string) (store.NotifyGroup, error)
}

// OperationSubmitter is the executor entry point an automatic decision uses. It
// is an interface so the engine stays testable without a provider, and so the
// dependency points at the one controlled submit method rather than the whole
// executor service.
type OperationSubmitter interface {
	SubmitAutomated(ctx context.Context, req AutomatedSubmit) (SubmittedOperation, bool, error)
}

// AutomatedSubmit mirrors the executor's automated request. It is redeclared
// here rather than imported so this package does not depend on the executor's
// provider wiring; the adapter in the wiring layer converts it.
type AutomatedSubmit struct {
	ServerID       string
	Trigger        string
	PolicyRevision uint64
	AlertEpisodeID string
	AlertEventID   string
	ApprovalID     string
	Actor          string
	AuthorizedBy   string
	ExpectedIP     string
	Reason         string
}

// SubmittedOperation is the identity of the operation a submit produced.
type SubmittedOperation struct {
	ID       string
	Replayed bool
}

// Notifier delivers a rendered decision to the configured NotifyGroups.
type Notifier interface {
	NotifyDecision(ctx context.Context, req NotificationRequest) error
}

// NotificationRequest is the redacted content of one notification. It carries
// only identifiers and a redacted summary: never an endpoint URL, a credential or
// the raw webhook payload.
type NotificationRequest struct {
	ServerID       string
	EpisodeID      string
	EventID        string
	Mode           policy.Mode
	Outcome        policy.Outcome
	ReasonCode     policy.ReasonCode
	Summary        string
	ApprovalID     string
	OperationID    string
	NotifyGroupIDs []string
	OccurredAt     time.Time
}
