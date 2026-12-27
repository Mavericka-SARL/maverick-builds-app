package securitycheck

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func ago(days int) *time.Time { t := now.AddDate(0, 0, -days); return &t }

func person(name string, admin, dev bool, seen *time.Time) Person {
	return Person{ID: name, Sub: "sub-" + name, Name: name, Email: name + "@acme.test", Created: *ago(200), LastSeen: seen, Admin: admin, Developer: dev}
}

func want(t *testing.T, c Check, status Status, words ...string) {
	t.Helper()
	if c.Status != status {
		t.Errorf("%s: %s (%s), want %s", c.Key, c.Status, c.Found, status)
	}
	text := c.Found + " " + c.Fix
	for _, i := range c.Items {
		text += " | " + i.Label + ": " + i.Detail
	}
	for _, w := range words {
		if !strings.Contains(text, w) {
			t.Errorf("%s: does not say %q: %s", c.Key, w, text)
		}
	}
	// Whatever is wrong says what to do, and a list is a list in JSON.
	if (c.Status == Attention || c.Status == Failed || c.Status == Confirm) && c.Fix == "" {
		t.Errorf("%s: %s without saying what to do", c.Key, c.Status)
	}
	if c.Items == nil {
		t.Errorf("%s: items is null", c.Key)
	}
}

func TestInactiveAccounts(t *testing.T) {
	want(t, InactiveAccounts(now, []Person{person("ann", true, false, ago(89))}), Passed)
	want(t, InactiveAccounts(now, []Person{person("ann", true, false, ago(91)), person("bob", false, false, nil)}), Attention,
		"1 account was not used for 90 days; 1 invitation was never accepted", "ann", "bob", "never signed in")
	fresh := person("new", false, false, nil)
	fresh.Created = *ago(29)
	want(t, InactiveAccounts(now, []Person{fresh}), Passed)
}

func TestAdministrators(t *testing.T) {
	crowd := func(admins, others int) (p []Person) {
		for i := range admins {
			p = append(p, person(fmt.Sprintf("admin%d", i), true, false, ago(1)))
		}
		for i := range others {
			p = append(p, person(fmt.Sprintf("user%d", i), false, false, ago(1)))
		}
		return p
	}
	want(t, Administrators(now, crowd(3, 0)), Passed, "3 administrators among 3 accounts")
	want(t, Administrators(now, crowd(4, 16)), Passed) // exactly a fifth
	want(t, Administrators(now, crowd(4, 15)), Attention, "more than one in five")
	want(t, Administrators(now, crowd(0, 2)), Attention, "Nobody here holds")
	want(t, Administrators(now, append(crowd(1, 5), person("dev", false, true, ago(120)))), Attention, "1 person with administrator or developer access", "dev")
}

func TestTwoStep(t *testing.T) {
	people := []Person{person("ann", true, false, ago(1)), person("dev", false, true, ago(1)), person("bob", false, false, ago(1))}
	both := map[string]SignIn{"sub-ann": {OTP: true, Password: true}, "sub-dev": {OTP: true, Password: true}}
	want(t, TwoStep(people, nil, false, nil, now, false), NotApplicable)
	want(t, TwoStep(people, both, false, nil, now, false), Passed, "Every administrator")
	want(t, TwoStep(people, map[string]SignIn{"sub-ann": {Password: true}, "sub-dev": {OTP: true}}, false, nil, now, false), Attention, "1 person", "signs in with a password alone", "ann")
	want(t, TwoStep(people, map[string]SignIn{"sub-ann": {Err: errors.New("timeout")}, "sub-dev": {OTP: true}}, false, nil, now, false), Attention, "did not answer")
	// Required of everyone, and Ann still has a password alone: failed.
	want(t, TwoStep(people, map[string]SignIn{"sub-ann": {Password: true}, "sub-dev": {OTP: true}}, false, nil, now, true), Failed, "is required", "API tokens")
	want(t, TwoStep(people, both, false, nil, now, true), Passed)
	// Bob is no administrator: how he signs in is not asked.
	want(t, TwoStep(people[2:], map[string]SignIn{}, false, nil, now, false), NotApplicable)
	sso := map[string]SignIn{"sub-ann": {}, "sub-dev": {}}
	want(t, TwoStep(people, sso, false, nil, now, false), Passed)
	want(t, TwoStep(people, sso, true, nil, now, false), Confirm)
	want(t, TwoStep(people, sso, true, &Confirmation{By: "Ann", On: "2026-12-01", Expires: now.AddDate(0, 0, 10)}, now, false), Passed)
	want(t, TwoStep(people, sso, true, &Confirmation{By: "Ann", On: "2026-01-01", Expires: *ago(1)}, now, false), Confirm)
	// A confirmation about the company's sign-in does not cover a password.
	want(t, TwoStep(people, map[string]SignIn{"sub-ann": {Password: true}, "sub-dev": {}}, true, &Confirmation{Expires: now.AddDate(0, 0, 10)}, now, false), Attention)
}

func TestAPITokens(t *testing.T) {
	tok := func(created, used, valid int) Token {
		k := Token{Owner: "ann@acme.test", Name: "loader", Write: true, Created: *ago(created), Expires: ago(created).AddDate(0, 0, valid)}
		if used >= 0 {
			k.LastUsed = ago(used)
		}
		return k
	}
	want(t, APITokens(now, nil), Passed, "Nobody")
	want(t, APITokens(now, []Token{tok(30, 2, 90)}), Passed, "1 token, 1 of them may change data")
	want(t, APITokens(now, []Token{tok(200, 100, 365)}), Attention, "1 not used for 90 days", "1 valid for more than 90 days", "loader")
	want(t, APITokens(now, []Token{tok(95, -1, 120)}), Attention, "never used")
}

func TestOpenDoors(t *testing.T) {
	want(t, OpenDoors(Joining{}), Passed, "Nobody")
	want(t, OpenDoors(Joining{SSO: true, Domains: []string{"gmail.com"}}), Passed) // makes no accounts
	want(t, OpenDoors(Joining{SSO: true, Creates: true, Role: "business_user", Domains: []string{"acme.com"}}), Passed, "acme.com")
	want(t, OpenDoors(Joining{SSO: true, Creates: true, Role: "business_user", Domains: []string{"acme.com", " Gmail.com "}}), Failed, "Anybody in the world", "gmail.com")
	want(t, OpenDoors(Joining{SSO: true, Creates: true, Role: "developer", Domains: []string{"acme.com"}}), Attention)
	want(t, OpenDoors(Joining{SSO: true, Creates: true, Role: "business_user"}), Passed, "lists none")
}

func TestIntegrations(t *testing.T) {
	want(t, Integrations(now, Outside{}), Passed, "Nothing is connected")
	want(t, Integrations(now, Outside{Connections: []Connection{{"SAP", "Planning", *ago(300), ago(3)}}, TenantAIKey: "openai", PersonalKeys: 2}), Passed, "openai", "2 people")
	want(t, Integrations(now, Outside{Assistants: 2, AssistantsWrite: 1}), Passed, "2 people; it reads what they may see, and for 1 person changes")
	want(t, Integrations(now, Outside{AssistantsUnread: true}), Passed, "could not be read")
	want(t, Integrations(now, Outside{Connections: []Connection{{"SAP", "Planning", *ago(300), nil}, {"New", "Planning", *ago(5), nil}}}), Attention, "1 connection was", "never run")
}

func TestConfirmedByAPerson(t *testing.T) {
	want(t, AccessReview(nil, now), Confirm, "Nobody has confirmed")
	want(t, AccessReview(&Confirmation{By: "Ann", On: "2026-12-01", Expires: now.Add(time.Hour)}, now), Passed, "Confirmed by Ann for 2026-12-01")
	want(t, KeyBackup(&Confirmation{By: "Ann", On: "2026-01-01", Expires: now.Add(-time.Hour)}, now), Confirm, "too long ago")
	if AccessReview(nil, now).ConfirmDays != 90 || KeyBackup(nil, now).ConfirmDays != 180 {
		t.Error("a review counts for 90 days, the keys for 180")
	}
}

func TestEncryptionKeys(t *testing.T) {
	want(t, EncryptionKeys(Keys{}), Passed)
	want(t, EncryptionKeys(Keys{Secrets: errors.New("KEY is not set")}), Failed, "KEY is not set")
	want(t, EncryptionKeys(Keys{Unencrypted: 2}), Failed, "2 keys")
}

func TestRegistration(t *testing.T) {
	want(t, Registration(SignUp{}), Passed)
	want(t, Registration(SignUp{Open: true}), Attention, "SIGNUP_ENABLED=false")
	want(t, Registration(SignUp{Open: true, Playground: true}), Passed)
	want(t, Registration(SignUp{TemporaryPasswords: true}), Passed, "handed over")
}

func TestHTTPS(t *testing.T) {
	good := Host{Name: "app.acme.test", Expires: now.AddDate(0, 0, 60), HSTS: true, Redirects: true}
	with := func(change func(*Host)) []Host { h := good; change(&h); return []Host{good, h} }
	want(t, HTTPS(now, nil), NotApplicable)
	want(t, HTTPS(now, []Host{{Name: "x.localhost", Local: true}}), NotApplicable)
	want(t, HTTPS(now, []Host{good}), Passed)
	want(t, HTTPS(now, with(func(h *Host) { h.Expires = now.AddDate(0, 0, 20) })), Attention, "20 days left")
	want(t, HTTPS(now, with(func(h *Host) { h.Expires = now.AddDate(0, 0, 2) })), Failed, "only 2 days left")
	want(t, HTTPS(now, with(func(h *Host) { h.Err = errors.New("expired") })), Failed, "expired")
	// What this server cannot reach may work for everybody else: no failure.
	want(t, HTTPS(now, with(func(h *Host) { h.Unreached = errors.New("timeout") })), Attention, "timeout", "on another network")
	want(t, HTTPS(now, with(func(h *Host) { h.Redirects, h.PlainUntried = false, true })), Passed, "cannot be tried from this server")
	want(t, HTTPS(now, with(func(h *Host) { h.HSTS = false })), Attention)
	want(t, HTTPS(now, with(func(h *Host) { h.Redirects = false })), Attention)
	want(t, HTTPS(now, with(func(h *Host) { h.OwnCA = true })), Attention, "root certificate")
	// One address to improve does not hide another that is broken.
	want(t, HTTPS(now, []Host{{Name: "a", Err: errors.New("expired")}, {Name: "b", Expires: now.AddDate(0, 0, 60)}}), Failed)
}

func TestSortAndLongLists(t *testing.T) {
	cs := []Check{{Key: "ok", Status: Passed, Risk: High}, {Key: "low", Status: Attention, Risk: Low}, {Key: "bad", Status: Failed, Risk: Low}, {Key: "high", Status: Attention, Risk: High}, {Key: "ask", Status: Confirm}}
	Sort(cs)
	var got []string
	for _, c := range cs {
		got = append(got, c.Key)
	}
	if s := strings.Join(got, " "); s != "bad high low ask ok" {
		t.Errorf("order: %s", s)
	}
	var many []Person
	for i := range 60 {
		many = append(many, person(fmt.Sprintf("p%02d", i), false, false, ago(200)))
	}
	if c := InactiveAccounts(now, many); len(c.Items) != 50 || c.More != 10 || !strings.Contains(c.Found, "60 accounts") {
		t.Errorf("60 accounts: %d listed, %d more, %s", len(c.Items), c.More, c.Found)
	}
}

func TestEncryptionKeysDuringAKeyChange(t *testing.T) {
	want(t, EncryptionKeys(Keys{Unreadable: 2}), Failed, "2 stored values open under no key", "_PREVIOUS")
	want(t, EncryptionKeys(Keys{Previous: []string{"SECRETS_ENCRYPTION_KEY_PREVIOUS"}, OnPrevious: 1}), Attention, "1 value is still sealed under the previous key", "Restart")
	want(t, EncryptionKeys(Keys{Previous: []string{"SECRETS_ENCRYPTION_KEY_PREVIOUS", "INTEGRATION_CRED_KEY_PREVIOUS"}}), Attention,
		"Everything is sealed under the new key", "Remove SECRETS_ENCRYPTION_KEY_PREVIOUS and INTEGRATION_CRED_KEY_PREVIOUS")
}
