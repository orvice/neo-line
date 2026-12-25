package k8s

import (
	"errors"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// TestPermissionLadder pins the ordering: write implies read, none implies
// nothing, and an unknown value satisfies nothing.
func TestPermissionLadder(t *testing.T) {
	cases := []struct {
		have Permission
		want Permission
		ok   bool
	}{
		{PermissionNone, PermissionNone, true},
		{PermissionNone, PermissionRead, false},
		{PermissionNone, PermissionWrite, false},
		{PermissionRead, PermissionNone, true},
		{PermissionRead, PermissionRead, true},
		{PermissionRead, PermissionWrite, false},
		{PermissionWrite, PermissionNone, true},
		{PermissionWrite, PermissionRead, true},
		{PermissionWrite, PermissionWrite, true},
		{Permission("bogus"), PermissionRead, false},
		{PermissionRead, Permission("bogus"), false},
	}
	for _, c := range cases {
		if got := c.have.Allows(c.want); got != c.ok {
			t.Errorf("%q allows %q = %v, want %v", c.have, c.want, got, c.ok)
		}
	}
}

// TestParsePermissionRejectsUnknownValues proves a typo cannot widen access.
func TestParsePermissionRejectsUnknownValues(t *testing.T) {
	for _, raw := range []string{"", "Read ", "write!", "admin", "all"} {
		if raw == "Read " {
			// Surrounding whitespace is normalised, not rejected.
			p, err := ParsePermission(raw)
			if err != nil || p != PermissionRead {
				t.Errorf("parse %q = %q, %v; want read", raw, p, err)
			}
			continue
		}
		if _, err := ParsePermission(raw); !errors.Is(err, ErrPermissionInvalid) {
			t.Errorf("parse %q: %v, want ErrPermissionInvalid", raw, err)
		}
	}
	if p, err := ParsePermission(" WRITE "); err != nil || p != PermissionWrite {
		t.Errorf("parse write = %q, %v", p, err)
	}
}

// TestHistoricalMcpTokenDefaultsToNone is the fail-closed default for tokens
// stored before the field existed: an absent or unrecognised value grants
// nothing.
func TestHistoricalMcpTokenDefaultsToNone(t *testing.T) {
	for _, stored := range []string{"", "  ", "rubbish", "admin", "RW"} {
		if got := McpTokenPermission(stored); got != PermissionNone {
			t.Errorf("stored %q maps to %q, want none", stored, got)
		}
	}
	if got := McpTokenPermission("read"); got != PermissionRead {
		t.Errorf("read maps to %q", got)
	}
	if got := McpTokenPermission("write"); got != PermissionWrite {
		t.Errorf("write maps to %q", got)
	}
}

// TestConsoleRolePermissions pins the console role mapping, including that
// unrelated roles get nothing.
func TestConsoleRolePermissions(t *testing.T) {
	cases := map[string]Permission{
		store.RoleAdmin:                  PermissionWrite,
		RoleK8sOperator:                  PermissionWrite,
		RoleK8sViewer:                    PermissionRead,
		store.RoleIPRotationViewer:       PermissionNone,
		store.RoleIPRotationOperator:     PermissionNone,
		store.RoleIPRotationConfigurator: PermissionNone,
		"":                               PermissionNone,
		"viewer":                         PermissionNone,
	}
	for role, want := range cases {
		if got := ConsoleRolePermission(role); got != want {
			t.Errorf("role %q = %q, want %q", role, got, want)
		}
	}
}

// TestConsolePrincipalReachesEveryCluster proves the console roles use the
// wildcard rather than an enumerated list, and that an unrelated role reaches
// nothing.
func TestConsolePrincipalReachesEveryCluster(t *testing.T) {
	admin := ConsolePrincipal(store.Session{UserID: "u1", Email: "a@example.com", Role: store.RoleAdmin})
	if admin.Permission != PermissionWrite {
		t.Errorf("admin permission = %q", admin.Permission)
	}
	if !admin.AllowsCluster("anything") {
		t.Error("admin must reach every cluster")
	}
	if admin.Source != SourceAPI || admin.ActorEmail != "a@example.com" || admin.ActorID != "u1" {
		t.Errorf("admin principal identity = %+v", admin)
	}

	viewer := ConsolePrincipal(store.Session{Role: RoleK8sViewer})
	if !viewer.AllowsCluster("air") {
		t.Error("a viewer must see every cluster")
	}
	if err := viewer.Authorize("air", PermissionWrite); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("viewer write: %v, want ErrPermissionDenied", err)
	}
	if err := viewer.Authorize("air", PermissionRead); err != nil {
		t.Errorf("viewer read: %v", err)
	}

	other := ConsolePrincipal(store.Session{Role: store.RoleIPRotationViewer})
	if other.Permission != PermissionNone || len(other.AllowedClusters) != 0 {
		t.Errorf("unrelated role = %+v, want none and no clusters", other)
	}
	if other.AllowsCluster("air") {
		t.Error("an unrelated role must reach no cluster")
	}
}

// TestEmptyAllowlistMeansNoClusters proves the empty list is never a wildcard.
func TestEmptyAllowlistMeansNoClusters(t *testing.T) {
	p := Principal{Source: SourceMCP, Permission: PermissionWrite}
	if p.AllowsCluster("air") {
		t.Error("an empty allowlist must deny every cluster")
	}
	if err := p.Authorize("air", PermissionRead); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("authorize: %v, want ErrPermissionDenied", err)
	}
}

// TestNonePermissionHidesClustersEvenWithWildcard proves the two dimensions are
// independent: a wildcard allowlist cannot compensate for a none permission.
func TestNonePermissionHidesClustersEvenWithWildcard(t *testing.T) {
	p := Principal{Source: SourceMCP, Permission: PermissionNone, AllowedClusters: []string{EveryCluster}}
	if p.AllowsCluster("air") {
		t.Error("a none permission must see no cluster")
	}
	if err := p.Authorize("air", PermissionRead); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("authorize: %v, want ErrPermissionDenied", err)
	}
}

// TestMcpPrincipalNormalizesClusters covers trimming and de-duplication, and
// proves a blank entry does not become a wildcard.
func TestMcpPrincipalNormalizesClusters(t *testing.T) {
	p := McpPrincipal(McpTokenIdentity{Name: "ci", Prefix: "mcp_abcd"}, PermissionRead, []string{" air ", "air", "", "tiger"})
	if len(p.AllowedClusters) != 2 {
		t.Fatalf("clusters = %v, want air and tiger", p.AllowedClusters)
	}
	if !p.AllowsCluster("air") || !p.AllowsCluster("tiger") || p.AllowsCluster("") {
		t.Errorf("allowlist = %v", p.AllowedClusters)
	}
	if p.TokenName != "ci" || p.TokenPrefix != "mcp_abcd" || p.Source != SourceMCP {
		t.Errorf("identity = %+v", p)
	}
}

// TestAnonymousPrincipalHasNothing covers the local-development anonymous path.
func TestAnonymousPrincipalHasNothing(t *testing.T) {
	p := AnonymousPrincipal()
	if p.Permission != PermissionNone || len(p.AllowedClusters) != 0 || p.Source != SourceMCP {
		t.Errorf("anonymous principal = %+v", p)
	}
	if p.AllowsCluster("air") {
		t.Error("an anonymous caller must reach no cluster")
	}
}

// TestAuthorizeRequiresClusterID proves an empty target is rejected before the
// permission check, so the error names the missing parameter rather than
// pretending the caller lacks permission.
func TestAuthorizeRequiresClusterID(t *testing.T) {
	p := Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}
	for _, id := range []string{"", "   "} {
		if err := p.Authorize(id, PermissionRead); !errors.Is(err, ErrClusterIDRequired) {
			t.Errorf("authorize %q: %v, want ErrClusterIDRequired", id, err)
		}
	}
}

// TestAuditEntryCarriesIdentityAndTarget pins the shared audit row shape: the
// console and MCP must both fill source, actor and cluster so one audit page can
// describe either.
func TestAuditEntryCarriesIdentityAndTarget(t *testing.T) {
	console := Principal{Source: SourceAPI, ActorID: "u1", ActorEmail: "ops@example.com", Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}
	entry := AuditEntry(console, AuditSubject{
		ClusterID:    "air",
		Namespace:    "prod",
		ResourceKind: "Deployment",
		ResourceName: "api",
		Operation:    "get_deployment",
	}, true, "")

	if entry.Source != SourceAPI || entry.ActorEmail != "ops@example.com" || entry.ActorID != "u1" {
		t.Errorf("entry identity = %+v", entry)
	}
	if entry.ResourceType != ResourceTypeCluster || entry.ResourceID != "air" {
		t.Errorf("entry resource = %+v", entry)
	}
	want := map[string]string{
		MetadataClusterID:    "air",
		MetadataNamespace:    "prod",
		MetadataResourceKind: "Deployment",
		MetadataResourceName: "api",
		MetadataOperation:    "get_deployment",
		MetadataSource:       SourceAPI,
		MetadataPermission:   string(PermissionWrite),
	}
	for k, v := range want {
		if entry.Metadata[k] != v {
			t.Errorf("metadata[%q] = %q, want %q", k, entry.Metadata[k], v)
		}
	}
	if !entry.Success || entry.Error != "" {
		t.Errorf("entry outcome = %+v", entry)
	}

	mcp := Principal{Source: SourceMCP, TokenPrefix: "mcp_abcd", Permission: PermissionRead, AllowedClusters: []string{"air"}}
	mcpEntry := AuditEntry(mcp, AuditSubject{ClusterID: "air", Operation: "list_clusters"}, false, ErrPermissionDenied.Error())
	if mcpEntry.TokenPrefix != "mcp_abcd" || mcpEntry.ActorEmail != "" {
		t.Errorf("mcp entry = %+v", mcpEntry)
	}
	if mcpEntry.Success || mcpEntry.Error == "" {
		t.Errorf("a denied call must be recorded as a failure: %+v", mcpEntry)
	}
	if _, ok := mcpEntry.Metadata[MetadataNamespace]; ok {
		t.Error("a cluster-scoped operation must not claim a namespace")
	}
}

// TestAuditMetadataNeverCarriesSecrets proves the subject only renders the keys
// it declares, so a caller cannot smuggle a credential through it.
func TestAuditMetadataNeverCarriesSecrets(t *testing.T) {
	subject := AuditSubject{ClusterID: "air", Operation: "list_clusters"}
	meta := subject.Metadata()
	for k := range meta {
		switch k {
		case MetadataClusterID, MetadataNamespace, MetadataResourceKind, MetadataResourceName, MetadataOperation:
		default:
			t.Errorf("unexpected metadata key %q", k)
		}
	}
	// The rendered values are the declared fields only.
	rendered := ""
	for k, v := range meta {
		rendered += k + "=" + v + ";"
	}
	if strings.Contains(rendered, "token") || strings.Contains(rendered, "kubeconfig") {
		t.Errorf("metadata mentions credentials: %s", rendered)
	}
}

// TestMergeAuditMetadataSkipsEmptyValues proves an empty annotation cannot erase
// a structural field.
func TestMergeAuditMetadataSkipsEmptyValues(t *testing.T) {
	entry := store.AuditLog{Metadata: map[string]string{MetadataClusterID: "air"}}
	MergeAuditMetadata(&entry, map[string]string{
		MetadataClusterID: "",
		"extra":           "kept",
		"":                "dropped",
	})
	if entry.Metadata[MetadataClusterID] != "air" {
		t.Errorf("cluster id was erased: %+v", entry.Metadata)
	}
	if entry.Metadata["extra"] != "kept" {
		t.Errorf("extra annotation missing: %+v", entry.Metadata)
	}
	if _, ok := entry.Metadata[""]; ok {
		t.Error("an empty key must be dropped")
	}

	var nilEntry *store.AuditLog
	MergeAuditMetadata(nilEntry, map[string]string{"a": "b"})
}
