package k8s

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The documentation traceability guard.
//
// docs/kubernetes-multi-cluster.md is the operator-facing contract: it names the
// tests that cover each acceptance requirement and lists how many tests live in
// each file. A doc that cites a test which no longer exists, or a count that drifted,
// sends a reviewer to the wrong place and quietly erodes trust in the whole matrix.
// These tests make that impossible to merge.

const (
	docPath      = "../../docs/kubernetes-multi-cluster.md"
	repoRootPath = "../.."
	internalGlob = "internal"
	// (?m) is required: Go's regexp has no separate multiline flag, so without it
	// ^ matches only the start of the file and every per-file count would be zero.
	testFuncRegex = `(?m)^func (Test[A-Za-z0-9_]+)\(`
	docTestRegex  = "`(Test[A-Za-z0-9_]+)`"
	// The inventory table row shape: | `path` | N | description |
	docRowRegex = `\| ` + "`" + `([^` + "`" + `]+_test\.go)` + "`" + ` \| (\d+) \|`
)

// readDoc returns the Kubernetes documentation, failing the test if it is absent.
func readDoc(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	return string(content)
}

// repoTests returns every test function name defined under internal/.
func repoTests(t *testing.T) map[string]string {
	t.Helper()
	found := make(map[string]string)
	pattern := regexp.MustCompile(testFuncRegex)
	err := filepath.Walk(filepath.Join(repoRootPath, internalGlob), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, match := range pattern.FindAllStringSubmatch(string(content), -1) {
			found[match[1]] = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	if len(found) == 0 {
		t.Fatal("found no tests under internal/, so this guard would be vacuous")
	}
	return found
}

// TestDocCitesOnlyExistingTests proves every test named in the documentation exists.
//
// A cited test that was renamed or deleted is the failure mode that makes a
// traceability matrix actively misleading, because the reviewer looks for evidence
// that is not there and has no way to tell "removed" from "never written".
func TestDocCitesOnlyExistingTests(t *testing.T) {
	doc := readDoc(t)
	existing := repoTests(t)

	cited := regexp.MustCompile(docTestRegex).FindAllStringSubmatch(doc, -1)
	if len(cited) == 0 {
		t.Fatal("the documentation cites no tests, so the matrix is empty")
	}
	seen := make(map[string]bool)
	for _, match := range cited {
		name := match[1]
		if seen[name] {
			continue
		}
		seen[name] = true
		if _, ok := existing[name]; !ok {
			t.Errorf("documentation cites %q, which no longer exists", name)
		}
	}
	t.Logf("verified %d distinct cited tests against %d existing", len(seen), len(existing))
}

// TestDocTestInventoryCountsAreAccurate proves the per-file counts in the
// documentation match the files.
//
// The counts are what tells a reviewer how much evidence backs a section; a stale
// number is a small lie that is hard to notice and easy to avoid asserting.
func TestDocTestInventoryCountsAreAccurate(t *testing.T) {
	doc := readDoc(t)
	rows := regexp.MustCompile(docRowRegex).FindAllStringSubmatch(doc, -1)
	if len(rows) == 0 {
		t.Fatal("the documentation has no test inventory table")
	}

	pattern := regexp.MustCompile(testFuncRegex)
	total := 0
	for _, row := range rows {
		relPath, claimedText := row[1], row[2]
		claimed, err := strconv.Atoi(claimedText)
		if err != nil {
			t.Errorf("row %q has a non-numeric count %q", relPath, claimedText)
			continue
		}
		full := filepath.Join(repoRootPath, relPath)
		content, readErr := os.ReadFile(full)
		if readErr != nil {
			t.Errorf("inventory names %q, which does not exist: %v", relPath, readErr)
			continue
		}
		actual := len(pattern.FindAllStringSubmatch(string(content), -1))
		if actual != claimed {
			t.Errorf("%s: documentation says %d tests, file has %d", relPath, claimed, actual)
		}
		total += actual
	}
	// The documented total must match the inventory. It is parsed out of the prose
	// rather than hardcoded here: a literal in the test means every added test
	// requires editing two places, and the failure message ("the documented total is
	// 184") becomes wrong the moment the doc is updated.
	stated := documentedTotalRegex.FindStringSubmatch(doc)
	if stated == nil {
		t.Fatal("the inventory does not state a total (expected a phrase like \"共 205 个测试函数\")")
	}
	statedTotal, err := strconv.Atoi(stated[1])
	if err != nil {
		t.Fatalf("the stated total %q is not a number: %v", stated[1], err)
	}
	if total != statedTotal {
		t.Errorf("inventory sums to %d tests, but the documented total is %d", total, statedTotal)
	}
	// The two places the total appears must agree with each other.
	if len(statedTotals(doc)) != 1 {
		t.Errorf("the documented total is stated %d times; it must appear exactly once so it cannot drift", len(statedTotals(doc)))
	}
}

// documentedTotalRegex matches the stated inventory total.
var documentedTotalRegex = regexp.MustCompile(`共 (\d+) 个测试函数`)

// statedTotals returns every stated total in the document.
func statedTotals(doc string) []string {
	matches := documentedTotalRegex.FindAllStringSubmatch(doc, -1)
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		out = append(out, match[1])
	}
	return out
}

// TestDocCoversEveryKubernetesTestFile proves the inventory lists every test file
// in the Kubernetes packages.
//
// Without this, a new test file is simply invisible to the reader, and the matrix
// looks complete while covering less than it claims.
func TestDocCoversEveryKubernetesTestFile(t *testing.T) {
	doc := readDoc(t)

	listed := make(map[string]bool)
	for _, row := range regexp.MustCompile(docRowRegex).FindAllStringSubmatch(doc, -1) {
		listed[row[1]] = true
	}

	// The packages that make up this feature. Support files (fixtures, fake
	// clusters) hold no tests of their own, so they are allowed to be absent.
	packages := []string{
		"internal/k8s",
		"internal/connectapi",
		"internal/mcpserver",
	}
	pattern := regexp.MustCompile(testFuncRegex)
	checked := 0
	for _, pkg := range packages {
		entries, err := os.ReadDir(filepath.Join(repoRootPath, pkg))
		if err != nil {
			t.Fatalf("read %s: %v", pkg, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
				continue
			}
			// Only files that actually contain tests need to be listed; a support
			// file is described by the fixture row instead.
			content, readErr := os.ReadFile(filepath.Join(repoRootPath, pkg, name))
			if readErr != nil {
				t.Fatalf("read %s/%s: %v", pkg, name, readErr)
			}
			if len(pattern.FindAllStringSubmatch(string(content), -1)) == 0 {
				continue
			}
			rel := pkg + "/" + name
			// Only the Kubernetes-specific files in the other packages are in scope;
			// connectapi and mcpserver also hold unrelated feature tests.
			if pkg != "internal/k8s" && !strings.Contains(name, "kubernetes") {
				continue
			}
			checked++
			if !listed[rel] {
				t.Errorf("%s has tests but is missing from the documentation inventory", rel)
			}
		}
	}
	if checked < 10 {
		t.Fatalf("only %d test files were checked, so this guard is likely misconfigured", checked)
	}
}

// TestDocMCPWriteToolsMatchTheSchema is the B6 guard.
//
// The MCP write tools nest their target in a `target` object; the documentation once
// described flat top-level fields, so an operator copying the example got a schema
// validation error. This test reads the documented parameter table and the curl
// example and asserts both describe the nested shape.
func TestDocMCPWriteToolsMatchTheSchema(t *testing.T) {
	doc := readDoc(t)

	// The parameter table must describe target as a nested object.
	if !strings.Contains(doc, "`target`（必填对象）") {
		t.Error("the write-tool table must describe `target` as a required nested object")
	}
	// The four write tools must be listed with a target column.
	for _, tool := range []string{
		"k8s_update_workload_image",
		"k8s_scale_workload",
		"k8s_restart_workload",
		"k8s_update_ingress",
	} {
		row := findDocRow(doc, tool)
		if row == "" {
			t.Errorf("the write-tool table has no row for %s", tool)
			continue
		}
		if !strings.Contains(row, "resource_version") {
			t.Errorf("the %s row must name resource_version", tool)
		}
	}

	// The curl example must nest the target rather than listing flat fields.
	example := extractJSONRPCCall(doc, "k8s_update_workload_image")
	if example == "" {
		t.Fatal("the documentation has no k8s_update_workload_image JSON-RPC example")
	}
	if !strings.Contains(example, `"target"`) {
		t.Error("the write example must nest its arguments under \"target\"")
	}
	// A flat top-level cluster_id inside the arguments is the specific mistake.
	if regexp.MustCompile(`"arguments"\s*:\s*\{\s*"cluster_id"`).MatchString(example) {
		t.Error("the write example passes cluster_id at the top level; the schema requires it inside target")
	}
}

// findDocRow returns the table row that starts with the given tool name.
func findDocRow(doc, tool string) string {
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "| `"+tool+"`") {
			return trimmed
		}
	}
	return ""
}

// extractJSONRPCCall returns the single JSON-RPC call for a tool.
//
// The slice starts at the `"name":"<tool>"` occurrence and ends at the next `}}`
// that closes the arguments object, NOT at the enclosing code block. A code block
// can hold several calls (the write example shows a read followed by the write), and
// widening to the block would make an assertion about the write see the read's
// arguments too — which is a bug in the test, not in the documentation.
func extractJSONRPCCall(doc, tool string) string {
	index := strings.Index(doc, `"name":"`+tool+`"`)
	if index < 0 {
		return ""
	}
	rest := doc[index:]
	// The call ends where the arguments object closes.
	if end := strings.Index(rest, "}}"); end >= 0 {
		return rest[:end+2]
	}
	return rest
}
