package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mavericks-engine/mavericks/internal/buildinfo"
)

// UpdateCheck asks which release is the newest, when the operator turned it
// on (UPDATE_CHECK=true). It is one plain GET at most once a day, with
// nothing that tells this installation apart: GitHub sees only the server's
// address. Off (nil), a person compares, and the Security check asks them to.
type UpdateCheck struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu    sync.Mutex
	asked time.Time
	last  publishedRelease
	err   error
}

// publishedRelease is what the newest release says about itself.
type publishedRelease struct {
	Name, URL string
	// SecuritySince is the newest release with security fixes, from the
	// marker its notes carry (see docs/SECURITY.md).
	SecuritySince string
}

const (
	updateEvery      = 24 * time.Hour
	updateRetryAfter = time.Hour // after a failure
)

// securityMarker is the line a release's notes carry, unseen on the page:
// <!-- security-fixes: 2026.12.25 -->, the newest release that fixes
// security problems. Only the newest release stays published, so it names
// the last one with fixes, which may be older than itself.
var securityMarker = regexp.MustCompile(`<!--\s*security-fixes:\s*([0-9][0-9.]*[0-9])\s*-->`)

// NewUpdateCheck asks url (buildinfo.LatestReleaseAPI when ""); nil when on
// is false.
func NewUpdateCheck(on bool, url string) *UpdateCheck {
	if !on {
		return nil
	}
	if url = strings.TrimSpace(url); url == "" {
		url = buildinfo.LatestReleaseAPI
	}
	return &UpdateCheck{url: url, client: &http.Client{Timeout: 15 * time.Second}, now: time.Now}
}

// Latest is the newest release as last asked, and when; it asks again once
// the answer is a day old, or an hour after a failure.
func (u *UpdateCheck) Latest(ctx context.Context) (publishedRelease, time.Time, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	wait := updateEvery
	if u.err != nil {
		wait = updateRetryAfter
	}
	if !u.asked.IsZero() && now.Sub(u.asked) < wait {
		return u.last, u.asked, u.err
	}
	rel, err := u.ask(ctx)
	u.asked, u.err = now, err
	if err == nil {
		u.last = rel
	}
	return u.last, u.asked, u.err
}

func (u *UpdateCheck) ask(ctx context.Context) (publishedRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.url, nil)
	if err != nil {
		return publishedRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "maverickbuilds-update-check")
	resp, err := u.client.Do(req)
	if err != nil {
		return publishedRelease{}, fmt.Errorf("asking %s: %w", req.URL.Host, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return publishedRelease{}, fmt.Errorf("%s answered %s", req.URL.Host, resp.Status)
	}
	var body struct {
		Tag        string `json:"tag_name"`
		Notes      string `json:"body"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	// Nothing of the answer reaches the page as it came: the names are
	// rebuilt from their numbers, the page's address is made here, and a
	// broken answer is described, not quoted.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return publishedRelease{}, fmt.Errorf("%s answered something that is not a release", req.URL.Host)
	}
	name, ok := buildinfo.Canonical(body.Tag)
	if body.Draft || body.Prerelease || !ok {
		return publishedRelease{}, fmt.Errorf("%s did not name a published release", req.URL.Host)
	}
	rel := publishedRelease{Name: name, URL: buildinfo.ReleasePage(name)}
	if m := securityMarker.FindStringSubmatch(body.Notes); m != nil {
		rel.SecuritySince, _ = buildinfo.Canonical(m[1])
	}
	return rel, nil
}
