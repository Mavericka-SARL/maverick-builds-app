package gateway

import (
	"context"
	"encoding/json"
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
	// looks for those events; each is told once (security_seen).
	secondStepLookBack = 24 * time.Hour
	newNetworkLookBack = time.Hour
	// knownNetworkFor is how far back a network counts as known: as long as
	// the sign-in records are kept.
	knownNetworkFor = signInKeep

	securityAddressTemplate    = "security_address_attempts"
	securitySecondStepTemplate = "security_second_step_removed"
	securityNewNetworkTemplate = "security_new_network"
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
	rows, err := s.control.Query(ctx, `
		SELECT ip_address, array_agg(DISTINCT user_sub), count(*), min(at), max(at)
		FROM platform.sign_in_event
		WHERE type = 'LOGIN_ERROR' AND user_sub = ANY($1) AND at > $2 AND ip_address <> ''
		GROUP BY ip_address HAVING count(DISTINCT user_sub) >= $3`, subs, now.Add(-failedSignInWindow), addressAccountsTenant)
	if err != nil {
		return err
	}
	type burst struct {
		ip          string
		subs        []string
		n           int
		first, last time.Time
	}
	bursts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (b burst, err error) {
		return b, r.Scan(&b.ip, &b.subs, &b.n, &b.first, &b.last)
	})
	if err != nil {
		return err
	}
	refs := make([]string, len(bursts))
	for i, b := range bursts {
		refs[i] = b.ip
	}
	news, err := claimSeen(ctx, db, tenant, "address_attempts", refs)
	if err != nil {
		return err
	}
	var name string
	_ = db.QueryRow(ctx, `SELECT name FROM core.customer WHERE id = $1::uuid`, tenant).Scan(&name)
	for _, b := range bursts {
		if !slices.Contains(news, b.ip) {
			continue
		}
		var names []string
		for _, sub := range b.subs {
			names = append(names, personName(bySub[sub]))
		}
		tellAdmins(ctx, db, people, "", "", securityAddressTemplate,
			fmt.Sprintf("One address tried %d accounts in “%s”", len(b.subs), oneLineName(name)),
			fmt.Sprintf("Between %s and %s UTC the address %s failed to sign in %d times to %d accounts of “%s”: %s. "+
				"Somebody may be trying a password at many accounts. Each account's own lock does not see it; "+
				"have these people choose new passwords and set up two-step sign-in, or require it. Every attempt is on the Sign-ins page.",
				b.first.UTC().Format("15:04"), b.last.UTC().Format("15:04"), b.ip, b.n, len(b.subs), oneLineName(name), strings.Join(names, ", ")))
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
	rows, err := control.Query(ctx, `
		SELECT ip_address, count(DISTINCT COALESCE(user_sub, lower(username))), count(*), min(at), max(at)
		FROM platform.sign_in_event
		WHERE type = 'LOGIN_ERROR' AND at > $1 AND ip_address <> ''
		GROUP BY ip_address HAVING count(DISTINCT COALESCE(user_sub, lower(username))) >= $2`, now.Add(-failedSignInWindow), addressAccountsInstallation)
	if err != nil {
		return err
	}
	type burst struct {
		ip          string
		names, n    int
		first, last time.Time
	}
	bursts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (b burst, err error) {
		return b, r.Scan(&b.ip, &b.names, &b.n, &b.first, &b.last)
	})
	if err != nil {
		return err
	}
	refs := make([]string, len(bursts))
	for i, b := range bursts {
		refs[i] = b.ip
	}
	if _, err := control.Exec(ctx, `DELETE FROM platform.installation_seen WHERE kind = 'address_attempts' AND ref <> ALL($1)`, refs); err != nil {
		return err
	}
	rows, err = control.Query(ctx, `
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
		if !slices.Contains(news, b.ip) {
			continue
		}
		subject := fmt.Sprintf("One address tried %d accounts on this installation", b.names)
		message := fmt.Sprintf("Between %s and %s UTC the address %s failed to sign in %d times, to %d different names. "+
			"Somebody may be trying a password at many accounts. The Sign-ins page (no tenant chosen) lists every attempt; "+
			"each tenant whose accounts were among them is told too. Sign-in attempts are limited per address at the proxy.",
			b.first.UTC().Format("15:04"), b.last.UTC().Format("15:04"), b.ip, b.n, b.names)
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
// the account. (A reset by another administrator is told where it is done.)
func (s *securityChecker) tellSecondStepRemoved(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil {
		return nil
	}
	subs, bySub := subsOf(people, true)
	if len(subs) == 0 {
		return nil
	}
	rows, err := s.control.Query(ctx, `
		SELECT id, user_sub, at, ip_address FROM platform.sign_in_event
		WHERE type IN ('REMOVE_TOTP', 'REMOVE_CREDENTIAL') AND user_sub = ANY($1) AND at > $2
		ORDER BY at`, subs, now.Add(-secondStepLookBack))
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
		WHERE e.type = 'LOGIN' AND e.user_sub = ANY($1) AND e.at > $2 AND e.ip_address <> ''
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
