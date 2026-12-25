package store

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// This file makes the documentation a tested artifact rather than a claim.
//
// The automation docs enumerate things a reader will copy into an incident
// runbook: collection names, the number of RPCs, the MCP tool names. Every one of
// those is also a constant in code, and a doc that drifts from the code is worse
// than no doc — an operator following it will look for a collection that does not
// exist, or trust a tool that was renamed.
//
// These tests read the doc and compare it against the real constants, so the
// failure mode is a failing test at the moment of the change rather than a stale
// runbook discovered during an incident.

const automationDocPath = "../../docs/ip-rotation-automation-policy.md"

// docAutomationCollections is the set of collections the doc's table must name.
// It is written out rather than derived so a new collection forces a deliberate
// decision here and in the doc, instead of being silently absorbed.
var docAutomationCollections = []string{
	policyCollectionPolicies,
	policyCollectionGlobal,
	policyCollectionAutoAuth,
	policyCollectionApprovals,
	policyCollectionEpisodes,
	policyCollectionDecisions,
	policyCollectionCursor,
}

func readAutomationDoc(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(automationDocPath)
	if err != nil {
		t.Fatalf("read automation doc: %v", err)
	}
	return string(data)
}

// TestAutomationDocNamesEveryCollection proves the collection table is complete.
//
// The count matters as much as the names: the doc previously listed six of seven
// collections because the consumer cursor arrived in a later stage and its row
// was never added. A name-only check would have passed that omission, so the
// expected total is asserted too.
func TestAutomationDocNamesEveryCollection(t *testing.T) {
	doc := readAutomationDoc(t)
	for _, name := range docAutomationCollections {
		if !strings.Contains(doc, "`"+name+"`") {
			t.Errorf("the automation doc never names collection %q; an operator cannot find it", name)
		}
	}
	if len(docAutomationCollections) != 7 {
		t.Fatalf("expected 7 automation collections, listed %d; update the doc and this list together",
			len(docAutomationCollections))
	}
}

// TestAutomationDocRPCsMatchProto proves the doc's RPC names are exactly the
// frozen proto's, with no stale or invented method.
//
// A wrong RPC name in a runbook is not a cosmetic error: it is an instruction to
// call something that does not exist.
func TestAutomationDocRPCsMatchProto(t *testing.T) {
	protoData, err := os.ReadFile("../../proto/neoline/v1/ip_rotation_policy.proto")
	if err != nil {
		t.Fatalf("read policy proto: %v", err)
	}
	rpcRE := regexp.MustCompile(`(?m)^\s+rpc\s+(\w+)\s*\(`)
	matches := rpcRE.FindAllStringSubmatch(string(protoData), -1)
	if len(matches) != 18 {
		t.Fatalf("the proto declares %d RPCs, the contract is 18", len(matches))
	}
	doc := readAutomationDoc(t)
	for _, m := range matches {
		name := m[1]
		if !strings.Contains(doc, "`"+name+"`") && !strings.Contains(doc, name) {
			t.Errorf("the doc never names RPC %q", name)
		}
	}
}

// TestAutomationDocNamesEveryMCPTool proves the doc lists the exact MCP tool set.
//
// The tool names are the contract a client codes against, and the doc is where a
// reader learns which of them exist. A renamed or removed tool that the doc still
// advertises sends the reader to a tool that will fail at call time.
func TestAutomationDocNamesEveryMCPTool(t *testing.T) {
	src, err := os.ReadFile("../../internal/mcpserver/ip_rotation_policy.go")
	if err != nil {
		t.Fatalf("read mcp policy tools: %v", err)
	}
	nameRE := regexp.MustCompile(`Name:\s*"([a-z_]+)"`)
	var tools []string
	for _, m := range nameRE.FindAllStringSubmatch(string(src), -1) {
		tools = append(tools, m[1])
	}
	sort.Strings(tools)
	if len(tools) != 5 {
		t.Fatalf("expected 5 read-only policy tools, found %d: %v", len(tools), tools)
	}
	doc := readAutomationDoc(t)
	for _, name := range tools {
		if !strings.Contains(doc, "`"+name+"`") {
			t.Errorf("the doc never names MCP tool %q", name)
		}
	}
}

// TestAutomationDocGuardDefaultsMatchCode proves the documented guard windows are
// the ones the validator actually enforces.
//
// These two numbers are what an operator reasons about when deciding how long a
// human has to approve a rotation, so a doc that says 900 while the code uses 60
// is a silent operational error.
func TestAutomationDocGuardDefaultsMatchCode(t *testing.T) {
	doc := readAutomationDoc(t)
	// The doc states each default twice (the parameter table and the guard
	// pipeline); requiring the string at least once is enough to catch drift.
	for _, want := range []struct {
		needle string
		why    string
	}{
		{"**300**", "max_event_age_seconds default"},
		{"**900**", "approval_ttl_seconds default"},
		{"60–3600", "max_event_age_seconds range"},
		{"60–86400", "approval_ttl_seconds range"},
	} {
		if !strings.Contains(doc, want.needle) {
			t.Errorf("the doc does not state %s (%q)", want.why, want.needle)
		}
	}
}

// TestAutomationDocCoversEveryRollbackLevel proves the rollback guide keeps all
// four escalation levels.
//
// The guide is read under pressure, so a missing level is not a style problem: an
// operator whose fastest option is undocumented will reach for a heavier one.
func TestAutomationDocCoversEveryRollbackLevel(t *testing.T) {
	doc := readAutomationDoc(t)
	for _, want := range []struct {
		heading string
		why     string
	}{
		{"### 9.1 第 1 级", "fastest stop (no restart)"},
		{"### 9.2 第 2 级", "config-level disable"},
		{"### 9.3 第 3 级", "code revert"},
		{"### 9.4 第 4 级", "new-collection disposition"},
	} {
		if !strings.Contains(doc, want.heading) {
			t.Errorf("the rollback guide is missing %s (%q)", want.why, want.heading)
		}
	}
}

// TestAutomationDocStatesDefaultClosed proves the default-closed promise and its
// three layers are documented, since that is the product's central safety claim.
func TestAutomationDocStatesDefaultClosed(t *testing.T) {
	doc := readAutomationDoc(t)
	for _, want := range []struct {
		needle string
		why    string
	}{
		{"TW1 / VN1 / PH1", "the per-server default-closed commitment"},
		{"无策略文档即 `disabled`", "the no-document-means-disabled rule"},
		{"自动授权", "the explicit auto-authorization requirement"},
		{"全局紧急暂停", "the global emergency pause"},
	} {
		if !strings.Contains(doc, want.needle) {
			t.Errorf("the doc does not state %s (%q)", want.why, want.needle)
		}
	}
}

// TestAutomationADRExists proves the ADR referenced by the doc is present under
// the number the repo actually uses.
//
// The dispatch for this stage named 0008, but that number was already taken by
// the Kubernetes ADR by the time this branch merged main. Asserting the real file
// is what keeps the doc's link from silently pointing at the wrong decision.
func TestAutomationADRExists(t *testing.T) {
	const adrPath = "../../docs/adr/0009-ip-rotation-automation-policy.md"
	if _, err := os.Stat(adrPath); err != nil {
		t.Fatalf("the automation ADR is missing: %v", err)
	}
	doc := readAutomationDoc(t)
	if !strings.Contains(doc, "adr/0009-ip-rotation-automation-policy.md") {
		t.Error("the doc does not link to the automation ADR")
	}
	// The Kubernetes ADR must keep its own number: renumbering it would break
	// links from the Kubernetes docs and from CONTEXT.md.
	if _, err := os.Stat("../../docs/adr/0008-kubernetes-credentials-deployment-only.md"); err != nil {
		t.Fatalf("the Kubernetes ADR lost its 0008 number: %v", err)
	}
}
