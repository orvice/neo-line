package cloudsigma

import (
	"context"
	"errors"
	"strings"
)

// PreflightEvaluator runs the PH1 read-only preflight for one bound instance.
//
// It performs no writes, never infers the assignment mode from inside a guest,
// and fails closed: any fact it cannot positively establish becomes a blocking
// reason rather than a permissive default. The evaluator is safe for concurrent
// use because it holds only immutable configuration and a client that is itself
// safe for concurrent use.
type PreflightEvaluator struct {
	client *Client
}

// NewPreflightEvaluator builds an evaluator over a client. The client must be
// bound to the instance the caller wants evaluated; the evaluator never accepts
// an instance identifier from a request, so it cannot be pointed at an instance
// the binding does not cover.
func NewPreflightEvaluator(client *Client) (*PreflightEvaluator, error) {
	if client == nil {
		return nil, newError(KindInvalidConfig, "preflight", 0, "a read-only client is required")
	}
	return &PreflightEvaluator{client: client}, nil
}

// Client returns the underlying client, so Stage 3 can reuse one client for both
// the raw sanitized reads and the preflight.
func (e *PreflightEvaluator) Client() *Client { return e.client }

// evaluate accumulates blocking and informational reasons while walking the
// checks. Keeping the accumulation in one place is what makes the fail-closed
// property reviewable: every early return adds a blocking reason first.
type evaluate struct {
	report Report
	// incomplete records that a required fact is missing. It is separate from
	// blocking reasons because it also decides between VerdictIncomplete and
	// VerdictBlocked.
	incomplete bool
	// unauthorized records that the credential or region was refused.
	unauthorized bool
}

// block records a blocking reason and marks the conclusion false.
func (e *evaluate) block(code ReasonCode) {
	if !e.report.HasBlockingReason(code) {
		e.report.BlockingReasons = append(e.report.BlockingReasons, code)
	}
	if !e.report.HasReason(code) {
		e.report.Reasons = append(e.report.Reasons, code)
	}
}

// note records an informational reason.
func (e *evaluate) note(code ReasonCode) {
	if !e.report.HasReason(code) {
		e.report.Reasons = append(e.report.Reasons, code)
	}
}

// markIncomplete records a missing fact that blocks the conclusion.
func (e *evaluate) markIncomplete(code ReasonCode) {
	e.incomplete = true
	e.block(code)
}

// markUnauthorized records a refusal and marks the conclusion false.
func (e *evaluate) markUnauthorized(code ReasonCode) {
	e.unauthorized = true
	e.block(code)
}

// Evaluate runs the preflight and returns a sanitized report. It always returns a
// report: an operational failure is recorded in the report rather than returned
// as an error, because a caller needs the same structure to explain why no
// conclusion was reached. The error return is reserved for a caller-side problem
// (a cancelled context before any read), which is also reflected in the report.
func (e *PreflightEvaluator) Evaluate(ctx context.Context) Report {
	acc := &evaluate{report: Report{
		ServerID:           e.client.binding.ServerID,
		Region:             string(e.client.binding.Region),
		InstanceUUID:       e.client.binding.InstanceUUID,
		CredentialRef:      e.client.binding.CredentialRef,
		ExpectedPublicIPv4: e.client.binding.ExpectedPublicIPv4,
		Mode:               ModeUnknown,
		SubscriptionStatus: "unknown",
		// A zero report must never look permissive.
		Verdict:                   VerdictIncomplete,
		ChangeAllowed:             false,
		CandidateNotAuthorization: false,
		RecoverabilitySummary:     "尚未评估",
		Disclaimer:                "未完成只读预检，不得执行任何变更。",
	}}

	if err := ctx.Err(); err != nil {
		acc.markIncomplete(ReasonUpstreamFailure)
		return finish(acc)
	}

	// The server detail is the anchor: without it nothing else can be verified.
	server, err := e.client.FetchServer(ctx)
	if err != nil {
		classifyReadFailure(acc, err)
		return finish(acc)
	}

	e.checkIdentity(acc, server)
	e.checkAddresses(acc, server)

	// The IP listing supplies the subscription facts. It is required: a dynamic
	// address with no subscription is only meaningful when the listing was
	// actually read.
	ips, truncated, err := e.client.ListIPsDetailPage(ctx)
	if err != nil {
		classifyReadFailure(acc, err)
		return finish(acc)
	}
	if truncated {
		// The listing did not carry every object the account holds, so a missing
		// address proves nothing. Marked incomplete rather than reading the miss as
		// "the instance holds no address"; the check continues so the report still
		// carries what was observed.
		acc.markIncomplete(ReasonIncomplete)
	}
	e.checkSubscriptions(ctx, acc, server, ips)

	e.checkDrives(ctx, acc, server)

	return finish(acc)
}

// checkIdentity verifies the cloud object matches the binding.
func (e *PreflightEvaluator) checkIdentity(acc *evaluate, server Server) {
	// The response uuid must equal the binding's instance uuid. FetchServer
	// returns the object even when it differs, precisely so this check can name
	// the mismatch instead of failing as a decode error.
	if normalizeUUID(server.UUID) != normalizeUUID(e.client.binding.InstanceUUID) {
		acc.block(ReasonIdentityMismatch)
		return
	}

	// A stopped server has no runtime block. That is not an identity failure;
	// it is a missing fact the address checks handle.
	publicNICs := server.PublicNICs()
	running := server.PublicAddresses()

	// More than one public address makes the target ambiguous: a change step could
	// not know which address it was operating on.
	//
	// The count must consider both sources, because CloudSigma may report a
	// running address only on the per-NIC runtime or only in the server-level
	// runtime. Counting configured static IPs and per-NIC runtimes alone would miss
	// the shape where two dhcp NICs carry no per-NIC runtime and the addresses
	// appear solely under server.Runtime.NICs — precisely the case where the target
	// is ambiguous but the earlier count was zero.
	if len(publicNICs) > 1 || len(running) > 1 {
		acc.block(ReasonMultiplePublicIPv4)
	}

	// The optional pin must match a running address. When the server is stopped
	// there is no running address, so the pin cannot be checked; that is an
	// incomplete fact rather than a mismatch.
	if pin := strings.TrimSpace(e.client.binding.ExpectedPublicIPv4); pin != "" {
		if len(running) == 0 {
			acc.markIncomplete(ReasonIncomplete)
			return
		}
		matched := false
		for _, address := range running {
			if address.IPv4 == pin {
				matched = true
				break
			}
		}
		if !matched {
			acc.block(ReasonIdentityMismatch)
			return
		}
	}

	if len(acc.report.BlockingReasons) == 0 {
		acc.report.IdentityVerified = true
		acc.note(ReasonIdentityVerified)
	}
}

// checkAddresses determines the assignment mode and the bound state from the
// cloud fields only.
func (e *PreflightEvaluator) checkAddresses(acc *evaluate, server Server) {
	running := server.PublicAddresses()

	acc.report.Addresses = make([]AddressReport, 0, len(running))
	for _, address := range running {
		acc.report.Addresses = append(acc.report.Addresses, AddressReport{
			IPv4: address.IPv4,
			MAC:  address.MAC,
		})
	}
	if len(running) == 1 {
		acc.report.RuntimeIPv4 = running[0].IPv4
	}

	// A NIC with no ip_v4_conf is an incomplete definition, not an unbound
	// instance: a non-private NIC exists, so the instance is meant to have a
	// public address but the cloud data does not say which.
	nonPrivate := server.NonPrivateNICs()
	if len(nonPrivate) == 0 {
		acc.report.Mode = ModeUnbound
		acc.report.Bound = false
		acc.block(ReasonUnbound)
		return
	}

	publicNICs := server.PublicNICs()
	if len(publicNICs) == 0 {
		acc.report.Mode = ModeUnknown
		acc.markIncomplete(ReasonIncomplete)
		return
	}

	// A public NIC is configured but no public IPv4 is actually running. This is
	// the shape of a stopped dhcp instance, and of a running instance whose
	// upstream response omitted both the per-NIC runtime and the server-level
	// runtime.
	//
	// It must not pass: without a running address there is nothing to compare
	// against the IP listing, so ownership and subscription cannot be verified.
	// Reading the configured conf as sufficient would let a stopped or
	// partially-reported instance reach a candidate verdict with no address
	// evidence at all.
	if len(running) == 0 {
		acc.report.Bound = false
		acc.report.Mode = ModeUnknown
		acc.markIncomplete(ReasonIncomplete)
		return
	}

	// Collect the configured modes. A NIC whose conf is absent is an incomplete
	// fact, not an implicit dhcp.
	modes := make(map[AssignmentMode]int, 3)
	for _, nic := range publicNICs {
		if nic.IPv4Conf == nil {
			acc.report.Mode = ModeUnknown
			acc.markIncomplete(ReasonIncomplete)
			return
		}
		mode := AssignmentMode(strings.ToLower(strings.TrimSpace(nic.IPv4Conf.Conf)))
		modes[mode]++
	}

	// A public NIC exists and an address is running, so the instance is bound from
	// the network point of view. The bound state is refined below by the IP
	// listing.
	acc.report.Bound = true

	if len(modes) > 1 {
		// Different public NICs disagree on the mode, so no single mode can be
		// asserted.
		acc.report.Mode = ModeUnknown
		acc.block(ReasonUnknownMode)
		return
	}

	var mode AssignmentMode
	for candidate := range modes {
		mode = candidate
	}

	switch mode {
	case ModeDHCP:
		acc.report.Mode = ModeDHCP
	case ModeStatic:
		acc.report.Mode = ModeStatic
		// A static address is not a rotation candidate even though CloudSigma
		// delivers it over DHCP. The cloud field is the authority; nothing about
		// the guest's DHCP behaviour changes this conclusion.
		acc.block(ReasonStaticAssignment)
	case ModeManual:
		acc.report.Mode = ModeManual
		acc.block(ReasonManualAssignment)
	case "":
		acc.report.Mode = ModeUnknown
		acc.markIncomplete(ReasonIncomplete)
	default:
		// An unrecognized conf value must never be treated as dhcp.
		acc.report.Mode = ModeUnknown
		acc.block(ReasonUnknownMode)
	}
}

// checkSubscriptions cross-checks the IP listing against the mode. A dynamic
// address must not carry a paid subscription, and a static address must have one;
// a contradiction or an unconfirmable subscription blocks the conclusion.
func (e *PreflightEvaluator) checkSubscriptions(ctx context.Context, acc *evaluate, server Server, ips []IP) {
	boundUUID := normalizeUUID(e.client.binding.InstanceUUID)

	// Index the listing by address so the running address can be looked up
	// without assuming the listing order.
	byIPv4 := make(map[string]IP, len(ips))
	for _, ip := range ips {
		byIPv4[ip.UUID] = ip
	}

	// Attach the subscription facts to the observed addresses.
	subscriptionIDs := make(map[string]struct{}, 4)
	anyAttached := false
	for i := range acc.report.Addresses {
		address := &acc.report.Addresses[i]
		listed, ok := byIPv4[address.IPv4]
		if !ok {
			// The address the instance runs is absent from the account listing.
			// That is a contradiction: the listing is the authority for
			// ownership, so a missing entry cannot be read as "no subscription".
			acc.markIncomplete(ReasonIncomplete)
			continue
		}
		address.AttachedToBoundInstance = listed.Server != nil &&
			normalizeUUID(linkUUID(listed.Server)) == boundUUID
		if address.AttachedToBoundInstance {
			anyAttached = true
		}
		if listed.Subscription != nil && strings.TrimSpace(listed.Subscription.ID.String()) != "" {
			address.HasSubscription = true
			address.SubscriptionID = strings.TrimSpace(listed.Subscription.ID.String())
			subscriptionIDs[address.SubscriptionID] = struct{}{}
		}
	}

	// The listing is the authority for binding: an address the instance runs but
	// the account attributes elsewhere means the cloud data does not confirm the
	// instance holds it, so the binding cannot be verified. Reading the runtime
	// address alone would be trusting one endpoint over the other.
	if len(acc.report.Addresses) > 0 && !anyAttached {
		acc.report.Bound = false
		acc.block(ReasonUnbound)
	}

	// Resolve each referenced subscription through the ownership-gated read.
	// A subscription the instance references is by definition owned, so the
	// ownership proof is derived from the same listing.
	owned := ownedFrom(boundUUID, server, acc.report.Addresses)
	for _, id := range sortedKeys(subscriptionIDs) {
		report := SubscriptionReport{ID: id}
		subscription, err := e.client.GetSubscription(ctx, owned, id)
		if err != nil {
			if IsUnconfirmable(err) {
				// The region did not return the subscription. The fact is
				// unknown; it must not be read as "no subscription".
				acc.markIncomplete(ReasonSubscriptionUnconfirmed)
				report.Confirmed = false
				acc.report.Subscriptions = append(acc.report.Subscriptions, report)
				continue
			}
			classifyReadFailure(acc, err)
			report.Confirmed = false
			acc.report.Subscriptions = append(acc.report.Subscriptions, report)
			continue
		}
		report.Confirmed = true
		report.Status = subscription.Status
		report.Resource = subscription.Resource
		if subscription.AutoRenew != nil {
			report.AutoRenew = *subscription.AutoRenew
		}
		// A subscription that names the object it covers must name an address the
		// bound instance holds. If it names another address, the subscription
		// belongs elsewhere and the instance's own state cannot be asserted.
		if subject := strings.TrimSpace(subscription.SubscribedObject); subject != "" &&
			!boundInstanceHoldsAddress(acc.report.Addresses, subject) {
			acc.block(ReasonIdentityMismatch)
		}
		acc.report.Subscriptions = append(acc.report.Subscriptions, report)
	}

	e.summarizeSubscriptions(acc, subscriptionIDs)
}

// summarizeSubscriptions reduces the per-subscription facts to the aggregate
// status and applies the mode-consistency rule.
func (e *PreflightEvaluator) summarizeSubscriptions(acc *evaluate, ids map[string]struct{}) {
	// The aggregate status is only meaningful once at least one address was
	// verified against the listing. With no verified address, "absent" would
	// assert that the instance holds no subscription, which the evidence does not
	// support: the absence of an address is not evidence of an absent
	// subscription. Leaving it unknown keeps the report honest and matches the
	// fail-closed rule.
	addressesVerified := len(acc.report.Addresses) > 0 && acc.report.Bound

	if len(ids) == 0 {
		if !addressesVerified {
			acc.report.SubscriptionStatus = "unknown"
			return
		}
		acc.report.SubscriptionStatus = "absent"
		acc.note(ReasonSubscriptionAbsent)
		if acc.report.Mode == ModeStatic {
			// A static address with no subscription cannot be the user's own
			// pinned address, so the cloud data contradicts itself.
			acc.block(ReasonSubscriptionConflict)
		}
		return
	}

	active := 0
	unconfirmed := 0
	for _, report := range acc.report.Subscriptions {
		if !report.Confirmed {
			unconfirmed++
			continue
		}
		if strings.EqualFold(report.Status, "active") {
			active++
		}
	}

	switch {
	case unconfirmed > 0:
		acc.report.SubscriptionStatus = "unknown"
		acc.markIncomplete(ReasonSubscriptionUnconfirmed)
	case !addressesVerified:
		// Subscriptions were read but the addresses they belong to could not be
		// verified, so the aggregate cannot be stated.
		acc.report.SubscriptionStatus = "unknown"
	case active == len(acc.report.Subscriptions):
		acc.report.SubscriptionStatus = "active"
	default:
		acc.report.SubscriptionStatus = "inactive"
	}

	// A dhcp address with a paid subscription is contradictory: a transient
	// address is not subscribed. Rotating it could disturb a paid resource.
	if acc.report.Mode == ModeDHCP && acc.report.SubscriptionStatus != "unknown" {
		acc.block(ReasonSubscriptionConflict)
	}
}

// checkDrives establishes whether the instance depends on ephemeral storage.
//
// It reads each attached drive through the ownership-gated endpoint. When the
// region does not serve that endpoint, or does not return an attached drive, the
// ephemeral property cannot be excluded and the conclusion is blocked rather than
// assumed safe.
func (e *PreflightEvaluator) checkDrives(ctx context.Context, acc *evaluate, server Server) {
	uuids := server.DriveUUIDs()
	if len(uuids) == 0 {
		// No attached drive at all is a positively established absence.
		acc.report.EphemeralDriveDetected = false
		acc.report.EphemeralDependencyExcluded = true
		acc.report.Recoverable = true
		acc.note(ReasonNoEphemeralDrive)
		return
	}

	owned := ownedFrom(normalizeUUID(e.client.binding.InstanceUUID), server, acc.report.Addresses)
	acc.report.Drives = make([]DriveReport, 0, len(uuids))
	excluded := true

	for _, uuid := range uuids {
		report := DriveReport{UUID: uuid, Status: DriveUnknown}
		drive, err := e.client.GetDrive(ctx, owned, uuid)
		if err != nil {
			if IsUnconfirmable(err) {
				// The region does not expose the drive definition. The ephemeral
				// property is therefore unknown and cannot be excluded.
				acc.markIncomplete(ReasonEphemeralUnknown)
				excluded = false
				acc.report.Drives = append(acc.report.Drives, report)
				continue
			}
			classifyReadFailure(acc, err)
			excluded = false
			acc.report.Drives = append(acc.report.Drives, report)
			continue
		}

		// Both storage-medium locations are checked. CloudSigma reports the medium
		// on the drive's top-level storage_type and, for a running drive, again in
		// runtime.storage_type; either may be present without the other. Reading
		// only one would let a local drive slip through as persistent.
		report.StorageType = driveStorageType(drive)
		localMedium := driveIsLocalMedium(drive)

		// A drive that reports it is mounted somewhere other than this instance
		// contradicts the server detail, which is where the attachment came from.
		// The two endpoints disagree, so neither the drive's persistence nor its
		// ownership can be trusted.
		if mountedElsewhere(drive, e.client.binding.InstanceUUID) {
			acc.block(ReasonIdentityMismatch)
		}

		// The storage medium is checked before the flag, and deliberately so. A
		// host-local medium loses its data when the guest stops regardless of
		// what a flag claims, so a definition that says "not ephemeral" about a
		// local drive is self-contradictory. Failing closed on the medium keeps
		// that contradiction from being read as "safe to stop".
		switch {
		case localMedium:
			// Either field naming a local medium is enough. A drive whose runtime
			// says "dssd" while its top-level field says "local_nvme" contradicts
			// itself, and the local reading wins so the contradiction cannot be
			// resolved into "persistent".
			report.Confirmed = true
			report.Status = DriveEphemeral
			acc.report.EphemeralDriveDetected = true
			acc.block(ReasonEphemeralDrive)
		case drive.Runtime != nil && drive.Runtime.IsEphemeral != nil && *drive.Runtime.IsEphemeral:
			report.Confirmed = true
			report.Status = DriveEphemeral
			acc.report.EphemeralDriveDetected = true
			acc.block(ReasonEphemeralDrive)
		case drive.Runtime != nil && drive.Runtime.IsEphemeral != nil:
			// A non-local medium with an explicit false: persistent.
			report.Confirmed = true
			report.Status = DrivePersistent
		default:
			// No local medium and no flag: the property could not be established.
			report.Status = DriveUnknown
			acc.markIncomplete(ReasonEphemeralUnknown)
			excluded = false
		}
		acc.report.Drives = append(acc.report.Drives, report)
	}

	if acc.report.EphemeralDriveDetected {
		acc.report.EphemeralDependencyExcluded = false
		acc.report.Recoverable = false
		return
	}
	if !excluded {
		acc.report.EphemeralDependencyExcluded = false
		acc.report.Recoverable = false
		return
	}
	acc.report.EphemeralDependencyExcluded = true
	acc.report.Recoverable = true
	acc.note(ReasonNoEphemeralDrive)
}

// isLocalStorageType reports whether a storage medium is host-local, and
// therefore loses its data when the guest stops.
func isLocalStorageType(storageType string) bool {
	switch strings.ToLower(strings.TrimSpace(storageType)) {
	case "local", "local_nvme", "nvme", "local_ssd":
		return true
	default:
		return false
	}
}

// driveStorageType returns the drive's storage medium, preferring the runtime
// value and falling back to the top-level field. Both are decoded because either
// can be present without the other: a definition fetched while the drive is
// unmounted may carry only the top-level field.
func driveStorageType(drive Drive) string {
	if drive.Runtime != nil {
		if medium := strings.TrimSpace(drive.Runtime.StorageType); medium != "" {
			return medium
		}
	}
	return strings.TrimSpace(drive.StorageType)
}

// driveIsLocalMedium reports whether either storage-medium field names a
// host-local medium.
//
// The check is a union rather than a single resolved value on purpose. The two
// fields normally agree, but an object that says runtime "dssd" and top-level
// "local_nvme" contradicts itself, and picking either one alone would resolve the
// contradiction silently. Taking the union means a local medium anywhere is enough
// to treat the drive as ephemeral, which is the fail-closed reading and what the
// documentation promises.
func driveIsLocalMedium(drive Drive) bool {
	if isLocalStorageType(drive.StorageType) {
		return true
	}
	if drive.Runtime != nil && isLocalStorageType(drive.Runtime.StorageType) {
		return true
	}
	return false
}

// mountedElsewhere reports whether the drive claims to be mounted on a set of
// instances that does not include the bound one.
//
// An empty mounted_on list is not a contradiction: the drive endpoint may omit it
// for an attached drive. A non-empty list that excludes the bound instance is a
// contradiction, because the server detail said the drive was attached here.
func mountedElsewhere(drive Drive, instanceUUID string) bool {
	if len(drive.MountedOn) == 0 {
		return false
	}
	bound := normalizeUUID(instanceUUID)
	for _, mount := range drive.MountedOn {
		if normalizeUUID(linkUUID(&mount)) == bound {
			return false
		}
	}
	return true
}

// boundInstanceHoldsAddress reports whether the report's addresses include the
// given subject. The subject of an IP subscription is the address itself, so a
// subscription naming an address the instance does not hold belongs elsewhere.
func boundInstanceHoldsAddress(addresses []AddressReport, subject string) bool {
	for _, address := range addresses {
		if address.IPv4 == subject {
			return true
		}
	}
	return false
}

// ownedFrom builds the ownership proof from the server detail and the report's
// own address facts. It mirrors LoadOwnedResources but works from the data the
// evaluator already read, so it does not fetch the server or the listing twice.
//
// The drive set comes from the server detail's attachment list and the
// subscription set from addresses the listing shows attached to this instance,
// which are exactly the two proofs the client's ownership gate requires.
func ownedFrom(boundUUID string, server Server, addresses []AddressReport) OwnedResources {
	owned := OwnedResources{
		serverUUID:     boundUUID,
		driveUUIDs:     make(map[string]struct{}, len(server.Drives)),
		subscriptionID: make(map[string]struct{}, 4),
	}
	for _, uuid := range server.DriveUUIDs() {
		owned.driveUUIDs[normalizeUUID(uuid)] = struct{}{}
	}
	for _, address := range addresses {
		if !address.AttachedToBoundInstance || address.SubscriptionID == "" {
			continue
		}
		owned.subscriptionID[address.SubscriptionID] = struct{}{}
	}
	return owned
}

// classifyReadFailure records an operational read failure in the report. The
// error is inspected only through errors.Is, so no upstream text is copied.
func classifyReadFailure(acc *evaluate, err error) {
	switch {
	case errors.Is(err, ErrUnauthorized):
		acc.markUnauthorized(ReasonUnauthorized)
	case errors.Is(err, ErrMalformedResponse):
		acc.block(ReasonMalformedResponse)
	case errors.Is(err, ErrTimeout), errors.Is(err, ErrNetwork),
		errors.Is(err, ErrUpstreamError), errors.Is(err, ErrResponseTooLarge):
		acc.block(ReasonUpstreamFailure)
	case errors.Is(err, ErrUnsupportedEndpoint), errors.Is(err, ErrUnconfirmed):
		acc.markIncomplete(ReasonIncomplete)
	case errors.Is(err, ErrResourceNotOwned):
		// The instance does not reference the resource, which for the evaluator
		// means its own data contradicted itself.
		acc.block(ReasonIdentityMismatch)
	case errors.Is(err, ErrInvalidConfig), errors.Is(err, ErrPolicyViolation):
		acc.block(ReasonIncomplete)
	default:
		acc.block(ReasonUpstreamFailure)
	}
}

// finish applies the D4 conclusion rule and the disclaimer. It is the single
// place ChangeAllowed is set, so the rule has exactly one implementation.
func finish(acc *evaluate) Report {
	report := acc.report
	report.BlockingReasons = dedupeCodes(report.BlockingReasons)

	// Identity is verified only if every identity-bearing check passed. The
	// identity check runs before the drives and subscriptions are read, so a
	// contradiction found later — a drive mounted elsewhere, a subscription naming
	// another address — must clear the flag rather than leaving a stale true.
	if report.HasBlockingReason(ReasonIdentityMismatch) || report.HasBlockingReason(ReasonMultiplePublicIPv4) {
		report.IdentityVerified = false
	}

	// Recompute the verdict from the accumulated evidence, ignoring any value an
	// earlier step may have set.
	switch {
	case acc.unauthorized:
		report.Verdict = VerdictUnauthorized
	case len(report.BlockingReasons) > 0:
		if acc.incomplete {
			report.Verdict = VerdictIncomplete
		} else {
			report.Verdict = VerdictBlocked
		}
	case report.Mode == ModeDHCP && report.IdentityVerified &&
		report.EphemeralDependencyExcluded && !report.EphemeralDriveDetected:
		report.Verdict = VerdictCandidate
	default:
		// No blocking reason was recorded but a precondition is not satisfied.
		// This is a programming error in the checks, and it must fail closed.
		report.Verdict = VerdictIncomplete
		report.BlockingReasons = append(report.BlockingReasons, ReasonIncomplete)
		if !report.HasReason(ReasonIncomplete) {
			report.Reasons = append(report.Reasons, ReasonIncomplete)
		}
	}

	// ChangeAllowed is true for exactly one shape: a candidate verdict. Every
	// other path, including the defensive one above, is false.
	report.ChangeAllowed = report.Verdict == VerdictCandidate

	if report.ChangeAllowed {
		report.CandidateNotAuthorization = true
		report.Disclaimer = CandidateDisclaimer
		if !report.HasReason(ReasonCandidate) {
			report.Reasons = append([]ReasonCode{ReasonCandidate}, report.Reasons...)
		}
		if !report.HasReason(ReasonCandidateNotAuthorization) {
			report.Reasons = append(report.Reasons, ReasonCandidateNotAuthorization)
		}
		report.RecoverabilitySummary = "已确认无临时盘依赖，实例数据可在停机后保留。"
	} else {
		report.CandidateNotAuthorization = false
		report.Disclaimer = "只读预检未通过，不得执行任何变更；请按阻断原因处理后重新预检。"
		// The summary states what the storage evidence actually shows, rather
		// than a generic "not evaluated": an operator needs to know whether the
		// blocker is data-destructive or something else.
		switch {
		case report.EphemeralDriveDetected:
			report.RecoverabilitySummary = "检测到临时盘（local 存储），停机将丢失数据，不可恢复。"
		case !report.EphemeralDependencyExcluded:
			report.RecoverabilitySummary = "无法排除临时盘依赖，不能假定停机后数据可保留。"
		case report.Recoverable:
			report.RecoverabilitySummary = "已确认无临时盘依赖，但其他预检项未通过，仍不可变更。"
		default:
			report.RecoverabilitySummary = "未能确认实例数据可在停机后保留。"
		}
	}

	// Blocking reasons come first so a consumer that reads only the head of the
	// list still sees the blocker.
	report.Reasons = orderReasons(report.Reasons, report.BlockingReasons)
	return report
}

// orderReasons returns the blocking codes first, in their recorded order, then
// the remaining codes.
func orderReasons(all, blocking []ReasonCode) []ReasonCode {
	if len(all) == 0 {
		return nil
	}
	blockingSet := make(map[ReasonCode]struct{}, len(blocking))
	out := make([]ReasonCode, 0, len(all))
	seen := make(map[ReasonCode]struct{}, len(all))
	for _, code := range blocking {
		blockingSet[code] = struct{}{}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	for _, code := range all {
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out
}

// dedupeCodes removes duplicates while preserving order.
func dedupeCodes(codes []ReasonCode) []ReasonCode {
	if len(codes) == 0 {
		return nil
	}
	seen := make(map[ReasonCode]struct{}, len(codes))
	out := make([]ReasonCode, 0, len(codes))
	for _, code := range codes {
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out
}

// sortedKeys returns the map keys in sorted order so reports are deterministic.
func sortedKeys(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sortStrings(out)
	return out
}
