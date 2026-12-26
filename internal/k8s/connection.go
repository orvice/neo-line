package k8s

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/store"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// This file is the credential boundary of the console-managed Kubernetes
// feature. Everything a cluster connection may be built from is parsed, checked
// and assembled here, and nowhere else.
//
// The rules it enforces, and why:
//
//   - No local path and no environment variable is ever read for a credential.
//     A submitted document naming a path would make the server read a file of the
//     submitter's choosing (local file inclusion), and naming an environment
//     variable would let it exfiltrate a secret that was never meant for it.
//   - No exec plugin and no auth-provider. An exec block runs a command on this
//     server with this server's privileges (remote code execution); an
//     auth-provider block runs a compiled-in plugin that fetches tokens from
//     somewhere the operator never approved.
//   - Only inline material is accepted: `*-data` fields, a token, or a client
//     certificate and key. A cluster with none of them is refused rather than
//     allowed to try anonymously, because some clusters accept anonymous requests
//     and "it worked" would then mean "nobody authenticated".

// maxKubeconfigBytes bounds a submitted kubeconfig document. It is generous for a
// real document (a few KiB) and small enough that parsing one cannot become an
// amplifier.
const maxKubeconfigBytes = 1 << 20

// clusterIDPattern is the accepted cluster id shape.
//
// It is an immutable slug chosen by an administrator: lowercase alphanumerics
// with `.`, `_` and `-` inside, 1–63 characters. It appears as a URL path segment
// in the console, as an entry in an MCP token's allowed_clusters, and in audit
// rows, so it must survive all three without escaping or case folding.
var clusterIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ReservedClusterRouteSegment is the console's static route segment for the
// cluster-management page. A cluster may not use it as an id, or the dynamic
// /kubernetes/:clusterId route would shadow the management page (or vice versa)
// depending on router order.
const ReservedClusterRouteSegment = "clusters"

// ValidateClusterID checks an id against the slug rule and the reserved values.
//
// The wildcard is refused explicitly: EveryCluster is the allowlist value meaning
// "all clusters", so a cluster literally named "*" would make a token granted one
// cluster appear to be granted every cluster.
func ValidateClusterID(id string) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ErrClusterIDRequired
	}
	if trimmed == EveryCluster || trimmed == ReservedClusterRouteSegment {
		return ErrClusterIDReserved
	}
	if !clusterIDPattern.MatchString(trimmed) {
		return ErrClusterIDInvalid
	}
	return nil
}

// ConnectionSpec is everything needed to build one cluster's connection. It is
// the in-memory form of a stored KubernetesCluster record and deliberately
// mirrors its fields, so a manager can translate one into the other without
// deciding anything twice.
type ConnectionSpec struct {
	ID   string
	Name string
	// AuthType is one of the store.KubernetesAuth* constants.
	AuthType string
	// Enabled gates the connection. A disabled spec is never built.
	Enabled bool
	// ServerHost is the cluster's endpoint, redacted to scheme://host. For the
	// api_server_* types it is the input; for kubeconfig it is derived from the
	// document. Kubernetes API servers live at the root of their URL, so the
	// redacted form is lossless for this purpose, and refusing a path, query or
	// fragment on input keeps it that way.
	ServerHost string
	// KubeconfigContext selects a context inside Kubeconfig.
	KubeconfigContext string
	// InsecureSkipTLSVerify disables verification for the api_server_* types.
	InsecureSkipTLSVerify bool

	Kubeconfig  string
	CACert      string
	BearerToken string
	ClientCert  string
	ClientKey   string
}

// SpecFromRecord converts a stored record into a connection spec.
func SpecFromRecord(record store.KubernetesCluster) ConnectionSpec {
	return ConnectionSpec{
		ID:                    record.ID,
		Name:                  record.Name,
		AuthType:              record.AuthType,
		Enabled:               record.Enabled,
		ServerHost:            record.ServerHost,
		KubeconfigContext:     record.KubeconfigContext,
		InsecureSkipTLSVerify: record.InsecureSkipTLSVerify,
		Kubeconfig:            record.Kubeconfig,
		CACert:                record.CACert,
		BearerToken:           record.BearerToken,
		ClientCert:            record.ClientCert,
		ClientKey:             record.ClientKey,
	}
}

// DisplayName returns the operator-facing name, falling back to the id.
func (s ConnectionSpec) DisplayName() string {
	if name := strings.TrimSpace(s.Name); name != "" {
		return name
	}
	return strings.TrimSpace(s.ID)
}

// validate checks the spec's structure and its credential mix before any parsing
// work happens. It is the cheap gate; the expensive parsing below trusts nothing
// it did not check itself.
func (s ConnectionSpec) validate() error {
	if err := ValidateClusterID(s.ID); err != nil {
		return err
	}
	if strings.TrimSpace(s.Name) == "" {
		return store.ErrKubernetesClusterNameRequired
	}
	switch s.AuthType {
	case store.KubernetesAuthKubeconfig:
		if s.hasAPIServerFields() {
			return ErrAuthTypeConflict
		}
	case store.KubernetesAuthAPIServerToken:
		if strings.TrimSpace(s.Kubeconfig) != "" || strings.TrimSpace(s.ClientCert) != "" || strings.TrimSpace(s.ClientKey) != "" {
			return ErrAuthTypeConflict
		}
	case store.KubernetesAuthAPIServerClientCert:
		if strings.TrimSpace(s.Kubeconfig) != "" || strings.TrimSpace(s.BearerToken) != "" {
			return ErrAuthTypeConflict
		}
	default:
		return ErrAuthTypeInvalid
	}
	return nil
}

// hasAPIServerFields reports whether any field belonging to the api_server_*
// authentication types is set.
//
// ServerHost is deliberately not included: a stored record always carries the
// derived display host, so counting it here would make every kubeconfig record
// look like a mix. A submitted endpoint alongside a kubeconfig is rejected at the
// form level instead, in ClusterInput.Validate.
func (s ConnectionSpec) hasAPIServerFields() bool {
	return strings.TrimSpace(s.BearerToken) != "" ||
		strings.TrimSpace(s.ClientCert) != "" ||
		strings.TrimSpace(s.ClientKey) != "" ||
		strings.TrimSpace(s.CACert) != "" ||
		s.InsecureSkipTLSVerify
}

// BuildRESTConfig builds one cluster's REST config from its spec.
//
// Every branch reads only what the spec carries. There is no branch that consults
// KUBECONFIG or ~/.kube/config, which is what guarantees a misconfigured cluster
// fails closed instead of silently borrowing the host's or a neighbouring
// cluster's credentials.
func BuildRESTConfig(spec ConnectionSpec) (*rest.Config, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	switch spec.AuthType {
	case store.KubernetesAuthKubeconfig:
		return restConfigFromKubeconfig(spec.Kubeconfig, spec.KubeconfigContext)
	case store.KubernetesAuthAPIServerToken:
		return restConfigFromToken(spec)
	case store.KubernetesAuthAPIServerClientCert:
		return restConfigFromClientCert(spec)
	default:
		return nil, ErrAuthTypeInvalid
	}
}

// loadKubeconfigDocument parses an inline kubeconfig and applies the same safety
// scan BuildRESTConfig uses.
//
// It exists so a caller that only needs the document's metadata — the context
// list, the display host — still runs the full scan. A preview path that skipped
// the scan would let an operator read a context list for a document the save would
// then refuse, which looks like a validation bug rather than a security boundary.
func loadKubeconfigDocument(raw string) (*clientcmdapi.Config, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, ErrCredentialUnavailable
	}
	if len(raw) > maxKubeconfigBytes {
		return nil, ErrKubeconfigTooLarge
	}
	apiConfig, err := clientcmd.Load([]byte(raw))
	if err != nil {
		// The loader's error names the document's content in some cases, so it is
		// dropped rather than wrapped.
		return nil, ErrKubeconfigInvalid
	}
	if err := checkKubeconfigSafe(apiConfig); err != nil {
		return nil, err
	}
	return apiConfig, nil
}

// restConfigFromKubeconfig parses an inline kubeconfig document, applies the
// safety scan to the whole document and resolves the requested context.
func restConfigFromKubeconfig(raw, contextName string) (*rest.Config, error) {
	apiConfig, err := loadKubeconfigDocument(raw)
	if err != nil {
		return nil, err
	}
	// The scan covers the WHOLE document, not just the selected context. A
	// kubeconfig that carries an exec plugin in an unused context is still a
	// document asking this server to run a command; accepting it because the
	// current context looks harmless would mean the rule depends on which context
	// a later edit selects.
	resolved, err := resolveContext(apiConfig, contextName)
	if err != nil {
		return nil, err
	}
	// The endpoint is validated from the document before the client is built. Doing
	// it here rather than only on the built config matters because clientcmd
	// silently drops credentials for a non-https endpoint: the resulting config
	// would fail as "credential unavailable", which names the wrong problem. The
	// scheme check is what the caller needs to see.
	if err := validateContextServer(apiConfig, resolved); err != nil {
		return nil, err
	}

	// A DirectClientConfig built from the parsed document has no loading rules at
	// all, so it can only ever see this one document. configAccess is nil, which
	// also disables auth-provider persistence.
	clientConfig := clientcmd.NewNonInteractiveClientConfig(*apiConfig, resolved, &clientcmd.ConfigOverrides{}, nil)
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, ErrKubeconfigInvalid
	}
	if err := checkUsable(restConfig); err != nil {
		return nil, err
	}
	if err := validateServerHost(restConfig.Host); err != nil {
		return nil, err
	}
	return restConfig, nil
}

// resolveContext picks the context to use, failing closed when it cannot.
func resolveContext(apiConfig *clientcmdapi.Config, contextName string) (string, error) {
	contextName = strings.TrimSpace(contextName)
	if contextName == "" {
		// Falling back to an empty context would produce a client with no
		// authentication, so an absent current-context is an error.
		contextName = strings.TrimSpace(apiConfig.CurrentContext)
		if contextName == "" {
			return "", ErrContextNotFound
		}
	}
	if _, ok := apiConfig.Contexts[contextName]; !ok {
		return "", ErrContextNotFound
	}
	return contextName, nil
}

// validateContextServer checks the selected context's cluster endpoint.
//
// It runs before the client is built so a document pointing at a non-http(s) URL
// is reported as an invalid API server rather than as a missing credential, which
// is what clientcmd would produce after silently dropping credentials for a
// scheme it will not attach them to.
func validateContextServer(apiConfig *clientcmdapi.Config, contextName string) error {
	context, ok := apiConfig.Contexts[contextName]
	if !ok || context == nil {
		return ErrContextNotFound
	}
	cluster, ok := apiConfig.Clusters[context.Cluster]
	if !ok || cluster == nil {
		return ErrKubeconfigInvalid
	}
	if _, err := normalizeAPIServer(cluster.Server); err != nil {
		return err
	}
	return nil
}

// checkKubeconfigSafe refuses every construct that would read this server's
// filesystem or execute a command on it.
//
// The scan is over all clusters and all users, not only the ones the selected
// context reaches, for the reason given at its call site. It returns the first
// offending sentinel and never the offending value: a path or a command line is
// exactly the material that must not travel back to the submitter.
func checkKubeconfigSafe(apiConfig *clientcmdapi.Config) error {
	if apiConfig == nil {
		return ErrKubeconfigInvalid
	}
	if len(apiConfig.Extensions) > 0 {
		// Top-level extensions are the same opaque plugin payload as the per-object
		// ones below. They are refused for the same reason: this feature cannot
		// vouch for a construct it does not interpret.
		return ErrKubeconfigUnsafe
	}
	for _, cluster := range apiConfig.Clusters {
		if cluster == nil {
			continue
		}
		// A file path for the cluster CA means "read this server's filesystem".
		if strings.TrimSpace(cluster.CertificateAuthority) != "" {
			return ErrKubeconfigUnsafe
		}
		// A proxy URL can redirect the connection to an attacker-chosen endpoint,
		// and a proxy command is another exec surface.
		if strings.TrimSpace(cluster.ProxyURL) != "" {
			return ErrKubeconfigUnsafe
		}
		if len(cluster.Extensions) > 0 {
			// Extensions are opaque plugin payloads this feature does not
			// understand, so it cannot vouch for them.
			return ErrKubeconfigUnsafe
		}
	}
	for _, authInfo := range apiConfig.AuthInfos {
		if authInfo == nil {
			continue
		}
		if authInfo.TokenFile != "" {
			return ErrKubeconfigUnsafe
		}
		if strings.TrimSpace(authInfo.ClientCertificate) != "" ||
			strings.TrimSpace(authInfo.ClientKey) != "" {
			return ErrKubeconfigUnsafe
		}
		if authInfo.Exec != nil {
			return ErrKubeconfigUnsafe
		}
		if authInfo.AuthProvider != nil {
			return ErrKubeconfigUnsafe
		}
		if strings.TrimSpace(authInfo.Impersonate) != "" ||
			strings.TrimSpace(authInfo.ImpersonateUID) != "" ||
			len(authInfo.ImpersonateGroups) > 0 ||
			authInfo.ImpersonateUserExtra != nil {
			// Impersonation would make every request carry an identity the
			// operator never granted, which defeats per-cluster attribution.
			// ImpersonateUID is the act-as-uid field: it is checked explicitly
			// because it is a separate member from the act-as name and groups, so a
			// document that set only the UID would otherwise pass.
			return ErrKubeconfigUnsafe
		}
		if len(authInfo.Extensions) > 0 {
			return ErrKubeconfigUnsafe
		}
	}
	for _, context := range apiConfig.Contexts {
		if context == nil {
			continue
		}
		if len(context.Extensions) > 0 {
			// Context extensions are plugin payloads too. The scan covers them so a
			// document cannot smuggle an unvetted construct in through the one object
			// type that is otherwise only a name-to-cluster mapping.
			return ErrKubeconfigUnsafe
		}
	}
	return nil
}

// restConfigFromToken assembles a bearer-token REST config.
func restConfigFromToken(spec ConnectionSpec) (*rest.Config, error) {
	server, err := normalizeAPIServer(spec.ServerHost)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(spec.BearerToken)
	if token == "" {
		return nil, ErrCredentialUnavailable
	}
	restConfig := &rest.Config{Host: server}
	restConfig.BearerToken = token
	if err := applyTLS(restConfig, spec); err != nil {
		return nil, err
	}
	if err := checkUsable(restConfig); err != nil {
		return nil, err
	}
	return restConfig, nil
}

// restConfigFromClientCert assembles an mTLS REST config.
func restConfigFromClientCert(spec ConnectionSpec) (*rest.Config, error) {
	server, err := normalizeAPIServer(spec.ServerHost)
	if err != nil {
		return nil, err
	}
	certPEM, err := decodePEM(spec.ClientCert, ErrClientCertInvalid)
	if err != nil {
		return nil, err
	}
	keyPEM, err := decodePEM(spec.ClientKey, ErrClientCertInvalid)
	if err != nil {
		return nil, err
	}
	// X509KeyPair both parses the pair and proves it matches, which is the only
	// way to catch a swapped or mismatched certificate before a request is sent.
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, ErrClientCertInvalid
	}
	restConfig := &rest.Config{Host: server}
	restConfig.CertData = certPEM
	restConfig.KeyData = keyPEM
	if err := applyTLS(restConfig, spec); err != nil {
		return nil, err
	}
	if err := checkUsable(restConfig); err != nil {
		return nil, err
	}
	return restConfig, nil
}

// normalizeAPIServer parses and checks the cluster's API server URL.
//
// Only http and https are accepted: any other scheme is either meaningless to
// client-go or, for something like file://, an attempt to reach a different
// subsystem entirely. Userinfo is refused because it would end up in error
// strings, logs and audit rows — the exact leak ADR-0008 forbids.
func normalizeAPIServer(raw string) (string, error) {
	server := strings.TrimSpace(raw)
	if server == "" {
		return "", ErrAPIServerInvalid
	}
	parsed, err := url.Parse(server)
	if err != nil || parsed.Host == "" {
		return "", ErrAPIServerInvalid
	}
	switch parsed.Scheme {
	case "https", "http":
	default:
		return "", ErrAPIServerInvalid
	}
	if parsed.User != nil {
		return "", ErrAPIServerInvalid
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		// A query or fragment on the API server root is not part of the
		// Kubernetes endpoint contract and would be forwarded verbatim to every
		// request.
		return "", ErrAPIServerInvalid
	}
	if path := parsed.Path; path != "" && path != "/" {
		// A path on the API server root is refused rather than stripped. Stripping
		// it would make the three entrypoints disagree: a create would probe the
		// trimmed endpoint, a draft test the untrimmed one, and an update would
		// persist the path into server_host — breaking the "server_host is
		// scheme://host" contract the read surface relies on. Refusing is the only
		// answer that keeps them consistent.
		return "", ErrAPIServerInvalid
	}
	return server, nil
}

// validateServerHost applies the same URL rules to a host that came from a
// kubeconfig document rather than a form field.
func validateServerHost(host string) error {
	_, err := normalizeAPIServer(host)
	return err
}

// applyTLS installs the CA bundle or the verification opt-out.
func applyTLS(restConfig *rest.Config, spec ConnectionSpec) error {
	ca := strings.TrimSpace(spec.CACert)
	if ca != "" && spec.InsecureSkipTLSVerify {
		return ErrTLSConfigConflict
	}
	if spec.InsecureSkipTLSVerify {
		restConfig.TLSClientConfig.Insecure = true
		return nil
	}
	if ca == "" {
		// No CA supplied: the system roots decide. That is a deliberate choice an
		// operator makes by leaving the field empty, not a fallback to a cluster's
		// own bundle.
		return nil
	}
	decoded, err := decodePEM(ca, ErrCACertInvalid)
	if err != nil {
		return err
	}
	if !hasCertificate(decoded) {
		return ErrCACertInvalid
	}
	restConfig.TLSClientConfig.CAData = decoded
	return nil
}

// decodePEM accepts a PEM document as-is or base64-encoded PEM.
//
// Both forms are accepted because an operator copying a certificate from a
// Kubernetes Secret gets base64 and one copying from a file gets PEM, and
// refusing either would send them to an external tool for a transformation the
// server can do itself. The result must contain at least one PEM block, so a
// stray string cannot pass as a certificate.
func decodePEM(raw string, invalid error) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, invalid
	}
	candidate := []byte(trimmed)
	if block, _ := pem.Decode(candidate); block == nil {
		// Not PEM text, so it may be base64 of PEM. StdEncoding is tried first
		// because that is what `kubectl get secret -o jsonpath` prints, then the
		// raw variant, then the URL variant.
		decoded, err := decodeBase64(trimmed)
		if err != nil {
			return nil, invalid
		}
		candidate = decoded
	}
	if block, _ := pem.Decode(candidate); block == nil {
		return nil, invalid
	}
	return candidate, nil
}

// decodeBase64 tries the three standard alphabets.
func decodeBase64(value string) ([]byte, error) {
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if decoded, err := encoding.DecodeString(value); err == nil {
			return decoded, nil
		}
	}
	return nil, ErrKubeconfigInvalid
}

// hasCertificate reports whether the PEM bundle contains at least one parseable
// certificate.
func hasCertificate(bundle []byte) bool {
	for {
		var block *pem.Block
		block, bundle = pem.Decode(bundle)
		if block == nil {
			return false
		}
		if block.Type == "CERTIFICATE" {
			if _, err := x509.ParseCertificate(block.Bytes); err == nil {
				return true
			}
		}
	}
}

// checkUsable rejects a REST config that could not authenticate or that has no
// endpoint.
//
// Only inline authentication counts. A file-backed or plugin-backed credential is
// refused even though client-go would happily use it, because those are exactly
// the constructs that reach this server's filesystem or execute a command. An
// unauthenticated client is refused rather than allowed to try: some clusters
// accept anonymous requests, and silently succeeding that way is exactly the
// "missing credential" case this feature must fail closed on.
func checkUsable(cfg *rest.Config) error {
	if cfg == nil || strings.TrimSpace(cfg.Host) == "" {
		return ErrKubeconfigInvalid
	}
	if cfg.BearerTokenFile != "" ||
		cfg.CertFile != "" ||
		cfg.KeyFile != "" ||
		cfg.CAFile != "" ||
		cfg.ExecProvider != nil ||
		cfg.AuthProvider != nil {
		return ErrKubeconfigUnsafe
	}
	hasAuth := cfg.BearerToken != "" ||
		cfg.Username != "" ||
		// Both halves are required. client-go would otherwise build a transport with
		// a certificate and no key (or vice versa), which fails only at the first
		// request — long after the operator could connect the mistake to the field
		// they filled in.
		(len(cfg.CertData) > 0 && len(cfg.KeyData) > 0)
	if !hasAuth {
		return ErrCredentialUnavailable
	}
	return nil
}

// ParseKubeconfigContexts reports the contexts an inline kubeconfig offers,
// without building a client.
//
// It applies exactly the same safety scan as BuildRESTConfig, so a document that
// cannot be saved cannot be inspected either: an operator never gets a context
// list for a document the save would then refuse, which would look like a
// validation bug rather than a security boundary.
func ParseKubeconfigContexts(raw string) (Contexts, error) {
	apiConfig, err := loadKubeconfigDocument(raw)
	if err != nil {
		return Contexts{}, err
	}

	out := Contexts{CurrentContext: strings.TrimSpace(apiConfig.CurrentContext)}
	names := make([]string, 0, len(apiConfig.Contexts))
	for name := range apiConfig.Contexts {
		names = append(names, name)
	}
	sortStrings(names)
	out.Names = names
	out.ServerHost = kubeconfigServerHost(apiConfig, out.CurrentContext)
	out.hosts = make(map[string]string, len(names))
	for _, name := range names {
		out.hosts[name] = kubeconfigServerHost(apiConfig, name)
	}
	return out, nil
}

// Contexts is the parsed context list of a kubeconfig document.
type Contexts struct {
	// Names are the declared context names, sorted.
	Names []string
	// CurrentContext is the document's current-context, possibly empty.
	CurrentContext string
	// ServerHost is the redacted scheme://host of the current context, empty when
	// it cannot be resolved.
	ServerHost string
	// hosts maps each context name to its own redacted scheme://host, so a caller
	// listing contexts can show where each one points rather than repeating the
	// current context's host for all of them.
	hosts map[string]string
}

// ServerHostFor returns the redacted scheme://host one context points at.
//
// It returns an empty string for a name the document does not declare, so a
// preview never becomes a second way to read a document's details.
func (c Contexts) ServerHostFor(name string) string {
	if c.hosts == nil {
		return ""
	}
	return c.hosts[name]
}

// kubeconfigServerHost resolves the API server host of one context, redacted to
// scheme://host. It returns an empty string for anything it cannot resolve, so a
// preview never becomes a second way to read a document's details.
func kubeconfigServerHost(apiConfig *clientcmdapi.Config, contextName string) string {
	if apiConfig == nil || contextName == "" {
		return ""
	}
	context, ok := apiConfig.Contexts[contextName]
	if !ok || context == nil {
		return ""
	}
	cluster, ok := apiConfig.Clusters[context.Cluster]
	if !ok || cluster == nil {
		return ""
	}
	return displayServer(cluster.Server)
}

// sortStrings sorts in place. It exists so this file does not pull in a
// comparator for one call.
func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// ProbeResult is the outcome of a lightweight connectivity probe. It carries only
// material that is safe to return to an administrator: a redacted host, the
// cluster's Kubernetes version and a controlled sentinel summary.
type ProbeResult struct {
	// Reachable reports whether the API server answered the discovery request.
	Reachable bool
	// ServerVersion is the cluster's git version, e.g. "v1.31.0". Empty when the
	// probe failed.
	ServerVersion string
	// ServerHost is the redacted scheme://host of the probed endpoint.
	ServerHost string
	// Reason is a controlled sentinel explaining a failure. It never carries the
	// client-go error, which embeds hosts, paths and sometimes response bodies.
	Reason error
}

// ProbeConnection performs one lightweight, read-only discovery call against the
// cluster a spec describes.
//
// It is the "save-before-verify" primitive: a manager runs it before persisting a
// new cluster or a rotated credential, so a connection that cannot work is never
// stored. The call is Discovery().ServerVersion(), which is the cheapest
// authenticated read a Kubernetes API server offers and needs no RBAC grant
// beyond the default discovery roles.
//
// The returned result never embeds the client-go error. A caller that wants to
// know why a probe failed gets the sentinel, which is enough to tell "wrong
// credential" from "unreachable" without leaking anything.
func ProbeConnection(ctx context.Context, spec ConnectionSpec) (ProbeResult, error) {
	restConfig, err := BuildRESTConfig(spec)
	if err != nil {
		return ProbeResult{Reason: err}, err
	}
	return probeRESTConfig(ctx, restConfig)
}

// probeRESTConfig probes an already-built REST config. It is separate from
// ProbeConnection so a caller that must build the config anyway (a rotation that
// has to persist it) does not build it twice.
func probeRESTConfig(ctx context.Context, restConfig *rest.Config) (ProbeResult, error) {
	host := displayServer(restConfig.Host)
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		// NewForConfig's error can embed the config's fields, so it is replaced.
		return ProbeResult{ServerHost: host, Reason: ErrKubeconfigInvalid}, ErrKubeconfigInvalid
	}
	version, err := clientset.Discovery().ServerVersionWithContext(probeCtx)
	if err != nil {
		reason := classifyUpstreamError(err)
		return ProbeResult{ServerHost: host, Reason: reason}, reason
	}
	result := ProbeResult{Reachable: true, ServerHost: host}
	if version != nil {
		result.ServerVersion = strings.TrimSpace(version.GitVersion)
	}
	return result, nil
}

// ProbeTimeout bounds one probe. It is a package constant rather than a field so
// a caller cannot accidentally remove the bound: an unbounded probe against an
// unreachable cluster would hold a request open until the client gave up.
const ProbeTimeout = 10 * time.Second

// displayServer reduces an API server URL to scheme://host, dropping userinfo,
// path, query and fragment so a credential or internal path cannot ride along
// into a response, log line or audit row.
func displayServer(host string) string {
	parsed, err := url.Parse(strings.TrimSpace(host))
	if err != nil || parsed.Host == "" {
		return ""
	}
	out := url.URL{Scheme: parsed.Scheme, Host: parsed.Host}
	return out.String()
}
