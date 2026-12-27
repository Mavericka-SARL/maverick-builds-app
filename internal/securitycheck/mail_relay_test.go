package securitycheck

import (
	"strings"
	"testing"
)

func TestMailRelay(t *testing.T) {
	if c := MailRelay("", false); c.Status != Attention || !strings.Contains(c.Found, "only in the console") || !strings.Contains(c.Found, "Invitations") {
		t.Errorf("no relay: %s %q", c.Status, c.Found)
	}
	if c := MailRelay("", true); c.Status != Attention || strings.Contains(c.Found, "Invitations") {
		t.Errorf("no relay, temporary passwords: %s %q", c.Status, c.Found)
	}
	if c := MailRelay("smtp.example.com", false); c.Status != Passed || !strings.Contains(c.Found, "smtp.example.com") {
		t.Errorf("a relay: %s %q", c.Status, c.Found)
	}
}
