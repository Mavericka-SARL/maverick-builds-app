package notification

import (
	"net/mail"
	"strings"
	"testing"
)

// A name or a subject is somebody's own words: whatever it holds, it stays in
// its header and adds neither a header nor text to the mail.
func TestMailHeadersHoldNoLineBreaks(t *testing.T) {
	m := &SMTPMailer{Cfg: SMTPConfig{From: "relay@example.test"}}
	for _, br := range []string{"\r\n", "\n", "\r", "\r\n\r\n"} {
		raw := m.message("Acme"+br+"X-From: 1", "eve@example.test", "Eve"+br+"Bcc: victim@example.test", "Hello"+br+"X-Subject: 1", "The body.")
		got, err := mail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("%q: %v\n%s", br, err, raw)
		}
		for _, h := range []string{"Bcc", "X-From", "X-Subject"} {
			if v := got.Header.Get(h); v != "" {
				t.Errorf("%q: the mail has a header %s: %s", br, h, v)
			}
		}
		head, body, _ := strings.Cut(raw, "\r\n\r\n")
		if body != "The body." || strings.Count(head, "\r\n") != 5 || strings.ContainsAny(strings.ReplaceAll(head, "\r\n", ""), "\r\n") {
			t.Errorf("%q: headers or body were added to:\n%s", br, raw)
		}
		if to, err := got.Header.AddressList("To"); err != nil || len(to) != 1 || to[0].Address != "eve@example.test" {
			t.Errorf("%q: To = %v (%v), want eve alone", br, to, err)
		}
	}
}

// Ordinary names arrive as they are, one with a comma as one person.
func TestMailRecipientNames(t *testing.T) {
	m := &SMTPMailer{Cfg: SMTPConfig{From: "relay@example.test"}}
	for _, name := range []string{"Olga Owner", "Owner, Olga", `Olga "O" Owner`, "Zoë Müller", "Ольга"} {
		got, err := mail.ReadMessage(strings.NewReader(m.message("", "olga@example.test", name, "Hi", "x")))
		if err != nil {
			t.Fatal(err)
		}
		if to, err := got.Header.AddressList("To"); err != nil || len(to) != 1 || to[0].Name != name || to[0].Address != "olga@example.test" {
			t.Errorf("%s arrives as %v (%v)", name, to, err)
		}
	}
	if raw := m.message("", "olga@example.test", "", "Hi", "x"); !strings.Contains(raw, "\r\nTo: olga@example.test\r\n") {
		t.Errorf("without a name:\n%s", raw)
	}
}
