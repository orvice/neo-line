package cloudsigma

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Defaults bound a single read. They are conservative because a preflight read
// is a foreground operation with a human waiting.
const (
	// DefaultTimeout bounds one request, including the body read.
	DefaultTimeout = 15 * time.Second
	// DefaultMaxResponseBytes caps a response body. A CloudSigma server detail
	// with a large drive list is well under this.
	DefaultMaxResponseBytes = 1 << 20
)

// Config configures a Client. Zero values take the defaults.
type Config struct {
	// Resolver resolves credential_ref into a protected credential. Required.
	Resolver CredentialResolver
	// Timeout bounds one request. Zero uses DefaultTimeout.
	Timeout time.Duration
	// MaxResponseBytes caps a response body. Zero uses DefaultMaxResponseBytes.
	MaxResponseBytes int64
	// BaseTransport is the transport used for the actual request. When nil a
	// hardened transport is built. Tests may pass an httptest server's transport
	// to reach a loopback mock; the read-only guard still applies.
	BaseTransport http.RoundTripper
	// BaseURL overrides the region API root. It exists only so tests can drive
	// the real client against an httptest mock, and it is honored only together
	// with AllowLoopbackHTTP and only for a loopback host. A production caller
	// leaves it empty and the root comes from the region whitelist.
	BaseURL string
	// AllowLoopbackHTTP opts into the BaseURL override for a loopback mock. It
	// cannot reach a non-loopback host: that combination is rejected, so the
	// https-only production rule cannot be relaxed by accident.
	AllowLoopbackHTTP bool
}

// Client is a strictly read-only CloudSigma Clark client bound to one instance.
// It is safe for concurrent use; it holds no mutable request state.
type Client struct {
	resolver         CredentialResolver
	binding          InstanceBinding
	root             endpoint
	http             *http.Client
	maxResponseBytes int64
}

// NewClient validates the binding and builds a client. A binding that fails
// validation, a non-whitelisted region, or a missing resolver is rejected here,
// so a Client that exists is always safe to call.
func NewClient(cfg Config, binding InstanceBinding) (*Client, error) {
	const op = "new_client"
	if cfg.Resolver == nil {
		return nil, newError(KindInvalidConfig, op, 0, "credential resolver is required")
	}
	if !binding.Enabled {
		return nil, newError(KindInvalidConfig, op, 0,
			fmt.Sprintf("binding for server %q is disabled", binding.ServerID))
	}
	if err := binding.Validate(); err != nil {
		return nil, err
	}
	root, err := resolveEndpoint(cfg, binding.Region)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxBytes := cfg.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	base := cfg.BaseTransport
	if base == nil {
		base = hardenedTransport()
	}
	guard := &guardTransport{root: root, base: base}
	httpClient := &http.Client{
		Transport:     guard,
		Timeout:       timeout,
		CheckRedirect: noRedirect,
	}
	return &Client{
		resolver:         cfg.Resolver,
		binding:          binding,
		root:             root,
		http:             httpClient,
		maxResponseBytes: maxBytes,
	}, nil
}

// hardenedTransport builds the production transport: TLS verification on,
// proxies off (a proxy could observe the Authorization header), no keep-alives
// to a supplier that should not be held open, and bounded connection setup.
func hardenedTransport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableKeepAlives:     true,
		MaxIdleConns:          0,
	}
}

// Binding returns the redacted binding summary.
func (c *Client) Binding() BindingSummary { return c.binding.Summary() }

// InstanceUUID returns the bound CloudSigma instance UUID.
func (c *Client) InstanceUUID() string { return c.binding.InstanceUUID }

// Region returns the bound region.
func (c *Client) Region() Region { return c.binding.Region }

// GetServer reads GET /servers/{uuid}/ for the bound instance and returns the
// sanitized projection. The decoded uuid must match the binding, so a response
// for another server is rejected rather than silently trusted.
func (c *Client) GetServer(ctx context.Context) (Server, error) {
	server, err := c.FetchServer(ctx)
	if err != nil {
		return Server{}, err
	}
	if err := requireUUID("get_server", c.binding.InstanceUUID, server.UUID); err != nil {
		return Server{}, err
	}
	return server, nil
}

// FetchServer reads GET /servers/{uuid}/ for the bound instance and returns the
// sanitized projection without asserting the response uuid.
//
// The request still targets only the bound instance's path. The difference from
// GetServer is what happens when the body claims a different uuid: FetchServer
// returns the object so the preflight evaluator can diagnose a precise identity
// mismatch instead of reporting an opaque decode failure. GetServer keeps the
// strict behaviour for every other caller, and the evaluator performs its own
// comparison, so neither path trusts an unverified uuid.
func (c *Client) FetchServer(ctx context.Context) (Server, error) {
	const op = "get_server"
	raw, err := c.get(ctx, op, "servers/"+c.binding.InstanceUUID+"/", nil)
	if err != nil {
		return Server{}, err
	}
	return decodeObject[Server](op, raw)
}

// ListIPsDetail reads GET /ips/detail/ and returns the sanitized IP objects. The
// listing covers every address the account owns or currently leases, so callers
// must select the addresses they care about rather than treating the whole list
// as belonging to one instance.
func (c *Client) ListIPsDetail(ctx context.Context) ([]IP, error) {
	ips, _, err := c.ListIPsDetailPage(ctx)
	return ips, err
}

// ListIPsDetailPage reads GET /ips/detail/ and additionally reports whether the
// response was truncated.
//
// The request asks for limit=0, which CloudSigma documents as "no limit", so a
// truncated response should not happen. It is checked anyway because the caller's
// conclusion depends on the listing being complete: if an address is missing only
// because it sat on a later page, treating the miss as "the account does not hold
// this address" would be wrong. A truncated response tells the caller to mark the
// fact unknown instead, and it is never widened into a second request.
func (c *Client) ListIPsDetailPage(ctx context.Context) ([]IP, bool, error) {
	const op = "list_ips_detail"
	raw, err := c.get(ctx, op, "ips/detail/", url.Values{"limit": {"0"}})
	if err != nil {
		return nil, false, err
	}
	env, err := decodeEnvelope[IP](op, raw)
	if err != nil {
		return nil, false, err
	}
	truncated := env.Meta.TotalCount > len(env.Objects)
	return env.Objects, truncated, nil
}

// GetIP reads GET /ips/{ip}/ for one address. The address is validated as an
// IPv4 literal before it becomes a path segment.
func (c *Client) GetIP(ctx context.Context, ipv4 string) (IP, error) {
	const op = "get_ip"
	parsed := net.ParseIP(strings.TrimSpace(ipv4))
	if parsed == nil || parsed.To4() == nil {
		return IP{}, newError(KindInvalidConfig, op, 0, "address must be a valid IPv4 literal")
	}
	normalized := parsed.To4().String()
	raw, err := c.get(ctx, op, "ips/"+normalized+"/", nil)
	if err != nil {
		return IP{}, err
	}
	ip, err := decodeObject[IP](op, raw)
	if err != nil {
		return IP{}, err
	}
	if ip.UUID != normalized {
		return IP{}, newError(KindMalformedResponse, op, 0,
			fmt.Sprintf("response uuid %q does not match the requested %q", ip.UUID, normalized))
	}
	return ip, nil
}

// OwnedResources is the proof that a conditional endpoint may be read. It is
// derived only from the bound instance's own server detail and IP listing: a
// drive UUID must appear in that instance's drive attachments, and a
// subscription ID must appear on an IP object attached to that instance. It
// cannot be constructed from caller input, which is what stops the client from
// being used to probe arbitrary resources.
type OwnedResources struct {
	serverUUID     string
	driveUUIDs     map[string]struct{}
	subscriptionID map[string]struct{}
}

// LoadOwnedResources reads the bound instance's server detail and IP listing and
// derives the set of resources it provably owns. The two reads use only
// unconditional endpoints.
func (c *Client) LoadOwnedResources(ctx context.Context) (OwnedResources, error) {
	server, err := c.GetServer(ctx)
	if err != nil {
		return OwnedResources{}, err
	}
	ips, err := c.ListIPsDetail(ctx)
	if err != nil {
		return OwnedResources{}, err
	}
	owned := OwnedResources{
		serverUUID:     normalizeUUID(server.UUID),
		driveUUIDs:     make(map[string]struct{}, len(server.Drives)),
		subscriptionID: make(map[string]struct{}, 4),
	}
	for _, uuid := range server.DriveUUIDs() {
		owned.driveUUIDs[normalizeUUID(uuid)] = struct{}{}
	}
	for _, ip := range ips {
		if ip.Server == nil || normalizeUUID(linkUUID(ip.Server)) != owned.serverUUID {
			continue
		}
		if ip.Subscription == nil || ip.Subscription.ID == "" {
			continue
		}
		owned.subscriptionID[strings.TrimSpace(ip.Subscription.ID.String())] = struct{}{}
	}
	return owned, nil
}

// belongsTo reports whether the proof was derived for the given instance. A proof
// carries the instance it came from precisely so a client can reject one that was
// built elsewhere; without this check a caller could pair one instance's
// attachments with another instance's client.
func (o OwnedResources) belongsTo(instanceUUID string) bool {
	want := normalizeUUID(instanceUUID)
	if want == "" || o.serverUUID == "" {
		return false
	}
	return o.serverUUID == want
}

// OwnsDrive reports whether the bound instance references the drive.
func (o OwnedResources) OwnsDrive(uuid string) bool {
	_, ok := o.driveUUIDs[normalizeUUID(uuid)]
	return ok
}

// OwnsSubscription reports whether an address attached to the bound instance
// carries the subscription.
func (o OwnedResources) OwnsSubscription(id string) bool {
	_, ok := o.subscriptionID[strings.TrimSpace(id)]
	return ok
}

// DriveUUIDs returns the owned drive UUIDs in sorted order, for diagnostics.
func (o OwnedResources) DriveUUIDs() []string {
	out := make([]string, 0, len(o.driveUUIDs))
	for uuid := range o.driveUUIDs {
		out = append(out, uuid)
	}
	sortStrings(out)
	return out
}

// SubscriptionIDs returns the owned subscription IDs in sorted order.
func (o OwnedResources) SubscriptionIDs() []string {
	out := make([]string, 0, len(o.subscriptionID))
	for id := range o.subscriptionID {
		out = append(out, id)
	}
	sortStrings(out)
	return out
}

// GetDrive reads GET /drives/{uuid}/ on demand, but only for a drive the bound
// instance provably owns. An unowned UUID is refused locally, before a request.
//
// A region that does not serve the endpoint yields an error satisfying
// errors.Is(err, ErrUnsupportedEndpoint); a 404 for a drive the instance does
// reference yields ErrUnconfirmed. Neither case widens the read.
func (c *Client) GetDrive(ctx context.Context, owned OwnedResources, uuid string) (Drive, error) {
	const op = "get_drive"
	normalized := normalizeUUID(uuid)
	if !uuidPattern.MatchString(normalized) {
		return Drive{}, newError(KindInvalidConfig, op, 0, "drive uuid must be a canonical UUID")
	}
	if !owned.belongsTo(c.binding.InstanceUUID) {
		// The proof was derived for a different instance. Accepting it would let a
		// caller combine one instance's attachment list with another's client,
		// which is exactly the cross-instance read the ownership gate exists to
		// prevent. Refused before any request is built.
		return Drive{}, newError(KindResourceNotOwned, op, 0,
			"the ownership proof was derived for a different instance; refusing to widen the read")
	}
	if !owned.OwnsDrive(normalized) {
		return Drive{}, newError(KindResourceNotOwned, op, 0,
			"drive is not attached to the bound instance; refusing to widen the read")
	}
	raw, err := c.get(ctx, op, "drives/"+normalized+"/", nil)
	if err != nil {
		return Drive{}, confirmable(op, err)
	}
	drive, err := decodeObject[Drive](op, raw)
	if err != nil {
		return Drive{}, err
	}
	if err := requireUUID(op, normalized, drive.UUID); err != nil {
		return Drive{}, err
	}
	return drive, nil
}

// GetSubscription reads GET /subscriptions/{id}/ on demand, but only for a
// subscription the bound instance provably owns. An unowned ID is refused
// locally, before a request.
func (c *Client) GetSubscription(ctx context.Context, owned OwnedResources, id string) (Subscription, error) {
	const op = "get_subscription"
	normalized := strings.TrimSpace(id)
	if !subscriptionIDPattern.MatchString(normalized) {
		return Subscription{}, newError(KindInvalidConfig, op, 0, "subscription id must be a positive decimal integer")
	}
	if !owned.belongsTo(c.binding.InstanceUUID) {
		return Subscription{}, newError(KindResourceNotOwned, op, 0,
			"the ownership proof was derived for a different instance; refusing to widen the read")
	}
	if !owned.OwnsSubscription(normalized) {
		return Subscription{}, newError(KindResourceNotOwned, op, 0,
			"subscription is not referenced by the bound instance; refusing to widen the read")
	}
	raw, err := c.get(ctx, op, "subscriptions/"+normalized+"/", nil)
	if err != nil {
		return Subscription{}, confirmable(op, err)
	}
	subscription, err := decodeObject[Subscription](op, raw)
	if err != nil {
		return Subscription{}, err
	}
	if strings.TrimSpace(subscription.ID.String()) != normalized {
		return Subscription{}, newError(KindMalformedResponse, op, 0,
			"response subscription id does not match the requested id")
	}
	return subscription, nil
}

// get performs one allow-listed read and returns the raw body for decoding by
// the typed caller. It resolves the credential, builds the request, and maps the
// outcome onto the classified errors.
//
// The body is returned only to the caller, which decodes it into a narrow
// projection and discards it. It is never logged, never wrapped into an error,
// and never retained by the client.
func (c *Client) get(ctx context.Context, op, relative string, query url.Values) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, newError(KindTimeout, op, 0, "context ended before the request was sent")
	}
	target, err := c.root.resolve(relative)
	if err != nil {
		return nil, err
	}
	if len(query) > 0 {
		target.RawQuery = query.Encode()
	}
	// Layer one: validate the method, URL, and path before the request exists.
	if err := checkMethod(op, http.MethodGet); err != nil {
		return nil, err
	}
	if _, err := checkURL(op, c.root, target); err != nil {
		return nil, err
	}
	credential, err := c.resolver.ResolveCredential(ctx, c.binding.CredentialRef)
	if err != nil {
		return nil, err
	}
	email, secret := credential.basicAuthParts()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, newError(KindInvalidConfig, op, 0, "could not build the request")
	}
	req.SetBasicAuth(email, secret)
	req.Header.Set("Accept", "application/json")
	// No Authorization value is ever copied into an error, a log field, or a
	// returned structure.

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.classifyTransportError(op, err)
	}
	defer resp.Body.Close()

	if statusErr := c.statusError(op, resp.StatusCode); statusErr != nil {
		// Drain a bounded amount so the connection is not left mid-body, but
		// never keep or parse it: an error body can echo request content.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, statusErr
	}

	// Read one byte past the cap so an oversized body is detected rather than
	// silently truncated into a malformed decode.
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if err != nil {
		return nil, c.classifyTransportError(op, err)
	}
	if int64(len(body)) > c.maxResponseBytes {
		return nil, newError(KindResponseTooLarge, op, resp.StatusCode,
			fmt.Sprintf("response exceeds the %d byte cap", c.maxResponseBytes))
	}
	return body, nil
}

// confirmable upgrades a not-found outcome on a conditional endpoint into an
// unconfirmable one. The caller already proved the resource belongs to the bound
// instance, so a 404 cannot mean "absent from the account": it means the region
// does not expose the endpoint. Reporting that as ErrUnconfirmed keeps the caller
// from concluding the drive or subscription does not exist, which would be a
// stronger claim than the evidence supports. Every other error passes through.
func confirmable(op string, err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	status := statusOf(err)
	return newError(KindUnconfirmed, op, status,
		"the region did not return an object the instance provably references")
}

// statusError maps an upstream status onto the classified error. The mapping is
func (c *Client) statusError(op string, status int) error {
	switch {
	case status == http.StatusOK:
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return newError(KindUnauthorized, op, status, "CloudSigma rejected the credential")
	case status == http.StatusNotFound:
		// A 404 on a conditional endpoint for a resource the instance owns
		// means the region does not expose it; on a base endpoint it means the
		// object is genuinely absent. The caller distinguishes the two.
		return newError(KindNotFound, op, status, "CloudSigma does not expose this object")
	case status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented:
		return newError(KindUnsupportedEndpoint, op, status,
			"CloudSigma does not serve this endpoint for the region")
	case status == http.StatusTooManyRequests:
		return newError(KindUpstreamError, op, status, "CloudSigma rate limited the request")
	case status >= 500:
		return newError(KindUpstreamError, op, status, "CloudSigma returned a server error")
	default:
		return newError(KindUpstreamError, op, status, "CloudSigma returned an unexpected status")
	}
}

// classifyTransportError maps a transport failure onto a classified error. The
// underlying error is inspected only through errors.Is and net.Error, so no
// message from the transport — which can contain the request URL, and therefore
// the path — is copied into the returned error.
func (c *Client) classifyTransportError(op string, err error) error {
	if err == nil {
		return nil
	}
	var classified *Error
	if errors.As(err, &classified) {
		// The guard already produced a classified refusal; pass it through.
		return classified
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return newError(KindTimeout, op, 0, "the request deadline was exceeded")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return newError(KindTimeout, op, 0, "the request deadline was exceeded")
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Timeout() {
		return newError(KindTimeout, op, 0, "the request deadline was exceeded")
	}
	return newError(KindNetwork, op, 0, "the request could not be completed")
}

// sortStrings is a tiny insertion sort kept local so model.go and client.go do
// not both pull in sort for two-element slices. Ordering only affects
// diagnostics output.
func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
