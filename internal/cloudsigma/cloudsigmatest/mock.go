// Package cloudsigmatest provides a loopback CloudSigma Clark API double for
// tests. It serves the read-only endpoints the client is allowed to call, records
// every request it receives, and lets a test control what each endpoint answers.
//
// The recorder is the point of the package: a test can assert that a scenario
// produced zero non-GET requests, zero requests to non-allow-listed paths, and
// no Authorization header leakage, without reaching into the client.
//
// All data served here is fictional. The package never opens a connection to a
// real CloudSigma endpoint.
package cloudsigmatest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// Request is one recorded inbound request. By default the Authorization header
// is recorded only as a boolean, so a failing assertion cannot print a
// credential; a test that needs the raw value opts in with
// Server.RecordAuthorization.
type Request struct {
	Method        string
	Path          string
	RawQuery      string
	HasAuth       bool
	Accept        string
	Authorization string
}

// IsReadOnly reports whether the recorded request was a GET.
func (r Request) IsReadOnly() bool { return r.Method == http.MethodGet }

// Server is a running CloudSigma double.
type Server struct {
	// URL is the server base URL, for example http://127.0.0.1:PORT. It has no
	// trailing slash.
	URL string
	// APIBase is URL plus "/api/2.0/", the value to pass as a client BaseURL.
	APIBase string

	http *httptest.Server

	mu       sync.Mutex
	requests []Request

	// routes holds per-path handlers registered by a test.
	routes map[string]http.HandlerFunc
	// defaultStatus is returned for a path with no registered handler.
	defaultStatus int
	// recordAuth keeps the raw Authorization header when a test opts in. It
	// defaults to off so a failing assertion cannot print a credential.
	recordAuth bool
}

// New starts a mock server. The caller must Close it.
func New() *Server {
	s := &Server{
		routes:        make(map[string]http.HandlerFunc),
		defaultStatus: http.StatusNotFound,
	}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.http.URL
	s.APIBase = s.http.URL + "/api/2.0/"
	return s
}

// Close stops the server.
func (s *Server) Close() {
	if s != nil && s.http != nil {
		s.http.Close()
	}
}

// RecordAuthorization makes the recorder keep the raw Authorization header. Only
// a test that needs to assert on the exact header value should enable it.
func (s *Server) RecordAuthorization(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordAuth = enabled
}

// Handle registers a handler for an exact API-relative path, for example
// "servers/4e31.../". The path is matched after the "/api/2.0/" prefix.
func (s *Server) Handle(path string, handler http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[strings.TrimPrefix(path, "/")] = handler
}

// HandleJSON registers a handler that answers 200 with the given value encoded
// as JSON.
func (s *Server) HandleJSON(path string, value any) {
	s.Handle(path, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, value)
	})
}

// HandleStatus registers a handler that answers with an empty body and the given
// status.
func (s *Server) HandleStatus(path string, status int) {
	s.Handle(path, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	})
}

// SetDefaultStatus sets the status returned for an unregistered path. The
// default is 404.
func (s *Server) SetDefaultStatus(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultStatus = status
}

// Requests returns a copy of the recorded requests in arrival order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.requests))
	copy(out, s.requests)
	return out
}

// Reset clears the recorded requests and leaves the routes in place.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// WriteRequestCount returns how many recorded requests used a method other than
// GET. A correct client always yields zero.
func (s *Server) WriteRequestCount() int {
	count := 0
	for _, req := range s.Requests() {
		if !req.IsReadOnly() {
			count++
		}
	}
	return count
}

// Paths returns the recorded API-relative paths in arrival order.
func (s *Server) Paths() []string {
	requests := s.Requests()
	out := make([]string, 0, len(requests))
	for _, req := range requests {
		out = append(out, req.Path)
	}
	return out
}

// serve is the single inbound entry point. It records the request first, so a
// request that violates the read-only contract is still visible to the test that
// asserts it never happened.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	relPath := strings.TrimPrefix(r.URL.Path, "/api/2.0/")
	recorded := Request{
		Method:   r.Method,
		Path:     relPath,
		RawQuery: r.URL.RawQuery,
		HasAuth:  r.Header.Get("Authorization") != "",
		Accept:   r.Header.Get("Accept"),
	}
	s.mu.Lock()
	if s.recordAuth {
		recorded.Authorization = r.Header.Get("Authorization")
	}
	s.requests = append(s.requests, recorded)
	handler, ok := s.routes[relPath]
	defaultStatus := s.defaultStatus
	s.mu.Unlock()

	if !ok {
		w.WriteHeader(defaultStatus)
		return
	}
	handler(w, r)
}

// writeJSON writes a JSON body with the given status.
func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteJSON is the exported form of writeJSON, so a test handler registered with
// Handle can answer with a JSON body without repeating the encoding.
func WriteJSON(w http.ResponseWriter, status int, value any) { writeJSON(w, status, value) }

// WriteRaw writes a raw body with the given status. It lets a test serve a
// deliberately malformed or oversized body.
func WriteRaw(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprint(w, body)
}

// Redirect answers with a redirect to target, which the client must refuse.
func Redirect(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}
}

// DefaultFixture returns a small, self-consistent set of fictional CloudSigma
// objects for one running server with a single dynamic public IPv4, one
// persistent system drive, one ephemeral drive, and the IP subscription that
// backs a static address on a second instance. The fixture is shared by the
// client tests here and by later preflight stages, so a single change keeps
// every scenario coherent.
//
// The values are deliberately obvious fakes: RFC 5737 documentation addresses,
// example.com-style names, and a vnc_password and meta value that must never
// surface in a projection, a JSON response, or an error.
func DefaultFixture() Fixture { return fixtureSet }

// Fixture is the fictional account the mock serves.
type Fixture struct {
	// ServerUUID is the bound instance's UUID.
	ServerUUID string
	// DynamicIP is the address the bound instance runs.
	DynamicIP string
	// StaticIP is an address owned through a subscription and attached to a
	// different instance.
	StaticIP string
	// OtherServerUUID is a second instance, used for cross-instance tests.
	OtherServerUUID string
	// SystemDriveUUID is the persistent drive attached to the bound instance.
	SystemDriveUUID string
	// EphemeralDriveUUID is a local drive attached to the bound instance.
	EphemeralDriveUUID string
	// ForeignDriveUUID is a drive attached to neither instance.
	ForeignDriveUUID string
	// IPSubscriptionID is the subscription backing StaticIP.
	IPSubscriptionID string
	// ForeignSubscriptionID is a subscription the bound instance does not
	// reference.
	ForeignSubscriptionID string
	// VNCPassword is a sensitive field planted in the server fixture. It must
	// never appear in a projection, a JSON response, or an error.
	VNCPassword string
	// MetaSecret is a sensitive meta value planted in the server fixture.
	MetaSecret string
	// CredentialEmail and CredentialPassword are the fictional Basic Auth
	// values the mock expects.
	CredentialEmail    string
	CredentialPassword string

	// BoundIPv4Conf is the assignment mode on the bound instance's public NIC.
	// Empty means "dhcp".
	BoundIPv4Conf string
	// BoundIPSubscriptionID, when set, is attached to the bound instance's own
	// address in the IP listing, so the instance owns that subscription. Empty
	// means the bound instance holds only a transient dynamic address, which is
	// the default and the realistic shape for a DHCP instance.
	BoundIPSubscriptionID string

	// ReportedServerUUID, when set, is the uuid the server detail body claims,
	// which differs from ServerUUID. It models an upstream that answered for a
	// different object, so an identity check can be exercised.
	ReportedServerUUID string
	// NoPublicNIC drops the public NIC entirely, modelling an instance with no
	// public IPv4.
	NoPublicNIC bool
	// OmitIPv4Conf sets ip_v4_conf to null on the public NIC, modelling an
	// incomplete definition. An absent conf is never an implicit dhcp.
	OmitIPv4Conf bool
	// SecondPublicIPv4 adds a second public NIC that runs the given address. Two
	// public IPv4 NICs make the target address ambiguous.
	SecondPublicIPv4 string
	// SystemDriveOnly drops the ephemeral drive from the attachment list, so the
	// instance has no ephemeral dependency.
	SystemDriveOnly bool
	// OmitEphemeralFlag makes the ephemeral drive's runtime block report no
	// is_ephemeral field, modelling a definition that cannot establish the
	// property.
	OmitEphemeralFlag bool
	// DriveStorageType overrides the system drive's storage medium.
	DriveStorageType string
	// OmitRuntimeIP drops the running public IPv4 from both the per-NIC runtime
	// and the server-level runtime, while keeping the NIC configured. It models a
	// stopped instance and a running instance whose upstream response omitted the
	// address.
	OmitRuntimeIP bool
	// OmitServerRuntime drops the server-level runtime block entirely, so the only
	// place a running address could appear is the per-NIC runtime.
	OmitServerRuntime bool
	// RuntimeOnlySecondIPv4 adds a second public NIC with no per-NIC runtime and
	// reports both addresses only under the server-level runtime. It models the
	// shape where two dhcp NICs are ambiguous but a per-NIC-only check sees none.
	RuntimeOnlySecondIPv4 string
	// DriveStorageTypeTopLevel, when set, puts the storage medium only on the
	// drive's top-level field, leaving runtime.storage_type empty.
	DriveStorageTypeTopLevel string
	// DriveMountedOnOther, when set, makes the drive endpoint report the drive as
	// mounted on this instance uuid instead of the bound one.
	DriveMountedOnOther string
	// SubscriptionSubscribedObject overrides the IP subscription's
	// subscribed_object, so a test can point it at another address.
	SubscriptionSubscribedObject string
	// IPListingTotalCount, when greater than the object count, models a truncated
	// listing.
	IPListingTotalCount int
}

var fixtureSet = Fixture{
	ServerUUID:            "4e31777b-92b5-4633-9f31-c28443a63cfd",
	DynamicIP:             "198.51.100.24",
	StaticIP:              "203.0.113.77",
	OtherServerUUID:       "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10",
	SystemDriveUUID:       "39e4c24b-980a-49ce-968c-1f32b124b23f",
	EphemeralDriveUUID:    "5d73f866-654d-405e-9c0f-4e8f7b2d4001",
	ForeignDriveUUID:      "b9a2e66c-81d1-4de3-aac0-b6f2bde806f1",
	IPSubscriptionID:      "7273",
	ForeignSubscriptionID: "9099",
	VNCPassword:           "fake-vnc-password-do-not-log",
	MetaSecret:            "fake-meta-secret-do-not-log",
	CredentialEmail:       "fictional@example.com",
	CredentialPassword:    "fictional-api-password",
}

// ServerDetail returns a fictional server detail body for the bound instance. It
// includes sensitive fields on purpose so the client's projection is exercised:
// vnc_password, meta, owner, permissions, tags, jobs, and pubkeys.
func (f Fixture) ServerDetail() map[string]any {
	reportedUUID := f.ServerUUID
	if f.ReportedServerUUID != "" {
		reportedUUID = f.ReportedServerUUID
	}
	return map[string]any{
		"uuid":         reportedUUID,
		"name":         "fixture-dynamic-dhcp",
		"status":       "running",
		"nics":         f.nics(),
		"drives":       f.driveAttachments(),
		"runtime":      f.serverRuntime(),
		"owner":        map[string]any{"uuid": "c2fc9982-cf2e-434a-bf63-e22a27b39f00", "resource_uri": "/api/2.0/user/c2fc9982-cf2e-434a-bf63-e22a27b39f00/"},
		"permissions":  []any{},
		"tags":         []any{},
		"jobs":         []any{},
		"pubkeys":      []any{},
		"meta":         map[string]any{"description": f.MetaSecret},
		"vnc_password": f.VNCPassword,
	}
}

// nics returns the server's NIC list, honoring the public-NIC scenario knobs.
func (f Fixture) nics() []any {
	if f.NoPublicNIC {
		// A private NIC only: no public IPv4 is configured.
		return []any{map[string]any{
			"mac":        "22:b8:8c:17:fe:19",
			"model":      "virtio",
			"vlan":       map[string]any{"uuid": "10619300-edda-42ba-91e0-7e3df0689d00", "resource_uri": "/api/2.0/vlans/10619300-edda-42ba-91e0-7e3df0689d00/"},
			"ip_v4_conf": nil,
			"ip_v6_conf": nil,
			"runtime":    nil,
		}}
	}
	var conf any = f.ipv4Conf()
	if f.OmitIPv4Conf {
		conf = nil
	}
	var nicRuntime any = map[string]any{
		"interface_type": "public",
		"ip_v4":          map[string]any{"uuid": f.DynamicIP, "resource_uri": "/api/2.0/ips/" + f.DynamicIP + "/"},
		"ip_v6":          nil,
		"mac":            "22:b8:8c:17:fe:19",
	}
	if f.OmitRuntimeIP || f.RuntimeOnlySecondIPv4 != "" {
		nicRuntime = nil
	}
	nics := []any{map[string]any{
		"mac":        "22:b8:8c:17:fe:19",
		"model":      "virtio",
		"vlan":       nil,
		"ip_v4_conf": conf,
		"ip_v6_conf": nil,
		"runtime":    nicRuntime,
	}}
	if f.SecondPublicIPv4 != "" {
		nics = append(nics, map[string]any{
			"mac":        "22:b8:8c:17:fe:20",
			"model":      "virtio",
			"vlan":       nil,
			"ip_v4_conf": map[string]any{"conf": "dhcp", "ip": nil},
			"ip_v6_conf": nil,
			"runtime": map[string]any{
				"interface_type": "public",
				"ip_v4":          map[string]any{"uuid": f.SecondPublicIPv4, "resource_uri": "/api/2.0/ips/" + f.SecondPublicIPv4 + "/"},
				"ip_v6":          nil,
				"mac":            "22:b8:8c:17:fe:20",
			},
		})
	}
	if f.RuntimeOnlySecondIPv4 != "" {
		// A second public NIC whose address is reported only at server level.
		nics = append(nics, map[string]any{
			"mac":        "22:b8:8c:17:fe:21",
			"model":      "virtio",
			"vlan":       nil,
			"ip_v4_conf": map[string]any{"conf": "dhcp", "ip": nil},
			"ip_v6_conf": nil,
			"runtime":    nil,
		})
	}
	return nics
}

// serverRuntime returns the server-level runtime block, which mirrors the public
// NICs the definition carries.
func (f Fixture) serverRuntime() any {
	if f.NoPublicNIC || f.OmitServerRuntime || f.OmitRuntimeIP {
		return nil
	}
	nics := []any{map[string]any{
		"interface_type": "public",
		"mac":            "22:b8:8c:17:fe:19",
		"ip_v4":          map[string]any{"uuid": f.DynamicIP, "resource_uri": "/api/2.0/ips/" + f.DynamicIP + "/"},
		"ip_v6":          nil,
	}}
	if f.SecondPublicIPv4 != "" {
		nics = append(nics, map[string]any{
			"interface_type": "public",
			"mac":            "22:b8:8c:17:fe:20",
			"ip_v4":          map[string]any{"uuid": f.SecondPublicIPv4, "resource_uri": "/api/2.0/ips/" + f.SecondPublicIPv4 + "/"},
			"ip_v6":          nil,
		})
	}
	if f.RuntimeOnlySecondIPv4 != "" {
		nics = append(nics, map[string]any{
			"interface_type": "public",
			"mac":            "22:b8:8c:17:fe:21",
			"ip_v4":          map[string]any{"uuid": f.RuntimeOnlySecondIPv4, "resource_uri": "/api/2.0/ips/" + f.RuntimeOnlySecondIPv4 + "/"},
			"ip_v6":          nil,
		})
	}
	return map[string]any{
		"active_since": "2026-12-01T00:00:00+00:00",
		"nics":         nics,
	}
}

// driveAttachments returns the drive attachment list, honoring SystemDriveOnly.
func (f Fixture) driveAttachments() []any {
	out := []any{map[string]any{
		"boot_order":  1,
		"device":      "virtio",
		"dev_channel": "0:0",
		"drive":       map[string]any{"uuid": f.SystemDriveUUID, "resource_uri": "/api/2.0/drives/" + f.SystemDriveUUID + "/"},
	}}
	if f.SystemDriveOnly {
		return out
	}
	return append(out, map[string]any{
		"boot_order":  2,
		"device":      "virtio",
		"dev_channel": "0:1",
		"drive":       map[string]any{"uuid": f.EphemeralDriveUUID, "resource_uri": "/api/2.0/drives/" + f.EphemeralDriveUUID + "/"},
	})
}

// ipv4Conf returns the bound instance's public IPv4 configuration, honoring
// BoundIPv4Conf. A static configuration carries the bound address, because
// CloudSigma requires the ip field for "static"; "dhcp" and "manual" carry none.
func (f Fixture) ipv4Conf() map[string]any {
	conf := f.BoundIPv4Conf
	if conf == "" {
		conf = "dhcp"
	}
	if conf == "static" {
		return map[string]any{"conf": "static", "ip": f.DynamicIP}
	}
	return map[string]any{"conf": conf, "ip": nil}
}

// boundSubscription returns the subscription object attached to the bound
// instance's own address, or nil when the fixture models a transient dynamic
// address. It lets a scenario place the instance on a static subscription
// without inventing a second address.
func (f Fixture) boundSubscription() any {
	if f.BoundIPSubscriptionID == "" {
		return nil
	}
	return map[string]any{
		"id":           jsonNumber(f.BoundIPSubscriptionID),
		"resource_uri": "/api/2.0/subscriptions/" + f.BoundIPSubscriptionID + "/",
	}
}

// jsonNumber renders a decimal identifier as a JSON number so the decoded
// projection sees the same shape CloudSigma sends.
func jsonNumber(raw string) json.Number {
	return json.Number(raw)
}

// subscribedObject returns the object an IP subscription covers. The default is
// the static address; a test can point it elsewhere to model an ownership
// contradiction.
func (f Fixture) subscribedObject() string {
	if f.SubscriptionSubscribedObject != "" {
		return f.SubscriptionSubscribedObject
	}
	return f.StaticIP
}

// IPDetail returns the fictional detail object for one address, or nil when the
// address is not in the fixture account. It is the single-object form of the
// listing, so a test can serve GET /ips/{ip}/ consistently.
func (f Fixture) IPDetail(ipv4 string) map[string]any {
	for _, object := range f.ipObjects() {
		if uuid, ok := object["uuid"].(string); ok && uuid == ipv4 {
			return object
		}
	}
	return nil
}

// ipObjects returns the listing objects as typed maps so IPDetail can select one
// without re-declaring the data.
func (f Fixture) ipObjects() []map[string]any {
	objects := f.baseIPObjects()
	if f.NoPublicNIC {
		// The bound instance holds no address, so its entry is removed.
		filtered := make([]map[string]any, 0, len(objects))
		for _, object := range objects {
			if uuid, _ := object["uuid"].(string); uuid == f.DynamicIP {
				continue
			}
			filtered = append(filtered, object)
		}
		objects = filtered
	}
	if f.SecondPublicIPv4 != "" {
		objects = append(objects, map[string]any{
			"uuid":         f.SecondPublicIPv4,
			"server":       map[string]any{"uuid": f.ServerUUID, "resource_uri": "/api/2.0/servers/" + f.ServerUUID + "/"},
			"subscription": nil,
			"gateway":      "198.51.100.1",
			"netmask":      24,
			"nameservers":  []any{"198.51.100.53"},
			"meta":         map[string]any{},
		})
	}
	return objects
}

// baseIPObjects is the unmodified three-address listing.
func (f Fixture) baseIPObjects() []map[string]any {
	return []map[string]any{
		{
			"uuid":         f.DynamicIP,
			"server":       map[string]any{"uuid": f.ServerUUID, "resource_uri": "/api/2.0/servers/" + f.ServerUUID + "/"},
			"subscription": f.boundSubscription(),
			"gateway":      "198.51.100.1",
			"netmask":      24,
			"nameservers":  []any{"198.51.100.53"},
			"meta":         map[string]any{"note": f.MetaSecret},
		},
		{
			"uuid":         f.StaticIP,
			"server":       map[string]any{"uuid": f.OtherServerUUID, "resource_uri": "/api/2.0/servers/" + f.OtherServerUUID + "/"},
			"subscription": map[string]any{"id": 7273, "resource_uri": "/api/2.0/subscriptions/7273/"},
			"gateway":      "203.0.113.1",
			"netmask":      24,
			"nameservers":  []any{"203.0.113.53"},
			"meta":         map[string]any{},
		},
		{
			"uuid":         "192.0.2.44",
			"server":       nil,
			"subscription": map[string]any{"id": 7274, "resource_uri": "/api/2.0/subscriptions/7274/"},
			"gateway":      "192.0.2.1",
			"netmask":      24,
			"nameservers":  []any{"192.0.2.53"},
			"meta":         map[string]any{},
		},
	}
}

// IPDetailListing returns a fictional /ips/detail/ body covering three addresses:
// the bound instance's dynamic address (no subscription), the owned static
// address attached to another instance (with a subscription), and a free owned
// address (with a subscription, attached to no server).
func (f Fixture) IPDetailListing() map[string]any {
	objects := f.ipObjects()
	list := make([]any, 0, len(objects))
	for _, object := range objects {
		list = append(list, object)
	}
	totalCount := len(list)
	if f.IPListingTotalCount > totalCount {
		totalCount = f.IPListingTotalCount
	}
	return map[string]any{
		"meta":    map[string]any{"limit": 0, "offset": 0, "total_count": totalCount},
		"objects": list,
	}
}

// SystemDrive returns a fictional persistent drive body for the bound instance's
// system drive.
func (f Fixture) SystemDrive() map[string]any {
	storageType := "dssd"
	if f.DriveStorageType != "" {
		storageType = f.DriveStorageType
	}
	// The medium can be reported at top level, in runtime, or both. A test that
	// sets DriveStorageTypeTopLevel models a response whose runtime block omits it.
	topLevel := storageType
	runtimeMedium := storageType
	if f.DriveStorageTypeTopLevel != "" {
		topLevel = f.DriveStorageTypeTopLevel
		runtimeMedium = ""
	}
	runtime := map[string]any{
		"is_ephemeral":    false,
		"is_snapshotable": true,
	}
	if runtimeMedium != "" {
		runtime["storage_type"] = runtimeMedium
	}
	mountedOn := f.ServerUUID
	if f.DriveMountedOnOther != "" {
		mountedOn = f.DriveMountedOnOther
	}
	return map[string]any{
		"uuid":         f.SystemDriveUUID,
		"name":         "fixture-system-drive",
		"status":       "mounted",
		"media":        "disk",
		"size":         21474836480,
		"storage_type": topLevel,
		"runtime":      runtime,
		"mounted_on": []any{
			map[string]any{"uuid": mountedOn, "resource_uri": "/api/2.0/servers/" + mountedOn + "/"},
		},
		"meta": map[string]any{"note": f.MetaSecret},
	}
}

// EphemeralDrive returns a fictional ephemeral (local NVMe) drive body for the
// bound instance.
func (f Fixture) EphemeralDrive() map[string]any {
	runtime := map[string]any{
		"is_ephemeral":    true,
		"is_snapshotable": false,
		"storage_type":    "local_nvme",
	}
	if f.OmitEphemeralFlag {
		// No is_ephemeral field: the property cannot be established from the
		// definition, which is the shape a fail-closed check must catch.
		delete(runtime, "is_ephemeral")
	}
	return map[string]any{
		"uuid":         f.EphemeralDriveUUID,
		"name":         "fixture-ephemeral-drive",
		"status":       "mounted",
		"media":        "disk",
		"size":         1073741824,
		"storage_type": "local_nvme",
		"runtime":      runtime,
		"mounted_on": []any{
			map[string]any{"uuid": f.ServerUUID, "resource_uri": "/api/2.0/servers/" + f.ServerUUID + "/"},
		},
		"meta": map[string]any{},
	}
}

// IPSubscription returns a fictional subscription body for the owned static IP.
func (f Fixture) IPSubscription() map[string]any {
	return map[string]any{
		"id":                f.IPSubscriptionID,
		"uuid":              "aa442254-08fa-4d36-b511-47d4aa3a303b",
		"resource":          "ip",
		"status":            "active",
		"auto_renew":        true,
		"start_time":        "2026-01-01T00:00:00+00:00",
		"end_time":          "2027-01-01T00:00:00+00:00",
		"subscribed_object": f.subscribedObject(),
		"amount":            "1",
		"remaining":         "1",
		"meta":              map[string]any{},
	}
}

// Install registers the standard fixture routes on the mock: the bound
// instance's server detail, the IP listing, both attached drives, and the owned
// IP subscription. Endpoints a scenario wants to simulate as unsupported are
// registered by the caller instead, after Install.
func (f Fixture) Install(s *Server) {
	s.HandleJSON("servers/"+f.ServerUUID+"/", f.ServerDetail())
	s.HandleJSON("ips/detail/", f.IPDetailListing())
	for _, object := range f.ipObjects() {
		ipv4, ok := object["uuid"].(string)
		if !ok {
			continue
		}
		s.HandleJSON("ips/"+ipv4+"/", object)
	}
	s.HandleJSON("drives/"+f.SystemDriveUUID+"/", f.SystemDrive())
	s.HandleJSON("drives/"+f.EphemeralDriveUUID+"/", f.EphemeralDrive())
	s.HandleJSON("subscriptions/"+f.IPSubscriptionID+"/", f.IPSubscription())
}
