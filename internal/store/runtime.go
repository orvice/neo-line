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

// ListMonitorMeta returns the ID/display-name pair of every configured monitor
// together with its owning server, regardless of enabled state, so metric
// series that outlive a disable can still be resolved to names. Monitors whose
// server no longer exists are skipped.
func (s *MongoStore) ListMonitorMeta(ctx context.Context) ([]MonitorMeta, error) {
	srvCursor, err := s.servers().Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"id": 1, "name": 1, "environment": 1, "region": 1}))
	if err != nil {
		return nil, err
	}
	defer srvCursor.Close(ctx)
	servers := make(map[string]Server)
	for srvCursor.Next(ctx) {
		var server Server
		if err := srvCursor.Decode(&server); err != nil {
			return nil, err
		}
		servers[server.ID] = server
	}
	if err := srvCursor.Err(); err != nil {
		return nil, err
	}

	monCursor, err := s.monitors().Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"id": 1, "server_id": 1, "name": 1, "kind": 1}))
	if err != nil {
		return nil, err
	}
	defer monCursor.Close(ctx)
	var monitors []Monitor
	for monCursor.Next(ctx) {
		var m Monitor
		if err := monCursor.Decode(&m); err != nil {
			return nil, err
		}
		monitors = append(monitors, m)
	}
	if err := monCursor.Err(); err != nil {
		return nil, err
	}
	return buildMonitorMeta(servers, monitors), nil
}

// buildMonitorMeta joins monitors to their servers by ID. Monitors whose
// server is unknown are skipped. Optional fields missing from older documents
// stay empty.
func buildMonitorMeta(servers map[string]Server, monitors []Monitor) []MonitorMeta {
	var out []MonitorMeta
	for _, m := range monitors {
		srv, ok := servers[m.ServerID]
		if !ok {
			continue
		}
		out = append(out, MonitorMeta{
			ServerID:          m.ServerID,
			ServerName:        srv.Name,
			ServerEnvironment: srv.Environment,
			ServerRegion:      srv.Region,
			MonitorID:         m.ID,
			MonitorName:       m.Name,
			Kind:              m.Kind,
		})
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
