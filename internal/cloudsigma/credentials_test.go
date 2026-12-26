package cloudsigma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestValidateCredentialRefAcceptsPlainNames covers the references the design
// allows: a short lower-case identifier with '-' or '_' separators.
func TestValidateCredentialRefAcceptsPlainNames(t *testing.T) {
	for _, ref := range []string{"clark", "clark-prod", "clark_prod", "a1", "cs-2026-readonly"} {
		if err := ValidateCredentialRef(ref); err != nil {
			t.Fatalf("ValidateCredentialRef(%q) = %v, want nil", ref, err)
		}
	}
}

// TestValidateCredentialRefRejectsUnsafeNames covers every shape that could carry
// a scheme, an inline secret, or a path.
func TestValidateCredentialRefRejectsUnsafeNames(t *testing.T) {
	cases := map[string]string{
		"empty":              "",
		"uppercase":          "Clark",
		"scheme prefix":      "env:clark",
		"file scheme":        "file:///etc/secret",
		"slash":              "clark/prod",
		"at sign":            "user@host",
		"whitespace":         "clark prod",
		"colon only":         ":",
		"reserved env":       "env",
		"reserved http":      "http",
		"reserved prefix":    "env_clark",
		"reserved file":      "file-clark",
		"leading dash":       "-clark",
		"trailing dash":      "clark-",
		"too long":           strings.Repeat("a", 65),
		"control character":  "clark\x00",
		"plaintext word":     "plaintext",
		"newline":            "clark\nprod",
		"basic auth attempt": "basic_auth",
	}
	for name, ref := range cases {
		if err := ValidateCredentialRef(ref); err == nil {
			t.Fatalf("%s: ValidateCredentialRef(%q) = nil, want an error", name, ref)
		}
		if !errors.Is(ValidateCredentialRef(ref), ErrInvalidConfig) {
			t.Fatalf("%s: error is not ErrInvalidConfig", name)
		}
	}
}

// TestEnvResolverResolvesRegisteredReference checks the happy path and that the
// reference maps to the documented variable names.
func TestEnvResolverResolvesRegisteredReference(t *testing.T) {
	env := map[string]string{
		"FISHOPS_CLOUDSIGMA_CLARK_PROD_EMAIL":    "ops@example.com",
		"FISHOPS_CLOUDSIGMA_CLARK_PROD_PASSWORD": "fictional-password",
	}
	resolver, err := NewEnvCredentialResolver("clark-prod")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
	credential, err := resolver.ResolveCredential(context.Background(), "clark-prod")
	if err != nil {
		t.Fatalf("ResolveCredential: %v", err)
	}
	email, secret := credential.basicAuthParts()
	if email != "ops@example.com" || secret != "fictional-password" {
		t.Fatal("resolved credential does not match the configured environment")
	}
}

// TestEnvResolverReadsLegacyPrefix keeps an un-migrated deployment working: the
// pre-rename NEOLINE_ spelling still resolves when the FISHOPS_ one is absent.
func TestEnvResolverReadsLegacyPrefix(t *testing.T) {
	env := map[string]string{
		"NEOLINE_CLOUDSIGMA_CLARK_PROD_EMAIL":    "ops@example.com",
		"NEOLINE_CLOUDSIGMA_CLARK_PROD_PASSWORD": "fictional-password",
	}
	resolver, err := NewEnvCredentialResolver("clark-prod")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
	credential, err := resolver.ResolveCredential(context.Background(), "clark-prod")
	if err != nil {
		t.Fatalf("ResolveCredential: %v", err)
	}
	if email, secret := credential.basicAuthParts(); email != "ops@example.com" || secret != "fictional-password" {
		t.Fatal("legacy variable names did not resolve")
	}

	// The new spelling wins when both are set, so an operator can migrate
	// without the two values silently disagreeing.
	env["FISHOPS_CLOUDSIGMA_CLARK_PROD_EMAIL"] = "new@example.com"
	env["FISHOPS_CLOUDSIGMA_CLARK_PROD_PASSWORD"] = "new-password"
	credential, err = resolver.ResolveCredential(context.Background(), "clark-prod")
	if err != nil {
		t.Fatalf("ResolveCredential: %v", err)
	}
	if email, secret := credential.basicAuthParts(); email != "new@example.com" || secret != "new-password" {
		t.Fatalf("the FISHOPS_ spelling must win, got %q", email)
	}
}

// TestEnvResolverRejectsUnregisteredReference proves a caller cannot reach an
// environment variable that was not registered.
func TestEnvResolverRejectsUnregisteredReference(t *testing.T) {
	resolver, err := NewEnvCredentialResolver("clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(string) (string, bool) {
		t.Fatal("the resolver must not read the environment for an unregistered reference")
		return "", false
	}
	if _, err := resolver.ResolveCredential(context.Background(), "other"); err == nil {
		t.Fatal("expected an error for an unregistered reference")
	} else if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("error = %v, want ErrInvalidConfig", err)
	}
}

// TestEnvResolverRejectsMissingVariables covers a registered reference whose
// variables are absent or empty.
func TestEnvResolverRejectsMissingVariables(t *testing.T) {
	cases := map[string]map[string]string{
		"no variables":    {},
		"empty email":     {"FISHOPS_CLOUDSIGMA_CLARK_EMAIL": "", "FISHOPS_CLOUDSIGMA_CLARK_PASSWORD": "x"},
		"no password":     {"FISHOPS_CLOUDSIGMA_CLARK_EMAIL": "ops@example.com"},
		"blank email":     {"FISHOPS_CLOUDSIGMA_CLARK_EMAIL": "   ", "FISHOPS_CLOUDSIGMA_CLARK_PASSWORD": "x"},
		"newline in pass": {"FISHOPS_CLOUDSIGMA_CLARK_EMAIL": "ops@example.com", "FISHOPS_CLOUDSIGMA_CLARK_PASSWORD": "a\nb"},
	}
	for name, env := range cases {
		resolver, err := NewEnvCredentialResolver("clark")
		if err != nil {
			t.Fatalf("%s: NewEnvCredentialResolver: %v", name, err)
		}
		resolver.LookupEnv = func(key string) (string, bool) {
			value, ok := env[key]
			return value, ok
		}
		if _, err := resolver.ResolveCredential(context.Background(), "clark"); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

// TestNewEnvCredentialResolverRejectsInvalidRegistration keeps a misconfigured
// reference from becoming a runtime surprise.
func TestNewEnvCredentialResolverRejectsInvalidRegistration(t *testing.T) {
	if _, err := NewEnvCredentialResolver("clark", "env:prod"); err == nil {
		t.Fatal("expected construction to fail on an invalid reference")
	}
}

// TestCredentialNeverSerializesOrFormats is the core D2 leak assertion: no
// formatting verb and no JSON encoder may reveal either half of the credential.
func TestCredentialNeverSerializesOrFormats(t *testing.T) {
	credential, err := NewCredential("fictional@example.com", "super-secret-api-password")
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	rendered := []string{
		fmt.Sprint(credential),
		fmt.Sprintf("%v", credential),
		fmt.Sprintf("%+v", credential),
		fmt.Sprintf("%#v", credential),
		fmt.Sprintf("%s", credential),
		credential.String(),
		credential.GoString(),
	}
	for _, text := range rendered {
		if strings.Contains(text, "super-secret-api-password") {
			t.Fatalf("formatted credential leaked the secret: %q", text)
		}
		if strings.Contains(text, "fictional@example.com") {
			t.Fatalf("formatted credential leaked the email: %q", text)
		}
	}
	if _, err := json.Marshal(credential); err == nil {
		t.Fatal("Credential marshaled to JSON; it must refuse")
	}
}

// TestNewCredentialRejectsIncompleteValues covers the constructor guards.
func TestNewCredentialRejectsIncompleteValues(t *testing.T) {
	cases := []struct{ email, secret string }{
		{"", "secret"},
		{"ops@example.com", ""},
		{"   ", "secret"},
		{"ops@example.com", "has space\nand newline"},
		{"ops @example.com", "secret"},
	}
	for _, tc := range cases {
		if _, err := NewCredential(tc.email, tc.secret); err == nil {
			t.Fatalf("NewCredential(%q, %q) = nil error, want rejection", tc.email, tc.secret)
		}
	}
}

// TestStaticResolverHonorsItsSingleReference keeps the test resolver honest.
func TestStaticResolverHonorsItsSingleReference(t *testing.T) {
	credential, err := NewCredential("ops@example.com", "secret")
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	resolver := StaticCredentialResolver{Ref: "clark", Credential: credential}
	if _, err := resolver.ResolveCredential(context.Background(), "clark"); err != nil {
		t.Fatalf("ResolveCredential(clark): %v", err)
	}
	if _, err := resolver.ResolveCredential(context.Background(), "other"); err == nil {
		t.Fatal("expected an error for a foreign reference")
	}
	if _, err := resolver.ResolveCredential(context.Background(), ""); err == nil {
		t.Fatal("expected an error for an empty reference")
	}
}
