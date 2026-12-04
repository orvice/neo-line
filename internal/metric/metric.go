// Package metric defines and registers the Prometheus metrics exposed by
// neo-line. Metrics are registered against the Butterfly-managed Prometheus
// registry, which the framework serves at /metrics on its dedicated port.
package metric

import (
	"strings"
	"sync"

	"butterfly.orx.me/core/observe/otel"
	"github.com/orvice/neo-line/internal/store"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	// ProbesTotal counts probe executions partitioned by monitor kind and
	// resulting health status.
	ProbesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "neoline_probe_total",
			Help: "Total number of monitor probes executed.",
		},
		[]string{"kind", "status"},
	)

	// ProbeDuration tracks probe wall-clock latency in seconds per monitor kind.
	ProbeDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "neoline_probe_duration_seconds",
			Help:    "Monitor probe duration in seconds.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"kind"},
	)

	// ProbeErrorsTotal counts failed probes partitioned by kind and the stage
	// (dns/tcp/tls/http/timeout) at which the failure was classified.
	ProbeErrorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "neoline_probe_errors_total",
			Help: "Total number of failed monitor probes by error stage.",
		},
		[]string{"kind", "stage"},
	)

	// StatusChangesTotal counts monitor status transitions.
	StatusChangesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "neoline_monitor_status_changes_total",
			Help: "Total number of monitor status transitions.",
		},
		[]string{"kind", "previous_status", "status"},
	)

	// MonitorStatus reports the current health status of each monitor as a
	// numeric code (see StatusCode).
	MonitorStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "neoline_monitor_status",
			Help: "Current monitor health status (0=Unknown,1=Healthy,2=Warning,3=Critical,4=Down).",
		},
		[]string{"monitor_id", "server_id", "kind"},
	)

	// CertificateDaysRemaining reports days until certificate expiry for
	// monitors that observe a peer certificate (url/tls_port).
	CertificateDaysRemaining = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "neoline_certificate_days_remaining",
			Help: "Days remaining until the observed TLS certificate expires.",
		},
		[]string{"monitor_id", "server_id"},
	)

	// EnabledMonitors reports how many monitors are currently enabled.
	EnabledMonitors = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "neoline_enabled_monitors",
			Help: "Number of currently enabled monitors.",
		},
	)

	// ReconcileTotal counts scheduler reconcile ticks.
	ReconcileTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "neoline_scheduler_reconcile_total",
			Help: "Total number of scheduler reconcile ticks.",
		},
	)

	// ServerCertListTotal counts successful ServerCertificateService list calls.
	ServerCertListTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "neoline_server_cert_list_total",
			Help: "Total number of successful Server ListCertificates calls.",
		},
	)

	// ServerCertBundleDownloadTotal counts successful GetCertificateBundle calls.
	ServerCertBundleDownloadTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "neoline_server_cert_bundle_download_total",
			Help: "Total number of successful Server GetCertificateBundle calls.",
		},
	)

	// ManagedCertValidity reports how many ManagedCertificates are in each active
	// validity state. Labels are bounded to the fixed validity vocabulary.
	ManagedCertValidity = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "neoline_managed_cert_validity",
			Help: "Count of ManagedCertificates by active validity state.",
		},
		[]string{"validity"},
	)

	// CertOperationTotal counts certificate operation outcomes by type and result.
	CertOperationTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "neoline_cert_operation_total",
			Help: "Total certificate operations by type and result.",
		},
		[]string{"op_type", "result"},
	)

	// CertRenewFailuresTotal counts renew operation failures (retry or terminal).
	CertRenewFailuresTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "neoline_cert_renew_failures_total",
			Help: "Total failed certificate renew operation attempts.",
		},
	)
)

func init() {
	otel.PrometheusRegistry().MustRegister(
		MonitorInfo,
		ServerTagInfo,
		MonitorGroupMemberInfo,
		ProbesTotal,
		ProbeDuration,
		ProbeErrorsTotal,
		StatusChangesTotal,
		MonitorStatus,
		CertificateDaysRemaining,
		EnabledMonitors,
		ReconcileTotal,
		ServerCertListTotal,
		ServerCertBundleDownloadTotal,
		ManagedCertValidity,
		CertOperationTotal,
		CertRenewFailuresTotal,
	)
}

// RecordCertOperation increments the operation counter for the given type and result.
func RecordCertOperation(opType, result string) {
	CertOperationTotal.WithLabelValues(opType, result).Inc()
}

// RefreshManagedCertValidity sets gauge values for each validity label. Unknown
// validity strings are ignored; labels with zero count are reset to 0.
func RefreshManagedCertValidity(counts map[string]int) {
	for _, v := range []string{"Missing", "Valid", "RenewalDue", "Expired", "Revoked"} {
		ManagedCertValidity.WithLabelValues(v).Set(float64(counts[v]))
	}
}

// StatusCode maps a health status string to the numeric code exported by the
// MonitorStatus gauge.
func StatusCode(status string) float64 {
	switch status {
	case store.StatusHealthy:
		return 1
	case store.StatusWarning:
		return 2
	case store.StatusCritical:
		return 3
	case store.StatusDown:
		return 4
	default:
		return 0
	}
}

// MonitorInfoEntry is one row of monitor display metadata.
type MonitorInfoEntry struct {
	ServerID          string
	ServerName        string
	ServerEnvironment string
	ServerRegion      string
	MonitorID         string
	MonitorName       string
	Kind              string
}

// monitorInfoCollector exports neoline_monitor_info from a snapshot that is
// replaced wholesale on every refresh. Replacing (rather than incrementally
// setting a GaugeVec) guarantees that renamed or deleted monitors disappear in
// one step and that a scrape never observes a half-built set.
type monitorInfoCollector struct {
	desc *prometheus.Desc

	mu      sync.RWMutex
	entries []MonitorInfoEntry
}

// MonitorInfo exposes neoline_monitor_info{server_id,monitor_id,server_name,
// monitor_name,server_environment,server_region,kind} = 1. Names live only in this metadata series so that the
// labels of the health, certificate and probe metrics stay unchanged. Join it
// on (server_id, monitor_id); see docs/features.md for PromQL examples.
var MonitorInfo = newMonitorInfoCollector()

func newMonitorInfoCollector() *monitorInfoCollector {
	return &monitorInfoCollector{
		desc: prometheus.NewDesc(
			"neoline_monitor_info",
			"Display names and descriptive attributes of monitors and their servers (value is always 1). Join on server_id and monitor_id.",
			[]string{"server_id", "monitor_id", "server_name", "monitor_name", "server_environment", "server_region", "kind"},
			nil,
		),
	}
}

// Describe implements prometheus.Collector.
func (c *monitorInfoCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

// Collect implements prometheus.Collector.
func (c *monitorInfoCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	entries := c.entries
	c.mu.RUnlock()
	for _, e := range entries {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, 1,
			e.ServerID, e.MonitorID, e.ServerName, e.MonitorName,
			e.ServerEnvironment, e.ServerRegion, e.Kind)
	}
}

// Replace swaps the exported snapshot. Entries are de-duplicated on
// (server_id, monitor_id), first occurrence wins, so a single scrape target
// never exposes two metadata rows for the same pair. Entries with an empty ID
// are dropped and label values are made valid UTF-8.
func (c *monitorInfoCollector) Replace(entries []MonitorInfoEntry) {
	type key struct{ server, monitor string }
	seen := make(map[key]struct{}, len(entries))
	clean := make([]MonitorInfoEntry, 0, len(entries))
	for _, e := range entries {
		if e.ServerID == "" || e.MonitorID == "" {
			continue
		}
		k := key{e.ServerID, e.MonitorID}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		clean = append(clean, MonitorInfoEntry{
			ServerID:          strings.ToValidUTF8(e.ServerID, "\uFFFD"),
			MonitorID:         strings.ToValidUTF8(e.MonitorID, "\uFFFD"),
			ServerName:        strings.ToValidUTF8(e.ServerName, "\uFFFD"),
			MonitorName:       strings.ToValidUTF8(e.MonitorName, "\uFFFD"),
			ServerEnvironment: strings.ToValidUTF8(e.ServerEnvironment, "\uFFFD"),
			ServerRegion:      strings.ToValidUTF8(e.ServerRegion, "\uFFFD"),
			Kind:              strings.ToValidUTF8(e.Kind, "\uFFFD"),
		})
	}
	c.mu.Lock()
	c.entries = clean
	c.mu.Unlock()
}

// ServerTagEntry is one tag configured on a server.
type ServerTagEntry struct {
	ServerID string
	Tag      string
}

// MonitorGroupMemberEntry is one MonitorGroup membership of a monitor.
type MonitorGroupMemberEntry struct {
	ServerID  string
	MonitorID string
	GroupID   string
	GroupName string
}

// infoCollector exports a metadata series (value always 1) from rows that are
// replaced wholesale on every refresh, so removed tags, renamed groups and
// dropped memberships disappear in one step and a scrape never observes a
// half-built set.
type infoCollector struct {
	desc *prometheus.Desc

	mu   sync.RWMutex
	rows [][]string // label values, in desc label order
}

func newInfoCollector(name, help string, labels ...string) *infoCollector {
	return &infoCollector{desc: prometheus.NewDesc(name, help, labels, nil)}
}

// Describe implements prometheus.Collector.
func (c *infoCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

// Collect implements prometheus.Collector.
func (c *infoCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	rows := c.rows
	c.mu.RUnlock()
	for _, r := range rows {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, 1, r...)
	}
}

// replace swaps the snapshot. Rows are de-duplicated on their first n label
// values (the identity), first occurrence wins; rows with an empty identity
// value are dropped and every label value is made valid UTF-8.
func (c *infoCollector) replace(rows [][]string, identity int) {
	seen := make(map[string]struct{}, len(rows))
	clean := make([][]string, 0, len(rows))
rows:
	for _, r := range rows {
		for _, v := range r[:identity] {
			if v == "" {
				continue rows
			}
		}
		k := strings.Join(r[:identity], "\x00")
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		row := make([]string, len(r))
		for i, v := range r {
			row[i] = strings.ToValidUTF8(v, "\uFFFD")
		}
		clean = append(clean, row)
	}
	c.mu.Lock()
	c.rows = clean
	c.mu.Unlock()
}

// ServerTagCollector exports neoline_server_tag_info.
type ServerTagCollector struct{ *infoCollector }

// MonitorGroupMemberCollector exports neoline_monitor_group_member_info.
type MonitorGroupMemberCollector struct{ *infoCollector }

// ServerTagInfo exposes neoline_server_tag_info{server_id,tag} = 1, one series
// per server and tag. A server without tags has no series. Filter servers by
// tag with a join on server_id; see docs/features.md for PromQL examples.
var ServerTagInfo = newServerTagCollector()

// MonitorGroupMemberInfo exposes neoline_monitor_group_member_info{server_id,
// monitor_id,group_id,group_name} = 1, one series per monitor and group it
// belongs to. An ungrouped monitor has no series; a monitor in several groups
// has one series per group. Join on (server_id, monitor_id); the group ID is
// the stable key and the name is for display only.
var MonitorGroupMemberInfo = newMonitorGroupMemberCollector()

func newServerTagCollector() *ServerTagCollector {
	return &ServerTagCollector{newInfoCollector(
		"neoline_server_tag_info",
		"Tags configured on servers (value is always 1). One series per server and tag; join on server_id.",
		"server_id", "tag",
	)}
}

func newMonitorGroupMemberCollector() *MonitorGroupMemberCollector {
	return &MonitorGroupMemberCollector{newInfoCollector(
		"neoline_monitor_group_member_info",
		"MonitorGroup membership of monitors (value is always 1). One series per monitor and group; join on server_id and monitor_id, filter on group_id.",
		"server_id", "monitor_id", "group_id", "group_name",
	)}
}

// Replace swaps the exported snapshot. Entries are de-duplicated on
// (server_id, tag); entries with an empty server ID or tag are dropped.
func (c *ServerTagCollector) Replace(entries []ServerTagEntry) {
	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, []string{e.ServerID, e.Tag})
	}
	c.replace(rows, 2)
}

// Replace swaps the exported snapshot. Entries are de-duplicated on
// (server_id, monitor_id, group_id), first occurrence wins, so a membership
// never produces two series; entries with an empty ID are dropped.
func (c *MonitorGroupMemberCollector) Replace(entries []MonitorGroupMemberEntry) {
	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, []string{e.ServerID, e.MonitorID, e.GroupID, e.GroupName})
	}
	c.replace(rows, 3)
}
