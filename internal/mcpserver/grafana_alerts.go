package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/store"
)

// This file registers the read-only Grafana alert query tools (KON-313).
//
// Four tools, all reads, all backed by the frozen grafanawebhook.EventQuery
// contract that also backs the admin Connect RPC — the two surfaces therefore
// cannot drift apart. There is deliberately no tool here that writes, mutates a
// mapping, replays a delivery, rotates an IP, or calls a provider: the receiver
// records alerts and nothing else.
//
// Every response is built from the already-sanitized event structs, which carry
// no raw webhook body, no request headers and no URL query strings.

// registerGrafanaAlertTools adds the four read-only alert tools when a query
// backend is wired. Without one they are not registered at all: advertising a
// tool that can only fail would mislead an MCP client into believing alert
// history is queryable.
func registerGrafanaAlertTools(srv *mcp.Server, t *tools, st store.Store) {
	if t.grafanaAlerts == nil {
		return
	}

	addAuditedTool(srv, &mcp.Tool{
		Name: "list_alert_events",
		Description: "List recorded Grafana alert lifecycle transitions, newest first. " +
			"state and signal_kind are orthogonal: only state=firing with signal_kind=metric_alert means a real threshold breach; " +
			"no_data and collection_error are observation gaps and must never be read as low traffic. " +
			"start_time/end_time are RFC3339 and bound received_at, half-open.",
	}, st, t.listAlertEvents)

	addAuditedTool(srv, &mcp.Tool{
		Name: "get_alert_event",
		Description: "Get a single recorded Grafana alert transition by its event_id. " +
			"Returns an error when the event does not exist.",
	}, st, t.getAlertEvent)

	addAuditedTool(srv, &mcp.Tool{
		Name: "list_active_alerts",
		Description: "List Grafana alert episodes that have not resolved (state firing, no_data or collection_error), newest start first. " +
			"Resolved episodes never appear here. start_time/end_time are RFC3339 and bound starts_at, half-open.",
	}, st, t.listActiveAlerts)

	addAuditedTool(srv, &mcp.Tool{
		Name: "list_server_alerts",
		Description: "List Grafana alert episodes mapped to one server, resolved ones included, newest start first. " +
			"An empty server_id returns nothing, because unmapped events carry no server_id. " +
			"start_time/end_time are RFC3339 and bound starts_at, half-open.",
	}, st, t.listServerAlerts)
}

// --- list_alert_events ---

type listAlertEventsInput struct {
	ServerID      string `json:"server_id,omitempty" jsonschema:"filter by server id"`
	EpisodeID     string `json:"episode_id,omitempty" jsonschema:"filter by alert episode id"`
	Fingerprint   string `json:"fingerprint,omitempty" jsonschema:"filter by Grafana alert fingerprint"`
	AlertName     string `json:"alert_name,omitempty" jsonschema:"filter by the alertname label"`
	State         string `json:"state,omitempty" jsonschema:"filter by lifecycle state: firing, resolved, no_data, collection_error"`
	SignalKind    string `json:"signal_kind,omitempty" jsonschema:"filter by signal kind: metric_alert, no_data, collection_error"`
	MappingStatus string `json:"mapping_status,omitempty" jsonschema:"filter by server mapping status: resolved, unmapped, missing_server, ambiguous"`
	StartTime     string `json:"start_time,omitempty" jsonschema:"RFC3339 inclusive lower bound on received_at"`
	EndTime       string `json:"end_time,omitempty" jsonschema:"RFC3339 exclusive upper bound on received_at"`
	pageInput
}

type listAlertEventsOutput struct {
	Events        []grafanawebhook.NormalizedAlertEvent `json:"events"`
	NextPageToken string                                `json:"next_page_token,omitempty"`
}

func (t *tools) listAlertEvents(ctx context.Context, _ *mcp.CallToolRequest, in listAlertEventsInput) (*mcp.CallToolResult, listAlertEventsOutput, error) {
	filter, err := alertEventFilterFromInput(in)
	if err != nil {
		return nil, listAlertEventsOutput{}, err
	}
	events, next, err := t.grafanaAlerts.ListAlertEvents(ctx, filter, alertPageSize(in.PageSize), in.PageToken)
	if err != nil {
		return nil, listAlertEventsOutput{}, mapAlertErr(err)
	}
	return nil, listAlertEventsOutput{Events: events, NextPageToken: next}, nil
}

// --- get_alert_event ---

type getAlertEventInput struct {
	EventID string `json:"event_id" jsonschema:"the alert event id, for example gaev_<hash>"`
}

type getAlertEventOutput struct {
	Event grafanawebhook.NormalizedAlertEvent `json:"event"`
}

func (t *tools) getAlertEvent(ctx context.Context, _ *mcp.CallToolRequest, in getAlertEventInput) (*mcp.CallToolResult, getAlertEventOutput, error) {
	if in.EventID == "" {
		return nil, getAlertEventOutput{}, errors.New("event_id is required")
	}
	event, err := t.grafanaAlerts.GetAlertEvent(ctx, in.EventID)
	if err != nil {
		return nil, getAlertEventOutput{}, mapAlertErr(err)
	}
	return nil, getAlertEventOutput{Event: event}, nil
}

// --- list_active_alerts ---

type listActiveAlertsInput struct {
	ServerID   string `json:"server_id,omitempty" jsonschema:"filter by server id"`
	AlertName  string `json:"alert_name,omitempty" jsonschema:"filter by the alertname label"`
	Severity   string `json:"severity,omitempty" jsonschema:"filter by the severity label"`
	SignalKind string `json:"signal_kind,omitempty" jsonschema:"filter by signal kind: metric_alert, no_data, collection_error"`
	StartTime  string `json:"start_time,omitempty" jsonschema:"RFC3339 inclusive lower bound on starts_at"`
	EndTime    string `json:"end_time,omitempty" jsonschema:"RFC3339 exclusive upper bound on starts_at"`
	pageInput
}

type listActiveAlertsOutput struct {
	Alerts        []grafanawebhook.AlertEpisode `json:"alerts"`
	NextPageToken string                        `json:"next_page_token,omitempty"`
}

func (t *tools) listActiveAlerts(ctx context.Context, _ *mcp.CallToolRequest, in listActiveAlertsInput) (*mcp.CallToolResult, listActiveAlertsOutput, error) {
	signalKind, err := alertSignalKind(in.SignalKind)
	if err != nil {
		return nil, listActiveAlertsOutput{}, err
	}
	start, end, err := alertTimeRange(in.StartTime, in.EndTime)
	if err != nil {
		return nil, listActiveAlertsOutput{}, err
	}
	episodes, next, err := t.grafanaAlerts.ListActiveAlerts(ctx, grafanawebhook.ActiveAlertFilter{
		ServerID:   in.ServerID,
		AlertName:  in.AlertName,
		Severity:   in.Severity,
		SignalKind: signalKind,
		From:       start,
		To:         end,
	}, alertPageSize(in.PageSize), in.PageToken)
	if err != nil {
		return nil, listActiveAlertsOutput{}, mapAlertErr(err)
	}
	return nil, listActiveAlertsOutput{Alerts: episodes, NextPageToken: next}, nil
}

// --- list_server_alerts ---

type listServerAlertsInput struct {
	ServerID   string `json:"server_id" jsonschema:"the server id; an empty value matches no episode"`
	State      string `json:"state,omitempty" jsonschema:"filter by lifecycle state: firing, resolved, no_data, collection_error"`
	SignalKind string `json:"signal_kind,omitempty" jsonschema:"filter by signal kind: metric_alert, no_data, collection_error"`
	Severity   string `json:"severity,omitempty" jsonschema:"filter by the severity label"`
	StartTime  string `json:"start_time,omitempty" jsonschema:"RFC3339 inclusive lower bound on starts_at"`
	EndTime    string `json:"end_time,omitempty" jsonschema:"RFC3339 exclusive upper bound on starts_at"`
	pageInput
}

type listServerAlertsOutput struct {
	Alerts        []grafanawebhook.AlertEpisode `json:"alerts"`
	NextPageToken string                        `json:"next_page_token,omitempty"`
}

func (t *tools) listServerAlerts(ctx context.Context, _ *mcp.CallToolRequest, in listServerAlertsInput) (*mcp.CallToolResult, listServerAlertsOutput, error) {
	state, err := alertLifecycleState(in.State)
	if err != nil {
		return nil, listServerAlertsOutput{}, err
	}
	signalKind, err := alertSignalKind(in.SignalKind)
	if err != nil {
		return nil, listServerAlertsOutput{}, err
	}
	start, end, err := alertTimeRange(in.StartTime, in.EndTime)
	if err != nil {
		return nil, listServerAlertsOutput{}, err
	}
	episodes, next, err := t.grafanaAlerts.ListServerAlerts(ctx, in.ServerID, grafanawebhook.ServerAlertFilter{
		State:      state,
		SignalKind: signalKind,
		Severity:   in.Severity,
		From:       start,
		To:         end,
	}, alertPageSize(in.PageSize), in.PageToken)
	if err != nil {
		return nil, listServerAlertsOutput{}, mapAlertErr(err)
	}
	return nil, listServerAlertsOutput{Alerts: episodes, NextPageToken: next}, nil
}

// --- shared validation ---

func alertEventFilterFromInput(in listAlertEventsInput) (grafanawebhook.AlertEventFilter, error) {
	state, err := alertLifecycleState(in.State)
	if err != nil {
		return grafanawebhook.AlertEventFilter{}, err
	}
	signalKind, err := alertSignalKind(in.SignalKind)
	if err != nil {
		return grafanawebhook.AlertEventFilter{}, err
	}
	mappingStatus, err := alertMappingStatus(in.MappingStatus)
	if err != nil {
		return grafanawebhook.AlertEventFilter{}, err
	}
	start, end, err := alertTimeRange(in.StartTime, in.EndTime)
	if err != nil {
		return grafanawebhook.AlertEventFilter{}, err
	}
	return grafanawebhook.AlertEventFilter{
		ServerID:      in.ServerID,
		EpisodeID:     in.EpisodeID,
		Fingerprint:   in.Fingerprint,
		AlertName:     in.AlertName,
		State:         state,
		SignalKind:    signalKind,
		MappingStatus: mappingStatus,
		From:          start,
		To:            end,
	}, nil
}

// alertLifecycleState rejects an unknown state instead of letting it match
// nothing, which would be indistinguishable from "no alerts recorded".
func alertLifecycleState(value string) (grafanawebhook.LifecycleState, error) {
	if value == "" {
		return "", nil
	}
	state := grafanawebhook.LifecycleState(value)
	if !state.Valid() {
		return "", fmt.Errorf("invalid state %q: want firing, resolved, no_data or collection_error", value)
	}
	return state, nil
}

func alertSignalKind(value string) (grafanawebhook.SignalKind, error) {
	if value == "" {
		return "", nil
	}
	kind := grafanawebhook.SignalKind(value)
	if !kind.Valid() {
		return "", fmt.Errorf("invalid signal_kind %q: want metric_alert, no_data or collection_error", value)
	}
	return kind, nil
}

func alertMappingStatus(value string) (grafanawebhook.MappingStatus, error) {
	if value == "" {
		return "", nil
	}
	status := grafanawebhook.MappingStatus(value)
	if !status.Valid() {
		return "", fmt.Errorf("invalid mapping_status %q: want resolved, unmapped, missing_server or ambiguous", value)
	}
	return status, nil
}

// alertTimeRange parses the RFC3339 bounds. A bad timestamp is rejected rather
// than ignored: silently dropping a bound would widen the query.
func alertTimeRange(startValue, endValue string) (*time.Time, *time.Time, error) {
	start, err := parseTime(startValue)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid start_time: %w", err)
	}
	end, err := parseTime(endValue)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid end_time: %w", err)
	}
	return start, end, nil
}

// alertPageSize clamps the requested size to the frozen contract. A non-positive
// value means "use the default", which NormalizePageSize already encodes.
func alertPageSize(size int64) int32 {
	if size <= 0 {
		return 0
	}
	if size > int64(grafanawebhook.MaxPageSize) {
		return grafanawebhook.MaxPageSize
	}
	return int32(size)
}

// mapAlertErr turns the frozen query sentinels into the same terse messages the
// rest of the MCP surface uses, so a store detail never reaches a client.
// mapAlertErr 把存储层错误映射为可安全返回给 MCP 客户端的错误。
//
// 未识别的错误一律折叠为通用 internal error：底层错误可能包含集合名、
// 连接串或驱动细节，透传给客户端既泄露实现信息也无助于排障（NB4）。
func mapAlertErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, grafanawebhook.ErrEventNotFound), errors.Is(err, grafanawebhook.ErrEpisodeNotFound):
		return errors.New("not found")
	case errors.Is(err, grafanawebhook.ErrInvalidPageToken):
		return errors.New("invalid page_token")
	case errors.Is(err, grafanawebhook.ErrInvalidEvent):
		return errors.New("invalid alert event")
	default:
		slog.Error("grafana alert query failed", "error", err)
		return errors.New("internal error")
	}
}
