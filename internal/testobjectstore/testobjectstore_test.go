package testobjectstore_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testobjectstore"
)

// The image builds and serves S3. CI runs this test alone before the suite
// (.github/workflows/ci.yml), which is what makes the first build happen
// outside every other package's test timeout.
func TestRunServesObjectStorage(t *testing.T) {
	ctx := context.Background()
	ctr := testobjectstore.Run(t)

	endpoint, err := ctr.ConnectionString(ctx)
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	get := func(path string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+endpoint+path, nil)
		if err != nil {
			t.Fatalf("request %s: %v", path, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := get("/health"); code != http.StatusOK {
		t.Fatalf("health: %d, want 200", code)
	}
	// S3 itself, not only the health path: an unsigned request is refused.
	if code := get("/"); code != http.StatusForbidden {
		t.Fatalf("an unsigned ListBuckets: %d, want 403", code)
	}
	if ctr.Username == "" || ctr.Password == "" {
		t.Fatalf("no credentials reported (user %q)", ctr.Username)
	}
}
