package statusview_test

import (
	"context"
	"slices"
	"testing"

	"github.com/orvice/neo-line/internal/statusview"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
)

func fixture() *storetest.Memory {
	mem := storetest.NewMemory()
	g := []string{"g1"}
	mem.Seed(
		[]store.Server{
			{ID: "pub", Name: "pub", Enabled: true, Visibility: store.VisibilityPublic},
			{ID: "priv", Name: "priv", Enabled: true, Visibility: store.VisibilityLoginRequired},
			{ID: "legacy", Name: "legacy", Enabled: true},
			{ID: "off", Name: "off", Enabled: false},
		},
		[]store.Monitor{
			{ID: "pub-pub", ServerID: "pub", Enabled: true, GroupIDs: g, Visibility: store.VisibilityPublic},
			{ID: "pub-priv", ServerID: "pub", Enabled: true, GroupIDs: g, Visibility: store.VisibilityLoginRequired},
			{ID: "pub-off", ServerID: "pub", Enabled: false, GroupIDs: g},
			{ID: "priv-pub", ServerID: "priv", Enabled: true, GroupIDs: g, Visibility: store.VisibilityPublic},
			{ID: "legacy-mon", ServerID: "legacy", Enabled: true, GroupIDs: g},
			{ID: "off-mon", ServerID: "off", Enabled: true, GroupIDs: g},
			{ID: "ungrouped", ServerID: "pub", Enabled: true},
		},
		[]store.MonitorGroup{{ID: "g1", Name: "g1"}},
	)
	return mem
}

func ids(o statusview.Overview) []string {
	var out []string
	for _, g := range o.Groups {
		for _, s := range g.Servers {
			for _, m := range s.Monitors {
				out = append(out, m.ID)
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestBuildFiltersByAudience(t *testing.T) {
	mem := fixture()

	pub, err := statusview.Build(context.Background(), mem, statusview.AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(pub), []string{"legacy-mon", "pub-pub"}; !slices.Equal(got, want) {
		t.Fatalf("public = %v, want %v", got, want)
	}

	member, err := statusview.Build(context.Background(), mem, statusview.AudienceMember)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(member), []string{"legacy-mon", "priv-pub", "pub-priv", "pub-pub"}; !slices.Equal(got, want) {
		t.Fatalf("member = %v, want %v", got, want)
	}
}

func TestBuildNeverReadsHistoryOfHiddenMonitorsForVisitors(t *testing.T) {
	mem := fixture()
	if _, err := statusview.Build(context.Background(), mem, statusview.AudiencePublic); err != nil {
		t.Fatal(err)
	}
	for _, read := range mem.UptimeReads {
		if read == "pub/pub-priv" || read == "priv/priv-pub" {
			t.Fatalf("uptime history of hidden monitor %s was read for an anonymous overview", read)
		}
	}
}

func TestBuildMarksEffectiveVisibility(t *testing.T) {
	member, err := statusview.Build(context.Background(), fixture(), statusview.AudienceMember)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"pub-pub":    store.VisibilityPublic,
		"pub-priv":   store.VisibilityLoginRequired,
		"priv-pub":   store.VisibilityLoginRequired, // server restriction wins
		"legacy-mon": store.VisibilityPublic,
	}
	for _, g := range member.Groups {
		for _, s := range g.Servers {
			for _, m := range s.Monitors {
				if m.Visibility != want[m.ID] {
					t.Errorf("%s visibility = %q, want %q", m.ID, m.Visibility, want[m.ID])
				}
			}
		}
	}
}
