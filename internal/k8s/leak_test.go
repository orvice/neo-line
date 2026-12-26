package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// TestNoCredentialReachesErrorsLogsOrAudit is the credential-boundary sweep. It
// loads one healthy and several broken clusters, drives the shared service through
// both the console and MCP paths, and then greps everything an operator or
// attacker could read — error strings, structured log output, the cluster listing
// and every audit row — for any fragment of the credentials or of the kubeconfig
// document.
//
// The test is deliberately a substring sweep over whole rendered documents rather
// than field-by-field assertions: it catches a leak introduced by a new struct
// field or a new log line, which a field assertion would miss.
func TestNoCredentialReachesErrorsLogsOrAudit(t *testing.T) {
	server := newFakeAPIServer(t, "air")

	// Distinctive markers so a leak is unambiguous. None is a real credential.
	const (
		bearerToken = "MARKER-bearer-token-DO-NOT-LEAK"
		caMarker    = "MARKER-ca-cert-DO-NOT-LEAK"
		clientKey   = "MARKER-client-key-DO-NOT-LEAK"
	)
	healthyDoc := kubeconfigDocFor("air", server.URL, bearerToken, "air-ctx", server.caPEM())

	reg := loadTestRegistry(t,
		kubeconfigRecord("air", "Air", healthyDoc, ""),
		// A kubeconfig that is syntactically fine but unsafe: the scan refuses it,
		// and the refusal must not echo the document.
		store.KubernetesCluster{
			ID: "unsafe", Name: "Unsafe", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
			Kubeconfig: fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://unsafe.example.test"}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
    token: %s
    tokenFile: %s
`, bearerToken, caMarker),
		},
		// An api_server_token cluster whose CA is not a certificate.
		store.KubernetesCluster{
			ID: "parts", Name: "Parts", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: "https://parts.example.test", CACert: caMarker, BearerToken: bearerToken,
		},
		// An mTLS cluster whose key is a marker rather than a key.
		store.KubernetesCluster{
			ID: "mtls", Name: "MTLS", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
			ServerHost: "https://mtls.example.test", ClientCert: caMarker, ClientKey: clientKey,
		},
		// A disabled cluster: it keeps credentials and must still leak nothing.
		func() store.KubernetesCluster {
			record := kubeconfigRecord("off", "Off", healthyDoc, "")
			record.Enabled = false
			return record
		}(),
	)

	sink := &captureSink{}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewService(reg, WithAuditSink(sink), WithServiceLogger(logger))

	// Exercise the console and MCP paths, including denials and failures.
	ctx := context.Background()
	_, _ = svc.ListClusters(ctx, Principal{Source: SourceAPI, ActorEmail: "ops@example.com", Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}})
	_, _ = svc.ListClusters(ctx, Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{"air"}, TokenPrefix: "mcp_abcd"})
	_, _ = svc.ListClusters(ctx, Principal{Source: SourceAPI, Permission: PermissionNone})

	// Collect every error string the registry can produce for the broken clusters:
	// these are what a caller would see.
	var errorTexts []string
	for _, id := range []string{"air", "unsafe", "parts", "mtls", "off", "unknown"} {
		if _, err := reg.Get(id); err != nil {
			errorTexts = append(errorTexts, err.Error())
		}
		if _, err := reg.Resolve(Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}, id, PermissionRead); err != nil {
			errorTexts = append(errorTexts, err.Error())
		}
		if status, err := reg.Status(id); err == nil {
			errorTexts = append(errorTexts, fmt.Sprintf("%+v %v", status, status))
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
		bearerToken, // a token from a kubeconfig and from an api_server cluster
		caMarker,    // a CA value that is not a certificate
		clientKey,   // a client key
		healthyDoc,  // the whole submitted kubeconfig document
		"BEGIN CERTIFICATE",
		"tokenFile",
		"kubeconfig_path",
		"MARKER",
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
		if info.ID == "unsafe" || info.ID == "parts" || info.ID == "mtls" || info.ID == "off" {
			t.Errorf("an unusable cluster must not be advertised: %+v", info)
		}
	}
	if !sawAir {
		t.Error("the healthy cluster must be advertised")
	}
}

// TestLogLinesNameOnlyClusterAndSentinel proves the logger emits the cluster id
// and the sentinel reason, nothing else.
func TestLogLinesNameOnlyClusterAndSentinel(t *testing.T) {
	const marker = "MARKER-logged-kubeconfig-body"

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	LoadRecords([]store.KubernetesCluster{{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: "not-a-kubeconfig " + marker,
	}}, WithLogger(logger))

	out := buf.String()
	if !strings.Contains(out, "air") {
		t.Errorf("the log must name the cluster: %s", out)
	}
	if !strings.Contains(out, ErrKubeconfigInvalid.Error()) {
		t.Errorf("the log must carry the sentinel reason: %s", out)
	}
	if strings.Contains(out, marker) {
		t.Errorf("the log must not echo the submitted document: %s", out)
	}
}

// TestServiceAuditNeverRecordsCredential is a focused check that the audit rows
// produced by the shared service contain only the declared metadata keys.
func TestServiceAuditNeverRecordsCredential(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	const token = "MARKER-audit-token"
	doc := kubeconfigDocFor("air", server.URL, token, "air-ctx", server.caPEM())
	reg := loadTestRegistry(t, kubeconfigRecord("air", "Air", doc, ""))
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
		if strings.Contains(v, token) || strings.Contains(v, doc) {
			t.Errorf("audit metadata %q leaked credential material: %q", k, v)
		}
	}
	if strings.Contains(entries[0].Error, token) {
		t.Errorf("audit error leaked the token: %q", entries[0].Error)
	}
	var _ store.AuditLog = entries[0]
}
