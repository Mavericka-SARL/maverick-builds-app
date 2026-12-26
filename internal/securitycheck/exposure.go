package securitycheck

import (
	"fmt"
	"strings"
	"time"
)

// FirewallConfirmDays is how long a person's word that only 80 and 443 are
// open counts.
const FirewallConfirmDays = 180

// Port is a service nobody on the network should reach: the stack keeps it
// inside, and only the proxy's 80 and 443 are published.
type Port struct {
	Number  int
	Service string
}

// ClosedPorts are tried on the installation's public addresses.
var ClosedPorts = []Port{
	{5432, "PostgreSQL"},
	{5433, "PgBouncer"},
	{6432, "PgBouncer"},
	{8080, "Keycloak or the gateway, without HTTPS"},
	{8443, "Keycloak's own HTTPS"},
	{9000, "the object storage, or Keycloak's management port"},
	{9001, "an object storage console"},
}

// Exposure is what answered on the installation's public addresses, tried
// from the server itself.
type Exposure struct {
	// Tried are the public IP addresses tried; Open what answered there,
	// as "address:port (service)".
	Tried []string
	Open  []string
	// Unresolved names a public address that did not resolve.
	Unresolved []string
	// Admin is the sign-in host's /admin, as the network sees it.
	AdminHost   string
	AdminStatus int
	AdminErr    error
	// Local: every public address is this computer.
	Local bool
}

// Exposed checks that the database, the storage and Keycloak's admin console
// do not answer on the installation's public addresses.
func Exposed(e Exposure) Check {
	c := Check{Key: "exposure", Title: "Database and admin consoles closed to the network", Risk: High, Doc: "SELF_HOSTING.md#security-checklist"}
	if e.Local {
		c.Status, c.Found = NotApplicable, "This installation runs on this computer only."
		c.list(nil)
		return c
	}
	var items []Item
	for _, o := range e.Open {
		items = append(items, Item{o, "answers from the network"})
	}
	adminOpen := e.AdminErr == nil && e.AdminStatus > 0 && e.AdminStatus < 400
	switch {
	case e.AdminHost == "":
	case e.AdminErr != nil:
		items = append(items, Item{"Keycloak's admin console", "could not be tried from this server: " + e.AdminErr.Error()})
	case adminOpen:
		items = append(items, Item{"Keycloak's admin console", fmt.Sprintf("https://%s/admin answers %d: it is open to the network", e.AdminHost, e.AdminStatus)})
	default:
		items = append(items, Item{"Keycloak's admin console", fmt.Sprintf("closed: https://%s/admin answers %d", e.AdminHost, e.AdminStatus)})
	}
	for _, u := range e.Unresolved {
		items = append(items, Item{u, "does not resolve from this server, so it was not tried"})
	}
	if len(e.Tried) > 0 {
		items = append(items, Item{"Tried", fmt.Sprintf("%s on %s, from this server", portList(), strings.Join(e.Tried, ", "))})
	}
	c.list(items)
	switch {
	case len(e.Open) > 0 || adminOpen:
		c.Status = Failed
		var what []string
		if len(e.Open) > 0 {
			what = append(what, plural(len(e.Open), "service that should stay inside answers", "services that should stay inside answer")+" on a public address")
		}
		if adminOpen {
			what = append(what, "Keycloak's admin console is open to the network")
		}
		c.Found = strings.Join(what, ", and ") + "."
		c.Fix = "Publish only the proxy's ports 80 and 443: remove the other ports: lines from docker-compose.yml (or the Service of type NodePort or LoadBalancer on Kubernetes), close the rest in the firewall, " +
			"and set KEYCLOAK_ADMIN_FROM to your administrators' addresses (127.0.0.1: the server only)."
	case e.AdminErr != nil || len(e.Unresolved) > 0 || len(e.Tried) == 0:
		c.Status = Attention
		c.Found = "Not everything could be tried from this server."
		c.Fix = "Try from another network: open https://<sign-in host>/admin, which should refuse you, and scan the server (for example nmap -Pn <address>)."
	default:
		c.Status = Passed
		c.Found = "From this server, nothing but the web answers on the public addresses, and Keycloak's admin console is closed. A firewall in front may let through less, or more: the next row asks a person."
	}
	return c
}

func portList() string {
	var p []string
	for _, x := range ClosedPorts {
		p = append(p, fmt.Sprint(x.Number))
	}
	return "ports " + strings.Join(p, ", ")
}

// Firewall asks a person whether only 80 and 443 answer from outside.
func Firewall(conf *Confirmation, now time.Time) Check {
	return confirmed(Check{Key: "firewall", Title: "Only ports 80 and 443 open to the network", Risk: High, Doc: "SELF_HOSTING.md#security-checklist"},
		FirewallConfirmDays, "From another network, only ports 80 and 443 answer, and SSH only from our own addresses.",
		"Nobody has confirmed which ports the network reaches. This server can try its own addresses, but not see past a firewall in front of it.",
		"Scan the server from another network (for example nmap -Pn <address>) or read the firewall's rules, then confirm. It counts for 180 days.", conf, now)
}
