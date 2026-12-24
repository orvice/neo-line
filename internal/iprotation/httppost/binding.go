package httppost

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"github.com/orvice/neo-line/internal/iprotation"
)

var (
	// ErrInsecureEndpoint is returned for a plain-http endpoint when the policy
	// does not allow it. Production policy requires https.
	ErrInsecureEndpoint = errors.New("endpoint must use https")
	// ErrEndpointNotPermitted is returned when the endpoint is a literal IP in
	// a range the policy forbids (loopback, private, link-local, ...).
	ErrEndpointNotPermitted = errors.New("endpoint destination is not permitted")
	// ErrInvalidCredential is returned for a credential that cannot be sent as
	// a header value.
	ErrInvalidCredential = errors.New("credential contains characters that are not allowed")
	// ErrServerIDRequired is returned when a Binding has no Server.
	ErrServerIDRequired = errors.New("server_id is required")
)

// BindingConfig is the raw, preconfigured material for one Server. It is the
// only way to point a Provider at an endpoint.
type BindingConfig struct {
	ServerID           string
	EndpointURL        Secret
	Credential         Secret
	TimeoutSeconds     uint32
	SuccessStatusCodes []uint32
	ResponseIPField    string
	// Revision is the config revision the binding was built from.
	Revision uint64
}

// Binding is a validated, immutable one-Server provider binding. Its String /
// Format methods print only the Server and the endpoint host.
type Binding struct {
	serverID        string
	endpoint        Secret
	host            string
	credential      Secret
	timeoutSeconds  uint32
	successCodes    map[uint32]struct{}
	responseIPField string
	revision        uint64
}

// NewBinding validates cfg against policy and returns the binding. All limits
// the config leaves empty receive their documented defaults.
func NewBinding(cfg BindingConfig, policy Policy) (Binding, error) {
	if strings.TrimSpace(cfg.ServerID) == "" {
		return Binding{}, ErrServerIDRequired
	}
	raw := cfg.EndpointURL.Reveal()
	host, err := iprotation.ParseEndpointURL(raw)
	if err != nil {
		return Binding{}, err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Binding{}, iprotation.ErrInvalidEndpointURL
	}
	if u.Scheme == "http" && !policy.AllowInsecureHTTP {
		return Binding{}, ErrInsecureEndpoint
	}
	if ip, perr := netip.ParseAddr(u.Hostname()); perr == nil && !policy.AllowPrivateDestinations && !destinationAllowed(ip) {
		return Binding{}, ErrEndpointNotPermitted
	}
	if cred := cfg.Credential.Reveal(); cred != "" {
		for _, r := range cred {
			if r > unicode.MaxASCII || unicode.IsControl(r) || r == ' ' {
				return Binding{}, ErrInvalidCredential
			}
		}
	}
	timeout, err := iprotation.NormalizeTimeout(cfg.TimeoutSeconds)
	if err != nil {
		return Binding{}, err
	}
	codes, err := iprotation.NormalizeSuccessStatusCodes(cfg.SuccessStatusCodes)
	if err != nil {
		return Binding{}, err
	}
	if err := iprotation.ValidateResponseIPField(cfg.ResponseIPField); err != nil {
		return Binding{}, err
	}
	set := make(map[uint32]struct{}, len(codes))
	for _, c := range codes {
		set[c] = struct{}{}
	}
	return Binding{
		serverID:        cfg.ServerID,
		endpoint:        cfg.EndpointURL,
		host:            host,
		credential:      cfg.Credential,
		timeoutSeconds:  timeout,
		successCodes:    set,
		responseIPField: cfg.ResponseIPField,
		revision:        cfg.Revision,
	}, nil
}

// ServerID returns the Server this binding belongs to.
func (b Binding) ServerID() string { return b.serverID }

// EndpointHost returns the display-safe host[:port] of the endpoint.
func (b Binding) EndpointHost() string { return b.host }

// Revision returns the config revision the binding was built from.
func (b Binding) Revision() uint64 { return b.revision }

func (b Binding) String() string {
	return fmt.Sprintf("httppost.Binding{server_id=%s endpoint_host=%s}", b.serverID, b.host)
}

// Format makes every fmt verb (including %+v and %#v) print only String(), so
// the unexported secret fields are never reflected into output.
func (b Binding) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, b.String()) }

// LogValue implements slog.LogValuer.
func (b Binding) LogValue() slog.Value {
	return slog.GroupValue(slog.String("server_id", b.serverID), slog.String("endpoint_host", b.host))
}

// secrets returns every value that must be scrubbed from derived text.
func (b Binding) secrets() []string {
	out := []string{b.endpoint.Reveal(), b.credential.Reveal()}
	if u, err := url.Parse(b.endpoint.Reveal()); err == nil {
		if p := strings.Trim(u.Path, "/"); p != "" {
			out = append(out, p)
		}
		if u.RawQuery != "" {
			out = append(out, u.RawQuery)
		}
	}
	return out
}
