package metric

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// The repository was renamed neo-line -> FishOps. Prometheus metric names are a
// published contract: existing dashboards, recording rules and alerting rules
// query them by name. This test pins the names this package registers, so a
// rename pass cannot silently drop a series out of the dashboards.
//
// It reads the descriptors rather than gathering samples: a Vec with no observed
// children produces no metric family, so a gather-based check would silently
// assert nothing for most of these series.
func TestMetricNamesKeepThePreRenamePrefix(t *testing.T) {
	names := describedNames(t)
	if len(names) < 10 {
		t.Fatalf("only %d metric names were described, so this test asserted almost nothing", len(names))
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "neoline_") {
			t.Errorf("metric %q no longer starts with neoline_: dashboards and alert rules query that prefix", name)
		}
		if strings.Contains(strings.ToLower(name), "fishops") {
			t.Errorf("metric %q was renamed to the product name; Prometheus names are a published contract", name)
		}
	}
}

// TestRegisteredNamesAreStable pins the exact set of series that dashboards,
// alert rules and the importable example in docs/grafana query. Removing one is
// a breaking change for every consumer, so it must be a deliberate edit to this
// list rather than a side effect of a rename.
func TestRegisteredNamesAreStable(t *testing.T) {
	want := []string{
		"neoline_probe_total",
		"neoline_probe_duration_seconds",
		"neoline_probe_errors_total",
		"neoline_monitor_status_changes_total",
		"neoline_monitor_status",
		"neoline_certificate_days_remaining",
		"neoline_enabled_monitors",
		"neoline_scheduler_reconcile_total",
		"neoline_server_cert_list_total",
		"neoline_server_cert_bundle_download_total",
		"neoline_managed_cert_validity",
		"neoline_cert_operation_total",
		"neoline_cert_renew_failures_total",
		"neoline_monitor_info",
		"neoline_server_tag_info",
		"neoline_monitor_group_member_info",
	}
	got := make(map[string]bool)
	for _, name := range describedNames(t) {
		got[name] = true
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("metric %q is no longer registered: dashboards and alert rules depend on it", name)
		}
	}
}

// describedNames collects the fully-qualified name of every metric this package
// registers on the application registry.
func describedNames(t *testing.T) []string {
	t.Helper()
	collectors := []prometheus.Collector{
		MonitorInfo, ServerTagInfo, MonitorGroupMemberInfo,
		ProbesTotal, ProbeDuration, ProbeErrorsTotal, StatusChangesTotal,
		MonitorStatus, CertificateDaysRemaining, EnabledMonitors, ReconcileTotal,
		ServerCertListTotal, ServerCertBundleDownloadTotal, ManagedCertValidity,
		CertOperationTotal, CertRenewFailuresTotal,
	}
	var names []string
	for _, c := range collectors {
		ch := make(chan *prometheus.Desc, 8)
		go func(c prometheus.Collector) {
			c.Describe(ch)
			close(ch)
		}(c)
		for desc := range ch {
			const prefix = `fqName: "`
			s := desc.String()
			i := strings.Index(s, prefix)
			if i < 0 {
				continue
			}
			rest := s[i+len(prefix):]
			j := strings.IndexByte(rest, '"')
			if j < 0 {
				continue
			}
			names = append(names, rest[:j])
		}
	}
	return names
}
