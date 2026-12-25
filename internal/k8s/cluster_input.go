package k8s

import (
	"strings"

	"github.com/orvice/neo-line/internal/store"
)

// This file is the write-side validation for a console-managed cluster
// connection. It is deliberately separate from the credential boundary in
// connection.go: connection.go answers "can this spec produce a working client",
// while this file answers "is this submission a well-formed record", and the
// manager (Stage 2) needs both before it persists anything.
//
// Keeping the two apart means a caller can validate a draft without contacting a
// cluster, which is what lets the console show a field error before an operator
// has supplied every credential.

// ClusterInput is one create-or-update submission, as the console collects it.
type ClusterInput struct {
	ID                    string
	Name                  string
	AuthType              string
	Enabled               bool
	ServerHost            string
	KubeconfigContext     string
	InsecureSkipTLSVerify bool

	Kubeconfig  string
	CACert      string
	BearerToken string
	ClientCert  string
	ClientKey   string
}

// Spec converts the submission into a connection spec.
func (in ClusterInput) Spec() ConnectionSpec {
	return ConnectionSpec{
		ID:                    strings.TrimSpace(in.ID),
		Name:                  strings.TrimSpace(in.Name),
		AuthType:              strings.TrimSpace(in.AuthType),
		Enabled:               in.Enabled,
		ServerHost:            strings.TrimSpace(in.ServerHost),
		KubeconfigContext:     strings.TrimSpace(in.KubeconfigContext),
		InsecureSkipTLSVerify: in.InsecureSkipTLSVerify,
		Kubeconfig:            in.Kubeconfig,
		CACert:                in.CACert,
		BearerToken:           in.BearerToken,
		ClientCert:            in.ClientCert,
		ClientKey:             in.ClientKey,
	}
}

// Validate checks a submission without contacting the cluster.
//
// It runs the full security scan — the kubeconfig safety rules, the URL rules and
// the TLS consistency rules — because a submission that would be refused at save
// time must be refused at test time too. What it does not do is probe; that is
// ProbeConnection's job and the caller's decision.
func (in ClusterInput) Validate() error {
	spec := in.Spec()
	// A kubeconfig submission takes its endpoint from the document, so a submitted
	// endpoint is a second, conflicting source. The stored record's display host is
	// derived, not submitted, which is why this check lives here rather than in
	// ConnectionSpec.validate.
	if spec.AuthType == store.KubernetesAuthKubeconfig && strings.TrimSpace(in.ServerHost) != "" {
		return ErrAuthTypeConflict
	}
	// Building the REST config is the check: it parses the kubeconfig, applies the
	// safety scan, resolves the context, parses the CA and proves the client key
	// matches its certificate. Everything it can reject is a property of the
	// submission, not of the cluster.
	_, err := BuildRESTConfig(spec)
	return err
}

// ServerHostFor derives the redacted server host a stored record should carry.
//
// For a kubeconfig submission it is resolved from the document and the selected
// context, so the list page can show where the cluster points without ever
// reading the credential back. For the api_server_* types the submitted endpoint
// is already the answer.
//
// An empty result means the submission cannot be resolved yet; the caller treats
// that as "no host to show" rather than as a validation failure, because the
// validation that matters already happened in Validate.
func (in ClusterInput) ServerHostFor() string {
	spec := in.Spec()
	if spec.AuthType != store.KubernetesAuthKubeconfig {
		return displayServer(spec.ServerHost)
	}
	apiConfig, err := loadKubeconfigDocument(spec.Kubeconfig)
	if err != nil {
		return ""
	}
	selected := spec.KubeconfigContext
	if selected == "" {
		selected = strings.TrimSpace(apiConfig.CurrentContext)
	}
	return kubeconfigServerHost(apiConfig, selected)
}

// RecordFromInput builds the record to persist for a submission, carrying the
// credentials exactly as submitted.
//
// The caller decides what an empty credential field means: on a create every
// credential is required, and on an update the caller merges the stored values in
// first. Keeping the merge out of here is what stops this function from ever
// reading a credential it was not handed.
func RecordFromInput(in ClusterInput) store.KubernetesCluster {
	spec := in.Spec()
	return store.KubernetesCluster{
		ID:                    spec.ID,
		Name:                  spec.DisplayName(),
		AuthType:              spec.AuthType,
		Enabled:               in.Enabled,
		ServerHost:            in.ServerHostFor(),
		KubeconfigContext:     spec.KubeconfigContext,
		InsecureSkipTLSVerify: spec.InsecureSkipTLSVerify,
		Kubeconfig:            spec.Kubeconfig,
		CACert:                spec.CACert,
		BearerToken:           spec.BearerToken,
		ClientCert:            spec.ClientCert,
		ClientKey:             spec.ClientKey,
	}
}
