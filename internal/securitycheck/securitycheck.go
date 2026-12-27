// Package securitycheck holds the rules of the Security check page
// (docs/SECURITY_CHECK.md): what each check looks at, when it passes, and what
// to do when it does not. It reads nothing itself — the gateway gathers the
// facts (internal/gateway/security_check.go) — so a rule is tested without a
// database or an identity provider.
package securitycheck

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Status is a check's result.
type Status string

const (
	Passed        Status = "passed"
	Attention     Status = "attention" // worth looking at; nothing is broken
	Failed        Status = "failed"    // a hole: an administrator is told
	Confirm       Status = "confirm"   // only a person can verify it
	NotApplicable Status = "not_applicable"
)

// Risk is how much harm the thing a check looks at can do.
type Risk string

const (
	High   Risk = "high"
	Medium Risk = "medium"
	Low    Risk = "low"
)

const (
	// UnusedAfter is how long an account, a token or a connection may go
	// unused before it is pointed out.
	UnusedAfter = 90 * 24 * time.Hour
	// UnansweredAfter is how long an invitation may stay unanswered.
	UnansweredAfter = 30 * 24 * time.Hour
	// LongToken is the longest validity of an API token that needs no remark.
	LongToken = 90 * 24 * time.Hour
	// FewAdmins administrators are never too many; above that, more than
	// AdminShare of the accounts are.
	FewAdmins  = 3
	AdminShare = 0.20
	// CertificateSoon and CertificateLate are the days a certificate still
	// has to run when it is pointed out, and when the check fails: the usual
	// automatic renewal comes at 30.
	CertificateSoon = 21
	CertificateLate = 7
	// maxItems is how many things one check lists; Check.More counts the rest.
	maxItems = 50
)

// Item is one thing a check found.
type Item struct {
	Label  string `json:"label"`
	Detail string `json:"detail"`
}

// Confirmation is a person's word that something was verified.
type Confirmation struct {
	By      string    `json:"by"`
	On      string    `json:"on"` // the day it was done, YYYY-MM-DD
	Note    string    `json:"note,omitempty"`
	Expires time.Time `json:"expires_at"`
}

// Check is one row of the page.
type Check struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Risk   Risk   `json:"risk"`
	Status Status `json:"status"`
	Found  string `json:"found"`
	// Fix says what to do; empty when nothing is to be done.
	Fix   string `json:"fix,omitempty"`
	Items []Item `json:"items"`
	More  int    `json:"more,omitempty"`
	// Link is the administration page that fixes it (a tab id), Doc the
	// section of the documentation.
	Link string `json:"link,omitempty"`
	Doc  string `json:"doc,omitempty"`
	// URL is a page elsewhere that helps, named by URLText: an https://
	// address, never one a tenant wrote.
	URL     string `json:"url,omitempty"`
	URLText string `json:"url_text,omitempty"`
	// ConfirmDays is how long a person's confirmation counts, for a check
	// that takes one; ConfirmText is what they confirm.
	ConfirmDays  int           `json:"confirm_days,omitempty"`
	ConfirmText  string        `json:"confirm_text,omitempty"`
	Confirmation *Confirmation `json:"confirmation,omitempty"`
}

// list puts items into c, the first maxItems of them.
func (c *Check) list(items []Item) {
	c.Items = items
	if c.Items == nil {
		c.Items = []Item{}
	}
	if len(items) > maxItems {
		c.Items, c.More = items[:maxItems], len(items)-maxItems
	}
}

// Sort puts what needs doing first: by status, then by risk, then as listed.
func Sort(checks []Check) {
	status := map[Status]int{Failed: 0, Attention: 1, Confirm: 2, Passed: 3, NotApplicable: 4}
	risk := map[Risk]int{High: 0, Medium: 1, Low: 2}
	sort.SliceStable(checks, func(i, j int) bool {
		if a, b := status[checks[i].Status], status[checks[j].Status]; a != b {
			return a < b
		}
		return risk[checks[i].Risk] < risk[checks[j].Risk]
	})
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func day(t time.Time) string { return t.UTC().Format("2 January 2006") }

// Person is an account of the tenant.
type Person struct {
	ID, Sub, Name, Email string
	Created              time.Time
	LastSeen             *time.Time // nil: never signed in
	Admin, Developer     bool       // in this tenant
}

func (p Person) label() string {
	if p.Name == "" || p.Name == p.Email {
		return p.Email
	}
	return p.Name + " · " + p.Email
}

func (p Person) idle(now time.Time) bool {
	return p.LastSeen != nil && now.Sub(*p.LastSeen) > UnusedAfter
}

// InactiveAccounts points out accounts nobody uses and invitations nobody
// accepted: each is a way in that no one would miss.
func InactiveAccounts(now time.Time, people []Person) Check {
	c := Check{Key: "inactive_accounts", Title: "Inactive accounts", Risk: Medium, Link: "users"}
	var idle, unanswered []Item
	for _, p := range people {
		switch {
		case p.idle(now):
			idle = append(idle, Item{p.label(), "last visit " + day(*p.LastSeen)})
		case p.LastSeen == nil && now.Sub(p.Created) > UnansweredAfter:
			unanswered = append(unanswered, Item{p.label(), "never signed in, added " + day(p.Created)})
		}
	}
	c.list(append(idle, unanswered...))
	if len(idle)+len(unanswered) == 0 {
		c.Status, c.Found = Passed, "Everyone with an account has used it in the last 90 days."
		return c
	}
	var parts []string
	if len(idle) > 0 {
		parts = append(parts, plural(len(idle), "account was", "accounts were")+" not used for 90 days")
	}
	if len(unanswered) > 0 {
		parts = append(parts, plural(len(unanswered), "invitation was", "invitations were")+" never accepted")
	}
	c.Status, c.Found = Attention, strings.Join(parts, "; ")+"."
	c.Fix = "Remove the access of people who left or never came. They can be added again at any time."
	return c
}

// Administrators points out too many administrators, and idle ones.
func Administrators(now time.Time, people []Person) Check {
	c := Check{Key: "administrators", Title: "Administrator access", Risk: High, Link: "users"}
	var admins, idle int
	var items []Item
	for _, p := range people {
		if !p.Admin && !p.Developer {
			continue
		}
		role, detail := "developer", ""
		if p.Admin {
			admins++
			role = "administrator"
		}
		if p.LastSeen == nil {
			detail = ", never signed in"
		} else if p.idle(now) {
			idle++
			detail = ", not here since " + day(*p.LastSeen)
		}
		items = append(items, Item{p.label(), role + detail})
	}
	c.list(items)
	tooMany := admins > FewAdmins && float64(admins) > AdminShare*float64(len(people))
	who := plural(admins, "administrator", "administrators") + " among " + plural(len(people), "account", "accounts")
	switch {
	case admins == 0 && len(people) > 0:
		c.Status, c.Found = Attention, "Nobody here holds the administrator role."
		c.Fix = "Give the administrator role to the person who looks after the accounts."
	case tooMany && idle > 0:
		c.Status, c.Found = Attention, who+", and "+plural(idle, "person", "people")+" with extended access not here for 90 days."
		c.Fix = "Keep the administrator and developer roles for the people who need them every week."
	case tooMany:
		c.Status, c.Found = Attention, who+": more than one in five."
		c.Fix = "Keep the administrator role for the people who need it every week; the others can work with a business role."
	case idle > 0:
		c.Status, c.Found = Attention, plural(idle, "person", "people")+" with administrator or developer access not here for 90 days."
		c.Fix = "Take the role away from people who no longer use it."
	default:
		c.Status, c.Found = Passed, who+"."
	}
	return c
}

// SignIn is how one administrator signs in, as the identity provider says.
type SignIn struct {
	OTP, Password bool
	Err           error
}

// TwoStep points out administrators who sign in with a password alone. It is
// a recommendation: nobody is made to set it up. external says the tenant has
// single sign-on, where the second step is the company's own: somebody has to
// say it is there.
// required says the tenant or the installation requires two-step sign-in
// (two_step.go): then an administrator without it fails the check, since the
// console stops them but their API tokens are not stopped.
func TwoStep(people []Person, how map[string]SignIn, external bool, conf *Confirmation, now time.Time, required bool) Check {
	c := Check{Key: "two_step", Title: "Two-step sign-in of administrators", Risk: High, Link: "users", Doc: "SECURITY_CHECK.md#sign-ins"}
	if how == nil {
		c.Status, c.Found = NotApplicable, "No identity provider is connected, as on a development stack."
		c.list(nil)
		return c
	}
	var without, unread, elsewhere, with int
	var items []Item
	for _, p := range people {
		if !p.Admin && !p.Developer {
			continue
		}
		s := how[p.Sub]
		switch {
		case s.Err != nil:
			unread++
			items = append(items, Item{p.label(), "could not be read"})
		case s.OTP:
			with++
		case s.Password:
			without++
			items = append(items, Item{p.label(), "password only"})
		default:
			elsewhere++
			items = append(items, Item{p.label(), "signs in through another provider, or has not signed in yet"})
		}
	}
	c.list(items)
	if external {
		c.ConfirmDays, c.ConfirmText = 180, "Our identity provider asks administrators for a second step."
		c.Confirmation = conf
	}
	switch {
	case without > 0 && required:
		c.Status = Failed
		c.Found = "Two-step sign-in is required, and " + plural(without, "person", "people") + " with administrator or developer access still sign in with a password alone: the console stops them until they set it up, but their API tokens are not stopped."
		c.Fix = "Make sure each sets it up (the account menu, Password and two-step sign-in), or reset it on People if they lost their phone; revoke the API tokens of anyone who cannot."
	case without > 0:
		c.Status = Attention
		c.Found = plural(without, "person", "people") + " with administrator or developer access signs in with a password alone."
		if without > 1 {
			c.Found = plural(without, "person", "people") + " with administrator or developer access sign in with a password alone."
		}
		c.Fix = "Ask them to turn it on: the account menu at the top right, then Password and two-step sign-in. It takes an authenticator app on a phone. Or require it of everyone: Sign-ins, Two-step sign-in."
	case unread > 0:
		c.Status, c.Found = Attention, "The sign-in service did not answer for "+plural(unread, "person", "people")+"."
		c.Fix = "Open this page again later. If it stays, the sign-in service needs a look."
	case external && elsewhere > 0 && (conf == nil || now.After(conf.Expires)):
		c.Status, c.Found = Confirm, "Your own identity provider signs people in, and whether it asks for a second step cannot be seen from here."
		c.Fix = "Check it there, then confirm."
	case with+elsewhere == 0:
		c.Status, c.Found = NotApplicable, "Nobody has administrator or developer access."
	case elsewhere > 0 && !external:
		c.Status, c.Found = Passed, "No administrator signs in with a password alone."
	default:
		c.Status, c.Found = Passed, "Every administrator and developer has a second step."
	}
	return c
}

// Token is a live personal API token of one of the tenant's people.
type Token struct {
	Owner, Name      string
	Write            bool
	Created, Expires time.Time
	LastUsed         *time.Time
}

// APITokens points out tokens nobody uses and tokens valid for long.
func APITokens(now time.Time, tokens []Token) Check {
	c := Check{Key: "api_tokens", Title: "API tokens", Risk: High, Link: "users"}
	var unused, long, write int
	var items []Item
	for _, t := range tokens {
		last := t.Created
		used := "never used"
		if t.LastUsed != nil {
			last, used = *t.LastUsed, "last used "+day(*t.LastUsed)
		}
		access := "read only"
		if t.Write {
			write++
			access = "may change data"
		}
		marks := []string{access, used}
		flagged := false
		if now.Sub(last) > UnusedAfter {
			unused++
			flagged = true
		}
		if t.Expires.Sub(t.Created) > LongToken+24*time.Hour {
			long++
			flagged = true
			marks = append(marks, "valid until "+day(t.Expires))
		}
		if flagged {
			items = append(items, Item{t.Owner + " · " + t.Name, strings.Join(marks, ", ")})
		}
	}
	c.list(items)
	if len(tokens) == 0 {
		c.Status, c.Found = Passed, "Nobody has an API token."
		return c
	}
	all := plural(len(tokens), "token", "tokens")
	if write > 0 {
		all += fmt.Sprintf(", %d of them may change data", write)
	}
	if unused == 0 && long == 0 {
		c.Status, c.Found = Passed, all+". All are in use and none is valid for more than 90 days."
		return c
	}
	var parts []string
	if unused > 0 {
		parts = append(parts, fmt.Sprintf("%d not used for 90 days", unused))
	}
	if long > 0 {
		parts = append(parts, fmt.Sprintf("%d valid for more than 90 days", long))
	}
	c.Status, c.Found = Attention, all+": "+strings.Join(parts, ", ")+"."
	c.Fix = "Revoke the tokens nobody uses, and make new ones for 90 days at most: in Users, open the person's menu, then API tokens."
	return c
}

// Joining is how people can get into a tenant without an invitation.
type Joining struct {
	SSO     bool     // single sign-on is on
	Creates bool     // it makes an account at the first sign-in
	Role    string   // with this role
	Domains []string // for these e-mail domains
}

// publicMail are domains anybody can have an address at.
var publicMail = map[string]bool{
	"gmail.com": true, "googlemail.com": true, "outlook.com": true, "hotmail.com": true, "live.com": true, "yahoo.com": true,
	"icloud.com": true, "me.com": true, "aol.com": true, "proton.me": true, "protonmail.com": true, "gmx.com": true, "gmx.de": true,
	"web.de": true, "mail.com": true, "zoho.com": true, "yandex.com": true, "yandex.ru": true, "mail.ru": true, "qq.com": true, "163.com": true,
}

// OpenDoors says who can get an account without an invitation.
func OpenDoors(j Joining) Check {
	c := Check{Key: "joining", Title: "Who can join without an invitation", Risk: High, Link: "sso"}
	c.list(nil)
	if !j.SSO || !j.Creates {
		c.Status, c.Found = Passed, "Nobody: an account exists only when an administrator makes it."
		return c
	}
	var public, items = []string{}, []Item{}
	for _, d := range j.Domains {
		d = strings.ToLower(strings.TrimSpace(d))
		detail := "gets the role " + strings.ReplaceAll(j.Role, "_", " ")
		if publicMail[d] {
			public = append(public, d)
			detail += "; anybody can have an address here"
		}
		items = append(items, Item{"Anyone at " + d, detail})
	}
	c.list(items)
	switch {
	case len(j.Domains) == 0:
		c.Status, c.Found = Passed, "Nobody: single sign-on makes accounts for the domains it lists, and it lists none."
	case len(public) > 0:
		c.Status, c.Found = Failed, "Anybody in the world can join: single sign-on makes an account for every address at "+strings.Join(public, ", ")+"."
		c.Fix = "Take the public e-mail domain off the list, or turn off making accounts at the first sign-in."
	case j.Role != "business_user":
		c.Status, c.Found = Attention, "People at your domains join by signing in, with more than a business user's access."
		c.Fix = "Let people join as business users, and give more access by hand."
	default:
		c.Status, c.Found = Passed, "Only people at "+strings.Join(j.Domains, ", ")+", through your own sign-in."
	}
	return c
}

// Connection is a stored way to another system.
type Connection struct {
	Name, Where string
	Created     time.Time
	LastRun     *time.Time
}

// Outside is everything that reaches out of the tenant, or into it.
type Outside struct {
	Connections  []Connection
	TenantAIKey  string // the provider whose key the tenant stored, or ""
	PersonalKeys int    // people with an AI key of their own
	// Assistants is how many people connected ChatGPT or Claude, and
	// AssistantsWrite how many of them let it change data. AssistantsUnread:
	// the sign-in service did not say.
	Assistants, AssistantsWrite int
	AssistantsUnread            bool
	// PersonalByProvider counts people's own keys per provider, and
	// AssistantsByClient connected people per connector host (its client).
	PersonalByProvider map[string]int
	AssistantsByClient map[string]int
}

// Integrations lists what is connected, and points out what nobody uses.
func Integrations(now time.Time, o Outside) Check {
	c := Check{Key: "integrations", Title: "Integrations and AI providers", Risk: Medium}
	var unused int
	var items []Item
	for _, x := range o.Connections {
		last, detail := x.Created, "never run"
		if x.LastRun != nil {
			last, detail = *x.LastRun, "last run "+day(*x.LastRun)
		}
		if now.Sub(last) > UnusedAfter {
			unused++
			detail += "; not used for 90 days"
		}
		items = append(items, Item{x.Name + " · " + x.Where, detail})
	}
	if o.TenantAIKey != "" {
		items = append(items, Item{"Shared AI key", "data of AI conversations goes to " + o.TenantAIKey})
	}
	if o.PersonalKeys > 0 {
		items = append(items, Item{"AI keys of their own", plural(o.PersonalKeys, "person", "people")})
	}
	if o.Assistants > 0 {
		detail := plural(o.Assistants, "person", "people") + "; it reads what they may see"
		if o.AssistantsWrite > 0 {
			detail += ", and for " + plural(o.AssistantsWrite, "person", "people") + " changes what they may change"
		}
		items = append(items, Item{"ChatGPT or Claude connected", detail})
	} else if o.AssistantsUnread {
		items = append(items, Item{"ChatGPT or Claude", "who connected one could not be read just now"})
	}
	c.list(items)
	switch {
	case len(items) == 0:
		c.Status, c.Found = Passed, "Nothing is connected."
	case unused > 0:
		c.Status, c.Found = Attention, plural(unused, "connection was", "connections were")+" not used for 90 days. Each still holds a password or key to another system."
		c.Fix = "Delete the connections nobody needs: a developer does it in Integrations."
	default:
		c.Status, c.Found = Passed, "Everything connected is in use. Check that you know each of these."
	}
	return c
}

// confirmed is a check only a person can answer.
func confirmed(c Check, days int, text, missing, fix string, conf *Confirmation, now time.Time) Check {
	c.ConfirmDays, c.ConfirmText, c.Confirmation = days, text, conf
	c.list(nil)
	switch {
	case conf == nil:
		c.Status, c.Found, c.Fix = Confirm, missing, fix
	case now.After(conf.Expires):
		c.Status, c.Found, c.Fix = Confirm, "Last confirmed for "+conf.On+". That is too long ago.", fix
	default:
		c.Status, c.Found = Passed, "Confirmed by "+conf.By+" for "+conf.On+"."
	}
	return c
}

// AccessReview asks a person to look through the accounts.
func AccessReview(conf *Confirmation, now time.Time) Check {
	return confirmed(Check{Key: "access_review", Title: "Access reviewed by a person", Risk: Medium, Link: "users"},
		90, "I went through the users and their roles, and each one should have the access they have.",
		"Nobody has confirmed that the list of people and their roles is right.",
		"Go through Users and their roles, then confirm. It counts for 90 days.", conf, now)
}

// KeyBackup asks whether the encryption keys are kept apart from the backups.
func KeyBackup(conf *Confirmation, now time.Time) Check {
	return confirmed(Check{Key: "key_backup", Title: "Encryption keys kept apart from backups", Risk: High, Doc: "SELF_HOSTING.md#security-checklist"},
		180, "A copy of the encryption keys is in a password manager, and not beside the database backups.",
		"Nobody has confirmed where the copy of the encryption keys is. Without it, stored passwords in a backup cannot be read.",
		"Put the keys in a password manager, then confirm. It counts for 180 days.", conf, now)
}

// Keys is the state of the installation's encryption keys.
type Keys struct {
	Secrets, Credentials, Tokens error    // why the key cannot be used; nil when it can
	Unencrypted                  int      // secrets stored in the clear
	Previous                     []string // previous keys still set, by variable
	OnPrevious                   int      // values only a previous key opens
	Unreadable                   int      // values no key opens
}

// EncryptionKeys checks the installation's keys.
func EncryptionKeys(k Keys) Check {
	c := Check{Key: "encryption_keys", Title: "Encryption keys", Risk: High, Doc: "SELF_HOSTING.md#security-checklist"}
	var items []Item
	for _, x := range []struct {
		what string
		err  error
	}{{"Stored AI and license keys", k.Secrets}, {"Passwords of integrations", k.Credentials}, {"API tokens", k.Tokens}} {
		if x.err != nil {
			items = append(items, Item{x.what, x.err.Error()})
		}
	}
	missing := len(items)
	if k.Unencrypted > 0 {
		items = append(items, Item{"Stored without encryption", plural(k.Unencrypted, "key", "keys")})
	}
	if k.Unreadable > 0 {
		items = append(items, Item{"Open under no key", plural(k.Unreadable, "value", "values") + ": enter them again"})
	}
	if k.OnPrevious > 0 {
		items = append(items, Item{"Still under the previous key", plural(k.OnPrevious, "value", "values")})
	}
	for _, v := range k.Previous {
		items = append(items, Item{"Previous key set", v})
	}
	c.list(items)
	switch {
	case missing > 0 || k.Unencrypted > 0:
		c.Status, c.Found = Failed, "Some secrets are stored without a usable encryption key."
		c.Fix = "Set the missing keys in the server's configuration and restart the gateway: it encrypts what is stored."
	case k.Unreadable > 0:
		c.Status, c.Found = Failed, plural(k.Unreadable, "stored value opens", "stored values open")+" under no key: the key was changed without keeping the one before."
		c.Fix = "Put the key they were sealed under in its _PREVIOUS setting and restart the gateway, or enter them again."
	case k.OnPrevious > 0:
		c.Status, c.Found = Attention, plural(k.OnPrevious, "value is", "values are")+" still sealed under the previous key."
		c.Fix = "Restart the gateway: at its start it seals them again under the new key."
	case len(k.Previous) > 0:
		c.Status, c.Found = Attention, "Everything is sealed under the new key, and the previous one is still set."
		c.Fix = "Remove " + strings.Join(k.Previous, " and ") + " from the server's configuration, and restart the gateway."
	default:
		c.Status, c.Found = Passed, "All keys are set, and everything secret is stored under them."
	}
	return c
}

// SignUp is who can make an account on the installation.
type SignUp struct {
	Open, Playground, TemporaryPasswords bool
}

// Registration says whether strangers can make a workspace.
func Registration(s SignUp) Check {
	c := Check{Key: "registration", Title: "Public sign-up", Risk: High, Doc: "SELF_HOSTING.md#security-checklist"}
	c.list(nil)
	switch {
	case s.Open && s.Playground:
		c.Status, c.Found = Passed, "Anyone can make a workspace of their own, as meant here. Nobody joins an existing one that way."
	case s.Open:
		c.Status, c.Found = Attention, "Anyone who reaches this server can make a workspace on it."
		c.Fix = "Unless you offer the platform to strangers, set SIGNUP_ENABLED=false."
	default:
		c.Status, c.Found = Passed, "Only administrators make accounts."
	}
	if s.TemporaryPasswords {
		c.list([]Item{{"First passwords are handed over by administrators", "TEMPORARY_PASSWORDS is on, because no e-mail relay is set"}})
	}
	return c
}

// Host is one public address of the installation, as it answered.
type Host struct {
	Name      string
	Local     bool  // localhost or plain http on a development stack
	Err       error // its HTTPS is not right: a certificate browsers refuse
	Unreached error // this server could not reach it: others may well
	OwnCA     bool  // its certificate is from an authority browsers do not know
	Expires   time.Time
	HSTS      bool
	Redirects bool // http:// leads to https://
	// PlainUntried: plain http could not be tried from this server.
	PlainUntried bool
}

// HTTPS checks the certificates and that nobody is left on plain http.
func HTTPS(now time.Time, hosts []Host) Check {
	c := Check{Key: "https", Title: "HTTPS and certificates", Risk: High, Doc: "SELF_HOSTING.md#https-only"}
	var items []Item
	worst, checked, unreached := Passed, 0, 0
	mark := func(s Status) {
		if s == Failed || worst == Passed {
			worst = s
		}
	}
	for _, h := range hosts {
		if h.Local {
			continue
		}
		checked++
		if h.Err != nil {
			mark(Failed)
			items = append(items, Item{h.Name, h.Err.Error()})
			continue
		}
		if h.Unreached != nil {
			mark(Attention)
			unreached++
			items = append(items, Item{h.Name, "not reached from this server: " + h.Unreached.Error()})
			continue
		}
		left := int(h.Expires.Sub(now).Hours() / 24)
		detail := fmt.Sprintf("certificate valid until %s", day(h.Expires))
		if left < CertificateLate {
			mark(Failed)
			detail += fmt.Sprintf(", only %s left", plural(left, "day", "days"))
		} else if left < CertificateSoon {
			mark(Attention)
			detail += fmt.Sprintf(", %s left", plural(left, "day", "days"))
		}
		if h.OwnCA {
			mark(Attention)
			detail += "; from your own certificate authority: browsers warn until its root certificate is installed"
		}
		if h.PlainUntried {
			detail += "; whether http:// leads to https:// cannot be tried from this server"
		} else if !h.Redirects {
			mark(Attention)
			detail += "; http:// does not lead to https://"
		}
		if !h.HSTS {
			mark(Attention)
			detail += "; browsers are not told to stay on HTTPS"
		}
		items = append(items, Item{h.Name, detail})
	}
	c.list(items)
	c.Status = worst
	switch {
	case checked == 0:
		c.Status, c.Found = NotApplicable, "This installation runs on this computer only."
	case worst == Failed:
		c.Found = "An address has no valid certificate, or it runs out within days."
		c.Fix = "Look at the proxy's log: a certificate renews by itself when ports 80 and 443 are open and the name leads here."
	case unreached > 0:
		c.Found = "This server could not reach every one of its own public addresses, so they could not all be checked."
		c.Fix = "Open them in a browser on another network. If they work there, only this server cannot reach itself, and nothing is wrong for the people who use it."
	case worst == Attention:
		c.Found = "The addresses answer over HTTPS, with something to improve."
		c.Fix = "The proxy settings of this release do all of this. An older or your own proxy file may lack them."
	default:
		c.Found = "Every address has a valid certificate, and browsers are told to stay on HTTPS."
	}
	return c
}
