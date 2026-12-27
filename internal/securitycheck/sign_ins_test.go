package securitycheck

import (
	"strings"
	"testing"
	"time"
)

func TestSignInRecords(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	tp := func(d time.Duration) *time.Time { x := t0.Add(d); return &x }
	for _, tc := range []struct {
		name   string
		c      SignInCopy
		status Status
		found  string
	}{
		{"no sign-in service", SignInCopy{}, NotApplicable, "no sign-in service"},
		{"not allowed to read", SignInCopy{Realm: true, ReadError: "403 Forbidden"}, Failed, "cannot read"},
		{"no copy yet", SignInCopy{Realm: true}, Attention, "has not copied"},
		{"up to date", SignInCopy{Realm: true, ReadAt: t0, Copied: tp(-30 * time.Second), Newest: tp(0)}, Passed, "up to date"},
		{"nothing recorded", SignInCopy{Realm: true, ReadAt: t0}, Passed, "up to date"},
		{"none copied yet", SignInCopy{Realm: true, ReadAt: t0, Newest: tp(0)}, Attention, "none has been copied"},
		{"stopped at its limit", SignInCopy{Realm: true, ReadAt: t0, Behind: true, Copied: tp(-2 * time.Minute), Newest: tp(0)}, Attention, "2 minutes behind"},
		{"late", SignInCopy{Realm: true, ReadAt: t0, Copied: tp(-20 * time.Minute), Newest: tp(0)}, Attention, "20 minutes behind"},
		{"very late", SignInCopy{Realm: true, ReadAt: t0, Copied: tp(-3 * time.Hour), Newest: tp(0)}, Failed, "3 hours behind"},
	} {
		c := SignInRecords(tc.c)
		if c.Status != tc.status || !strings.Contains(c.Found, tc.found) {
			t.Errorf("%s: %s %q, want %s with %q", tc.name, c.Status, c.Found, tc.status, tc.found)
		}
		if c.Items == nil {
			t.Errorf("%s: items must be a list, not null", tc.name)
		}
	}
}
