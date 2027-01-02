package mavericks_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// sowRequirements are the requirements of the AI Advisor and Forecasting
// Engine statement of work (docs/ADVISOR_FORECASTING_PLAN.md, section 9).
var sowRequirements = strings.Fields(`
	ACT-01 ACT-02 ACT-03 ACT-04 AUT-01 AUT-02 AUT-03 CTX-01 CTX-02 CTX-03 CTX-04
	DEP-01 DEP-02 DEP-03 DEP-04 DEV-01 EXT-01 EXT-02 FCT-01 FCT-02 FCT-03 FCT-04
	INT-01 INT-02 LIB-01 LIB-02 LIB-03 MAN-01 MAN-02 MAN-03 MEM-01 MEM-02 OPS-01
	PLN-01 PLN-02 PLN-03 PLN-04 PLN-05 QAL-01 ROL-01 ROL-02 ROL-03 RUN-01 SEC-01
	SEC-02 SEC-03 TRG-01 TRG-02 UX-01 UX-02 UX-03 UX-04`)

// Every requirement has at least one test that says it covers it, in a
// comment line right above the test: "// Requirements: FCT-01, FCT-02" in Go,
// "# Requirements: …" in the forecasting engine's Python tests. A test
// removed or renamed without its line taking another test along leaves its
// requirement uncovered, and this fails. Each named requirement must exist.
func TestEveryRequirementHasATest(t *testing.T) {
	marker := regexp.MustCompile(`(?m)^\s*(?://|#) Requirements: ((?:[A-Z]{2,3}-0\d(?:, )?)+)\s*\n\s*(?:func (Test\w+)|def (test_\w+))\(`)
	known := map[string]bool{}
	for _, r := range sowRequirements {
		known[r] = true
	}
	covered := map[string][]string{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(path, "_test.go") && !(strings.HasPrefix(path, filepath.Join("forecasting", "tests")) && strings.HasSuffix(path, ".py")) {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range marker.FindAllStringSubmatch(string(raw), -1) {
			test := m[2] + m[3]
			for _, id := range strings.Split(m[1], ", ") {
				if !known[id] {
					t.Errorf("%s: %s names %s, which is not a requirement", path, test, id)
				}
				covered[id] = append(covered[id], test)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	for _, r := range sowRequirements {
		if len(covered[r]) == 0 {
			missing = append(missing, r)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("no test says it covers %s", strings.Join(missing, ", "))
	}
	if len(sowRequirements) != 52 {
		t.Errorf("%d requirements listed, the statement of work has 52", len(sowRequirements))
	}
}
