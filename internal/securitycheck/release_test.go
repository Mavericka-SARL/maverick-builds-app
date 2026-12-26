package securitycheck

import (
	"errors"
	"strings"
	"testing"
)

func TestReleases(t *testing.T) {
	on := func(running, latest, since string) Release {
		return Release{Running: running, CheckOn: true, Latest: latest, LatestURL: "https://example.test/r/" + latest,
			SecuritySince: since, Asked: now, Postgres: "16.6", PostgresMajor: 16, Page: "https://example.test/r"}
	}
	want(t, Releases(on("2026.12.24", "2026.12.24", "2026.12.20"), nil, now), Passed, "newest release", "PostgreSQL 16.6")
	c := Releases(on("2026.12.20", "2026.12.24", "2026.12.18.2"), nil, now)
	want(t, c, Attention, "2026.12.24 is out", "./setup.sh upgrade")
	if c.URL != "https://example.test/r/2026.12.24" || c.URLText == "" {
		t.Errorf("an older release leads to what changed, got %q %q", c.URL, c.URLText)
	}
	// The newest release names an older one with fixes this one lacks.
	want(t, Releases(on("2026.12.20", "2026.12.24", "2026.12.22"), nil, now), Failed, "release 2026.12.22 fixes security problems in it", "The newest release is 2026.12.24")
	want(t, Releases(on("2026.12.22", "2026.12.24", "2026.12.22"), nil, now), Attention)
	if c := Releases(on("2026.12.20", "2026.12.24", "2026.12.24"), nil, now); c.Status != Failed || strings.Contains(c.Found, "newest release is") {
		t.Errorf("the newest release fixes it: %s %q", c.Status, c.Found)
	}
	// A database older than the release's.
	old := on("2026.12.24", "2026.12.24", "")
	old.Postgres, old.PostgresMajor = "14.12", 14
	want(t, Releases(old, nil, now), Attention, "older than PostgreSQL 16")
	// Asking failed.
	broken := Release{Running: "2026.12.24", CheckOn: true, Err: errors.New("asking api.github.com: timeout"), Page: "https://example.test/r"}
	want(t, Releases(broken, nil, now), Attention, "could not be asked", "UPDATE_CHECK=false")
	// Off: a person compares, for 30 days.
	off := Release{Running: "2026.12.24", Page: "https://example.test/r"}
	c = Releases(off, nil, now)
	want(t, c, Confirm, "update check is off", "UPDATE_CHECK=true")
	if c.ConfirmDays != UpdateConfirmDays || c.URL != "https://example.test/r" {
		t.Errorf("off: confirm %d days, url %q", c.ConfirmDays, c.URL)
	}
	want(t, Releases(off, &Confirmation{By: "Anna Berg", On: "2026-12-10", Expires: now.AddDate(0, 0, 22)}, now), Passed, "Anna Berg")
	want(t, Releases(off, &Confirmation{By: "Anna Berg", On: "2026-11-01", Expires: now.AddDate(0, 0, -17)}, now), Confirm, "too long ago")
	// Not a release: nothing to compare.
	want(t, Releases(Release{Running: "main-81a17708c0ffee0123456789abcdef0123456789", CheckOn: true}, nil, now), NotApplicable, "main at commit 81a17708c0ff")
	want(t, Releases(Release{Running: "dev"}, nil, now), NotApplicable, "without a release name")
}
