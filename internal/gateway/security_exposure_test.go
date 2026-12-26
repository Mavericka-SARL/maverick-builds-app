package gateway

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
)

func TestOpenPorts(t *testing.T) {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck
	open := l.Addr().(*net.TCPAddr).Port
	// A port just freed is closed.
	l2, _ := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	closed := l2.Addr().(*net.TCPAddr).Port
	_ = l2.Close()
	got := openPorts(context.Background(), []string{"127.0.0.1"}, []securitycheck.Port{{Number: open, Service: "PostgreSQL"}, {Number: closed, Service: "PgBouncer"}})
	if len(got) != 1 || !strings.HasSuffix(got[0], " (PostgreSQL)") {
		t.Errorf("open ports: %v", got)
	}
}

func TestAdminStatus(t *testing.T) {
	for want, handler := range map[int]http.HandlerFunc{
		http.StatusForbidden: func(w http.ResponseWriter, r *http.Request) { http.Error(w, "closed", http.StatusForbidden) },
		http.StatusOK: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/admin/master/console/" {
				t.Errorf("asked %s", r.URL.Path)
			}
		},
		http.StatusFound: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/realms/master/protocol/openid-connect/auth", http.StatusFound)
		},
	} {
		srv := httptest.NewTLSServer(handler)
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		got, err := adminStatus(context.Background(), strings.TrimPrefix(srv.URL, "https://"), roots)
		srv.Close()
		if err != nil || got != want {
			t.Errorf("want %d, got %d %v", want, got, err)
		}
	}
	if _, err := adminStatus(context.Background(), "127.0.0.1:1", nil); err == nil {
		t.Error("nothing listening is an error")
	}
	// A certificate this server does not trust is not looked past: the
	// answer behind it could come from anyone.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("asked through a certificate that is not trusted")
	}))
	defer srv.Close()
	if _, err := adminStatus(context.Background(), strings.TrimPrefix(srv.URL, "https://"), nil); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Errorf("an untrusted certificate: %v", err)
	}
}

// Public addresses that are this computer are not tried.
func TestProbeExposureLocal(t *testing.T) {
	if e := probeExposure(context.Background(), "http://localhost:5173", "http://127.0.0.1:8180"); !e.Local {
		t.Errorf("local: %+v", e)
	}
}
