// Tests that a deployment with no e-mail (TEMPORARY_PASSWORDS) can add people:
// a new account gets a temporary password instead of an invitation, and no
// account that already signs in its own way is ever given one.
package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

func withTemporaryPasswords(d *Deps) { d.TemporaryPasswords = true }

var temporaryPasswordShape = regexp.MustCompile(`^[A-HJ-NP-Za-km-np-z2-9]{4}(-[A-HJ-NP-Za-km-np-z2-9]{4}){3}$`)

func TestNewTemporaryPasswordShape(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		pw, err := newTemporaryPassword()
		if err != nil {
			t.Fatal(err)
		}
		if !temporaryPasswordShape.MatchString(pw) {
			t.Fatalf("password %q is not four groups of four unambiguous characters", pw)
		}
		if seen[pw] {
			t.Fatalf("password %q generated twice", pw)
		}
		seen[pw] = true
	}
}

// The reported case: a self-hosted deployment with no SMTP relay could add
// nobody, because the invitation e-mail failed and rolled the creation back.
func TestCreateUserGivesTemporaryPasswordWithoutEmail(t *testing.T) {
	idp := newFakeIDP(t)
	idp.failInvite = true // no relay: any invitation would fail
	f := setupProvFixture(t, idp, withTemporaryPasswords)

	status, body := f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "anna@temp.test", "first_name": "Anna", "last_name": "V", "role": "developer",
	})
	if status != http.StatusOK {
		t.Fatalf("create user = %d, body %v", status, body)
	}
	pw, _ := body["temporary_password"].(string)
	if !temporaryPasswordShape.MatchString(pw) {
		t.Fatalf("temporary_password = %q, want a generated password", body["temporary_password"])
	}
	if body["invited"] != false {
		t.Errorf("invited = %v, want false: no e-mail was sent", body["invited"])
	}
	sub := f.subFor(t, "anna@temp.test")
	if idp.passwords[sub] != pw || !idp.pending[sub] {
		t.Errorf("identity provider holds password %q (temporary %v), want the returned one, temporary",
			idp.passwords[sub], idp.pending[sub])
	}
	if len(idp.invited) != 0 {
		t.Errorf("invitations sent = %v, want none", idp.invited)
	}
}

// A refused password undoes the creation as a failed invitation does.
func TestCreateUserRollsBackWhenTemporaryPasswordIsRefused(t *testing.T) {
	idp := newFakeIDP(t)
	idp.failReset = true
	f := setupProvFixture(t, idp, withTemporaryPasswords)

	status, body := f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "refused@temp.test", "first_name": "Re", "last_name": "Fused", "role": "developer",
	})
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body %v", status, body)
	}
	if sub := f.subFor(t, "refused@temp.test"); sub != "" {
		t.Errorf("an application user row survived (sub %q)", sub)
	}
	if len(idp.users) != 0 {
		t.Errorf("identity provider still holds %v", idp.users)
	}
}

// An account that already exists and signs in with its own password is
// adopted without one: setting it would let the caller sign in as its owner.
// One left without a sign-in of its own (a half-finished creation) gets one.
func TestCreateUserGivesNoTemporaryPasswordToAnAccountThatSignsIn(t *testing.T) {
	idp := newFakeIDP(t)
	f := setupProvFixture(t, idp, withTemporaryPasswords)
	ctx := context.Background()

	owned, err := idp.client().CreateUser(ctx, "owned@temp.test", "Own", "Password")
	if err != nil {
		t.Fatal(err)
	}
	idp.passwords[owned] = "chosen-by-owner"
	status, body := f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "owned@temp.test", "first_name": "Own", "last_name": "Password", "role": "developer",
	})
	if status != http.StatusOK {
		t.Fatalf("create over an owned account = %d, body %v", status, body)
	}
	if _, ok := body["temporary_password"]; ok || idp.passwords[owned] != "chosen-by-owner" {
		t.Errorf("an account with its own password was given one: reply %v, password now %q", body, idp.passwords[owned])
	}

	bare, err := idp.client().CreateUser(ctx, "bare@temp.test", "Half", "Finished")
	if err != nil {
		t.Fatal(err)
	}
	status, body = f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "bare@temp.test", "first_name": "Half", "last_name": "Finished", "role": "developer",
	})
	if status != http.StatusOK || body["temporary_password"] == nil || idp.passwords[bare] != body["temporary_password"] {
		t.Errorf("an account with no sign-in of its own: status %d, reply %v, password %q", status, body, idp.passwords[bare])
	}
}

func TestReissueTemporaryPassword(t *testing.T) {
	idp := newFakeIDP(t)
	f := setupProvFixture(t, idp, withTemporaryPasswords)

	_, body := f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "lost@temp.test", "first_name": "Lost", "last_name": "It", "role": "developer",
	})
	userID, _ := body["id"].(string)
	first, _ := body["temporary_password"].(string)
	sub := f.subFor(t, "lost@temp.test")

	// Lost before it was used: a new one replaces it.
	status, out := f.do(t, "POST", "/api/admin/users/"+userID+"/temporary-password", nil)
	if status != http.StatusOK {
		t.Fatalf("reissue = %d, body %v", status, out)
	}
	second, _ := out["temporary_password"].(string)
	if second == "" || second == first || idp.passwords[sub] != second || !idp.pending[sub] {
		t.Errorf("reissued %q (first %q); identity provider holds %q, temporary %v", second, first, idp.passwords[sub], idp.pending[sub])
	}

	// Once they have chosen their own, it is theirs.
	idp.passwords[sub], idp.pending[sub] = "chosen-by-owner", false
	status, out = f.do(t, "POST", "/api/admin/users/"+userID+"/temporary-password", nil)
	if status != http.StatusConflict || idp.passwords[sub] != "chosen-by-owner" {
		t.Errorf("reissue over an own password = %d (%v), password now %q", status, out, idp.passwords[sub])
	}

	// Nor to someone who signs in through another identity provider.
	idp.passwords[sub] = ""
	idp.linked[sub] = true
	if status, out = f.do(t, "POST", "/api/admin/users/"+userID+"/temporary-password", nil); status != http.StatusConflict {
		t.Errorf("reissue for a brokered account = %d (%v), want 409", status, out)
	}
}

// Without the setting, and wherever tenants do not trust one another, the
// invitation e-mail stays the way in unless a platform admin asks otherwise
// (TestPlatformAdminAsksForTemporaryPassword); anyone else is offered no
// temporary password (TestTemporaryPasswordOnRequestIsPlatformAdminOnly).
func TestTemporaryPasswordsOnlyWhereOptedIn(t *testing.T) {
	for name, opt := range map[string]func(*Deps){
		"not set":    func(*Deps) {},
		"sign-up":    func(d *Deps) { d.TemporaryPasswords, d.Signup.Enabled = true, true },
		"playground": func(d *Deps) { d.TemporaryPasswords, d.Signup.Playground = true, true },
	} {
		t.Run(name, func(t *testing.T) {
			idp := newFakeIDP(t)
			f := setupProvFixture(t, idp, opt)
			status, body := f.do(t, "POST", "/api/admin/users", map[string]any{
				"email": "invited@temp.test", "first_name": "In", "last_name": "Vited", "role": "developer",
			})
			if status != http.StatusOK || body["invited"] != true || body["temporary_password"] != nil || len(idp.invited) != 1 {
				t.Fatalf("create = %d, body %v, invitations %v: want an invitation and no password", status, body, idp.invited)
			}
			if len(idp.passwords) != 0 {
				t.Errorf("passwords set: %v", idp.passwords)
			}
		})
	}
}

// The list offers the new password where it would offer a new invitation.
func TestUserListOffersTemporaryPasswordInsteadOfReinvite(t *testing.T) {
	idp := newFakeIDP(t)
	f := setupProvFixture(t, idp, withTemporaryPasswords)
	_, _ = f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "listed@temp.test", "first_name": "Li", "last_name": "Sted", "role": "developer",
	})

	req, _ := http.NewRequestWithContext(context.Background(), "GET", f.srv.URL+"/api/admin/users", nil)
	req.Header.Set("X-Dev-User", f.adminSub)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var users []struct {
		Email       string             `json:"email"`
		Permissions accountPermissions `json:"permissions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&users); err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if u.Email == "listed@temp.test" {
			if !u.Permissions.TemporaryPassword || u.Permissions.Reinvite {
				t.Errorf("permissions = %+v, want temporary_password and no reinvite", u.Permissions)
			}
			return
		}
	}
	t.Fatalf("listed@temp.test not in the list")
}

func onPlayground(d *Deps) { d.Signup.Playground = true }

// Owner 2026-11-28: on the Playground, which sends invitations, a platform
// admin sets up an account it hands over itself — a demo account — with a
// temporary password and no e-mail. Asked for, never by default.
func TestPlatformAdminAsksForTemporaryPassword(t *testing.T) {
	idp := newFakeIDP(t)
	f := setupProvFixture(t, idp, onPlayground)

	status, body := f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "demo@temp.test", "first_name": "Demo", "last_name": "Account", "role": "developer",
		"temporary_password": true,
	})
	if status != http.StatusOK {
		t.Fatalf("create = %d, body %v", status, body)
	}
	// Kept, not replaced at the first sign-in (owner 2026-11-28: someone
	// with no e-mail signs in with it as often as they need), and labelled
	// as a platform admin's.
	pw, _ := body["temporary_password"].(string)
	sub := f.subFor(t, "demo@temp.test")
	if !temporaryPasswordShape.MatchString(pw) || idp.passwords[sub] != pw || idp.pending[sub] || idp.labels[sub] != keycloak.AdminPasswordLabel {
		t.Fatalf("password %q; identity provider holds %q (must replace %v, label %q), want it kept and labelled",
			pw, idp.passwords[sub], idp.pending[sub], idp.labels[sub])
	}
	if body["invited"] != false || len(idp.invited) != 0 {
		t.Errorf("invited = %v, invitations %v: want no e-mail", body["invited"], idp.invited)
	}

	// The list offers a new one beside the invitation, and it is given —
	// before the first sign-in and after it, while the account still holds
	// the password a platform admin set: its owner has no e-mail to reset
	// it with.
	userID, _ := body["id"].(string)
	if p := f.listedPermissions(t, "demo@temp.test"); !p.TemporaryPassword || !p.Reinvite {
		t.Errorf("permissions = %+v, want temporary_password and reinvite", p)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE identity.user SET last_seen_at = now() WHERE id = $1::uuid`, userID); err != nil {
		t.Fatal(err)
	}
	if p := f.listedPermissions(t, "demo@temp.test"); !p.TemporaryPassword || !p.Reinvite {
		t.Errorf("permissions after signing in with it = %+v, want temporary_password and reinvite", p)
	}
	status, out := f.do(t, "POST", "/api/admin/users/"+userID+"/temporary-password", nil)
	second, _ := out["temporary_password"].(string)
	if status != http.StatusOK || second == pw || idp.passwords[sub] != second || idp.pending[sub] || idp.labels[sub] != keycloak.AdminPasswordLabel {
		t.Fatalf("new password = %d (%v); identity provider holds %q (must replace %v, label %q)",
			status, out, idp.passwords[sub], idp.pending[sub], idp.labels[sub])
	}
	// …never once the person chose their own (which clears the label), and
	// the list stops offering it then.
	idp.passwords[sub], idp.pending[sub] = "chosen-by-owner", false
	delete(idp.labels, sub)
	status, out = f.do(t, "POST", "/api/admin/users/"+userID+"/temporary-password", nil)
	if msg, _ := out["error"].(string); status != http.StatusConflict || idp.passwords[sub] != "chosen-by-owner" || !strings.Contains(msg, "Forgot password?") {
		t.Errorf("new password over an own one = %d (%v), password now %q", status, out, idp.passwords[sub])
	}
	if p := f.listedPermissions(t, "demo@temp.test"); p.TemporaryPassword || !p.Reinvite {
		t.Errorf("permissions once they chose their own = %+v, want reinvite only", p)
	}
	// Nor is an account that signs in its own way given one by re-creating it.
	status, body = f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "demo@temp.test", "first_name": "Demo", "last_name": "Account", "role": "developer",
		"temporary_password": true,
	})
	if _, ok := body["temporary_password"]; status != http.StatusOK || ok || idp.passwords[sub] != "chosen-by-owner" {
		t.Errorf("re-create over an own password = %d (%v), password now %q", status, body, idp.passwords[sub])
	}

	// Without asking, the invitation as before.
	status, body = f.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "invited@temp.test", "first_name": "In", "last_name": "Vited", "role": "developer",
	})
	if status != http.StatusOK || body["invited"] != true || body["temporary_password"] != nil || len(idp.invited) != 1 {
		t.Errorf("create without asking = %d, body %v, invitations %v", status, body, idp.invited)
	}
}

// Anyone else on such a deployment is refused, before anything is made: a
// tenant admin would hold a password to an address nobody proved.
func TestTemporaryPasswordOnRequestIsPlatformAdminOnly(t *testing.T) {
	idp := newFakeIDP(t)
	f := setupProvFixture(t, idp, onPlayground)
	ctx := context.Background()
	var cust, ws, ta string
	_ = f.pool.QueryRow(ctx, `INSERT INTO core.customer (name, plan) VALUES ('Acme', 'enterprise') RETURNING id::text`).Scan(&cust)
	_ = f.pool.QueryRow(ctx, `INSERT INTO core.workspace (customer_id, name) VALUES ($1::uuid, 'ws') RETURNING id::text`, cust).Scan(&ws)
	if err := f.pool.QueryRow(ctx, `INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
		VALUES ('temp-ta', 'ta@acme.test', 'TA', $1::uuid) RETURNING id::text`, cust).Scan(&ta); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO identity.role_assignment (user_id, role, workspace_id) VALUES ($1::uuid, 'tenant_admin', $2::uuid)`, ta, ws); err != nil {
		t.Fatal(err)
	}
	admin := *f
	admin.adminSub = "temp-ta"

	status, body := admin.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "taken@temp.test", "first_name": "Ta", "last_name": "Ken", "role": "developer", "workspace_id": ws,
		"temporary_password": true,
	})
	if status != http.StatusForbidden {
		t.Fatalf("tenant admin asking = %d (%v), want 403", status, body)
	}
	if f.subFor(t, "taken@temp.test") != "" || len(idp.users) != 0 || len(idp.passwords) != 0 {
		t.Errorf("something was made: row %q, identity provider %v, passwords %v", f.subFor(t, "taken@temp.test"), idp.users, idp.passwords)
	}

	// Its invitation still works, and gives it no reissue.
	status, body = admin.do(t, "POST", "/api/admin/users", map[string]any{
		"email": "invitee@temp.test", "first_name": "In", "last_name": "Vitee", "role": "developer", "workspace_id": ws,
	})
	if status != http.StatusOK || body["invited"] != true {
		t.Fatalf("tenant admin invitation = %d (%v)", status, body)
	}
	userID, _ := body["id"].(string)
	if status, out := admin.do(t, "POST", "/api/admin/users/"+userID+"/temporary-password", nil); status != http.StatusConflict {
		t.Errorf("tenant admin reissue = %d (%v), want 409", status, out)
	}
	if p := admin.listedPermissions(t, "invitee@temp.test"); p.TemporaryPassword || !p.Reinvite {
		t.Errorf("tenant admin's permissions = %+v, want reinvite only", p)
	}
	if len(idp.passwords) != 0 {
		t.Errorf("passwords set: %v", idp.passwords)
	}
}

// /api/me says whether the deployment gives every new account a password, so
// the console offers the choice only where there is one.
func TestMeSaysWhetherDeploymentGivesTemporaryPasswords(t *testing.T) {
	for name, tc := range map[string]struct {
		opt  func(*Deps)
		want any
	}{
		"temporary passwords": {withTemporaryPasswords, true},
		"playground":          {onPlayground, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := setupProvFixture(t, newFakeIDP(t), tc.opt)
			status, me := f.do(t, "GET", "/api/me", nil)
			if status != http.StatusOK || me["temporary_passwords"] != tc.want {
				t.Errorf("/api/me = %d, temporary_passwords %v, want %v", status, me["temporary_passwords"], tc.want)
			}
		})
	}
}

// listedPermissions is the account's permissions in the caller's users list.
func (f *provFixture) listedPermissions(t *testing.T, email string) accountPermissions {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", f.srv.URL+"/api/admin/users", nil)
	req.Header.Set("X-Dev-User", f.adminSub)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var users []struct {
		Email       string             `json:"email"`
		Permissions accountPermissions `json:"permissions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&users); err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if u.Email == email {
			return u.Permissions
		}
	}
	t.Fatalf("%s not in the list", email)
	return accountPermissions{}
}
