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
	// The documented total is asserted so a new test file cannot be added without
	// appearing in the inventory.
	if !strings.Contains(doc, "共 184 个测试函数") {
		t.Error("the inventory no longer states the documented total (184)")
	}
	if total != 184 {
		t.Errorf("inventory sums to %d tests, but the documented total is 184", total)
	}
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
