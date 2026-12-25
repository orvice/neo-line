package mcpserver

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/store"
)

// The DDNS IP tracking MCP tools are split by authority, not by subject:
//
//   - get_server_ip and list_server_ip_history are read-only and available to
//     any authenticated MCP caller, matching every other read tool.
//   - refresh_server_ip re-observes DNS, so it requires an explicit, independent
//     authorization. Every other caller is treated as read-only and denied
//     before any lookup runs.
//
// None of these tools changes a Server, its monitors or its health status, and
// none can trigger a server IP rotation: the engine has no such primitive.

const (
	// refreshGrantSourceStored is a per-token MongoDB grant
	// (server_ip_refresh_grants) managed by an admin.
	refreshGrantSourceStored = "grant"
	// refreshGrantSourceEnv is the standalone MCP_IP_REFRESH_TOKEN credential,
	// deliberately separate from the general MCP auth token.
	refreshGrantSourceEnv = "env"
	// refreshGrantSourceNone means the caller holds no refresh authorization.
	refreshGrantSourceNone = "none"

	// envIPRefreshToken is the optional operational credential that authorizes
	// refresh_server_ip. It must never be the same value as MCP_AUTH_TOKEN: a
	// general token would otherwise silently escalate to a write capability.
	envIPRefreshToken = "MCP_IP_REFRESH_TOKEN"

	// audit resource types for the DDNS tracking tools.
	resourceTypeIPHistory = "server_ip_history"
	resourceTypeIPRefresh = "server_ip_refresh"
)

var (
	// errIPRefreshDenied is returned to a caller without refresh authority. It
	// deliberately says nothing about what would be required, so the response
	// cannot be used to probe the authorization model.
	errIPRefreshDenied = errors.New("permission denied: refresh_server_ip requires explicit authorization")
	// errIPRefreshNotConfigured is returned when the tracking engine is absent.
	errIPRefreshNotConfigured = errors.New("ip history tracking is not configured")
)

// registerIPHistoryTools adds the three DDNS tracking tools. When the engine is
// nil the tools are not registered at all: a disabled feature must not look like
// a permission failure.
func (t *tools) registerIPHistoryTools(srv *mcp.Server) {
	if t.ipHistory == nil {
		return
	}

	addAuditedTool(srv, &mcp.Tool{
		Name: "get_server_ip",
		Description: "Get the DDNS IP tracking state of a server: the tracked host, the last valid IPv4/IPv6 " +
			"addresses, observation health and failure count, the last observation/success times and the observed DNS TTL. " +
			"These are DNS observations only: they are never the actual cloud address of the server and never trigger an IP change.",
	}, t.store, t.getServerIP)

	addAuditedTool(srv, &mcp.Tool{
		Name: "list_server_ip_history",
		Description: "List recorded DDNS address-set changes for a server, newest first, with an optional operation_id filter. " +
			"An entry is only written when the normalized address set is first established or actually changes; repeated identical " +
			"observations do not append rows. change_source is UNKNOWN when no external evidence exists.",
	}, t.store, t.listServerIPHistory)

	addAuditedTool(srv, &mcp.Tool{
		Name: "refresh_server_ip",
		Description: "Re-observe the configured DDNS host of a server once, outside its schedule, and report the result. " +
			"Requires explicit refresh authorization: a read-only MCP token is denied. A failed lookup keeps the last valid " +
			"addresses. This never changes the server's actual IP.",
	}, t.store, t.refreshServerIP)
}

type serverIPInput struct {
	ServerID string `json:"server_id" jsonschema:"the server id whose DDNS tracking state to read"`
}

type serverIPOutput struct {
	ServerID string `json:"server_id"`
	// Tracked is false when the server has no tracker configured yet.
	Tracked             bool     `json:"tracked"`
	DDNSHost            string   `json:"ddns_host,omitempty"`
	Enabled             bool     `json:"enabled"`
	IntervalSeconds     uint32   `json:"interval_seconds,omitempty"`
	IPv4Addresses       []string `json:"ipv4_addresses,omitempty"`
	IPv6Addresses       []string `json:"ipv6_addresses,omitempty"`
	Health              string   `json:"health"`
	ConsecutiveFailures uint32   `json:"consecutive_failures"`
	LastError           string   `json:"last_error,omitempty"`
	LastObservedAt      string   `json:"last_observed_at,omitempty"`
	LastSuccessAt       string   `json:"last_success_at,omitempty"`
	LastTTLSeconds      uint32   `json:"last_ttl_seconds,omitempty"`
	NextSampleAt        string   `json:"next_sample_at,omitempty"`
	// Note restates the read-only semantics in every response, because an MCP
	// client may surface this output without the tool description.
	Note string `json:"note"`
}

const ipObservationNote = "DNS observation only: not the server's actual cloud address; no IP change is performed."

func (t *tools) getServerIP(ctx context.Context, _ *mcp.CallToolRequest, in serverIPInput) (*mcp.CallToolResult, serverIPOutput, error) {
	serverID := strings.TrimSpace(in.ServerID)
	if serverID == "" {
		return nil, serverIPOutput{}, errors.New("server_id is required")
	}
	ipStore, err := ipHistoryStoreOf(t.store)
	if err != nil {
		return nil, serverIPOutput{}, err
	}
	tracker, err := ipStore.GetServerIPTracker(ctx, serverID)
	if err != nil {
		if store.IsNotFound(err) {
			// An untracked server is a normal state, not an error: report it so
			// a client can offer to configure tracking.
			return nil, serverIPOutput{ServerID: serverID, Tracked: false, Health: string(store.ServerIPObservationHealthUnknown), Note: ipObservationNote}, nil
		}
		return nil, serverIPOutput{}, err
	}
	return nil, serverIPTrackerOutput(tracker), nil
}

func serverIPTrackerOutput(t store.ServerIPTracker) serverIPOutput {
	return serverIPOutput{
		ServerID:            t.ServerID,
		Tracked:             true,
		DDNSHost:            t.DDNSHost,
		Enabled:             t.Enabled,
		IntervalSeconds:     t.IntervalSeconds,
		IPv4Addresses:       t.IPv4Addresses,
		IPv6Addresses:       t.IPv6Addresses,
		Health:              string(t.Health),
		ConsecutiveFailures: t.ConsecutiveFailures,
		LastError:           t.LastError,
		LastObservedAt:      formatTime(t.LastObservedAt),
		LastSuccessAt:       formatTime(t.LastSuccessAt),
		LastTTLSeconds:      t.LastTTLSeconds,
		NextSampleAt:        formatTime(t.NextSampleAt),
		Note:                ipObservationNote,
	}
}

type listServerIPHistoryInput struct {
	ServerID    string `json:"server_id" jsonschema:"the server id whose change history to list"`
	PageSize    int    `json:"page_size,omitempty" jsonschema:"page size, defaults to 50 and is capped at 200"`
	PageToken   string `json:"page_token,omitempty" jsonschema:"opaque token from a previous response"`
	OperationID string `json:"operation_id,omitempty" jsonschema:"only return entries correlated with this operation id"`
}

type serverIPHistoryEntryOutput struct {
	ID           string   `json:"id"`
	ServerID     string   `json:"server_id"`
	DDNSHost     string   `json:"ddns_host"`
	PreviousIPv4 []string `json:"previous_ipv4,omitempty"`
	PreviousIPv6 []string `json:"previous_ipv6,omitempty"`
	CurrentIPv4  []string `json:"current_ipv4,omitempty"`
	CurrentIPv6  []string `json:"current_ipv6,omitempty"`
	TTLSeconds   uint32   `json:"ttl_seconds,omitempty"`
	ObservedAt   string   `json:"observed_at"`
	ChangeSource string   `json:"change_source"`
	OperationID  string   `json:"operation_id,omitempty"`
}

type listServerIPHistoryOutput struct {
	ServerID      string                       `json:"server_id"`
	Entries       []serverIPHistoryEntryOutput `json:"entries"`
	NextPageToken string                       `json:"next_page_token,omitempty"`
	Note          string                       `json:"note"`
}

func (t *tools) listServerIPHistory(ctx context.Context, _ *mcp.CallToolRequest, in listServerIPHistoryInput) (*mcp.CallToolResult, listServerIPHistoryOutput, error) {
	serverID := strings.TrimSpace(in.ServerID)
	if serverID == "" {
		return nil, listServerIPHistoryOutput{}, errors.New("server_id is required")
	}
	ipStore, err := ipHistoryStoreOf(t.store)
	if err != nil {
		return nil, listServerIPHistoryOutput{}, err
	}
	entries, nextToken, err := ipStore.ListServerIPHistory(ctx, store.ServerIPHistoryListParams{
		ServerID:    serverID,
		OperationID: strings.TrimSpace(in.OperationID),
		Limit:       mcpPageLimit(in.PageSize),
		PageToken:   in.PageToken,
	})
	if err != nil {
		return nil, listServerIPHistoryOutput{}, err
	}
	out := listServerIPHistoryOutput{
		ServerID:      serverID,
		Entries:       make([]serverIPHistoryEntryOutput, 0, len(entries)),
		NextPageToken: nextToken,
		Note:          ipObservationNote,
	}
	for _, entry := range entries {
		out.Entries = append(out.Entries, serverIPHistoryEntryOutput{
			ID:           entry.ID,
			ServerID:     entry.ServerID,
			DDNSHost:     entry.DDNSHost,
			PreviousIPv4: entry.PreviousIPv4,
			PreviousIPv6: entry.PreviousIPv6,
			CurrentIPv4:  entry.CurrentIPv4,
			CurrentIPv6:  entry.CurrentIPv6,
			TTLSeconds:   entry.TTLSeconds,
			ObservedAt:   formatTime(entry.ObservedAt),
			ChangeSource: string(entry.ChangeSource),
			OperationID:  entry.OperationID,
		})
	}
	return nil, out, nil
}

type refreshServerIPOutput struct {
	ServerID string `json:"server_id"`
	// Allowed mirrors the audit decision so a client can distinguish a denied
	// request from a failed observation.
	Allowed bool `json:"allowed"`
	// Changed is true when this refresh recorded a history entry.
	Changed bool   `json:"changed"`
	Health  string `json:"health,omitempty"`
	// IPv4/IPv6 are the tracker's addresses after the attempt. A failed lookup
	// keeps the previous values.
	IPv4Addresses       []string `json:"ipv4_addresses,omitempty"`
	IPv6Addresses       []string `json:"ipv6_addresses,omitempty"`
	ConsecutiveFailures uint32   `json:"consecutive_failures,omitempty"`
	LastError           string   `json:"last_error,omitempty"`
	ObservedAt          string   `json:"last_observed_at,omitempty"`
	// AuthGrantSource explains which authorization allowed the call. It never
	// carries a credential.
	AuthGrantSource string `json:"auth_grant_source,omitempty"`
	Note            string `json:"note"`
}

// refreshServerIP is the only tool here with a write side effect (it records an
// observation and may append history), so it is gated on an explicit
// authorization that read-only callers never hold.
func (t *tools) refreshServerIP(ctx context.Context, req *mcp.CallToolRequest, in serverIPInput) (*mcp.CallToolResult, refreshServerIPOutput, error) {
	serverID := strings.TrimSpace(in.ServerID)
	if serverID == "" {
		return nil, refreshServerIPOutput{}, errors.New("server_id is required")
	}
	if t.ipHistory == nil {
		return nil, refreshServerIPOutput{}, errIPRefreshNotConfigured
	}

	decision, err := t.authorizeIPRefresh(ctx, req)
	if err != nil {
		// Authorization could not be decided (store failure): deny, because a
		// transient error must never grant a write capability.
		return nil, refreshServerIPOutput{ServerID: serverID, Allowed: false, AuthGrantSource: refreshGrantSourceNone, Note: ipObservationNote},
			fmt.Errorf("%w: %w", errIPRefreshDenied, err)
	}
	if !decision.allowed {
		return nil, refreshServerIPOutput{ServerID: serverID, Allowed: false, AuthGrantSource: decision.source, Note: ipObservationNote},
			errIPRefreshDenied
	}

	result, err := t.ipHistory.RefreshServerIP(ctx, serverID)
	if err != nil {
		return nil, refreshServerIPOutput{ServerID: serverID, Allowed: true, AuthGrantSource: decision.source, Note: ipObservationNote}, err
	}
	return nil, refreshServerIPOutput{
		ServerID:            serverID,
		Allowed:             true,
		Changed:             result.Changed,
		Health:              string(result.Tracker.Health),
		IPv4Addresses:       result.Tracker.IPv4Addresses,
		IPv6Addresses:       result.Tracker.IPv6Addresses,
		ConsecutiveFailures: result.Tracker.ConsecutiveFailures,
		LastError:           result.Tracker.LastError,
		ObservedAt:          formatTime(result.Tracker.LastObservedAt),
		AuthGrantSource:     decision.source,
		Note:                ipObservationNote,
	}, nil
}

// refreshDecision is the outcome of the refresh authorization check.
type refreshDecision struct {
	allowed bool
	// source is "grant", "env" or "none" and is recorded in the audit entry.
	source string
}

// authorizeIPRefresh decides whether this caller may run refresh_server_ip.
//
// Two independent authorizations exist, and nothing else is accepted:
//
//  1. a stored MCP token whose id is explicitly granted in
//     server_ip_refresh_grants (admin-managed, revocation takes effect
//     immediately because the grant is re-read on every call);
//  2. the standalone MCP_IP_REFRESH_TOKEN credential presented in
//     X-IP-Refresh-Token, compared in constant time.
//
// Everything else — a plain stored token, the general MCP_AUTH_TOKEN, and an
// anonymous caller — is read-only and denied. When MCP_IP_REFRESH_TOKEN is unset
// or equal to MCP_AUTH_TOKEN the env path is disabled outright, so a general
// token can never double as the refresh credential.
func (t *tools) authorizeIPRefresh(ctx context.Context, req *mcp.CallToolRequest) (refreshDecision, error) {
	// Path 1: per-token MongoDB grant.
	if tokenID := contextString(ctx, mcpContextTokenIDKey); tokenID != "" {
		ipStore, err := ipHistoryStoreOf(t.store)
		if err != nil {
			return refreshDecision{source: refreshGrantSourceNone}, err
		}
		granted, err := ipStore.HasServerIPRefreshGrant(ctx, tokenID)
		if err != nil {
			return refreshDecision{source: refreshGrantSourceNone}, err
		}
		if granted {
			return refreshDecision{allowed: true, source: refreshGrantSourceStored}, nil
		}
	}

	// Path 2: standalone operational credential. The header value is read from
	// the request, compared, and then dropped: it is never stored in the context
	// nor written to the audit log.
	if expected := ipRefreshEnvToken(); expected != "" {
		presented := ipRefreshHeaderFromRequest(req)
		if presented != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1 {
			return refreshDecision{allowed: true, source: refreshGrantSourceEnv}, nil
		}
	}

	return refreshDecision{allowed: false, source: refreshGrantSourceNone}, nil
}

// ipRefreshHeaderFromRequest reads the independent refresh credential from the
// HTTP request that carried this tool call. The value is used only for the
// constant-time comparison and is never retained, logged or audited.
func ipRefreshHeaderFromRequest(req *mcp.CallToolRequest) string {
	if req == nil || req.Extra == nil || req.Extra.Header == nil {
		return ""
	}
	return strings.TrimSpace(req.Extra.Header.Get(ipRefreshHeaderName))
}

// ipRefreshEnvToken returns the configured standalone refresh credential, or ""
// when it is unset or indistinguishable from the general MCP auth token.
func ipRefreshEnvToken() string {
	token := strings.TrimSpace(os.Getenv(envIPRefreshToken))
	if token == "" {
		return ""
	}
	// Refusing an identical value keeps the two credentials independent: a
	// deployment that reuses the general token must not silently upgrade every
	// MCP client to write authority.
	if general := strings.TrimSpace(os.Getenv("MCP_AUTH_TOKEN")); general != "" && subtle.ConstantTimeCompare([]byte(token), []byte(general)) == 1 {
		return ""
	}
	return token
}

// ipHistoryStoreOf returns the narrow DDNS tracking store behind st.
func ipHistoryStoreOf(st store.Store) (store.ServerIPHistoryStore, error) {
	ipStore, ok := store.ServerIPHistoryStoreOf(st)
	if !ok || ipStore == nil {
		return nil, errors.New("ip history store is not configured")
	}
	return ipStore, nil
}

// mcpPageLimit bounds a history page: default 50, maximum 200, matching the
// Connect API and the store's own paging helper.
func mcpPageLimit(size int) int64 {
	switch {
	case size <= 0:
		return 50
	case size > 200:
		return 200
	default:
		return int64(size)
	}
}
