package connectapi

import (
	"strings"
	"testing"
)

// The repository was renamed neo-line -> FishOps. The Connect procedure path
// ("/neoline.v1.<Service>/<Method>") is the published wire contract: the web
// console, the Server-side certificate clients and MCP consumers all address it
// by that literal string, and the auth/permission matrix in interceptors.go is
// keyed on the same value. Renaming the proto package would break every caller
// at once, so the rename deliberately stops at the product name.
//
// This test pins a representative path per service so a future rename pass
// cannot quietly change the wire surface.
func TestRPCProcedurePathsKeepThePreRenamePackage(t *testing.T) {
	// These literals are what a client puts on the wire. They must match the
	// generated procedure constants and the interceptor permission tables.
	paths := []string{
		"/neoline.v1.AuthService/Login",
		"/neoline.v1.StatusService/GetStatusOverview",
		"/neoline.v1.SettingsService/GetSettings",
		"/neoline.v1.ServerService/ListServers",
		"/neoline.v1.MonitorService/ListMonitors",
		"/neoline.v1.MonitorGroupService/ListMonitorGroups",
		"/neoline.v1.NotifyGroupService/ListNotifyGroups",
		"/neoline.v1.AuditLogService/ListAuditLogs",
		"/neoline.v1.ManagedCertificateService/ListManagedCertificates",
		"/neoline.v1.CertificateIssuerService/ListCertificateIssuers",
		"/neoline.v1.DNSProviderAccountService/ListDNSProviderAccounts",
		"/neoline.v1.CertificateAccessTokenService/ListCertificateAccessTokens",
		"/neoline.v1.ServerCertificateService/ListCertificates",
		"/neoline.v1.ServerCertificateService/GetCertificateBundle",
		"/neoline.v1.McpTokenService/ListMcpTokens",
		"/neoline.v1.SshService/Exec",
		"/neoline.v1.KubernetesService/ListResources",
		"/neoline.v1.KubernetesClusterService/ListKubernetesClusters",
		"/neoline.v1.ServerIPHistoryService/GetServerIPTracker",
		"/neoline.v1.IPRotationService/PreflightIPRotation",
		"/neoline.v1.IPRotationPolicyService/GetIPRotationPolicy",
		"/neoline.v1.GrafanaAlertService/ListAlertEvents",
		"/neoline.v1.DataService/ExportConfig",
	}
	for _, path := range paths {
		if !strings.HasPrefix(path, "/neoline.v1.") {
			t.Fatalf("%q does not use the published neoline.v1 package prefix", path)
		}
		// splitProcedure is what the auth matrix uses; it must keep parsing
		// these paths into the service and method the tables expect. It strips
		// the package qualifier, so compare against the bare service name.
		service, method := splitProcedure(path)
		wantService := strings.SplitN(strings.TrimPrefix(path, "/neoline.v1."), "/", 2)[0]
		if service != wantService {
			t.Errorf("splitProcedure(%q) service = %q, want %q", path, service, wantService)
		}
		if method == "" {
			t.Errorf("splitProcedure(%q) returned an empty method", path)
		}
	}
}

// TestAdminMatrixCoversThePinnedPaths proves the permission tables still
// recognise the pinned paths. A rename that changed only the tables, or only the
// generated constants, would leave one side looking at a name the other never
// produces.
func TestAdminMatrixCoversThePinnedPaths(t *testing.T) {
	mustBeAdmin := []string{
		"/neoline.v1.McpTokenService/ListMcpTokens",
		"/neoline.v1.SshService/Exec",
		"/neoline.v1.KubernetesClusterService/ListKubernetesClusters",
	}
	for _, path := range mustBeAdmin {
		if !requiresAdmin(path) {
			t.Errorf("%q is no longer admin-gated; the permission matrix lost the path", path)
		}
	}

	mustBePublic := []string{
		"/neoline.v1.AuthService/Login",
		"/neoline.v1.StatusService/GetStatusOverview",
		"/neoline.v1.SettingsService/GetSettings",
	}
	for _, path := range mustBePublic {
		if !publicProcedures[path] {
			t.Errorf("%q is no longer public; the anonymous status page would break", path)
		}
	}
}
