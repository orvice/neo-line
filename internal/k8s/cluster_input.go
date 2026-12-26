package k8s

import (
	"strings"
	"time"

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
//
// InsecureSkipTLSVerify is a pointer because it has presence: nil means the
// submission did not mention it, which on an update means "keep the stored
// setting". A plain bool cannot express that, and both alternatives are wrong —
// echoing the stored value would turn a rename into a TLS rotation that probes
// the cluster, while sending false would silently re-enable verification on a
// cluster configured to skip it.
type ClusterInput struct {
	ID                    string
	Name                  string
	AuthType              string
	Enabled               bool
	ServerHost            string
	KubeconfigContext     string
	InsecureSkipTLSVerify *bool

	Kubeconfig  string
	CACert      string
	BearerToken string
	ClientCert  string
	ClientKey   string
}

// insecureSkipVerify resolves the submission's TLS opt-out against a stored
// record. A nil submission value keeps the stored one.
func (in ClusterInput) insecureSkipVerify(stored bool) bool {
	if in.InsecureSkipTLSVerify == nil {
		return stored
	}
	return *in.InsecureSkipTLSVerify
}

// tlsExplicitlyChanged reports whether the submission states a TLS opt-out that
// differs from the stored one. Only a stated difference is a TLS change: an
// omitted field is not a change, and a re-stated identical value is not either,
// because neither alters what the client presents.
func (in ClusterInput) tlsExplicitlyChanged(stored bool) bool {
	return in.InsecureSkipTLSVerify != nil && *in.InsecureSkipTLSVerify != stored
}

// Spec converts the submission into a connection spec.
//
// A nil InsecureSkipTLSVerify resolves to false, which is the correct reading for a
// create or a draft probe: nothing was stated, so verification stays on. An update
// resolves it against the stored record before calling this, via MergeClusterUpdate.
func (in ClusterInput) Spec() ConnectionSpec {
	return ConnectionSpec{
		ID:                    strings.TrimSpace(in.ID),
		Name:                  strings.TrimSpace(in.Name),
		AuthType:              strings.TrimSpace(in.AuthType),
		Enabled:               in.Enabled,
		ServerHost:            strings.TrimSpace(in.ServerHost),
		KubeconfigContext:     strings.TrimSpace(in.KubeconfigContext),
		InsecureSkipTLSVerify: in.insecureSkipVerify(false),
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

// RecordServerHost recomputes the redacted display host a record should carry,
// from whatever credential material the record currently holds.
//
// It is the record-level counterpart of ClusterInput.ServerHostFor, used after a
// merge: a rotated kubeconfig or a changed endpoint must update the host the list
// page shows, or the page would keep naming the previous cluster.
func RecordServerHost(record store.KubernetesCluster) string {
	if strings.TrimSpace(record.AuthType) != store.KubernetesAuthKubeconfig {
		return displayServer(record.ServerHost)
	}
	apiConfig, err := loadKubeconfigDocument(record.Kubeconfig)
	if err != nil {
		return ""
	}
	selected := strings.TrimSpace(record.KubeconfigContext)
	if selected == "" {
		selected = strings.TrimSpace(apiConfig.CurrentContext)
	}
	return kubeconfigServerHost(apiConfig, selected)
}

// MergeClusterUpdate applies an update submission onto a stored record and reports
// whether the connection changed in a way that must be re-verified.
//
// The credential rule is the one the console promises: an empty credential field
// means "keep what is stored", and a supplied one means "rotate". The same rule
// applies to api_server and to insecure_skip_tls_verify, which is why the latter is
// a pointer: an omitted field keeps the stored setting instead of silently
// reverting it to false.
//
// The returned bool tells the caller whether it must re-verify the connection
// before persisting. A rename or a disable must not require the cluster to be
// reachable, or an operator could never turn off a cluster that has gone dark.
//
// Re-verification is required when any of these changed:
//
//   - the authentication type;
//   - credential material for the current type;
//   - the API server endpoint (a new host is a different connection);
//   - a TLS setting (a new CA bundle, or an explicit verification opt-out change).
//
// Changing the authentication type requires the complete credential set for the
// new type and clears the old type's fields. Reinterpreting a stored credential
// under a different scheme is exactly the mistake that would send one cluster's
// identity to another endpoint, so it is refused rather than attempted.
func MergeClusterUpdate(existing store.KubernetesCluster, in ClusterInput) (store.KubernetesCluster, bool, error) {
	merged := existing
	if name := strings.TrimSpace(in.Name); name != "" {
		merged.Name = name
	}
	merged.Enabled = in.Enabled

	targetAuth := strings.TrimSpace(in.AuthType)
	if targetAuth == "" {
		targetAuth = existing.AuthType
	}
	switch targetAuth {
	case store.KubernetesAuthKubeconfig, store.KubernetesAuthAPIServerToken, store.KubernetesAuthAPIServerClientCert:
	default:
		return store.KubernetesCluster{}, false, ErrAuthTypeInvalid
	}

	authChanged := targetAuth != existing.AuthType
	merged.AuthType = targetAuth

	// The endpoint is compared before the merge, because the merge overwrites it.
	// A kubeconfig cluster takes its endpoint from the document, so a submitted
	// api_server for that type is a second, conflicting source rather than a change.
	serverChanged := false
	if submitted := strings.TrimSpace(in.ServerHost); submitted != "" {
		if targetAuth == store.KubernetesAuthKubeconfig {
			return store.KubernetesCluster{}, false, ErrAuthTypeConflict
		}
		normalized, err := normalizeAPIServer(submitted)
		if err != nil {
			return store.KubernetesCluster{}, false, err
		}
		if authChanged || normalized != strings.TrimSpace(existing.ServerHost) {
			serverChanged = true
			merged.ServerHost = normalized
		}
	}

	// Rotating is decided from the submission, not by comparing the merged record
	// with the stored one: a caller that re-submits the same token is asking for a
	// rotation and should get one, including a fresh verification stamp.
	//
	// A kubeconfig context change counts too. Selecting a different context inside
	// the same document selects a different endpoint and often a different
	// credential, so it is a connection change: without this the console could
	// point a cluster at a context that does not exist and the RPC would report
	// success while the live clientset silently went unavailable.
	contextChanged := targetAuth == store.KubernetesAuthKubeconfig &&
		strings.TrimSpace(in.Kubeconfig) == "" &&
		strings.TrimSpace(in.KubeconfigContext) != "" &&
		strings.TrimSpace(in.KubeconfigContext) != strings.TrimSpace(existing.KubeconfigContext)

	rotated := authChanged || serverChanged || contextChanged ||
		in.carriesCredentialFor(targetAuth) ||
		in.tlsExplicitlyChanged(existing.InsecureSkipTLSVerify)

	if authChanged {
		// The old type's fields are cleared unconditionally. Leaving them behind
		// would mean a record whose declared type and stored material disagree,
		// which the connection builder would then have to reject on every use.
		merged.Kubeconfig, merged.BearerToken = "", ""
		merged.ClientCert, merged.ClientKey = "", ""
		merged.CACert = ""
		merged.KubeconfigContext = ""
		// The stored TLS opt-out belongs to the old connection. It is reset here and
		// re-resolved below from the submission, so switching to a type that
		// inherits nothing cannot carry the previous endpoint's setting across.
		//
		// The resolution below reads merged.InsecureSkipTLSVerify, not
		// existing.InsecureSkipTLSVerify: inheriting the old value here would
		// silently downgrade a new connection to unverified TLS, or spuriously
		// conflict with a CA bundle supplied for the new type.
		merged.InsecureSkipTLSVerify = false
	}

	switch targetAuth {
	case store.KubernetesAuthKubeconfig:
		if raw := in.Kubeconfig; strings.TrimSpace(raw) != "" {
			// A replacement document is a different cluster: its context selection is
			// whatever the submission says, and an empty value means "use the new
			// document's current-context". Keeping the stored context here would
			// resolve a name that may not exist in the new document, which fails on
			// every subsequent use.
			merged.Kubeconfig = raw
			merged.KubeconfigContext = strings.TrimSpace(in.KubeconfigContext)
		} else if ctx := strings.TrimSpace(in.KubeconfigContext); ctx != "" {
			// Same document, different context: an ordinary field update. The probe
			// that contextChanged forces is what proves the name resolves.
			merged.KubeconfigContext = ctx
		}
	case store.KubernetesAuthAPIServerToken:
		if token := strings.TrimSpace(in.BearerToken); token != "" {
			merged.BearerToken = token
		}
		if ca := strings.TrimSpace(in.CACert); ca != "" {
			merged.CACert = ca
		}
		merged.InsecureSkipTLSVerify = in.insecureSkipVerify(merged.InsecureSkipTLSVerify)
		merged.KubeconfigContext = ""
	case store.KubernetesAuthAPIServerClientCert:
		cert, key := strings.TrimSpace(in.ClientCert), strings.TrimSpace(in.ClientKey)
		// The pair is rotated together or not at all: a half-supplied pair would
		// leave a certificate whose key no longer matches, which the builder would
		// then reject on every use.
		if cert != "" || key != "" {
			if cert == "" || key == "" {
				return store.KubernetesCluster{}, false, ErrClientCertInvalid
			}
			merged.ClientCert = cert
			merged.ClientKey = key
		}
		if ca := strings.TrimSpace(in.CACert); ca != "" {
			merged.CACert = ca
		}
		merged.InsecureSkipTLSVerify = in.insecureSkipVerify(merged.InsecureSkipTLSVerify)
		merged.KubeconfigContext = ""
	}

	if authChanged {
		// A complete credential set for the new type is required. Without this the
		// merge could produce a record that passes the type check but has no
		// credential, and the operator would only learn at the next request.
		if !merged.CredentialConfigured() {
			return store.KubernetesCluster{}, false, ErrCredentialUnavailable
		}
	}

	// The display host follows the credential material: a rotated kubeconfig or a
	// changed endpoint must update the host the list page shows, or the page would
	// keep naming the previous cluster. A record that kept its endpoint keeps the
	// stored host, so a metadata-only update cannot perturb it.
	if merged.AuthType == store.KubernetesAuthKubeconfig {
		merged.ServerHost = RecordServerHost(merged)
	} else if merged.ServerHost == "" {
		merged.ServerHost = displayServer(existing.ServerHost)
	}
	return merged, rotated, nil
}

// carriesCredentialFor reports whether the submission supplies credential or TLS
// material for the given authentication type.
//
// The TLS opt-out is deliberately not counted here: it is handled separately so an
// omitted field is distinguishable from an explicit false. Counting the pointer's
// presence would make every edit form that always sends the field look like a
// rotation.
func (in ClusterInput) carriesCredentialFor(authType string) bool {
	switch authType {
	case store.KubernetesAuthKubeconfig:
		return strings.TrimSpace(in.Kubeconfig) != ""
	case store.KubernetesAuthAPIServerToken:
		return strings.TrimSpace(in.BearerToken) != "" ||
			strings.TrimSpace(in.CACert) != ""
	case store.KubernetesAuthAPIServerClientCert:
		return strings.TrimSpace(in.ClientCert) != "" ||
			strings.TrimSpace(in.ClientKey) != "" ||
			strings.TrimSpace(in.CACert) != ""
	default:
		return false
	}
}

// MarkVerified returns the timestamp a successful verification records.
//
// It is a function rather than a bare time.Now() call at each site so the "a
// verification stamp is always UTC" rule has one home.
func MarkVerified(now time.Time) time.Time { return now.UTC() }
