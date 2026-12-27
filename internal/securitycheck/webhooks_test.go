package securitycheck

import "testing"

func TestWebhooks(t *testing.T) {
	want(t, Webhooks(Webhook{}), NotApplicable)
	want(t, Webhooks(Webhook{Enabled: true, URL: "https://hooks.example.test/x?key=s3cret", Secret: true}), Passed)
	c := Webhooks(Webhook{Enabled: true, URL: "http://hooks.example.test/x?key=s3cret"})
	want(t, c, Attention, "without encryption", "no signature")
	if len(c.Items) != 1 || c.Items[0].Detail != "http://hooks.example.test, not signed" {
		t.Errorf("listed as %+v: the path and query may hold a key and stay out", c.Items)
	}
}
