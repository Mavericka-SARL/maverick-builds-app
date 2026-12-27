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

	mu     sync.Mutex
	asked  time.Time
	last   publishedRelease
	err    error
	asking bool // Known has a question on its way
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

// Known is the newest release as last learned, without waiting for an
// answer: what /api/me shows on every page. A gateway that has not asked yet,
// or whose answer is a day old, asks in the background, past the end of the
// request that noticed; the next page has it.
func (u *UpdateCheck) Known(ctx context.Context) (publishedRelease, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	stale := u.asked.IsZero() || u.now().Sub(u.asked) >= updateEvery || (u.err != nil && u.now().Sub(u.asked) >= updateRetryAfter)
	if stale && !u.asking {
		u.asking = true
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, _, _ = u.Latest(ctx)
			u.mu.Lock()
			u.asking = false
			u.mu.Unlock()
		}()
	}
	return u.last, u.last.Name != ""
}

// securityUpdate is what the console's red banner says to a platform
// administrator: the installation lacks security fixes (docs/SECURITY.md).
type securityUpdate struct {
	Running string `json:"running"`
	// FixedIn is the newest release with security fixes; Newest the newest.
	FixedIn string `json:"fixed_in"`
	Newest  string `json:"newest"`
	URL     string `json:"url"`
}

// securityUpdateFor is the banner of an installation running running, nil
// when it has every security fix that latest knows of.
func securityUpdateFor(running string, latest publishedRelease) *securityUpdate {
	if !buildinfo.IsRelease(running) || latest.SecuritySince == "" || buildinfo.Compare(running, latest.SecuritySince) >= 0 {
		return nil
	}
	url := latest.URL
	if url == "" {
		url = buildinfo.ReleasesPage
	}
	return &securityUpdate{Running: running, FixedIn: latest.SecuritySince, Newest: latest.Name, URL: url}
}

// securityUpdateNotice is the banner for this gateway, when the operator
// turned the update check on.
func (h *handler) securityUpdateNotice(ctx context.Context, act *actor) *securityUpdate {
	if h.updates == nil || !act.hasRole("platform_admin") || !buildinfo.IsRelease(buildinfo.Version) {
		return nil
	}
	latest, ok := h.updates.Known(ctx)
	if !ok {
		return nil
	}
	return securityUpdateFor(buildinfo.Version, latest)
}
