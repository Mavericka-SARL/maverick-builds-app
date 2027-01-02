package main

import (
	"context"
	"fmt"
	"github.com/mavericks-engine/mavericks/ee/aikeys"
	"github.com/mavericks-engine/mavericks/ee/auditexport"
	"github.com/mavericks-engine/mavericks/ee/branding"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mavericks-engine/mavericks/ee/sso"
	"github.com/mavericks-engine/mavericks/internal/buildinfo"
	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/connectorclients"
	"github.com/mavericks-engine/mavericks/internal/dormancy"
	"github.com/mavericks-engine/mavericks/internal/gateway"
	"github.com/mavericks-engine/mavericks/internal/identity"
	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/internal/plan"
	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/startersync"
	"github.com/mavericks-engine/mavericks/internal/tokenhash"
	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/rs/zerolog"

	migrationfs "github.com/mavericks-engine/mavericks/migrations"
	"github.com/mavericks-engine/mavericks/pkg/config"
	"github.com/mavericks-engine/mavericks/pkg/db"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
	"github.com/mavericks-engine/mavericks/pkg/license"
	"github.com/mavericks-engine/mavericks/pkg/logger"
	"github.com/mavericks-engine/mavericks/pkg/memlimit"
	"github.com/mavericks-engine/mavericks/pkg/migrate"
	"github.com/mavericks-engine/mavericks/pkg/telemetry"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
	"github.com/mavericks-engine/mavericks/pkg/wake"
)

// schedulerPollInterval is how often this process checks for due scheduled
// automation rules; schedulerMisfireThreshold is how overdue a tick has to
// be before a rule's misfire_policy applies at all (a tick found only
// slightly late, within one normal poll, always fires regardless of
// policy — see internal/workflow/scheduler.go).
const (
	schedulerPollInterval = 30 * time.Second
	// How often a running gateway looks for tenants created since it
	// started, so their schedulers begin without a restart.
	tenantWatchInterval       = 30 * time.Second
	schedulerMisfireThreshold = 5 * time.Minute
	// How often outbound notifications are delivered, and how often overdue
	// tasks are looked for. A reminder is not urgent to the minute, and each
	// pass is one indexed query per database.
	notificationDispatchInterval = 20 * time.Second
	reminderInterval             = 5 * time.Minute
	auditRetentionInterval       = 24 * time.Hour
	// How often every tenant is recounted against its plan's limits.
	planSweepInterval = 5 * time.Minute
)

type cfg struct {
	config.BaseConfig `mapstructure:",squash"`
	HTTPPort          int `mapstructure:"HTTP_PORT"`
	// INTERNAL_PORT is the internal listener other gateways send a
	// revision's passes to when this one owns it (gateway.PassOwners); 0:
	// none, and every pass runs where it is asked for. Never exposed outside
	// the cluster.
	InternalPort int `mapstructure:"INTERNAL_PORT"`
	// INTERNAL_ADDR is the address other gateways reach that listener at;
	// empty: POD_IP (or the host name) and INTERNAL_PORT.
	InternalAddr string `mapstructure:"INTERNAL_ADDR"`
	// GATEWAY_ID names this gateway in a revision's ownership; empty:
	// POD_NAME, or the host name.
	GatewayID string `mapstructure:"GATEWAY_ID"`
	// GATEWAY_INTERNAL_TOKEN is the token gateways call each other with;
	// empty: derived from SECRETS_ENCRYPTION_KEY (gateway.InternalToken).
	GatewayInternalToken string `mapstructure:"GATEWAY_INTERNAL_TOKEN"`
	// The optional services (gateway.Services): FORECASTING_TOKEN and
	// ADVISOR_TOKEN are what each service's workers present, empty when that
	// service is not installed; SERVICE_PORT is the listener they talk to
	// (0: none, and neither service can connect), on SERVICE_HOST (empty:
	// as HTTP_HOST). Never published by the proxy.
	ForecastingToken string `mapstructure:"FORECASTING_TOKEN"`
	// CUSTOM_CODE=on lets tenants run their own forecasting code in the
	// sandbox container (stage 5d); ignored on the Playground and with
	// public sign-up.
	CustomCode   string `mapstructure:"CUSTOM_CODE"`
	ProviderCode string `mapstructure:"PROVIDER_CODE"`
	AdvisorToken string `mapstructure:"ADVISOR_TOKEN"`
	ServicePort  int    `mapstructure:"SERVICE_PORT"`
	ServiceHost  string `mapstructure:"SERVICE_HOST"`
	// SERVICE_MAX_OPEN_JOBS_PER_USER and _PER_TENANT bound the jobs of one
	// service waiting or running at once (0: 5 per person, 50 per workspace).
	ServiceMaxOpenPerUser   int `mapstructure:"SERVICE_MAX_OPEN_JOBS_PER_USER"`
	ServiceMaxOpenPerTenant int `mapstructure:"SERVICE_MAX_OPEN_JOBS_PER_TENANT"`
	// HTTPHost is the address the gateway listens on. Empty: every interface,
	// except in DEV_MODE, where it is 127.0.0.1 (listenHost).
	HTTPHost       string `mapstructure:"HTTP_HOST"`
	OTelEndpoint   string `mapstructure:"OTEL_EXPORTER_OTLP_ENDPOINT"`
	ServiceVersion string `mapstructure:"SERVICE_VERSION"`
	// License key for the commercial/enterprise editions (pkg/license). The
	// key itself, or a file holding it; empty runs the community edition.
	// The keys it is verified against are compiled in; there is no setting
	// for another (MAVERICKS_LICENSE_PUBLIC_KEY was removed 2026-10-07).
	LicenseKey  string `mapstructure:"MAVERICKS_LICENSE_KEY"`
	LicenseFile string `mapstructure:"MAVERICKS_LICENSE_FILE"`
	// TenantDBMode: "shared" (default) keeps every tenant in the database
	// DATABASE_URL points at; "dedicated" gives each tenant its own database
	// on the same server and makes DATABASE_URL the control plane. See
	// docs/TENANT_DATABASES.md.
	TenantDBMode string `mapstructure:"TENANT_DB_MODE"`
	// TenantDBAdminURL is a connection string with CREATEDB rights, used only
	// to create and drop tenant databases. Empty reuses DATABASE_URL's
	// credentials, which is correct when the application role owns the server.
	TenantDBAdminURL string `mapstructure:"TENANT_DB_ADMIN_URL"`
	// TenantDBMaxConns caps each tenant's pool (default 5): hundreds of
	// tenants must not each hold a full-sized pool open.
	TenantDBMaxConns int `mapstructure:"TENANT_DB_MAX_CONNS"`
	// Outbound e-mail. SMTPHost empty means no relay: e-mail notifications
	// are then reported as undeliverable instead of queueing forever.
	SMTPHost     string `mapstructure:"SMTP_HOST"`
	SMTPPort     int    `mapstructure:"SMTP_PORT"`
	SMTPUsername string `mapstructure:"SMTP_USERNAME"`
	SMTPPassword string `mapstructure:"SMTP_PASSWORD"`
	SMTPFrom     string `mapstructure:"SMTP_FROM"`
	// Self-service sign-up (docs/EDITIONS_AND_SIGNUP.md): off unless a
	// deployment opts in. PlanContactURL is where "change the plan" leads
	// in every plan-limit refusal.
	SignupEnabled  bool   `mapstructure:"SIGNUP_ENABLED"`
	PlanContactURL string `mapstructure:"PLAN_CONTACT_URL"`
	// SignupDataCapacityMB is the disk the database server may fill with
	// data; sign-up pauses once a new workspace could not grow to its
	// edition's storage limit within it. 0 (the default) checks nothing.
	SignupDataCapacityMB int `mapstructure:"SIGNUP_DATA_CAPACITY_MB"`
	// Playground marks the deployment as the hosted Playground, the free
	// Community Edition Mavericka runs for the public. Only there are
	// workspaces nobody uses retired (internal/dormancy); everywhere else
	// that rule cannot be switched on.
	Playground bool `mapstructure:"PLAYGROUND"`
	// TemporaryPasswords is for a deployment with no SMTP relay: a new
	// account gets a temporary password the administrator hands over
	// instead of an invitation e-mail (internal/gateway/temporary_passwords.go).
	// Ignored with SIGNUP_ENABLED or PLAYGROUND.
	TemporaryPasswords bool `mapstructure:"TEMPORARY_PASSWORDS"`
	// SignInAttemptsPerMinute is how many sign-in form submissions (a
	// password or a two-step code) one address may make a minute through the
	// Compose stack's Caddy (internal/gateway/edge_ratelimit.go); 0 is the
	// default, 30. On Kubernetes Traefik limits them (deploy/k8s/base/ingress.yaml).
	SignInAttemptsPerMinute int `mapstructure:"SIGN_IN_ATTEMPTS_PER_MINUTE"`
	// UpdateCheck lets the gateway ask GitHub once a day which release is
	// the newest, for the Security check; off, a person compares. Off by
	// default: the operator chooses whether the server calls out.
	UpdateCheck bool `mapstructure:"UPDATE_CHECK"`
	// UpdateCheckURL is where it asks (buildinfo.LatestReleaseAPI when
	// unset): a mirror of GitHub's answer for a server that may not reach it.
	UpdateCheckURL string `mapstructure:"UPDATE_CHECK_URL"`
	// ReconcileSoffice is the LibreOffice program (soffice) a workbook
	// reconciliation recalculates a case with (internal/reconcile). Unset,
	// cases that change the workbook's inputs are skipped; the images do
	// not include LibreOffice.
	ReconcileSoffice string `mapstructure:"RECONCILE_SOFFICE"`
	// BackupRetentionDays is the backup job's setting of the same name
	// (deploy/docker/pg-backup), read here to say how long a deleted
	// workspace can still be restored. Default 14, as there.
	BackupRetentionDays int `mapstructure:"BACKUP_RETENTION_DAYS"`
	// Who operates this deployment, for the terms of service and the
	// privacy notice the front-door pages serve (internal/gateway/legal.go,
	// docs/LEGAL_AND_PRIVACY.md). Unset means this deployment publishes no
	// documents, and /signup then promises agreement to nothing.
	LegalEntity       string `mapstructure:"LEGAL_ENTITY"`
	LegalAddress      string `mapstructure:"LEGAL_ADDRESS"`
	LegalEmail        string `mapstructure:"LEGAL_EMAIL"`
	LegalJurisdiction string `mapstructure:"LEGAL_JURISDICTION"`
	LegalHosting      string `mapstructure:"LEGAL_HOSTING"`
	LegalUpdated      string `mapstructure:"LEGAL_UPDATED"`
	LegalTermsURL     string `mapstructure:"LEGAL_TERMS_URL"`
	LegalPrivacyURL   string `mapstructure:"LEGAL_PRIVACY_URL"`
	// TokenClients are the OAuth clients whose tokens the REST API accepts
	// (comma-separated; empty = the console's own, mavericks-web). A token
	// of any other client of the realm — a chat connector's above all —
	// opens no REST route.
	TokenClients string `mapstructure:"GATEWAY_TOKEN_CLIENTS"`
	// The chat connector at /mcp (docs/CHAT_CONNECTOR.md). MCPResourceURL
	// defaults to CONSOLE_URL + "/mcp"; its tokens must carry it as their
	// audience, and the MCP_SCOPE scope (default models:read); write_cells
	// and update_record also need MCP_WRITE_SCOPE (default grids:write).
	MCPEnabled             bool   `mapstructure:"MCP_ENABLED"`
	MCPResourceURL         string `mapstructure:"MCP_RESOURCE_URL"`
	MCPAuthorizationServer string `mapstructure:"MCP_AUTHORIZATION_SERVER"`
	MCPScope               string `mapstructure:"MCP_SCOPE"`
	MCPWriteScope          string `mapstructure:"MCP_WRITE_SCOPE"`
	// MCPClients: the chat hosts' registered clients (cmd/connector-clients),
	// comma-separated; default chatgpt-connector,claude-connector.
	MCPClients string `mapstructure:"MCP_CLIENTS"`
	// MCPClientSecrets: those clients' secrets as id=secret pairs,
	// comma-separated (a sealed secret in production), shown to builders in
	// AI Developer Settings.
	MCPClientSecrets string `mapstructure:"MCP_CLIENT_SECRETS"`
	// MCPOpenAIAppsChallenge: the domain-verification token of the ChatGPT
	// plugin submission, served at /.well-known/openai-apps-challenge.
	MCPOpenAIAppsChallenge string `mapstructure:"MCP_OPENAI_APPS_CHALLENGE"`
}

func main() {
	// The image's one tool besides the gateway: registering the chat
	// connector's clients in Keycloak, so a self-hosted stack sets the
	// connector up with no Go toolchain (deploy/compose/setup.sh connector).
	if len(os.Args) > 1 && os.Args[1] == "connector-clients" {
		os.Exit(connectorclients.Main(os.Args[2:], os.Stdout, os.Stderr))
	}
	log := logger.New("gateway")
	// `security-check` prints a report and leaves: nothing of a server's
	// start-up (memory limit, profiler) is said or started for it.
	cli := len(os.Args) > 1 && (os.Args[1] == "security-check" || os.Args[1] == "reset-two-step")
	if cli {
		log = log.Level(zerolog.ErrorLevel)
	} else {
		if limit, ok := memlimit.Set(); ok {
			log.Info().Int64("bytes", limit).Msg("Go memory limit set from the container's")
		}
		startProfiler(log)
	}
	ctx := context.Background()

	var c cfg
	c.HTTPPort = 8080
	c.TenantDBMaxConns = 5
	c.SMTPPort = 587
	c.KeycloakURL = "http://localhost:8180"
	c.KeycloakRealm = "mavericks"
	if err := config.Load(&c); err != nil {
		log.Fatal().Err(err).Msg("failed to load config")
		os.Exit(1)
	}

	if c.BackupRetentionDays <= 0 {
		c.BackupRetentionDays = 14
	}
	// No database by default: a gateway started without DATABASE_URL used to
	// fall back to the dev stack's main database and apply its branch's
	// migrations there (2026-11-14), where every other checkout then met
	// them. dev.sh names that database itself.
	if c.DatabaseURL == "" {
		log.Fatal().Msg("DATABASE_URL is not set: name the database this gateway runs on (dev.sh sets the dev stack's)")
		os.Exit(1)
	}
	// The image's other tool: the installation's Security check, printed for
	// ./setup.sh check and kubectl exec. It reads; it runs no migration.
	if cli && os.Args[1] == "reset-two-step" {
		os.Exit(runResetTwoStep(ctx, c, os.Args[2:], os.Stdout))
	}
	if cli {
		os.Exit(runSecurityCheck(ctx, c))
	}
	log.Info().Str("database", databaseLabel(c.DatabaseURL)).Msg("database")
	log.Info().Str("version", buildinfo.Version).Msg("release")
	updates := gateway.NewUpdateCheck(c.UpdateCheck, c.UpdateCheckURL)
	if updates != nil {
		log.Info().Msg("the Security check asks GitHub once a day for the newest release (UPDATE_CHECK)")
	}
	// OpenTelemetry exports traces and metrics to the collector at
	// OTEL_EXPORTER_OTLP_ENDPOINT, and only when one is named: it used to
	// default to localhost:4317, where no deployment runs a collector, and
	// every gateway logged a failed export every few seconds (2026-11-10).
	// The development stack's collector (make obs-up) is localhost:4317.
	if c.OTelEndpoint == "" {
		log.Info().Msg("OpenTelemetry export off: OTEL_EXPORTER_OTLP_ENDPOINT is not set")
	} else if shutdown, err := telemetry.Setup(ctx, telemetry.Config{
		ServiceName:       "gateway",
		ServiceVersion:    c.ServiceVersion,
		CollectorEndpoint: c.OTelEndpoint,
	}); err != nil {
		log.Warn().Err(err).Msg("telemetry setup failed — continuing without OTel")
	} else {
		defer func() {
			if err := shutdown(context.Background()); err != nil {
				log.Error().Err(err).Msg("telemetry shutdown error")
			}
		}()
		log.Info().Str("endpoint", c.OTelEndpoint).Msg("OpenTelemetry initialised")
	}

	// Outside DEV_MODE the secrets people store are encrypted, or the gateway
	// does not run. Checked before the database is touched, so a deployment
	// that is refused has not been migrated either.
	devMode := os.Getenv("DEV_MODE") == "true"
	if err := secretbox.CheckKey(devMode); err != nil {
		log.Fatal().Err(err).Msg("refusing to start: no usable key for stored secrets")
		os.Exit(1)
	}
	if err := tokenhash.CheckConfig(devMode); err != nil {
		log.Fatal().Err(err).Msg("refusing to start: no usable key for API token hashes")
		os.Exit(1)
	}

	pool, err := db.Connect(ctx, c.DatabaseURL)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to connect to database")
		os.Exit(1)
	}

	if err := migrate.Run(ctx, pool, migrationfs.FS, "."); err != nil {
		log.Fatal().Err(err).Msg("migration failed")
		os.Exit(1)
	}
	log.Info().Msg("migrations applied")
	defer pool.Close()

	// The Community Edition's 100 MB is the Playground's: a deployment that
	// is not the Playground starts without it (plan.ReleasePlaygroundAllowance).
	if !c.Playground {
		if released, err := plan.ReleasePlaygroundAllowance(ctx, pool); err != nil {
			log.Warn().Err(err).Msg("the Community Edition keeps the Playground's storage limit")
		} else if released {
			log.Info().Msg("the Community Edition has no storage limit outside the Playground: the 100 MB allowance was released")
		}
	}

	// Outside DEV_MODE, a working JWKS validator is mandatory: resolveActor
	// refuses every request when h.jwks is nil rather than falling back to
	// X-Dev-User persona auth (see internal/gateway/handler.go), so refusing
	// to start here is what actually enforces that — a silently-nil
	// validator in a running process would just mean every request 401s.
	var jwks *identity.JWKSValidator
	if devMode {
		log.Warn().Msg("DEV_MODE=true: JWKS validation disabled, X-Dev-User persona auth is active")
	} else {
		jwks, err = identity.NewJWKSValidator(ctx, c.KeycloakURL, c.KeycloakRealm, c.KeycloakIssuer)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to initialize JWKS validator")
			os.Exit(1)
		}
	}

	// Keycloak admin client, used to provision real accounts for users created
	// in the console. Constructing it dials nothing, so a bad secret surfaces
	// on first use rather than here.
	//
	// Absent configuration is correct in dev, where X-Dev-User personas stand
	// in for real accounts. Outside dev it is a misconfiguration, but not a
	// fatal one: it disables exactly one route, which then fails loudly with
	// an actionable message. Refusing to start would take the whole API down
	// over user administration.
	var kc *keycloak.Client
	if c.KeycloakAdminClientID != "" && c.KeycloakAdminClientSecret != "" {
		kc = keycloak.New(c.KeycloakURL, c.KeycloakRealm,
			c.KeycloakAdminClientID, c.KeycloakAdminClientSecret, c.ConsoleURL)
		log.Info().Str("client_id", c.KeycloakAdminClientID).Msg("Keycloak user provisioning enabled")
	} else if !devMode {
		log.Warn().Msg("KEYCLOAK_ADMIN_CLIENT_ID/SECRET unset: creating users through the console " +
			"will be refused, because the accounts it made could not sign in")
	}
	switch {
	case c.TemporaryPasswords && (c.SignupEnabled || c.Playground):
		log.Warn().Msg("TEMPORARY_PASSWORDS is ignored with SIGNUP_ENABLED or PLAYGROUND: tenants there do not trust " +
			"one another, and whoever hands over a temporary password can sign in as its owner")
	case c.TemporaryPasswords:
		log.Info().Msg("new accounts get a temporary password to hand over, not an invitation e-mail (TEMPORARY_PASSWORDS)")
	}

	// Wrap the handler with OTel HTTP instrumentation (traces + metrics per route)
	// Tenant databases. In shared mode router stays nil and everything below
	// behaves exactly as it did before dedicated databases existed.
	var router *tenantdb.Router
	if strings.EqualFold(c.TenantDBMode, "dedicated") {
		router = tenantdb.New(pool, tenantdb.Config{
			MaxConnsPerTenant: int32(c.TenantDBMaxConns), //nolint:gosec // a pool size, bounded by config
			Migrations:        migrationfs.FS,
			MigrationsDir:     ".",
			AdminURL:          c.TenantDBAdminURL,
			Log:               log,
		})
		defer router.Close()
		// Every tenant database carries the same schema, so a deploy has to
		// upgrade all of them before serving. A tenant whose migration fails
		// is marked failed and refused rather than served at the wrong
		// schema; the rest start normally.
		if err := router.MigrateAll(ctx); err != nil {
			log.Error().Err(err).Msg("one or more tenant databases could not be migrated — they are disabled until fixed")
		}
		// Invitations and SCIM creations before 2026-09-30 adopted people
		// another database held; undone once, then nothing matches.
		if undone, err := gateway.ReconcileAdoptedAccounts(ctx, router, log); err != nil {
			log.Error().Err(err).Msg("some adopted accounts could not be reconciled — tried again at the next start")
		} else if undone.Removed+undone.MadeMembers > 0 {
			log.Warn().Int("removed", undone.Removed).Int("made_members", undone.MadeMembers).
				Msg("adoptions of people another database holds undone")
		}
		tenants, _ := router.Catalog().List(ctx)
		log.Info().Int("tenants", len(tenants)).Msg("dedicated tenant databases enabled")
	} else {
		log.Info().Msg("shared tenant database (TENANT_DB_MODE=dedicated gives each tenant its own)")
	}

	// Secrets stored before the deployment had a key are encrypted now.
	if n, err := gateway.EncryptStoredSecrets(ctx, pool, router); err != nil {
		log.Error().Err(err).Int("encrypted", n).Msg("some stored secrets could not be encrypted — tried again at the next start")
	} else if n > 0 {
		log.Warn().Int("encrypted", n).Msg("secrets stored unencrypted were encrypted; older database backups still hold them in the clear, so replace them at their provider")
	}

	// Tokens stored before they were hashed under a key no longer work:
	// revoked, they leave their owners' lists, and their owners make new ones.
	if n, err := gateway.RevokeOldTokens(ctx, pool, router); err != nil {
		log.Error().Err(err).Int("revoked", n).Msg("some API or SCIM tokens stored the old way could not be revoked — they do not work either way; tried again at the next start")
	} else if n > 0 {
		log.Warn().Int("revoked", n).Msg("API and SCIM tokens stored the old way, before tokens were hashed under TOKEN_HASH_KEY, were revoked: their owners need new ones")
	}
	if os.Getenv(tokenhash.ObsoleteEnvVar) != "" {
		log.Warn().Msg(tokenhash.ObsoleteEnvVar + " no longer does anything: tokens stored the old way never work. Remove it from the configuration")
	}

	// After a key change, what only the previous key opens is sealed again
	// under the new one (SECRETS_ENCRYPTION_KEY_PREVIOUS,
	// INTEGRATION_CRED_KEY_PREVIOUS).
	if moved, err := gateway.ResealStoredSecrets(ctx, pool, router); err != nil {
		log.Error().Err(err).Int("moved", moved.Moved).Msg("some stored secrets could not be sealed again under the new key — tried again at the next start")
	} else if moved.Moved > 0 || moved.Unreadable > 0 {
		log.Warn().Int("moved", moved.Moved).Int("unreadable", moved.Unreadable).
			Msg("stored secrets sealed again under the new key; once the security check shows nothing left under the previous one, remove the _PREVIOUS key. Values no key opens have to be entered again")
	}

	mailer := notification.NewMailer(notification.SMTPConfig{
		Host: c.SMTPHost, Port: c.SMTPPort, Username: c.SMTPUsername,
		Password: c.SMTPPassword, From: c.SMTPFrom,
	})
	if mailer != nil {
		log.Info().Str("host", c.SMTPHost).Int("port", c.SMTPPort).Str("from", c.SMTPFrom).Msg("outbound e-mail enabled")
	} else {
		log.Info().Msg("no SMTP relay configured (SMTP_HOST): e-mail notifications will not be delivered")
	}

	if os.Getenv("MAVERICKS_LICENSE_PUBLIC_KEY") != "" {
		log.Warn().Msg("MAVERICKS_LICENSE_PUBLIC_KEY is set but no longer read: license keys verify only against the keys compiled into this build")
	}
	lic := license.Load(license.Options{Key: c.LicenseKey, File: c.LicenseFile})
	// A key a platform administrator installed under Platform › License is
	// in force from the start, unless the configuration names one
	// (gateway.ApplyStoredLicense); RunLicenseSync below keeps every replica
	// on the installed key.
	if _, err := gateway.ApplyStoredLicense(ctx, pool, lic); err != nil {
		log.Error().Err(err).Msg("the license key installed in the console could not be read")
	}
	switch st := lic.Status(); st.State {
	case license.StateActive:
		ev := log.Info()
		if st.RenewalDue {
			ev = log.Warn()
		}
		ev.Str("edition", string(st.Edition)).Str("source", st.Source).Str("customer", st.Customer).Str("order", st.Order).Str("schedule", st.Schedule).
			Time("expires_at", *st.ExpiresAt).Bool("renewal_due", st.RenewalDue).Msg("license key accepted")
	case license.StateExpired:
		log.Warn().Str("customer", st.Customer).Time("expired_at", *st.ExpiresAt).Msg("license key has EXPIRED — running the community edition until a new key is installed")
	case license.StateInvalid:
		log.Error().Str("source", st.Source).Str("reason", st.Error).Msg("license key could not be verified — running the community edition")
	default:
		log.Info().Msg("no license key configured — running the community edition")
	}

	// Outside the Playground a tenant's edition is at most the deployment's
	// (plan.Allowed). Tenants above it — created when any edition could be
	// picked, or under a key since taken away or expired — move down to it
	// (owner, 2026-11-22: when a key's period is over, the deployment and
	// every tenant run the Community Edition). Not for a key that cannot be
	// verified: a broken setting is something to fix, not a reason to
	// rewrite every tenant.
	capEdition := ""
	if st := lic.Status(); !c.Playground && st.State != license.StateInvalid {
		capEdition = string(st.Edition)
	}
	capTenants := func(ctx context.Context, db plan.DB, directory bool, l zerolog.Logger) {
		if capEdition == "" {
			return
		}
		if moved, err := plan.CapTenants(ctx, db, license.Edition(capEdition), directory); err != nil {
			l.Warn().Err(err).Msg("tenants above the deployment's edition were not moved to it")
		} else if moved > 0 {
			l.Info().Int64("tenants", moved).Str("edition", capEdition).Msg("tenants above the deployment's edition moved to it")
		}
	}
	capTenants(ctx, pool, true, log)

	// The deployment's own settings rows live on the control plane and are
	// what a tenant without its own inherits — on an edition that includes
	// them (docs/NOTIFICATIONS.md, migration 091). The resolvers are
	// process-wide because the control plane is. Inheriting keeps working
	// through a key's transition period: it is configured behaviour.
	deploymentSettings := func() bool { return lic.Has(license.FeatureDeploymentSettings) }
	notification.DeploymentDefaults = func(ctx context.Context) (notification.Settings, bool) {
		if !deploymentSettings() {
			return notification.Settings{}, false
		}
		s, found, err := notification.NewStore(pool).GetSettings(ctx, notification.DeploymentScope)
		return s, err == nil && found
	}
	auditexport.Defaults = func(ctx context.Context) (auditexport.Settings, bool) {
		if !deploymentSettings() {
			return auditexport.Settings{}, false
		}
		s, found, err := auditexport.GetSettings(ctx, pool, auditexport.DeploymentScope)
		return s, err == nil && found
	}
	aikeys.Defaults = func(ctx context.Context) (provider, model, apiKey string, enforced, ok bool) {
		if !deploymentSettings() {
			return "", "", "", false, false
		}
		provider, model, apiKey, enforced, err := aikeys.NewStore(pool).Resolve(ctx, aikeys.DeploymentScope)
		return provider, model, apiKey, enforced, err == nil
	}

	// Plans are read from the control plane. One enforcer serves both the
	// requests and the sweep below, so a sweep's verdict applies at once.
	planEnforcer := plan.NewEnforcer(pool)
	// Model links read their source through the handler's own grid route,
	// so they run here rather than in the integration worker.
	modelLinks := gateway.NewModelLinks()
	// The Forecasting Engine and the AI Advisor, each when its token is set.
	svc := gateway.NewServices(gateway.ServicesConfig{ForecastingToken: c.ForecastingToken, AdvisorToken: c.AdvisorToken,
		SharedSecret: os.Getenv("SECRETS_ENCRYPTION_KEY"), MaxOpenPerUser: c.ServiceMaxOpenPerUser, MaxOpenPerTenant: c.ServiceMaxOpenPerTenant,
		CustomCode: c.CustomCode == "on" || c.CustomCode == "true", ProviderCode: c.ProviderCode == "on" || c.ProviderCode == "true",
		ProviderBaseURL: os.Getenv("PROVIDER_CODE_BASE_URL")})
	if (c.CustomCode == "on" || c.CustomCode == "true") && (c.Playground || c.SignupEnabled) {
		log.Warn().Msg("CUSTOM_CODE is ignored on the Playground and with public sign-up: tenants there do not trust one another")
	}
	// Retiring unused workspaces (internal/dormancy) deletes through the
	// handler's one tenant deletion path.
	tenantDeleter := gateway.NewTenantDeleter()
	// Public sign-up, for the handler and for the Security check's watch.
	signupCfg := gateway.SignupConfig{Enabled: c.SignupEnabled, ContactURL: c.PlanContactURL,
		BackupRetentionDays: c.BackupRetentionDays, Playground: c.Playground,
		DataCapacityMB: c.SignupDataCapacityMB}
	// Compress: JSON answers gzipped for a client that accepts it
	// (internal/gateway/compress.go).
	handler := otelhttp.NewHandler(gateway.Compress(
		gateway.NewHandlerWithDeps(log, pool, jwks, gateway.Deps{
			Plans:                   planEnforcer,
			TenantDeleter:           tenantDeleter,
			Keycloak:                kc,
			License:                 lic,
			Router:                  router,
			Signup:                  signupCfg,
			TemporaryPasswords:      c.TemporaryPasswords,
			SignInAttemptsPerMinute: c.SignInAttemptsPerMinute,
			MailRelay:               c.SMTPHost,
			UpdateCheck:             updates,
			ReconcileSoffice:        c.ReconcileSoffice,
			Legal: gateway.LegalConfig{
				Entity: c.LegalEntity, Address: c.LegalAddress, Email: c.LegalEmail,
				Jurisdiction: c.LegalJurisdiction, Hosting: c.LegalHosting, Updated: c.LegalUpdated,
				TermsURL: c.LegalTermsURL, PrivacyURL: c.LegalPrivacyURL,
			},

			Mailer:            mailer,
			KeycloakPublicURL: firstNonEmptyString(c.KeycloakIssuer, c.KeycloakURL), KeycloakRealm: c.KeycloakRealm, PublicURL: c.ConsoleURL,
			TokenClients: splitList(c.TokenClients),
			MCP:          mcpConfig(c, log),
			ModelLinks:   modelLinks,
			Services:     svc,
		})),
		"gateway",
		otelhttp.WithMessageEvents(otelhttp.ReadEvents, otelhttp.WriteEvents),
	)

	srv := &http.Server{
		Addr:              net.JoinHostPort(listenHost(c.HTTPHost, devMode), strconv.Itoa(c.HTTPPort)),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Scheduled automation: a ticker goroutine per gateway process, safe to
	// run from every replica simultaneously — workflow.execution's partial
	// unique index on (rule_id, scheduled_for) makes firing a given tick
	// idempotent regardless of how many instances poll for it at once (see
	// internal/workflow/scheduler.go).
	schedCtx, cancelScheduler := context.WithCancel(ctx)
	go gateway.RunLicenseSync(schedCtx, pool, lic, c.Playground, gateway.LicenseSyncInterval, log.With().Str("job", "license-sync").Logger())
	defer cancelScheduler()
	// Tenants' identity providers follow the licence in Keycloak: switched
	// off while single sign-on is not usable, back on when a key returns. At
	// start, then every 15 minutes, since a key expires by the clock.
	if kc != nil {
		go func() {
			tick := time.NewTicker(15 * time.Minute)
			defer tick.Stop()
			for {
				if n, err := sso.Reconcile(schedCtx, kc, lic.Has(license.FeatureSSO)); err != nil {
					log.Warn().Err(err).Msg("single sign-on providers could not be matched to the licence")
				} else if n > 0 {
					log.Info().Int("changed", n).Bool("sso_usable", lic.Has(license.FeatureSSO)).
						Msg("single sign-on providers switched to follow the licence")
				}
				select {
				case <-schedCtx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
	hostname, _ := os.Hostname()
	workerID := fmt.Sprintf("%s-%d", hostname, os.Getpid())
	// One scheduler per database: workflow timers live with the data they
	// fire against. In shared mode that is the single pool; in dedicated mode
	// every tenant gets its own, including tenants created while running.
	// startBackground runs the loops that belong to one database: workflow
	// timers, outbound notification delivery, task reminders, the plan
	// sweep and model links. customerID is the dedicated tenant whose
	// database dbPool is ("" in shared mode). gate paces the loops: a plain
	// timer for the shared database; with a database per tenant, a Waker's,
	// so a quiet tenant's loops sleep instead of polling it.
	securityWatch := gateway.SecurityWatchDeps{Control: pool, Keycloak: kc, Signup: signupCfg, MCP: mcpConfig(c, log), TemporaryPasswords: c.TemporaryPasswords,
		PublicURL: c.ConsoleURL, KeycloakPublic: firstNonEmptyString(c.KeycloakIssuer, c.KeycloakURL), Updates: updates,
		NewNetworkAlerts: func() bool { return lic.Has(license.FeatureNewNetworkAlert) }, MailRelay: c.SMTPHost}
	if router != nil {
		securityWatch.Visit = router.Visit
	}
	go gateway.RunInstallationSecurityWatch(schedCtx, securityWatch, log.With().Str("job", "security-watch").Logger())
	startBackground := func(bgCtx context.Context, dbPool *pgxpool.Pool, customerID string, blog zerolog.Logger, id string, gate wake.Gate) {
		go workflow.RunScheduler(bgCtx, workflow.NewStore(dbPool), blog,
			schedulerPollInterval, schedulerMisfireThreshold, id, gate)
		store := notification.NewStore(dbPool)
		dispatcher := &notification.Dispatcher{Store: store, Mailer: mailer, Log: blog,
			HTTP: gateway.WebhookClient(devMode),
			// A white-labelled tenant's mail carries its own name; on other
			// editions the name is empty and the platform's own is used.
			BrandName: func(ctx context.Context, recipientUserID string) string {
				if !lic.Has(license.FeatureWhiteLabel) {
					return ""
				}
				return branding.EmailNameForUser(ctx, dbPool, recipientUserID)
			},
			Gate: gate, ConsoleURL: c.ConsoleURL}
		go dispatcher.Run(bgCtx, notificationDispatchInterval)
		reminder := &notification.Reminder{Store: store, Log: blog, Gate: gate}
		go reminder.Run(bgCtx, reminderInterval)
		// Enterprise audit retention: sweeps only while the licence includes
		// it (Has) — deleting is irreversible,
		// so keeping events is the safe failure from the moment a key lapses.
		go auditexport.RunRetention(bgCtx, dbPool, blog, auditRetentionInterval, func() bool { return lic.Has(license.FeatureAuditExport) })
		// Plan limits: a tenant over its plan is marked read-only here,
		// whichever path put it over (internal/plan).
		go plan.RunSweep(bgCtx, dbPool, planEnforcer, planSweepInterval, blog, gate)
		// Administrators hear of new access and of a check that failed.
		go gateway.RunSecurityWatch(bgCtx, dbPool, customerID, securityWatch, blog, gate)
		// The one-off passes below wait for the tenant's first visit, so a
		// start spreads them out instead of opening every database at once.
		once := func(pass func()) {
			go func() {
				if gate.Wait(bgCtx, 0) {
					pass()
				}
			}()
		}
		// Results stored by an older calculation engine are recalculated
		// once (internal/calculation.EngineVersion).
		once(func() { calculation.RunEngineUpgrade(bgCtx, dbPool, blog) })
		// Tenants that signed up earlier get the starter models they lack,
		// and the current content of those they have (internal/startersync).
		once(func() { startersync.Run(bgCtx, dbPool, blog) })
		// A tenant with its own database holds its edition there too.
		if customerID != "" {
			once(func() { capTenants(bgCtx, dbPool, false, blog) })
		}
		go modelLinks.Run(bgCtx, dbPool, customerID, blog, id, gate)
		// Forecasts automation started: what is done once they end, and the
		// workflow steps whose forecast is still to start
		// (gateway.Services.RunFollowUps).
		go svc.RunFollowUps(bgCtx, dbPool, customerID, blog, gate)
		// The AI Advisor's daily digests, each at its person's hour.
		go svc.RunAdvisorDigests(bgCtx, dbPool, blog, gate)
		// KPI thresholds, and workflow steps that came past due (G5).
		go svc.RunTriggerChecks(bgCtx, dbPool, blog, gate)
		// A job stored just before a stop, whose hint was not written, is
		// found again (gateway.Services.RehintAll).
		if customerID != "" {
			once(func() { svc.RehintAll(bgCtx, dbPool, customerID) })
		}
	}
	if router != nil {
		// Each tenant's next scheduled item, for the loops above: a quiet
		// tenant is visited when one comes due.
		waker := tenantdb.NewWaker(pool, tenantdb.WakeConfig{Log: log},
			func(ctx context.Context, p *pgxpool.Pool) (time.Time, error) {
				return workflow.NewStore(p).NextScheduleAt(ctx)
			},
			func(ctx context.Context, p *pgxpool.Pool) (time.Time, error) {
				return notification.NewStore(p).NextRetryAt(ctx)
			},
			func(ctx context.Context, p *pgxpool.Pool) (time.Time, error) {
				return (&notification.Reminder{Store: notification.NewStore(p)}).NextAt(ctx)
			},
			func(ctx context.Context, p *pgxpool.Pool) (time.Time, error) {
				return services.NewStore(p).NextFollowUpAt(ctx)
			},
			gateway.AdvisorDigestNextAt,
			gateway.TriggerChecksNextAt)
		waker.Start(schedCtx)
		router.SetWaker(waker)
		// In the Playground only, workspaces nobody uses are told, then
		// deleted, per their edition's dormant_warn_days/dormant_delete_days.
		// Every replica runs it; an advisory lock lets one sweep at a time.
		if c.Playground {
			go dormancy.Run(schedCtx, dormancy.Deps{
				Control: pool, Router: router, Mailer: mailer,
				Delete: func(ctx context.Context, customerID string) error {
					return tenantDeleter.Delete(ctx, customerID, "unused in the Playground")
				},
				ConsoleURL: c.ConsoleURL, ContactEmail: c.LegalEmail,
				BackupRetentionDays: c.BackupRetentionDays, Log: log.With().Str("job", "dormancy").Logger(),
			}, 6*time.Hour)
		}
		router.Watch(schedCtx, tenantWatchInterval, func(tctx context.Context, t tenantdb.Tenant, tpool *pgxpool.Pool) {
			startBackground(tctx, tpool, t.CustomerID, log.With().Str("tenant", t.CustomerID).Logger(), workerID+"-"+t.CustomerID[:8], router.Gate(t.CustomerID, tpool))
		})
	} else {
		startBackground(schedCtx, pool, "", log, workerID, wake.Timer{})
	}

	// One gateway owns a revision's passes, the others send theirs to it
	// (gateway.PassOwners), when the internal listener is configured.
	owners, internalSrv := startPassOwners(schedCtx, c, pool, router, devMode, log)

	serviceSrv := startServiceListener(c, svc, devMode, log)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		log.Info().Str("address", srv.Addr).Msg("HTTP gateway listening")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("gateway error")
		}
	}()

	<-stop
	log.Info().Msg("shutting down gateway")
	if owners != nil {
		// The next pass of each revision this gateway owned is claimed at
		// once by another, instead of after the lease.
		releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 5*time.Second)
		owners.Release(releaseCtx)
		cancelRelease()
	}
	cancelScheduler()
	if internalSrv != nil {
		_ = internalSrv.Shutdown(context.Background())
	}
	if serviceSrv != nil {
		_ = serviceSrv.Shutdown(context.Background())
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		log.Error().Err(err).Msg("shutdown error")
	}
}

// startServiceListener serves the optional services' workers on
// SERVICE_PORT (gateway.Services); nil when it is not set.
func startServiceListener(c cfg, svc *gateway.Services, devMode bool, log zerolog.Logger) *http.Server {
	if c.ServicePort <= 0 {
		if c.ForecastingToken != "" || c.AdvisorToken != "" {
			log.Warn().Msg("a service token is set but SERVICE_PORT is not: the Forecasting Engine and the AI Advisor cannot connect")
		}
		return nil
	}
	host := c.ServiceHost
	if host == "" {
		host = listenHost(c.HTTPHost, devMode)
	}
	// A stop ends the workers' claims held open at once, answered "no work"
	// (they ask again elsewhere), instead of waiting up to 25 s for each.
	base, cancel := context.WithCancel(context.Background())
	srv := &http.Server{
		Addr:              net.JoinHostPort(host, strconv.Itoa(c.ServicePort)),
		Handler:           svc.Handler(),
		BaseContext:       func(net.Listener) context.Context { return base },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      10 * time.Minute, // a large read, or a claim held open
		IdleTimeout:       2 * time.Minute,
	}
	srv.RegisterOnShutdown(cancel)
	go func() {
		log.Info().Str("address", srv.Addr).Bool("forecasting", c.ForecastingToken != "").Bool("advisor", c.AdvisorToken != "").
			Msg("listener for the optional services' workers")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error().Err(err).Msg("the optional services' listener stopped: their workers cannot connect")
		}
	}()
	return srv
}

// startPassOwners starts the internal listener and the ownership router
// when INTERNAL_PORT is set and the gateways share a token; nil, nil
// otherwise (every pass runs where it is asked for, as on one gateway).
func startPassOwners(ctx context.Context, c cfg, pool *pgxpool.Pool, router *tenantdb.Router, devMode bool, log zerolog.Logger) (*gateway.PassOwners, *http.Server) {
	if c.InternalPort <= 0 {
		return nil, nil
	}
	token := gateway.InternalToken(c.GatewayInternalToken, os.Getenv("SECRETS_ENCRYPTION_KEY"))
	if token == "" {
		log.Warn().Msg("INTERNAL_PORT is set but no token is (GATEWAY_INTERNAL_TOKEN or SECRETS_ENCRYPTION_KEY): passes run where they are asked for")
		return nil, nil
	}
	host, _ := os.Hostname()
	id := firstNonEmptyString(c.GatewayID, os.Getenv("POD_NAME"), host)
	addr := c.InternalAddr
	if addr == "" {
		addr = net.JoinHostPort(firstNonEmptyString(os.Getenv("POD_IP"), host), strconv.Itoa(c.InternalPort))
	}
	owners := gateway.NewPassOwners(id, addr, token, pool, router, log)
	srv := &http.Server{
		Addr:              net.JoinHostPort(listenHost("", devMode), strconv.Itoa(c.InternalPort)),
		Handler:           owners.InternalHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      calculation.RecalcTimeout + time.Minute, // the answer waits for the pass
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		log.Info().Str("address", srv.Addr).Str("advertised", addr).Str("gateway", id).Msg("internal listener for passes sent by other gateways")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error().Err(err).Msg("internal listener stopped: passes run where they are asked for")
			calculation.SetPassRouter(nil)
		}
	}()
	go owners.Renew(ctx)
	calculation.SetPassRouter(owners)
	return owners, srv
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// splitList splits a comma-separated setting, dropping empty entries.
func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// mcpConfig is the connector's configuration. It stays off without a
// resource URL to name in its tokens' audience.
func mcpConfig(c cfg, log zerolog.Logger) gateway.MCPConfig {
	if !c.MCPEnabled {
		return gateway.MCPConfig{}
	}
	resource := c.MCPResourceURL
	if resource == "" && c.ConsoleURL != "" {
		resource = strings.TrimSuffix(c.ConsoleURL, "/") + "/mcp"
	}
	if resource == "" {
		log.Warn().Msg("MCP_ENABLED=true but neither MCP_RESOURCE_URL nor CONSOLE_URL is set: the chat connector stays off")
		return gateway.MCPConfig{}
	}
	log.Info().Str("resource", resource).Msg("chat connector enabled at /mcp")
	return gateway.MCPConfig{Enabled: true, ResourceURL: resource, AuthorizationServer: c.MCPAuthorizationServer,
		Scope: c.MCPScope, WriteScope: c.MCPWriteScope, Clients: splitList(c.MCPClients), ClientSecrets: splitPairs(c.MCPClientSecrets), Version: c.ServiceVersion,
		OpenAIAppsChallenge: c.MCPOpenAIAppsChallenge}
}

// splitPairs parses "key=value,key=value", dropping malformed entries.
func splitPairs(v string) map[string]string {
	out := map[string]string{}
	for _, kv := range splitList(v) {
		if k, val, ok := strings.Cut(kv, "="); ok && k != "" && val != "" {
			out[strings.TrimSpace(k)] = strings.TrimSpace(val)
		}
	}
	return out
}

// runSecurityCheck prints the installation's checks, as platform
// administrators see them on the Security check page: 1 when one failed.
func runSecurityCheck(ctx context.Context, c cfg) int {
	pool, err := db.Connect(ctx, c.DatabaseURL)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stdout, "  FAIL  the database could not be reached: %v\n", err)
		return 1
	}
	defer pool.Close()
	deps := gateway.SecurityWatchDeps{
		Control: pool, Signup: gateway.SignupConfig{Enabled: c.SignupEnabled, Playground: c.Playground},
		MCP: mcpConfig(c, zerolog.Nop()), TemporaryPasswords: c.TemporaryPasswords,
		PublicURL: c.ConsoleURL, KeycloakPublic: firstNonEmptyString(c.KeycloakIssuer, c.KeycloakURL),
		Updates: gateway.NewUpdateCheck(c.UpdateCheck, c.UpdateCheckURL), MailRelay: c.SMTPHost,
	}
	return gateway.PrintInstallationChecks(ctx, deps, c.LegalHosting, strings.EqualFold(c.TenantDBMode, "dedicated"), os.Stdout)
}
