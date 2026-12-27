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
)

// `/app reset-two-step <e-mail>` removes the account's authenticator apps and
// passkeys, keeps its password, and lifts Keycloak's lock.
func TestResetTwoStepCommand(t *testing.T) {
	var mu sync.Mutex
	var deleted, unlocked []string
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
		deleted = append(deleted, strings.TrimPrefix(r.URL.Path, base+"/users/ann/credentials/"))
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
	var c cfg
	c.KeycloakURL, c.KeycloakRealm = srv.URL, "mavericks"
	c.KeycloakAdminClientID, c.KeycloakAdminClientSecret = "mavericks-admin", "s"

	var out bytes.Buffer
	if code := runResetTwoStep(context.Background(), c, []string{"ann@acme.test"}, &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	if strings.Join(deleted, ",") != "o1,w1" || strings.Join(unlocked, ",") != "ann" || !strings.Contains(out.String(), "removed 2") {
		t.Fatalf("deleted %v, unlocked %v, said %q: want the app and the passkey, the password kept", deleted, unlocked, out.String())
	}
	out.Reset()
	if code := runResetTwoStep(context.Background(), c, []string{"nobody@acme.test"}, &out); code != 1 || !strings.Contains(out.String(), "no account") {
		t.Fatalf("an unknown address: exit %d, %q", code, out.String())
	}
	if code := runResetTwoStep(context.Background(), c, nil, &out); code != 2 {
		t.Fatalf("no address: exit %d", code)
	}
}
