package mavericks_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Documentation gates, run by the ordinary `go test ./...` job rather than a
// separate CI stage.
//
// Two failure modes this repository actually hit: docs that mixed "what the
// system does" with "what we intend it to do", leaving a reader unable to
// tell which sentences to trust; and links to files that had been moved or
// renamed, which nothing noticed because prose isn't compiled.

var (
	classificationRE = regexp.MustCompile(`(?m)^> \*\*Classification:\*\* (Current|Target|Historical)\b`)
	// [text](target) — skipping images (![...]) is unnecessary here since the
	// same existence check applies to them.
	linkRE = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)
)

// markdownFiles returns every tracked doc, excluding vendored trees.
func markdownFiles(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case "node_modules", ".git", "dist", "bin", "test-results":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".md") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return out
}

// TestDocsDeclareClassification requires every document to say whether it
// describes the system as it is (Current), as it is intended to become
// (Target), or as it once was (Historical). Without it, a specification and a
// reference read identically, and a reader has no way to know which is which.
func TestDocsDeclareClassification(t *testing.T) {
	// A public snapshot carries only documents that describe the system as it
	// is, so the export drops the banner; it has no public-exclude.txt either.
	if _, err := os.Stat(filepath.Join("scripts", "public-exclude.txt")); os.IsNotExist(err) {
		t.Skip("public snapshot: every document is current and carries no banner")
	}
	for _, path := range markdownFiles(t) {
		// The design-system doc lives with the components it documents and is
		// maintained alongside them; it isn't part of the top-level set.
		if strings.HasPrefix(path, "web/") {
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !classificationRE.Match(body) {
			t.Errorf(`%s has no classification.
	Add a line near the title, e.g.
	> **Classification:** Current — what this describes.
	Use Current (as built), Target (as intended), or Historical (a past record).`, path)
		}
	}
}

// TestDocsLinksResolve checks that relative links point at files that exist.
// External URLs and in-page anchors are out of scope — this catches the
// renames and moves that silently rot a docs set.
func TestDocsLinksResolve(t *testing.T) {
	for _, path := range markdownFiles(t) {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, m := range linkRE.FindAllStringSubmatch(string(body), -1) {
			target := strings.TrimSpace(m[1])
			switch {
			case target == "",
				strings.HasPrefix(target, "#"),
				strings.HasPrefix(target, "http://"),
				strings.HasPrefix(target, "https://"),
				strings.HasPrefix(target, "mailto:"):
				continue
			}
			// Drop any anchor or title suffix: (path#section "title")
			if i := strings.IndexAny(target, "#"); i >= 0 {
				target = target[:i]
			}
			if i := strings.Index(target, " "); i >= 0 {
				target = target[:i]
			}
			if target == "" {
				continue
			}
			resolved := filepath.Join(filepath.Dir(path), target)
			if strings.HasPrefix(target, "/") {
				resolved = strings.TrimPrefix(target, "/")
			}
			if _, err := os.Stat(resolved); err != nil {
				t.Errorf("%s links to %q, which does not exist (resolved to %s)", path, m[1], resolved)
			}
		}
	}
}

// The manuals' manual.html is generated (build.sh concatenates parts/*.html)
// and ships inside the web image at /docs/<manual>/manual.html, so an edit to
// a part that nobody rebuilt would reach every deployment as the old text.
func TestManualsMatchTheirParts(t *testing.T) {
	for _, dir := range []string{"docs/formulas-manual", "docs/developer-manual"} {
		parts, err := filepath.Glob(filepath.Join(dir, "parts", "*.html"))
		if err != nil || len(parts) == 0 {
			t.Fatalf("%s: no parts (%v)", dir, err)
		}
		var want strings.Builder
		for _, p := range parts { // Glob sorts, as the shell's parts/*.html does
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			want.Write(b)
		}
		got, err := os.ReadFile(filepath.Join(dir, "manual.html"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want.String() {
			t.Errorf("%s/manual.html is not parts/*.html concatenated; run bash %s/build.sh", dir, dir)
		}
	}
}

// A manual's contents, sidebar and function index jump within the page; a
// link whose anchor was renamed or never written would scroll nowhere.
func TestManualLinksWithinThePageResolve(t *testing.T) {
	for _, path := range []string{"docs/formulas-manual/manual.html", "docs/developer-manual/manual.html"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		ids := map[string]bool{}
		for _, m := range regexp.MustCompile(` id="([^"]+)"`).FindAllStringSubmatch(string(raw), -1) {
			if ids[m[1]] {
				t.Errorf("%s: id %q is used twice", path, m[1])
			}
			ids[m[1]] = true
		}
		for _, m := range regexp.MustCompile(`href="#([^"]+)"`).FindAllStringSubmatch(string(raw), -1) {
			if !ids[m[1]] {
				t.Errorf("%s: a link to #%s, which nothing on the page is", path, m[1])
			}
		}
	}
}

// Whoever installs follows the README or the guide, and runs what .env and the
// release file name. On 2026-12-19 the README still checked out a release of
// November while everything else had moved on: a newcomer got an old platform
// with known holes, from instructions that worked.
func TestInstallInstructionsNameOneRelease(t *testing.T) {
	const tag = `(2\d{3}\.\d{2}\.\d{2}(?:\.\d+)?)`
	found := map[string][]string{}
	for path, pattern := range map[string]string{
		"README.md":                                 `(?m)^git checkout ` + tag,
		"docs/SELF_HOSTING.md":                      `(?m)(?:^git checkout |MAVERICKS_RELEASE=|# e\.g\. )` + tag,
		"deploy/compose/.env.example":               `(?m)^MAVERICKS_RELEASE=` + tag,
		"deploy/compose/docker-compose.release.yml": `MAVERICKS_RELEASE(?:=|:-)` + tag,
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		all := regexp.MustCompile(pattern).FindAllStringSubmatch(string(raw), -1)
		if len(all) == 0 {
			t.Errorf("%s names no release any more: change this test with it", path)
		}
		for _, m := range all {
			found[m[1]] = append(found[m[1]], path)
		}
	}
	if len(found) > 1 {
		t.Errorf("the install instructions name different releases: %v", found)
	}
}

// A new installation starts with Keycloak's admin console closed to the
// network, on Compose and in the Kubernetes examples: whoever gets in there can
// change every account. Opening it is the installation's own decision.
// scripts/test-self-hosting.sh tries it on a running installation.
func TestNewInstallationsCloseTheAdminConsole(t *testing.T) {
	for path, want := range map[string]string{
		"deploy/compose/.env.example":                             `(?m)^KEYCLOAK_ADMIN_FROM=127\.0\.0\.1$`,
		"deploy/compose/docker-compose.yml":                       `"127\.0\.0\.1:18443:18443"`,
		"deploy/k8s/overlays/prod.example/kustomization.yaml":     `(?m)^  - keycloak-admin\.yaml`,
		"deploy/k8s/overlays/prod.example/keycloak-admin.yaml":    `sourceRange:\n      - 127\.0\.0\.1/32\n---`,
		"deploy/k8s/overlays/staging.example/kustomization.yaml":  `(?m)^  - keycloak-admin\.yaml`,
		"deploy/k8s/overlays/staging.example/keycloak-admin.yaml": `sourceRange:\n      - 127\.0\.0\.1/32\n---`,
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(want).Match(raw) {
			t.Errorf("%s no longer closes Keycloak's admin console: %s not found", path, want)
		}
	}
}
