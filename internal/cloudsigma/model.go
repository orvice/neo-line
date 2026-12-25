package cloudsigma

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The wire types in this file are deliberately narrower than the CloudSigma
// schema. They name only the fields the preflight needs. Everything else in an
// upstream object — vnc_password, meta, owner, permissions, tags, jobs, pubkeys,
// grantees, requirements, and any field CloudSigma adds later — is absent from
// these structs and is therefore dropped by encoding/json at decode time, before
// any value can reach a log, a JSON response, or an error string.

// Link is a CloudSigma related-resource reference: a uuid and its resource_uri.
type Link struct {
	UUID string `json:"uuid,omitempty"`
	URI  string `json:"resource_uri,omitempty"`
}

// IPv4Conf is the NIC's public IPv4 configuration. Conf is the authoritative
// assignment mode: "dhcp", "static", or "manual". An IP is present for static
// and absent for dhcp; manual has neither.
//
// The mode is read from the cloud API only. A static address is also delivered
// to the guest over DHCP, so nothing observed inside a guest can distinguish the
// modes.
type IPv4Conf struct {
	Conf string `json:"conf,omitempty"`
	IP   string `json:"ip,omitempty"`
}

// NICRuntime is the runtime block of a NIC on a running server. The public
// address actually in use is IPV4.UUID.
type NICRuntime struct {
	InterfaceType string `json:"interface_type,omitempty"`
	IPV4          *Link  `json:"ip_v4,omitempty"`
	IPV6          *Link  `json:"ip_v6,omitempty"`
	MAC           string `json:"mac,omitempty"`
}

// NIC is one network interface of a server. VLAN is present only for private
// interfaces; a public interface has VLAN empty and IPv4Conf set.
type NIC struct {
	MAC      string      `json:"mac,omitempty"`
	Model    string      `json:"model,omitempty"`
	VLAN     *Link       `json:"vlan,omitempty"`
	IPv4Conf *IPv4Conf   `json:"ip_v4_conf,omitempty"`
	IPv6Conf *IPv4Conf   `json:"ip_v6_conf,omitempty"`
	Runtime  *NICRuntime `json:"runtime,omitempty"`
}

// DriveAttachment is a drive mounted on a server. It carries only the drive
// reference and the bus/device placement, not the drive's own definition.
type DriveAttachment struct {
	BootOrder *int   `json:"boot_order,omitempty"`
	Device    string `json:"device,omitempty"`
	Channel   string `json:"dev_channel,omitempty"`
	Drive     *Link  `json:"drive,omitempty"`
}

// ServerRuntime is the runtime block of a running server. It is present only
// while the server is started. Its NICs use the runtime NIC shape directly,
// without the per-NIC "runtime" wrapper used on the server definition.
type ServerRuntime struct {
	ActiveSince string       `json:"active_since,omitempty"`
	NICs        []NICRuntime `json:"nics,omitempty"`
}

// Server is the sanitized projection of GET /servers/{uuid}/.
type Server struct {
	UUID    string            `json:"uuid"`
	Name    string            `json:"name,omitempty"`
	Status  string            `json:"status,omitempty"`
	NICs    []NIC             `json:"nics,omitempty"`
	Drives  []DriveAttachment `json:"drives,omitempty"`
	Runtime *ServerRuntime    `json:"runtime,omitempty"`
}

// IP is the sanitized projection of one object from GET /ips/detail/ or
// GET /ips/{ip}/. Server is the instance currently holding the address; a
// subscription means the address is owned (bought) rather than a transient
// dynamic lease.
type IP struct {
	UUID         string `json:"uuid"`
	Server       *Link  `json:"server,omitempty"`
	Subscription *struct {
		ID  json.Number `json:"id,omitempty"`
		URI string      `json:"resource_uri,omitempty"`
	} `json:"subscription,omitempty"`
	Gateway     string   `json:"gateway,omitempty"`
	Netmask     *int     `json:"netmask,omitempty"`
	Nameservers []string `json:"nameservers,omitempty"`
}

// DriveRuntime is the runtime block of a drive. IsEphemeral is the
// authoritative local-storage marker; StorageType names the backing medium.
type DriveRuntime struct {
	IsEphemeral    *bool  `json:"is_ephemeral,omitempty"`
	IsSnapshotable *bool  `json:"is_snapshotable,omitempty"`
	StorageType    string `json:"storage_type,omitempty"`
}

// Drive is the sanitized projection of GET /drives/{uuid}/.
type Drive struct {
	UUID        string        `json:"uuid"`
	Name        string        `json:"name,omitempty"`
	Status      string        `json:"status,omitempty"`
	Media       string        `json:"media,omitempty"`
	Size        *int64        `json:"size,omitempty"`
	StorageType string        `json:"storage_type,omitempty"`
	Runtime     *DriveRuntime `json:"runtime,omitempty"`
	MountedOn   []Link        `json:"mounted_on,omitempty"`
}

// Subscription is the sanitized projection of GET /subscriptions/{id}/.
type Subscription struct {
	ID               json.Number `json:"id"`
	Resource         string      `json:"resource,omitempty"`
	Status           string      `json:"status,omitempty"`
	AutoRenew        *bool       `json:"auto_renew,omitempty"`
	StartTime        string      `json:"start_time,omitempty"`
	EndTime          string      `json:"end_time,omitempty"`
	SubscribedObject string      `json:"subscribed_object,omitempty"`
	Amount           string      `json:"amount,omitempty"`
	Remaining        string      `json:"remaining,omitempty"`
}

// listEnvelope is the paginated list shape shared by the collection endpoints.
// Meta is decoded only for TotalCount so paging can be detected.
type listEnvelope[T any] struct {
	Meta struct {
		Limit      int `json:"limit"`
		Offset     int `json:"offset"`
		TotalCount int `json:"total_count"`
	} `json:"meta"`
	Objects []T `json:"objects"`
}

// ServerAddress is one public IPv4 address observed on a server's NICs, with the
// MAC and interface type it came from. It is the read-only client's view of
// "which public addresses does this instance currently run", derived from the
// runtime blocks of the server detail.
type ServerAddress struct {
	IPv4          string `json:"ipv4"`
	MAC           string `json:"mac,omitempty"`
	InterfaceType string `json:"interface_type,omitempty"`
}

// PublicAddresses returns the public IPv4 addresses the instance currently
// runs, in NIC order and de-duplicated. It reads both the per-NIC runtime and
// the server-level runtime, because CloudSigma exposes the dynamic address in
// both places and either may be absent depending on the server state. A stopped
// server has no runtime, so the result is empty rather than an error.
func (s Server) PublicAddresses() []ServerAddress {
	seen := make(map[string]struct{}, 4)
	out := make([]ServerAddress, 0, 4)
	add := func(addr ServerAddress) {
		if addr.IPv4 == "" {
			return
		}
		if _, dup := seen[addr.IPv4]; dup {
			return
		}
		seen[addr.IPv4] = struct{}{}
		out = append(out, addr)
	}
	for _, nic := range s.NICs {
		if nic.Runtime == nil || nic.Runtime.IPV4 == nil {
			continue
		}
		add(ServerAddress{IPv4: nic.Runtime.IPV4.UUID, MAC: nic.MAC, InterfaceType: nic.Runtime.InterfaceType})
	}
	if s.Runtime != nil {
		for _, nic := range s.Runtime.NICs {
			add(ServerAddress{IPv4: linkUUID(nic.IPV4), MAC: nic.MAC, InterfaceType: nic.InterfaceType})
		}
	}
	return out
}

// PublicNICs returns the NICs that carry a public IPv4 configuration, meaning a
// NIC whose ip_v4_conf is set and whose vlan is empty. A private NIC is
// excluded, so callers do not have to re-derive the distinction.
func (s Server) PublicNICs() []NIC {
	out := make([]NIC, 0, len(s.NICs))
	for _, nic := range s.NICs {
		if nic.VLAN != nil && linkUUID(nic.VLAN) != "" {
			continue
		}
		if nic.IPv4Conf == nil {
			continue
		}
		out = append(out, nic)
	}
	return out
}

// NonPrivateNICs returns every NIC that is not attached to a private VLAN,
// including one whose ip_v4_conf is null. It exists because PublicNICs cannot
// tell "the instance has no public NIC" apart from "a non-private NIC exists but
// its definition is incomplete", and the preflight must treat those differently:
// the first is unbound, the second is incomplete data.
func (s Server) NonPrivateNICs() []NIC {
	out := make([]NIC, 0, len(s.NICs))
	for _, nic := range s.NICs {
		if nic.VLAN != nil && linkUUID(nic.VLAN) != "" {
			continue
		}
		out = append(out, nic)
	}
	return out
}

// DriveUUIDs returns the UUIDs of the drives attached to the server, in
// attachment order.
func (s Server) DriveUUIDs() []string {
	out := make([]string, 0, len(s.Drives))
	for _, attachment := range s.Drives {
		if uuid := linkUUID(attachment.Drive); uuid != "" {
			out = append(out, uuid)
		}
	}
	return out
}

// linkUUID reads a link's uuid defensively.
func linkUUID(link *Link) string {
	if link == nil {
		return ""
	}
	return strings.TrimSpace(link.UUID)
}

// normalizeUUID lower-cases a UUID so comparisons are case-insensitive.
func normalizeUUID(raw string) string { return strings.ToLower(strings.TrimSpace(raw)) }

// decodeEnvelope decodes a list envelope and rejects a response whose object
// list is missing, which would otherwise look like an empty account.
func decodeEnvelope[T any](op string, raw []byte) (listEnvelope[T], error) {
	var env listEnvelope[T]
	if err := json.Unmarshal(raw, &env); err != nil {
		return env, newError(KindMalformedResponse, op, 0, "response is not a valid object list")
	}
	if env.Objects == nil {
		return env, newError(KindMalformedResponse, op, 0, "response has no objects list")
	}
	return env, nil
}

// decodeObject decodes a single object and rejects an empty body.
func decodeObject[T any](op string, raw []byte) (T, error) {
	var obj T
	if len(raw) == 0 {
		return obj, newError(KindMalformedResponse, op, 0, "response body is empty")
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return obj, newError(KindMalformedResponse, op, 0, "response is not a valid object")
	}
	return obj, nil
}

// requireUUID rejects a decoded object whose uuid does not match the identifier
// that was requested, which would mean the upstream returned a different
// object.
func requireUUID(op, want, got string) error {
	if normalizeUUID(want) != normalizeUUID(got) {
		return newError(KindMalformedResponse, op, 0,
			fmt.Sprintf("response uuid %q does not match the requested %q", got, want))
	}
	return nil
}
