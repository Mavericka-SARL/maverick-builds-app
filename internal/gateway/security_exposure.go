package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
)

// probeExposure tries, from this server, what the network reaches on the
// installation's public addresses: the ports that should stay inside, and
// the sign-in host's /admin. consoleURL and authURL are the console's and the
// sign-in service's public addresses.
func probeExposure(ctx context.Context, consoleURL, authURL string) securitycheck.Exposure {
	var e securitycheck.Exposure
	var hosts []string
	for _, a := range []string{consoleURL, authURL} {
		u, err := url.Parse(strings.TrimSpace(a))
		if err != nil || u.Hostname() == "" || localHost(u.Hostname()) {
			continue
		}
		if !slices.Contains(hosts, u.Hostname()) {
			hosts = append(hosts, u.Hostname())
		}
	}
	if len(hosts) == 0 {
		e.Local = true
		return e
	}
	for _, h := range hosts {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupIPAddr(rctx, h)
		cancel()
		if err != nil || len(ips) == 0 {
			e.Unresolved = append(e.Unresolved, h)
			continue
		}
		for _, ip := range ips {
			if s := ip.IP.String(); !slices.Contains(e.Tried, s) {
				e.Tried = append(e.Tried, s)
			}
		}
	}
	opened := make(chan []string, 1)
	go func() { opened <- openPorts(ctx, e.Tried, securitycheck.ClosedPorts) }()
	if u, err := url.Parse(strings.TrimSpace(authURL)); err == nil && u.Hostname() != "" && !localHost(u.Hostname()) {
		e.AdminHost = u.Host
		e.AdminStatus, e.AdminErr = adminStatus(ctx, u.Host, nil)
	}
	e.Open = <-opened
	return e
}

// openPorts is what accepts a connection, as "address:port (service)":
// a refused or unanswered one is closed as seen from here.
func openPorts(ctx context.Context, ips []string, ports []securitycheck.Port) []string {
	var mu sync.Mutex
	var wg sync.WaitGroup
	var open []string
	for _, ip := range ips {
		for _, p := range ports {
			wg.Add(1)
			go func() {
				defer wg.Done()
				addr := net.JoinHostPort(ip, fmt.Sprint(p.Number))
				d := net.Dialer{Timeout: 2 * time.Second}
				conn, err := d.DialContext(ctx, "tcp", addr)
				if err != nil {
					return
				}
				_ = conn.Close()
				mu.Lock()
				open = append(open, fmt.Sprintf("%s (%s)", addr, p.Service))
				mu.Unlock()
			}()
		}
	}
	wg.Wait()
	slices.Sort(open)
	return open
}

func localHost(h string) bool {
	ip := net.ParseIP(h)
	return h == "localhost" || strings.HasSuffix(h, ".localhost") || (ip != nil && ip.IsLoopback())
}

// adminStatus is what https://host/admin/master/console/ answers this
// server: the proxy refuses (403) whoever KEYCLOAK_ADMIN_FROM does not name.
func adminStatus(ctx context.Context, host string, roots *x509.CertPool) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/admin/master/console/", nil)
	if err != nil {
		return 0, err
	}
	client := http.Client{
		// The certificate is checked as any visitor's browser would: an
		// answer from something posing as this host must not pass the check.
		// roots is nil (the system's) outside tests.
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		var unknown x509.UnknownAuthorityError
		var invalid x509.CertificateInvalidError
		var name x509.HostnameError
		if errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &name) {
			return 0, fmt.Errorf("the certificate of https://%s is not trusted from the server itself, so /admin was not asked (the HTTPS row checks the certificate)", host)
		}
		return 0, fmt.Errorf("asking https://%s/admin: %w", host, unwrapURLError(err))
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func unwrapURLError(err error) error {
	if u, ok := err.(*url.Error); ok {
		return u.Err
	}
	return err
}
