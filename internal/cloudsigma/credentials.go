package cloudsigma

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// credentialRefPattern bounds a credential reference to a plain identifier. It
// deliberately excludes ':', '/', '@', whitespace, and control characters, so a
// reference can never carry a scheme, a URL, or an inline username/password.
var credentialRefPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]{0,62}[a-z0-9])?$`)

// reservedCredentialRefs are prefixes that would look like a scheme or an inline
// secret. A reference equal to one of them, or starting with one of them plus a
// separator, is refused even though it matches the character pattern.
var reservedCredentialRefs = []string{
	"env", "file", "http", "https", "url", "vault", "basic", "bearer",
	"aws", "gcp", "plain", "plaintext", "raw", "secret", "token", "password",
}

// ValidateCredentialRef reports whether ref is a well-formed protected
// credential reference. An empty reference is invalid: a binding must always
// name where its credential comes from.
func ValidateCredentialRef(ref string) error {
	if ref == "" {
		return newError(KindInvalidConfig, "credential_ref", 0, "credential_ref is empty")
	}
	if !credentialRefPattern.MatchString(ref) {
		return newError(KindInvalidConfig, "credential_ref", 0,
			"credential_ref must be 1-64 chars of lowercase letters, digits, '_' or '-', starting and ending alphanumeric")
	}
	for _, reserved := range reservedCredentialRefs {
		if ref == reserved || strings.HasPrefix(ref, reserved+"_") || strings.HasPrefix(ref, reserved+"-") {
			return newError(KindInvalidConfig, "credential_ref", 0,
				fmt.Sprintf("credential_ref %q uses a reserved prefix", ref))
		}
	}
	return nil
}

// Credential is a resolved CloudSigma Basic Auth pair. Its fields are
// unexported and the only exported accessors return copies, so a Credential
// cannot be printed, JSON-encoded, or formatted by reflection.
type Credential struct {
	email  string
	secret string
}

// NewCredential builds a Credential from a CloudSigma account email and API
// password. Both parts are required and neither may contain control characters
// or whitespace, which would corrupt an Authorization header.
func NewCredential(email, secret string) (Credential, error) {
	email = strings.TrimSpace(email)
	if email == "" || secret == "" {
		return Credential{}, newError(KindInvalidConfig, "credential", 0, "credential email and secret are required")
	}
	if strings.ContainsAny(email, " \t\r\n\x00") || strings.ContainsAny(secret, "\r\n\x00") {
		return Credential{}, newError(KindInvalidConfig, "credential", 0, "credential contains invalid characters")
	}
	return Credential{email: email, secret: secret}, nil
}

// basicAuthParts returns the credential halves for a Basic Auth header. It is
// unexported so the halves cannot be obtained outside the package.
func (c Credential) basicAuthParts() (string, string) {
	return c.email, c.secret
}

// IsZero reports whether the credential is unset.
func (c Credential) IsZero() bool {
	return c.email == "" && c.secret == ""
}

// String redacts the credential. It also satisfies fmt.Stringer, which keeps
// fmt from printing the unexported fields through reflection.
func (c Credential) String() string { return "cloudsigma.Credential(redacted)" }

// GoString redacts the credential under %#v.
func (c Credential) GoString() string { return "cloudsigma.Credential(redacted)" }

// Format redacts the credential for every fmt verb, including %v and %+v.
func (c Credential) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte("cloudsigma.Credential(redacted)"))
}

// MarshalJSON refuses to serialize a credential.
func (c Credential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("cloudsigma: Credential must not be serialized")
}

// CredentialResolver resolves a protected credential reference into a
// Credential at request time. Implementations must never return a credential for
// an empty, unknown, or malformed reference.
type CredentialResolver interface {
	ResolveCredential(ctx context.Context, ref string) (Credential, error)
}

// EnvCredentialResolver resolves references against a fixed set of named
// environment variables. A reference maps to two variables:
//
//	FISHOPS_CLOUDSIGMA_<REF>_EMAIL
//	FISHOPS_CLOUDSIGMA_<REF>_PASSWORD
//
// where <REF> is the reference upper-cased with '-' replaced by '_'. The mapping
// is closed: a reference that is not in the configured set is refused, so a
// caller cannot reach an arbitrary environment variable. Values are read at
// resolve time and never cached.
//
// LegacyEnvCredentialResolverPrefix is still read as a fallback so an existing
// deployment keeps working across the rename without touching its secrets.
type EnvCredentialResolver struct {
	// LookupEnv reads an environment variable. When nil, os.LookupEnv is used.
	// Tests set it to keep the process environment untouched.
	LookupEnv func(string) (string, bool)
	// refs is the registered reference set. It is a map rather than a slice so
	// membership is unambiguous and duplicates cannot accumulate.
	refs map[string]struct{}
}

// EnvCredentialResolverPrefix is the prefix for the environment variables that
// back EnvCredentialResolver.
const EnvCredentialResolverPrefix = "FISHOPS_CLOUDSIGMA_"

// LegacyEnvCredentialResolverPrefix is the pre-rename prefix. It is consulted
// only when the FISHOPS_-prefixed variable is absent, so a deployment can move
// at its own pace and both spellings cannot silently disagree.
const LegacyEnvCredentialResolverPrefix = "NEOLINE_CLOUDSIGMA_"

// NewEnvCredentialResolver registers refs as the only resolvable references. An
// invalid reference fails the whole construction so a misconfigured binding is
// rejected at startup rather than on the first request.
func NewEnvCredentialResolver(refs ...string) (*EnvCredentialResolver, error) {
	r := &EnvCredentialResolver{refs: make(map[string]struct{}, len(refs))}
	for _, ref := range refs {
		if err := ValidateCredentialRef(ref); err != nil {
			return nil, err
		}
		r.refs[ref] = struct{}{}
	}
	return r, nil
}

// Refs returns the registered references in sorted order.
func (r *EnvCredentialResolver) Refs() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.refs))
	for ref := range r.refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

// ResolveCredential implements CredentialResolver.
func (r *EnvCredentialResolver) ResolveCredential(ctx context.Context, ref string) (Credential, error) {
	const op = "resolve_credential"
	if err := ctx.Err(); err != nil {
		return Credential{}, newError(KindTimeout, op, 0, "context ended before the credential was resolved")
	}
	if r == nil {
		return Credential{}, newError(KindInvalidConfig, op, 0, "no credential resolver configured")
	}
	if err := ValidateCredentialRef(ref); err != nil {
		return Credential{}, err
	}
	if _, ok := r.refs[ref]; !ok {
		// The message names the reference, which is a public identifier, and
		// never the variable or its value.
		return Credential{}, newError(KindInvalidConfig, op, 0,
			fmt.Sprintf("credential_ref %q is not registered", ref))
	}
	lookup := r.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	suffix := envRefSuffix(ref)
	emailVar, email, ok := lookupFirst(lookup, EnvCredentialResolverPrefix+suffix+"_EMAIL", LegacyEnvCredentialResolverPrefix+suffix+"_EMAIL")
	if !ok || strings.TrimSpace(email) == "" {
		return Credential{}, newError(KindInvalidConfig, op, 0,
			fmt.Sprintf("credential_ref %q is registered but %s is not set", ref, emailVar))
	}
	passwordVar, password, ok := lookupFirst(lookup, EnvCredentialResolverPrefix+suffix+"_PASSWORD", LegacyEnvCredentialResolverPrefix+suffix+"_PASSWORD")
	if !ok || password == "" {
		return Credential{}, newError(KindInvalidConfig, op, 0,
			fmt.Sprintf("credential_ref %q is registered but %s is not set", ref, passwordVar))
	}
	credential, err := NewCredential(email, password)
	if err != nil {
		return Credential{}, err
	}
	return credential, nil
}

// envRefSuffix converts a reference into the upper-case environment suffix.
func envRefSuffix(ref string) string {
	return strings.ToUpper(strings.ReplaceAll(ref, "-", "_"))
}

// lookupFirst returns the first variable in names that is present and non-empty,
// along with the name it matched. The new spelling wins, so a deployment that
// sets both is unambiguous; the legacy spelling is the fallback that keeps an
// un-migrated environment working.
func lookupFirst(lookup func(string) (string, bool), names ...string) (string, string, bool) {
	for _, name := range names {
		if v, ok := lookup(name); ok && v != "" {
			return name, v, true
		}
	}
	return names[0], "", false
}

// StaticCredentialResolver resolves a single reference from memory. It exists for
// tests and for callers that inject a credential through their own protected
// channel; it still refuses an unregistered reference so the resolver contract
// holds.
type StaticCredentialResolver struct {
	// Ref is the single reference this resolver answers for.
	Ref string
	// Credential is the value returned for Ref.
	Credential Credential
}

// ResolveCredential implements CredentialResolver.
func (r StaticCredentialResolver) ResolveCredential(ctx context.Context, ref string) (Credential, error) {
	const op = "resolve_credential"
	if err := ctx.Err(); err != nil {
		return Credential{}, newError(KindTimeout, op, 0, "context ended before the credential was resolved")
	}
	if err := ValidateCredentialRef(ref); err != nil {
		return Credential{}, err
	}
	if ref != r.Ref {
		return Credential{}, newError(KindInvalidConfig, op, 0,
			fmt.Sprintf("credential_ref %q is not registered", ref))
	}
	if r.Credential.IsZero() {
		return Credential{}, newError(KindInvalidConfig, op, 0,
			fmt.Sprintf("credential_ref %q has no credential", ref))
	}
	return r.Credential, nil
}

var _ CredentialResolver = (*EnvCredentialResolver)(nil)
var _ CredentialResolver = StaticCredentialResolver{}
