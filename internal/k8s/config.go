package k8s

import (
	"errors"
	"fmt"
	"strings"
)

// ClusterConfig declares one Kubernetes cluster the deployment may reach. It is
// runtime configuration, not business configuration: cluster connections are
// infrastructure, so they live in the deployment's config file and never in
// MongoDB.
//
// Credential sourcing is deliberately explicit. Each cluster names exactly one
// source, and nothing falls back to the process's default ~/.kube/config. That
// fallback is what would let one cluster silently answer with another cluster's
// credentials, or with a developer's personal kubeconfig, so it is not a
// convenience this package offers.
type ClusterConfig struct {
	// ID is the stable identifier every request names as its target. Required
	// and unique across clusters.
	ID string `yaml:"id"`
	// Name is the display name shown to operators. Defaults to ID.
	Name string `yaml:"name"`
	// Enabled gates the cluster. Nil means enabled, so a config that only lists
	// a cluster gets it; an explicit false turns it off without deleting the
	// credential wiring.
	Enabled *bool `yaml:"enabled"`

	// KubeconfigPath is a local file path to a kubeconfig dedicated to this
	// cluster. The deployment mounts one file per cluster; the path is never
	// returned to a client, written to an audit row or logged.
	KubeconfigPath string `yaml:"kubeconfig_path"`
	// KubeconfigContext selects a context inside that kubeconfig. Empty uses the
	// file's current-context. It is an error for the named context to be absent:
	// silently using another context would target the wrong cluster.
	KubeconfigContext string `yaml:"kubeconfig_context"`
	// KubeconfigEnv names an environment variable holding the kubeconfig
	// document itself. It is an alternative to KubeconfigPath for deployments
	// that inject credentials as environment values.
	KubeconfigEnv string `yaml:"kubeconfig_env"`

	// APIServer is the cluster's API endpoint when credentials are assembled
	// from parts rather than a kubeconfig file.
	APIServer string `yaml:"api_server"`
	// CACertPath / CACertData / CACertEnv supply the cluster CA. CACertPath is a
	// local file, CACertData is base64-encoded PEM, and CACertEnv names an
	// environment variable holding base64-encoded PEM.
	CACertPath string `yaml:"ca_cert_path"`
	CACertData string `yaml:"ca_cert_data"`
	CACertEnv  string `yaml:"ca_cert_env"`
	// BearerTokenEnv names the environment variable holding the bearer token.
	// The token itself is read at startup and never stored anywhere else.
	BearerTokenEnv string `yaml:"bearer_token_env"`
}

// KubernetesConfig is the whole `kubernetes` section.
type KubernetesConfig struct {
	Clusters []ClusterConfig `yaml:"clusters"`
}

// IsEnabled reports whether the cluster is switched on. Absent means enabled.
func (c ClusterConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// DisplayName returns the operator-facing name.
func (c ClusterConfig) DisplayName() string {
	if name := strings.TrimSpace(c.Name); name != "" {
		return name
	}
	return strings.TrimSpace(c.ID)
}

// credentialSource identifies which mutually exclusive source a cluster uses.
type credentialSource string

const (
	sourceNone       credentialSource = ""
	sourceKubeconfig credentialSource = "kubeconfig_path"
	sourceEnv        credentialSource = "kubeconfig_env"
	sourceParts      credentialSource = "api_server"
)

// source resolves which source the cluster declares and rejects ambiguity. Two
// sources at once is a configuration error, not a precedence puzzle: a typo that
// left both a path and an api_server set would otherwise send requests to
// whichever the code happened to prefer.
func (c ClusterConfig) source() (credentialSource, error) {
	has := func(v string) bool { return strings.TrimSpace(v) != "" }
	declared := 0
	src := sourceNone
	if has(c.KubeconfigPath) {
		declared++
		src = sourceKubeconfig
	}
	if has(c.KubeconfigEnv) {
		declared++
		src = sourceEnv
	}
	if has(c.APIServer) {
		declared++
		src = sourceParts
	}
	switch declared {
	case 0:
		return sourceNone, fmt.Errorf("%w: cluster %q declares no credential source (set kubeconfig_path, kubeconfig_env or api_server)", ErrKubeconfigUnavailable, c.ID)
	case 1:
		return src, nil
	default:
		return sourceNone, fmt.Errorf("%w: cluster %q declares more than one credential source; set exactly one of kubeconfig_path, kubeconfig_env or api_server", ErrKubeconfigInvalid, c.ID)
	}
}

// validate rejects structurally invalid clusters before any credential is read.
func (c ClusterConfig) validate() error {
	if strings.TrimSpace(c.ID) == "" {
		return fmt.Errorf("%w: every kubernetes cluster needs an id", ErrClusterIDRequired)
	}
	_, err := c.source()
	return err
}

// Validate checks the whole section for duplicate ids and missing sources. It
// runs at startup so a broken cluster config fails the boot instead of failing
// an operator's request later.
func (c KubernetesConfig) Validate() error {
	seen := make(map[string]struct{}, len(c.Clusters))
	for _, cluster := range c.Clusters {
		if err := cluster.validate(); err != nil {
			return err
		}
		id := strings.TrimSpace(cluster.ID)
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%w: %q", ErrClusterDuplicate, id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// ErrNoClusters is returned when the section is empty. Callers treat it as "the
// feature is off" rather than a failure.
var ErrNoClusters = errors.New("no kubernetes clusters are configured")
