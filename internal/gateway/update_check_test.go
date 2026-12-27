package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdateCheck(t *testing.T) {
	var asked atomic.Int32
	answer := `{"tag_name":"2026.12.24","html_url":"https://github.test/r/2026.12.24","body":"## Changes\n<!-- security-fixes: 2026.12.22 -->\nText."}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Header.Get("User-Agent") != "maverickbuilds-update-check" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			t.Errorf("the request tells something about the installation: %v %q", r.Header, r.URL.RawQuery)
		}
		if answer == "" {
			http.Error(w, "rate limited", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()

	if NewUpdateCheck(false, srv.URL) != nil {
		t.Fatal("off is nil")
	}
	clock := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	u := NewUpdateCheck(true, srv.URL)
	u.now = func() time.Time { return clock }
	ctx := context.Background()

	rel, at, err := u.Latest(ctx)
	if err != nil || rel.Name != "2026.12.24" || rel.SecuritySince != "2026.12.22" || rel.URL != "https://github.com/Mavericka-SARL/maverick-builds-app/releases/tag/2026.12.24" || !at.Equal(clock) {
		t.Fatalf("got %+v %v %v", rel, at, err)
	}
	clock = clock.Add(23 * time.Hour)
	if _, _, _ = u.Latest(ctx); asked.Load() != 1 {
		t.Errorf("asked %d times within a day", asked.Load())
	}
	// A day later it asks again; a failure keeps the last answer and waits
	// an hour before the next try.
	clock = clock.Add(2 * time.Hour)
	answer = ""
	rel, _, err = u.Latest(ctx)
	if err == nil || !strings.Contains(err.Error(), "403") || rel.Name != "2026.12.24" {
		t.Errorf("a refusal: %+v %v", rel, err)
	}
	clock = clock.Add(30 * time.Minute)
	if _, _, _ = u.Latest(ctx); asked.Load() != 2 {
		t.Errorf("asked again within the hour after a failure: %d", asked.Load())
	}
	clock = clock.Add(time.Hour)
	answer = `{"tag_name":"2026.12.30","draft":true}`
	if _, _, err = u.Latest(ctx); err == nil || asked.Load() != 3 {
		t.Errorf("a draft is not a published release: %v, asked %d", err, asked.Load())
	}
	clock = clock.Add(2 * time.Hour)
	answer = `{"tag_name":"2026.12.30","html_url":"javascript:alert(1)","body":"<!-- security-fixes: nonsense -->"}`
	rel, _, err = u.Latest(ctx)
	if err != nil || rel.Name != "2026.12.30" || rel.URL != "https://github.com/Mavericka-SARL/maverick-builds-app/releases/tag/2026.12.30" || rel.SecuritySince != "" {
		t.Errorf("only a release name is taken, the page is made here: %+v %v", rel, err)
	}
}

// Known answers at once with what was learned, and asks in the background
// the first time; the banner shows only when the installation lacks fixes.
func TestUpdateCheckKnownAndTheSecurityBanner(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"tag_name":"2026.12.27","body":"<!-- security-fixes: 2026.12.27 -->"}`))
	}))
	defer srv.Close()
	u := NewUpdateCheck(true, srv.URL)
	if _, ok := u.Known(context.Background()); ok {
		t.Fatal("known before any answer")
	}
	deadline := time.Now().Add(5 * time.Second)
	var rel publishedRelease
	for ok := false; !ok; rel, ok = u.Known(context.Background()) {
		if time.Now().After(deadline) {
			t.Fatal("the background question never came back")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rel.SecuritySince != "2026.12.27" || asked.Load() != 1 {
		t.Fatalf("known %+v after %d questions", rel, asked.Load())
	}
	for range 3 {
		u.Known(context.Background())
	}
	if asked.Load() != 1 {
		t.Errorf("asked %d times, want once a day", asked.Load())
	}

	for _, c := range []struct {
		running string
		banner  bool
	}{{"2026.12.24", true}, {"2026.12.26.1", true}, {"2026.12.27", false}, {"2026.12.28", false}, {"dev", false}} {
		b := securityUpdateFor(c.running, rel)
		if (b != nil) != c.banner {
			t.Errorf("%s: banner %+v, want %v", c.running, b, c.banner)
		}
		if b != nil && (b.FixedIn != "2026.12.27" || b.Running != c.running || !strings.HasSuffix(b.URL, "/releases/tag/2026.12.27")) {
			t.Errorf("%s: %+v", c.running, b)
		}
	}
	if securityUpdateFor("2026.12.24", publishedRelease{Name: "2026.12.27"}) != nil {
		t.Error("a banner without the security marker")
	}
}
