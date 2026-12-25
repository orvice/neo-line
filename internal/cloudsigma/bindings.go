package cloudsigma

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// This file implements the controlled local instance binding configuration. It is
// the only place a caller can declare which CloudSigma instances NeoLine may read.
//
// The configuration is deliberately closed. A binding file can express a server
// id, a region, an instance uuid, a credential reference, an optional expected
// address, and an enabled flag. It cannot express a credential, an API URL, a
// username, a password, or any other field: the decoder rejects unknown keys, so a
// hand-written file with a "password" or "api_url" entry fails to load instead of
// being silently ignored.

// ErrBindingsDisabled is returned when the binding registry is used while the
// feature is not configured.
var ErrBindingsDisabled = errors.New("cloudsigma: read-only bindings are not configured")

// ErrUnboundInstance is returned when a server id has no enabled binding. Callers
// map it to a not-found style response and must not issue an upstream request.
var ErrUnboundInstance = errors.New("cloudsigma: server has no enabled CloudSigma binding")

// BindingFile is the on-disk shape of the binding configuration.
//
// The only accepted top-level key is "bindings". Because the decoder is strict, a
// file that also carries, for example, a top-level "credentials" map is rejected.
type BindingFile struct {
	Bindings []BindingEntry `yaml:"bindings"`
}

// BindingEntry is one binding as written in the configuration file.
//
// Every field is an identifier or a flag. There is intentionally no field for a
// secret, a username, a password, or a URL, and unknown keys are rejected at
// decode time, so the file cannot be used to smuggle either in.
type BindingEntry struct {
	// ServerID is the NeoLine server identifier. It is the only lookup key a
	// caller may supply.
	ServerID string `yaml:"server_id"`
	// Region selects the API root from the compiled-in whitelist. Only "crk" is
	// accepted.
	Region string `yaml:"region"`
	// InstanceUUID is the CloudSigma server uuid inside that region.
	InstanceUUID string `yaml:"instance_uuid"`
	// CredentialRef names a protected credential registered with the resolver.
	CredentialRef string `yaml:"credential_ref"`
	// ExpectedPublicIPv4 optionally pins the public address the instance should
	// run, so a silent renumbering is detected as an identity mismatch.
	ExpectedPublicIPv4 string `yaml:"expected_public_ipv4"`
	// Enabled gates the binding. A binding is disabled unless this is explicitly
	// true, which keeps a half-written entry from becoming live by accident.
	Enabled bool `yaml:"enabled"`
}

// Registry is the validated set of enabled bindings, keyed by server id. It is
// safe for concurrent use and immutable after construction.
//
// Every service it hands out is built from a binding the registry itself
// validated, so a request handler cannot widen what is readable: it can only name
// a server id, and only a pre-validated binding answers.
type Registry struct {
	// services is keyed by server id. Building them eagerly means a
	// misconfiguration surfaces at startup rather than on the first request.
	services map[string]*ReadOnlyService
	// summaries is the redacted view of each binding, for diagnostics and for a
	// future "list bindings" surface. It never carries the credential reference.
	summaries map[string]BindingSummary
	// enabled is false when the feature is not configured at all.
	enabled bool
}

// DeclaredCredentialRefs reads a binding file and returns the distinct credential
// references it declares, sorted.
//
// It exists so startup can build a resolver that knows exactly the references the
// file names, without the caller having to repeat them in a second configuration
// key that could drift out of sync. The file is parsed with the same strict decoder
// the registry uses, so an illegal field is rejected here too.
//
// The returned references are public identifiers. No credential is read, and the
// values are never logged by this function.
func DeclaredCredentialRefs(path string) ([]string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cloudsigma: read bindings file: %w", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var file BindingFile
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("cloudsigma: decode bindings: %s", sanitizeDecodeError(err))
	}
	seen := make(map[string]struct{}, len(file.Bindings))
	refs := make([]string, 0, len(file.Bindings))
	for _, entry := range file.Bindings {
		ref := strings.TrimSpace(entry.CredentialRef)
		if ref == "" {
			// An entry without a reference is caught by the registry with a
			// better message; skipping it here keeps this function a pure reader.
			continue
		}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs, nil
}

// RegistryOptions configures how a Registry is built.
type RegistryOptions struct {
	// Resolver resolves credential references. Required when any binding exists.
	Resolver CredentialResolver
	// Timeout bounds one upstream request. Zero uses DefaultTimeout.
	Timeout time.Duration
	// MaxResponseBytes caps a response body. Zero uses DefaultMaxResponseBytes.
	MaxResponseBytes int64
	// BaseURL and AllowLoopbackHTTP are the loopback test override. They exist so
	// the integration tests can point the real client at a mock; production
	// callers leave them empty.
	BaseURL           string
	AllowLoopbackHTTP bool
}

// LoadRegistry reads a binding file and returns a validated registry.
//
// A path that is empty means the feature is not configured: the returned registry
// is disabled, every lookup fails, and no upstream client is built. That is the
// default, so an operator must opt in explicitly.
func LoadRegistry(path string, opts RegistryOptions) (*Registry, error) {
	if strings.TrimSpace(path) == "" {
		return disabledRegistry(), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cloudsigma: read bindings file: %w", err)
	}
	return ParseRegistry(raw, opts)
}

// ParseRegistry decodes and validates binding YAML from memory. It is exported so
// tests and a future config import path can validate a document without touching
// the filesystem.
func ParseRegistry(raw []byte, opts RegistryOptions) (*Registry, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("cloudsigma: bindings file is empty")
	}

	// Strict decoding is the guard against a hand-written file that tries to
	// supply a credential or an API URL. A known-field violation names only the
	// offending key, never a value.
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var file BindingFile
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("cloudsigma: decode bindings: %s", sanitizeDecodeError(err))
	}

	if len(file.Bindings) == 0 {
		// An explicitly empty file is a configuration error rather than a silently
		// disabled feature: the operator asked for bindings and supplied none.
		return nil, errors.New("cloudsigma: bindings file declares no bindings")
	}
	if opts.Resolver == nil {
		return nil, errors.New("cloudsigma: a credential resolver is required when bindings are configured")
	}

	registry := &Registry{
		services:  make(map[string]*ReadOnlyService, len(file.Bindings)),
		summaries: make(map[string]BindingSummary, len(file.Bindings)),
		enabled:   true,
	}

	registered := registeredRefs(opts.Resolver)
	seen := make(map[string]struct{}, len(file.Bindings))

	for index, entry := range file.Bindings {
		binding, err := entry.toBinding(registered)
		if err != nil {
			// The index is included so an operator can find the entry; the entry's
			// credential reference is not echoed.
			return nil, fmt.Errorf("cloudsigma: binding %d: %w", index, err)
		}
		// Duplicate detection covers every entry, enabled or not, so a file cannot
		// declare the same server twice with one of them parked.
		if _, duplicate := seen[binding.ServerID]; duplicate {
			return nil, fmt.Errorf("cloudsigma: binding %d: duplicate server_id %q", index, binding.ServerID)
		}
		seen[binding.ServerID] = struct{}{}

		// The summary is recorded for every entry so diagnostics can show a parked
		// binding. The service is built only for an enabled one, which is what
		// keeps a disabled instance unreachable at runtime.
		registry.summaries[binding.ServerID] = binding.Summary()
		if !binding.Enabled {
			continue
		}

		client, err := NewClient(Config{
			Resolver:          opts.Resolver,
			Timeout:           opts.Timeout,
			MaxResponseBytes:  opts.MaxResponseBytes,
			BaseURL:           opts.BaseURL,
			AllowLoopbackHTTP: opts.AllowLoopbackHTTP,
		}, binding)
		if err != nil {
			return nil, fmt.Errorf("cloudsigma: binding %d: %w", index, err)
		}
		service, err := NewReadOnlyServiceFromClient(client)
		if err != nil {
			return nil, fmt.Errorf("cloudsigma: binding %d: %w", index, err)
		}
		registry.services[binding.ServerID] = service
	}

	return registry, nil
}

// toBinding validates one entry into an InstanceBinding.
//
// A disabled entry is validated exactly like an enabled one. That is deliberate:
// an operator who sets enabled: false to park one instance should still be told
// about a typo in that entry — a bad region, a malformed uuid, an unregistered
// reference — rather than discover it when the instance is re-enabled. The
// returned binding carries Enabled: false, and the caller keeps it out of the
// live service map.
func (e BindingEntry) toBinding(registered map[string]struct{}) (InstanceBinding, error) {
	serverID := strings.TrimSpace(e.ServerID)
	if serverID == "" {
		return InstanceBinding{}, errors.New("server_id is required")
	}
	region, err := ParseRegion(e.Region)
	if err != nil {
		return InstanceBinding{}, err
	}
	credentialRef := strings.TrimSpace(e.CredentialRef)
	if err := ValidateCredentialRef(credentialRef); err != nil {
		return InstanceBinding{}, err
	}
	if _, ok := registered[credentialRef]; !ok {
		// The reference is a public identifier, so naming it is safe; the
		// credential behind it is never touched here.
		return InstanceBinding{}, fmt.Errorf("credential_ref %q is not registered with the resolver", credentialRef)
	}
	binding := InstanceBinding{
		ServerID:           serverID,
		CredentialRef:      credentialRef,
		Region:             region,
		InstanceUUID:       strings.TrimSpace(e.InstanceUUID),
		ExpectedPublicIPv4: strings.TrimSpace(e.ExpectedPublicIPv4),
		Enabled:            e.Enabled,
	}
	// Validate runs on both enabled and disabled entries, so a parked entry cannot
	// hide a defect. It checks the identifier shapes only; it does not read a
	// credential.
	if err := binding.Validate(); err != nil {
		return InstanceBinding{}, err
	}
	return binding, nil
}

// registeredRefs returns the references the resolver will answer for. A resolver
// that cannot enumerate its references yields an empty set, which makes every
// binding fail validation: without an enumeration the registry cannot prove a
// reference is registered, so it refuses rather than assuming.
func registeredRefs(resolver CredentialResolver) map[string]struct{} {
	lister, ok := resolver.(interface{ Refs() []string })
	if !ok {
		return map[string]struct{}{}
	}
	refs := lister.Refs()
	out := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		out[ref] = struct{}{}
	}
	return out
}

// disabledRegistry returns a registry that refuses every lookup.
func disabledRegistry() *Registry {
	return &Registry{
		services:  map[string]*ReadOnlyService{},
		summaries: map[string]BindingSummary{},
		enabled:   false,
	}
}

// Enabled reports whether any binding is configured.
func (r *Registry) Enabled() bool {
	return r != nil && r.enabled && len(r.services) > 0
}

// Service returns the read-only service for an enabled binding. An unknown or
// disabled server id yields ErrUnboundInstance, and no upstream request is made.
//
// The returned service is bound to exactly one instance; a caller cannot influence
// which instance, region, credential, or URL it reads.
func (r *Registry) Service(serverID string) (*ReadOnlyService, error) {
	if !r.Enabled() {
		return nil, ErrBindingsDisabled
	}
	service, ok := r.services[strings.TrimSpace(serverID)]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnboundInstance, strings.TrimSpace(serverID))
	}
	return service, nil
}

// Summaries returns the redacted bindings sorted by server id. It omits the
// credential reference so a diagnostics surface cannot be used to enumerate
// protected references.
func (r *Registry) Summaries() []BindingSummary {
	if r == nil {
		return nil
	}
	out := make([]BindingSummary, 0, len(r.summaries))
	for _, summary := range r.summaries {
		out = append(out, summary)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServerID < out[j].ServerID })
	return out
}

// ServerIDs returns the enabled server ids in sorted order.
func (r *Registry) ServerIDs() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.services))
	for serverID := range r.services {
		out = append(out, serverID)
	}
	sort.Strings(out)
	return out
}

// sanitizeDecodeError reduces a strict-decode failure to a message that names the
// offending key without echoing the value. yaml.v3 includes the offending line in
// some messages; the key is what an operator needs, and the value may be a
// credential someone mistakenly put in the file.
func sanitizeDecodeError(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	// yaml.v3 formats a known-field violation as
	//   yaml: unmarshal errors:\n  line N: field <name> not found in type ...
	// Keep the field name and drop anything that looks like a value.
	if index := strings.Index(message, "field "); index >= 0 {
		remainder := message[index:]
		if end := strings.IndexAny(remainder, "\n"); end >= 0 {
			remainder = remainder[:end]
		}
		return "unknown or invalid field: " + strings.TrimSpace(remainder)
	}
	if strings.Contains(message, "cannot unmarshal") {
		// The type mismatch message can include the value; report only the shape.
		return "a field has the wrong type"
	}
	return "the bindings document is not valid YAML"
}
