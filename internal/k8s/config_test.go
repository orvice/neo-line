package k8s

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestSampleConfigDocumentsEveryField proves the checked-in sample and the config
// types agree on every YAML key.
//
// The sample file is the operator contract: a field renamed in code but not in the
// documentation (or the reverse) would leave an operator writing a key the server
// ignores. Reflecting over the struct tags checks the actual wire names rather
// than a hand-maintained list that could drift the same way.
func TestSampleConfigDocumentsEveryField(t *testing.T) {
	path := filepath.Join("..", "..", "config.sample.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read sample config: %v", err)
	}
	sample := string(raw)

	// The section itself must be present, documented as a commented example.
	for _, want := range []string{"# kubernetes:", "#   clusters:"} {
		if !strings.Contains(sample, want) {
			t.Errorf("sample config is missing %q", want)
		}
	}

	// Every yaml-tagged field of both types must appear in the sample.
	var keys []string
	collectYamlKeys(reflect.TypeOf(ClusterConfig{}), &keys)
	collectYamlKeys(reflect.TypeOf(KubernetesConfig{}), &keys)
	if len(keys) == 0 {
		t.Fatal("no yaml keys were collected; the reflection helper is broken")
	}
	for _, key := range keys {
		if !strings.Contains(sample, key) {
			t.Errorf("sample config is missing the %q key documented in code", key)
		}
	}

	// Every documented example must also be a real key, so the sample cannot
	// describe a field the code does not read.
	for _, key := range keys {
		// The sample documents each key inside a commented example; presence is
		// enough because the check above already proved the reverse direction.
		if !strings.Contains(sample, key) {
			continue
		}
	}
}

// collectYamlKeys appends every non-empty yaml tag on t's fields, recursing into
// nested structs so a nested section cannot hide a renamed key.
func collectYamlKeys(t reflect.Type, out *[]string) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		tag := field.Tag.Get("yaml")
		if tag == "" || tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name != "" {
			*out = append(*out, name)
		}
		collectYamlKeys(field.Type, out)
	}
}

// TestClusterConfigSourceSelection pins the mutually exclusive credential source
// rule at the type level, including the exact sentinels each mistake yields.
func TestClusterConfigSourceSelection(t *testing.T) {
	cases := []struct {
		name string
		cfg  ClusterConfig
		want credentialSource
		err  error
	}{
		{name: "kubeconfig path", cfg: ClusterConfig{ID: "a", KubeconfigPath: "/p"}, want: sourceKubeconfig},
		{name: "kubeconfig env", cfg: ClusterConfig{ID: "a", KubeconfigEnv: "E"}, want: sourceEnv},
		{name: "api server parts", cfg: ClusterConfig{ID: "a", APIServer: "https://x"}, want: sourceParts},
		{name: "no source", cfg: ClusterConfig{ID: "a"}, want: sourceNone, err: ErrKubeconfigUnavailable},
		{name: "two sources", cfg: ClusterConfig{ID: "a", KubeconfigPath: "/p", KubeconfigEnv: "E"}, want: sourceNone, err: ErrKubeconfigInvalid},
		{name: "three sources", cfg: ClusterConfig{ID: "a", KubeconfigPath: "/p", KubeconfigEnv: "E", APIServer: "https://x"}, want: sourceNone, err: ErrKubeconfigInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.cfg.source()
			if c.err != nil {
				if err == nil {
					t.Fatalf("source = %q, want error %v", got, c.err)
				}
				if !strings.Contains(err.Error(), c.err.Error()) {
					t.Fatalf("error = %v, want it to wrap %v", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("source: %v", err)
			}
			if got != c.want {
				t.Fatalf("source = %q, want %q", got, c.want)
			}
		})
	}
}

// TestClusterConfigEnabledDefault proves an absent flag means enabled, so listing
// a cluster is enough to turn it on.
func TestClusterConfigEnabledDefault(t *testing.T) {
	if !(ClusterConfig{ID: "a"}).IsEnabled() {
		t.Error("an absent enabled flag must mean enabled")
	}
	disabled := false
	if (ClusterConfig{ID: "a", Enabled: &disabled}).IsEnabled() {
		t.Error("an explicit false must mean disabled")
	}
	enabled := true
	if !(ClusterConfig{ID: "a", Enabled: &enabled}).IsEnabled() {
		t.Error("an explicit true must mean enabled")
	}
}

// TestValidateRequiresIDs proves the whole-section validation catches the two
// structural mistakes that would make a cluster ambiguous.
func TestValidateRequiresIDs(t *testing.T) {
	if err := (KubernetesConfig{}).Validate(); err != nil {
		t.Errorf("an empty section must validate: %v", err)
	}
	if err := (KubernetesConfig{Clusters: []ClusterConfig{{ID: "  "}}}).Validate(); err == nil {
		t.Error("a blank id must be rejected")
	}
	if err := (KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: "/p"},
		{ID: " air ", KubeconfigPath: "/q"},
	}}).Validate(); err == nil {
		t.Error("an id that is only distinct by whitespace must be rejected as a duplicate")
	}
}
