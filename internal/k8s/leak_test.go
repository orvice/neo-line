package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// TestNoCredentialReachesErrorsLogsOrAudit is the credential-boundary sweep for
// T1. It loads one healthy and one broken cluster, drives the shared service
// through both the console and MCP paths, and then greps everything an operator
// or attacker could read — error strings, structured log output, the cluster
// listing and every audit row — for any fragment of the credentials or of the
// kubeconfig wiring.
//
// The test is deliberately a substring sweep over whole rendered documents
// rather than field-by-field assertions: it catches a leak introduced by a new
// struct field or a new log line, which a field assertion would miss.
func TestNoCredentialReachesErrorsLogsOrAudit(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")

	// Distinctive markers so a leak is unambiguous. None is a real credential.
	const (
		bearerToken   = "MARKER-bearer-token-DO-NOT-LEAK"
		caMarker      = "MARKER-ca-cert-DO-NOT-LEAK"
		brokenDirName = "MARKER-broken-dir"
	)
	healthyPath := writeKubeconfig(t, dir, "air", server.URL, bearerToken, "air-ctx", server.caPEM())

	brokenDir := filepath.Join(dir, brokenDirName)
	if err := os.MkdirAll(brokenDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	brokenPath := filepath.Join(brokenDir, "missing.kubeconfig")

	t.Setenv("TEST_K8S_PARTS_TOKEN", bearerToken)
	t.Setenv("TEST_K8S_PARTS_CA", caMarker)
	t.Setenv("TEST_K8S_BROKEN_ENV", "")

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", Name: "Air", KubeconfigPath: healthyPath},
		{ID: "broken", Name: "Broken", KubeconfigPath: brokenPath},
		{ID: "parts", Name: "Parts", APIServer: "https://parts.example.test", CACertEnv: "TEST_K8S_PARTS_CA", BearerTokenEnv: "TEST_K8S_PARTS_TOKEN"},
		{ID: "envless", Name: "Envless", KubeconfigEnv: "TEST_K8S_BROKEN_ENV"},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	sink := &captureSink{}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewService(reg, WithAuditSink(sink), WithServiceLogger(logger))

	// Exercise the console and MCP paths, including denials and failures.
	ctx := context.Background()
	_, _ = svc.ListClusters(ctx, Principal{Source: SourceAPI, ActorEmail: "ops@example.com", Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}})
	_, _ = svc.ListClusters(ctx, Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{"air"}, TokenPrefix: "mcp_abcd"})
	_, _ = svc.ListClusters(ctx, Principal{Source: SourceAPI, Permission: PermissionNone})

	// Collect every error string the registry can produce for the broken
	// clusters: these are what a caller would see.
	var errorTexts []string
	for _, id := range []string{"air", "broken", "parts", "envless", "unknown"} {
		if _, err := reg.Get(id); err != nil {
			errorTexts = append(errorTexts, err.Error())
		}
		if _, err := reg.Resolve(Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}, id, PermissionRead); err != nil {
			errorTexts = append(errorTexts, err.Error())
		}
	}

	// Everything readable, concatenated.
	var readable strings.Builder
	for _, text := range errorTexts {
		readable.WriteString(text)
		readable.WriteString("\n")
	}
	readable.WriteString(logBuf.String())
	readable.WriteString("\n")
	for _, entry := range sink.entries() {
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("marshal audit entry: %v", err)
		}
		readable.WriteString(string(encoded))
		readable.WriteString("\n")
	}
	for _, info := range reg.ListVisible(Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}) {
		readable.WriteString(fmt.Sprintf("%+v %v %s\n", info, info, info.ServerHost))
	}

	document := readable.String()
	for _, secret := range []string{
		bearerToken, // the bearer token from the kubeconfig
		caMarker,    // a CA value supplied through the environment
		healthyPath, // the per-cluster kubeconfig path
		brokenPath,  // a path that does not exist
		brokenDirName,
		dir, // the whole temporary directory
		"kubeconfig_path",
		"BEGIN CERTIFICATE",
	} {
		if strings.Contains(document, secret) {
			t.Errorf("credential material %q leaked into a readable surface:\n%s", secret, document)
		}
	}

	// The healthy cluster must still be advertised, with only its display host.
	infos := reg.ListVisible(Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}})
	var sawAir bool
	for _, info := range infos {
		if info.ID == "air" {
			sawAir = true
			if info.ServerHost != server.URL {
				t.Errorf("air server host = %q, want %q", info.ServerHost, server.URL)
			}
		}
		if info.ID == "broken" || info.ID == "envless" {
			t.Errorf("an unusable cluster must not be advertised: %+v", info)
		}
	}
	if !sawAir {
		t.Error("the healthy cluster must be advertised")
	}
}

// TestLogLinesNameOnlyClusterAndSentinel proves the startup logger emits the
// cluster id and the sentinel reason, nothing else.
func TestLogLinesNameOnlyClusterAndSentinel(t *testing.T) {
	dir := tempDir(t)
	brokenPath := filepath.Join(dir, "gone.kubeconfig")

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	_, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: brokenPath},
	}}, WithLogger(logger))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "air") {
		t.Errorf("the log must name the cluster: %s", out)
	}
	if !strings.Contains(out, ErrKubeconfigUnavailable.Error()) {
		t.Errorf("the log must carry the sentinel reason: %s", out)
	}
	if strings.Contains(out, brokenPath) || strings.Contains(out, dir) {
		t.Errorf("the log must not name the kubeconfig path: %s", out)
	}
}

// TestServiceAuditNeverRecordsCredential is a focused check that the audit rows
// produced by the shared service contain only the declared metadata keys.
func TestServiceAuditNeverRecordsCredential(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")
	const token = "MARKER-audit-token"
	path := writeKubeconfig(t, dir, "air", server.URL, token, "air-ctx", server.caPEM())
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", KubeconfigPath: path}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	sink := &captureSink{}
	svc := NewService(reg, WithAuditSink(sink))
	if _, err := svc.ListClusters(context.Background(), Principal{Source: SourceAPI, ActorEmail: "ops@example.com", Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}); err != nil {
		t.Fatalf("list: %v", err)
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	allowed := map[string]bool{
		MetadataClusterID: true, MetadataNamespace: true, MetadataResourceKind: true,
		MetadataResourceName: true, MetadataOperation: true, MetadataPermission: true,
		MetadataSource: true, MetadataBefore: true, MetadataAfter: true, MetadataResult: true,
	}
	for k, v := range entries[0].Metadata {
		if !allowed[k] {
			t.Errorf("unexpected audit metadata key %q", k)
		}
		if strings.Contains(v, token) || strings.Contains(v, path) {
			t.Errorf("audit metadata %q leaked credential material: %q", k, v)
		}
	}
	if strings.Contains(entries[0].Error, path) {
		t.Errorf("audit error leaked the kubeconfig path: %q", entries[0].Error)
	}
	var _ store.AuditLog = entries[0]
}
