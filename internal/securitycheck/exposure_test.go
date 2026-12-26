package securitycheck

import (
	"errors"
	"testing"
)

func TestExposed(t *testing.T) {
	tried := []string{"203.0.113.5"}
	want(t, Exposed(Exposure{Tried: tried, AdminHost: "auth.example.com", AdminStatus: 403}), Passed, "closed: https://auth.example.com/admin answers 403", "ports 5432")
	want(t, Exposed(Exposure{Tried: tried, Open: []string{"203.0.113.5:5432 (PostgreSQL)"}, AdminHost: "auth.example.com", AdminStatus: 403}),
		Failed, "1 service that should stay inside answers", "203.0.113.5:5432 (PostgreSQL)", "ports: lines")
	want(t, Exposed(Exposure{Tried: tried, AdminHost: "auth.example.com", AdminStatus: 200}), Failed, "admin console is open", "KEYCLOAK_ADMIN_FROM")
	want(t, Exposed(Exposure{Tried: tried, AdminHost: "auth.example.com", AdminStatus: 302}), Failed, "answers 302")
	want(t, Exposed(Exposure{Tried: tried, AdminHost: "auth.example.com", AdminErr: errors.New("timeout")}), Attention, "could not be tried", "nmap -Pn")
	want(t, Exposed(Exposure{Unresolved: []string{"app.example.com"}, AdminHost: "auth.example.com", AdminStatus: 403}), Attention, "does not resolve")
	want(t, Exposed(Exposure{Local: true}), NotApplicable)
}

func TestFirewall(t *testing.T) {
	c := Firewall(nil, now)
	want(t, c, Confirm, "Nobody has confirmed which ports", "nmap -Pn")
	if c.ConfirmDays != FirewallConfirmDays {
		t.Errorf("confirm days %d", c.ConfirmDays)
	}
}
