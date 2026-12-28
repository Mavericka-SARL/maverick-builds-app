package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// `/app reset-two-step <e-mail>` removes the account's authenticator apps and
// passkeys, keeps its password, signs the account out everywhere, lifts
// Keycloak's lock, and leaves the reset for the watches to record and tell
// (internal/gateway: TestServerTwoStepResetIsRecordedAndTold). A reset that
// stops part of the way is left there too.
func TestResetTwoStepCommand(t *testing.T) {
	var mu sync.Mutex
	var deleted, unlocked, signedOut []string
	failAt := ""
	const base = "/admin/realms/mavericks"
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/mavericks/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "expires_in": 300})
	})
	mux.HandleFunc(base+"/users", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("email") == "ann@acme.test" {
			_ = json.NewEncoder(w).Encode([]map[string]string{{"id": "ann"}})
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]string{})
	})
	mux.HandleFunc(base+"/users/ann/credentials", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]string{{"id": "p1", "type": "password"}, {"id": "o1", "type": "otp"}, {"id": "w1", "type": "webauthn"}})
	})
	mux.HandleFunc(base+"/users/ann/credentials/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, base+"/users/ann/credentials/")
		if id == failAt {
			http.Error(w, `{"error":"unknown_error"}`, http.StatusInternalServerError)
			return
		}
		deleted = append(deleted, id)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc(base+"/users/ann/logout", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		signedOut = append(signedOut, "ann")
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc(base+"/attack-detection/brute-force/users/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		unlocked = append(unlocked, strings.TrimPrefix(r.URL.Path, base+"/attack-detection/brute-force/users/"))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	pool := testdb.New(t, migrationfs.FS, ".")
	kc := keycloak.New(srv.URL, "mavericks", "mavericks-admin", "s", "")
	ctx := context.Background()
	left := func() (n int, removed int, failure string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(max(removed), 0), COALESCE(max(error), '')
			FROM platform.server_two_step_reset WHERE user_sub = 'ann'`).Scan(&n, &removed, &failure); err != nil {
			t.Fatal(err)
		}
		return n, removed, failure
	}

	var out bytes.Buffer
	if code := resetTwoStep(ctx, pool, kc, "ann@acme.test", &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	if strings.Join(deleted, ",") != "o1,w1" || strings.Join(unlocked, ",") != "ann" || strings.Join(signedOut, ",") != "ann" || !strings.Contains(out.String(), "removed 2") {
		t.Fatalf("deleted %v, unlocked %v, signed out %v, said %q: want the app and the passkey, the password kept, and the account signed out", deleted, unlocked, signedOut, out.String())
	}
	if n, removed, failure := left(); n != 1 || removed != 2 || failure != "" {
		t.Fatalf("left %d resets (removed %d, error %q), want one of 2", n, removed, failure)
	}

	// Stopped after the app: left with what was removed and why it stopped.
	out.Reset()
	mu.Lock()
	deleted, failAt = nil, "w1"
	mu.Unlock()
	if code := resetTwoStep(ctx, pool, kc, "ann@acme.test", &out); code != 1 || !strings.Contains(out.String(), "removed 1") {
		t.Fatalf("a reset stopped part of the way: exit %d, %q", code, out.String())
	}
	var removed int
	var failure string
	if err := pool.QueryRow(ctx, `SELECT removed, error FROM platform.server_two_step_reset WHERE user_sub = 'ann' ORDER BY at DESC LIMIT 1`).Scan(&removed, &failure); err != nil {
		t.Fatal(err)
	}
	if removed != 1 || failure == "" {
		t.Fatalf("the stopped reset is left as removed %d, error %q: want 1 and why", removed, failure)
	}

	out.Reset()
	if code := resetTwoStep(ctx, pool, kc, "nobody@acme.test", &out); code != 1 || !strings.Contains(out.String(), "no account") {
		t.Fatalf("an unknown address: exit %d, %q", code, out.String())
	}
	var c cfg
	if code := runResetTwoStep(ctx, c, nil, &out); code != 2 {
		t.Fatalf("no address: exit %d", code)
	}
}
