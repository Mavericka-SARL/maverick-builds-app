package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A webhook's address is held to the REST connectors' rules when it is
// saved: nothing inside the server's own network, no credentials in it.
// http:// stays allowed, as it always was (2026-12-26).
func TestCheckWebhookURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"":                                         true,
		"https://hooks.example.com/x":              true,
		"http://hooks.example.com/x":               true,
		"https://127.0.0.1/x":                      false,
		"https://10.0.0.7/hook":                    false,
		"http://192.168.1.20:8080/hook":            false,
		"http://169.254.169.254/latest/meta-data/": false,
		"https://[::1]/x":                          false,
		"https://0x7f000001/x":                     false,
		"https://user:pw@hooks.example.com/x":      false,
		"ftp://hooks.example.com/x":                false,
	} {
		if err := checkWebhookURL(raw, false); (err == nil) != ok {
			t.Errorf("%q: allowed=%v, want %v (%v)", raw, err == nil, ok, err)
		}
	}
	// Dev mode lets a local test receiver in, never the metadata address.
	if err := checkWebhookURL("http://127.0.0.1:8080/x", true); err != nil {
		t.Errorf("dev, loopback: %v", err)
	}
	if err := checkWebhookURL("http://169.254.169.254/latest/meta-data/", true); err == nil {
		t.Error("dev, metadata address: allowed")
	}
}

// The client webhooks go out through refuses this server's own network when
// it connects, so a name that resolves there (localhost) is caught too.
func TestWebhookClientRefusesTheServersOwnNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	byName := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	for _, u := range []string{srv.URL, byName} {
		resp, err := WebhookClient(false).Do(post(t, u))
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s: delivered", u)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the receiver inside the network got %d requests", n)
	}
	resp, err := WebhookClient(true).Do(post(t, srv.URL))
	if err != nil {
		t.Fatalf("dev mode, local receiver: %v", err)
	}
	_ = resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatal("dev mode did not reach the local receiver")
	}
}

func post(t *testing.T, u string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, u, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	return req
}
