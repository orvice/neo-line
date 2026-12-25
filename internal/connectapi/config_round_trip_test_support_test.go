package connectapi

import (
	"context"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// configRoundTripStore is the minimal in-memory configio.Store used by the
// DataService regression test. It answers only the config surfaces export and
// import need, and has no automation surface at all — which is exactly the point:
// the round trip must complete without one.
type configRoundTripStore struct {
	now time.Time
}

func newConfigRoundTripStore() *configRoundTripStore {
	return &configRoundTripStore{now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
}

func (s *configRoundTripStore) GetSettings(context.Context) (store.Settings, error) {
	return store.Settings{SiteName: "neo-line", StatusPageTitle: "Status"}, nil
}

func (s *configRoundTripStore) UpdateSettings(_ context.Context, settings store.Settings) (store.Settings, error) {
	return settings, nil
}

func (s *configRoundTripStore) ListNotifyGroups(context.Context, int64, string) ([]store.NotifyGroup, string, error) {
	return nil, "", nil
}

func (s *configRoundTripStore) CreateNotifyGroup(_ context.Context, group store.NotifyGroup) (store.NotifyGroup, error) {
	return group, nil
}

func (s *configRoundTripStore) UpdateNotifyGroup(_ context.Context, _ string, group store.NotifyGroup) (store.NotifyGroup, error) {
	return group, nil
}

func (s *configRoundTripStore) ListMonitorGroups(context.Context, int64, string) ([]store.MonitorGroup, string, error) {
	return nil, "", nil
}

func (s *configRoundTripStore) CreateMonitorGroup(_ context.Context, group store.MonitorGroup) (store.MonitorGroup, error) {
	return group, nil
}

func (s *configRoundTripStore) UpdateMonitorGroup(_ context.Context, _ string, group store.MonitorGroup) (store.MonitorGroup, error) {
	return group, nil
}

func (s *configRoundTripStore) ListServers(context.Context, string, []string, int64, string) ([]store.Server, string, error) {
	return nil, "", nil
}

func (s *configRoundTripStore) CreateServer(_ context.Context, server store.Server) (store.Server, error) {
	return server, nil
}

func (s *configRoundTripStore) UpdateServer(_ context.Context, _ string, server store.Server) (store.Server, error) {
	return server, nil
}

func (s *configRoundTripStore) ListMonitors(context.Context, string, int64, string) ([]store.Monitor, string, error) {
	return nil, "", nil
}

func (s *configRoundTripStore) CreateMonitor(_ context.Context, _ string, monitor store.Monitor) (store.Monitor, error) {
	return monitor, nil
}

func (s *configRoundTripStore) UpdateMonitor(_ context.Context, _, _ string, monitor store.Monitor) (store.Monitor, error) {
	return monitor, nil
}
