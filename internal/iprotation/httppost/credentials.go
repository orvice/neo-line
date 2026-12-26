package httppost

import (
	"context"
	"errors"
	"os"
	"strings"
)

// ErrCredentialUnavailable is returned when a credential reference cannot be
// resolved. It deliberately never names the reference or the lookup key.
var ErrCredentialUnavailable = errors.New("credential reference could not be resolved")

// EnvCredentialPrefix is the default environment variable prefix used by
// EnvCredentialResolver.
const EnvCredentialPrefix = "FISHOPS_IP_ROTATION_CREDENTIAL_"

// LegacyEnvCredentialPrefix is the pre-rename prefix. EnvCredentialResolver
// falls back to it when the FISHOPS_-prefixed variable is absent, so an existing
// deployment keeps rotating without moving its secrets first.
const LegacyEnvCredentialPrefix = "NEOLINE_IP_ROTATION_CREDENTIAL_"

// EnvCredentialResolver resolves a credential_ref from the process environment:
// reference "tw1-token" maps to FISHOPS_IP_ROTATION_CREDENTIAL_TW1_TOKEN. The
// secret therefore lives in the deployment's secret store, never in MongoDB,
// exports, logs or operation history.
type EnvCredentialResolver struct {
	// Prefix defaults to EnvCredentialPrefix.
	Prefix string
	// Lookup defaults to os.LookupEnv; tests replace it.
	Lookup func(string) (string, bool)
}

// EnvKey returns the environment variable name for ref.
func (r EnvCredentialResolver) EnvKey(ref string) string {
	prefix := r.Prefix
	if prefix == "" {
		prefix = EnvCredentialPrefix
	}
	return prefix + envRefSuffix(ref)
}

// LegacyEnvKey returns the pre-rename variable name for ref. It is only used
// when EnvKey is absent, and only when the resolver is using the default
// prefix: a caller that set Prefix explicitly asked for that namespace alone.
func (r EnvCredentialResolver) LegacyEnvKey(ref string) string {
	if r.Prefix != "" && r.Prefix != EnvCredentialPrefix {
		return ""
	}
	return LegacyEnvCredentialPrefix + envRefSuffix(ref)
}

// envRefSuffix upper-cases ref and maps every non-alphanumeric byte to '_'.
func envRefSuffix(ref string) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(ref) {
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Resolve implements CredentialResolver.
func (r EnvCredentialResolver) Resolve(_ context.Context, ref string) (Secret, error) {
	if ref == "" {
		return Secret{}, ErrCredentialUnavailable
	}
	lookup := r.Lookup
	if lookup == nil {
		lookup = os.LookupEnv
	}
	v, ok := lookup(r.EnvKey(ref))
	if (!ok || strings.TrimSpace(v) == "") && r.LegacyEnvKey(ref) != "" {
		v, ok = lookup(r.LegacyEnvKey(ref))
	}
	if !ok || strings.TrimSpace(v) == "" {
		return Secret{}, ErrCredentialUnavailable
	}
	return NewSecret(strings.TrimSpace(v)), nil
}
