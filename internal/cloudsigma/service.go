package cloudsigma

import (
	"context"
	"errors"
	"strings"
)

// ReadOnlyService is the sanitized read surface Stage 3's Admin API and MCP tools
// expose. It wraps one preflight evaluator, so every method is bound to the same
// instance and inherits the read-only guards: it can only reach allow-listed GET
// paths on the whitelisted region, it resolves the credential from the protected
// reference, and it returns projections that contain no sensitive upstream field.
//
// The service is the seam between the read-only core and the transport layers.
// Keeping it here means Stage 3 adds a handler and not a second implementation of
// the safety rules.
type ReadOnlyService struct {
	evaluator *PreflightEvaluator
}

// NewReadOnlyService builds the service over an evaluator.
func NewReadOnlyService(evaluator *PreflightEvaluator) (*ReadOnlyService, error) {
	if evaluator == nil || evaluator.client == nil {
		return nil, newError(KindInvalidConfig, "read_only_service", 0, "a preflight evaluator is required")
	}
	return &ReadOnlyService{evaluator: evaluator}, nil
}

// NewReadOnlyServiceFromClient builds the service directly over a client.
func NewReadOnlyServiceFromClient(client *Client) (*ReadOnlyService, error) {
	evaluator, err := NewPreflightEvaluator(client)
	if err != nil {
		return nil, err
	}
	return NewReadOnlyService(evaluator)
}

// Binding returns the redacted binding summary. It is what an Admin API exposes as
// "which instance is configured", and it deliberately omits the credential
// reference.
func (s *ReadOnlyService) Binding() BindingSummary { return s.evaluator.client.Binding() }

// ServerSummary is the sanitized server detail the Admin API and MCP tool return.
// It is a purpose-built view rather than the raw projection so the transport layer
// cannot accidentally serialize an internal field.
type ServerSummary struct {
	ServerID     string `json:"server_id"`
	Region       string `json:"region"`
	InstanceUUID string `json:"instance_uuid"`
	// Name is the instance name from CloudSigma.
	Name string `json:"name,omitempty"`
	// Status is the CloudSigma server status, for example "running".
	Status string `json:"status,omitempty"`
	// AssignmentMode is the cloud-side public IPv4 mode.
	AssignmentMode string `json:"assignment_mode"`
	// PublicIPv4 is the single running public address, when unambiguous.
	PublicIPv4 string `json:"public_ipv4,omitempty"`
	// PublicAddresses lists every running public address.
	PublicAddresses []AddressReport `json:"public_addresses,omitempty"`
	// AttachedDriveUUIDs lists the attached drive identifiers.
	AttachedDriveUUIDs []string `json:"attached_drive_uuids,omitempty"`
	// EphemeralDriveDetected reports whether any attached drive is known to be
	// ephemeral. It is a summary; the preflight report carries the detail.
	EphemeralDriveDetected bool `json:"ephemeral_drive_detected"`
}

// GetServer returns the sanitized server detail for the bound instance. The
// assignment mode is derived from the same cloud fields the preflight uses, so the
// detail and the preflight can never disagree about the mode.
func (s *ReadOnlyService) GetServer(ctx context.Context) (ServerSummary, error) {
	server, err := s.evaluator.client.GetServer(ctx)
	if err != nil {
		return ServerSummary{}, err
	}
	summary := ServerSummary{
		ServerID:           s.evaluator.client.binding.ServerID,
		Region:             string(s.evaluator.client.binding.Region),
		InstanceUUID:       server.UUID,
		Name:               server.Name,
		Status:             server.Status,
		AssignmentMode:     string(modeFromServer(server)),
		AttachedDriveUUIDs: server.DriveUUIDs(),
	}
	for _, address := range server.PublicAddresses() {
		summary.PublicAddresses = append(summary.PublicAddresses, AddressReport{
			IPv4: address.IPv4,
			MAC:  address.MAC,
		})
	}
	if len(summary.PublicAddresses) == 1 {
		summary.PublicIPv4 = summary.PublicAddresses[0].IPv4
	}
	// The ephemeral flag needs the drive definitions, which this method does not
	// read: a summary that guessed would be worse than one that says "not
	// determined here". The preflight report carries the authoritative answer, so
	// EphemeralDriveDetected stays false here and must not be read as "none".
	return summary, nil
}

// IPInfo is the sanitized IP view the Admin API and MCP tool return.
type IPInfo struct {
	ServerID     string `json:"server_id"`
	InstanceUUID string `json:"instance_uuid"`
	// PublicIPv4 is the running address, when unambiguous.
	PublicIPv4 string `json:"public_ipv4,omitempty"`
	// AssignmentMode is the cloud-side mode for the bound NIC.
	AssignmentMode string `json:"assignment_mode"`
	// SubscriptionStatus is "absent", "active", "inactive", or "unknown".
	SubscriptionStatus string `json:"subscription_status"`
	// Addresses are the account's addresses that the bound instance holds, with
	// their subscription facts.
	Addresses []AddressReport `json:"addresses,omitempty"`
}

// GetIPInfo returns the sanitized IP and subscription view for the bound instance.
// It reads the server detail and the IP listing through the same guards as the
// preflight.
func (s *ReadOnlyService) GetIPInfo(ctx context.Context) (IPInfo, error) {
	server, err := s.evaluator.client.GetServer(ctx)
	if err != nil {
		return IPInfo{}, err
	}
	ips, truncated, err := s.evaluator.client.ListIPsDetailPage(ctx)
	if err != nil {
		return IPInfo{}, err
	}

	info := IPInfo{
		ServerID:           s.evaluator.client.binding.ServerID,
		InstanceUUID:       server.UUID,
		AssignmentMode:     string(modeFromServer(server)),
		SubscriptionStatus: "unknown",
	}

	boundUUID := normalizeUUID(server.UUID)
	byIPv4 := make(map[string]IP, len(ips))
	for _, ip := range ips {
		byIPv4[ip.UUID] = ip
	}

	// The aggregate is only stated when every input is known. Each of these flags
	// tracks a way the evidence can be incomplete, and any one of them forces the
	// status to unknown rather than asserting a fact the reads did not establish.
	var (
		// declared counts subscriptions the listing attributes to the instance.
		declared int
		// active counts subscriptions confirmed to be active.
		active int
		// unconfirmed counts subscriptions that could not be read.
		unconfirmed int
		// inactive counts subscriptions read successfully with a non-active status.
		inactive int
		// missingFromListing reports an address the instance runs that the listing
		// did not return, so its subscription state is unknown.
		missingFromListing bool
	)

	// A truncated listing cannot establish that an address is absent from the
	// account, so it is treated exactly like a missing entry.
	if truncated {
		missingFromListing = true
	}

	running := server.PublicAddresses()
	for _, address := range running {
		report := AddressReport{IPv4: address.IPv4, MAC: address.MAC}
		listed, inListing := byIPv4[address.IPv4]
		if !inListing {
			// The listing is the authority for ownership. A missing entry cannot be
			// read as "no subscription", so the aggregate stays unknown.
			missingFromListing = true
		} else {
			report.AttachedToBoundInstance = listed.Server != nil &&
				normalizeUUID(linkUUID(listed.Server)) == boundUUID
			if listed.Subscription != nil && strings.TrimSpace(listed.Subscription.ID.String()) != "" {
				report.HasSubscription = true
				report.SubscriptionID = strings.TrimSpace(listed.Subscription.ID.String())
			}
		}

		// The address is always kept, whatever the subscription read does. Dropping
		// it would hide the instance's own public address from the caller and, in
		// the single-address case, blank out PublicIPv4 entirely.
		if report.HasSubscription {
			declared++
			owned := ownedFrom(boundUUID, server, []AddressReport{report})
			subscription, err := s.evaluator.client.GetSubscription(ctx, owned, report.SubscriptionID)
			switch {
			case err != nil && (errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrInvalidConfig)):
				// A credential or configuration failure is not a per-subscription
				// fact; the whole read failed.
				return IPInfo{}, err
			case err != nil:
				// Not confirmable. The subscription exists per the listing but its
				// state is unknown, which is different from inactive.
				unconfirmed++
			case strings.EqualFold(subscription.Status, "active"):
				active++
			default:
				inactive++
			}
		}
		info.Addresses = append(info.Addresses, report)
	}

	if len(info.Addresses) == 1 {
		info.PublicIPv4 = info.Addresses[0].IPv4
	}

	switch {
	case len(running) == 0 || missingFromListing || unconfirmed > 0:
		// No running address, an address the listing did not return, or an
		// unreadable subscription: the state cannot be asserted.
		info.SubscriptionStatus = "unknown"
	case declared == 0:
		// Every running address was verified against the listing and none carries a
		// subscription, which is a positively established absence.
		info.SubscriptionStatus = "absent"
	case active == declared:
		info.SubscriptionStatus = "active"
	case inactive == declared:
		// Only now, with every declared subscription read and none active, is
		// "inactive" a supported statement.
		info.SubscriptionStatus = "inactive"
	default:
		info.SubscriptionStatus = "unknown"
	}
	return info, nil
}

// Preflight runs the PH1 preflight and returns the sanitized report. It is the
// method the Admin API and the MCP precheck tool call; it performs no writes.
func (s *ReadOnlyService) Preflight(ctx context.Context) Report {
	return s.evaluator.Evaluate(ctx)
}

// modeFromServer derives the assignment mode from the cloud fields. It is shared
// with the evaluator so the two cannot disagree, and it never infers a mode from
// guest-side evidence.
//
// It returns ModeUnbound only when the instance has no non-private NIC at all,
// ModeUnknown when a non-private NIC exists but its conf is absent, disagrees with
// another NIC, or carries an unrecognized value. An absent conf is never an
// implicit dhcp.
func modeFromServer(server Server) AssignmentMode {
	if len(server.NonPrivateNICs()) == 0 {
		return ModeUnbound
	}
	publicNICs := server.PublicNICs()
	if len(publicNICs) == 0 {
		return ModeUnknown
	}
	var seen AssignmentMode
	for _, nic := range publicNICs {
		if nic.IPv4Conf == nil {
			return ModeUnknown
		}
		mode := AssignmentMode(strings.ToLower(strings.TrimSpace(nic.IPv4Conf.Conf)))
		if seen == "" {
			seen = mode
			continue
		}
		if seen != mode {
			return ModeUnknown
		}
	}
	switch seen {
	case ModeDHCP, ModeStatic, ModeManual:
		return seen
	default:
		return ModeUnknown
	}
}
