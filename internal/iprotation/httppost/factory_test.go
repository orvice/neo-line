package httppost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/orvice/FishOps/internal/iprotation"
	"github.com/orvice/FishOps/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type fakeConfigs map[string]store.IPRotationConfig

func (f fakeConfigs) GetIPRotationConfig(_ context.Context, id string) (store.IPRotationConfig, error) {
	c, ok := f[id]
	if !ok {
		return store.IPRotationConfig{}, mongo.ErrNoDocuments
	}
	return c, nil
}

type fakeResolver map[string]string

func (f fakeResolver) Resolve(_ context.Context, ref string) (Secret, error) {
	v, ok := f[ref]
	if !ok {
		return Secret{}, ErrCredentialUnavailable
	}
	return NewSecret(v), nil
}

func cfgFor(id string, s *sim) store.IPRotationConfig {
	return store.IPRotationConfig{
		ServerID: id, Enabled: true, ProviderKind: string(iprotation.ProviderHTTPPost),
		EndpointURL: s.plainEndpoint(), TimeoutSeconds: 2, ResponseIPField: "ip", Revision: 4,
	}
}

func TestFactoryBuildsIndependentProvidersPerServer(t *testing.T) {
	tw := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.91"}`) })
	vn := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"203.0.113.92"}`) })
	twCfg, vnCfg := cfgFor("tw1", tw), cfgFor("vn1", vn)
	twCfg.CredentialRef = "tw1-token"
	vnCfg.CredentialRef = "vn1-token"
	f := &Factory{
		Configs:     fakeConfigs{"tw1": twCfg, "vn1": vnCfg},
		Credentials: fakeResolver{"tw1-token": "tw-ref-credential", "vn1-token": "vn-ref-credential"},
		Policy:      tw.policy(),
	}
	// One trust pool for both simulators.
	f.Policy.RootCAs.AddCert(vn.Certificate())

	pTW, err := f.ProviderFor(context.Background(), "tw1", 4)
	if err != nil {
		t.Fatal(err)
	}
	pVN, err := f.ProviderFor(context.Background(), "vn1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res := submit(t, pTW, "tw1"); res.NewIP.String() != "198.51.100.91" {
		t.Fatalf("tw1: %+v", res)
	}
	if res := submit(t, pVN, "vn1"); res.NewIP.String() != "203.0.113.92" {
		t.Fatalf("vn1: %+v", res)
	}
	if got := tw.lastReq.Header.Get("Authorization"); got != "Bearer tw-ref-credential" {
		t.Fatalf("credential_ref not resolved: %q", got)
	}
	if got := vn.lastReq.Header.Get("Authorization"); got != "Bearer vn-ref-credential" {
		t.Fatalf("vn1 credential_ref not resolved: %q", got)
	}
	if tw.hits.Load() != 1 || vn.hits.Load() != 1 {
		t.Fatal("each Server must hit only its own endpoint")
	}
}

func TestFactoryRefusesUnusableConfigs(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {})
	base := cfgFor("tw1", s)
	mod := func(f func(*store.IPRotationConfig)) store.IPRotationConfig { c := base; f(&c); return c }
	cases := []struct {
		name string
		cfgs fakeConfigs
		rev  uint64
		want error
	}{
		{"missing", fakeConfigs{}, 0, ErrNotConfigured},
		{"disabled", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.Enabled = false })}, 0, ErrConfigDisabled},
		{"no endpoint", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.EndpointURL = "" })}, 0, ErrConfigIncomplete},
		{"other kind", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.ProviderKind = "script" })}, 0, ErrUnsupportedProviderKind},
		{"revision changed", fakeConfigs{"tw1": base}, 3, ErrConfigRevisionChanged},
		{"unresolvable ref", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.CredentialRef = "nope" })}, 0, ErrCredentialUnavailable},
		{"wrong server returned", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.ServerID = "vn1" })}, 0, ErrNotConfigured},
		{"endpoint with query token", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.EndpointURL = s.URL + "/rotate?token=LEGACYSECRET" })}, 0, ErrEndpointCarriesSecret},
		{"endpoint with token path", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.EndpointURL = s.URL + "/" + testTokenPath })}, 0, ErrEndpointCarriesSecret},
		{"endpoint with userinfo", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) {
			c.EndpointURL = "https://user:pw@" + s.Listener.Addr().String() + "/rotate"
		})}, 0, iprotation.ErrInvalidEndpointURL},
		{"insecure endpoint", fakeConfigs{"tw1": mod(func(c *store.IPRotationConfig) { c.EndpointURL = "http://provider.example.test/x" })}, 0, ErrInsecureEndpoint},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &Factory{Configs: tc.cfgs, Credentials: fakeResolver{}, Policy: s.policy()}
			if _, err := f.ProviderFor(context.Background(), "tw1", tc.rev); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	if s.hits.Load() != 0 {
		t.Fatal("provider contacted while building")
	}
}

func TestFactoryErrorsDoNotLeakSecrets(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) {})
	cfg := cfgFor("tw1", s)
	cfg.CredentialRef = "my-secret-ref"
	f := &Factory{Configs: fakeConfigs{"tw1": cfg}, Credentials: fakeResolver{}, Policy: s.policy()}
	_, err := f.ProviderFor(context.Background(), "tw1", 0)
	if err == nil || strings.Contains(err.Error(), "my-secret-ref") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnvCredentialResolver(t *testing.T) {
	env := map[string]string{"FISHOPS_IP_ROTATION_CREDENTIAL_TW1_TOKEN": "  value-from-env \n", "FISHOPS_IP_ROTATION_CREDENTIAL_EMPTY": " "}
	r := EnvCredentialResolver{Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}
	if got := r.EnvKey("tw1-token"); got != "FISHOPS_IP_ROTATION_CREDENTIAL_TW1_TOKEN" {
		t.Fatalf("key = %q", got)
	}
	sec, err := r.Resolve(context.Background(), "tw1-token")
	if err != nil || sec.Reveal() != "value-from-env" {
		t.Fatalf("resolve: %v", err)
	}
	for _, ref := range []string{"", "missing", "empty"} {
		if _, err := r.Resolve(context.Background(), ref); !errors.Is(err, ErrCredentialUnavailable) {
			t.Fatalf("ref %q: err = %v", ref, err)
		}
	}
}

// TestEnvCredentialResolverReadsTheLegacyPrefix proves an existing deployment
// that has not moved its secrets to the FISHOPS_ prefix keeps working, and that
// the new spelling wins when both are set.
func TestEnvCredentialResolverReadsTheLegacyPrefix(t *testing.T) {
	legacy := map[string]string{"NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN": "legacy-secret"}
	r := EnvCredentialResolver{Lookup: func(k string) (string, bool) { v, ok := legacy[k]; return v, ok }}
	if got := r.LegacyEnvKey("tw1-token"); got != "NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN" {
		t.Fatalf("legacy key = %q", got)
	}
	sec, err := r.Resolve(context.Background(), "tw1-token")
	if err != nil || sec.Reveal() != "legacy-secret" {
		t.Fatalf("legacy resolve: %v", err)
	}

	both := map[string]string{
		"FISHOPS_IP_ROTATION_CREDENTIAL_TW1_TOKEN": "new-secret",
		"NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN": "legacy-secret",
	}
	r = EnvCredentialResolver{Lookup: func(k string) (string, bool) { v, ok := both[k]; return v, ok }}
	if sec, err := r.Resolve(context.Background(), "tw1-token"); err != nil || sec.Reveal() != "new-secret" {
		t.Fatalf("the FISHOPS_ spelling must win: %v %q", err, sec.Reveal())
	}
}

func TestFactoryWithoutCredentialRefSendsNoAuthorization(t *testing.T) {
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.91"}`) })
	f := &Factory{Configs: fakeConfigs{"tw1": cfgFor("tw1", s)}, Credentials: fakeResolver{"anything": "must-not-be-used"}, Policy: s.policy()}
	p, err := f.ProviderFor(context.Background(), "tw1", 0)
	if err != nil {
		t.Fatal(err)
	}
	submit(t, p, "tw1")
	if got := s.lastReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization = %q without a credential_ref", got)
	}
}

// TestProtectedReferenceFlow walks the whole path a stored config takes: the
// document is persisted (BSON round trip), loaded, its credential_ref is
// resolved from the protected store at execution time, and the request carries
// the secret. At no point does the persisted/serialised form hold it.
func TestProtectedReferenceFlow(t *testing.T) {
	const secret = "flow-credential-VALUE-0001"
	s := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.91"}`) })
	cfg := cfgFor("tw1", s)
	cfg.CredentialRef = "tw1-token"

	stored, err := bson.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(cfg)
	for name, b := range map[string][]byte{"persisted bson": stored, "json view": js} {
		if bytes.Contains(b, []byte(secret)) {
			t.Fatalf("%s holds the secret", name)
		}
	}
	for _, k := range []string{"credential\x00", "inline", "api_key"} {
		if bytes.Contains(stored, []byte(k)) {
			t.Fatalf("persisted document has secret-like field %q", k)
		}
	}
	var loaded store.IPRotationConfig
	if err := bson.Unmarshal(stored, &loaded); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN": secret}
	f := &Factory{
		Configs:     fakeConfigs{"tw1": loaded},
		Credentials: EnvCredentialResolver{Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }},
		Policy:      s.policy(),
	}
	p, err := f.ProviderFor(context.Background(), "tw1", 4)
	if err != nil {
		t.Fatal(err)
	}
	res := submit(t, p, "tw1")
	if got := s.lastReq.Header.Get("Authorization"); got != "Bearer "+secret {
		t.Fatalf("resolved credential not sent: %q", got)
	}
	assertSafe(t, res, secret)
	for name, out := range map[string]string{
		"summary":  res.Summary,
		"provider": fmt.Sprintf("%v %+v %#v", p, p, p),
		"config":   fmt.Sprintf("%v %+v", loaded, loaded),
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("%s leaks the resolved secret: %s", name, out)
		}
	}
}

// TestTW1VN1CredentialAndEndpointIsolation proves the two nodes can share the
// provider code without sharing credentials or endpoints: each request reaches
// only its own endpoint with only its own credential, a node cannot borrow the
// other's reference, and a missing reference fails closed without a request.
func TestTW1VN1CredentialAndEndpointIsolation(t *testing.T) {
	const twSecret, vnSecret = "TW1-credential-aaaaaaaa", "VN1-credential-bbbbbbbb"
	tw := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.91"}`) })
	vn := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"203.0.113.92"}`) })
	twCfg, vnCfg := cfgFor("tw1", tw), cfgFor("vn1", vn)
	twCfg.CredentialRef, vnCfg.CredentialRef = "tw1-token", "vn1-token"

	resolver := fakeResolver{"tw1-token": twSecret, "vn1-token": vnSecret}
	pol := tw.policy()
	pol.RootCAs.AddCert(vn.Certificate())
	f := &Factory{Configs: fakeConfigs{"tw1": twCfg, "vn1": vnCfg}, Credentials: resolver, Policy: pol}

	pTW, err := f.ProviderFor(context.Background(), "tw1", 0)
	if err != nil {
		t.Fatal(err)
	}
	pVN, err := f.ProviderFor(context.Background(), "vn1", 0)
	if err != nil {
		t.Fatal(err)
	}
	submit(t, pTW, "tw1")
	submit(t, pVN, "vn1")
	if tw.hits.Load() != 1 || vn.hits.Load() != 1 {
		t.Fatalf("hits tw=%d vn=%d", tw.hits.Load(), vn.hits.Load())
	}
	if got := tw.lastReq.Header.Get("Authorization"); got != "Bearer "+twSecret {
		t.Fatalf("tw1 auth = %q", got)
	}
	if got := vn.lastReq.Header.Get("Authorization"); got != "Bearer "+vnSecret {
		t.Fatalf("vn1 auth = %q", got)
	}
	for _, body := range []string{string(tw.lastBody), string(vn.lastBody)} {
		if strings.Contains(body, twSecret) || strings.Contains(body, vnSecret) {
			t.Fatalf("credential leaked into request body: %s", body)
		}
	}

	// A Provider refuses the other node's Server id and sends nothing.
	if _, err := pTW.Submit(context.Background(), iprotation.SubmitRequest{OperationID: "op-x", ServerID: "vn1", IdempotencyKey: "idem-key-0002", PreviousIP: prevIP}); !errors.Is(err, ErrServerMismatch) {
		t.Fatalf("cross-node submit: %v", err)
	}
	if tw.hits.Load() != 1 || vn.hits.Load() != 1 {
		t.Fatal("cross-node submit reached an endpoint")
	}

	// vn1 losing its reference never falls back to tw1's credential.
	delete(resolver, "vn1-token")
	if _, err := f.ProviderFor(context.Background(), "vn1", 0); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("vn1 without credential: %v", err)
	}
	if tw.hits.Load() != 1 || vn.hits.Load() != 1 {
		t.Fatal("a request was sent without a resolvable credential")
	}
}
