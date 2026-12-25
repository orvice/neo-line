package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/iprotation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Index names. Tests and operators refer to them; do not rename casually.
const (
	ipRotationIdxConfigServer     = "uniq_server"
	ipRotationIdxStateServer      = "uniq_server"
	ipRotationIdxOpID             = "uniq_id"
	ipRotationIdxOpIdempotency    = "uniq_server_idempotency_key"
	ipRotationIdxOpInFlight       = "uniq_inflight_per_slot"
	ipRotationIdxOpServerCreated  = "server_created_desc"
	ipRotationIdxOpClaimable      = "claimable"
	ipRotationIdxConfirmationID   = "uniq_id"
	ipRotationIdxConfirmationTTL  = "expires_at_ttl"
	ipRotationCollectionConfigs   = "ip_rotation_configs"
	ipRotationCollectionStates    = "ip_rotation_states"
	ipRotationCollectionOperation = "ip_rotation_operations"
	ipRotationCollectionConfirm   = "ip_rotation_confirmations"
)

var (
	// ErrIPRotationConfigConflict is returned when a config was changed
	// concurrently; the caller should re-read and retry.
	ErrIPRotationConfigConflict = errors.New("ip rotation config was modified concurrently")
	// ErrIPRotationEndpointRequired is returned when a Server has no stored
	// endpoint and the request supplies none.
	ErrIPRotationEndpointRequired = errors.New("endpoint_url is required")
	// ErrIPRotationInFlight is returned when the Server already has an operation
	// that is accepted or has an unknown outcome.
	ErrIPRotationInFlight = errors.New("an ip rotation operation is already in flight for this server")
	// ErrIPRotationIdempotencyConflict is returned when an idempotency key is
	// reused with different request parameters.
	ErrIPRotationIdempotencyConflict = errors.New("idempotency_key was already used with different parameters")
	// ErrIPRotationCurrentIPUnverified is returned when the recorded current IP
	// is unset or unverified, so no rotation may start.
	ErrIPRotationCurrentIPUnverified = errors.New("current ip is unset or unverified")
	// ErrIPRotationStaleCurrentIP is returned when expected_current_ip does not
	// match the recorded current IP.
	ErrIPRotationStaleCurrentIP = errors.New("expected_current_ip does not match the recorded current ip")
	// ErrIPRotationTransition is returned for a status change the lifecycle
	// does not allow, or when another writer already moved the operation.
	ErrIPRotationTransition = errors.New("invalid ip rotation operation transition")
	// ErrIPRotationInlineSecret is returned when a write carries an inline
	// credential. Only credential_ref may be stored.
	ErrIPRotationInlineSecret = errors.New("inline credentials are not accepted: use credential_ref")
	// ErrIPRotationInvalidRequest wraps request fields that fail validation.
	ErrIPRotationInvalidRequest = errors.New("invalid ip rotation request")
	// ErrIPRotationConfigNotFound is returned when a Server has no rotation
	// config. It is distinct from mongo.ErrNoDocuments so callers outside the
	// store package do not depend on the driver.
	ErrIPRotationConfigNotFound = errors.New("ip rotation config not found")
	// ErrIPRotationOperationNotFound is returned when an operation id does not
	// exist for the Server.
	ErrIPRotationOperationNotFound = errors.New("ip rotation operation not found")
)

// IPRotationConfig is one Server's rotation settings.
//
// No authorization capability is ever persisted (ADR-0006): the document holds
// only a credential reference name (CredentialRef) resolved from the runtime
// secret store at execution time, and an EndpointURL that has been validated to
// carry no userinfo, query, fragment or token-like path. EndpointURL is still
// write-only toward clients: API responses, audit logs and operation history
// expose only EndpointHost. An empty EndpointURL on upsert keeps the stored one.
type IPRotationConfig struct {
	ServerID     string `bson:"server_id" json:"server_id"`
	Enabled      bool   `bson:"enabled" json:"enabled"`
	ProviderKind string `bson:"provider_kind" json:"provider_kind"`
	EndpointURL  string `bson:"endpoint_url,omitempty" json:"-"`
	// EndpointHost is the display-only host[:port] derived from EndpointURL.
	EndpointHost string `bson:"endpoint_host,omitempty" json:"endpoint_host,omitempty"`
	// InlineCredential is an input-only trap, never persisted (bson:"-") and
	// never serialised: any non-empty value makes the write fail with
	// ErrIPRotationInlineSecret, so a caller cannot store a secret by accident.
	InlineCredential   string    `bson:"-" json:"-"`
	CredentialRef      string    `bson:"credential_ref,omitempty" json:"credential_ref,omitempty"`
	TimeoutSeconds     uint32    `bson:"timeout_seconds" json:"timeout_seconds"`
	SuccessStatusCodes []uint32  `bson:"success_status_codes" json:"success_status_codes"`
	ResponseIPField    string    `bson:"response_ip_field,omitempty" json:"response_ip_field,omitempty"`
	Revision           uint64    `bson:"revision" json:"revision"`
	CreatedAt          time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt          time.Time `bson:"updated_at" json:"updated_at"`

	// DDNShostname is an optional name that must resolve to the new address
	// after a rotation. Empty disables DDNS verification for this Server.
	DDNSHostname string `bson:"ddns_hostname,omitempty" json:"ddns_hostname,omitempty"`
	// RotationGroup ties logical entries of the same physical machine together:
	// operations are serialised per group, so two entries cannot each rotate the
	// same machine. Empty means the Server is its own group.
	RotationGroup string `bson:"rotation_group,omitempty" json:"rotation_group,omitempty"`
	// VerifyHTTPSURL is the write-only business URL checked after a rotation.
	// Reads expose only VerifyHTTPSHost.
	VerifyHTTPSURL string `bson:"verify_https_url,omitempty" json:"-"`
	// ClearVerifyHTTPSURL is an input-only flag that explicitly clears any
	// stored VerifyHTTPSURL / VerifyHTTPSHost on upsert.
	ClearVerifyHTTPSURL bool `bson:"-" json:"-"`
	// VerifyHTTPSHost is the display-only host[:port] of VerifyHTTPSURL.
	VerifyHTTPSHost string `bson:"verify_https_host,omitempty" json:"verify_https_host,omitempty"`
	// VerificationTimeoutSeconds bounds post-rotation verification. Default
	// 300, range 30-3600.
	VerificationTimeoutSeconds uint32 `bson:"verification_timeout_seconds" json:"verification_timeout_seconds"`
	// VerificationIntervalSeconds spaces verification attempts. Default 10,
	// range 5-300.
	VerificationIntervalSeconds uint32 `bson:"verification_interval_seconds" json:"verification_interval_seconds"`
}

// EndpointConfigured reports whether an endpoint URL is stored.
func (c IPRotationConfig) EndpointConfigured() bool { return c.EndpointURL != "" }

// CredentialConfigured reports whether a credential reference is set.
func (c IPRotationConfig) CredentialConfigured() bool { return c.CredentialRef != "" }

// VerifyHTTPSConfigured reports whether a business HTTPS check is configured.
func (c IPRotationConfig) VerifyHTTPSConfigured() bool { return c.VerifyHTTPSURL != "" }

// SlotKey is the mutual-exclusion key of this config. Logical entries that
// share a RotationGroup share one rotation slot, so the same physical machine
// cannot be rotated twice concurrently.
func (c IPRotationConfig) SlotKey() string {
	if c.RotationGroup != "" {
		return "group:" + c.RotationGroup
	}
	return "server:" + c.ServerID
}

// AuditMetadata is the only view of a config that may go into audit logs and
// other free-form records: identifiers, the display host and the credential
// reference name, never the endpoint URL.
func (c IPRotationConfig) AuditMetadata() map[string]string {
	m := map[string]string{
		"server_id":     c.ServerID,
		"provider_kind": c.ProviderKind,
		"enabled":       strconv.FormatBool(c.Enabled),
		"revision":      strconv.FormatUint(c.Revision, 10),
	}
	if c.EndpointHost != "" {
		m["endpoint_host"] = c.EndpointHost
	}
	if c.CredentialRef != "" {
		m["credential_ref"] = c.CredentialRef
	}
	if c.DDNSHostname != "" {
		m["ddns_hostname"] = c.DDNSHostname
	}
	if c.RotationGroup != "" {
		m["rotation_group"] = c.RotationGroup
	}
	if c.VerifyHTTPSHost != "" {
		m["verify_https_host"] = c.VerifyHTTPSHost
	}
	return m
}

// String prints the audit-safe view only, so a stray %v / %+v / log line never
// reflects EndpointURL.
func (c IPRotationConfig) String() string {
	return fmt.Sprintf("IPRotationConfig{server_id=%s enabled=%t endpoint_host=%s credential_ref=%s revision=%d}",
		c.ServerID, c.Enabled, c.EndpointHost, c.CredentialRef, c.Revision)
}

// Format makes every fmt verb (including %+v and %#v) print String().
func (c IPRotationConfig) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, c.String()) }

// LogValue implements slog.LogValuer with the audit-safe fields.
func (c IPRotationConfig) LogValue() slog.Value {
	attrs := make([]slog.Attr, 0, 6)
	for _, k := range []string{"server_id", "provider_kind", "enabled", "revision", "endpoint_host", "credential_ref"} {
		if v, ok := c.AuditMetadata()[k]; ok {
			attrs = append(attrs, slog.String(k, v))
		}
	}
	return slog.GroupValue(attrs...)
}

// IPRotationCurrentIP is the recorded public IPv4 of a Server.
type IPRotationCurrentIP struct {
	ServerID        string    `bson:"server_id" json:"server_id"`
	Address         string    `bson:"address,omitempty" json:"address,omitempty"`
	State           string    `bson:"state" json:"state"`
	ObservedAt      time.Time `bson:"observed_at,omitempty" json:"observed_at,omitempty"`
	LastOperationID string    `bson:"last_operation_id,omitempty" json:"last_operation_id,omitempty"`
	UpdatedAt       time.Time `bson:"updated_at,omitempty" json:"updated_at,omitempty"`
}

// IPRotationAuthorization is the frozen approval snapshot of an operation.
type IPRotationAuthorization struct {
	Actor             string    `bson:"actor" json:"actor"`
	AuthorizedAt      time.Time `bson:"authorized_at" json:"authorized_at"`
	Trigger           string    `bson:"trigger" json:"trigger"`
	Reason            string    `bson:"reason,omitempty" json:"reason,omitempty"`
	ProviderKind      string    `bson:"provider_kind" json:"provider_kind"`
	ConfigRevision    uint64    `bson:"config_revision" json:"config_revision"`
	EndpointHost      string    `bson:"endpoint_host,omitempty" json:"endpoint_host,omitempty"`
	ServerHost        string    `bson:"server_host,omitempty" json:"server_host,omitempty"`
	ExpectedCurrentIP string    `bson:"expected_current_ip" json:"expected_current_ip"`
	// AuthorizedBy is the human admin whose preflight confirmation authorized
	// this operation. It equals Actor for an admin-session submit; for MCP it is
	// the human who confirmed, since a token cannot authorize itself.
	AuthorizedBy string `bson:"authorized_by,omitempty" json:"authorized_by,omitempty"`
	// Source is "api", "mcp" or "policy". See iprotation.SubmitSource.
	Source string `bson:"source,omitempty" json:"source,omitempty"`
	// ConfirmationID is the consumed preflight confirmation.
	ConfirmationID string `bson:"confirmation_id,omitempty" json:"confirmation_id,omitempty"`
	// ConfirmationExpiresAt freezes the consumed confirmation's expiry so the
	// executor re-checks expiry immediately before sending the POST.
	ConfirmationExpiresAt *time.Time `bson:"confirmation_expires_at,omitempty" json:"confirmation_expires_at,omitempty"`
	// DDNSHostname and VerifyHTTPSHost freeze the verification targets.
	DDNSHostname string `bson:"ddns_hostname,omitempty" json:"ddns_hostname,omitempty"`
	// VerifyHTTPSHost is display-safe only; the URL itself is never stored.
	VerifyHTTPSHost string `bson:"verify_https_host,omitempty" json:"verify_https_host,omitempty"`
	// VerificationTimeoutSeconds is the window that applied to this operation.
	VerificationTimeoutSeconds uint32 `bson:"verification_timeout_seconds,omitempty" json:"verification_timeout_seconds,omitempty"`

	// Policy provenance, frozen at authorization time. All four are empty or
	// zero for a manual operation, so a manual record is unchanged by the
	// automation feature. PolicyRevision is the IPRotationPolicy revision the
	// decision was made under; AlertEpisodeID and AlertEventID identify the
	// Grafana alert lifecycle and transition; ApprovalID names the approval
	// request an approval-triggered operation consumed.
	PolicyRevision uint64 `bson:"policy_revision,omitempty" json:"policy_revision,omitempty"`
	AlertEpisodeID string `bson:"alert_episode_id,omitempty" json:"alert_episode_id,omitempty"`
	AlertEventID   string `bson:"alert_event_id,omitempty" json:"alert_event_id,omitempty"`
	ApprovalID     string `bson:"approval_id,omitempty" json:"approval_id,omitempty"`
}

// IPRotationVerification is one independently recorded check.
type IPRotationVerification struct {
	Kind          string    `bson:"kind" json:"kind"`
	State         string    `bson:"state" json:"state"`
	Attempts      uint32    `bson:"attempts,omitempty" json:"attempts,omitempty"`
	LastCheckedAt time.Time `bson:"last_checked_at,omitempty" json:"last_checked_at,omitempty"`
	Detail        string    `bson:"detail,omitempty" json:"detail,omitempty"`
}

// IPRotationOperation is the redacted history record of one rotation attempt.
// It holds no endpoint, credential, request body or raw provider response.
type IPRotationOperation struct {
	ID             string `bson:"id" json:"id"`
	ServerID       string `bson:"server_id" json:"server_id"`
	IdempotencyKey string `bson:"idempotency_key" json:"idempotency_key"`
	// SlotKey is the mutual-exclusion key the operation holds (see
	// IPRotationConfig.SlotKey). Internal; never returned.
	SlotKey string `bson:"slot_key,omitempty" json:"-"`
	// RequestHash fingerprints the submit parameters to tell a replay from a
	// conflicting reuse of IdempotencyKey. Internal; never returned.
	RequestHash        string                  `bson:"request_hash" json:"-"`
	Status             string                  `bson:"status" json:"status"`
	Authorization      IPRotationAuthorization `bson:"authorization" json:"authorization"`
	PreviousIP         string                  `bson:"previous_ip" json:"previous_ip"`
	ResultIP           string                  `bson:"result_ip,omitempty" json:"result_ip,omitempty"`
	ProviderHTTPStatus uint32                  `bson:"provider_http_status,omitempty" json:"provider_http_status,omitempty"`
	ErrorCode          string                  `bson:"error_code,omitempty" json:"error_code,omitempty"`
	Summary            string                  `bson:"summary,omitempty" json:"summary,omitempty"`
	CreatedAt          time.Time               `bson:"created_at" json:"created_at"`
	UpdatedAt          time.Time               `bson:"updated_at" json:"updated_at"`
	FinishedAt         *time.Time              `bson:"finished_at,omitempty" json:"finished_at,omitempty"`

	// ExecutionState tracks progress through the single POST. It is the
	// at-most-once marker: PENDING_DISPATCH means nothing was sent,
	// DISPATCHING means a POST may have been sent and is never repeated.
	ExecutionState string `bson:"execution_state" json:"execution_state"`
	// Verifications are the independently recorded checks, in kind order.
	Verifications []IPRotationVerification `bson:"verifications,omitempty" json:"verifications,omitempty"`
	// ObservedIP is the most recent independently observed public IPv4.
	ObservedIP string `bson:"observed_ip,omitempty" json:"observed_ip,omitempty"`

	DispatchedAt           *time.Time `bson:"dispatched_at,omitempty" json:"dispatched_at,omitempty"`
	VerificationDeadlineAt *time.Time `bson:"verification_deadline_at,omitempty" json:"verification_deadline_at,omitempty"`
	NextVerificationAt     *time.Time `bson:"next_verification_at,omitempty" json:"next_verification_at,omitempty"`
}

// IPRotationConfirmation is a short-lived, single-use approval produced by a
// preflight and consumed by a submit. It binds the Server, the current IPv4, the
// config revision and the human who confirmed, so a stale or forged
// confirmation cannot authorize a POST.
type IPRotationConfirmation struct {
	ID                         string    `bson:"id" json:"id"`
	ServerID                   string    `bson:"server_id" json:"server_id"`
	ExpectedIP                 string    `bson:"expected_ip" json:"expected_ip"`
	ConfigRevision             uint64    `bson:"config_revision" json:"config_revision"`
	SlotKey                    string    `bson:"slot_key" json:"slot_key"`
	ConfirmedBy                string    `bson:"confirmed_by" json:"confirmed_by"`
	Source                     string    `bson:"source" json:"source"`
	DDNSHostname               string    `bson:"ddns_hostname,omitempty" json:"ddns_hostname,omitempty"`
	VerifyHTTPSHost            string    `bson:"verify_https_host,omitempty" json:"verify_https_host,omitempty"`
	VerificationTimeoutSeconds uint32    `bson:"verification_timeout_seconds,omitempty" json:"verification_timeout_seconds,omitempty"`
	CreatedAt                  time.Time `bson:"created_at" json:"created_at"`
	ExpiresAt                  time.Time `bson:"expires_at" json:"expires_at"`
	// ConsumedAt is set when a submit used this confirmation; a second submit
	// with the same id is refused.
	ConsumedAt *time.Time `bson:"consumed_at,omitempty" json:"consumed_at,omitempty"`
}

// IPRotationCompletion describes a status transition to apply to an operation.
type IPRotationCompletion struct {
	OperationID string
	ServerID    string
	To          iprotation.Status
	// ResultIP is required for StatusChanged and StatusServiceUnrecovered, and
	// forbidden otherwise.
	ResultIP           string
	ProviderHTTPStatus uint32
	ErrorCode          iprotation.ErrorCode
	// Summary is redacted and capped again before it is stored.
	Summary string
	// Secrets are scrubbed from Summary in addition to the generic rules.
	Secrets []string
	// ObservedIP is the most recently observed public IPv4, if any.
	ObservedIP string
	// Verifications replaces the recorded checks when non-nil.
	Verifications []IPRotationVerification
	// ExecutionState moves the dispatch marker. Empty keeps the stored value.
	ExecutionState iprotation.ExecutionState
	// ExpectedExecutionState, when non-empty, adds a compare-and-set guard on
	// the operation's current execution_state so a stale worker (for example a
	// replica that saw a precondition failure after another replica already
	// claimed DISPATCHING) cannot terminate an in-flight POST or release its slot.
	ExpectedExecutionState iprotation.ExecutionState
	Now                    time.Time
}

// TerminalStatusesRequiringResultIP are the statuses that assert a new address.
var TerminalStatusesRequiringResultIP = []iprotation.Status{
	iprotation.StatusChanged, iprotation.StatusServiceUnrecovered,
}

func (s *MongoStore) ipRotationConfigs() *mongo.Collection {
	return s.database.Collection(ipRotationCollectionConfigs)
}

func (s *MongoStore) ipRotationStates() *mongo.Collection {
	return s.database.Collection(ipRotationCollectionStates)
}

func (s *MongoStore) ipRotationOperations() *mongo.Collection {
	return s.database.Collection(ipRotationCollectionOperation)
}

func (s *MongoStore) ipRotationConfirmations() *mongo.Collection {
	return s.database.Collection(ipRotationCollectionConfirm)
}

func ipRotationInFlightStatuses() []string {
	out := make([]string, len(iprotation.InFlightStatuses))
	for i, st := range iprotation.InFlightStatuses {
		out[i] = string(st)
	}
	return out
}

// ipRotationOperationIndexes is the storage contract for operations:
//   - an operation id is unique;
//   - an idempotency key is unique per Server, so a retried submit can never
//     create a second operation;
//   - at most one operation per rotation slot is in flight (accepted or outcome
//     unknown). The slot is the Server, or its rotation group when logical
//     entries of one physical machine share a group, so two entries of the same
//     machine cannot each start a rotation;
//   - the claimable index finds accepted operations that still need a POST and
//     operations due for verification.
func ipRotationOperationIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "id", Value: 1}},
			Options: options.Index().SetUnique(true).SetName(ipRotationIdxOpID),
		},
		{
			Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "idempotency_key", Value: 1}},
			Options: options.Index().SetUnique(true).SetName(ipRotationIdxOpIdempotency),
		},
		{
			Keys: bson.D{{Key: "slot_key", Value: 1}},
			Options: options.Index().
				SetUnique(true).
				SetName(ipRotationIdxOpInFlight).
				// slot_key is only present on operations written by the
				// executor-aware code path; legacy documents are backfilled at
				// startup. Restricting the filter to a non-empty string keeps a
				// legacy document without the field from colliding with every
				// other one at the null key.
				SetPartialFilterExpression(bson.M{
					"status":   bson.M{"$in": ipRotationInFlightStatuses()},
					"slot_key": bson.M{"$gt": ""},
				}),
		},
		{
			Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "created_at", Value: -1}},
			Options: options.Index().SetName(ipRotationIdxOpServerCreated),
		},
		{
			Keys: bson.D{
				{Key: "execution_state", Value: 1},
				{Key: "next_verification_at", Value: 1},
			},
			Options: options.Index().SetName(ipRotationIdxOpClaimable),
		},
	}
}

func ipRotationConfigIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{{
		Keys:    bson.D{{Key: "server_id", Value: 1}},
		Options: options.Index().SetUnique(true).SetName(ipRotationIdxConfigServer),
	}}
}

func ipRotationStateIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{{
		Keys:    bson.D{{Key: "server_id", Value: 1}},
		Options: options.Index().SetUnique(true).SetName(ipRotationIdxStateServer),
	}}
}

// ipRotationConfirmationIndexes keeps confirmations addressable by id and lets
// MongoDB expire them, so a forgotten confirmation cannot be replayed later.
func ipRotationConfirmationIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "id", Value: 1}},
			Options: options.Index().SetUnique(true).SetName(ipRotationIdxConfirmationID),
		},
		{
			Keys:    bson.D{{Key: "expires_at", Value: 1}},
			Options: options.Index().SetName(ipRotationIdxConfirmationTTL).SetExpireAfterSeconds(0),
		},
	}
}

// EnsureIPRotationIndexes creates the indexes of the ip_rotation_* collections.
// It backfills slot keys first, so the unique in-flight index can be built even
// when operations predate the rotation-group model.
func (s *MongoStore) EnsureIPRotationIndexes(ctx context.Context) error {
	if err := s.BackfillIPRotationSlotKeys(ctx); err != nil {
		return err
	}
	for _, set := range []struct {
		coll    *mongo.Collection
		indexes []mongo.IndexModel
	}{
		{s.ipRotationConfigs(), ipRotationConfigIndexes()},
		{s.ipRotationStates(), ipRotationStateIndexes()},
		{s.ipRotationOperations(), ipRotationOperationIndexes()},
		{s.ipRotationConfirmations(), ipRotationConfirmationIndexes()},
	} {
		if _, err := set.coll.Indexes().CreateMany(ctx, set.indexes); err != nil {
			return err
		}
	}
	return nil
}

// BackfillIPRotationSlotKeys makes every operation's slot_key match its Server's
// current config, and fills it for operations written before rotation groups
// existed. It is idempotent and safe on every start.
//
// Recomputing from the live config (rather than only defaulting to
// server:<id>) is what closes the group hole: an operation started before a
// rotation_group was added records server:<id>, which would not collide with a
// peer's group:<name> slot. Recomputing makes both collide, so the unique
// in-flight index covers operations that predate the group.
func (s *MongoStore) BackfillIPRotationSlotKeys(ctx context.Context) error {
	cur, err := s.ipRotationOperations().Find(ctx, bson.M{
		"status": bson.M{"$in": ipRotationInFlightStatuses()},
	}, options.Find().SetProjection(bson.M{"id": 1, "server_id": 1, "slot_key": 1}).SetLimit(5000))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	var docs []struct {
		ID       string `bson:"id"`
		ServerID string `bson:"server_id"`
		SlotKey  string `bson:"slot_key"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return err
	}
	for _, d := range docs {
		if d.ServerID == "" {
			continue
		}
		want := "server:" + d.ServerID
		if cfg, cerr := s.GetIPRotationConfig(ctx, d.ServerID); cerr == nil && cfg.RotationGroup != "" {
			want = cfg.SlotKey()
		}
		if want == d.SlotKey {
			continue
		}
		// A conflicting in-flight operation in the target slot means the group
		// was added while both were running. The write would violate the unique
		// index, so leave this one as-is rather than failing startup; preflight
		// still blocks a new rotation.
		if _, err := s.ipRotationOperations().UpdateOne(ctx,
			bson.M{"id": d.ID},
			bson.M{"$set": bson.M{"slot_key": want}},
		); err != nil && !mongo.IsDuplicateKeyError(err) {
			return err
		}
	}
	return nil
}

func invalidIPRotation(errs ...error) error {
	return errors.Join(append([]error{ErrIPRotationInvalidRequest}, errs...)...)
}

// validProvenanceID accepts the identifier shape the alert contract produces
// (gaep_/gaev_ prefixed hashes) and the approval id shape, and nothing else. It
// is deliberately stricter than a non-empty check so a caller cannot smuggle
// free-form text into the frozen authorization snapshot.
func validProvenanceID(s string) bool {
	if len(s) < 8 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '-' || r == ':' || r == '.':
		default:
			return false
		}
	}
	return true
}

func (s *MongoStore) serverExists(ctx context.Context, serverID string) (bool, error) {
	n, err := s.servers().CountDocuments(ctx, bson.M{"id": serverID}, options.Count().SetLimit(1))
	return n > 0, err
}

// GetIPRotationConfig returns the Server's config, or
// ErrIPRotationConfigNotFound.
func (s *MongoStore) GetIPRotationConfig(ctx context.Context, serverID string) (IPRotationConfig, error) {
	var cfg IPRotationConfig
	err := s.ipRotationConfigs().FindOne(ctx, bson.M{"server_id": serverID}).Decode(&cfg)
	if IsNotFound(err) {
		return IPRotationConfig{}, ErrIPRotationConfigNotFound
	}
	return cfg, err
}

// FindIPRotationOperationByIdempotencyKey returns the operation recorded for a
// (server_id, idempotency_key) pair, or mongo.ErrNoDocuments.
func (s *MongoStore) FindIPRotationOperationByIdempotencyKey(ctx context.Context, serverID, key string) (IPRotationOperation, error) {
	var op IPRotationOperation
	err := s.ipRotationOperations().FindOne(ctx, bson.M{"server_id": serverID, "idempotency_key": key}).Decode(&op)
	return op, err
}

// normalizeIPRotationConfig validates cfg against the stored config (zero when
// none) and fills defaults, secret retention and derived fields. It is pure so
// the rules are testable without a database.
func normalizeIPRotationConfig(cfg, existing IPRotationConfig) (IPRotationConfig, error) {
	if cfg.ServerID == "" {
		return IPRotationConfig{}, invalidIPRotation(errors.New("server_id is required"))
	}
	if cfg.ProviderKind == "" {
		cfg.ProviderKind = string(iprotation.ProviderHTTPPost)
	}
	if !iprotation.ProviderKind(cfg.ProviderKind).Valid() {
		return IPRotationConfig{}, invalidIPRotation(iprotation.ErrInvalidProviderKind)
	}
	var err error
	if cfg.TimeoutSeconds, err = iprotation.NormalizeTimeout(cfg.TimeoutSeconds); err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}
	if cfg.SuccessStatusCodes, err = iprotation.NormalizeSuccessStatusCodes(cfg.SuccessStatusCodes); err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}
	cfg.ResponseIPField = strings.TrimSpace(cfg.ResponseIPField)
	if err := iprotation.ValidateResponseIPField(cfg.ResponseIPField); err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}
	if cfg.InlineCredential != "" {
		return IPRotationConfig{}, invalidIPRotation(ErrIPRotationInlineSecret, iprotation.ErrInlineSecretRejected)
	}
	cfg.CredentialRef = strings.TrimSpace(cfg.CredentialRef)
	if err := iprotation.ValidateCredentialRef(cfg.CredentialRef); err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}
	cfg.DDNSHostname = strings.TrimSpace(cfg.DDNSHostname)
	if err := iprotation.ValidateHostname(cfg.DDNSHostname); err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}
	cfg.RotationGroup = strings.TrimSpace(cfg.RotationGroup)
	if err := iprotation.ValidateCredentialRef(cfg.RotationGroup); err != nil {
		return IPRotationConfig{}, invalidIPRotation(errors.New("rotation_group must be 1-64 characters of [A-Za-z0-9_.-]"))
	}
	if cfg.VerificationTimeoutSeconds, err = iprotation.NormalizeVerificationTimeout(cfg.VerificationTimeoutSeconds); err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}
	if cfg.VerificationIntervalSeconds, err = iprotation.NormalizeVerificationInterval(cfg.VerificationIntervalSeconds); err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}

	// An empty verification URL keeps the stored one unless the explicit clear
	// flag removes it. A stored URL must stay https and carry no authorization.
	if cfg.ClearVerifyHTTPSURL {
		cfg.VerifyHTTPSURL = ""
		cfg.VerifyHTTPSHost = ""
		cfg.ClearVerifyHTTPSURL = false
	} else if cfg.VerifyHTTPSURL == "" && existing.VerifyHTTPSURL != "" {
		if _, err := iprotation.ValidateVerificationURL(existing.VerifyHTTPSURL); err == nil {
			cfg.VerifyHTTPSURL = existing.VerifyHTTPSURL
		}
	}
	if cfg.VerifyHTTPSURL != "" {
		host, err := iprotation.ValidateVerificationURL(cfg.VerifyHTTPSURL)
		if err != nil {
			return IPRotationConfig{}, invalidIPRotation(err)
		}
		cfg.VerifyHTTPSHost = host
	} else {
		cfg.VerifyHTTPSHost = ""
	}

	// An empty endpoint keeps the stored one. A stored endpoint that no longer
	// satisfies the storage rule (written before ADR-0006) is never kept: it is
	// dropped, which is only allowed while the config stays disabled.
	legacyDropped := false
	if cfg.EndpointURL == "" && existing.EndpointURL != "" {
		if _, err := iprotation.ValidateStoredEndpoint(existing.EndpointURL); err == nil {
			cfg.EndpointURL = existing.EndpointURL
		} else {
			legacyDropped = true
		}
	}
	if cfg.EndpointURL == "" {
		if !legacyDropped || cfg.Enabled {
			return IPRotationConfig{}, invalidIPRotation(ErrIPRotationEndpointRequired)
		}
		cfg.EndpointHost = ""
		return cfg, nil
	}
	host, err := iprotation.ValidateStoredEndpoint(cfg.EndpointURL)
	if err != nil {
		return IPRotationConfig{}, invalidIPRotation(err)
	}
	cfg.EndpointHost = host
	return cfg, nil
}

// UpsertIPRotationConfig creates or replaces the Server's config. The Server
// must exist. Every successful write bumps Revision by one; a concurrent write
// loses with ErrIPRotationConfigConflict.
func (s *MongoStore) UpsertIPRotationConfig(ctx context.Context, cfg IPRotationConfig) (IPRotationConfig, error) {
	if cfg.ServerID == "" {
		return IPRotationConfig{}, invalidIPRotation(errors.New("server_id is required"))
	}
	ok, err := s.serverExists(ctx, cfg.ServerID)
	if err != nil {
		return IPRotationConfig{}, err
	}
	if !ok {
		return IPRotationConfig{}, ErrInvalidServerIDs
	}
	existing, err := s.GetIPRotationConfig(ctx, cfg.ServerID)
	found := err == nil
	if err != nil && !IsNotFound(err) {
		return IPRotationConfig{}, err
	}
	cfg, err = normalizeIPRotationConfig(cfg, existing)
	if err != nil {
		return IPRotationConfig{}, err
	}
	now := time.Now().UTC()
	cfg.UpdatedAt = now
	oldSlot := "server:" + cfg.ServerID
	oldGroup := ""
	if found {
		oldSlot = existing.SlotKey()
		oldGroup = existing.RotationGroup
	}
	newSlot := cfg.SlotKey()
	groupChanged := found && oldGroup != cfg.RotationGroup
	var syncedOpID string

	if groupChanged {
		// Leaving or changing an existing rotation_group is refused while any
		// operation in that group is in flight, preventing a peer from
		// detaching and starting a concurrent rotation on the same machine.
		if oldGroup != "" {
			if _, ferr := s.FindIPRotationInFlightForSlot(ctx, oldSlot); ferr == nil {
				return IPRotationConfig{}, ErrIPRotationInFlight
			} else if !IsNotFound(ferr) {
				return IPRotationConfig{}, ferr
			}
		}
		// If this Server already has an in-flight operation (for example
		// started under server:<id> before a rotation_group was configured),
		// atomically move its slot_key to the new slot. A duplicate key means
		// another member of the target group is already rotating.
		if inFlight, ferr := s.FindInFlightIPRotationOperation(ctx, cfg.ServerID); ferr == nil {
			if inFlight.SlotKey != newSlot {
				if _, uerr := s.ipRotationOperations().UpdateOne(ctx,
					bson.M{"id": inFlight.ID, "status": bson.M{"$in": ipRotationInFlightStatuses()}},
					bson.M{"$set": bson.M{"slot_key": newSlot}},
				); uerr != nil {
					if mongo.IsDuplicateKeyError(uerr) {
						return IPRotationConfig{}, ErrIPRotationInFlight
					}
					return IPRotationConfig{}, uerr
				}
				syncedOpID = inFlight.ID
			}
		} else if !IsNotFound(ferr) {
			return IPRotationConfig{}, ferr
		}
	}

	revertSlot := func() {
		if syncedOpID == "" {
			return
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = s.ipRotationOperations().UpdateOne(rctx,
			bson.M{"id": syncedOpID, "status": bson.M{"$in": ipRotationInFlightStatuses()}, "slot_key": newSlot},
			bson.M{"$set": bson.M{"slot_key": oldSlot}},
		)
	}

	if !found {
		cfg.Revision = 1
		cfg.CreatedAt = now
		if _, err := s.ipRotationConfigs().InsertOne(ctx, cfg); err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return IPRotationConfig{}, ErrIPRotationConfigConflict
			}
			return IPRotationConfig{}, err
		}
		return cfg, nil
	}
	cfg.Revision = existing.Revision + 1
	cfg.CreatedAt = existing.CreatedAt
	res, err := s.ipRotationConfigs().ReplaceOne(ctx, bson.M{"server_id": cfg.ServerID, "revision": existing.Revision}, cfg)
	if err != nil {
		revertSlot()
		return IPRotationConfig{}, err
	}
	if res.MatchedCount == 0 {
		revertSlot()
		return IPRotationConfig{}, ErrIPRotationConfigConflict
	}
	if groupChanged && syncedOpID == "" {
		// Close the narrow window where an operation for this Server was
		// inserted with the old slot key right before the config write landed.
		if inFlight, ferr := s.FindInFlightIPRotationOperation(ctx, cfg.ServerID); ferr == nil && inFlight.SlotKey != newSlot {
			if _, uerr := s.ipRotationOperations().UpdateOne(ctx,
				bson.M{"id": inFlight.ID, "status": bson.M{"$in": ipRotationInFlightStatuses()}},
				bson.M{"$set": bson.M{"slot_key": newSlot}},
			); uerr != nil && mongo.IsDuplicateKeyError(uerr) {
				// Best effort: roll the config back to the previous revision if
				// nobody else modified it, and reject the conflicting change.
				rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_, _ = s.ipRotationConfigs().ReplaceOne(rctx, bson.M{"server_id": cfg.ServerID, "revision": cfg.Revision}, existing)
				return IPRotationConfig{}, ErrIPRotationInFlight
			}
		}
	}
	return cfg, nil
}

// DeleteIPRotationConfig removes the Server's config. Current IP and operation
// history are kept. It is refused while an operation is in flight.
func (s *MongoStore) DeleteIPRotationConfig(ctx context.Context, serverID string) error {
	if _, err := s.FindInFlightIPRotationOperation(ctx, serverID); err == nil {
		return ErrIPRotationInFlight
	} else if !IsNotFound(err) {
		return err
	}
	res, err := s.ipRotationConfigs().DeleteOne(ctx, bson.M{"server_id": serverID})
	if err != nil {
		return err
	}
	if res.DeletedCount == 0 {
		return mongo.ErrNoDocuments
	}
	return nil
}

// GetIPRotationCurrentIP returns the recorded IP. A Server with no record
// yields an UNSET state rather than an error.
func (s *MongoStore) GetIPRotationCurrentIP(ctx context.Context, serverID string) (IPRotationCurrentIP, error) {
	var cur IPRotationCurrentIP
	err := s.ipRotationStates().FindOne(ctx, bson.M{"server_id": serverID}).Decode(&cur)
	if IsNotFound(err) {
		return IPRotationCurrentIP{ServerID: serverID, State: string(iprotation.IPStateUnset)}, nil
	}
	return cur, err
}

// SetIPRotationCurrentIP records an admin-verified address as CONFIRMED. The
// Server must exist, and the write is refused while an operation is in flight
// (best effort: a submit racing this call is caught by the stale-IP check at
// submit time).
func (s *MongoStore) SetIPRotationCurrentIP(ctx context.Context, serverID, address string) (IPRotationCurrentIP, error) {
	if serverID == "" {
		return IPRotationCurrentIP{}, invalidIPRotation(errors.New("server_id is required"))
	}
	canonical, err := iprotation.CanonicalIPv4(address)
	if err != nil {
		return IPRotationCurrentIP{}, invalidIPRotation(err)
	}
	ok, err := s.serverExists(ctx, serverID)
	if err != nil {
		return IPRotationCurrentIP{}, err
	}
	if !ok {
		return IPRotationCurrentIP{}, ErrInvalidServerIDs
	}
	if _, err := s.FindInFlightIPRotationOperation(ctx, serverID); err == nil {
		return IPRotationCurrentIP{}, ErrIPRotationInFlight
	} else if !IsNotFound(err) {
		return IPRotationCurrentIP{}, err
	}
	now := time.Now().UTC()
	cur := IPRotationCurrentIP{
		ServerID:   serverID,
		Address:    canonical,
		State:      string(iprotation.IPStateConfirmed),
		ObservedAt: now,
		UpdatedAt:  now,
	}
	if _, err := s.ipRotationStates().ReplaceOne(ctx, bson.M{"server_id": serverID}, cur, options.Replace().SetUpsert(true)); err != nil {
		return IPRotationCurrentIP{}, err
	}
	return cur, nil
}

// FindInFlightIPRotationOperation returns the Server's accepted or
// outcome-unknown operation, or mongo.ErrNoDocuments.
func (s *MongoStore) FindInFlightIPRotationOperation(ctx context.Context, serverID string) (IPRotationOperation, error) {
	var op IPRotationOperation
	err := s.ipRotationOperations().FindOne(ctx, bson.M{
		"server_id": serverID,
		"status":    bson.M{"$in": ipRotationInFlightStatuses()},
	}).Decode(&op)
	return op, err
}

// prepareIPRotationOperation validates and canonicalises a new operation and
// computes its request hash. It is pure so the rules are testable offline.
func prepareIPRotationOperation(op IPRotationOperation, now time.Time) (IPRotationOperation, error) {
	if op.ServerID == "" {
		return IPRotationOperation{}, invalidIPRotation(errors.New("server_id is required"))
	}
	if err := iprotation.ValidateIdempotencyKey(op.IdempotencyKey); err != nil {
		return IPRotationOperation{}, invalidIPRotation(err)
	}
	a := &op.Authorization
	if strings.TrimSpace(a.Actor) == "" {
		return IPRotationOperation{}, invalidIPRotation(errors.New("actor is required"))
	}
	if a.Trigger == "" {
		a.Trigger = string(iprotation.TriggerManual)
	}
	trigger := iprotation.Trigger(a.Trigger)
	switch trigger {
	case iprotation.TriggerManual:
		// Unchanged manual path: a human-driven submit is the only one that may
		// use the api/mcp sources, and it never carries automation provenance.
		if a.PolicyRevision != 0 || a.AlertEpisodeID != "" || a.AlertEventID != "" || a.ApprovalID != "" {
			return IPRotationOperation{}, invalidIPRotation(errors.New("manual operations must not carry automation provenance"))
		}
	case iprotation.TriggerAutomatic, iprotation.TriggerApproval:
		// The automated trigger is only valid with the internal policy source
		// and the frozen provenance the policy engine always has. This keeps the
		// public submit paths (api/mcp) from ever naming an automated trigger,
		// and keeps an automated operation from existing without an audit trail.
		if a.PolicyRevision == 0 {
			return IPRotationOperation{}, invalidIPRotation(errors.New("policy_revision is required for an automated trigger"))
		}
		if !validProvenanceID(a.AlertEpisodeID) || !validProvenanceID(a.AlertEventID) {
			return IPRotationOperation{}, invalidIPRotation(errors.New("alert_episode_id and alert_event_id are required for an automated trigger"))
		}
		if trigger == iprotation.TriggerApproval && !validProvenanceID(a.ApprovalID) {
			return IPRotationOperation{}, invalidIPRotation(errors.New("approval_id is required for the approval trigger"))
		}
	default:
		return IPRotationOperation{}, invalidIPRotation(errors.New("unsupported trigger"))
	}
	if !iprotation.ProviderKind(a.ProviderKind).Valid() {
		return IPRotationOperation{}, invalidIPRotation(iprotation.ErrInvalidProviderKind)
	}
	expected, err := iprotation.CanonicalIPv4(a.ExpectedCurrentIP)
	if err != nil {
		return IPRotationOperation{}, invalidIPRotation(err)
	}
	a.ExpectedCurrentIP = expected
	a.Reason = iprotation.SanitizeReason(a.Reason)
	a.Actor = strings.TrimSpace(a.Actor)
	a.AuthorizedAt = now
	if a.AuthorizedBy == "" {
		a.AuthorizedBy = a.Actor
	}
	a.AuthorizedBy = strings.TrimSpace(a.AuthorizedBy)
	if a.AuthorizedBy == "" {
		return IPRotationOperation{}, invalidIPRotation(errors.New("authorized_by is required"))
	}
	if a.Source == "" {
		if trigger.IsAutomated() {
			a.Source = string(iprotation.SourcePolicy)
		} else {
			a.Source = string(iprotation.SourceAPI)
		}
	}
	switch iprotation.SubmitSource(a.Source) {
	case iprotation.SourceAPI, iprotation.SourceMCP:
		if trigger.IsAutomated() {
			return IPRotationOperation{}, invalidIPRotation(errors.New("an automated trigger requires the policy source"))
		}
	case iprotation.SourcePolicy:
		if !trigger.IsAutomated() {
			return IPRotationOperation{}, invalidIPRotation(errors.New("the policy source requires an automated trigger"))
		}
	default:
		return IPRotationOperation{}, invalidIPRotation(errors.New("source must be api, mcp or policy"))
	}
	if a.DDNSHostname != "" {
		if err := iprotation.ValidateHostname(a.DDNSHostname); err != nil {
			return IPRotationOperation{}, invalidIPRotation(err)
		}
	}
	if a.VerifyHTTPSHost != "" {
		// The recorded value is a display host[:port]; validate the host part.
		hostOnly, _, _ := strings.Cut(a.VerifyHTTPSHost, ":")
		if err := iprotation.ValidateHostname(hostOnly); err != nil {
			return IPRotationOperation{}, invalidIPRotation(err)
		}
	}
	if a.VerificationTimeoutSeconds == 0 {
		a.VerificationTimeoutSeconds = iprotation.DefaultVerificationTimeoutSeconds
	}
	if a.VerificationTimeoutSeconds < iprotation.MinVerificationTimeoutSeconds ||
		a.VerificationTimeoutSeconds > iprotation.MaxVerificationTimeoutSeconds {
		return IPRotationOperation{}, invalidIPRotation(iprotation.ErrInvalidVerificationTimeout)
	}
	if op.SlotKey == "" {
		op.SlotKey = "server:" + op.ServerID
	}
	op.PreviousIP = expected
	op.Status = string(iprotation.StatusAccepted)
	op.ExecutionState = string(iprotation.ExecutionPendingDispatch)
	op.RequestHash = iprotation.RequestHash(op.ServerID, expected, a.Reason)
	// Terminal-only fields can never be present on a new operation.
	op.ResultIP, op.ProviderHTTPStatus, op.ErrorCode, op.Summary, op.FinishedAt = "", 0, "", "", nil
	op.ObservedIP = ""
	op.DispatchedAt, op.VerificationDeadlineAt, op.NextVerificationAt = nil, nil, nil
	op.Verifications = nil
	if op.ID == "" {
		op.ID = "iprop_" + uuid.NewString()
	}
	op.CreatedAt = now
	op.UpdatedAt = now
	return op, nil
}

// CreateIPRotationOperation records a new ACCEPTED operation. The boolean is
// true when idempotency_key matched an earlier identical request and that
// operation is returned instead of a new one.
//
// Errors: ErrIPRotationInFlight when the rotation slot (the Server, or its
// rotation group) already has an in-flight operation;
// ErrIPRotationIdempotencyConflict when the key was used with other parameters;
// ErrIPRotationCurrentIPUnverified / ErrIPRotationStaleCurrentIP when the
// recorded current IP does not permit the request.
//
// The current-IP check runs after the insert, once this operation owns the
// slot. Terminal transitions write the IP state before they release the slot,
// so a request that wins the slot always sees the final IP of the previous
// operation. A rejected operation is deleted: it was never handed to a
// provider.
func (s *MongoStore) CreateIPRotationOperation(ctx context.Context, op IPRotationOperation) (IPRotationOperation, bool, error) {
	op, err := prepareIPRotationOperation(op, time.Now().UTC())
	if err != nil {
		return IPRotationOperation{}, false, err
	}
	if _, err := s.ipRotationOperations().InsertOne(ctx, op); err != nil {
		if !mongo.IsDuplicateKeyError(err) {
			return IPRotationOperation{}, false, err
		}
		var existing IPRotationOperation
		ferr := s.ipRotationOperations().FindOne(ctx, bson.M{"server_id": op.ServerID, "idempotency_key": op.IdempotencyKey}).Decode(&existing)
		switch {
		case ferr == nil:
			if existing.RequestHash != op.RequestHash {
				return IPRotationOperation{}, false, ErrIPRotationIdempotencyConflict
			}
			return existing, true, nil
		case IsNotFound(ferr):
			return IPRotationOperation{}, false, ErrIPRotationInFlight
		default:
			return IPRotationOperation{}, false, ferr
		}
	}

	cur, err := s.GetIPRotationCurrentIP(ctx, op.ServerID)
	if err == nil {
		switch {
		case cur.State != string(iprotation.IPStateConfirmed):
			err = ErrIPRotationCurrentIPUnverified
		case cur.Address != op.PreviousIP:
			err = ErrIPRotationStaleCurrentIP
		}
	}
	if err != nil {
		// Release the slot. Best effort with a detached context so a cancelled
		// request cannot leave a phantom in-flight operation behind.
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = s.ipRotationOperations().DeleteOne(delCtx, bson.M{"id": op.ID, "status": string(iprotation.StatusAccepted)})
		return IPRotationOperation{}, false, err
	}
	return op, false, nil
}

// GetIPRotationOperation returns one operation of a Server, or
// mongo.ErrNoDocuments. The Server scope prevents cross-Server reads by id.
func (s *MongoStore) GetIPRotationOperation(ctx context.Context, serverID, id string) (IPRotationOperation, error) {
	var op IPRotationOperation
	err := s.ipRotationOperations().FindOne(ctx, bson.M{"server_id": serverID, "id": id}).Decode(&op)
	return op, err
}

// ListIPRotationOperations returns a Server's operations, newest first.
func (s *MongoStore) ListIPRotationOperations(ctx context.Context, serverID string, limit int64, pageToken string) ([]IPRotationOperation, string, error) {
	return findPage[IPRotationOperation](ctx, s.ipRotationOperations(), bson.M{"server_id": serverID}, limit, pageToken,
		bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}})
}

// validateIPRotationCompletion checks a completion against the operation's
// current state and returns the sanitised completion. Pure.
func validateIPRotationCompletion(op IPRotationOperation, c IPRotationCompletion) (IPRotationCompletion, error) {
	from := iprotation.Status(op.Status)
	if !iprotation.CanTransition(from, c.To) {
		return c, ErrIPRotationTransition
	}
	if !c.ErrorCode.Valid() {
		return c, invalidIPRotation(iprotation.ErrInvalidResult)
	}
	if c.ExecutionState != "" && !c.ExecutionState.Valid() {
		return c, invalidIPRotation(errors.New("invalid execution_state"))
	}
	if c.ExpectedExecutionState != "" {
		if !c.ExpectedExecutionState.Valid() {
			return c, invalidIPRotation(errors.New("invalid expected_execution_state"))
		}
		if op.ExecutionState != string(c.ExpectedExecutionState) {
			return c, ErrIPRotationTransition
		}
	}
	needsResultIP := false
	for _, s := range TerminalStatusesRequiringResultIP {
		if c.To == s {
			needsResultIP = true
		}
	}
	if needsResultIP {
		ip, err := iprotation.CanonicalIPv4(c.ResultIP)
		if err != nil || ip == op.PreviousIP {
			return c, invalidIPRotation(iprotation.ErrInvalidResult)
		}
		c.ResultIP = ip
	} else if c.ResultIP != "" {
		return c, invalidIPRotation(iprotation.ErrInvalidResult)
	}
	if c.ObservedIP != "" {
		ip, err := iprotation.CanonicalIPv4(c.ObservedIP)
		if err != nil {
			return c, invalidIPRotation(iprotation.ErrInvalidResult)
		}
		c.ObservedIP = ip
	}
	for i := range c.Verifications {
		v := &c.Verifications[i]
		if !iprotation.VerificationKind(v.Kind).Valid() || !iprotation.VerificationState(v.State).Valid() {
			return c, invalidIPRotation(errors.New("invalid verification"))
		}
		v.Detail = iprotation.RedactSummary(v.Detail, c.Secrets...)
	}
	c.Summary = iprotation.RedactSummary(c.Summary, c.Secrets...)
	c.Secrets = nil
	if c.Now.IsZero() {
		c.Now = time.Now().UTC()
	}
	return c, nil
}

// ipRotationStateAfter derives the Server's IP record after a transition.
func ipRotationStateAfter(op IPRotationOperation, c IPRotationCompletion) bson.M {
	set := bson.M{"last_operation_id": op.ID, "updated_at": c.Now}
	switch c.To {
	case iprotation.StatusChanged, iprotation.StatusServiceUnrecovered:
		// The address changed in both cases; only the service check differs.
		set["address"] = c.ResultIP
		set["state"] = string(iprotation.IPStateConfirmed)
		set["observed_at"] = c.Now
	case iprotation.StatusUnchanged, iprotation.StatusFailed:
		// A definite failure never changed the address.
		set["address"] = op.PreviousIP
		set["state"] = string(iprotation.IPStateConfirmed)
		set["observed_at"] = c.Now
	default: // outcome unknown, recovery failed: keep the last address, distrust it
		set["state"] = string(iprotation.IPStateUnverified)
	}
	return set
}

// CompleteIPRotationOperation moves an operation to its next status and keeps
// the Server's current-IP record consistent with it.
//
// The operation update runs first as a compare-and-set on its previous status
// (and expected execution_state, when supplied). Only the winner updates
// ip_rotation_states, so a concurrent loser returning ErrIPRotationTransition
// can never pollute the recorded current IP or overwrite a newer confirmed
// address.
func (s *MongoStore) CompleteIPRotationOperation(ctx context.Context, c IPRotationCompletion) (IPRotationOperation, error) {
	op, err := s.GetIPRotationOperation(ctx, c.ServerID, c.OperationID)
	if err != nil {
		return IPRotationOperation{}, err
	}
	c, err = validateIPRotationCompletion(op, c)
	if err != nil {
		return IPRotationOperation{}, err
	}
	set := bson.M{
		"status":               string(c.To),
		"provider_http_status": c.ProviderHTTPStatus,
		"error_code":           string(c.ErrorCode),
		"summary":              c.Summary,
		"updated_at":           c.Now,
	}
	if c.ResultIP != "" {
		set["result_ip"] = c.ResultIP
	}
	if c.ObservedIP != "" {
		set["observed_ip"] = c.ObservedIP
	}
	if c.Verifications != nil {
		set["verifications"] = c.Verifications
	}
	if c.ExecutionState != "" {
		set["execution_state"] = string(c.ExecutionState)
	}
	if c.To.IsTerminal() {
		set["finished_at"] = c.Now
		// A finished operation is never claimable again.
		set["execution_state"] = string(iprotation.ExecutionFinished)
		set["next_verification_at"] = nil
	}
	filter := bson.M{"id": op.ID, "server_id": op.ServerID, "status": op.Status}
	if c.ExpectedExecutionState != "" {
		filter["execution_state"] = string(c.ExpectedExecutionState)
	}
	var updated IPRotationOperation
	err = s.ipRotationOperations().FindOneAndUpdate(ctx,
		filter,
		bson.M{"$set": set},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if IsNotFound(err) {
		return IPRotationOperation{}, ErrIPRotationTransition
	}
	if err != nil {
		return IPRotationOperation{}, err
	}
	stateCtx := ctx
	if stateCtx.Err() != nil {
		var cancel context.CancelFunc
		stateCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	if _, err := s.ipRotationStates().UpdateOne(stateCtx, bson.M{"server_id": op.ServerID},
		bson.M{"$set": ipRotationStateAfter(op, c)},
		options.UpdateOne().SetUpsert(true),
	); err != nil {
		return updated, err
	}
	return updated, nil
}

// ScrubLegacyIPRotationSecrets removes authorization material that configs
// written before ADR-0006 may still hold: the inline `credential` field and any
// endpoint_url that carries userinfo, a query, a fragment or a token-like path.
// A scrubbed config is disabled and its revision is bumped, so rotation stays
// off until an administrator re-enters a clean endpoint and a credential_ref,
// and operations authorized under the old revision cannot execute. Documents
// that are already clean are left untouched. It returns the number of configs
// scrubbed and is safe to run on every start.
func (s *MongoStore) ScrubLegacyIPRotationSecrets(ctx context.Context) (int, error) {
	cur, err := s.ipRotationConfigs().Find(ctx, bson.M{"$or": bson.A{
		bson.M{"credential": bson.M{"$exists": true}},
		bson.M{"endpoint_url": bson.M{"$exists": true}},
	}})
	if err != nil {
		return 0, err
	}
	var docs []struct {
		ServerID    string  `bson:"server_id"`
		Revision    uint64  `bson:"revision"`
		EndpointURL string  `bson:"endpoint_url"`
		Credential  *string `bson:"credential"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return 0, err
	}
	scrubbed := 0
	for _, d := range docs {
		unset := bson.M{}
		if d.Credential != nil {
			unset["credential"] = ""
		}
		if d.EndpointURL != "" {
			if _, err := iprotation.ValidateStoredEndpoint(d.EndpointURL); err != nil {
				unset["endpoint_url"] = ""
				unset["endpoint_host"] = ""
			}
		}
		if len(unset) == 0 {
			continue
		}
		res, err := s.ipRotationConfigs().UpdateOne(ctx,
			bson.M{"server_id": d.ServerID, "revision": d.Revision},
			bson.M{
				"$unset": unset,
				"$set":   bson.M{"enabled": false, "updated_at": time.Now().UTC()},
				"$inc":   bson.M{"revision": 1},
			})
		if err != nil {
			return scrubbed, err
		}
		scrubbed += int(res.ModifiedCount)
	}
	return scrubbed, nil
}
