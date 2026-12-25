package k8s

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// Support helpers for the console-managed cluster tests.
//
// Every cluster in these tests is an inline record: a kubeconfig document or an
// api_server endpoint with an inline credential. Nothing here writes a file to
// disk or reads an environment variable, because the feature deliberately has no
// such path any more — a test that needed one would be testing a capability the
// code no longer offers.

// kubeconfigDocFor builds a single-cluster, single-context kubeconfig document.
//
// The document is fictional: the token is a marker a fake API server echoes back
// so a test can attribute each request to a credential, and the CA is that
// server's own certificate so the client verifies exactly one server.
func kubeconfigDocFor(clusterName, serverURL, token, contextName, caData string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %[1]s
  cluster:
    server: %[2]s
    certificate-authority-data: %[5]s
contexts:
- name: %[3]s
  context:
    cluster: %[1]s
    user: %[1]s-user
current-context: %[3]s
users:
- name: %[1]s-user
  user:
    token: %[4]s
`, clusterName, serverURL, contextName, token, caData)
}

// kubeconfigRecord builds the stored record for one kubeconfig cluster.
func kubeconfigRecord(id, name, doc, contextName string) store.KubernetesCluster {
	return store.KubernetesCluster{
		ID:                id,
		Name:              name,
		AuthType:          store.KubernetesAuthKubeconfig,
		Enabled:           true,
		ServerHost:        displayServer(serverHostOfDoc(doc, contextName)),
		KubeconfigContext: contextName,
		Kubeconfig:        doc,
	}
}

// serverHostOfDoc resolves a document's redacted host for a record fixture.
func serverHostOfDoc(doc, contextName string) string {
	contexts, err := ParseKubeconfigContexts(doc)
	if err != nil {
		return ""
	}
	if contextName == "" {
		contextName = contexts.CurrentContext
	}
	apiConfig, err := loadKubeconfigDocument(doc)
	if err != nil {
		return ""
	}
	return kubeconfigServerHost(apiConfig, contextName)
}

// loadTestRegistry builds a registry from stored records.
//
// LoadRecords never fails: an unusable record is kept as unavailable, which is
// exactly what these tests then assert about.
func loadTestRegistry(t *testing.T, records ...store.KubernetesCluster) *Registry {
	t.Helper()
	return LoadRecords(records)
}

// base64OfPEM encodes one DER certificate as base64 PEM, the form a kubeconfig's
// certificate-authority-data field carries.
func base64OfPEM(der []byte) string {
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
