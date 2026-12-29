package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// More alerts read from the copied sign-in events (docs/SECURITY_CHECK.md,
// "What administrators are told by themselves", 2026-12-27): one address
// trying many accounts, an administrator's second step removed, and
// (Enterprise) an administrator signing in from a network not seen before.

const (
	// addressAccountsTenant failed sign-ins from one address to as many of a
	// tenant's accounts within failedSignInWindow tell its administrators;
	// addressAccountsInstallation, counting names nobody has too, tell the
	// platform administrators.
	addressAccountsTenant       = 5
	addressAccountsInstallation = 10
	// secondStepLookBack and newNetworkLookBack are how far back the watch
	// looks for those events, by when they were copied, so one that arrives
	// late is told too; each is told once (security_seen).
	secondStepLookBack = 24 * time.Hour
	newNetworkLookBack = time.Hour
	// pairedRemovalWait: Keycloak 26 writes REMOVE_TOTP and REMOVE_CREDENTIAL
	// for one authenticator app removed, and REMOVE_CREDENTIAL alone for a
	// passkey. A REMOVE_TOTP is told only when no REMOVE_CREDENTIAL of the
	// same account came within pairedRemovalSpan of it, and only once it has
	// been copied this long, so its pair has had the time of a pull to come.
	pairedRemovalWait = signInPullFor + 5*time.Second
	pairedRemovalSpan = 10 * time.Second
	// knownNetworkFor is how far back a network counts as known: as long as
	// the sign-in records are kept.
	knownNetworkFor = signInKeep

	securityAddressTemplate    = "security_address_attempts"
	securitySecondStepTemplate = "security_second_step_removed"
	securityNewNetworkTemplate = "security_new_network"
	securityMethodTemplate     = "security_sign_in_method_added"
	securitySpreadTemplate     = "security_spread_attempts"

	// methodAddedLookBack is how far back the watch looks for a sign-in
	// method added, by when it was copied, as for one removed.
	methodAddedLookBack = secondStepLookBack
	// spreadFailures failed sign-ins to spreadAccounts accounts or more within
	// failedSignInWindow, from addresses none of which tried enough accounts
	// to be told of on its own (addressAccountsTenant, Installation), tell the
	// administrators: somebody trying passwords from many addresses at once,
	// a few at each account, which neither the account's alert nor the
	// address's sees. Names nobody has count as accounts across the
	// installation.
	spreadFailures = 30
	spreadAccounts = 10
)

// subsOf is the people's Keycloak ids, and the person of each; admins only
// when adminsOnly.
func subsOf(people []securitycheck.Person, adminsOnly bool) ([]string, map[string]securitycheck.Person) {
	subs, bySub := []string{}, map[string]securitycheck.Person{}
	for _, p := range people {
		if p.Sub != "" && (p.Admin || !adminsOnly) {
			subs, bySub[p.Sub] = append(subs, p.Sub), p
		}
	}
	return subs, bySub
}

// tellAddressAttempts tells a tenant's administrators of an address that
// failed to sign in to addressAccountsTenant or more of its accounts within
// failedSignInWindow: somebody trying one password at many accounts, which
// the account's own lock does not see. Once while it lasts.
func (s *securityChecker) tellAddressAttempts(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil {
		return nil
	}
	subs, bySub := subsOf(people, false)
	if len(subs) == 0 {
		return nil
	}
	fs, err := recentSignInFailures(ctx, s.control, subs, now)
	if err != nil {
		return err
	}
	bursts := visitorBursts(fs, addressAccountsTenant, false)
	refs := make([]string, len(bursts))
	for i, b := range bursts {
		refs[i] = b.key
	}
	news, err := claimSeen(ctx, db, tenant, "address_attempts", refs)
	if err != nil {
		return err
	}
	var name string
	_ = db.QueryRow(ctx, `SELECT name FROM core.customer WHERE id = $1::uuid`, tenant).Scan(&name)
	for _, b := range bursts {
		if !slices.Contains(news, b.key) {
			continue
		}
		var names []string
		for _, sub := range b.accounts {
			names = append(names, personName(bySub[sub]))
		}
		tellAdmins(ctx, db, people, "", "", securityAddressTemplate,
			fmt.Sprintf("One address tried %d accounts in “%s”", len(b.accounts), oneLineName(name)),
			fmt.Sprintf("Between %s and %s UTC %s failed to sign in %d times to %d accounts of “%s”: %s. "+
				"Somebody may be trying a password at many accounts. Each account's own lock does not see it; "+
				"have these people choose new passwords and set up two-step sign-in, or require it. Every attempt is on the Sign-ins page.",
				b.first.UTC().Format("15:04"), b.last.UTC().Format("15:04"), visitorWords(b.key), b.n, len(b.accounts), oneLineName(name), strings.Join(names, ", ")))
	}
	return nil
}

// tellInstallationAddressAttempts tells the platform administrators of an
// address that failed to sign in to addressAccountsInstallation or more
// names within failedSignInWindow, across the installation: names nobody has
// count too. Once while it lasts.
func tellInstallationAddressAttempts(ctx context.Context, control *pgxpool.Pool, now time.Time) error {
	if control == nil {
		return nil
	}
	fs, err := recentSignInFailures(ctx, control, nil, now)
	if err != nil {
		return err
	}
	bursts := visitorBursts(fs, addressAccountsInstallation, true)
	refs := make([]string, len(bursts))
	for i, b := range bursts {
		refs[i] = b.key
	}
	if _, err := control.Exec(ctx, `DELETE FROM platform.installation_seen WHERE kind = 'address_attempts' AND ref <> ALL($1)`, refs); err != nil {
		return err
	}
	rows, err := control.Query(ctx, `
		INSERT INTO platform.installation_seen (kind, ref) SELECT 'address_attempts', unnest($1::text[])
		ON CONFLICT DO NOTHING RETURNING ref`, refs)
	if err != nil {
		return err
	}
	news, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(news) == 0 {
		return err
	}
	admins, err := platformAdminIDs(ctx, control)
	if err != nil {
		return err
	}
	store := notification.NewStore(control)
	for _, b := range bursts {
		if !slices.Contains(news, b.key) {
			continue
		}
		subject := fmt.Sprintf("One address tried %d accounts on this installation", len(b.accounts))
		message := fmt.Sprintf("Between %s and %s UTC %s failed to sign in %d times, to %d different names. "+
			"Somebody may be trying a password at many accounts. The Sign-ins page (no tenant chosen) lists every attempt; "+
			"each tenant whose accounts were among them is told too. Sign-in attempts are limited per address at the proxy.",
			b.first.UTC().Format("15:04"), b.last.UTC().Format("15:04"), visitorWords(b.key), b.n, len(b.accounts))
		for _, id := range admins {
			_, _ = store.NotifyUrgent(ctx, id, securityAddressTemplate, map[string]string{"subject": subject, "message": message}, securityResource, securityAddressTemplate)
		}
	}
	return nil
}

// platformAdminIDs are the installation's platform administrators.
func platformAdminIDs(ctx context.Context, control *pgxpool.Pool) ([]string, error) {
	rows, err := control.Query(ctx, `SELECT DISTINCT u.id::text FROM identity."user" u JOIN identity.role_assignment ra ON ra.user_id = u.id
		WHERE ra.role = 'platform_admin' AND NOT u.stand_in`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// tellSecondStepRemoved tells a tenant's administrators, and the person, when
// an administrator's authenticator app or passkey is removed from their
// account page: whoever holds an administrator's password could do it to keep
// the account. Once for each removal, an app's two events together. (A reset
// by another administrator is told where it is done.)
func (s *securityChecker) tellSecondStepRemoved(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil {
		return nil
	}
	subs, bySub := subsOf(people, true)
	if len(subs) == 0 {
		return nil
	}
	rows, err := s.control.Query(ctx, `
		SELECT e.id, e.user_sub, e.at, e.ip_address FROM platform.sign_in_event e
		WHERE e.user_sub = ANY($1) AND e.copied_at > $2
		  AND (e.type = 'REMOVE_CREDENTIAL'
		       OR (e.type = 'REMOVE_TOTP' AND e.copied_at <= $3 AND NOT EXISTS (
		           SELECT 1 FROM platform.sign_in_event c
		           WHERE c.type = 'REMOVE_CREDENTIAL' AND c.user_sub = e.user_sub
		             AND c.at BETWEEN e.at - $4::interval AND e.at + $4::interval)))
		ORDER BY e.at`, subs, now.Add(-secondStepLookBack), now.Add(-pairedRemovalWait),
		fmt.Sprintf("%d seconds", int(pairedRemovalSpan.Seconds())))
	if err != nil {
		return err
	}
	type removal struct {
		id, sub, ip string
		at          time.Time
	}
	removals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x removal, err error) {
		return x, r.Scan(&x.id, &x.sub, &x.at, &x.ip)
	})
	if err != nil {
		return err
	}
	refs := make([]string, len(removals))
	for i, x := range removals {
		refs[i] = x.id
	}
	news, err := claimSeen(ctx, db, tenant, "second_step_removed", refs)
	if err != nil {
		return err
	}
	for _, x := range removals {
		if !slices.Contains(news, x.id) {
			continue
		}
		p := bySub[x.sub]
		from := ""
		if x.ip != "" {
			from = ", from " + x.ip
		}
		tellAdmins(ctx, db, people, "", p.ID, securitySecondStepTemplate,
			"An administrator's two-step sign-in was removed: "+personName(p),
			fmt.Sprintf("%s (%s), an administrator, removed an authenticator app or passkey from their account at %s UTC%s. "+
				"If it was not them, someone who knows their password may be keeping the account: disable it and look at its sign-ins on the Sign-ins page.",
				personName(p), p.Email, x.at.UTC().Format("2 January 15:04"), from))
	}
	return nil
}

// tellSignInMethodAdded tells a tenant's administrators, and the person, when
// an administrator's password is changed or an authenticator app or passkey
// added to their account: whoever holds an administrator's password could add
// their own second step and keep the account (2026-12-28). Once for each
// change. Keycloak 26 writes UPDATE_CREDENTIAL, which names the kind, at the
// same moment as the older UPDATE_PASSWORD or UPDATE_TOTP, a password set by a
// forgotten-password e-mail too (checked against Keycloak 26.8.3); one of the
// older events alone is told only when no UPDATE_CREDENTIAL of the account
// came within pairedRemovalSpan of it, once its pair has had the time of a
// pull to come. RESET_PASSWORD is not one: Keycloak may write it after the
// change it ends, and asking for the e-mail changes nothing
// (SEND_RESET_PASSWORD).
func (s *securityChecker) tellSignInMethodAdded(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil {
		return nil
	}
	subs, bySub := subsOf(people, true)
	if len(subs) == 0 {
		return nil
	}
	rows, err := s.control.Query(ctx, `
		SELECT e.id, e.user_sub, e.at, e.ip_address, e.type, e.credential_type FROM platform.sign_in_event e
		WHERE e.user_sub = ANY($1) AND e.copied_at > $2
		  AND (e.type = 'UPDATE_CREDENTIAL'
		       OR (e.type IN ('UPDATE_PASSWORD', 'UPDATE_TOTP') AND e.copied_at <= $3 AND NOT EXISTS (
		           SELECT 1 FROM platform.sign_in_event c
		           WHERE c.user_sub = e.user_sub AND c.at BETWEEN e.at - $4::interval AND e.at + $4::interval
		             AND (c.type = 'UPDATE_CREDENTIAL'
		                  OR (c.type IN ('UPDATE_PASSWORD', 'UPDATE_TOTP') AND (c.at, c.id) < (e.at, e.id))))))
		ORDER BY e.at`, subs, now.Add(-methodAddedLookBack), now.Add(-pairedRemovalWait),
		fmt.Sprintf("%d seconds", int(pairedRemovalSpan.Seconds())))
	if err != nil {
		return err
	}
	type change struct {
		id, sub, ip, typ, kind string
		at                     time.Time
	}
	changes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x change, err error) {
		return x, r.Scan(&x.id, &x.sub, &x.at, &x.ip, &x.typ, &x.kind)
	})
	if err != nil {
		return err
	}
	refs := make([]string, len(changes))
	for i, x := range changes {
		refs[i] = x.id
	}
	news, err := claimSeen(ctx, db, tenant, "sign_in_method_added", refs)
	if err != nil {
		return err
	}
	for _, x := range changes {
		if !slices.Contains(news, x.id) {
			continue
		}
		p := bySub[x.sub]
		what, did := methodWords(x.typ, x.kind)
		from := ""
		if x.ip != "" {
			from = ", from " + x.ip
		}
		tellAdmins(ctx, db, people, "", p.ID, securityMethodTemplate,
			what+": "+personName(p),
			fmt.Sprintf("%s (%s), an administrator, %s at %s UTC%s. If it was them, nothing needs doing. "+
				"If it was not, someone who knows their password may be taking the account over: disable it, reset its two-step sign-in on People, "+
				"and look at its sign-ins on the Sign-ins page.",
				personName(p), p.Email, did, x.at.UTC().Format("2 January 15:04"), from))
	}
	return nil
}

// methodWords names a sign-in method change for an alert: its subject's
// words, and what the person did.
func methodWords(typ, kind string) (what, did string) {
	switch {
	case kind == "password" || typ == "UPDATE_PASSWORD":
		return "An administrator's password was changed", "changed their password"
	case kind == "otp" || typ == "UPDATE_TOTP":
		return "An authenticator app was added to an administrator's account", "added an authenticator app to their account"
	case strings.HasPrefix(kind, "webauthn"):
		return "A passkey was added to an administrator's account", "added a passkey or security key to their account"
	}
	return "A sign-in method was added to an administrator's account", "added a way to sign in to their account"
}

// spreadOf finds failed sign-ins spread over many addresses: among the
// failures from visitors that are not themselves an address burst (those are
// told by tellAddressAttempts), the window of failedSignInWindow ending at a
// recent failure with the most failures, when it holds spreadFailures or more
// at spreadAccounts accounts or more. fs is oldest first; least is the
// address alert's count of accounts, names nobody has counting when names.
func spreadOf(fs []signInFailure, least int, names bool) (failureBurst, int, bool) {
	told := map[string]bool{}
	for _, b := range visitorBursts(fs, least, names) {
		told[b.key] = true
	}
	kept := make([]signInFailure, 0, len(fs))
	for _, f := range fs {
		if !told[f.visitor] && (names || !strings.HasPrefix(f.account, "name:")) {
			kept = append(kept, f)
		}
	}
	bursts := burstsBy(kept, func(signInFailure) string { return "spread" }, false, spreadFailures, spreadAccounts)
	if len(bursts) == 0 {
		return failureBurst{}, 0, false
	}
	b := bursts[0]
	visitors := map[string]bool{}
	for _, f := range kept {
		if !f.at.Before(b.first) && !f.at.After(b.last) {
			visitors[f.visitor] = true
		}
	}
	return b, len(visitors), true
}

// tellSpreadAttempts tells a tenant's administrators of failed sign-ins
// spread over many addresses (spreadOf): somebody trying passwords at many
// of its accounts from addresses that each stay under every other alert.
func (s *securityChecker) tellSpreadAttempts(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil {
		return nil
	}
	subs, bySub := subsOf(people, false)
	if len(subs) == 0 {
		return nil
	}
	fs, err := recentSignInFailures(ctx, s.control, subs, now)
	if err != nil {
		return err
	}
	b, visitors, ok := spreadOf(fs, addressAccountsTenant, false)
	var refs []string
	if ok {
		refs = []string{"spread"} // one while it lasts: gone from the look, the next is news
	}
	news, err := claimSeen(ctx, db, tenant, "spread_attempts", refs)
	if err != nil || len(news) == 0 {
		return err
	}
	var name string
	_ = db.QueryRow(ctx, `SELECT name FROM core.customer WHERE id = $1::uuid`, tenant).Scan(&name)
	var accounts []string
	for _, sub := range b.accounts {
		accounts = append(accounts, personName(bySub[sub]))
	}
	tellAdmins(ctx, db, people, "", "", securitySpreadTemplate,
		fmt.Sprintf("Failed sign-ins at %d accounts of “%s”, from %d addresses", len(b.accounts), oneLineName(name), visitors),
		fmt.Sprintf("Between %s and %s UTC there were %d failed sign-ins to %d accounts of “%s”, from %d different addresses: %s. "+
			"Somebody may be trying passwords from many addresses at once, a few at each account, which the per-address limit and the other alerts do not see. "+
			"Require two-step sign-in for the workspace, and have these people choose new passwords. Every attempt is on the Sign-ins page.",
			b.first.UTC().Format("15:04"), b.last.UTC().Format("15:04"), b.n, len(b.accounts), oneLineName(name), visitors, listWords(accounts, 10)))
	return nil
}

// tellInstallationSpreadAttempts tells the platform administrators of failed
// sign-ins spread over many addresses across the installation, names nobody
// has counting too. Once while it lasts.
func tellInstallationSpreadAttempts(ctx context.Context, control *pgxpool.Pool, now time.Time) error {
	if control == nil {
		return nil
	}
	fs, err := recentSignInFailures(ctx, control, nil, now)
	if err != nil {
		return err
	}
	b, visitors, ok := spreadOf(fs, addressAccountsInstallation, true)
	refs := []string{}
	if ok {
		refs = []string{"spread"}
	}
	if _, err := control.Exec(ctx, `DELETE FROM platform.installation_seen WHERE kind = 'spread_attempts' AND ref <> ALL($1)`, refs); err != nil {
		return err
	}
	if !ok {
		return nil
	}
	var claimed bool
	err = control.QueryRow(ctx, `INSERT INTO platform.installation_seen (kind, ref) VALUES ('spread_attempts', $1)
		ON CONFLICT DO NOTHING RETURNING true`, refs[0]).Scan(&claimed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // told already, here or by another replica
	}
	if err != nil {
		return err
	}
	admins, err := platformAdminIDs(ctx, control)
	if err != nil {
		return err
	}
	subject := fmt.Sprintf("Failed sign-ins at %d accounts on this installation, from %d addresses", len(b.accounts), visitors)
	message := fmt.Sprintf("Between %s and %s UTC there were %d failed sign-ins to %d different names, from %d different addresses. "+
		"Somebody may be trying passwords from many addresses at once, which the per-address limit and the other alerts do not see. "+
		"The Sign-ins page (no tenant chosen) lists every attempt; each tenant with enough of its accounts among them is told too.",
		b.first.UTC().Format("15:04"), b.last.UTC().Format("15:04"), b.n, len(b.accounts), visitors)
	store := notification.NewStore(control)
	for _, id := range admins {
		_, _ = store.NotifyUrgent(ctx, id, securitySpreadTemplate, map[string]string{"subject": subject, "message": message}, securityResource, securitySpreadTemplate)
	}
	return nil
}

// listWords joins names for an alert, the first most of them, then how many
// more.
func listWords(names []string, most int) string {
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}

// tellNewNetwork tells a tenant's administrators, and the person, when an
// administrator signs in from a network none of their sign-ins of the last
// knownNetworkFor came from (Enterprise). A first sign-in on record is no
// news: there is nothing to compare it with.
func (s *securityChecker) tellNewNetwork(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil || s.newNetworkAlerts == nil || !s.newNetworkAlerts() {
		return nil
	}
	subs, bySub := subsOf(people, true)
	if len(subs) == 0 {
		return nil
	}
	rows, err := s.control.Query(ctx, `
		SELECT e.id, e.user_sub, e.at, e.ip_address,
		       COALESCE((SELECT array_agg(DISTINCT p.ip_address) FROM platform.sign_in_event p
		                 WHERE p.type = 'LOGIN' AND p.user_sub = e.user_sub AND p.at < e.at AND p.at > e.at - $3::interval AND p.ip_address <> ''), '{}')
		FROM platform.sign_in_event e
		WHERE e.type = 'LOGIN' AND e.user_sub = ANY($1) AND e.copied_at > $2 AND e.ip_address <> ''
		ORDER BY e.at`, subs, now.Add(-newNetworkLookBack), fmt.Sprintf("%d seconds", int(knownNetworkFor.Seconds())))
	if err != nil {
		return err
	}
	type signIn struct {
		id, sub, ip string
		at          time.Time
		before      []string
	}
	signIns, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x signIn, err error) {
		return x, r.Scan(&x.id, &x.sub, &x.at, &x.ip, &x.before)
	})
	if err != nil {
		return err
	}
	var fresh []signIn
	refs := []string{}
	for _, x := range signIns {
		if len(x.before) == 0 {
			continue
		}
		known := false
		for _, ip := range x.before {
			if sameNetwork(ip, x.ip) {
				known = true
				break
			}
		}
		if !known {
			fresh, refs = append(fresh, x), append(refs, x.id)
		}
	}
	news, err := claimSeen(ctx, db, tenant, "new_network", refs)
	if err != nil {
		return err
	}
	for _, x := range fresh {
		if !slices.Contains(news, x.id) {
			continue
		}
		p := bySub[x.sub]
		tellAdmins(ctx, db, people, "", p.ID, securityNewNetworkTemplate,
			"An administrator signed in from a new network: "+personName(p),
			fmt.Sprintf("%s (%s), an administrator, signed in at %s UTC from %s, a network none of their sign-ins of the last %d days came from. "+
				"If it was them (travel, a new office, a phone network), nothing is to be done. If not, disable the account and look at its sign-ins on the Sign-ins page.",
				personName(p), p.Email, x.at.UTC().Format("2 January 15:04"), x.ip, int(knownNetworkFor.Hours()/24)))
	}
	return nil
}

// sameNetwork says whether two addresses are of one network: the same /24
// for IPv4, the same /48 for IPv6, which is what an office or a home keeps
// while its provider moves the address within it.
func sameNetwork(a, b string) bool {
	x, y := net.ParseIP(strings.TrimSpace(a)), net.ParseIP(strings.TrimSpace(b))
	if x == nil || y == nil {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	if x4, y4 := x.To4(), y.To4(); x4 != nil || y4 != nil {
		return x4 != nil && y4 != nil && x4.Mask(net.CIDRMask(24, 32)).Equal(y4.Mask(net.CIDRMask(24, 32)))
	}
	return x.Mask(net.CIDRMask(48, 128)).Equal(y.Mask(net.CIDRMask(48, 128)))
}

// failedChecksByEmail says whether a check that starts to fail is e-mailed
// to the administrators whatever the tenant chose for e-mail ("" the
// installation's own checks): their choice on the Security check page.
func failedChecksByEmail(ctx context.Context, db *pgxpool.Pool, tenant string) bool {
	var on bool
	_ = db.QueryRow(ctx, `SELECT COALESCE((SELECT failed_checks_by_email FROM platform.security_alert_settings
		WHERE customer_id IS NOT DISTINCT FROM NULLIF($1, '')::uuid), false)`, tenant).Scan(&on)
	return on
}

// securityAlertSettings is GET/PUT /api/admin/security-alerts: whether a
// check that starts to fail is e-mailed too, for the tenant or (a platform
// administrator with no tenant chosen) the installation.
type securityAlertSettings struct {
	Scope               string `json:"scope"`
	FailedChecksByEmail bool   `json:"failed_checks_by_email"`
}

func (h *handler) securityAlertsHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, tenant, ok := h.securityScope(w, r)
	if !ok {
		return
	}
	db, cid := h.db.Control(), any(nil)
	if tenant != "" {
		db, cid = h.db.For(ctx), tenant
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		var body struct {
			FailedChecksByEmail *bool `json:"failed_checks_by_email"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.FailedChecksByEmail == nil {
			jsonErr(w, fmt.Errorf("invalid body: failed_checks_by_email (true or false) is required"), http.StatusBadRequest)
			return
		}
		if _, err := db.Exec(ctx, `
			INSERT INTO platform.security_alert_settings (customer_id, failed_checks_by_email, updated_by, updated_at) VALUES ($1::uuid, $2, $3::uuid, now())
			ON CONFLICT (customer_id) DO UPDATE SET failed_checks_by_email = EXCLUDED.failed_checks_by_email, updated_by = EXCLUDED.updated_by, updated_at = now()`,
			cid, *body.FailedChecksByEmail, emptyAsNull(act.UserID)); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		resource := tenant
		if resource == "" {
			resource = "installation"
		}
		auditlog.Log(ctx, db, h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventSecurityAlertsUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "security_alerts", ResourceID: resource,
			Metadata: map[string]string{"failed_checks_by_email": boolWord(*body.FailedChecksByEmail)},
		})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	scope := "tenant"
	if tenant == "" {
		scope = "installation"
	}
	jsonOK(w, securityAlertSettings{Scope: scope, FailedChecksByEmail: failedChecksByEmail(ctx, db, tenant)})
}
