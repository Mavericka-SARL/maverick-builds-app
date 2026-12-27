package securitycheck

import (
	"net/url"
	"strings"
)

// Webhook is where a tenant's notifications are posted, as its settings say.
type Webhook struct {
	Enabled bool
	URL     string
	// Secret says the posts carry a signature the receiver can check.
	Secret bool
}

// Webhooks lists the address notifications are posted to, and points out
// one reached without encryption or without a signature: notifications name
// people, records and workflow steps.
func Webhooks(w Webhook) Check {
	c := Check{Key: "webhooks", Title: "Webhooks", Risk: Medium, Link: "notifications", Doc: "NOTIFICATIONS.md"}
	if !w.Enabled || strings.TrimSpace(w.URL) == "" {
		c.Status, c.Found = NotApplicable, "No webhook: notifications go to the console and by e-mail only."
		c.list(nil)
		return c
	}
	shown := w.URL
	if u, err := url.Parse(strings.TrimSpace(w.URL)); err == nil && u.Host != "" {
		shown = u.Scheme + "://" + u.Host // the path or query may hold a key
	}
	detail := "signed"
	if !w.Secret {
		detail = "not signed"
	}
	c.list([]Item{{"Notifications are posted to", shown + ", " + detail}})
	var found []string
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(w.URL)), "http://") {
		found = append(found, "it is reached without encryption (http://), so anyone on the way reads the notifications")
	}
	if !w.Secret {
		found = append(found, "the posts carry no signature, so the receiver cannot tell they come from here")
	}
	if len(found) == 0 {
		c.Status, c.Found = Passed, "Notifications are posted to one address, over HTTPS and signed."
		return c
	}
	c.Status = Attention
	c.Found = "Notifications are posted to a webhook, and " + strings.Join(found, "; ") + "."
	c.Fix = "On Notifications, use an https:// address and set a signing secret, which the receiver checks."
	return c
}
