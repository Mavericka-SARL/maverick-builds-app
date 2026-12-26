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
