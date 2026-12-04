package store

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// MonitorMeta is the minimal, non-sensitive identity of a monitor used for
// observability labels: only IDs and configured display names. It must never
// grow target URLs, hosts, headers or credentials.
type MonitorMeta struct {
	ServerID          string
	ServerName        string
	ServerEnvironment string // optional; empty for configs that predate the field
	ServerRegion      string // optional; empty for configs that predate the field
	MonitorID         string
	MonitorName       string
	Kind              string // monitor kind as stored; empty for configs that predate the field
}

// ServerTagMeta is one tag configured on a server.
type ServerTagMeta struct {
	ServerID string
	Tag      string
}

// MonitorGroupMeta is one MonitorGroup membership of a monitor. Group
// membership lives on the Monitor (group_ids), so a monitor may appear in zero,
// one or several groups, and monitors of the same server may belong to
// different groups.
type MonitorGroupMeta struct {
	ServerID  string
	MonitorID string
	GroupID   string
	GroupName string
}

// MetricMetadata is the non-sensitive configuration snapshot behind the
// neoline_*_info metadata metrics. It is read in a fixed number of queries
// (servers, monitors, groups) regardless of how many monitors exist.
type MetricMetadata struct {
	Monitors     []MonitorMeta
	ServerTags   []ServerTagMeta
	GroupMembers []MonitorGroupMeta
}

// ListMetricMetadata returns the identity, display names, server tags and
// monitor group memberships of every configured server and monitor, regardless
// of enabled state, so metric series that outlive a disable can still be
// resolved. Monitors whose server no longer exists are skipped; group IDs that
// no longer resolve to a group are ignored.
func (s *MongoStore) ListMetricMetadata(ctx context.Context) (MetricMetadata, error) {
	srvCursor, err := s.servers().Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"id": 1, "name": 1, "environment": 1, "region": 1, "tags": 1}))
	if err != nil {
		return MetricMetadata{}, err
	}
	defer srvCursor.Close(ctx)
	var servers []Server
	for srvCursor.Next(ctx) {
		var server Server
		if err := srvCursor.Decode(&server); err != nil {
			return MetricMetadata{}, err
		}
		servers = append(servers, server)
	}
	if err := srvCursor.Err(); err != nil {
		return MetricMetadata{}, err
	}

	monCursor, err := s.monitors().Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"id": 1, "server_id": 1, "name": 1, "kind": 1, "group_ids": 1}))
	if err != nil {
		return MetricMetadata{}, err
	}
	defer monCursor.Close(ctx)
	var monitors []Monitor
	for monCursor.Next(ctx) {
		var m Monitor
		if err := monCursor.Decode(&m); err != nil {
			return MetricMetadata{}, err
		}
		monitors = append(monitors, m)
	}
	if err := monCursor.Err(); err != nil {
		return MetricMetadata{}, err
	}

	grpCursor, err := s.groups().Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"id": 1, "name": 1}))
	if err != nil {
		return MetricMetadata{}, err
	}
	defer grpCursor.Close(ctx)
	groupNames := make(map[string]string)
	for grpCursor.Next(ctx) {
		var g MonitorGroup
		if err := grpCursor.Decode(&g); err != nil {
			return MetricMetadata{}, err
		}
		groupNames[g.ID] = g.Name
	}
	if err := grpCursor.Err(); err != nil {
		return MetricMetadata{}, err
	}
	return buildMetricMetadata(servers, monitors, groupNames), nil
}

// buildMetricMetadata joins monitors to their servers and groups by ID.
// Monitors whose server is unknown are skipped. Optional fields missing from
// older documents stay empty. Server tags are de-duplicated per server and
// empty tags dropped; group memberships are de-duplicated per
// (monitor, group) and group IDs without a group document are ignored.
func buildMetricMetadata(servers []Server, monitors []Monitor, groupNames map[string]string) MetricMetadata {
	var out MetricMetadata
	byID := make(map[string]Server, len(servers))
	for _, srv := range servers {
		byID[srv.ID] = srv
		seen := make(map[string]struct{}, len(srv.Tags))
		for _, tag := range srv.Tags {
			if tag == "" {
				continue
			}
			if _, dup := seen[tag]; dup {
				continue
			}
			seen[tag] = struct{}{}
			out.ServerTags = append(out.ServerTags, ServerTagMeta{ServerID: srv.ID, Tag: tag})
		}
	}
	for _, m := range monitors {
		srv, ok := byID[m.ServerID]
		if !ok {
			continue
		}
		out.Monitors = append(out.Monitors, MonitorMeta{
			ServerID:          m.ServerID,
			ServerName:        srv.Name,
			ServerEnvironment: srv.Environment,
			ServerRegion:      srv.Region,
			MonitorID:         m.ID,
			MonitorName:       m.Name,
			Kind:              m.Kind,
		})
		seen := make(map[string]struct{}, len(m.GroupIDs))
		for _, gid := range m.GroupIDs {
			name, ok := groupNames[gid]
			if !ok {
				continue
			}
			if _, dup := seen[gid]; dup {
				continue
			}
			seen[gid] = struct{}{}
			out.GroupMembers = append(out.GroupMembers, MonitorGroupMeta{
				ServerID:  m.ServerID,
				MonitorID: m.ID,
				GroupID:   gid,
				GroupName: name,
			})
		}
	}
	return out
}

// ListEnabledMonitors returns every enabled monitor that belongs to an enabled
// server. Empty monitor hosts inherit the owning server host for runtime probes.
// The scheduler uses this as the authoritative set of work to run.
func (s *MongoStore) ListEnabledMonitors(ctx context.Context) ([]Monitor, error) {
	cursor, err := s.servers().Find(ctx, bson.M{"enabled": true})
	if err != nil {
		return nil, err
	}
	enabledServers := make([]string, 0)
	serverHosts := make(map[string]string)
	{
		defer cursor.Close(ctx)
		for cursor.Next(ctx) {
			var server Server
			if err := cursor.Decode(&server); err != nil {
				return nil, err
			}
			enabledServers = append(enabledServers, server.ID)
			serverHosts[server.ID] = strings.TrimSpace(server.Host)
		}
		if err := cursor.Err(); err != nil {
			return nil, err
		}
	}
	if len(enabledServers) == 0 {
		return nil, nil
	}

	monCursor, err := s.monitors().Find(ctx, bson.M{"enabled": true, "server_id": bson.M{"$in": enabledServers}})
	if err != nil {
		return nil, err
	}
	defer monCursor.Close(ctx)
	var monitors []Monitor
	if err := monCursor.All(ctx, &monitors); err != nil {
		return nil, err
	}
	applyServerHostFallback(monitors, serverHosts)
	return monitors, nil
}

func applyServerHostFallback(monitors []Monitor, serverHosts map[string]string) {
	for i := range monitors {
		if strings.TrimSpace(monitors[i].Host) != "" {
			continue
		}
		monitors[i].Host = serverHosts[monitors[i].ServerID]
	}
}

// SaveCheckResult persists a single probe outcome, updates the owning monitor's
// current status and timestamps, and recomputes the server's aggregated health.
// It returns the monitor's previous status (before this result), enabling the
// caller to drive transition-based behavior such as alert dispatch. The
// returned previous status is empty when no prior status was recorded.
func (s *MongoStore) SaveCheckResult(ctx context.Context, result CheckResult) (string, error) {
	if result.ID == "" {
		result.ID = "res_" + uuid.NewString()
	}
	if _, err := s.results().InsertOne(ctx, result); err != nil {
		return "", err
	}

	now := time.Now().UTC()
	update := bson.M{"status": result.Status, "last_check_at": result.EndedAt, "updated_at": now}
	if result.Certificate != nil {
		update["certificate"] = result.Certificate
	}

	var current Monitor
	var prevStatus string
	monitorFilter := bson.M{"server_id": result.ServerID, "id": result.MonitorID}
	err := s.monitors().FindOne(ctx, monitorFilter).Decode(&current)
	if err == nil {
		prevStatus = current.Status
		if normalizeStatus(current.Status) != normalizeStatus(result.Status) {
			update["last_status_change_at"] = now
		}
	}
	if _, err := s.monitors().UpdateOne(ctx, monitorFilter, bson.M{"$set": update}); err != nil {
		return prevStatus, err
	}

	// Recompute and persist server-level aggregated health.
	if _, err := s.GetServerHealth(ctx, result.ServerID); err != nil {
		return prevStatus, err
	}
	return prevStatus, nil
}
