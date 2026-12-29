package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
	"github.com/mavericks-engine/mavericks/pkg/wake"
)

// The watch over access (docs/SECURITY_CHECK.md): administrators hear of a new
// administrator or developer and of a new API token within a minute or so,
// and of a check that has just failed, at the latest a day later. It compares
// what is there with what it saw before (platform.security_seen) instead of
// being told by the routes that grant roles and make tokens: every way in is
// covered, a row written straight into the database included.

// Notification templates of the watch.
const (
	securityRoleTemplate   = "security_role_added"
	securityTokenTemplate  = "security_api_token"
	securityFailedTemplate = "security_check_failed"
	// securityTwoStepResetTemplate: an administrator removed a person's second step.
	securityTwoStepResetTemplate = "security_two_step_reset"
)

// securityResource is what its notifications open: the Security check page.
const securityResource = "security_check"

const (
	// SecurityWatchInterval is how often a database in use is looked at.
	SecurityWatchInterval = time.Minute
	// securityCheckEvery is how often the checks run by themselves.
	securityCheckEvery = 24 * time.Hour
)

// SecurityWatchDeps is what the watch needs besides a tenant's database.
type SecurityWatchDeps struct {
	Control                   *pgxpool.Pool
	Keycloak                  *keycloak.Client
	Signup                    SignupConfig
	MCP                       MCPConfig
	TemporaryPasswords        bool
	PublicURL, KeycloakPublic string
	// Updates is the update check the page uses too, so the two share one
	// answer a day; nil when it is off.
	Updates *UpdateCheck
	// Visit wakes a quiet tenant's background loops for one pass, without
	// recording activity (tenantdb.Router.Visit): its watch must tell of
	// repeated failed sign-ins although nobody uses it. Nil where every
	// tenant's loops run anyway (one shared database).
	Visit func(customerID string)
	// NewNetworkAlerts says whether the licence includes the alert of an
	// administrator signing in from a new network (Enterprise).
	NewNetworkAlerts func() bool
	// MailRelay is the SMTP host mail goes through; empty: none is set.
	MailRelay string
}

func (d SecurityWatchDeps) checker() *securityChecker {
	return &securityChecker{control: d.Control, kc: d.Keycloak, signup: d.Signup, mcp: d.MCP, temporaryPasswords: d.TemporaryPasswords,
		addresses: []string{d.PublicURL, d.KeycloakPublic}, probe: probeHTTPS, updates: d.Updates, expose: probeExposure,
		newNetworkAlerts: d.NewNetworkAlerts, mailRelay: d.MailRelay}
}

// RunSecurityWatch watches one database until ctx ends: the tenant customerID's
// own or, with "", the shared one with every tenant in it. Every replica runs
// it; a row in security_seen is claimed by one.
func RunSecurityWatch(ctx context.Context, db *pgxpool.Pool, customerID string, deps SecurityWatchDeps, log zerolog.Logger, gate wake.Gate) {
	s := deps.checker()
	for gate.Wait(ctx, SecurityWatchInterval) {
		tenants := []string{customerID}
		if customerID == "" {
			rows, err := db.Query(ctx, `SELECT id::text FROM core.customer ORDER BY created_at`)
			if err == nil {
				tenants, err = pgx.CollectRows(rows, pgx.RowTo[string])
			}
			if err != nil {
				log.Warn().Err(err).Msg("security watch: tenants not read")
				continue
			}
		}
		for _, t := range tenants {
			if err := s.watchTenant(ctx, db, t, time.Now()); err != nil && ctx.Err() == nil {
				log.Warn().Err(err).Str("tenant", t).Msg("security watch")
			}
		}
	}
}

// RunInstallationSecurityWatch copies the realm's sign-in events every minute
// (sign_ins.go) and runs the installation's own checks every day.
func RunInstallationSecurityWatch(ctx context.Context, deps SecurityWatchDeps, log zerolog.Logger) {
	s := deps.checker()
	gate := wake.Timer{}
	visited := map[string]time.Time{}
	for gate.Wait(ctx, SecurityWatchInterval) {
		// Sign-in events first, so each tenant's watch sees the newest.
		if err := s.pullSignIns(ctx, time.Now(), log); err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msg("security watch: sign-in events not kept")
		}
		if deps.Visit != nil {
			if err := visitTenantsUnderAttempts(ctx, deps.Control, deps.Visit, visited, time.Now()); err != nil && ctx.Err() == nil {
				log.Warn().Err(err).Msg("security watch: tenants with failed sign-ins not woken")
			}
		}
		if err := tellInstallationAddressAttempts(ctx, deps.Control, time.Now()); err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msg("security watch: addresses trying many accounts")
		}
		if err := tellInstallationSpreadAttempts(ctx, deps.Control, time.Now()); err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msg("security watch: failed sign-ins spread over many addresses")
		}
		if err := tellInstallationServerResets(ctx, deps.Control, time.Now()); err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msg("security watch: two-step resets made on the server")
		}
		if err := s.dailyChecks(ctx, deps.Control, "", time.Now()); err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msg("security watch: the installation")
		}
	}
}

// visitTenantsUnderAttempts wakes the tenants their watch has news for
// although nobody uses the workspace (a tenant's own database sleeps until
// then): an account with failedSignInBurst failed sign-ins within
// failedSignInWindow, an address that tried addressAccountsTenant accounts
// or more in that time (accounts of any tenant: the tenant's own watch
// counts its own), failed sign-ins spread over many addresses (spreadOf,
// across every tenant's accounts: each tenant's watch counts its own), a
// sign-in method added to or removed from an account, and a second step
// removed with the server's command. A tenant is visited for the same news
// again only after failedSignInQuiet.
// visited is the caller's, by news and tenant.
func visitTenantsUnderAttempts(ctx context.Context, control *pgxpool.Pool, visit func(string), visited map[string]time.Time, now time.Time) error {
	if control == nil {
		return nil
	}
	fs, err := recentSignInFailures(ctx, control, nil, now)
	if err != nil {
		return err
	}
	news := map[string][]string{} // account -> what it is news of
	for _, b := range accountBursts(fs) {
		news[b.key] = append(news[b.key], "failures "+b.key)
	}
	for _, b := range visitorBursts(fs, addressAccountsTenant, false) {
		for _, sub := range b.accounts {
			news[sub] = append(news[sub], "address "+b.key)
		}
	}
	// Spread: counted without leaving out the address bursts, so a tenant
	// whose own count reaches it is woken whatever the other tenants' did.
	if spread := burstsBy(withoutNames(fs), func(signInFailure) string { return "spread" }, false, spreadFailures, spreadAccounts); len(spread) > 0 {
		for _, sub := range spread[0].accounts {
			news[sub] = append(news[sub], "spread")
		}
	}
	methods, err := control.Query(ctx, `SELECT id, user_sub FROM platform.sign_in_event
		WHERE type IN ('UPDATE_CREDENTIAL', 'UPDATE_PASSWORD', 'UPDATE_TOTP', 'REMOVE_CREDENTIAL', 'REMOVE_TOTP')
		  AND user_sub IS NOT NULL AND copied_at > $1`, now.Add(-signInRecentFor))
	if err != nil {
		return err
	}
	if err := forEachRow(methods, func(r pgx.CollectableRow) error {
		var id, sub string
		if err := r.Scan(&id, &sub); err != nil {
			return err
		}
		news[sub] = append(news[sub], "method "+id)
		return nil
	}); err != nil {
		return err
	}
	resets, err := control.Query(ctx, `SELECT id::text, user_sub FROM platform.server_two_step_reset WHERE at > $1`, now.Add(-serverResetTold))
	if err != nil {
		return err
	}
	if err := forEachRow(resets, func(r pgx.CollectableRow) error {
		var id, sub string
		if err := r.Scan(&id, &sub); err != nil {
			return err
		}
		news[sub] = append(news[sub], "reset "+id)
		return nil
	}); err != nil {
		return err
	}
	if len(news) == 0 {
		return nil
	}
	subs := make([]string, 0, len(news))
	for sub := range news {
		subs = append(subs, sub)
	}
	rows, err := control.Query(ctx, `
		SELECT keycloak_sub, customer_id::text FROM platform.user_directory WHERE keycloak_sub = ANY($1)`, subs)
	if err != nil {
		return err
	}
	type hit struct{ sub, tenant string }
	hits, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (h hit, err error) { return h, r.Scan(&h.sub, &h.tenant) })
	if err != nil {
		return err
	}
	for key, at := range visited {
		if now.Sub(at) >= failedSignInQuiet {
			delete(visited, key)
		}
	}
	woken := map[string]bool{}
	for _, h := range hits {
		for _, n := range news[h.sub] {
			key := n + " " + h.tenant
			if _, ok := visited[key]; ok {
				continue
			}
			visited[key] = now
			if !woken[h.tenant] {
				woken[h.tenant] = true
				visit(h.tenant)
			}
		}
	}
	return nil
}

// forEachRow calls fn for each row, and closes them.
func forEachRow(rows pgx.Rows, fn func(pgx.CollectableRow) error) error {
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// watchTenant tells the tenant's administrators what is new since the last
// look, and runs the checks when a day has passed.
func (s *securityChecker) watchTenant(ctx context.Context, db *pgxpool.Pool, tenant string, now time.Time) error {
	rows, err := db.Query(ctx, securityPeopleSQL, tenant)
	if err != nil {
		return err
	}
	people, err := pgx.CollectRows(rows, scanSecurityPerson)
	if err != nil {
		return err
	}
	var first bool
	if err := db.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM platform.security_seen WHERE customer_id = $1::uuid AND kind = 'start')`, tenant).Scan(&first); err != nil {
		return err
	}
	roles, owners, tokens, err := s.accessNow(ctx, people)
	if err != nil {
		return err
	}
	newRoles, err := claimSeen(ctx, db, tenant, "role", roles)
	if err != nil {
		return err
	}
	newTokens, err := claimSeen(ctx, db, tenant, "token", tokens)
	if err != nil {
		return err
	}
	if first {
		// What is there at the first look is nobody's news.
		if _, err := claimSeen(ctx, db, tenant, "start", []string{"start"}); err != nil {
			return err
		}
	} else {
		var name string
		if err := db.QueryRow(ctx, `SELECT name FROM core.customer WHERE id = $1::uuid`, tenant).Scan(&name); err != nil {
			return err
		}
		name = oneLineName(name)
		byID, bySub := map[string]securitycheck.Person{}, map[string]securitycheck.Person{}
		for _, p := range people {
			byID[p.ID], bySub[p.Sub] = p, p
		}
		for _, ref := range newRoles {
			id, role, _ := strings.Cut(ref, " ")
			p := byID[id]
			word := "a developer"
			if role == "tenant_admin" {
				word = "an administrator"
			}
			tellAdmins(ctx, db, people, p.ID, "", securityRoleTemplate,
				fmt.Sprintf("%s is now %s", personName(p), word),
				fmt.Sprintf("%s (%s) was made %s of “%s”. If nobody meant to, take the role away in Users, and have every administrator change their password.", personName(p), p.Email, word, name))
		}
		for _, id := range newTokens {
			p := bySub[owners[id].sub]
			tellAdmins(ctx, db, people, "", p.ID, securityTokenTemplate,
				fmt.Sprintf("New API token of %s", personName(p)),
				fmt.Sprintf("The API token “%s” was made for %s (%s). It %s without signing in. If nobody meant to, revoke it in Users, in the person's menu.",
					oneLineName(owners[id].name), personName(p), p.Email, map[bool]string{true: "reads and changes data as them", false: "reads data as them"}[owners[id].write]))
		}
	}
	if err := s.tellSignInFailures(ctx, db, tenant, people, now); err != nil {
		return err
	}
	if err := s.tellAddressAttempts(ctx, db, tenant, people, now); err != nil {
		return err
	}
	if err := s.tellSpreadAttempts(ctx, db, tenant, people, now); err != nil {
		return err
	}
	if err := s.tellSecondStepRemoved(ctx, db, tenant, people, now); err != nil {
		return err
	}
	if err := s.tellSignInMethodAdded(ctx, db, tenant, people, now); err != nil {
		return err
	}
	if err := s.tellNewNetwork(ctx, db, tenant, people, now); err != nil {
		return err
	}
	if err := s.tellServerResets(ctx, db, tenant, people, now); err != nil {
		return err
	}
	return s.dailyChecks(ctx, db, tenant, now)
}

func scanSecurityPerson(row pgx.CollectableRow) (p securitycheck.Person, err error) {
	return p, row.Scan(&p.ID, &p.Sub, &p.Name, &p.Email, &p.Created, &p.LastSeen, &p.Admin, &p.Developer)
}

func personName(p securitycheck.Person) string {
	if n := oneLineName(p.Name); n != "" {
		return n
	}
	return p.Email
}

type tokenOwner struct {
	sub, name string
	write     bool
}

// accessNow is the administration roles people hold ("<user id> <role>") and
// their live API tokens, by id.
func (s *securityChecker) accessNow(ctx context.Context, people []securitycheck.Person) (roles []string, owners map[string]tokenOwner, tokens []string, err error) {
	var subs []string
	for _, p := range people {
		subs = append(subs, p.Sub)
		if p.Admin {
			roles = append(roles, p.ID+" tenant_admin")
		} else if p.Developer {
			roles = append(roles, p.ID+" developer")
		}
	}
	rows, err := s.control.Query(ctx, `SELECT id::text, keycloak_sub, name, access = 'write' FROM platform.api_token
		WHERE keycloak_sub = ANY($1) AND revoked_at IS NULL AND expires_at > now()`, subs)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	owners = map[string]tokenOwner{}
	for rows.Next() {
		var id string
		var o tokenOwner
		if err := rows.Scan(&id, &o.sub, &o.name, &o.write); err != nil {
			return nil, nil, nil, err
		}
		owners[id] = o
		tokens = append(tokens, id)
	}
	return roles, owners, tokens, rows.Err()
}

// claimSeen records refs and returns the ones no replica had recorded. A role
// no longer held is forgotten, so giving it again is news again.
func claimSeen(ctx context.Context, db *pgxpool.Pool, tenant, kind string, refs []string) ([]string, error) {
	if refs == nil {
		refs = []string{}
	}
	if _, err := db.Exec(ctx, `DELETE FROM platform.security_seen WHERE customer_id = $1::uuid AND kind = $2 AND ref <> ALL($3)`, tenant, kind, refs); err != nil {
		return nil, err
	}
	rows, err := db.Query(ctx, `
		INSERT INTO platform.security_seen (customer_id, kind, ref) SELECT $1::uuid, $2, unnest($3::text[])
		ON CONFLICT DO NOTHING RETURNING ref`, tenant, kind, refs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// tellAdmins notifies the tenant's administrators but except, and also, too:
// in the console and by e-mail, whatever the tenant chose for e-mail (the
// owner's rule, 2026-12-26), when the installation has a mail relay.
func tellAdmins(ctx context.Context, db *pgxpool.Pool, people []securitycheck.Person, except, also, template, subject, message string) {
	store := notification.NewStore(db)
	for _, p := range people {
		if (p.Admin && p.ID != except) || p.ID == also {
			_, _ = store.NotifyUrgent(ctx, p.ID, template, map[string]string{"subject": subject, "message": message}, securityResource, template)
		}
	}
}

// dailyChecks runs the checks of a tenant, or ("") of the installation, when
// the last run is a day old, and tells about the ones that have just failed.
func (s *securityChecker) dailyChecks(ctx context.Context, db *pgxpool.Pool, tenant string, now time.Time) error {
	var due bool
	if err := db.QueryRow(ctx, `SELECT COALESCE(max(checked_at) <= $2, true) FROM platform.security_result
		WHERE customer_id IS NOT DISTINCT FROM NULLIF($1, '')::uuid`, tenant, now.Add(-securityCheckEvery)).Scan(&due); err != nil || !due {
		return err
	}
	var checks []securitycheck.Check
	var err error
	if tenant == "" {
		checks, err = s.installationChecks(ctx, now)
	} else {
		checks, err = s.tenantChecks(ctx, db, tenant, now)
	}
	if err != nil {
		return err
	}
	return keepSecurityResults(ctx, db, tenant, checks, now)
}

// keepSecurityResults records the results and tells the administrators — of
// the tenant or, with "", of the platform — about each check that failed now
// and had not before.
func keepSecurityResults(ctx context.Context, db *pgxpool.Pool, tenant string, checks []securitycheck.Check, now time.Time) error {
	for _, c := range checks {
		var failedNow bool
		if err := db.QueryRow(ctx, `
			INSERT INTO platform.security_result AS r (customer_id, check_key, status, checked_at, changed_at)
			VALUES (NULLIF($1, '')::uuid, $2, $3, $4, $4)
			ON CONFLICT (customer_id, check_key) DO UPDATE SET status = EXCLUDED.status, checked_at = EXCLUDED.checked_at,
			    changed_at = CASE WHEN r.status = EXCLUDED.status THEN r.changed_at ELSE EXCLUDED.changed_at END
			RETURNING r.status = 'failed' AND r.changed_at = r.checked_at`,
			tenant, c.Key, string(c.Status), now.UTC().Truncate(time.Microsecond)).Scan(&failedNow); err != nil {
			return err
		}
		if !failedNow {
			continue
		}
		sql, args := `SELECT DISTINCT u.id::text FROM identity."user" u JOIN identity.role_assignment ra ON ra.user_id = u.id
			WHERE ra.role = 'platform_admin' AND NOT u.stand_in`, []any{}
		if tenant != "" {
			sql, args = `SELECT id FROM (`+securityPeopleSQL+`) p (id, sub, name, email, created, seen, admin, developer) WHERE admin`, []any{tenant}
		}
		rows, err := db.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		store := notification.NewStore(db)
		// By e-mail too where the administrators asked for it (security_alerts.go).
		notify := store.Notify
		if failedChecksByEmail(ctx, db, tenant) {
			notify = store.NotifyUrgent
		}
		for _, id := range ids {
			_, _ = notify(ctx, id, securityFailedTemplate, map[string]string{
				"subject": "Security check failed: " + c.Title, "message": strings.TrimSpace(c.Found + " " + c.Fix),
			}, securityResource, c.Key)
		}
	}
	return nil
}
