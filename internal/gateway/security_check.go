package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/buildinfo"
	"github.com/mavericks-engine/mavericks/internal/integration"
	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/internal/tokenhash"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
	"github.com/mavericks-engine/mavericks/pkg/license"
)

// securityChecker gathers what the rules of internal/securitycheck look at.
type securityChecker struct {
	control *pgxpool.Pool
	kc      *keycloak.Client // nil on a development stack
	signup  SignupConfig
	mcp     MCPConfig
	// temporaryPasswords: administrators hand over first passwords.
	temporaryPasswords bool
	// addresses are the installation's public ones: the console, sign-in.
	addresses []string
	// probe asks one of them over HTTPS and plain http.
	probe func(ctx context.Context, address string) securitycheck.Host
	// updates asks which release is the newest; nil when the operator did
	// not turn the update check on.
	updates *UpdateCheck
	// expose tries what the network reaches on the console's and the
	// sign-in service's public addresses (probeExposure).
	expose func(ctx context.Context, consoleURL, authURL string) securitycheck.Exposure
	// hosting is where the installation keeps data, as its operator states
	// it (LEGAL_HOSTING); dedicated: a database per tenant.
	hosting   string
	dedicated bool
	// newNetworkAlerts says whether the licence includes the alert of an
	// administrator signing in from a new network (Enterprise); nil: no.
	newNetworkAlerts func() bool
	// mailRelay is the SMTP host mail goes through; empty: none is set.
	mailRelay string
	// pullFor bounds one copy of the realm's sign-in events; zero is
	// signInPullFor (tests set it shorter).
	pullFor time.Duration
}

func (h *handler) securityChecker() *securityChecker {
	return &securityChecker{
		control: h.db.Control(), kc: h.kc, signup: h.signupCfg, mcp: h.mcp, temporaryPasswords: h.tempPasswords,
		addresses: []string{h.publicURL, h.kcPublicURL}, probe: probeHTTPS, updates: h.updates, expose: probeExposure,
		hosting: strings.TrimSpace(h.legalCfg.Hosting), dedicated: h.db.Router() != nil,
		newNetworkAlerts: func() bool { return h.lic != nil && h.lic.Has(license.FeatureNewNetworkAlert) },
		mailRelay:        h.mailRelay,
	}
}

// securityPeopleSQL is the tenant $1's accounts, and whether each holds an
// administration role there, by the rules of adminTiersSQL.
const securityPeopleSQL = `
	WITH held AS (
	    SELECT u.id, u.customer_id AS home, ra.role::text AS role, ra.workspace_id IS NULL AS whole, w.customer_id AS tenant
	    FROM identity."user" u
	    LEFT JOIN identity.role_assignment ra ON ra.user_id = u.id
	    LEFT JOIN core.workspace w ON w.id = ra.workspace_id
	    WHERE NOT u.stand_in
	)
	SELECT u.id::text, u.keycloak_sub, u.display_name, u.email, u.created_at, GREATEST(u.last_seen_at, u.last_login_at),
	       EXISTS (SELECT 1 FROM held x WHERE x.id = u.id AND x.role = 'tenant_admin'
	               AND (x.tenant = $1::uuid OR (x.whole AND (x.home = $1::uuid OR x.home IS NULL)))),
	       EXISTS (SELECT 1 FROM held x WHERE x.id = u.id AND x.role = 'developer'
	               AND (x.tenant = $1::uuid OR (x.whole AND x.home = $1::uuid)))
	FROM identity."user" u
	WHERE u.id IN (SELECT id FROM held WHERE home = $1::uuid OR tenant = $1::uuid)
	ORDER BY lower(u.display_name), lower(u.email)`

// tenantChecks runs the checks of one tenant; db is the tenant's database.
// webhookOf is where the tenant's notifications are posted.
func (s *securityChecker) webhookOf(ctx context.Context, db *pgxpool.Pool, tenant string) securitycheck.Webhook {
	set, found, err := notification.NewStore(db).GetSettings(ctx, tenant)
	if err != nil || !found {
		return securitycheck.Webhook{}
	}
	return securitycheck.Webhook{Enabled: set.WebhookEnabled, URL: set.WebhookURL, Secret: set.HasWebhookSecret}
}

// twoStepRequired says whether the tenant, or the installation for every
// tenant, requires two-step sign-in (two_step.go's sign_in_policy rows).
func (s *securityChecker) twoStepRequired(ctx context.Context, db *pgxpool.Pool, tenant string) bool {
	var on bool
	_ = db.QueryRow(ctx, `SELECT COALESCE((SELECT require_two_step FROM platform.sign_in_policy WHERE customer_id = $1::uuid), false)`, tenant).Scan(&on)
	if !on && s.control != nil {
		_ = s.control.QueryRow(ctx, `SELECT COALESCE((SELECT require_two_step FROM platform.sign_in_policy WHERE customer_id IS NULL), false)`).Scan(&on)
	}
	return on
}

func (s *securityChecker) tenantChecks(ctx context.Context, db *pgxpool.Pool, tenant string, now time.Time) ([]securitycheck.Check, error) {
	rows, err := db.Query(ctx, securityPeopleSQL, tenant)
	if err != nil {
		return nil, fmt.Errorf("read the accounts: %w", err)
	}
	people, err := pgx.CollectRows(rows, scanSecurityPerson)
	if err != nil {
		return nil, fmt.Errorf("read the accounts: %w", err)
	}
	conf, err := securityConfirmations(ctx, db, tenant)
	if err != nil {
		return nil, err
	}
	tokens, err := s.tokens(ctx, tenant, people)
	if err != nil {
		return nil, err
	}
	var join securitycheck.Joining
	if err := db.QueryRow(ctx, `
		SELECT enabled AND alias <> '', jit_provisioning, default_role::text, allowed_domains
		FROM identity.sso_provider WHERE customer_id = $1::uuid`, tenant).
		Scan(&join.SSO, &join.Creates, &join.Role, &join.Domains); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("read single sign-on: %w", err)
	}
	outside, err := securityOutside(ctx, db, tenant, people)
	if err != nil {
		return nil, err
	}
	s.assistants(ctx, people, &outside)
	return []securitycheck.Check{
		securitycheck.Administrators(now, people),
		securitycheck.TwoStep(people, s.signIns(ctx, people), join.SSO, conf["two_step"], now, s.twoStepRequired(ctx, db, tenant)),
		securitycheck.APITokens(now, tokens),
		securitycheck.OpenDoors(join),
		securitycheck.InactiveAccounts(now, people),
		securitycheck.Integrations(now, outside),
		securitycheck.DataAndAI(s.dataAI(ctx, db, tenant, outside)),
		securitycheck.AccessReview(conf["access_review"], now),
		securitycheck.Webhooks(s.webhookOf(ctx, db, tenant)),
		securitycheck.PenTest(conf["pen_test"], now, false, s.signup.Playground),
	}, nil
}

// signIns asks the identity provider how each administrator and developer
// signs in; nil without one.
func (s *securityChecker) signIns(ctx context.Context, people []securitycheck.Person) map[string]securitycheck.SignIn {
	if s.kc == nil {
		return nil
	}
	var asked []securitycheck.Person
	for _, p := range people {
		if p.Admin || p.Developer {
			asked = append(asked, p)
		}
	}
	out := map[string]securitycheck.SignIn{}
	askEach(ctx, asked, func(ctx context.Context, p securitycheck.Person) func() {
		types, err := s.kc.CredentialTypes(ctx, p.Sub)
		return func() {
			out[p.Sub] = securitycheck.SignIn{
				OTP:      slices.Contains(types, "otp") || slices.Contains(types, "webauthn"),
				Password: slices.Contains(types, "password"), Err: err,
			}
		}
	})
	return out
}

// askEach asks the identity provider about each person, five at a time and
// 15 seconds at most; what ask returns runs one at a time, to note the answer.
func askEach(ctx context.Context, people []securitycheck.Person, ask func(context.Context, securitycheck.Person) func()) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 5)
	for _, p := range people {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			note := ask(ctx, p)
			mu.Lock()
			defer mu.Unlock()
			note()
		}()
	}
	wg.Wait()
}

// maxAssistantPeople is for how many people the sign-in service is asked
// which chat apps they connected: one question each.
const maxAssistantPeople = 200

// assistants counts who connected ChatGPT or Claude, where the installation
// offers it.
func (s *securityChecker) assistants(ctx context.Context, people []securitycheck.Person, o *securitycheck.Outside) {
	if s.kc == nil || !s.mcp.Enabled {
		return
	}
	if len(people) > maxAssistantPeople {
		o.AssistantsUnread = true
		return
	}
	clients, write := s.mcp.clients(), cmpOr(s.mcp.WriteScope, DefaultMCPWriteScope)
	askEach(ctx, people, func(ctx context.Context, p securitycheck.Person) func() {
		consents, err := s.kc.UserConsents(ctx, p.Sub)
		return func() {
			o.AssistantsUnread = o.AssistantsUnread || err != nil
			connected, writes := false, false
			for _, c := range consents {
				if slices.Contains(clients, c.ClientID) {
					connected = true
					writes = writes || slices.Contains(c.GrantedClientScopes, write)
					if o.AssistantsByClient == nil {
						o.AssistantsByClient = map[string]int{}
					}
					o.AssistantsByClient[c.ClientID]++
				}
			}
			if connected {
				o.Assistants++
			}
			if writes {
				o.AssistantsWrite++
			}
		}
	})
}

// tokens is the live API tokens of people that work in tenant.
func (s *securityChecker) tokens(ctx context.Context, tenant string, people []securitycheck.Person) ([]securitycheck.Token, error) {
	owner, subs := map[string]string{}, make([]string, 0, len(people))
	for _, p := range people {
		owner[p.Sub] = p.Email
		subs = append(subs, p.Sub)
	}
	rows, err := s.control.Query(ctx, `
		SELECT t.keycloak_sub, t.name, t.access = 'write', t.created_at, t.expires_at, t.last_used_at
		FROM platform.api_token t
		WHERE t.keycloak_sub = ANY($1) AND t.revoked_at IS NULL AND t.expires_at > now()
		  AND NOT EXISTS (SELECT 1 FROM platform.api_token_tenant_block b WHERE b.token_id = t.id AND b.customer_id = $2::uuid)
		ORDER BY t.created_at`, subs, tenant)
	if err != nil {
		return nil, fmt.Errorf("read the API tokens: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (t securitycheck.Token, err error) {
		var sub string
		err = row.Scan(&sub, &t.Name, &t.Write, &t.Created, &t.Expires, &t.LastUsed)
		t.Owner = owner[sub]
		return t, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the API tokens: %w", err)
	}
	return out, nil
}

// securityOutside is what is connected to the tenant.
func securityOutside(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person) (securitycheck.Outside, error) {
	var o securitycheck.Outside
	rows, err := db.Query(ctx, `
		SELECT c.name, a.name, c.created_at,
		       (SELECT max(COALESCE(r.finished_at, r.created_at)) FROM model.integration_def d
		        JOIN model.integration_run r ON r.integration_id = d.id
		        WHERE d.connection_id = c.id AND NOT r.dry_run)
		FROM model.integration_connection c
		JOIN core.application a ON a.id = c.application_id
		JOIN core.workspace w ON w.id = a.workspace_id
		WHERE w.customer_id = $1::uuid ORDER BY lower(c.name), a.name`, tenant)
	if err != nil {
		return o, fmt.Errorf("read the connections: %w", err)
	}
	if o.Connections, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (c securitycheck.Connection, err error) {
		return c, row.Scan(&c.Name, &c.Where, &c.Created, &c.LastRun)
	}); err != nil {
		return o, fmt.Errorf("read the connections: %w", err)
	}
	if err := db.QueryRow(ctx, `SELECT provider FROM ai_assistant.tenant_llm_settings WHERE customer_id = $1::uuid AND api_key_enc <> ''`, tenant).
		Scan(&o.TenantAIKey); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return o, fmt.Errorf("read the AI settings: %w", err)
	}
	ids := make([]string, 0, len(people))
	for _, p := range people {
		ids = append(ids, p.ID)
	}
	krows, err := db.Query(ctx, `SELECT coalesce(nullif(provider, ''), 'openai'), count(*) FROM ai_assistant.llm_settings
		WHERE api_key_enc <> '' AND user_id::text = ANY($1) GROUP BY 1`, ids)
	if err != nil {
		return o, fmt.Errorf("read the AI settings: %w", err)
	}
	o.PersonalByProvider = map[string]int{}
	for krows.Next() {
		var provider string
		var n int
		if err := krows.Scan(&provider, &n); err != nil {
			krows.Close()
			return o, fmt.Errorf("read the AI settings: %w", err)
		}
		o.PersonalByProvider[provider] += n
		o.PersonalKeys += n
	}
	krows.Close()
	if err := krows.Err(); err != nil {
		return o, fmt.Errorf("read the AI settings: %w", err)
	}
	return o, nil
}

// installationChecks runs the checks of the installation itself.
func (s *securityChecker) installationChecks(ctx context.Context, now time.Time) ([]securitycheck.Check, error) {
	conf, err := securityConfirmations(ctx, s.control, "")
	if err != nil {
		return nil, err
	}
	keys := securitycheck.Keys{Secrets: secretbox.CheckKey(false), Tokens: tokenhash.CheckConfig(false)}
	if len(os.Getenv("INTEGRATION_CRED_KEY")) < 32 {
		keys.Credentials = errors.New("INTEGRATION_CRED_KEY is not set, or shorter than 32 characters: connections with a password cannot be saved")
	}
	// The control database stands for all: at every start the gateway
	// encrypts what it finds in each tenant's too (EncryptStoredSecrets), and
	// seals again under the new key what only the previous one opens
	// (ResealStoredSecrets).
	for _, c := range storedSecrets {
		var n int
		if err := s.control.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %[1]s WHERE %[2]s <> '' AND NOT starts_with(%[2]s, $1)`, c.table, c.column),
			secretbox.Prefix).Scan(&n); err != nil {
			return nil, fmt.Errorf("count stored secrets: %w", err)
		}
		keys.Unencrypted += n
	}
	if secretbox.HasPrevious() {
		keys.Previous = append(keys.Previous, secretbox.PreviousEnvVar)
	}
	if integration.HasPreviousCredKey() {
		keys.Previous = append(keys.Previous, integration.PreviousCredKeyEnvVar)
	}
	if err := countUnderKeys(ctx, s.control, &keys); err != nil {
		return nil, err
	}
	var addresses []string
	for _, a := range s.addresses {
		if a = strings.TrimSpace(a); a != "" && !slices.Contains(addresses, a) {
			addresses = append(addresses, a)
		}
	}
	backups, err := securityBackups(ctx, s.control)
	if err != nil {
		return nil, err
	}
	hosts := make([]securitycheck.Host, len(addresses))
	var wg sync.WaitGroup
	var exposure securitycheck.Exposure
	if s.expose != nil && len(s.addresses) == 2 {
		wg.Add(1)
		go func() { defer wg.Done(); exposure = s.expose(ctx, s.addresses[0], s.addresses[1]) }()
	} else {
		exposure.Local = true
	}
	for i, a := range addresses {
		wg.Add(1)
		go func() { defer wg.Done(); hosts[i] = s.probe(ctx, a) }()
	}
	wg.Wait()
	return []securitycheck.Check{
		securitycheck.EncryptionKeys(keys),
		securitycheck.HTTPS(now, hosts),
		securitycheck.Registration(securitycheck.SignUp{Open: s.signup.Enabled, Playground: s.signup.Playground, TemporaryPasswords: s.temporaryPasswords}),
		securitycheck.KeyBackup(conf["key_backup"], now),
		securitycheck.Releases(s.release(ctx), conf["release"], now),
		securitycheck.BackupsCheck(now, backups),
		securitycheck.RestoreTest(conf["restore_test"], now),
		securitycheck.Exposed(exposure),
		securitycheck.Firewall(conf["firewall"], now),
		securitycheck.Outbound(s.outbound(ctx, backups)),
		securitycheck.SignInRecords(s.signInCopy(ctx)),
		securitycheck.MailRelay(s.mailRelay, s.temporaryPasswords),
		securitycheck.PenTest(conf["pen_test"], now, true, false),
	}, nil
}

// backupReportsSQL is the newest run that worked and the newest that
// failed, of the backup job and of its watchdog (migration 220).
const backupReportsSQL = `
	SELECT DISTINCT ON (job, ok) job, ok, finished_at, detail, coalesce(databases, 0), coalesce(bytes, 0), encrypted, target, coalesce(alerts, false)
	FROM platform.backup_report
	ORDER BY job, ok, finished_at DESC`

// securityBackups is what the backup jobs reported, and the database's
// continuous archive.
func securityBackups(ctx context.Context, db *pgxpool.Pool) (securitycheck.Backups, error) {
	var b securitycheck.Backups
	rows, err := db.Query(ctx, backupReportsSQL)
	if err != nil {
		return b, fmt.Errorf("read backup reports: %w", err)
	}
	for rows.Next() {
		var job string
		r := &securitycheck.BackupRun{}
		if err := rows.Scan(&job, &r.OK, &r.At, &r.Detail, &r.Dumps, &r.Bytes, &r.Encrypted, &r.Target, &r.Alerts); err != nil {
			rows.Close()
			return b, fmt.Errorf("read backup reports: %w", err)
		}
		switch {
		case job == "backup" && r.OK:
			b.LastOK = r
		case job == "backup":
			b.LastFailed = r
		case job == "restore_test" && r.OK:
			b.KeyTestOK = r
		case job == "restore_test":
			b.KeyTestFailed = r
		case job == "archive_test" && r.OK:
			b.ArchiveTestOK = r
		case job == "archive_test":
			b.ArchiveTestFailed = r
		case r.OK:
			b.WatchOK = r
		default:
			b.WatchFailed = r
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return b, fmt.Errorf("read backup reports: %w", err)
	}
	// pg_stat_archiver is the server's own word on WAL archiving; both
	// times are empty where nothing archives.
	if err := db.QueryRow(ctx, `SELECT last_archived_time, last_failed_time FROM pg_stat_archiver`).Scan(&b.ArchivedAt, &b.ArchiveFailedAt); err != nil {
		return b, fmt.Errorf("read the archive's state: %w", err)
	}
	return b, nil
}

// release is what the installation runs, and, when the operator lets it
// ask, the newest release.
func (s *securityChecker) release(ctx context.Context) securitycheck.Release {
	r := securitycheck.Release{Running: buildinfo.Version, CheckOn: s.updates != nil, Page: buildinfo.ReleasesPage}
	if err := s.control.QueryRow(ctx, `SELECT split_part(current_setting('server_version'), ' ', 1), current_setting('server_version_num')::int / 10000`).
		Scan(&r.Postgres, &r.PostgresMajor); err != nil {
		r.Postgres, r.PostgresMajor = "", 0
	}
	if s.updates != nil && buildinfo.IsRelease(r.Running) {
		var latest publishedRelease
		latest, r.Asked, r.Err = s.updates.Latest(ctx)
		r.Latest, r.LatestURL, r.SecuritySince = latest.Name, latest.URL, latest.SecuritySince
	}
	return r
}

// probeHTTPS asks one of the installation's own addresses, as a browser
// would reach it.
func probeHTTPS(ctx context.Context, address string) securitycheck.Host {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		return securitycheck.Host{Name: address, Err: errors.New("not a web address")}
	}
	host := securitycheck.Host{Name: u.Hostname()}
	ip := net.ParseIP(u.Hostname())
	if u.Hostname() == "localhost" || strings.HasSuffix(u.Hostname(), ".localhost") || (ip != nil && ip.IsLoopback()) {
		host.Local = true
		return host
	}
	// get returns the status, the headers and the end of the certificate.
	get := func(scheme string, limit time.Duration, trustAnything bool) (int, http.Header, time.Time, error) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		var until time.Time
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+u.Host+"/", nil)
		if err != nil {
			return 0, nil, until, err
		}
		client := http.Client{
			Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				//nolint:gosec // only to read the dates of a certificate already found to be from an unknown authority
				InsecureSkipVerify: trustAnything,
			}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, until, err
		}
		defer resp.Body.Close() //nolint:errcheck
		if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
			until = resp.TLS.PeerCertificates[0].NotAfter
		}
		return resp.StatusCode, resp.Header, until, nil
	}
	_, header, until, err := get("https", 6*time.Second, false)
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		host.OwnCA = true
		_, header, until, err = get("https", 6*time.Second, true)
	}
	if err != nil {
		host.Err, host.Unreached = probeFailure(err)
		return host
	}
	host.Expires = until
	host.HSTS = header.Get("Strict-Transport-Security") != ""
	if plainHTTPBlocked(u.Host, time.Now()) {
		host.PlainUntried = true
		return host
	}
	switch status, header, _, err := get("http", 3*time.Second, false); {
	case err == nil:
		host.Redirects = status >= 300 && status < 400 && strings.HasPrefix(header.Get("Location"), "https://")
	case errors.Is(err, syscall.ECONNREFUSED):
		host.Redirects = true // nothing answers on plain http: nobody is left there
	default:
		host.PlainUntried = true // a network that lets this server out on 443 only
		plainBlocked.Store(u.Host, time.Now().Add(time.Hour))
	}
	return host
}

// plainBlocked remembers, for an hour, the hosts this server cannot ask over
// plain http, so that only the first look at the page waits for no answer.
var plainBlocked sync.Map // host → time.Time

func plainHTTPBlocked(host string, now time.Time) bool {
	until, ok := plainBlocked.Load(host)
	return ok && now.Before(until.(time.Time))
}

// probeFailure tells an address whose HTTPS is not right from one this server
// could not reach, which says nothing about how others reach it.
func probeFailure(err error) (wrong, unreached error) {
	var ue *url.Error
	timeout := errors.As(err, &ue) && ue.Timeout()
	if ue != nil {
		err = ue.Err // without the address, which the row names
	}
	var op *net.OpError
	var dns *net.DNSError
	switch {
	case timeout:
		return nil, errors.New("no answer in time")
	case errors.As(err, &dns):
		return nil, errors.New("its name is not known here")
	case errors.As(err, &op) && op.Op == "dial":
		return nil, op.Err
	}
	return err, nil
}

// securityConfirmations is the newest confirmation of each check, of a tenant
// or ("") of the installation.
func securityConfirmations(ctx context.Context, db *pgxpool.Pool, tenant string) (map[string]*securitycheck.Confirmation, error) {
	rows, err := db.Query(ctx, `
		SELECT DISTINCT ON (check_key) check_key, confirmed_name, to_char(done_on, 'YYYY-MM-DD'), note, expires_at
		FROM platform.security_confirmation WHERE customer_id IS NOT DISTINCT FROM NULLIF($1, '')::uuid
		ORDER BY check_key, confirmed_at DESC`, tenant)
	if err != nil {
		return nil, fmt.Errorf("read the confirmations: %w", err)
	}
	defer rows.Close()
	out := map[string]*securitycheck.Confirmation{}
	for rows.Next() {
		var key string
		var c securitycheck.Confirmation
		if err := rows.Scan(&key, &c.By, &c.On, &c.Note, &c.Expires); err != nil {
			return nil, fmt.Errorf("read the confirmations: %w", err)
		}
		out[key] = &c
	}
	return out, rows.Err()
}

// securityCheckPage is the answer of both routes.
type securityCheckPage struct {
	Scope     string                `json:"scope"` // tenant | installation
	CheckedAt time.Time             `json:"checked_at"`
	Checks    []securitycheck.Check `json:"checks"`
	// ManagedBy says who runs the installation, where that is not the tenant
	// (the hosted Playground), and InstallationCheckedAt when its own checks
	// last ran.
	ManagedBy             string     `json:"managed_by,omitempty"`
	InstallationCheckedAt *time.Time `json:"installation_checked_at,omitempty"`
}

// securityScope is whose checks the caller asks for: a tenant they administer
// or, for a platform administrator who names none, the installation ("").
func (h *handler) securityScope(w http.ResponseWriter, r *http.Request) (act *actor, tenant string, ok bool) {
	act, ok = h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return nil, "", false
	}
	if act.hasRole("platform_admin") && r.Header.Get(tenantHeader) == "" {
		return act, "", true
	}
	scope, ok := h.settingsScopeFor(w, r, act, false)
	return act, scope.CustomerID, ok
}

func (h *handler) securityPage(ctx context.Context, tenant string) (securityCheckPage, error) {
	now := time.Now()
	page := securityCheckPage{Scope: "tenant", CheckedAt: now}
	s := h.securityChecker()
	var err error
	if tenant == "" {
		page.Scope = "installation"
		page.Checks, err = s.installationChecks(ctx, now)
	} else {
		page.Checks, err = s.tenantChecks(ctx, h.db.For(ctx), tenant, now)
	}
	if err != nil {
		return page, err
	}
	securitycheck.Sort(page.Checks)
	if err := keepSecurityResults(ctx, h.securityDB(ctx, tenant), tenant, page.Checks, now); err != nil {
		h.log.Warn().Err(err).Msg("security check results not recorded")
	}
	if tenant != "" && h.signupCfg.Playground {
		page.ManagedBy = h.legalCfg.Entity
		if err := h.db.Control().QueryRow(ctx, `SELECT max(checked_at) FROM platform.security_result WHERE customer_id IS NULL`).Scan(&page.InstallationCheckedAt); err != nil {
			h.log.Warn().Err(err).Msg("the installation's last security check not read")
		}
	}
	return page, nil
}

// securityDB holds the rows of a tenant, or ("") of the installation.
func (h *handler) securityDB(ctx context.Context, tenant string) *pgxpool.Pool {
	if tenant == "" {
		return h.db.Control()
	}
	return h.db.For(ctx)
}

// securityCheck serves GET /api/admin/security-check. The checks run as it is
// asked: opening the page is running them.
func (h *handler) securityCheck(w http.ResponseWriter, r *http.Request) {
	_, tenant, ok := h.securityScope(w, r)
	if !ok {
		return
	}
	page, err := h.securityPage(r.Context(), tenant)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, page)
}

// confirmSecurityCheck serves POST /api/admin/security-check/{key}/confirm: a
// person's word, with the day it was done, kept and audited.
func (h *handler) confirmSecurityCheck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, tenant, ok := h.securityScope(w, r)
	if !ok {
		return
	}
	if _, token := apiTokenOf(ctx); token {
		jsonErr(w, fmt.Errorf("a check is confirmed by a person signed in to the console, not with an API token"), http.StatusForbidden)
		return
	}
	var body struct {
		On   string `json:"on"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	body.Note = strings.TrimSpace(body.Note)
	if len([]rune(body.Note)) > 1000 {
		jsonErr(w, fmt.Errorf("the note is longer than 1,000 characters"), http.StatusBadRequest)
		return
	}
	page, err := h.securityPage(ctx, tenant)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	key := r.PathValue("key")
	i := slices.IndexFunc(page.Checks, func(c securitycheck.Check) bool { return c.Key == key && c.ConfirmDays > 0 })
	if i < 0 {
		jsonErr(w, fmt.Errorf("this check is not one a person confirms"), http.StatusBadRequest)
		return
	}
	days, today := page.Checks[i].ConfirmDays, time.Now().UTC().Truncate(24*time.Hour)
	on := today
	if body.On != "" {
		if on, err = time.Parse(time.DateOnly, body.On); err != nil {
			jsonErr(w, fmt.Errorf("the day must be written as YYYY-MM-DD"), http.StatusBadRequest)
			return
		}
	}
	// A day ahead of UTC is still today somewhere.
	if on.After(today.AddDate(0, 0, 1)) {
		jsonErr(w, fmt.Errorf("the day is in the future"), http.StatusBadRequest)
		return
	}
	expires := on.AddDate(0, 0, days)
	if !expires.After(today) {
		jsonErr(w, fmt.Errorf("that is more than %d days ago: it would not count any more", days), http.StatusBadRequest)
		return
	}
	name := act.Name
	if name == "" {
		name = "an administrator"
	}
	db := h.securityDB(ctx, tenant)
	if _, err := db.Exec(ctx, `
		INSERT INTO platform.security_confirmation (customer_id, check_key, done_on, note, confirmed_by, confirmed_name, expires_at)
		VALUES (NULLIF($1, '')::uuid, $2, $3::date, $4, NULLIF($5, '')::uuid, $6, $7)`,
		tenant, key, on.Format(time.DateOnly), body.Note, act.UserID, name, expires); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	auditlog.Log(ctx, db, h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventSecurityCheckConfirmed,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ResourceType: "security_check", ResourceID: key,
		Metadata: map[string]string{"check": page.Checks[i].Title, "done_on": on.Format(time.DateOnly), "expires_on": expires.Format(time.DateOnly), "note": body.Note},
	})
	if page, err = h.securityPage(ctx, tenant); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, page)
}

// countUnderKeys counts the stored values in db only the previous key opens,
// and those no key opens. It reads, and changes nothing.
func countUnderKeys(ctx context.Context, db *pgxpool.Pool, keys *securitycheck.Keys) error {
	if secretbox.Configured() {
		for _, c := range storedSecrets {
			rows, err := db.Query(ctx, fmt.Sprintf(`SELECT %[2]s FROM %[1]s WHERE starts_with(%[2]s, $1)`, c.table, c.column), secretbox.Prefix)
			if err != nil {
				return fmt.Errorf("read stored secrets: %w", err)
			}
			values, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return fmt.Errorf("read stored secrets: %w", err)
			}
			for _, v := range values {
				switch _, changed, err := secretbox.Reseal(v); {
				case errors.Is(err, secretbox.ErrNoKeyOpens):
					keys.Unreadable++
				case changed:
					keys.OnPrevious++
				}
			}
		}
	}
	if keys.Credentials != nil {
		return nil
	}
	for _, c := range sealedCredentials {
		var exists bool
		if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, c.table).Scan(&exists); err != nil || !exists {
			continue
		}
		rows, err := db.Query(ctx, fmt.Sprintf(`SELECT %[2]s, %[3]s, secret_enc FROM %[1]s WHERE secret_enc <> ''`, c.table, c.first, c.second))
		if err != nil {
			return fmt.Errorf("read stored credentials: %w", err)
		}
		type cred struct{ A, B, Value string }
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[cred])
		if err != nil {
			return fmt.Errorf("read stored credentials: %w", err)
		}
		for _, r := range found {
			switch _, changed, err := integration.ResealCredential(r.Value, r.A, r.B); {
			case err != nil:
				keys.Unreadable++
			case changed:
				keys.OnPrevious++
			}
		}
	}
	return nil
}
