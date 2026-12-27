package mavericks_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestSetupNamesTheReleaseOfEverySignatureCheck: signed IMAGE RELEASE accepts
// only the signature made at that release's tag, and setup.sh runs under
// set -u, so a call without the release stops the script where it stands
// (2026.12.27.1: ./setup.sh check stopped at its Versions section). Local
// guide runs use images built here, which never reach the call, so this is
// the check that holds it before a release.
func TestSetupNamesTheReleaseOfEverySignatureCheck(t *testing.T) {
	b, err := os.ReadFile("deploy/compose/setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`(?:^|[\s!;(])signed\s+("[^"]*"|\S+)(?:\s+("[^"]*"|\S+))?`)
	n := 0
	for i, line := range strings.Split(string(b), "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "signed()") {
			continue
		}
		for _, m := range call.FindAllStringSubmatch(line, -1) {
			n++
			if m[2] == "" || m[2] == ";" || m[2] == "then" || m[2] == "&&" || m[2] == "||" {
				t.Errorf("setup.sh:%d calls signed without the release: %s", i+1, l)
			}
		}
	}
	if n < 2 {
		t.Fatalf("found %d calls of signed in setup.sh; expected the install check and ./setup.sh check", n)
	}
}
