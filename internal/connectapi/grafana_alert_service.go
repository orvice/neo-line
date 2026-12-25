package connectapi

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// This file serves the read-only Grafana alert queries (KON-313).
//
// It is a thin adapter over the frozen grafanawebhook.EventQuery contract: no
// business logic lives here, so the Connect RPC and the MCP tools cannot drift
// apart. Every procedure of GrafanaAlertService is admin-only (see
// requiresAdmin) and is recorded by auditInterceptor like any other API call.
//
// Nothing in this file can write: the frozen contract exposes four readers and
// the mapping below carries only already-sanitized fields.

// Client-visible errors. Messages are deliberately generic so store or driver
// detail never reaches a caller, and each helper returns a fresh error value so
// no two callers share one.

// errGrafanaAlertQueryUnavailable fails closed when no EventQuery backend was
// wired. It must not degrade into an empty page, because an empty page would
// read as "no alerts were recorded".
func errGrafanaAlertQueryUnavailable() error {
	return connect.NewError(connect.CodeUnavailable, errors.New("grafana alert query is not configured"))
}

// errGrafanaAlertEventIDRequired rejects a GetAlertEvent call with no id.
func errGrafanaAlertEventIDRequired() error {
	return connect.NewError(connect.CodeInvalidArgument, errors.New("event_id is required"))
}

// errGrafanaAlertInvalidState rejects an unknown lifecycle state filter.
func errGrafanaAlertInvalidState() error {
	return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid state"))
}

// errGrafanaAlertInvalidSignalKind rejects an unknown signal_kind filter.
func errGrafanaAlertInvalidSignalKind() error {
	return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid signal_kind"))
}

// errGrafanaAlertInvalidMappingStatus rejects an unknown mapping_status filter.
func errGrafanaAlertInvalidMappingStatus() error {
	return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid mapping_status"))
}

// ListAlertEvents returns accepted transitions, newest received first.
func (s *Service) ListAlertEvents(ctx context.Context, req *connect.Request[pb.ListAlertEventsRequest]) (*connect.Response[pb.ListAlertEventsResponse], error) {
	if s.grafanaAlerts == nil {
		return nil, errGrafanaAlertQueryUnavailable()
	}
	filter, err := grafanaAlertEventFilter(req.Msg)
	if err != nil {
		return nil, err
	}
	events, next, err := s.grafanaAlerts.ListAlertEvents(ctx,
		filter,
		grafanaAlertPageSize(req.Msg.GetPageSize()),
		req.Msg.GetPageToken(),
	)
	if err != nil {
		return nil, toGrafanaAlertError(err)
	}
	out := &pb.ListAlertEventsResponse{
		NextPageToken: next,
		Events:        make([]*pb.GrafanaAlertEvent, 0, len(events)),
	}
	for _, event := range events {
		out.Events = append(out.Events, grafanaAlertEventToProto(event))
	}
	return connect.NewResponse(out), nil
}

// GetAlertEvent returns one transition; a missing event maps to NotFound.
func (s *Service) GetAlertEvent(ctx context.Context, req *connect.Request[pb.GetAlertEventRequest]) (*connect.Response[pb.GetAlertEventResponse], error) {
	if s.grafanaAlerts == nil {
		return nil, errGrafanaAlertQueryUnavailable()
	}
	eventID := req.Msg.GetEventId()
	if eventID == "" {
		return nil, errGrafanaAlertEventIDRequired()
	}
	event, err := s.grafanaAlerts.GetAlertEvent(ctx, eventID)
	if err != nil {
		return nil, toGrafanaAlertError(err)
	}
	return connect.NewResponse(&pb.GetAlertEventResponse{Event: grafanaAlertEventToProto(event)}), nil
}

// ListActiveAlerts returns the episodes that have not reached resolved.
func (s *Service) ListActiveAlerts(ctx context.Context, req *connect.Request[pb.ListActiveAlertsRequest]) (*connect.Response[pb.ListActiveAlertsResponse], error) {
	if s.grafanaAlerts == nil {
		return nil, errGrafanaAlertQueryUnavailable()
	}
	filter, err := grafanaActiveAlertFilter(req.Msg)
	if err != nil {
		return nil, err
	}
	episodes, next, err := s.grafanaAlerts.ListActiveAlerts(ctx,
		filter,
		grafanaAlertPageSize(req.Msg.GetPageSize()),
		req.Msg.GetPageToken(),
	)
	if err != nil {
		return nil, toGrafanaAlertError(err)
	}
	out := &pb.ListActiveAlertsResponse{
		NextPageToken: next,
		Alerts:        make([]*pb.GrafanaAlertEpisode, 0, len(episodes)),
	}
	for _, episode := range episodes {
		out.Alerts = append(out.Alerts, grafanaAlertEpisodeToProto(episode))
	}
	return connect.NewResponse(out), nil
}

// ListServerAlerts returns one server's episodes, resolved ones included.
//
// An empty server_id is passed through unchanged: the frozen contract answers
// it with an empty page, never with every episode.
func (s *Service) ListServerAlerts(ctx context.Context, req *connect.Request[pb.ListServerAlertsRequest]) (*connect.Response[pb.ListServerAlertsResponse], error) {
	if s.grafanaAlerts == nil {
		return nil, errGrafanaAlertQueryUnavailable()
	}
	filter, err := grafanaServerAlertFilter(req.Msg)
	if err != nil {
		return nil, err
	}
	episodes, next, err := s.grafanaAlerts.ListServerAlerts(ctx,
		req.Msg.GetServerId(),
		filter,
		grafanaAlertPageSize(req.Msg.GetPageSize()),
		req.Msg.GetPageToken(),
	)
	if err != nil {
		return nil, toGrafanaAlertError(err)
	}
	out := &pb.ListServerAlertsResponse{
		NextPageToken: next,
		Alerts:        make([]*pb.GrafanaAlertEpisode, 0, len(episodes)),
	}
	for _, episode := range episodes {
		out.Alerts = append(out.Alerts, grafanaAlertEpisodeToProto(episode))
	}
	return connect.NewResponse(out), nil
}

// --- filter mapping ---

// grafanaAlertEventFilter validates the enum-valued filters and maps the wire
// request onto the frozen filter struct. Unknown enum values are rejected:
// silently matching nothing would be indistinguishable from "no alerts".
func grafanaAlertEventFilter(msg *pb.ListAlertEventsRequest) (grafanawebhook.AlertEventFilter, error) {
	state, err := grafanaAlertLifecycleState(msg.GetState())
	if err != nil {
		return grafanawebhook.AlertEventFilter{}, err
	}
	signalKind, err := grafanaAlertSignalKind(msg.GetSignalKind())
	if err != nil {
		return grafanawebhook.AlertEventFilter{}, err
	}
	mappingStatus, err := grafanaAlertMappingStatus(msg.GetMappingStatus())
	if err != nil {
		return grafanawebhook.AlertEventFilter{}, err
	}
	return grafanawebhook.AlertEventFilter{
		ServerID:      msg.GetServerId(),
		EpisodeID:     msg.GetEpisodeId(),
		Fingerprint:   msg.GetFingerprint(),
		AlertName:     msg.GetAlertName(),
		State:         state,
		SignalKind:    signalKind,
		MappingStatus: mappingStatus,
		From:          tsToTimePtr(msg.GetStartTime()),
		To:            tsToTimePtr(msg.GetEndTime()),
	}, nil
}

func grafanaActiveAlertFilter(msg *pb.ListActiveAlertsRequest) (grafanawebhook.ActiveAlertFilter, error) {
	signalKind, err := grafanaAlertSignalKind(msg.GetSignalKind())
	if err != nil {
		return grafanawebhook.ActiveAlertFilter{}, err
	}
	return grafanawebhook.ActiveAlertFilter{
		ServerID:   msg.GetServerId(),
		AlertName:  msg.GetAlertName(),
		Severity:   msg.GetSeverity(),
		SignalKind: signalKind,
		From:       tsToTimePtr(msg.GetStartTime()),
		To:         tsToTimePtr(msg.GetEndTime()),
	}, nil
}

func grafanaServerAlertFilter(msg *pb.ListServerAlertsRequest) (grafanawebhook.ServerAlertFilter, error) {
	state, err := grafanaAlertLifecycleState(msg.GetState())
	if err != nil {
		return grafanawebhook.ServerAlertFilter{}, err
	}
	signalKind, err := grafanaAlertSignalKind(msg.GetSignalKind())
	if err != nil {
		return grafanawebhook.ServerAlertFilter{}, err
	}
	return grafanawebhook.ServerAlertFilter{
		State:      state,
		SignalKind: signalKind,
		Severity:   msg.GetSeverity(),
		From:       tsToTimePtr(msg.GetStartTime()),
		To:         tsToTimePtr(msg.GetEndTime()),
	}, nil
}

func grafanaAlertLifecycleState(value string) (grafanawebhook.LifecycleState, error) {
	if value == "" {
		return "", nil
	}
	state := grafanawebhook.LifecycleState(value)
	if !state.Valid() {
		return "", errGrafanaAlertInvalidState()
	}
	return state, nil
}

func grafanaAlertSignalKind(value string) (grafanawebhook.SignalKind, error) {
	if value == "" {
		return "", nil
	}
	kind := grafanawebhook.SignalKind(value)
	if !kind.Valid() {
		return "", errGrafanaAlertInvalidSignalKind()
	}
	return kind, nil
}

func grafanaAlertMappingStatus(value string) (grafanawebhook.MappingStatus, error) {
	if value == "" {
		return "", nil
	}
	status := grafanawebhook.MappingStatus(value)
	if !status.Valid() {
		return "", errGrafanaAlertInvalidMappingStatus()
	}
	return status, nil
}

// grafanaAlertPageSize clamps the requested size to the frozen contract.
//
// It clamps before narrowing to int32 so an oversized page_size (for example
// 2^31) becomes the 200 cap instead of wrapping negative and being read as
// "use the default".
func grafanaAlertPageSize(size uint32) int32 {
	if size > uint32(grafanawebhook.MaxPageSize) {
		return grafanawebhook.MaxPageSize
	}
	return int32(size)
}

// --- conversions ---

func grafanaAlertEventToProto(event grafanawebhook.NormalizedAlertEvent) *pb.GrafanaAlertEvent {
	return &pb.GrafanaAlertEvent{
		EventId:              event.EventID,
		DedupKey:             event.DedupKey,
		EpisodeId:            event.EpisodeID,
		SourceId:             event.SourceID,
		Fingerprint:          event.Fingerprint,
		FingerprintSynthetic: event.FingerprintSynthetic,
		GroupKey:             event.GroupKey,
		Receiver:             event.Receiver,
		RuleUid:              event.RuleUID,
		AlertName:            event.AlertName,
		RuleName:             event.RuleName,
		Severity:             event.Severity,
		SignalKind:           string(event.SignalKind),
		State:                string(event.State),
		SignalReason:         event.SignalReason,
		StartsAt:             timeToTS(event.StartsAt),
		EndsAt:               timeToTSPtr(event.EndsAt),
		ReceivedAt:           timeToTS(event.ReceivedAt),
		LastSeenAt:           timeToTS(event.LastSeenAt),
		DeliveryCount:        event.DeliveryCount,
		ServerId:             event.ServerID,
		MonitorId:            event.MonitorID,
		MappingStatus:        string(event.MappingStatus),
		MappingSource:        event.MappingSource,
		MappingLabelKey:      event.MappingLabelKey,
		MappingLabelValue:    event.MappingLabelValue,
		MatchedLabels:        copyStringMap(event.MatchedLabels),
		Summary:              event.Summary,
		Values:               copyFloatMap(event.Values),
		PayloadSha256:        event.PayloadSHA256,
	}
}

func grafanaAlertEpisodeToProto(episode grafanawebhook.AlertEpisode) *pb.GrafanaAlertEpisode {
	return &pb.GrafanaAlertEpisode{
		EpisodeId:     episode.EpisodeID,
		SourceId:      episode.SourceID,
		Fingerprint:   episode.Fingerprint,
		GroupKey:      episode.GroupKey,
		Receiver:      episode.Receiver,
		RuleUid:       episode.RuleUID,
		AlertName:     episode.AlertName,
		RuleName:      episode.RuleName,
		Severity:      episode.Severity,
		SignalKind:    string(episode.SignalKind),
		State:         string(episode.State),
		MappingStatus: string(episode.MappingStatus),
		MappingSource: episode.MappingSource,
		ServerId:      episode.ServerID,
		MonitorId:     episode.MonitorID,
		StartsAt:      timeToTS(episode.StartsAt),
		EndsAt:        timeToTSPtr(episode.EndsAt),
		FirstSeenAt:   timeToTS(episode.FirstSeenAt),
		LastSeenAt:    timeToTS(episode.LastSeenAt),
		DeliveryCount: episode.DeliveryCount,
		LastEventId:   episode.LastEventID,
		MatchedLabels: copyStringMap(episode.MatchedLabels),
		Summary:       episode.Summary,
	}
}

// copyStringMap copies the sanitized label map so a response never aliases the
// store's memory.
func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyFloatMap(in map[string]float64) map[string]float64 {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]float64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// --- errors ---

// toGrafanaAlertError maps the frozen query errors onto Connect codes.
//
// grafanawebhook deliberately does not depend on internal/store, so it exposes
// its own sentinels; this is the single place that translates them. Anything
// unrecognised becomes an internal error whose detail stays server-side.
func toGrafanaAlertError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, grafanawebhook.ErrEventNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("alert event not found"))
	case errors.Is(err, grafanawebhook.ErrInvalidPageToken):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	default:
		return internalError(err)
	}
}
