package httppost

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/store"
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
		EndpointURL: s.endpoint(), TimeoutSeconds: 2, ResponseIPField: "ip", Revision: 4,
	}
}

func TestFactoryBuildsIndependentProvidersPerServer(t *testing.T) {
	tw := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"198.51.100.91"}`) })
	vn := newSim(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ip":"203.0.113.92"}`) })
	twCfg, vnCfg := cfgFor("tw1", tw), cfgFor("vn1", vn)
	twCfg.CredentialRef = "tw1-token"
	vnCfg.Credential = "vn-inline-credential"
	f := &Factory{
		Configs:     fakeConfigs{"tw1": twCfg, "vn1": vnCfg},
		Credentials: fakeResolver{"tw1-token": "tw-ref-credential"},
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
	if got := vn.lastReq.Header.Get("Authorization"); got != "Bearer vn-inline-credential" {
		t.Fatalf("inline credential not used: %q", got)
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
	env := map[string]string{"NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN": "  value-from-env \n", "NEOLINE_IP_ROTATION_CREDENTIAL_EMPTY": " "}
	r := EnvCredentialResolver{Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}
	if got := r.EnvKey("tw1-token"); got != "NEOLINE_IP_ROTATION_CREDENTIAL_TW1_TOKEN" {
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
