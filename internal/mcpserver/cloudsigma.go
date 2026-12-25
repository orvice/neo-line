package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/cloudsigma"
	"github.com/orvice/neo-line/internal/store"
)

// This file registers the three read-only CloudSigma tools. They are the MCP
// counterpart of the admin HTTP surface and share one rule with it: a caller names
// a server id and nothing else, and only a pre-validated binding answers.
//
// The authentication story is deliberately stricter than the rest of the MCP
// surface. The MCP endpoint can be opened to anonymous callers with
// MCP_ALLOW_ANONYMOUS=true for local development, and that mode is acceptable for
// read-only monitoring data. It is not acceptable here: the CloudSigma tools reach
// an external supplier with a protected credential, so each handler refuses a
// context that carries no authenticated token source. The check is in the handler,
// not only in the HTTP middleware, so a future middleware change cannot open it.

// errCloudSigmaUnavailable is returned when the tools are registered without a
// usable registry. It is a configuration error, not a caller error.
var errCloudSigmaUnavailable = errors.New("CloudSigma read-only access is not configured")

// errCloudSigmaAnonymous is returned when a CloudSigma tool is called from a
// context that was not authenticated by a token. It is intentionally distinct from
// a generic failure so an operator can tell an anonymous attempt from a supplier
// problem.
var errCloudSigmaAnonymous = errors.New("CloudSigma tools require an authenticated MCP token")

// cloudSigmaTools holds the dependencies the CloudSigma tool handlers need.
type cloudSigmaTools struct {
	registry *cloudsigma.Registry
}

// registerCloudSigmaTools adds the three read-only tools when a registry with at
// least one enabled binding is supplied.
//
// When the registry is nil or disabled the tools are not registered at all. That is
// deliberate: an unconfigured deployment should not advertise a capability it
// cannot serve, and a caller then gets the SDK's "unknown tool" rather than a
// confusing runtime error. The alternative, registering and failing per call, would
// expose the tool names on every deployment.
func registerCloudSigmaTools(srv *mcp.Server, st store.Store, registry *cloudsigma.Registry) {
	if registry == nil || !registry.Enabled() {
		return
	}
	t := &cloudSigmaTools{registry: registry}

	addAuditedTool(srv, &mcp.Tool{
		Name: "get_cloudsigma_server",
		Description: "Get the sanitized CloudSigma server detail for a bound instance: name, status, " +
			"cloud-side public IPv4 assignment mode, running public addresses and attached drive ids. " +
			"Only server_id is accepted; the instance, region and credential come from the local binding. " +
			"Requires an authenticated MCP token.",
	}, st, t.getServer)

	addAuditedTool(srv, &mcp.Tool{
		Name: "get_cloudsigma_ip_info",
		Description: "Get the sanitized CloudSigma public IPv4 and subscription view for a bound instance, " +
			"including whether the running address carries a paid subscription. " +
			"Only server_id is accepted. Requires an authenticated MCP token.",
	}, st, t.getIPInfo)

	addAuditedTool(srv, &mcp.Tool{
		Name: "precheck_cloudsigma_ip_rotation",
		Description: "Run the read-only PH1 IP-rotation preflight for a bound instance and return a sanitized report. " +
			"A change_allowed result is a candidate only: it is not an execution authorization and does not guarantee a new IP. " +
			"Static, manual, unbound, identity-mismatched, ephemeral-backed, unauthorized and incomplete cases are always blocked. " +
			"Only server_id is accepted. Requires an authenticated MCP token.",
	}, st, t.precheck)
}

// cloudSigmaServerInput is the tool input. It has exactly one field on purpose:
// there is no place for an instance uuid, a region, a credential reference, or a
// URL, so a caller cannot attempt to widen the read through the tool schema.
type cloudSigmaServerInput struct {
	ServerID string `json:"server_id" jsonschema:"the NeoLine server id whose CloudSigma binding should be read"`
}

// cloudSigmaServerOutput wraps the sanitized server summary.
type cloudSigmaServerOutput struct {
	Server any `json:"server"`
}

// cloudSigmaIPInfoOutput wraps the sanitized IP view.
type cloudSigmaIPInfoOutput struct {
	IPInfo any `json:"ip_info"`
}

// cloudSigmaPrecheckOutput wraps the sanitized preflight report.
type cloudSigmaPrecheckOutput struct {
	Precheck any `json:"precheck"`
}

// getServer returns the sanitized server detail.
func (t *cloudSigmaTools) getServer(ctx context.Context, _ *mcp.CallToolRequest, in cloudSigmaServerInput) (*mcp.CallToolResult, cloudSigmaServerOutput, error) {
	service, err := t.resolve(ctx, in.ServerID)
	if err != nil {
		return nil, cloudSigmaServerOutput{}, err
	}
	summary, err := service.GetServer(ctx)
	if err != nil {
		return nil, cloudSigmaServerOutput{}, sanitizeCloudSigmaError(err)
	}
	return nil, cloudSigmaServerOutput{Server: summary}, nil
}

// getIPInfo returns the sanitized IP and subscription view.
func (t *cloudSigmaTools) getIPInfo(ctx context.Context, _ *mcp.CallToolRequest, in cloudSigmaServerInput) (*mcp.CallToolResult, cloudSigmaIPInfoOutput, error) {
	service, err := t.resolve(ctx, in.ServerID)
	if err != nil {
		return nil, cloudSigmaIPInfoOutput{}, err
	}
	info, err := service.GetIPInfo(ctx)
	if err != nil {
		return nil, cloudSigmaIPInfoOutput{}, sanitizeCloudSigmaError(err)
	}
	return nil, cloudSigmaIPInfoOutput{IPInfo: info}, nil
}

// precheck returns the sanitized PH1 report. A negative verdict is a successful
// call: the report carries the reasons and the disclaimer, which is the answer the
// caller asked for.
func (t *cloudSigmaTools) precheck(ctx context.Context, _ *mcp.CallToolRequest, in cloudSigmaServerInput) (*mcp.CallToolResult, cloudSigmaPrecheckOutput, error) {
	service, err := t.resolve(ctx, in.ServerID)
	if err != nil {
		return nil, cloudSigmaPrecheckOutput{}, err
	}
	return nil, cloudSigmaPrecheckOutput{Precheck: service.Preflight(ctx)}, nil
}

// resolve enforces the two gates every CloudSigma tool shares, in order: the
// context must carry an authenticated token source, and the server id must resolve
// to an enabled binding.
//
// The authentication check comes first so an anonymous caller learns nothing about
// which server ids are bound. The order also means an anonymous probe cannot
// trigger an upstream request even for a valid id.
func (t *cloudSigmaTools) resolve(ctx context.Context, serverID string) (*cloudsigma.ReadOnlyService, error) {
	if !authenticatedContext(ctx) {
		return nil, errCloudSigmaAnonymous
	}
	if t == nil || t.registry == nil || !t.registry.Enabled() {
		return nil, errCloudSigmaUnavailable
	}
	service, err := t.registry.Service(strings.TrimSpace(serverID))
	if err != nil {
		if errors.Is(err, cloudsigma.ErrBindingsDisabled) {
			return nil, errCloudSigmaUnavailable
		}
		// An unbound or disabled id is reported without echoing whether the
		// binding exists but is disabled: both look the same to a caller.
		return nil, fmt.Errorf("no enabled CloudSigma binding for this server")
	}
	return service, nil
}

// authenticatedContext reports whether the MCP middleware authenticated the
// request with a token.
//
// The token source is set by authRequired to "env" for the static token and
// "stored" for a database token. The anonymous opt-in sets it to "none", which is
// exactly the value this function must reject. An empty source means the tool was
// invoked without passing through the middleware at all — a direct in-process call
// — and is also refused, so there is no path that reaches CloudSigma without a
// verified token.
func authenticatedContext(ctx context.Context) bool {
	source, _ := ctx.Value(mcpContextTokenSourceKey).(string)
	switch source {
	case "env", "stored":
		return true
	default:
		return false
	}
}

// sanitizeCloudSigmaError reduces a classified CloudSigma failure to a fixed
// message. The tool result crosses the MCP boundary, so it must not carry an
// upstream body, a request URL, or any credential; the classification is enough for
// a caller to decide what to do.
func sanitizeCloudSigmaError(err error) error {
	switch {
	case errors.Is(err, cloudsigma.ErrUnauthorized):
		return errors.New("CloudSigma rejected the configured credential")
	case errors.Is(err, cloudsigma.ErrNotFound):
		return errors.New("CloudSigma does not expose this object")
	case errors.Is(err, cloudsigma.ErrUnsupportedEndpoint):
		return errors.New("CloudSigma does not serve this endpoint for the region")
	case errors.Is(err, cloudsigma.ErrUnconfirmed):
		return errors.New("CloudSigma could not confirm the requested fact")
	case errors.Is(err, cloudsigma.ErrResourceNotOwned):
		return errors.New("the resource does not belong to the bound instance")
	case errors.Is(err, cloudsigma.ErrMalformedResponse):
		return errors.New("CloudSigma returned a response that could not be read")
	case errors.Is(err, cloudsigma.ErrResponseTooLarge):
		return errors.New("CloudSigma returned an oversized response")
	case errors.Is(err, cloudsigma.ErrTimeout):
		return errors.New("the CloudSigma request timed out")
	case errors.Is(err, cloudsigma.ErrUpstreamError):
		return errors.New("CloudSigma returned an error")
	case errors.Is(err, cloudsigma.ErrNetwork):
		return errors.New("the CloudSigma request could not be completed")
	case errors.Is(err, cloudsigma.ErrPolicyViolation):
		return errors.New("the read-only guard refused the request")
	case errors.Is(err, cloudsigma.ErrInvalidConfig):
		return errors.New("the CloudSigma binding is misconfigured")
	default:
		return errors.New("the CloudSigma request failed")
	}
}
