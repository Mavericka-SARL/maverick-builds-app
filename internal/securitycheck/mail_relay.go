package securitycheck

// MailRelay checks that the installation can send e-mail: without a relay,
// security alerts reach administrators only in the console, and invitations
// and password links are not sent.
func MailRelay(host string, temporaryPasswords bool) Check {
	c := Check{Key: "mail_relay", Title: "E-mail relay", Risk: Medium, Doc: "SELF_HOSTING.md#step-3--configure"}
	if host == "" {
		c.Status = Attention
		c.Found = "No mail relay is set: security alerts reach administrators only in the console, where they may go unseen, and password reset links are not sent."
		if !temporaryPasswords {
			c.Found += " Invitations are not sent either."
		}
		c.Fix = "Set SMTP_HOST (with SMTP_PORT, SMTP_USERNAME, SMTP_PASSWORD and SMTP_FROM) in .env and run ./setup.sh upgrade; on Kubernetes, in the gateway's settings."
		c.list(nil)
		return c
	}
	c.Status = Passed
	c.Found = "Mail goes out through " + host + ": security alerts are e-mailed."
	c.list([]Item{{"Relay", host}})
	return c
}
