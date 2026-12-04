package configio

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// legacyDocument is an export written before visibility existed: no
// "visibility" key anywhere.
const legacyDocument = `{
  "version": 1,
  "servers": [{
    "id": "srv_1", "name": "web-1", "host": "10.0.0.1", "enabled": true,
    "monitors": [{"id": "mon_1", "name": "api", "kind": "tcp", "port": 443, "enabled": true,
                  "tls_verify": true, "interval_seconds": 60, "timeout_seconds": 5, "retries": 3}]
  }]
}`

func importRaw(t *testing.T, fs *fakeStore, doc string, mode Mode) Report {
	t.Helper()
	report, err := Import(context.Background(), fs, []byte(doc), Options{Mode: mode})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	return report
}

func TestLegacyImportDefaultsToPublic(t *testing.T) {
	fs := &fakeStore{}
	report := importRaw(t, fs, legacyDocument, ModeUpsert)
	if len(report.Errors) != 0 {
		t.Fatalf("errors: %+v", report.Errors)
	}
	if got := fs.servers[0].Visibility; got != store.VisibilityPublic {
		t.Fatalf("server visibility = %q, want public", got)
	}
	if got := fs.monitors[0].Visibility; got != store.VisibilityPublic {
		t.Fatalf("monitor visibility = %q, want public", got)
	}
}

func TestLegacyImportKeepsExistingRestriction(t *testing.T) {
	fs := &fakeStore{
		servers:  []store.Server{{ID: "srv_1", Name: "web-1", Host: "10.0.0.1", Enabled: true, Visibility: store.VisibilityLoginRequired}},
		monitors: []store.Monitor{{ID: "mon_1", ServerID: "srv_1", Name: "api", Kind: "tcp", Enabled: true, Visibility: store.VisibilityLoginRequired}},
	}
	report := importRaw(t, fs, legacyDocument, ModeUpsert)
	if report.Summary.Servers.Updated != 1 || report.Summary.Monitors.Updated != 1 {
		t.Fatalf("expected both to be updated, got %+v", report.Summary)
	}
	if got := fs.servers[0].Visibility; got != store.VisibilityLoginRequired {
		t.Fatalf("server visibility = %q, want login_required preserved", got)
	}
	if got := fs.monitors[0].Visibility; got != store.VisibilityLoginRequired {
		t.Fatalf("monitor visibility = %q, want login_required preserved", got)
	}
}

func TestImportExplicitVisibilityOverridesExisting(t *testing.T) {
	fs := &fakeStore{
		servers: []store.Server{{ID: "srv_1", Name: "web-1", Host: "h", Enabled: true, Visibility: store.VisibilityLoginRequired}},
	}
	doc := strings.Replace(legacyDocument, `"enabled": true,
    "monitors"`, `"enabled": true, "visibility": "public",
    "monitors"`, 1)
	importRaw(t, fs, doc, ModeUpsert)
	if got := fs.servers[0].Visibility; got != store.VisibilityPublic {
		t.Fatalf("server visibility = %q, want public", got)
	}
}

func TestImportRejectsUnknownVisibility(t *testing.T) {
	for name, doc := range map[string]string{
		"server": strings.Replace(legacyDocument, `"enabled": true,
    "monitors"`, `"enabled": true, "visibility": "members",
    "monitors"`, 1),
		"monitor": strings.Replace(legacyDocument, `"kind": "tcp",`, `"kind": "tcp", "visibility": "everyone",`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			fs := &fakeStore{}
			report := importRaw(t, fs, doc, ModeUpsert)
			if report.Summary.Servers.Failed+report.Summary.Monitors.Failed == 0 || len(report.Errors) == 0 {
				t.Fatalf("expected a failure, got %+v / %+v", report.Summary, report.Errors)
			}
			if !strings.Contains(report.Errors[0].Message, "visibility") {
				t.Fatalf("message = %q", report.Errors[0].Message)
			}
			if fs.writes != 0 && name == "server" {
				t.Fatal("invalid server must not be written")
			}
		})
	}
}

func TestImportDryRunValidatesVisibility(t *testing.T) {
	fs := &fakeStore{}
	doc := strings.Replace(legacyDocument, `"kind": "tcp",`, `"kind": "tcp", "visibility": "everyone",`, 1)
	report, err := Import(context.Background(), fs, []byte(doc), Options{Mode: ModeUpsert, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Summary.Monitors.Failed != 1 {
		t.Fatalf("dry run should flag the invalid monitor, got %+v", report.Summary)
	}
}

func TestExportWritesConcreteVisibilityAndRoundTrips(t *testing.T) {
	src := &fakeStore{
		servers: []store.Server{
			{ID: "srv_pub", Name: "p", Host: "h", Enabled: true}, // legacy record: empty
			{ID: "srv_priv", Name: "q", Host: "h", Enabled: true, Visibility: store.VisibilityLoginRequired},
		},
		monitors: []store.Monitor{
			{ID: "m1", ServerID: "srv_pub", Name: "m1", Kind: "tcp", Enabled: true, Visibility: store.VisibilityLoginRequired},
			{ID: "m2", ServerID: "srv_pub", Name: "m2", Kind: "tcp", Enabled: true},
		},
	}
	data, err := Export(context.Background(), src, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	exported := string(data)
	if strings.Count(exported, `"visibility": "login_required"`) != 2 || strings.Count(exported, `"visibility": "public"`) != 2 {
		t.Fatalf("export must carry a concrete visibility on every server and monitor:\n%s", exported)
	}

	dst := &fakeStore{}
	if report, err := Import(context.Background(), dst, data, Options{Mode: ModeUpsert}); err != nil || len(report.Errors) != 0 {
		t.Fatalf("re-import: %v %+v", err, report.Errors)
	}
	gotServers := map[string]string{}
	for _, s := range dst.servers {
		gotServers[s.ID] = s.Visibility
	}
	if gotServers["srv_pub"] != store.VisibilityPublic || gotServers["srv_priv"] != store.VisibilityLoginRequired {
		t.Fatalf("servers after round trip: %v", gotServers)
	}
	gotMonitors := map[string]string{}
	for _, m := range dst.monitors {
		gotMonitors[m.ID] = m.Visibility
	}
	if gotMonitors["m1"] != store.VisibilityLoginRequired || gotMonitors["m2"] != store.VisibilityPublic {
		t.Fatalf("monitors after round trip: %v", gotMonitors)
	}
}
