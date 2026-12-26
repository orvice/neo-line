package mcpserver

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/k8s"
)

// The Kubernetes MCP surface. Every tool here resolves its caller through the
// same k8s.Principal the console builds and goes through k8s.Service, so the two
// entrypoints share authorization, target validation and audit rather than
// growing parallel rules that could drift.
//
// The tools are registered whenever the domain service is wired, including on a
// deployment that has not added a cluster yet. Clusters are created from the Web
// console at runtime, so "no cluster at startup" is the normal first-run state
// rather than a reason to hide the capability: hiding the tools would make a
// cluster an administrator just added invisible to every MCP client until the
// service restarted. With no cluster, k8s_list_clusters answers an empty list and
// every resource tool answers a controlled denial — a state the caller can act on
// — while an unwired service (nil) still registers nothing at all.

// listClustersToolName is the tool name, kept as a constant so the audit
// resource-type mapping and the registration cannot drift apart.
const listClustersToolName = "k8s_list_clusters"

// registerKubernetesTools adds the Kubernetes tools. It is a no-op only when the
// domain service is nil, i.e. when the feature was never wired.
func (t *tools) registerKubernetesTools(srv *mcp.Server) {
	if t.kubernetes == nil {
		return
	}
	t.registerKubernetesReadTools(srv)
	t.registerKubernetesWriteTools(srv)
	addServiceAuditedTool(srv, &mcp.Tool{
		Name: listClustersToolName,
		Description: "List the Kubernetes clusters this MCP token may access, with a display name and API server host. " +
			"Only clusters explicitly allowed for the token are returned; a token without Kubernetes access returns an authorization error. " +
			"Credentials and kubeconfig paths are never included.",
	}, t.listK8sClusters)
}

// addServiceAuditedTool registers a tool whose audit row is written by the domain
// service it calls, not by the generic MCP wrapper.
//
// This exists so one request produces exactly one audit row. The generic
// addAuditedTool wrapper records the tool name and token source, but it cannot
// know the cluster, namespace or resource the call targeted; the Kubernetes
// domain service records all of those. Registering through both would write two
// rows for one call — one rich, one poor — and the audit page would show a
// contradiction rather than a record.
func addServiceAuditedTool[In, Out any](srv *mcp.Server, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, Out]) {
	mcp.AddTool(srv, tool, handler)
}

// listK8sClustersOutput is the structured tool result. It carries the same
// redacted summary the console RPC returns.
type listK8sClustersOutput struct {
	Clusters []k8sClusterOutput `json:"clusters"`
}

type k8sClusterOutput struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ServerHost string `json:"server_host"`
}

func (t *tools) listK8sClusters(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, listK8sClustersOutput, error) {
	principal := mcpK8sPrincipal(ctx)
	infos, err := t.kubernetes.ListClusters(ctx, principal)
	if err != nil {
		return nil, listK8sClustersOutput{}, mapK8sError(err)
	}
	out := listK8sClustersOutput{Clusters: make([]k8sClusterOutput, 0, len(infos))}
	for _, info := range infos {
		out.Clusters = append(out.Clusters, k8sClusterOutput{
			ID:         info.ID,
			Name:       info.Name,
			ServerHost: info.ServerHost,
		})
	}
	return nil, out, nil
}

// mcpK8sPrincipal builds the Principal for the calling MCP token from the
// authorization the auth middleware resolved at authentication time.
//
// Both fields are read from the context, never from the tool arguments: a caller
// cannot present a read token and ask for write, nor name a cluster outside its
// allowlist. A context with no permission value yields none.
func mcpK8sPrincipal(ctx context.Context) k8s.Principal {
	permission := k8s.McpTokenPermission(contextString(ctx, mcpContextK8sPermKey))
	identity := k8s.McpTokenIdentity{
		Name:   contextString(ctx, mcpContextTokenNameKey),
		Prefix: contextString(ctx, mcpContextTokenPrefixKey),
	}
	return k8s.McpPrincipal(identity, permission, contextStrings(ctx, mcpContextK8sClustersKey))
}

// contextStrings reads a []string value from the context.
func contextStrings(ctx context.Context, key mcpContextKey) []string {
	value, _ := ctx.Value(key).([]string)
	return value
}

// mapK8sError converts a Kubernetes error into the text an MCP caller sees.
//
// Only controlled sentinels are rendered. The default branch is a fixed sentence,
// not the original error: an unrecognised error could carry a request URL, a
// kubeconfig path or a response body, and this text goes straight to the caller.
// That is the same rule the Connect entrypoint follows, so the two surfaces cannot
// disagree about how much they reveal.
//
// Unknown clusters and disabled clusters answer with the same permission sentence
// as Connect, so neither surface becomes an existence oracle.
func mapK8sError(err error) error {
	switch {
	case errors.Is(err, k8s.ErrPermissionDenied),
		errors.Is(err, k8s.ErrClusterUnknown),
		errors.Is(err, k8s.ErrClusterDisabled):
		return errors.New("permission denied: this token may not access Kubernetes clusters")
	case errors.Is(err, k8s.ErrRegistryNotConfigured):
		return errors.New("kubernetes is not configured")
	case errors.Is(err, k8s.ErrClusterIDRequired):
		return errors.New("cluster_id is required")
	case errors.Is(err, k8s.ErrNamespaceRequired):
		return errors.New("namespace is required")
	case errors.Is(err, k8s.ErrClusterAPIUnauthorized):
		return errors.New("kubernetes cluster rejected the configured credential")
	case errors.Is(err, k8s.ErrClusterAPIForbidden):
		return errors.New("kubernetes cluster denied this operation for the configured credential")
	case errors.Is(err, k8s.ErrClusterAPIUnavailable):
		return errors.New("kubernetes cluster is unavailable")
	case errors.Is(err, k8s.ErrClusterAPIRejected):
		return errors.New("kubernetes cluster rejected the request")
	case errors.Is(err, k8s.ErrNamespaceNotApplicable):
		return err
	case errors.Is(err, k8s.ErrKindUnsupported):
		return err
	case errors.Is(err, k8s.ErrContainerNotFound):
		return err
	case errors.Is(err, k8s.ErrResourceNotFound):
		return err
	case errors.Is(err, k8s.ErrPodLogsUnavailable):
		// The message explains precisely why (no previous run, container not
		// started) and carries no credential, so it is returned as-is.
		return err
	case errors.Is(err, k8s.ErrResourceVersionConflict):
		// The message names the object's current version so a caller can re-read
		// and retry deliberately. Nothing is retried automatically.
		return err
	case errors.Is(err, k8s.ErrWriteKindUnsupported),
		errors.Is(err, k8s.ErrResourceVersionRequired),
		errors.Is(err, k8s.ErrContainerNotInWorkload),
		errors.Is(err, k8s.ErrReplicasInvalid),
		errors.Is(err, k8s.ErrScaleDaemonSet),
		errors.Is(err, k8s.ErrIngressRouteInvalid),
		errors.Is(err, k8s.ErrWriteFieldUnchanged):
		return err
	default:
		// A fixed sentence. The original error is deliberately not included.
		return errors.New("kubernetes request failed")
	}
}
