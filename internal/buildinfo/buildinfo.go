// Package buildinfo is what a binary knows about the build it came from: the
// release it belongs to, and what that release is tested with.
package buildinfo

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Version is the release this binary was built for ("2026.12.24"), or for a
// build of a branch "<branch>-<commit>" ("main-1a2b3c4d…"); "dev" when the
// build did not say. The image build sets it:
//
//	go build -ldflags "-X github.com/mavericks-engine/mavericks/internal/buildinfo.Version=2026.12.24"
var Version = "dev"

// TestedPostgresMajor is the PostgreSQL major version a release runs on in
// its own images. A test keeps it equal to deploy/docker/postgres-walg.
const TestedPostgresMajor = 16

// release is a release's name: the day it was made, and a number when more
// than one was made that day.
var release = regexp.MustCompile(`^[0-9]{4}\.[0-9]{2}\.[0-9]{2}(\.[0-9]+)?$`)

// IsRelease says whether v names a release.
func IsRelease(v string) bool { return release.MatchString(v) }

// Canonical is v rebuilt from its numbers when it names a release, so a name
// read from elsewhere carries none of its original bytes; ok is false when it
// does not name one.
func Canonical(v string) (string, bool) {
	if !IsRelease(v) {
		return "", false
	}
	parts := strings.Split(v, ".")
	n := make([]int, len(parts))
	for i, p := range parts {
		n[i], _ = strconv.Atoi(p)
	}
	out := fmt.Sprintf("%04d.%02d.%02d", n[0], n[1], n[2])
	if len(n) == 4 {
		out += fmt.Sprintf(".%d", n[3])
	}
	return out, true
}

// ReleasePage is the page of one release.
func ReleasePage(name string) string { return ReleasesPage + "/tag/" + name }

// Describe is Version for a person: the release, or the branch and commit.
func Describe(v string) string {
	switch {
	case IsRelease(v):
		return v
	case v == "" || v == "dev":
		return "a build without a release name"
	}
	if i := strings.LastIndexByte(v, '-'); i > 0 && len(v)-i-1 >= 12 {
		return v[:i] + " at commit " + v[i+1:i+13]
	}
	return v
}

// Compare orders two release names: -1 when a is older than b, 0 when they
// are the same, 1 when a is newer. 2026.12.24 is older than 2026.12.24.1.
func Compare(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
	}
	return 0
}

// Repository is where releases are published, on GitHub.
const Repository = "Mavericka-SARL/maverick-builds-app"

// ReleasesPage lists the releases, for a person.
const ReleasesPage = "https://github.com/" + Repository + "/releases"

// LatestReleaseAPI answers with the newest published release.
const LatestReleaseAPI = "https://api.github.com/repos/" + Repository + "/releases/latest"
