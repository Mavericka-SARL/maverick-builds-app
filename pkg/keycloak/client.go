// Package keycloak is a minimal admin client covering exactly what the
// console needs to manage users: create, look up, assign a realm role, send an
// invitation, and delete.
//
// It exists because creating a user in the console used to write only an
// application-side row, with a synthetic keycloak_sub of "admin-created-<email>".
// In dev that string doubles as an X-Dev-User persona, so the flow appeared to
// work. Under real authentication the token's `sub` is a UUID that can never
// equal it, so every console-created user got a bare 401 and the console gave
// no hint anything was wrong.
//
// Deliberately not a general-purpose Keycloak SDK. A handful of typed calls
// over net/http is easier to audit than a dependency that can do everything,
// and it keeps the blast radius of the credentials this holds obvious.
package keycloak

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Client talks to one realm's admin API as a service account.
//
// The service account is a confidential client granted only manage-users and
// view-users on realm-management — NOT the master realm administrator. A
// gateway compromised with master admin credentials owns every realm on the
// server, including the one protecting the admin console itself.
type Client struct {
	baseURL      string // in-cluster address, e.g. http://keycloak:8080
	realm        string
	clientID     string
	clientSecret string
	consoleURL   string // where an invitation link should land
	http         *http.Client

	mu       sync.Mutex
	token    string
	tokenExp time.Time

	// adminUser/adminPassword, set by NewAdmin only, sign in as a master
	// realm administrator instead of the service account: for operator
	// tools (cmd/connector-clients), never for the gateway.
	adminUser, adminPassword string
}

// New builds a client. All arguments are required except consoleURL, which is
// only used for invitation redirects; without it Keycloak falls back to the
// client's own configured base URL.
func New(baseURL, realm, clientID, clientSecret, consoleURL string) *Client {
	return &Client{
		baseURL:      strings.TrimSuffix(baseURL, "/"),
		realm:        realm,
		clientID:     clientID,
		clientSecret: clientSecret,
		consoleURL:   strings.TrimSuffix(consoleURL, "/"),
		http:         &http.Client{Timeout: 15 * time.Second},
	}
}

// NewAdmin builds a client that signs in to the master realm as an
// administrator (admin-cli, password grant) to manage realm. It is for
// operator tools that change the realm's configuration — the connector's
// OAuth clients — which the gateway's service account deliberately cannot.
func NewAdmin(baseURL, realm, adminUser, adminPassword string) *Client {
	c := New(baseURL, realm, "", "", "")
	c.adminUser, c.adminPassword = adminUser, adminPassword
	return c
}

// User is the subset of Keycloak's user representation this package uses.
type User struct {
	ID            string `json:"id,omitempty"`
	Username      string `json:"username"`
	Email         string `json:"email"`
	FirstName     string `json:"firstName,omitempty"`
	LastName      string `json:"lastName,omitempty"`
	Enabled       bool   `json:"enabled"`
	EmailVerified bool   `json:"emailVerified"`
	// Read only (AwaitsFirstSignIn): what the account must do at its next
	// sign-in, and the user federation (LDAP) it belongs to, if any.
	RequiredActions []string `json:"requiredActions,omitempty"`
	FederationLink  string   `json:"federationLink,omitempty"`
}

// accessToken returns a cached service-account token, refreshing when it is
// within 30s of expiry. Keycloak's default admin token lives 60s, so caching
// without a margin would routinely hand out a token that expires mid-request.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.tokenExp.Add(-30*time.Second)) {
		return c.token, nil
	}

	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.clientID},
		"client_secret": {c.clientSecret},
	}
	endpoint := fmt.Sprintf("%s/realms/%s/protocol/openid-connect/token", c.baseURL, c.realm)
	if c.adminUser != "" {
		form = url.Values{
			"grant_type": {"password"},
			"client_id":  {"admin-cli"},
			"username":   {c.adminUser},
			"password":   {c.adminPassword},
		}
		endpoint = c.baseURL + "/realms/master/protocol/openid-connect/token"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("request service-account token: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		if c.adminUser != "" {
			return "", fmt.Errorf("administrator token: %s (are the administrator user and password correct?)", resp.Status)
		}
		return "", fmt.Errorf("service-account token: %s (is KEYCLOAK_ADMIN_CLIENT_SECRET correct?)", resp.Status)
	}

	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode token response: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("service-account token response contained no access_token")
	}
	c.token = out.AccessToken
	c.tokenExp = time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)
	return c.token, nil
}

// result is what callers need from a response once its body has been consumed.
// Returning this rather than *http.Response means do always owns closing the
// body — with the response escaping, closing was split between do (when it
// decoded a body) and each caller (when it did not), which is the kind of
// divided ownership that eventually leaks one.
type result struct {
	StatusCode int
	// Location carries a created resource's URL; Keycloak returns the new
	// user's subject only in this header, with no response body.
	Location string
}

// do issues an authenticated admin-API request. body may be nil. The response
// body is decoded into out when out is non-nil, and closed either way.
// plainText is a request body sent as it is, as text/plain: what Keycloak
// takes for a credential's label.
type plainText string

// A 401 is tried once more with a new token: what a token may do is fixed when
// it is made, so one from before the account was given a permission (the admin
// API's scope, after an upgrade) is refused until it expires, for minutes.
func (c *Client) do(ctx context.Context, method, path string, body, out any) (result, error) {
	res, err := c.doOnce(ctx, method, path, body, out)
	if res.StatusCode == http.StatusUnauthorized {
		c.mu.Lock()
		c.token = ""
		c.mu.Unlock()
		res, err = c.doOnce(ctx, method, path, body, out)
	}
	return res, err
}

func (c *Client) doOnce(ctx context.Context, method, path string, body, out any) (result, error) {
	tok, err := c.accessToken(ctx)
	if err != nil {
		return result{}, err
	}

	var rdr *bytes.Reader
	contentType := "application/json"
	if text, ok := body.(plainText); ok {
		rdr, contentType = bytes.NewReader([]byte(text)), "text/plain"
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return result{}, fmt.Errorf("marshal request body: %w", err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}

	u := fmt.Sprintf("%s/admin/realms/%s%s", c.baseURL, c.realm, path)
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return result{}, fmt.Errorf("build %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return result{}, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	res := result{StatusCode: resp.StatusCode, Location: resp.Header.Get("Location")}

	if resp.StatusCode >= 300 {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized && c.adminUser == "" {
			// A fresh token refused: since 26.8.2 the admin API takes only tokens
			// with its own scope, which an upgraded realm's client lacks.
			hint = " (after an upgrade to Keycloak 26, run ./setup.sh keycloak, or scripts/keycloak-provisioning-setup.sh, once)"
		}
		return res, fmt.Errorf("%s %s: %s: %s%s", method, path, resp.Status, strings.TrimSpace(buf.String()), hint)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return res, fmt.Errorf("decode %s %s response: %w", method, path, err)
		}
	}
	return res, nil
}

// FindUserByEmail returns the Keycloak subject for an email, or "" if no such
// user exists. Used to make user creation idempotent: an account that already
// exists in Keycloak but not in the application database is a normal state
// after a partial failure, and must not become a hard error.
func (c *Client) FindUserByEmail(ctx context.Context, email string) (string, error) {
	var users []User
	path := "/users?exact=true&email=" + url.QueryEscape(email)
	if _, err := c.do(ctx, http.MethodGet, path, nil, &users); err != nil {
		return "", err
	}
	if len(users) == 0 {
		return "", nil
	}
	return users[0].ID, nil
}

// CreateUser creates an enabled account with no credentials and returns its
// subject. No password is set on purpose — the account is unusable until the
// invitation from SendInvite is completed, so a half-finished provisioning
// never leaves a login that works.
//
// emailVerified is false: the invitation's VERIFY_EMAIL action is what proves
// the address, and marking it verified up front would skip that.
func (c *Client) CreateUser(ctx context.Context, email, firstName, lastName string) (string, error) {
	first, last := strings.TrimSpace(firstName), strings.TrimSpace(lastName)
	res, err := c.do(ctx, http.MethodPost, "/users", User{
		Username:      email,
		Email:         email,
		FirstName:     first,
		LastName:      last,
		Enabled:       true,
		EmailVerified: false,
	}, nil)
	if err != nil {
		return "", err
	}

	// Keycloak returns 201 with the new user's URL in Location and no body.
	if loc := res.Location; loc != "" {
		if i := strings.LastIndex(loc, "/"); i >= 0 && i+1 < len(loc) {
			return loc[i+1:], nil
		}
	}
	// Some proxies strip Location; fall back to a lookup rather than failing a
	// creation that actually succeeded.
	return c.FindUserByEmail(ctx, email)
}

// AssignRealmRole grants a realm role by name. Roles the application uses map
// one-to-one onto identity.user_role.
func (c *Client) AssignRealmRole(ctx context.Context, sub, role string) error {
	var r struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/roles/"+url.PathEscape(role), nil, &r); err != nil {
		return fmt.Errorf("look up realm role %q: %w", role, err)
	}
	if _, err := c.do(ctx, http.MethodPost, "/users/"+url.PathEscape(sub)+"/role-mappings/realm",
		[]map[string]string{{"id": r.ID, "name": r.Name}}, nil); err != nil {
		return fmt.Errorf("assign realm role %q: %w", role, err)
	}
	return nil
}

// SendInvite emails a set-your-password link. This is the whole point of
// provisioning through Keycloak rather than handing out a generated password:
// the credential is chosen by its owner and never transits this system.
//
// Requires SMTP configured on the realm. Without it Keycloak returns an error
// rather than failing silently, which callers should surface — an invitation
// that was never sent looks exactly like one the recipient ignored.
func (c *Client) SendInvite(ctx context.Context, sub string, lifetime time.Duration) error {
	q := url.Values{}
	if c.consoleURL != "" {
		// Both are required together; Keycloak ignores redirect_uri without
		// a client_id and rejects a redirect the client does not permit.
		q.Set("redirect_uri", c.consoleURL+"/")
		q.Set("client_id", "mavericks-web")
	}
	if lifetime > 0 {
		q.Set("lifespan", fmt.Sprintf("%d", int(lifetime.Seconds())))
	}
	path := "/users/" + url.PathEscape(sub) + "/execute-actions-email"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	if _, err := c.do(ctx, http.MethodPut, path, []string{"UPDATE_PASSWORD", "VERIFY_EMAIL"}, nil); err != nil {
		return fmt.Errorf("send invitation email: %w", err)
	}
	return nil
}

// Invitation is what an invitation mail says it is (the realm's email theme,
// executeActions.ftl): a sign-up, the person's own request; or an
// invitation from By, to the workspace named Workspace when there is one.
type Invitation struct {
	SignUp    bool
	By        string
	Workspace string
}

// MarkInvitation records on the account what its next invitation mail says:
// the mvx_invitation, mvx_invited_by and mvx_workspace attributes, which the
// realm's user profile declares for administrators only. A realm that does
// not declare them drops them, and the mail reads neutrally.
//
// An update that names attributes replaces every attribute and profile
// field — sent alone, they cleared the account's name and e-mail (Keycloak
// 24, 2026-10-26) — so the account is read whole and written back whole.
func (c *Client) MarkInvitation(ctx context.Context, sub string, inv Invitation) error {
	var rep map[string]any
	if _, err := c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(sub), nil, &rep); err != nil {
		return fmt.Errorf("read user %s: %w", sub, err)
	}
	attrs, _ := rep["attributes"].(map[string]any)
	if attrs == nil {
		attrs = map[string]any{}
	}
	delete(attrs, "mvx_invited_by")
	delete(attrs, "mvx_workspace")
	if inv.SignUp {
		attrs["mvx_invitation"] = []string{"signup"}
	} else {
		attrs["mvx_invitation"] = []string{"invite"}
		if inv.By != "" {
			attrs["mvx_invited_by"] = []string{inv.By}
		}
		if inv.Workspace != "" {
			attrs["mvx_workspace"] = []string{inv.Workspace}
		}
	}
	rep["attributes"] = attrs
	if _, err := c.do(ctx, http.MethodPut, "/users/"+url.PathEscape(sub), rep, nil); err != nil {
		return fmt.Errorf("mark the invitation on user %s: %w", sub, err)
	}
	return nil
}

// HasPassword reports whether the account has a password: an account made
// by an invitation has none until the invitation is completed.
func (c *Client) HasPassword(ctx context.Context, sub string) (bool, error) {
	types, err := c.CredentialTypes(ctx, sub)
	return slices.Contains(types, "password"), err
}

// CredentialTypes is what the account can sign in with at Keycloak itself:
// "password", "otp" (an authenticator app), "webauthn" (a passkey). Empty for
// one that signs in through another identity provider only.
func (c *Client) CredentialTypes(ctx context.Context, sub string) ([]string, error) {
	var creds []struct {
		Type string `json:"type"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(sub)+"/credentials", nil, &creds); err != nil {
		return nil, err
	}
	types := make([]string, 0, len(creds))
	for _, cr := range creds {
		types = append(types, cr.Type)
	}
	return types, nil
}

// SetTemporaryPassword gives the account a password its owner must replace
// at their next sign-in: Keycloak adds the UPDATE_PASSWORD action itself.
// It is the way in on a deployment that sends no e-mail (the gateway's
// TEMPORARY_PASSWORDS). Unlike SendInvite, the credential passes through
// whoever hands it over, so callers set one only on an account they have just
// created or one with no sign-in of its own yet (AwaitsFirstSignIn).
func (c *Client) SetTemporaryPassword(ctx context.Context, sub, password string) error {
	body := map[string]any{"type": "password", "value": password, "temporary": true}
	if _, err := c.do(ctx, http.MethodPut, "/users/"+url.PathEscape(sub)+"/reset-password", body, nil); err != nil {
		return fmt.Errorf("set temporary password: %w", err)
	}
	return nil
}

// AdminPasswordLabel is the label SetAdminPassword gives the password it sets.
// Keycloak clears a credential's label whenever its password changes — the
// owner choosing their own, or anyone resetting it — so the label still
// being there means the account still holds the password an admin set
// (HoldsAdminPassword). Checked against Keycloak 24 on 2026-11-28.
const AdminPasswordLabel = "Set by a platform admin" //nolint:gosec // a label shown to people, not a password

// SetAdminPassword gives the account a password its owner keeps: no
// UPDATE_PASSWORD action, so they sign in with it as often as they need. It
// is a platform admin's way in for someone who cannot receive e-mail, such
// as a demo account; the credential is labelled AdminPasswordLabel, so the
// platform admin may later set a new one while it is still the one in use.
func (c *Client) SetAdminPassword(ctx context.Context, sub, password string) error {
	body := map[string]any{"type": "password", "value": password, "temporary": false}
	if _, err := c.do(ctx, http.MethodPut, "/users/"+url.PathEscape(sub)+"/reset-password", body, nil); err != nil {
		return fmt.Errorf("set password: %w", err)
	}
	var creds []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(sub)+"/credentials", nil, &creds); err != nil {
		return fmt.Errorf("label the password: %w", err)
	}
	for _, cr := range creds {
		if cr.Type != "password" {
			continue
		}
		path := "/users/" + url.PathEscape(sub) + "/credentials/" + url.PathEscape(cr.ID) + "/userLabel"
		if _, err := c.do(ctx, http.MethodPut, path, plainText(AdminPasswordLabel), nil); err != nil {
			return fmt.Errorf("label the password: %w", err)
		}
		return nil
	}
	return fmt.Errorf("label the password: no password credential on %s", sub)
}

// HoldsAdminPassword reports whether the account signs in only with the
// password an admin set (SetAdminPassword), unchanged since: its only
// credentials are passwords labelled AdminPasswordLabel, and it has no link
// to another identity provider or to a user federation. Whoever set that
// password may set a new one; an account holding one its owner chose may not.
func (c *Client) HoldsAdminPassword(ctx context.Context, sub string) (bool, error) {
	u, err := c.GetUser(ctx, sub)
	if err != nil {
		return false, err
	}
	if u == nil {
		return false, fmt.Errorf("identity provider account %s not found", sub)
	}
	if u.FederationLink != "" {
		return false, nil
	}
	links, err := c.FederatedIdentities(ctx, sub)
	if err != nil {
		return false, err
	}
	if len(links) > 0 {
		return false, nil
	}
	var creds []struct {
		Type      string `json:"type"`
		UserLabel string `json:"userLabel"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(sub)+"/credentials", nil, &creds); err != nil {
		return false, err
	}
	for _, cr := range creds {
		if cr.Type != "password" || cr.UserLabel != AdminPasswordLabel {
			return false, nil
		}
	}
	return len(creds) > 0, nil
}

// AwaitsFirstSignIn reports whether the account has no sign-in of its own
// yet: no credential at all, or only a password it must still replace; and
// no link to another identity provider or to a user federation, whose
// accounts sign in there. Only such an account may be given a temporary
// password — on any other, whoever set it could sign in as the owner.
func (c *Client) AwaitsFirstSignIn(ctx context.Context, sub string) (bool, error) {
	u, err := c.GetUser(ctx, sub)
	if err != nil {
		return false, err
	}
	if u == nil {
		return false, fmt.Errorf("identity provider account %s not found", sub)
	}
	if u.FederationLink != "" {
		return false, nil
	}
	links, err := c.FederatedIdentities(ctx, sub)
	if err != nil {
		return false, err
	}
	if len(links) > 0 {
		return false, nil
	}
	var creds []struct {
		Type string `json:"type"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(sub)+"/credentials", nil, &creds); err != nil {
		return false, err
	}
	pending := slices.Contains(u.RequiredActions, "UPDATE_PASSWORD")
	for _, cr := range creds {
		if cr.Type != "password" || !pending {
			return false, nil
		}
	}
	return true, nil
}

// SecondFactorTypes are the credentials that make the second step of a
// sign-in: an authenticator app, a passkey.
var SecondFactorTypes = []string{"otp", "webauthn", "webauthn-passwordless"}

// RemoveSecondFactors deletes the account's authenticator apps and passkeys,
// for someone who lost their phone, and says how many it removed. The
// password stays; where two-step sign-in is required, the person sets up a
// new one at their next sign-in.
func (c *Client) RemoveSecondFactors(ctx context.Context, sub string) (int, error) {
	var creds []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(sub)+"/credentials", nil, &creds); err != nil {
		return 0, err
	}
	n := 0
	for _, cr := range creds {
		if !slices.Contains(SecondFactorTypes, cr.Type) {
			continue
		}
		if _, err := c.do(ctx, http.MethodDelete, "/users/"+url.PathEscape(sub)+"/credentials/"+url.PathEscape(cr.ID), nil, nil); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// SignOut ends every session of the account, in every browser and app: its
// refresh tokens stop working, so a console signed in elsewhere has to sign
// in again (an access token it holds lasts its few minutes).
func (c *Client) SignOut(ctx context.Context, sub string) error {
	_, err := c.do(ctx, http.MethodPost, "/users/"+url.PathEscape(sub)+"/logout", nil, nil)
	return err
}

// Unlock lifts the wait Keycloak puts an account under after too many wrong
// passwords (its brute-force detection).
func (c *Client) Unlock(ctx context.Context, sub string) error {
	_, err := c.do(ctx, http.MethodDelete, "/attack-detection/brute-force/users/"+url.PathEscape(sub), nil, nil)
	return err
}

// SetTimeout replaces the 15-second limit on each call to the identity
// provider; tests use it to reach a timeout without waiting for it.
func (c *Client) SetTimeout(d time.Duration) { c.http.Timeout = d }

// DeleteUser removes the account. Used both when the console deletes a user
// and to undo a half-finished provisioning, so a failure partway through does
// not strand an orphan account that nothing in the application knows about.
func (c *Client) DeleteUser(ctx context.Context, sub string) error {
	_, err := c.do(ctx, http.MethodDelete, "/users/"+url.PathEscape(sub), nil, nil)
	return err
}

// SplitDisplayName maps a single display name onto Keycloak's first/last
// fields. Everything after the first space becomes the surname, so "Ana María
// Gómez" keeps "María Gómez" together rather than dropping a name part.
func SplitDisplayName(displayName string) (first, last string) {
	dn := strings.TrimSpace(displayName)
	if dn == "" {
		return "", ""
	}
	if i := strings.Index(dn, " "); i > 0 {
		return dn[:i], strings.TrimSpace(dn[i+1:])
	}
	return dn, ""
}
