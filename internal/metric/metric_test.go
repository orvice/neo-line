package metric

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func expectInfo(t *testing.T, c *monitorInfoCollector, want string) {
	t.Helper()
	header := "# HELP neoline_monitor_info Display names and descriptive attributes of monitors and their servers (value is always 1). Join on server_id and monitor_id.\n# TYPE neoline_monitor_info gauge\n"
	if err := testutil.CollectAndCompare(c, strings.NewReader(header+want), "neoline_monitor_info"); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorInfoNormalScrape(t *testing.T) {
	c := newMonitorInfoCollector()
	c.Replace([]MonitorInfoEntry{
		{ServerID: "s1", ServerName: "web", MonitorID: "m1", MonitorName: "https"},
		{ServerID: "s1", ServerName: "web", MonitorID: "m2", MonitorName: "https"}, // same name, distinct ID
		{ServerID: "s2", ServerName: "web", MonitorID: "m1", MonitorName: "https"}, // same names, distinct server
	})
	expectInfo(t, c, `neoline_monitor_info{kind="",monitor_id="m1",monitor_name="https",server_environment="",server_id="s1",server_name="web",server_region=""} 1
neoline_monitor_info{kind="",monitor_id="m2",monitor_name="https",server_environment="",server_id="s1",server_name="web",server_region=""} 1
neoline_monitor_info{kind="",monitor_id="m1",monitor_name="https",server_environment="",server_id="s2",server_name="web",server_region=""} 1
`)
}

func TestMonitorInfoRenameAndDeleteDropOldSeries(t *testing.T) {
	c := newMonitorInfoCollector()
	c.Replace([]MonitorInfoEntry{
		{ServerID: "s1", ServerName: "old", MonitorID: "m1", MonitorName: "a"},
		{ServerID: "s1", ServerName: "old", MonitorID: "m2", MonitorName: "b"},
	})

	// Rename server and monitor m1, delete m2.
	c.Replace([]MonitorInfoEntry{
		{ServerID: "s1", ServerName: "new", MonitorID: "m1", MonitorName: "a2"},
	})
	expectInfo(t, c, `neoline_monitor_info{kind="",monitor_id="m1",monitor_name="a2",server_environment="",server_id="s1",server_name="new",server_region=""} 1
`)

	// Delete everything.
	c.Replace(nil)
	if n := testutil.CollectAndCount(c); n != 0 {
		t.Fatalf("series after delete = %d, want 0", n)
	}
}

func TestMonitorInfoOnePerIDPair(t *testing.T) {
	c := newMonitorInfoCollector()
	c.Replace([]MonitorInfoEntry{
		{ServerID: "s1", ServerName: "first", MonitorID: "m1", MonitorName: "a"},
		{ServerID: "s1", ServerName: "second", MonitorID: "m1", MonitorName: "b"},
		{ServerID: "", ServerName: "x", MonitorID: "m9", MonitorName: "x"},
	})
	expectInfo(t, c, `neoline_monitor_info{kind="",monitor_id="m1",monitor_name="a",server_environment="",server_id="s1",server_name="first",server_region=""} 1
`)
}

func TestMonitorInfoExtraAttributes(t *testing.T) {
	c := newMonitorInfoCollector()
	c.Replace([]MonitorInfoEntry{
		{ServerID: "s1", ServerName: "web", ServerEnvironment: "prod", ServerRegion: "ap-east", MonitorID: "m1", MonitorName: "https", Kind: "https"},
		// Older config without the optional fields.
		{ServerID: "s2", ServerName: "legacy", MonitorID: "m2", MonitorName: "ping"},
	})
	expectInfo(t, c, `neoline_monitor_info{kind="https",monitor_id="m1",monitor_name="https",server_environment="prod",server_id="s1",server_name="web",server_region="ap-east"} 1
neoline_monitor_info{kind="",monitor_id="m2",monitor_name="ping",server_environment="",server_id="s2",server_name="legacy",server_region=""} 1
`)
}

func TestMonitorInfoAttributeUpdateDropsOldLabelCombination(t *testing.T) {
	c := newMonitorInfoCollector()
	c.Replace([]MonitorInfoEntry{
		{ServerID: "s1", ServerName: "web", ServerEnvironment: "staging", ServerRegion: "us", MonitorID: "m1", MonitorName: "a", Kind: "tcp"},
	})
	// Environment, region and kind change; the old label combination must go.
	c.Replace([]MonitorInfoEntry{
		{ServerID: "s1", ServerName: "web", ServerEnvironment: "prod", ServerRegion: "eu", MonitorID: "m1", MonitorName: "a", Kind: "https"},
	})
	expectInfo(t, c, `neoline_monitor_info{kind="https",monitor_id="m1",monitor_name="a",server_environment="prod",server_id="s1",server_name="web",server_region="eu"} 1
`)
	if n := testutil.CollectAndCount(c); n != 1 {
		t.Fatalf("series = %d, want exactly 1 per ID pair", n)
	}
}

func TestMonitorInfoInvalidUTF8IsSanitized(t *testing.T) {
	c := newMonitorInfoCollector()
	c.Replace([]MonitorInfoEntry{{ServerID: "s1", ServerName: "a\xffb", MonitorID: "m1", MonitorName: "ok"}})
	if n, err := testutil.GatherAndCount(registryWith(t, c), "neoline_monitor_info"); err != nil || n != 1 {
		t.Fatalf("gather count=%d err=%v, want 1 series and no error", n, err)
	}
}

func TestMonitorInfoDoesNotChangeExistingMetricLabels(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(MonitorStatus, CertificateDaysRemaining)
	MonitorStatus.WithLabelValues("m1", "s1", "tcp").Set(1)
	CertificateDaysRemaining.WithLabelValues("m1", "s1").Set(30)
	defer MonitorStatus.Reset()
	defer CertificateDaysRemaining.Reset()

	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"neoline_monitor_status":             {"kind", "monitor_id", "server_id"},
		"neoline_certificate_days_remaining": {"monitor_id", "server_id"},
	}
	for _, mf := range mfs {
		var got []string
		for _, l := range mf.GetMetric()[0].GetLabel() {
			got = append(got, l.GetName())
		}
		if strings.Join(got, ",") != strings.Join(want[mf.GetName()], ",") {
			t.Errorf("%s labels = %v, want %v", mf.GetName(), got, want[mf.GetName()])
		}
	}
}

func registryWith(t *testing.T, c prometheus.Collector) *prometheus.Registry {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	return reg
}
