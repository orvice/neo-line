// Package bootstrap wires DDNS IP tracking runtime components for the
// neo-line server entrypoint.
package bootstrap

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/store"
)

// EnsureServerIPHistoryIndexes creates the MongoDB indexes backing DDNS IP
// tracking, including the retention TTL index on server_ip_history. Zero
// retentionDays keeps the default retention window.
func EnsureServerIPHistoryIndexes(ctx context.Context, mongoStore *store.MongoStore, retentionDays int) error {
	if err := mongoStore.EnsureServerIPHistoryIndexes(ctx, retentionDays); err != nil {
		return fmt.Errorf("ensure server ip history indexes: %w", err)
	}
	return nil
}

// IPHistoryConfig holds the optional runtime parameters of the DDNS observation
// worker. Everything else about IP tracking (which Servers are tracked, their
// DDNS host and cadence) lives in MongoDB, which stays the authority.
type IPHistoryConfig struct {
	// Enabled gates the background sampler. Nil enables it: the worker only
	// queries DNS for Servers that an admin explicitly configured, so an
	// unconfigured deployment stays idle.
	Enabled *bool
	// RetentionDays is the server_ip_history retention window. Zero keeps
	// store.DefaultIPHistoryRetentionDays (365 days).
	RetentionDays int
	// DNSServers overrides the recursive resolvers. Empty reads
	// /etc/resolv.conf.
	DNSServers []string
	// DNSTimeoutSeconds bounds one lookup. Zero keeps the resolver default.
	DNSTimeoutSeconds int
	// MinSampleIntervalSeconds / MaxSampleIntervalSeconds clamp the cadence
	// derived from the observed DNS TTL. Zero keeps 60s / 300s.
	MinSampleIntervalSeconds int
	MaxSampleIntervalSeconds int
	// PollIntervalSeconds is how often the worker looks for due trackers.
	PollIntervalSeconds int
	// LeaseDurationSeconds is how long one replica owns a tracker per attempt.
	LeaseDurationSeconds int
}

// EnabledOrDefault reports whether the background sampler should run.
func (c IPHistoryConfig) EnabledOrDefault() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// IPHistoryRuntime holds the wired DDNS observation engine.
type IPHistoryRuntime struct {
	Manager *iphistory.Manager
}

// InitIPHistory builds the DDNS observation engine. It returns a nil runtime
// without an error when the worker is disabled, so the caller can start it
// unconditionally. A resolver that cannot be built is a real error: the caller
// decides whether that is fatal.
func InitIPHistory(cfg IPHistoryConfig, mongoStore *store.MongoStore, logger *slog.Logger) (*IPHistoryRuntime, error) {
	if !cfg.EnabledOrDefault() {
		return nil, nil
	}
	if mongoStore == nil {
		return nil, fmt.Errorf("init ip history: mongo store is required")
	}
	resolver, err := iphistory.NewSystemResolver(iphistory.ResolverConfig{
		Servers: cfg.DNSServers,
		Timeout: time.Duration(cfg.DNSTimeoutSeconds) * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("init ip history resolver: %w", err)
	}
	schedule := iphistory.Schedule{
		MinInterval: time.Duration(cfg.MinSampleIntervalSeconds) * time.Second,
		MaxInterval: time.Duration(cfg.MaxSampleIntervalSeconds) * time.Second,
	}
	manager := iphistory.NewManager(mongoStore, resolver, iphistory.Config{
		Schedule:      schedule,
		LeaseDuration: time.Duration(cfg.LeaseDurationSeconds) * time.Second,
		PollInterval:  time.Duration(cfg.PollIntervalSeconds) * time.Second,
		RetentionDays: cfg.RetentionDays,
	})
	if logger != nil {
		manager.SetLogger(logger.With("component", "iphistory"))
	}
	return &IPHistoryRuntime{Manager: manager}, nil
}

// StartBackground starts the sampling worker until ctx is canceled.
func (r *IPHistoryRuntime) StartBackground(ctx context.Context) {
	if r == nil || r.Manager == nil {
		return
	}
	r.Manager.StartBackground(ctx)
}

// StopClaiming stops this replica from taking new tracker leases. In-flight
// observations still finish and commit, which is why shutdown stops admission
// before cancelling the worker context.
func (r *IPHistoryRuntime) StopClaiming() {
	if r == nil || r.Manager == nil {
		return
	}
	r.Manager.StopClaiming()
}

// Retention exposes the effective history retention window (startup log and
// diagnostics).
func (r *IPHistoryRuntime) Retention() iphistory.Retention {
	if r == nil || r.Manager == nil {
		return iphistory.Retention{}
	}
	return r.Manager.Retention()
}

// ManagerOrNil returns the observation manager, or nil when the worker is
// disabled or the runtime was never built. Callers pass the result straight to
// the API and MCP layers, which treat nil as "feature disabled".
func (r *IPHistoryRuntime) ManagerOrNil() *iphistory.Manager {
	if r == nil {
		return nil
	}
	return r.Manager
}

// Teardown stops claiming new trackers and waits for in-flight observations so
// no DNS result is written to a closed MongoDB client.
func (r *IPHistoryRuntime) Teardown(ctx context.Context) {
	if r == nil || r.Manager == nil {
		return
	}
	r.Manager.StopClaiming()
	r.Manager.WaitForInflight(ctx)
}
