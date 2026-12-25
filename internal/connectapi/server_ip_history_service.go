package connectapi

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The DDNS IP tracking API is admin-only and never appears on the public status
// page: every procedure of ServerIPHistoryService is in requiresAdmin, and
// internal/statusview has no knowledge of the collections. It is strictly
// read-only with respect to a Server: no method here changes a Server, its
// monitors, its health status or its address on the cloud, and none triggers a
// server IP rotation.

// ipHistoryStore returns the narrow DDNS tracking store behind s.store.
func (s *Service) ipHistoryStore() (store.ServerIPHistoryStore, error) {
	ipStore, ok := store.ServerIPHistoryStoreOf(s.store)
	if !ok || ipStore == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("ip history store is not configured"))
	}
	return ipStore, nil
}

// GetServerIPTracker returns one Server's tracking configuration and its last
// valid observation. A Server with no tracker yet reports NotFound so the client
// can distinguish "not configured" from "configured but never observed".
func (s *Service) GetServerIPTracker(ctx context.Context, req *connect.Request[pb.GetServerIPTrackerRequest]) (*connect.Response[pb.GetServerIPTrackerResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	ipStore, err := s.ipHistoryStore()
	if err != nil {
		return nil, err
	}
	tracker, err := ipStore.GetServerIPTracker(ctx, serverID)
	if err != nil {
		if store.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("server ip tracker not found"))
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GetServerIPTrackerResponse{Tracker: serverIPTrackerToProto(tracker)}), nil
}

// UpsertServerIPTracker replaces a Server's tracking configuration. The store
// validates the Server exists and the DDNS host is a real hostname (never an IP
// literal); a rejected configuration never touches the last valid observation
// unless the host actually changed.
func (s *Service) UpsertServerIPTracker(ctx context.Context, req *connect.Request[pb.UpsertServerIPTrackerRequest]) (*connect.Response[pb.UpsertServerIPTrackerResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	ipStore, err := s.ipHistoryStore()
	if err != nil {
		return nil, err
	}
	tracker, err := ipStore.UpsertServerIPTracker(ctx, store.ServerIPTrackerUpsert{
		ServerID:        serverID,
		DDNSHost:        req.Msg.GetDdnsHost(),
		Enabled:         req.Msg.GetEnabled(),
		IntervalSeconds: req.Msg.GetIntervalSeconds(),
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.UpsertServerIPTrackerResponse{Tracker: serverIPTrackerToProto(tracker)}), nil
}

// DeleteServerIPTracker stops tracking one Server. Recorded history is kept
// until it expires, matching the retention policy; deleting the Server removes
// both.
func (s *Service) DeleteServerIPTracker(ctx context.Context, req *connect.Request[pb.DeleteServerIPTrackerRequest]) (*connect.Response[pb.DeleteServerIPTrackerResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	ipStore, err := s.ipHistoryStore()
	if err != nil {
		return nil, err
	}
	if err := ipStore.DeleteServerIPTracker(ctx, serverID); err != nil {
		if store.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("server ip tracker not found"))
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.DeleteServerIPTrackerResponse{}), nil
}

// ListServerIPHistory returns one page of the change log, newest first, with an
// optional operation_id filter. Entries are never writable through the API.
func (s *Service) ListServerIPHistory(ctx context.Context, req *connect.Request[pb.ListServerIPHistoryRequest]) (*connect.Response[pb.ListServerIPHistoryResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	ipStore, err := s.ipHistoryStore()
	if err != nil {
		return nil, err
	}
	entries, nextToken, err := ipStore.ListServerIPHistory(ctx, store.ServerIPHistoryListParams{
		ServerID:    serverID,
		OperationID: strings.TrimSpace(req.Msg.GetOperationId()),
		Limit:       pageLimit(req.Msg.GetPageSize()),
		PageToken:   req.Msg.GetPageToken(),
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListServerIPHistoryResponse{NextPageToken: nextToken}
	for _, entry := range entries {
		out.Entries = append(out.Entries, serverIPHistoryEntryToProto(entry))
	}
	return connect.NewResponse(out), nil
}

// RefreshServerIP samples the configured DDNS host once, outside the schedule.
// It is the admin manual refresh and never rotates a server IP.
//
// A busy lease is reported as FailedPrecondition rather than silently doing
// nothing, and a failed lookup is a recorded observation, not an RPC error: the
// response carries the tracker with health=ERROR and the last valid addresses
// intact.
func (s *Service) RefreshServerIP(ctx context.Context, req *connect.Request[pb.RefreshServerIPRequest]) (*connect.Response[pb.RefreshServerIPResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	if s.ipHistory == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("ip history manager is not configured"))
	}
	result, err := s.ipHistory.RefreshServerIP(ctx, serverID)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.RefreshServerIPResponse{
		Tracker: serverIPTrackerToProto(result.Tracker),
		Changed: result.Changed,
	}
	if result.HistoryEntry != nil {
		out.HistoryEntry = serverIPHistoryEntryToProto(*result.HistoryEntry)
	}
	return connect.NewResponse(out), nil
}

// ListServerIPRefreshGrants returns every MCP token authorized to call the
// refresh_server_ip MCP tool. Read-only MCP callers never appear here.
func (s *Service) ListServerIPRefreshGrants(ctx context.Context, _ *connect.Request[pb.ListServerIPRefreshGrantsRequest]) (*connect.Response[pb.ListServerIPRefreshGrantsResponse], error) {
	ipStore, err := s.ipHistoryStore()
	if err != nil {
		return nil, err
	}
	grants, err := ipStore.ListServerIPRefreshGrants(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListServerIPRefreshGrantsResponse{}
	for _, grant := range grants {
		out.Grants = append(out.Grants, serverIPRefreshGrantToProto(grant))
	}
	return connect.NewResponse(out), nil
}

// GrantServerIPRefresh authorizes one stored MCP token to call refresh_server_ip.
// It is idempotent and never grants anything to an unknown token.
func (s *Service) GrantServerIPRefresh(ctx context.Context, req *connect.Request[pb.GrantServerIPRefreshRequest]) (*connect.Response[pb.GrantServerIPRefreshResponse], error) {
	tokenID := strings.TrimSpace(req.Msg.GetMcpTokenId())
	if tokenID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("mcp_token_id is required"))
	}
	ipStore, err := s.ipHistoryStore()
	if err != nil {
		return nil, err
	}
	grant, err := ipStore.GrantServerIPRefresh(ctx, tokenID, auditActorEmail(ctx))
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GrantServerIPRefreshResponse{Grant: serverIPRefreshGrantToProto(grant)}), nil
}

// RevokeServerIPRefresh removes one token's refresh authorization. The effect is
// immediate: the MCP tool re-reads the grant on every call.
func (s *Service) RevokeServerIPRefresh(ctx context.Context, req *connect.Request[pb.RevokeServerIPRefreshRequest]) (*connect.Response[pb.RevokeServerIPRefreshResponse], error) {
	tokenID := strings.TrimSpace(req.Msg.GetMcpTokenId())
	if tokenID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("mcp_token_id is required"))
	}
	ipStore, err := s.ipHistoryStore()
	if err != nil {
		return nil, err
	}
	if err := ipStore.RevokeServerIPRefresh(ctx, tokenID); err != nil {
		if store.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("server ip refresh grant not found"))
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.RevokeServerIPRefreshResponse{}), nil
}

// --- conversions ---

func serverIPTrackerToProto(t store.ServerIPTracker) *pb.ServerIPTracker {
	if t.ServerID == "" {
		return nil
	}
	return &pb.ServerIPTracker{
		ServerId:            t.ServerID,
		DdnsHost:            t.DDNSHost,
		Enabled:             t.Enabled,
		IntervalSeconds:     t.IntervalSeconds,
		Ipv4Addresses:       t.IPv4Addresses,
		Ipv6Addresses:       t.IPv6Addresses,
		Health:              serverIPObservationHealthToProto(t.Health),
		ConsecutiveFailures: t.ConsecutiveFailures,
		LastError:           t.LastError,
		LastObservedAt:      timeToTS(t.LastObservedAt),
		LastSuccessAt:       timeToTS(t.LastSuccessAt),
		LastTtlSeconds:      t.LastTTLSeconds,
		NextSampleAt:        timeToTS(t.NextSampleAt),
		CreatedAt:           timeToTS(t.CreatedAt),
		UpdatedAt:           timeToTS(t.UpdatedAt),
	}
}

func serverIPObservationHealthToProto(h store.ServerIPObservationHealth) pb.ServerIPObservationHealth {
	switch h {
	case store.ServerIPObservationHealthHealthy:
		return pb.ServerIPObservationHealth_SERVER_IP_OBSERVATION_HEALTH_HEALTHY
	case store.ServerIPObservationHealthError:
		return pb.ServerIPObservationHealth_SERVER_IP_OBSERVATION_HEALTH_ERROR
	case store.ServerIPObservationHealthUnknown:
		return pb.ServerIPObservationHealth_SERVER_IP_OBSERVATION_HEALTH_UNKNOWN
	default:
		return pb.ServerIPObservationHealth_SERVER_IP_OBSERVATION_HEALTH_UNSPECIFIED
	}
}

func serverIPHistoryEntryToProto(e store.ServerIPHistoryEntry) *pb.ServerIPHistoryEntry {
	return &pb.ServerIPHistoryEntry{
		Id:           e.ID,
		ServerId:     e.ServerID,
		DdnsHost:     e.DDNSHost,
		PreviousIpv4: e.PreviousIPv4,
		PreviousIpv6: e.PreviousIPv6,
		CurrentIpv4:  e.CurrentIPv4,
		CurrentIpv6:  e.CurrentIPv6,
		TtlSeconds:   e.TTLSeconds,
		ObservedAt:   timeToTS(e.ObservedAt),
		ChangeSource: changeSourceToProto(e.ChangeSource),
		OperationId:  e.OperationID,
	}
}

func changeSourceToProto(c store.ChangeSource) pb.ChangeSource {
	if c == store.ChangeSourceUnknown {
		return pb.ChangeSource_CHANGE_SOURCE_UNKNOWN
	}
	return pb.ChangeSource_CHANGE_SOURCE_UNSPECIFIED
}

func serverIPRefreshGrantToProto(g store.ServerIPRefreshGrant) *pb.ServerIPRefreshGrant {
	return &pb.ServerIPRefreshGrant{
		McpTokenId:   g.McpTokenID,
		McpTokenName: g.McpTokenName,
		GrantedBy:    g.GrantedBy,
		CreatedAt:    timestamppb.New(g.CreatedAt),
	}
}

// auditActorEmail returns the admin email that performed a grant, for the
// grant's granted_by field. It is attribution only and never a credential.
func auditActorEmail(ctx context.Context) string {
	if session, ok := sessionFromContext(ctx); ok {
		return session.Email
	}
	return ""
}
