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
	ipRotationIdxOpInFlight       = "uniq_inflight_per_server"
	ipRotationIdxOpServerCreated  = "server_created_desc"
	ipRotationCollectionConfigs   = "ip_rotation_configs"
	ipRotationCollectionStates    = "ip_rotation_states"
	ipRotationCollectionOperation = "ip_rotation_operations"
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
}

// EndpointConfigured reports whether an endpoint URL is stored.
func (c IPRotationConfig) EndpointConfigured() bool { return c.EndpointURL != "" }

// CredentialConfigured reports whether a credential reference is set.
func (c IPRotationConfig) CredentialConfigured() bool { return c.CredentialRef != "" }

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
}

// IPRotationOperation is the redacted history record of one rotation attempt.
// It holds no endpoint, credential, request body or raw provider response.
type IPRotationOperation struct {
	ID             string `bson:"id" json:"id"`
	ServerID       string `bson:"server_id" json:"server_id"`
	IdempotencyKey string `bson:"idempotency_key" json:"idempotency_key"`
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
}

// IPRotationCompletion describes a status transition to apply to an operation.
type IPRotationCompletion struct {
	OperationID string
	ServerID    string
	To          iprotation.Status
	// ResultIP is required for StatusChanged and forbidden otherwise.
	ResultIP           string
	ProviderHTTPStatus uint32
	ErrorCode          iprotation.ErrorCode
	// Summary is redacted and capped again before it is stored.
	Summary string
	// Secrets are scrubbed from Summary in addition to the generic rules.
	Secrets []string
	Now     time.Time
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
//   - at most one operation per Server is in flight (accepted or outcome
//     unknown), which serialises rotations per Server and keeps an unresolved
//     unknown outcome from being overtaken by a new attempt.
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
			Keys: bson.D{{Key: "server_id", Value: 1}},
			Options: options.Index().
				SetUnique(true).
				SetName(ipRotationIdxOpInFlight).
				SetPartialFilterExpression(bson.M{"status": bson.M{"$in": ipRotationInFlightStatuses()}}),
		},
		{
			Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "created_at", Value: -1}},
			Options: options.Index().SetName(ipRotationIdxOpServerCreated),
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

// EnsureIPRotationIndexes creates the indexes of the ip_rotation_* collections.
func (s *MongoStore) EnsureIPRotationIndexes(ctx context.Context) error {
	for _, set := range []struct {
		coll    *mongo.Collection
		indexes []mongo.IndexModel
	}{
		{s.ipRotationConfigs(), ipRotationConfigIndexes()},
		{s.ipRotationStates(), ipRotationStateIndexes()},
		{s.ipRotationOperations(), ipRotationOperationIndexes()},
	} {
		if _, err := set.coll.Indexes().CreateMany(ctx, set.indexes); err != nil {
			return err
		}
	}
	return nil
}

func invalidIPRotation(errs ...error) error {
	return errors.Join(append([]error{ErrIPRotationInvalidRequest}, errs...)...)
}

func (s *MongoStore) serverExists(ctx context.Context, serverID string) (bool, error) {
	n, err := s.servers().CountDocuments(ctx, bson.M{"id": serverID}, options.Count().SetLimit(1))
	return n > 0, err
}

// GetIPRotationConfig returns the Server's config, or mongo.ErrNoDocuments.
func (s *MongoStore) GetIPRotationConfig(ctx context.Context, serverID string) (IPRotationConfig, error) {
	var cfg IPRotationConfig
	err := s.ipRotationConfigs().FindOne(ctx, bson.M{"server_id": serverID}).Decode(&cfg)
	return cfg, err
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
		return IPRotationConfig{}, err
	}
	if res.MatchedCount == 0 {
		return IPRotationConfig{}, ErrIPRotationConfigConflict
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
	if iprotation.Trigger(a.Trigger) != iprotation.TriggerManual {
		return IPRotationOperation{}, invalidIPRotation(errors.New("only the manual trigger is supported"))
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
	op.PreviousIP = expected
	op.Status = string(iprotation.StatusAccepted)
	op.RequestHash = iprotation.RequestHash(op.ServerID, expected, a.Reason)
	// Terminal-only fields can never be present on a new operation.
	op.ResultIP, op.ProviderHTTPStatus, op.ErrorCode, op.Summary, op.FinishedAt = "", 0, "", "", nil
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
// Errors: ErrIPRotationInFlight when the Server already has an in-flight
// operation; ErrIPRotationIdempotencyConflict when the key was used with other
// parameters; ErrIPRotationCurrentIPUnverified / ErrIPRotationStaleCurrentIP
// when the recorded current IP does not permit the request.
//
// The current-IP check runs after the insert, once this operation owns the
// Server's in-flight slot. Terminal transitions write the IP state before they
// release the slot, so a request that wins the slot always sees the final IP
// of the previous operation. A rejected operation is deleted: it was never
// handed to a provider.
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
	if c.To == iprotation.StatusChanged {
		ip, err := iprotation.CanonicalIPv4(c.ResultIP)
		if err != nil || ip == op.PreviousIP {
			return c, invalidIPRotation(iprotation.ErrInvalidResult)
		}
		c.ResultIP = ip
	} else if c.ResultIP != "" {
		return c, invalidIPRotation(iprotation.ErrInvalidResult)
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
	case iprotation.StatusChanged:
		set["address"] = c.ResultIP
		set["state"] = string(iprotation.IPStateConfirmed)
		set["observed_at"] = c.Now
	case iprotation.StatusUnchanged:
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
// Ordering matters: the IP record is written first and the operation is moved
// second, because moving a terminal status releases the Server's in-flight
// slot. A crash in between leaves the IP record ahead of an operation that is
// still in flight, which the single resolving worker repeats idempotently.
// The operation update is a compare-and-set on its previous status; losing it
// returns ErrIPRotationTransition.
func (s *MongoStore) CompleteIPRotationOperation(ctx context.Context, c IPRotationCompletion) (IPRotationOperation, error) {
	op, err := s.GetIPRotationOperation(ctx, c.ServerID, c.OperationID)
	if err != nil {
		return IPRotationOperation{}, err
	}
	c, err = validateIPRotationCompletion(op, c)
	if err != nil {
		return IPRotationOperation{}, err
	}
	if _, err := s.ipRotationStates().UpdateOne(ctx, bson.M{"server_id": op.ServerID},
		bson.M{"$set": ipRotationStateAfter(op, c)},
		options.UpdateOne().SetUpsert(true),
	); err != nil {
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
	if c.To.IsTerminal() {
		set["finished_at"] = c.Now
	}
	var updated IPRotationOperation
	err = s.ipRotationOperations().FindOneAndUpdate(ctx,
		bson.M{"id": op.ID, "server_id": op.ServerID, "status": op.Status},
		bson.M{"$set": set},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if IsNotFound(err) {
		return IPRotationOperation{}, ErrIPRotationTransition
	}
	return updated, err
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
