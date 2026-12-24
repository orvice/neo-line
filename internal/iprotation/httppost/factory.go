package httppost

import (
	"context"
	"errors"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var (
	// ErrNotConfigured: the Server has no IP rotation config.
	ErrNotConfigured = errors.New("ip rotation is not configured for this server")
	// ErrConfigDisabled: the config exists but rotation is switched off.
	ErrConfigDisabled = errors.New("ip rotation is disabled for this server")
	// ErrConfigIncomplete: the config has no endpoint.
	ErrConfigIncomplete = errors.New("ip rotation config has no endpoint")
	// ErrUnsupportedProviderKind: the config names another provider kind.
	ErrUnsupportedProviderKind = errors.New("config does not use the http_post provider")
	// ErrEndpointCarriesSecret: the stored endpoint holds authorization
	// (userinfo, query, fragment, token-like path), e.g. a config written
	// before ADR-0006. It is refused rather than used.
	ErrEndpointCarriesSecret = iprotation.ErrEndpointCarriesSecret
	// ErrConfigRevisionChanged: the config changed after the operation was
	// authorized; the authorization snapshot no longer matches.
	ErrConfigRevisionChanged = errors.New("ip rotation config changed after authorization")
)

// ConfigSource is the read side of the store the Factory needs.
type ConfigSource interface {
	GetIPRotationConfig(ctx context.Context, serverID string) (store.IPRotationConfig, error)
}

// Factory builds a Provider for one Server from that Server's stored config.
// There is intentionally no method that accepts a URL: the stored,
// administrator-written config is the only source of a destination.
type Factory struct {
	Configs     ConfigSource
	Credentials CredentialResolver
	Policy      Policy
}

// ProviderFor loads serverID's config and returns a Provider bound to it. When
// wantRevision is non-zero the config must still be at that revision, which
// ties execution to the revision recorded in the operation's authorization.
func (f *Factory) ProviderFor(ctx context.Context, serverID string, wantRevision uint64) (*Provider, error) {
	if f == nil || f.Configs == nil {
		return nil, errors.New("httppost: factory has no config source")
	}
	cfg, err := f.Configs.GetIPRotationConfig(ctx, serverID)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) || errors.Is(err, store.ErrIPRotationConfigNotFound) {
			return nil, ErrNotConfigured
		}
		return nil, err
	}
	if cfg.ServerID != serverID {
		// A source that returns another Server's config must never be used.
		return nil, ErrNotConfigured
	}
	if !cfg.Enabled {
		return nil, ErrConfigDisabled
	}
	if iprotation.ProviderKind(cfg.ProviderKind) != iprotation.ProviderHTTPPost {
		return nil, ErrUnsupportedProviderKind
	}
	if !cfg.EndpointConfigured() {
		return nil, ErrConfigIncomplete
	}
	if wantRevision != 0 && cfg.Revision != wantRevision {
		return nil, ErrConfigRevisionChanged
	}
	// Only the stored location is used; it must not carry authorization.
	if _, err := iprotation.ValidateStoredEndpoint(cfg.EndpointURL); err != nil {
		return nil, err // fixed messages only; never the URL
	}
	// The only credential source is the protected reference; nothing inline is
	// ever read from the document.
	var credential Secret
	if cfg.CredentialRef != "" {
		if f.Credentials == nil {
			return nil, ErrCredentialUnavailable
		}
		if credential, err = f.Credentials.Resolve(ctx, cfg.CredentialRef); err != nil {
			return nil, ErrCredentialUnavailable
		}
	}
	binding, err := NewBinding(BindingConfig{
		ServerID:           cfg.ServerID,
		EndpointURL:        NewSecret(cfg.EndpointURL),
		Credential:         credential,
		TimeoutSeconds:     cfg.TimeoutSeconds,
		SuccessStatusCodes: cfg.SuccessStatusCodes,
		ResponseIPField:    cfg.ResponseIPField,
		Revision:           cfg.Revision,
	}, f.Policy)
	if err != nil {
		return nil, err
	}
	return NewProvider(binding, f.Policy)
}
