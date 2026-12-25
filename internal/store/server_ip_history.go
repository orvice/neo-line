package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// DDNS IP tracking keeps a per-Server observation of the address set published
// by one DDNS hostname. It is read-only with respect to servers: it never
// changes a Server, its monitors, its health status, or its addresses on the
// cloud. Three independent collections back it so no existing document shape
// changes:
//
//   - server_ip_trackers: one document per Server holding the tracking
//     configuration, the last valid observation, and the sampling lease.
//   - server_ip_history: append-only change log with a retention TTL index.
//   - server_ip_refresh_grants: per-MCP-token authorization for the
//     refresh_server_ip MCP tool.
const (
	// DefaultIPHistoryRetentionDays is the default retention of the
	// server_ip_history collection, enforced by a MongoDB TTL index on
	// observed_at. It can be overridden through runtime configuration.
	DefaultIPHistoryRetentionDays = 365

	// DefaultServerIPIntervalSeconds is the base sampling period used when a
	// tracker does not set one. The sampler additionally follows the observed
	// DNS TTL; the explicit interval bounds that schedule.
	DefaultServerIPIntervalSeconds uint32 = 300
	// MinServerIPIntervalSeconds rejects sampling configurations that would
	// query DNS more than once per minute.
	MinServerIPIntervalSeconds uint32 = 60
	// MaxServerIPIntervalSeconds caps the configured base period at one day.
	MaxServerIPIntervalSeconds uint32 = 86400

	ipHistorySecondsPerDay      = 24 * 60 * 60
	serverIPHistoryTTLIndexName = "ttl_observed_at"
)

// ServerIPObservationHealth is the outcome of the most recent DDNS observation.
// It never describes the Server's own health status.
type ServerIPObservationHealth string

const (
	ServerIPObservationHealthUnknown ServerIPObservationHealth = "Unknown"
	ServerIPObservationHealthHealthy ServerIPObservationHealth = "Healthy"
	ServerIPObservationHealthError   ServerIPObservationHealth = "Error"
)

// ChangeSource explains what recorded a history entry. Sampling carries no
// external evidence, so sampled entries are recorded as ChangeSourceUnknown.
type ChangeSource string

const (
	ChangeSourceUnknown ChangeSource = "Unknown"
)

var (
	// ErrInvalidDDNSHost is returned when a DDNS host is empty, an IP literal,
	// or not a syntactically valid hostname.
	ErrInvalidDDNSHost = errors.New("invalid ddns_host")
	// ErrInvalidServerIPInterval is returned when interval_seconds is outside
	// the supported sampling range.
	ErrInvalidServerIPInterval = errors.New("invalid interval_seconds")
	// ErrInvalidServerIPAddress is returned when an observed address is not a
	// valid IP of the expected address family.
	ErrInvalidServerIPAddress = errors.New("invalid ip address")
	// ErrServerIPObservationEmpty rejects a successful observation that
	// resolved no address at all. Treating it as success would wipe the last
	// valid address set, so callers must report it as a failure instead.
	ErrServerIPObservationEmpty = errors.New("successful observation carries no address")
	// ErrServerIPTrackerLeaseConflict is returned when the tracker lease is
	// held by another owner or the CAS version no longer matches.
	ErrServerIPTrackerLeaseConflict = errors.New("server ip tracker lease conflict")
	// ErrMcpTokenNotFound is returned when a refresh grant targets a token that
	// does not exist.
	ErrMcpTokenNotFound = errors.New("mcp token not found")
)

// ServerIPTracker is the per-Server DDNS tracking configuration together with
// the last valid observation. Exactly one tracker exists per Server, enforced by
// a unique index on server_id.
//
// IPv4Addresses and IPv6Addresses always hold the last valid observation: a
// failed observation updates Health, ConsecutiveFailures, LastError and
// LastObservedAt only, and never clears them.
type ServerIPTracker struct {
	ServerID        string `bson:"server_id" json:"server_id"`
	DDNSHost        string `bson:"ddns_host" json:"ddns_host"`
	Enabled         bool   `bson:"enabled" json:"enabled"`
	IntervalSeconds uint32 `bson:"interval_seconds" json:"interval_seconds"`

	IPv4Addresses []string                  `bson:"ipv4_addresses,omitempty" json:"ipv4_addresses,omitempty"`
	IPv6Addresses []string                  `bson:"ipv6_addresses,omitempty" json:"ipv6_addresses,omitempty"`
	Health        ServerIPObservationHealth `bson:"health" json:"health"`
	// ConsecutiveFailures resets to 0 on the first successful observation.
	ConsecutiveFailures uint32    `bson:"consecutive_failures" json:"consecutive_failures"`
	LastError           string    `bson:"last_error,omitempty" json:"last_error,omitempty"`
	LastObservedAt      time.Time `bson:"last_observed_at,omitempty" json:"last_observed_at,omitempty"`
	LastSuccessAt       time.Time `bson:"last_success_at,omitempty" json:"last_success_at,omitempty"`
	LastTTLSeconds      uint32    `bson:"last_ttl_seconds,omitempty" json:"last_ttl_seconds,omitempty"`
	NextSampleAt        time.Time `bson:"next_sample_at,omitempty" json:"next_sample_at,omitempty"`

	// LeaseOwner / LeaseExpiresAt form the multi-replica sampling lease, and
	// Version is the CAS token every state commit must present.
	LeaseOwner     string     `bson:"lease_owner,omitempty" json:"-"`
	LeaseExpiresAt *time.Time `bson:"lease_expires_at,omitempty" json:"-"`
	Version        uint32     `bson:"version" json:"-"`

	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

// HasLastValidAddresses reports whether the tracker carries a last valid
// observation. It is true even when the latest attempt failed.
func (t ServerIPTracker) HasLastValidAddresses() bool {
	return len(t.IPv4Addresses) > 0 || len(t.IPv6Addresses) > 0
}

// ServerIPHistoryEntry is one recorded change of the tracked address set. Rows
// are only appended when the normalized set is first established or actually
// changes, so repeated identical samples never grow the collection.
type ServerIPHistoryEntry struct {
	ID           string       `bson:"id" json:"id"`
	ServerID     string       `bson:"server_id" json:"server_id"`
	DDNSHost     string       `bson:"ddns_host" json:"ddns_host"`
	PreviousIPv4 []string     `bson:"previous_ipv4,omitempty" json:"previous_ipv4,omitempty"`
	PreviousIPv6 []string     `bson:"previous_ipv6,omitempty" json:"previous_ipv6,omitempty"`
	CurrentIPv4  []string     `bson:"current_ipv4,omitempty" json:"current_ipv4,omitempty"`
	CurrentIPv6  []string     `bson:"current_ipv6,omitempty" json:"current_ipv6,omitempty"`
	TTLSeconds   uint32       `bson:"ttl_seconds,omitempty" json:"ttl_seconds,omitempty"`
	ObservedAt   time.Time    `bson:"observed_at" json:"observed_at"`
	ChangeSource ChangeSource `bson:"change_source" json:"change_source"`
	// OperationID is reserved for read-only correlation with a future server IP
	// rotation operation. Sampling writes it empty and no client may set it.
	OperationID string `bson:"operation_id,omitempty" json:"operation_id,omitempty"`
}

// ServerIPRefreshGrant authorizes one MCP token to call the refresh_server_ip
// MCP tool. Read-only MCP callers never inherit this grant.
type ServerIPRefreshGrant struct {
	McpTokenID   string    `bson:"mcp_token_id" json:"mcp_token_id"`
	McpTokenName string    `bson:"mcp_token_name" json:"mcp_token_name"`
	GrantedBy    string    `bson:"granted_by,omitempty" json:"granted_by,omitempty"`
	CreatedAt    time.Time `bson:"created_at" json:"created_at"`
}

// ServerIPTrackerUpsert replaces a tracker's whole configuration.
type ServerIPTrackerUpsert struct {
	ServerID        string
	DDNSHost        string
	Enabled         bool
	IntervalSeconds uint32
}

// ServerIPTrackerClaimParams identifies one sampling or manual-refresh attempt
// asking for the exclusive per-Server lease.
type ServerIPTrackerClaimParams struct {
	ServerID     string
	Owner        string
	Now          time.Time
	LeaseExpires time.Time
	// ForceManual ignores enabled and next_sample_at so an admin refresh works
	// on a paused tracker. It still requires an idle or expired lease.
	ForceManual bool
}

// ServerIPObservationCommit is one atomic commit of a sampling or manual
// refresh attempt. Success carries the resolved address set; failure carries
// only an error summary and never touches the last valid addresses.
type ServerIPObservationCommit struct {
	ServerID        string
	LeaseOwner      string
	ExpectedVersion uint32
	Now             time.Time
	NextSampleAt    time.Time
	Success         bool
	IPv4            []string
	IPv6            []string
	TTLSeconds      uint32
	ErrorSummary    string
}

// ServerIPObservationResult is the committed tracker plus the history entry the
// commit appended, when the address set actually changed.
type ServerIPObservationResult struct {
	Tracker      ServerIPTracker
	Changed      bool
	HistoryEntry *ServerIPHistoryEntry
}

// ServerIPHistoryListParams filters one page of the change history.
type ServerIPHistoryListParams struct {
	ServerID    string
	OperationID string
	Limit       int64
	PageToken   string
}

// ServerIPHistoryStore is the narrow persistence contract for DDNS IP tracking.
// It is deliberately not part of Store so unrelated backends, storetest.Memory
// and the status-page wiring need no changes; only MongoStore implements it.
type ServerIPHistoryStore interface {
	GetServerIPTracker(ctx context.Context, serverID string) (ServerIPTracker, error)
	UpsertServerIPTracker(ctx context.Context, p ServerIPTrackerUpsert) (ServerIPTracker, error)
	DeleteServerIPTracker(ctx context.Context, serverID string) error
	ListServerIPHistory(ctx context.Context, p ServerIPHistoryListParams) ([]ServerIPHistoryEntry, string, error)
	FindDueServerIPTrackers(ctx context.Context, now time.Time, limit int64) ([]ServerIPTracker, error)
	TryClaimServerIPTrackerLease(ctx context.Context, p ServerIPTrackerClaimParams) (ServerIPTracker, error)
	CommitServerIPObservation(ctx context.Context, c ServerIPObservationCommit) (ServerIPObservationResult, error)
	ListServerIPRefreshGrants(ctx context.Context) ([]ServerIPRefreshGrant, error)
	GrantServerIPRefresh(ctx context.Context, mcpTokenID, grantedBy string) (ServerIPRefreshGrant, error)
	RevokeServerIPRefresh(ctx context.Context, mcpTokenID string) error
	HasServerIPRefreshGrant(ctx context.Context, mcpTokenID string) (bool, error)
	DeleteExpiredServerIPHistory(ctx context.Context, cutoff time.Time) (int64, error)
}

var _ ServerIPHistoryStore = (*MongoStore)(nil)

// ServerIPHistoryStoreOf returns the DDNS IP tracking store behind st, looking
// through the status-view invalidation wrapper. Callers that hold a plain
// Store (the Connect API does) use it to reach the narrow interface without
// widening Store itself.
func ServerIPHistoryStoreOf(st Store) (ServerIPHistoryStore, bool) {
	if ip, ok := st.(ServerIPHistoryStore); ok {
		return ip, true
	}
	if f, ok := st.(interface{ ServerIPHistory() ServerIPHistoryStore }); ok {
		if ip := f.ServerIPHistory(); ip != nil {
			return ip, true
		}
	}
	return nil, false
}

// NormalizeDDNSHost validates and canonicalizes a DDNS hostname. The value is
// lowercased, one trailing dot is stripped, and bare IPv4/IPv6 literals are
// rejected: the tracker follows a name, never an address. Every label must be
// 1-63 characters of [a-z0-9-] and must not start or end with a hyphen, and the
// name must have at least two labels so a public DDNS host is required.
func NormalizeDDNSHost(host string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(host))
	normalized = strings.TrimSuffix(normalized, ".")
	if normalized == "" {
		return "", fmt.Errorf("%w: host is required", ErrInvalidDDNSHost)
	}
	if strings.ContainsAny(normalized, "[]") || net.ParseIP(normalized) != nil {
		return "", fmt.Errorf("%w: %q is an IP address, not a DDNS hostname", ErrInvalidDDNSHost, host)
	}
	if len(normalized) > 253 {
		return "", fmt.Errorf("%w: host is longer than 253 characters", ErrInvalidDDNSHost)
	}
	labels := strings.Split(normalized, ".")
	if len(labels) < 2 {
		return "", fmt.Errorf("%w: %q must be a fully qualified DDNS hostname", ErrInvalidDDNSHost, host)
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return "", fmt.Errorf("%w: %q has an empty or over-long label", ErrInvalidDDNSHost, host)
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("%w: %q has a label starting or ending with a hyphen", ErrInvalidDDNSHost, host)
		}
		for _, r := range label {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
				continue
			}
			return "", fmt.Errorf("%w: %q contains the invalid character %q", ErrInvalidDDNSHost, host, r)
		}
	}
	return normalized, nil
}

// ResolveIPHistoryRetentionDays returns the effective history retention. Zero
// and negative values fall back to DefaultIPHistoryRetentionDays.
func ResolveIPHistoryRetentionDays(days int) int {
	if days <= 0 {
		return DefaultIPHistoryRetentionDays
	}
	return days
}

// ServerIPHistoryRetentionCutoff is the oldest observed_at a history row may
// carry: everything strictly before it is expired. It matches the TTL index
// window so the explicit cleanup helper and MongoDB expiry agree.
func ServerIPHistoryRetentionCutoff(now time.Time, retentionDays int) time.Time {
	days := ResolveIPHistoryRetentionDays(retentionDays)
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}

// serverIPHistoryTTLIndexModel is the retention index for server_ip_history.
// MongoDB deletes rows this many seconds after observed_at.
func serverIPHistoryTTLIndexModel(retentionDays int) mongo.IndexModel {
	days := ResolveIPHistoryRetentionDays(retentionDays)
	seconds := int32(days * ipHistorySecondsPerDay)
	return mongo.IndexModel{
		Keys: bson.D{{Key: "observed_at", Value: 1}},
		Options: options.Index().
			SetName(serverIPHistoryTTLIndexName).
			SetExpireAfterSeconds(seconds),
	}
}

// normalizeServerIPTrackerUpsert validates one tracker configuration and
// applies defaults. It is pure so the API layer can reuse it.
func normalizeServerIPTrackerUpsert(p ServerIPTrackerUpsert) (ServerIPTrackerUpsert, error) {
	if strings.TrimSpace(p.ServerID) == "" {
		return ServerIPTrackerUpsert{}, fmt.Errorf("%w: server_id is required", ErrInvalidServerIDs)
	}
	host, err := NormalizeDDNSHost(p.DDNSHost)
	if err != nil {
		return ServerIPTrackerUpsert{}, err
	}
	p.DDNSHost = host
	if p.IntervalSeconds == 0 {
		p.IntervalSeconds = DefaultServerIPIntervalSeconds
	}
	if p.IntervalSeconds < MinServerIPIntervalSeconds || p.IntervalSeconds > MaxServerIPIntervalSeconds {
		return ServerIPTrackerUpsert{}, fmt.Errorf("%w: must be between %d and %d seconds",
			ErrInvalidServerIPInterval, MinServerIPIntervalSeconds, MaxServerIPIntervalSeconds)
	}
	return p, nil
}

// normalizeServerIPAddressSet validates one address family, drops duplicates,
// and returns a sorted set so the same addresses in a different order never
// look like a change.
func normalizeServerIPAddressSet(addresses []string, wantIPv4 bool) ([]string, error) {
	out := make([]string, 0, len(addresses))
	seen := make(map[string]struct{}, len(addresses))
	for _, raw := range addresses {
		trimmed := strings.TrimSpace(raw)
		ip := net.ParseIP(trimmed)
		if ip == nil {
			return nil, fmt.Errorf("%w: %q is not an IP address", ErrInvalidServerIPAddress, raw)
		}
		isIPv4 := ip.To4() != nil
		if isIPv4 != wantIPv4 {
			family := "IPv6"
			if wantIPv4 {
				family = "IPv4"
			}
			return nil, fmt.Errorf("%w: %q is not an %s address", ErrInvalidServerIPAddress, raw, family)
		}
		canonical := ip.String()
		if isIPv4 {
			canonical = ip.To4().String()
		}
		if _, ok := seen[canonical]; ok {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	slices.Sort(out)
	return out, nil
}

// sameServerIPAddressSet compares two already-normalized sets.
func sameServerIPAddressSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	return slices.Equal(a, b)
}

// nextServerIPTracker applies one observation to the tracker state. It is the
// single source of truth for change detection and for the rule that a failed
// observation never touches the last valid addresses. Version and lease
// ownership are handled by the caller, which owns the atomic update.
func nextServerIPTracker(existing ServerIPTracker, c ServerIPObservationCommit) (ServerIPTracker, *ServerIPHistoryEntry, error) {
	next := existing
	next.LastObservedAt = c.Now
	next.NextSampleAt = c.NextSampleAt
	next.UpdatedAt = c.Now

	if !c.Success {
		next.Health = ServerIPObservationHealthError
		next.ConsecutiveFailures = existing.ConsecutiveFailures + 1
		next.LastError = strings.TrimSpace(c.ErrorSummary)
		// Deliberately untouched: IPv4Addresses, IPv6Addresses, LastSuccessAt,
		// LastTTLSeconds. A failure must never erase the last valid observation.
		return next, nil, nil
	}

	ipv4, err := normalizeServerIPAddressSet(c.IPv4, true)
	if err != nil {
		return ServerIPTracker{}, nil, err
	}
	ipv6, err := normalizeServerIPAddressSet(c.IPv6, false)
	if err != nil {
		return ServerIPTracker{}, nil, err
	}
	if len(ipv4) == 0 && len(ipv6) == 0 {
		return ServerIPTracker{}, nil, ErrServerIPObservationEmpty
	}

	changed := !sameServerIPAddressSet(existing.IPv4Addresses, ipv4) ||
		!sameServerIPAddressSet(existing.IPv6Addresses, ipv6)

	next.IPv4Addresses = ipv4
	next.IPv6Addresses = ipv6
	next.Health = ServerIPObservationHealthHealthy
	next.ConsecutiveFailures = 0
	next.LastError = ""
	next.LastSuccessAt = c.Now
	next.LastTTLSeconds = c.TTLSeconds

	if !changed {
		return next, nil, nil
	}
	entry := &ServerIPHistoryEntry{
		ID:           "siph_" + uuid.NewString(),
		ServerID:     existing.ServerID,
		DDNSHost:     existing.DDNSHost,
		PreviousIPv4: slices.Clone(existing.IPv4Addresses),
		PreviousIPv6: slices.Clone(existing.IPv6Addresses),
		CurrentIPv4:  slices.Clone(ipv4),
		CurrentIPv6:  slices.Clone(ipv6),
		TTLSeconds:   c.TTLSeconds,
		ObservedAt:   c.Now,
		ChangeSource: ChangeSourceUnknown,
	}
	return next, entry, nil
}

// serverIPTrackerClaimable reports whether this tracker's lease may be taken
// now. Background sampling additionally requires an enabled tracker whose next
// sample is due; a manual refresh only needs an idle or expired lease.
func serverIPTrackerClaimable(t ServerIPTracker, now time.Time, forceManual bool) bool {
	if t.ServerID == "" || t.DDNSHost == "" {
		return false
	}
	if !forceManual {
		if !t.Enabled {
			return false
		}
		if !t.NextSampleAt.IsZero() && t.NextSampleAt.After(now) {
			return false
		}
	}
	if t.LeaseOwner != "" && t.LeaseExpiresAt != nil && t.LeaseExpiresAt.After(now) {
		return false
	}
	return true
}

// serverIPTrackerClaimFilter is the MongoDB filter matching a claimable tracker.
// It must stay in sync with serverIPTrackerClaimable.
func serverIPTrackerClaimFilter(serverID string, now time.Time, forceManual bool) bson.M {
	filter := bson.M{
		"server_id": serverID,
		"ddns_host": bson.M{"$ne": ""},
		"$or": []bson.M{
			{"lease_owner": bson.M{"$in": []any{"", nil}}},
			{"lease_expires_at": nil},
			{"lease_expires_at": bson.M{"$lte": now}},
		},
	}
	if !forceManual {
		filter["enabled"] = true
		filter["$and"] = []bson.M{
			{"$or": []bson.M{
				{"next_sample_at": bson.M{"$exists": false}},
				{"next_sample_at": nil},
				{"next_sample_at": bson.M{"$lte": now}},
			}},
		}
	}
	return filter
}

// GetServerIPTracker returns the tracker of one Server.
func (s *MongoStore) GetServerIPTracker(ctx context.Context, serverID string) (ServerIPTracker, error) {
	var tracker ServerIPTracker
	err := s.serverIPTrackers().FindOne(ctx, bson.M{"server_id": serverID}).Decode(&tracker)
	return tracker, err
}

// UpsertServerIPTracker creates or replaces a tracker's configuration. Changing
// ddns_host discards the previously observed addresses because they describe a
// different host, and every save re-arms the sampler immediately.
func (s *MongoStore) UpsertServerIPTracker(ctx context.Context, p ServerIPTrackerUpsert) (ServerIPTracker, error) {
	normalized, err := normalizeServerIPTrackerUpsert(p)
	if err != nil {
		return ServerIPTracker{}, err
	}
	if _, err := s.GetServer(ctx, normalized.ServerID); err != nil {
		return ServerIPTracker{}, err
	}
	existing, err := s.GetServerIPTracker(ctx, normalized.ServerID)
	if err != nil && !IsNotFound(err) {
		return ServerIPTracker{}, err
	}
	now := time.Now().UTC()

	tracker := existing
	if IsNotFound(err) {
		tracker = ServerIPTracker{
			ServerID:     normalized.ServerID,
			Health:       ServerIPObservationHealthUnknown,
			NextSampleAt: now,
			CreatedAt:    now,
			Version:      1,
		}
	}
	if existing.DDNSHost != "" && existing.DDNSHost != normalized.DDNSHost {
		// A different host invalidates the observation: those addresses belong
		// to the previous name and must not be reported as this one's.
		tracker.IPv4Addresses = nil
		tracker.IPv6Addresses = nil
		tracker.Health = ServerIPObservationHealthUnknown
		tracker.ConsecutiveFailures = 0
		tracker.LastError = ""
		tracker.LastSuccessAt = time.Time{}
		tracker.LastObservedAt = time.Time{}
		tracker.LastTTLSeconds = 0
	}
	tracker.DDNSHost = normalized.DDNSHost
	tracker.Enabled = normalized.Enabled
	tracker.IntervalSeconds = normalized.IntervalSeconds
	// Saving re-arms the sampler so the next background run picks it up.
	tracker.NextSampleAt = now
	tracker.UpdatedAt = now
	if tracker.Health == "" {
		tracker.Health = ServerIPObservationHealthUnknown
	}

	if IsNotFound(err) {
		if _, insertErr := s.serverIPTrackers().InsertOne(ctx, tracker); insertErr != nil {
			if mongo.IsDuplicateKeyError(insertErr) {
				return ServerIPTracker{}, ErrServerIPTrackerLeaseConflict
			}
			return ServerIPTracker{}, insertErr
		}
		return tracker, nil
	}

	set := bson.M{
		"ddns_host":        tracker.DDNSHost,
		"enabled":          tracker.Enabled,
		"interval_seconds": tracker.IntervalSeconds,
		"health":           tracker.Health,
		"next_sample_at":   tracker.NextSampleAt,
		"updated_at":       tracker.UpdatedAt,
		// Release any in-flight observation's lease: the version bump below
		// already blocks its CAS, so keeping the lease would only delay the new
		// configuration's first sample by up to LeaseDuration.
		"lease_owner":      "",
		"lease_expires_at": nil,
	}
	if existing.DDNSHost != normalized.DDNSHost {
		set["ipv4_addresses"] = nil
		set["ipv6_addresses"] = nil
		set["consecutive_failures"] = 0
		set["last_error"] = ""
		set["last_success_at"] = nil
		set["last_observed_at"] = nil
		set["last_ttl_seconds"] = 0
	}
	res := s.serverIPTrackers().FindOneAndUpdate(ctx,
		bson.M{"server_id": normalized.ServerID},
		// The version bump invalidates any in-flight observation: its CAS
		// commit no longer matches, so a sample that started before this
		// configuration change cannot write results for the previous host.
		//
		// The lease is cleared in the same write. Because version already
		// advanced, the previous owner's CAS can never succeed, so releasing the
		// lease here is safe and lets the new configuration sample immediately
		// instead of waiting up to LeaseDuration for the stale lease to expire.
		bson.M{
			"$set": set,
			"$inc": bson.M{"version": 1},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	)
	var updated ServerIPTracker
	if err := res.Decode(&updated); err != nil {
		return ServerIPTracker{}, err
	}
	return updated, nil
}

// DeleteServerIPTracker stops tracking one Server. Recorded history is kept
// until it expires; deleting the Server removes both.
func (s *MongoStore) DeleteServerIPTracker(ctx context.Context, serverID string) error {
	res, err := s.serverIPTrackers().DeleteOne(ctx, bson.M{"server_id": serverID})
	if err != nil {
		return err
	}
	if res.DeletedCount == 0 {
		return mongo.ErrNoDocuments
	}
	return nil
}

// ListServerIPHistory returns one page of change history, newest first, with an
// optional operation_id filter.
func (s *MongoStore) ListServerIPHistory(ctx context.Context, p ServerIPHistoryListParams) ([]ServerIPHistoryEntry, string, error) {
	if p.ServerID == "" {
		return nil, "", ErrInvalidServerIDs
	}
	filter := bson.M{"server_id": p.ServerID}
	if p.OperationID != "" {
		filter["operation_id"] = p.OperationID
	}
	return findPage[ServerIPHistoryEntry](ctx, s.serverIPHistory(), filter, p.Limit, p.PageToken,
		bson.D{{Key: "observed_at", Value: -1}, {Key: "id", Value: -1}})
}

// FindDueServerIPTrackers returns enabled trackers whose next sample is due and
// whose lease is free, oldest due first.
func (s *MongoStore) FindDueServerIPTrackers(ctx context.Context, now time.Time, limit int64) ([]ServerIPTracker, error) {
	if limit <= 0 {
		limit = 20
	}
	filter := bson.M{
		"enabled":   true,
		"ddns_host": bson.M{"$ne": ""},
		"$and": []bson.M{
			{"$or": []bson.M{
				{"next_sample_at": bson.M{"$exists": false}},
				{"next_sample_at": nil},
				{"next_sample_at": bson.M{"$lte": now}},
			}},
			leaseIdleFilter(now),
		},
	}
	cur, err := s.serverIPTrackers().Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "next_sample_at", Value: 1}}).SetLimit(limit),
	)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []ServerIPTracker
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// leaseIdleFilter matches documents whose lease is free or already expired.
func leaseIdleFilter(now time.Time) bson.M {
	return bson.M{"$or": []bson.M{
		{"lease_owner": bson.M{"$in": []any{"", nil}}},
		{"lease_expires_at": nil},
		{"lease_expires_at": bson.M{"$lte": now}},
	}}
}

// TryClaimServerIPTrackerLease atomically takes the per-Server lease so at most
// one replica samples or refreshes one Server at a time. The claim bumps version,
// so a concurrent writer's CAS fails instead of interleaving.
func (s *MongoStore) TryClaimServerIPTrackerLease(ctx context.Context, p ServerIPTrackerClaimParams) (ServerIPTracker, error) {
	if p.ServerID == "" {
		return ServerIPTracker{}, ErrInvalidServerIDs
	}
	if p.Owner == "" {
		return ServerIPTracker{}, fmt.Errorf("%w: lease owner is required", ErrServerIPTrackerLeaseConflict)
	}
	filter := serverIPTrackerClaimFilter(p.ServerID, p.Now, p.ForceManual)
	res := s.serverIPTrackers().FindOneAndUpdate(ctx, filter, bson.M{
		"$set": bson.M{
			"lease_owner":      p.Owner,
			"lease_expires_at": p.LeaseExpires,
			"updated_at":       p.Now,
		},
		"$inc": bson.M{"version": 1},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After))
	var tracker ServerIPTracker
	if err := res.Decode(&tracker); err != nil {
		if IsNotFound(err) {
			return ServerIPTracker{}, ErrServerIPTrackerLeaseConflict
		}
		return ServerIPTracker{}, err
	}
	return tracker, nil
}

// CommitServerIPObservation commits one observation under the caller's lease and
// CAS version, then appends a history entry when the address set changed.
//
// The tracker update is the atomic step and releases the lease; the history
// insert follows it. Ordering matters: if the process dies between the two, the
// tracker still holds the correct current address and only one history row is
// missing. The reverse order could persist a change that never took effect.
func (s *MongoStore) CommitServerIPObservation(ctx context.Context, c ServerIPObservationCommit) (ServerIPObservationResult, error) {
	if c.ServerID == "" {
		return ServerIPObservationResult{}, ErrInvalidServerIDs
	}
	existing, err := s.GetServerIPTracker(ctx, c.ServerID)
	if err != nil {
		return ServerIPObservationResult{}, err
	}
	next, entry, err := nextServerIPTracker(existing, c)
	if err != nil {
		return ServerIPObservationResult{}, err
	}

	set := bson.M{
		"health":               next.Health,
		"consecutive_failures": next.ConsecutiveFailures,
		"last_error":           next.LastError,
		"last_observed_at":     next.LastObservedAt,
		"next_sample_at":       next.NextSampleAt,
		"updated_at":           next.UpdatedAt,
		"lease_owner":          "",
		"lease_expires_at":     nil,
	}
	if c.Success {
		// A failed observation must not reach this branch: the addresses and
		// last_success_at stay untouched on the failure path.
		set["ipv4_addresses"] = next.IPv4Addresses
		set["ipv6_addresses"] = next.IPv6Addresses
		set["last_success_at"] = next.LastSuccessAt
		set["last_ttl_seconds"] = next.LastTTLSeconds
	}

	filter, update := serverIPObservationUpdate(c, set)

	res := s.serverIPTrackers().FindOneAndUpdate(ctx, filter, update,
		options.FindOneAndUpdate().SetReturnDocument(options.After))

	var tracker ServerIPTracker
	if err := res.Decode(&tracker); err != nil {
		if IsNotFound(err) {
			return ServerIPObservationResult{}, ErrServerIPTrackerLeaseConflict
		}
		return ServerIPObservationResult{}, err
	}

	result := ServerIPObservationResult{Tracker: tracker}
	if entry == nil {
		return result, nil
	}
	if _, err := s.serverIPHistory().InsertOne(ctx, entry); err != nil {
		// The current address set is already committed; report the gap instead
		// of pretending the history write happened.
		return result, fmt.Errorf("record server ip history: %w", err)
	}
	result.Changed = true
	result.HistoryEntry = entry
	return result, nil
}

// serverIPObservationUpdate builds the atomic CAS update that commits one
// observation. The filter pins both the lease owner and the version so only the
// replica that holds the current lease can write, and the update releases the
// lease and bumps the version in the same operation.
func serverIPObservationUpdate(c ServerIPObservationCommit, set bson.M) (bson.M, bson.M) {
	filter := bson.M{
		"server_id":   c.ServerID,
		"lease_owner": c.LeaseOwner,
		"version":     c.ExpectedVersion,
	}
	return filter, bson.M{
		"$set": set,
		"$inc": bson.M{"version": 1},
	}
}

// DeleteExpiredServerIPHistory removes history rows older than cutoff. It
// mirrors the TTL index so retention can be enforced or verified explicitly.
func (s *MongoStore) DeleteExpiredServerIPHistory(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.serverIPHistory().DeleteMany(ctx, bson.M{"observed_at": bson.M{"$lt": cutoff}})
	if err != nil {
		return 0, err
	}
	return res.DeletedCount, nil
}

// ListServerIPRefreshGrants returns every refresh grant, newest first.
func (s *MongoStore) ListServerIPRefreshGrants(ctx context.Context) ([]ServerIPRefreshGrant, error) {
	cur, err := s.serverIPRefreshGrants().Find(ctx, bson.M{},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	grants := make([]ServerIPRefreshGrant, 0)
	if err := cur.All(ctx, &grants); err != nil {
		return nil, err
	}
	return grants, nil
}

// GrantServerIPRefresh authorizes one stored MCP token to call refresh_server_ip.
// Granting twice is idempotent and refreshes the recorded token name.
func (s *MongoStore) GrantServerIPRefresh(ctx context.Context, mcpTokenID, grantedBy string) (ServerIPRefreshGrant, error) {
	if strings.TrimSpace(mcpTokenID) == "" {
		return ServerIPRefreshGrant{}, ErrMcpTokenNotFound
	}
	var token McpToken
	if err := s.mcpTokens().FindOne(ctx, bson.M{"id": mcpTokenID}).Decode(&token); err != nil {
		if IsNotFound(err) {
			return ServerIPRefreshGrant{}, ErrMcpTokenNotFound
		}
		return ServerIPRefreshGrant{}, err
	}
	now := time.Now().UTC()
	res := s.serverIPRefreshGrants().FindOneAndUpdate(ctx,
		bson.M{"mcp_token_id": mcpTokenID},
		bson.M{
			"$set":         bson.M{"mcp_token_name": token.Name},
			"$setOnInsert": bson.M{"granted_by": grantedBy, "created_at": now},
		},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After),
	)
	var grant ServerIPRefreshGrant
	if err := res.Decode(&grant); err != nil {
		return ServerIPRefreshGrant{}, err
	}
	return grant, nil
}

// RevokeServerIPRefresh removes one refresh grant.
func (s *MongoStore) RevokeServerIPRefresh(ctx context.Context, mcpTokenID string) error {
	res, err := s.serverIPRefreshGrants().DeleteOne(ctx, bson.M{"mcp_token_id": mcpTokenID})
	if err != nil {
		return err
	}
	if res.DeletedCount == 0 {
		return mongo.ErrNoDocuments
	}
	return nil
}

// HasServerIPRefreshGrant reports whether the token may call refresh_server_ip.
// Unknown, empty and anonymous callers are rejected: authorization is fail-closed.
func (s *MongoStore) HasServerIPRefreshGrant(ctx context.Context, mcpTokenID string) (bool, error) {
	if strings.TrimSpace(mcpTokenID) == "" {
		return false, nil
	}
	count, err := s.serverIPRefreshGrants().CountDocuments(ctx, bson.M{"mcp_token_id": mcpTokenID})
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// EnsureServerIPHistoryIndexes creates the indexes for the three DDNS tracking
// collections. retentionDays controls the server_ip_history TTL index and falls
// back to DefaultIPHistoryRetentionDays; a changed value safely replaces the
// existing TTL index instead of failing startup.
func (s *MongoStore) EnsureServerIPHistoryIndexes(ctx context.Context, retentionDays int) error {
	if _, err := s.serverIPTrackers().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "server_id", Value: 1}},
		Options: options.Index().SetName("uniq_server_id").SetUnique(true),
	}); err != nil {
		return err
	}
	// Background sampling scans enabled trackers by due time.
	if _, err := s.serverIPTrackers().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "enabled", Value: 1},
			{Key: "next_sample_at", Value: 1},
		},
		Options: options.Index().SetName("by_enabled_next_sample_at"),
	}); err != nil {
		return err
	}
	if _, err := s.serverIPHistory().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "id", Value: 1}},
		Options: options.Index().SetName("uniq_id").SetUnique(true),
	}); err != nil {
		return err
	}
	if _, err := s.serverIPHistory().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "server_id", Value: 1},
			{Key: "observed_at", Value: -1},
		},
		Options: options.Index().SetName("by_server_observed_at"),
	}); err != nil {
		return err
	}
	if _, err := s.serverIPHistory().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "server_id", Value: 1},
			{Key: "operation_id", Value: 1},
			{Key: "observed_at", Value: -1},
		},
		Options: options.Index().SetName("by_server_operation_observed_at"),
	}); err != nil {
		return err
	}
	if err := s.ensureServerIPHistoryTTLIndex(ctx, retentionDays); err != nil {
		return err
	}
	_, err := s.serverIPRefreshGrants().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "mcp_token_id", Value: 1}},
		Options: options.Index().SetName("uniq_mcp_token_id").SetUnique(true),
	})
	return err
}

// ensureServerIPHistoryTTLIndex creates the retention TTL index, or replaces it
// when the configured retention changed. MongoDB rejects creating an index whose
// options differ from the existing one under the same name, so a stale index is
// dropped first instead of failing startup.
func (s *MongoStore) ensureServerIPHistoryTTLIndex(ctx context.Context, retentionDays int) error {
	specs, err := s.serverIPHistory().Indexes().ListSpecifications(ctx)
	if err != nil {
		return err
	}
	dropName, needCreate := planServerIPHistoryTTLIndex(specs, retentionDays)
	if dropName != "" {
		if err := s.serverIPHistory().Indexes().DropOne(ctx, dropName); err != nil {
			return err
		}
	}
	if !needCreate {
		return nil
	}
	_, err = s.serverIPHistory().Indexes().CreateOne(ctx, serverIPHistoryTTLIndexModel(retentionDays))
	return err
}

// planServerIPHistoryTTLIndex decides how to reconcile the retention index with
// the indexes that already exist. Any index keyed solely on observed_at is
// treated as the retention index even when it was created out of band: a TTL
// index with a different window is replaced, and a non-TTL index would both
// block creation and silently disable retention, so it is replaced too.
func planServerIPHistoryTTLIndex(specs []mongo.IndexSpecification, retentionDays int) (dropName string, needCreate bool) {
	want := int32(ResolveIPHistoryRetentionDays(retentionDays) * ipHistorySecondsPerDay)
	for _, spec := range specs {
		if !indexHasSingleKey(spec.KeysDocument, "observed_at") {
			continue
		}
		if spec.ExpireAfterSeconds != nil && *spec.ExpireAfterSeconds == want {
			// Already correct; keep it whatever it is named.
			return "", false
		}
		return spec.Name, true
	}
	return "", true
}

// indexHasSingleKey reports whether an index specification is exactly one key on
// the given field.
func indexHasSingleKey(raw bson.Raw, key string) bool {
	var keys bson.D
	if err := bson.Unmarshal(raw, &keys); err != nil {
		return false
	}
	return len(keys) == 1 && keys[0].Key == key
}

// deleteServerIPTracking cascades a Server deletion into both tracking
// collections. History rows are removed with the Server because they describe a
// resource that no longer exists.
func (s *MongoStore) deleteServerIPTracking(ctx context.Context, serverID string) error {
	if _, err := s.serverIPTrackers().DeleteMany(ctx, bson.M{"server_id": serverID}); err != nil {
		return err
	}
	_, err := s.serverIPHistory().DeleteMany(ctx, bson.M{"server_id": serverID})
	return err
}

// deleteServerIPRefreshGrantsForToken removes grants when an MCP token is
// revoked, so a deleted token never keeps refresh authorization.
func (s *MongoStore) deleteServerIPRefreshGrantsForToken(ctx context.Context, mcpTokenID string) error {
	_, err := s.serverIPRefreshGrants().DeleteMany(ctx, bson.M{"mcp_token_id": mcpTokenID})
	return err
}

func (s *MongoStore) serverIPTrackers() *mongo.Collection {
	return s.database.Collection("server_ip_trackers")
}

func (s *MongoStore) serverIPHistory() *mongo.Collection {
	return s.database.Collection("server_ip_history")
}

func (s *MongoStore) serverIPRefreshGrants() *mongo.Collection {
	return s.database.Collection("server_ip_refresh_grants")
}
