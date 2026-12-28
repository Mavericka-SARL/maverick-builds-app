package securitycheck

import (
	"fmt"
	"strings"
	"time"
)

// SignInLate and SignInVeryLate are how far the copy of the realm's sign-in
// events may fall behind before it is pointed out, and before the check
// fails: the alert of repeated failed sign-ins reads the copy, so it is as
// late as the copy is.
const (
	SignInLate     = 10 * time.Minute
	SignInVeryLate = time.Hour
)

// SignInCopy is how the installation's copy of the realm's sign-in events
// stands (the gateway's sign_ins.go).
type SignInCopy struct {
	// Realm says whether there is a realm to read: not without Keycloak.
	Realm bool
	// ReadAt is when this gateway last copied them, zero before its first
	// copy; ReadError the last copy's error, empty when it worked.
	ReadAt    time.Time
	ReadError string
	// Behind says the last copy stopped at its limit with more to read.
	Behind bool
	// Copied is the newest event copied, Newest the newest the realm holds.
	Copied, Newest *time.Time
	// Unrecorded are the kinds of event the realm does not record, of those
	// the page and the alerts read: a realm made before they were added.
	Unrecorded []string
}

// SignInRecords checks that the realm's sign-in events reach the Sign-ins
// page and the alert of repeated failed sign-ins, and in time.
func SignInRecords(c SignInCopy) Check {
	ch := Check{Key: "sign_in_records", Title: "Sign-in records", Risk: Medium, Link: "sign-ins", Doc: "SECURITY_CHECK.md#sign-ins"}
	if !c.Realm {
		ch.Status, ch.Found = NotApplicable, "There is no sign-in service to read here."
		ch.list(nil)
		return ch
	}
	var items []Item
	if !c.ReadAt.IsZero() {
		items = append(items, Item{"Last copy", at(c.ReadAt)})
	}
	if c.Copied != nil {
		items = append(items, Item{"Newest sign-in copied", at(*c.Copied)})
	}
	if c.Newest != nil {
		items = append(items, Item{"Newest in the sign-in service", at(*c.Newest)})
	}
	ch.list(items)
	if c.ReadError != "" {
		ch.Status = Failed
		ch.Found = "The gateway cannot read the sign-in service's events: " + c.ReadError + ". The Sign-ins page shows nothing new, and repeated failed sign-ins tell nobody."
		ch.Fix = "Give the gateway's Keycloak account the read-only view-events right: ./setup.sh keycloak with Docker Compose, scripts/keycloak-provisioning-setup.sh on Kubernetes."
		return ch
	}
	if c.ReadAt.IsZero() {
		ch.Status = Attention
		ch.Found = "The gateway has not copied the sign-in events since it started: it does every minute."
		ch.Fix = "Look again in a minute; if this stays, look at the gateway's log for \"sign-in events\"."
		return ch
	}
	if c.Newest != nil && c.Copied == nil {
		ch.Status = Attention
		ch.Found = "The sign-in service holds sign-ins, and none has been copied yet."
		ch.Fix = "Look again in a few minutes: the copy catches up by itself. If it stays, look at the gateway's log for \"sign-in events\"."
		return ch
	}
	var late time.Duration
	if c.Newest != nil && c.Newest.After(*c.Copied) {
		late = c.Newest.Sub(*c.Copied)
	}
	switch {
	case late >= SignInVeryLate:
		ch.Status = Failed
	case late >= SignInLate || c.Behind:
		ch.Status = Attention
	case len(c.Unrecorded) > 0:
		ch.Status = Attention
		ch.Found = "The sign-in service does not record " + strings.Join(c.Unrecorded, ", ") + ": the realm was made before this release asked for them, " +
			"so these do not reach the Sign-ins page, and an administrator's passkey removed tells nobody."
		ch.Fix = "Record them: ./setup.sh keycloak with Docker Compose; on Kubernetes, scripts/keycloak-realm-hardening.sh with the variables of the guide."
		return ch
	default:
		ch.Status = Passed
		ch.Found = "Sign-ins are copied every minute and are up to date."
		return ch
	}
	ch.Found = fmt.Sprintf("The copy of the sign-ins is %s behind: more arrive than it takes each minute (a flood of sign-ins, or attempts at many passwords). Alerts of repeated failed sign-ins come as late.", lateness(late))
	ch.Fix = "It catches up by itself once the flood ends. While it lasts, look at the sign-in service's events (Keycloak's admin console, Events) and at where the attempts come from; limit sign-in attempts per address at the proxy (the guide's \"Sign-in policy\")."
	return ch
}

// lateness is a delay for a person: minutes below two hours, then hours.
func lateness(d time.Duration) string {
	if d < 2*time.Hour {
		return plural(int(d.Round(time.Minute)/time.Minute), "minute", "minutes")
	}
	return plural(int(d.Round(time.Hour)/time.Hour), "hour", "hours")
}
