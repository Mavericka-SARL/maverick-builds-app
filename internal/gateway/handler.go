package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	importpkgv1 "github.com/mavericks-engine/mavericks/gen/go/importpkg/v1"
	workflowv1 "github.com/mavericks-engine/mavericks/gen/go/workflow/v1"
	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/identity"
	"github.com/mavericks-engine/mavericks/internal/imagedata"
	"github.com/mavericks-engine/mavericks/internal/importpkg"
	"github.com/mavericks-engine/mavericks/internal/integration"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/internal/modeltransfer"
	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/internal/plan"
	"github.com/mavericks-engine/mavericks/internal/query"
	"github.com/mavericks-engine/mavericks/internal/readmem"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
	"github.com/mavericks-engine/mavericks/internal/rollup"
	"github.com/mavericks-engine/mavericks/internal/tags"
	"github.com/mavericks-engine/mavericks/internal/timedim"
	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/mavericks-engine/mavericks/internal/workflow/assignee"
	"github.com/mavericks-engine/mavericks/internal/writeguard"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/dbx"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
	"github.com/mavericks-engine/mavericks/pkg/license"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

type handler struct {
	// twoStep remembers who must have two-step sign-in (two_step.go).
	twoStep twoStepCache
	log     zerolog.Logger
	// mux is the route table registerRoutes built, for in-process calls
	// made as the caller (callAsCaller).
	mux *http.ServeMux
	// db routes every query: a request whose tenant was resolved (see
	// tenant.go) runs against that tenant's own database, everything else
	// against the control plane. Handlers use it exactly like a pool;
	// db.For(ctx) hands the chosen pool to packages that want one.
	db      *tenantdb.Handle
	devMode bool
	jwks    *identity.JWKSValidator // nil in dev mode
	// testProvider, when set, is returned by buildProviderForRequest instead
	// of resolving DB-stored settings and constructing a real network
	// client — the only seam for exercising aiSendMessage's real SSE
	// tool-call loop end to end without hitting a live LLM API. Never set
	// outside tests (NewHandler never sets it).
	testProvider providers.Provider
	// sheets, when set, replaces the real docs.google.com fetcher used by
	// the Google Sheets import endpoints — the seam for pointing sheet
	// fetches at an httptest server. Never set outside tests (NewHandler
	// never sets it); nil means the zero-value fetcher, which targets the
	// real docs.google.com.
	sheets *importpkg.SheetFetcher
	// sheetsTokenURL / sheetsAPIBase point a tenant's stored Google service
	// account at a test's fake Google; empty in production.
	sheetsTokenURL, sheetsAPIBase string
	// kc provisions real Keycloak accounts for console-created users. nil
	// means "no identity provider wired", which is the normal state for the
	// dev stack: there, X-Dev-User personas stand in for real accounts and
	// user creation keeps writing the synthetic "admin-created-<email>"
	// subject that resolveDevActor understands.
	//
	// Outside dev mode a nil kc makes user creation fail loudly rather than
	// writing that synthetic subject, because under JWKS validation the token
	// subject is a UUID that can never match it — which is exactly how the
	// console came to create accounts that silently could not log in.
	kc *keycloak.Client
	// tempPasswords: a new account gets a temporary password the
	// administrator hands over, not an invitation e-mail
	// (temporary_passwords.go).
	tempPasswords bool
	soffice       string
	// updates asks which release is the newest (UPDATE_CHECK); nil: off.
	updates *UpdateCheck
	// lic answers edition and feature questions for gated routes (see
	// license.go). nil behaves as the community edition, which is what a
	// handler built without Deps.License gets.
	lic *license.Manager
	// kcPublicURL/kcRealm name the identity-provider registry as the
	// world sees it, for the endpoints a tenant registers at their own
	// provider. publicURL is this deployment's own origin, for the SCIM
	// base URL shown to the tenant admin.
	kcPublicURL, kcRealm, publicURL string
	// discover throttles the unauthenticated sign-in discovery endpoint.
	discover discoverLimiter
	// lastSeen throttles the per-account last_seen_at refresh.
	lastSeenMu sync.Mutex
	lastSeen   map[string]time.Time
	// standIns throttles the refresh of platform admins' stand-ins in
	// tenant databases (ensureStandIn), keyed by tenant and account.
	standInMu sync.Mutex
	standIns  map[string]time.Time
	// presence caches what the control plane holds of a subject, for routing
	// (controlPresenceOf).
	presenceMu sync.Mutex
	presence   map[string]presenceEntry
	active     map[string]activeEntry
	// mailer is the deployment's SMTP relay, nil when none is configured —
	// the console warns before e-mail notifications are switched on, and an
	// administrator can send themselves a test message through it.
	mailer notification.Mailer
	// plans answers plan and limit questions per tenant (internal/plan,
	// see plan.go); signup is the public sign-up configuration and
	// signupLimit throttles it per address.
	plans       *plan.Enforcer
	signupCfg   SignupConfig
	signupLimit discoverLimiter
	// google caches whether the realm offers Google sign-in (google_signin.go).
	google googleOffer
	// resetLimit throttles "Forgot password?" submissions per visitor for the
	// Compose stack's Caddy (edge_ratelimit.go).
	resetLimit discoverLimiter
	// signInLimit throttles sign-in form submissions per visitor, the same way.
	signInLimit discoverLimiter
	// mailRelay is Deps.MailRelay.
	mailRelay string
	// legalCfg is who operates this deployment and which documents it
	// publishes (legal.go).
	legalCfg LegalConfig
	// owners caches which tenant an application, model or workspace
	// belongs to (plan.go).
	ownerMu sync.Mutex
	owners  map[string]ownerEntry
	// tokenClients are the OAuth clients whose tokens the REST API accepts
	// (restClaims); mcp configures the chat-reporting connector (mcp.go).
	tokenClients []string
	mcp          MCPConfig
	// services connects the optional services, the Forecasting Engine and
	// the AI Advisor (services.go); nil, neither is installed.
	services *Services
}

// Deps are the optional collaborators a handler can be built with. Every field
// may be zero; each route that needs one says what happens when it is missing.
type Deps struct {
	Keycloak *keycloak.Client
	// Router gives each tenant its own database. nil keeps every tenant in
	// the database DATABASE_URL points at, which is what the dev stack and
	// every existing deployment do until they are migrated.
	Router *tenantdb.Router
	// License is the key in force; nil means community edition.
	License *license.Manager
	// Mailer is the SMTP relay for outbound e-mail; nil when the deployment
	// has none.
	Mailer notification.Mailer
	// KeycloakPublicURL and KeycloakRealm name the identity-provider
	// registry as browsers reach it; PublicURL is this deployment's origin.
	KeycloakPublicURL string
	KeycloakRealm     string
	PublicURL         string
	// Signup opens public self-service sign-up (signup.go).
	Signup SignupConfig
	// TemporaryPasswords gives a new account a temporary password instead of
	// an invitation e-mail, for a deployment with no SMTP relay
	// (temporary_passwords.go). Ignored with Signup.Enabled or
	// Signup.Playground: there tenants do not trust one another.
	TemporaryPasswords bool
	// SignInAttemptsPerMinute is each address's budget of sign-in form
	// submissions through the Compose stack's Caddy (edge_ratelimit.go);
	// 0 means signInAttemptsDefault.
	SignInAttemptsPerMinute int
	// MailRelay is the SMTP host mail goes through, for the Security check;
	// empty: none is set.
	MailRelay string
	// UpdateCheck asks which release is the newest, for the Security check;
	// nil when the operator did not turn it on.
	UpdateCheck *UpdateCheck
	// ReconcileSoffice is the LibreOffice program a workbook reconciliation
	// recalculates a case with ("": such cases are skipped).
	ReconcileSoffice string
	// Legal identifies the operator and its published documents (legal.go).
	// Zero means this deployment publishes none, and the sign-up page then
	// claims agreement to nothing.
	Legal LegalConfig
	// Plans is the enforcer shared with the usage sweep, so a sweep's
	// verdict reaches requests at once; nil builds a private one.
	Plans *plan.Enforcer
	// TokenClients are the OAuth clients (a token's azp) the REST API
	// accepts tokens from; empty means DefaultTokenClients.
	TokenClients []string
	// MCP mounts the chat connector (mcp.go): reads, and cell writes for a
	// token granted grids:write; the zero
	// value leaves it off.
	MCP MCPConfig
	// ModelLinks, when set, is filled in with this handler so the caller
	// can run model links (model_links.go) on its databases.
	ModelLinks *ModelLinks
	// Services, when set, is filled in with this handler and connects the
	// optional services (services.go); cmd/gateway serves its listener.
	Services *Services
	// TenantDeleter, when set, is filled in with this handler so a
	// background job can delete tenants through the one deletion path.
	TenantDeleter *TenantDeleter
}

// DefaultTokenClients is the console's own client, the only one whose tokens
// the REST API accepts unless TokenClients says otherwise.
var DefaultTokenClients = []string{"mavericks-web"}

// inviteLifetime is how long a set-your-password link stays valid. Keycloak's
// default is 12 hours, which routinely expires before someone invited on a
// Friday afternoon reads their mail; three days spans a weekend without
// leaving the link usable indefinitely.
const inviteLifetime = 72 * time.Hour

var devPersonas = map[string]string{
	// OPEX Planning personas
	"dept_head":      "demo-dept-head-001",
	"finance":        "demo-finance-001",
	"developer":      "demo-dev-001",
	"tenant_admin":   "demo-admin-001",
	"platform_admin": "demo-platform-admin-001",
	// Budget Planning personas
	"cfo":         "budget-cfo-001",
	"finance_mgr": "budget-finmgr-001",
	"dept_eng":    "budget-depteng-001",
	"dept_sales":  "budget-deptsales-001",
	"dept_ops":    "budget-deptops-001",
	// Sales Tracker personas (TechFlow Inc)
	"sales_rep": "sales-rep-001",
	"sales_mgr": "sales-mgr-001",
	// Payroll (Salary Budgeting) personas — platform_admin/developer reuse
	// the shared demo accounts
	"payroll_admin": "payroll-tenant-admin-001",
	"general_mgr":   "payroll-gm-001",
	"cc_mgr_sales":  "payroll-ccm-sales-001",
	"cc_mgr_ops":    "payroll-ccm-ops-001",
	"cc_mgr_ga":     "payroll-ccm-ga-001",
}

func NewHandler(log zerolog.Logger, pool *pgxpool.Pool, jwks *identity.JWKSValidator) http.Handler {
	return NewHandlerWithDeps(log, pool, jwks, Deps{})
}

// NewHandlerWithDeps is the full constructor; NewHandler delegates to it.
func NewHandlerWithDeps(log zerolog.Logger, pool *pgxpool.Pool, jwks *identity.JWKSValidator, deps Deps) http.Handler {
	writeguard.LiveValues = liveClosedRuleValues
	h := &handler{
		log:         log,
		db:          tenantdb.NewHandle(pool, deps.Router),
		devMode:     os.Getenv("DEV_MODE") == "true",
		jwks:        jwks,
		kc:          deps.Keycloak,
		lic:         deps.License,
		kcPublicURL: deps.KeycloakPublicURL, kcRealm: deps.KeycloakRealm, publicURL: deps.PublicURL,

		mailer:      deps.Mailer,
		signupCfg:   deps.Signup,
		legalCfg:    deps.Legal,
		signupLimit: discoverLimiter{rate: signupRate, burst: signupBurst},
		resetLimit:  discoverLimiter{rate: resetPasswordRate, burst: resetPasswordBurst},
		signInLimit: signInLimiter(deps.SignInAttemptsPerMinute),
	}
	h.tempPasswords = deps.TemporaryPasswords && !deps.Signup.Enabled && !deps.Signup.Playground
	h.mailRelay = strings.TrimSpace(deps.MailRelay)
	h.soffice = deps.ReconcileSoffice
	h.updates = deps.UpdateCheck
	h.plans = deps.Plans
	if h.plans == nil {
		h.plans = plan.NewEnforcer(h.db.Control())
	}
	h.tokenClients = deps.TokenClients
	if len(h.tokenClients) == 0 {
		h.tokenClients = DefaultTokenClients
	}
	h.mcp = deps.MCP
	mux := http.NewServeMux()
	h.registerRoutes(mux, nil)
	// appIDMiddleware first: tenant routing reads the application id it puts
	// in the context; the plan guard needs the routed tenant. The connector's
	// reads run through this same chain (mcpReader), behind delegatedReadGate.
	// A personal API token is resolved to its person before routing, which
	// needs to know whose request it is.
	// The two-step gate needs the routed tenant, and stands before the plan
	// guard: a person who must set up two-step sign-in is told that first.
	api := appIDMiddleware(h.apiTokenAuth(h.tenantRouting(h.delegatedReadGate(h.twoStepGate(h.planGuard(mux))))))
	if deps.TenantDeleter != nil {
		deps.TenantDeleter.h = h
	}
	if deps.ModelLinks != nil {
		deps.ModelLinks.h, deps.ModelLinks.api = h, api
	}
	if deps.Services != nil {
		h.services = deps.Services
		deps.Services.attach(h, api, log)
	}
	return limitRequestBodies(legalTrailingSlash(h.rulesOncePerRead(h.mountMCP(api))))
}

// rulesOncePerRead lets a read (GET or HEAD) work a person's access rules
// out once, however many of its parts ask, and share them with every read of
// the model until its data changes (writeguard.WithReadRules): the tables list
// resolved each table's permissions with the rules read again, 16 times for a
// development-programme project manager whose rules took 0.2–0.6 s, and each
// list of a dashboard (tables, dimensions, metrics, records) once more
// (2026-11-29). A read changes no rule; a write reads them afresh. It also
// gives the read its memory of what it looks up (internal/readmem): asked
// once per read, and kept across reads of a model while the model's stamp is
// unchanged.
func (h *handler) rulesOncePerRead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			r = r.WithContext(readmem.WithRequest(writeguard.WithReadRules(r.Context(), h.revisionReadScope)))
		}
		next.ServeHTTP(w, r)
	})
}

// maxRequestBodyBytes caps every request body the gateway reads. It is the
// limit ingress-nginx enforced in front of the gateway (proxy-body-size 32m)
// until 2026-09; neither Traefik nor the Compose stack's Caddy enforces one by
// default, and most JSON endpoints decode the whole body into memory. Handlers
// with tighter limits of their own (imports: 16 MB) keep them.
const maxRequestBodyBytes = 32 << 20

// limitRequestBodies makes a body larger than maxRequestBodyBytes fail when
// it is read (the handler answers its usual error for an unreadable body), so
// the cap no longer depends on which proxy sits in front of the gateway.
func limitRequestBodies(next http.Handler) http.Handler {
	return http.MaxBytesHandler(next, maxRequestBodyBytes)
}

// RouteInfo describes one endpoint registerRoutes wires up: its HTTP method
// (empty if the underlying handler still dispatches multiple methods/
// sub-paths internally instead of exposing them as distinct patterns), its mux
// pattern, and the auth level required to reach it.
type RouteInfo struct {
	Method  string
	Pattern string
	Auth    string
}

// BuildRoutes returns the route table registerRoutes would wire into a real
// mux, without needing a database connection — route registration itself
// never touches h.db.For(ctx). Used by route_spec_parity_test.go to check the
// manual router against api/openapi.yaml.
func BuildRoutes() []RouteInfo {
	h := &handler{}
	var routes []RouteInfo
	h.registerRoutes(http.NewServeMux(), &routes)
	return routes
}

func (h *handler) registerRoutes(mux *http.ServeMux, routes *[]RouteInfo) {
	if routes == nil {
		h.mux = mux
	}
	// register performs the real mux registration and, when routes is
	// non-nil (BuildRoutes' introspection path), records it for tooling. An
	// empty method registers a bare pattern matching any method, identically
	// to the historical mux.HandleFunc(pattern, fn) call it replaces.
	register := func(method, pattern, auth string, fn http.HandlerFunc) {
		if routes != nil {
			*routes = append(*routes, RouteInfo{Method: method, Pattern: pattern, Auth: auth})
		}
		if method == "" {
			mux.HandleFunc(pattern, fn)
		} else {
			mux.HandleFunc(method+" "+pattern, fn)
		}
	}

	// Helpers used below
	// The builder and administrator wrappers (dev, adm, devOrAdm, userAdm,
	// tenantAdm) mark their requests builderRoute: there a business role the
	// caller also holds opens no application (builderRouteKey). dev marks
	// its requests developerRoute as well: there only developer reach opens
	// an application, and the caller's admin scope counts only in the
	// tenants its developer grants reach (developerRouteKey). adm and
	// tenantAdm mark theirs adminRoute: there only the tenants the caller is
	// tenant admin of count, never a developer tier (adminRouteKey).
	dev := func(fn http.HandlerFunc) http.HandlerFunc { return cors(h.guard(developerRoute(fn), "developer")) }
	adm := func(fn http.HandlerFunc) http.HandlerFunc {
		return cors(h.guard(adminRoute(fn), "platform_admin", "tenant_admin"))
	}
	ba := func(fn http.HandlerFunc) http.HandlerFunc { return cors(h.guard(fn, "business_admin")) }
	// baOrDev: named business roles (identity.business_role) are referenced
	// by workflow step assignee_roles, which a developer configures in the
	// Workflow editor — so a developer must also be able to create/manage
	// the roles their own workflow steps need, not just business_admin.
	// Scoped to the roles routes only (not the rest of the business-admin
	// surface — user management, workflow instance admin actions, etc. stay
	// business_admin-only) so this doesn't widen access beyond what's needed.
	baOrDev := func(fn http.HandlerFunc) http.HandlerFunc { return cors(h.guard(fn, "business_admin", "developer")) }
	devOrAdm := func(fn http.HandlerFunc) http.HandlerFunc {
		return cors(h.guard(builderRoute(fn), "developer", "platform_admin", "tenant_admin"))
	}
	userAdm := func(fn http.HandlerFunc) http.HandlerFunc {
		return cors(h.guard(builderRoute(fn), "developer", "platform_admin", "tenant_admin"))
	}

	// ── Core/misc + grid/cells/tasks/metrics ──────────────────────────────
	// Precise method+pattern registrations (HTTP contract documentation
	// Step 1); every other block below still registers bare patterns
	// pending the same treatment in a later batch.
	register("GET", "/healthz", "public", h.healthz)
	register("GET", "/edge/reset-password", "public", h.edgeResetPassword)
	register("GET", "/edge/sign-in", "public", h.edgeSignIn)
	register("GET", "/api/dev/personas", "any", cors(h.devPersonaList))
	register("GET", "/api/apps", "any", cors(h.userApps))
	register("GET", "/api/demo", "any", cors(h.demo))
	register("GET", "/api/me", "any", cors(h.me))
	register("PATCH", "/api/me/preferences", "any", cors(h.updateMyPreferences))
	register("GET", "/api/me/api-tokens", "any", cors(h.listAPITokens))
	register("POST", "/api/me/api-tokens", "any", cors(h.createAPIToken))
	register("DELETE", "/api/me/api-tokens/{id}", "any", cors(h.revokeAPIToken))
	register("GET", "/api/license", "any", cors(h.licenseInfo))
	// Installing a license key in the console (license_store.go).
	register("PUT", "/api/admin/license", "admin", cors(h.adminLicense))
	register("DELETE", "/api/admin/license", "admin", cors(h.adminLicense))
	// Self-service sign-up (public; signup.go) and the plan catalog
	// (plan.go). Both handlers guard themselves.
	register("GET", "/api/signup/options", "public", cors(h.signupOptions))
	// The terms and the privacy notice are read before an account exists
	// (legal.go), so this is public too.
	register("GET", "/api/legal", "public", cors(h.legalInfo))
	// The documents themselves: as JSON for the console's fallback page,
	// and as plain HTML at the console's own paths, which the Ingress and
	// the Compose Caddyfile route here (legal_pages.go).
	register("GET", "/api/legal/documents/{doc}", "public", cors(h.legalDocumentJSON))
	register("GET", "/terms", "public", h.legalPage("terms"))
	register("GET", "/privacy", "public", h.legalPage("privacy"))
	register("POST", "/api/signup", "public", cors(h.signup))
	register("GET", "/api/admin/plans", "admin", cors(h.adminPlans))
	register("GET", "/api/admin/dormancy", "admin", adm(h.adminDormancy))
	register("PUT", "/api/admin/plans/{key}", "admin", cors(h.adminPlanAction))
	register("POST", "/api/formula/refs", "any", cors(h.formulaRefs))
	register("GET", "/api/metrics", "any", cors(h.metrics))
	register("POST", "/api/cells", "any", cors(h.cells))
	// Many cells at once, all or nothing: a pasted block, a chat
	// connection's write (mcp.go).
	register("POST", "/api/cells/batch", "any", cors(h.cellsBatch))
	// Enterprise: every value a cell has held (ee/cellhistory).
	register("GET", "/api/cells/history", "any", cors(h.requireFeature(license.FeatureCellHistory, h.cellHistory)))
	register("GET", "/api/tasks", "any", cors(h.tasks))
	register("POST", "/api/tasks/{stepId}/complete", "any", cors(h.taskAction))
	register("GET", "/api/grid", "any", cors(h.gridEntry))
	register("GET", "/api/time-window", "any", cors(h.timeWindowCodes))
	register("GET", "/api/grid/export", "any", cors(h.gridExport))
	// Generic grid reads for readers other than the grid screen (grid_reads.go).
	register("GET", "/api/grids", "any", cors(h.gridCatalog))
	register("GET", "/api/grid/series", "any", cors(h.gridSeries))

	// Developer-only endpoints
	register("GET", "/api/developer/applications", "developer_or_admin", devOrAdm(h.adminTenants))
	register("POST", "/api/developer/models/{id}/set-default", "developer", dev(h.developerSetDefaultModel))
	register("PUT", "/api/developer/models/{id}/date-format", "developer", dev(h.developerSetDateFormat))
	register("POST", "/api/developer/models/{id}/percent-conversion", "developer", dev(h.developerPercentConversion))
	register("POST", "/api/developer/applications", "developer_or_admin", devOrAdm(h.adminTenants))
	register("GET", "/api/developer/revisions", "developer", dev(h.developerRevisions))
	register("POST", "/api/developer/revisions", "developer", dev(h.developerRevisions))
	register("PUT", "/api/developer/revisions/{id}/activate", "developer", dev(h.developerRevisionAction))
	register("POST", "/api/developer/revisions/{id}/recalculate", "developer", dev(h.recalculateRevision))
	register("POST", "/api/developer/grids/{id}/clear-values", "developer", dev(h.clearGridValues))
	register("POST", "/api/developer/grids/{id}/sample-values", "developer", dev(h.fillSampleValues))
	register("POST", "/api/developer/metrics/{id}/clear-values", "developer", dev(h.clearMetricValues))
	register("PATCH", "/api/developer/revisions/{id}", "developer", dev(h.developerRevisionAction))
	register("DELETE", "/api/developer/revisions/{id}", "developer", dev(h.developerRevisionAction))
	register("GET", "/api/developer/model", "developer", dev(h.developerModel))
	register("POST", "/api/developer/metrics", "developer", dev(h.developerMetrics))
	register("GET", "/api/developer/model-check", "developer", dev(h.modelCheck))
	register("GET", "/api/developer/reconciliation", "developer", dev(h.reconciliation))
	register("DELETE", "/api/developer/reconciliation", "developer", dev(h.reconciliation))
	register("PUT", "/api/developer/reconciliation/workbook", "developer", dev(h.reconciliationWorkbook))
	register("PUT", "/api/developer/reconciliation/map", "developer", dev(h.reconciliationMap))
	register("POST", "/api/developer/reconciliation/propose", "developer", dev(h.reconciliationPropose))
	register("POST", "/api/developer/reconciliation/run", "developer", dev(h.reconciliationRun))
	register("GET", "/api/developer/reconciliation/differences.csv", "developer", dev(h.reconciliationCSV))
	register("PUT", "/api/developer/model-check/ignores", "developer", dev(h.modelCheckIgnores))
	register("DELETE", "/api/developer/model-check/ignores", "developer", dev(h.modelCheckIgnores))
	register("PATCH", "/api/developer/metrics/{id}", "developer", dev(h.developerMetricAction))
	register("DELETE", "/api/developer/metrics/{id}", "developer", dev(h.developerMetricAction))
	register("GET", "/api/developer/dimensions", "developer", dev(h.developerDimensions))
	register("POST", "/api/developer/dimensions", "developer", dev(h.developerDimensions))
	register("PATCH", "/api/developer/dimensions/{dimId}", "developer", dev(h.developerDimensionAction))
	register("DELETE", "/api/developer/dimensions/{dimId}", "developer", dev(h.developerDimensionAction))
	register("POST", "/api/developer/dimensions/{dimId}/members", "developer", dev(h.developerDimensionAction))
	register("POST", "/api/developer/dimensions/{dimId}/members/generate", "developer", dev(h.developerDimensionAction))
	register("PATCH", "/api/developer/dimensions/{dimId}/members/{memberId}", "developer", dev(h.developerDimensionAction))
	register("DELETE", "/api/developer/dimensions/{dimId}/members/{memberId}", "developer", dev(h.developerDimensionAction))
	register("PUT", "/api/developer/dimensions/{dimId}/members/order", "developer", dev(h.reorderDimensionMembers))
	register("GET", "/api/developer/dimensions/{dimId}/properties", "developer", dev(h.developerDimensionAction))
	register("POST", "/api/developer/dimensions/{dimId}/properties", "developer", dev(h.developerDimensionAction))
	register("PATCH", "/api/developer/dimensions/{dimId}/properties/{propId}", "developer", dev(h.developerDimensionAction))
	register("DELETE", "/api/developer/dimensions/{dimId}/properties/{propId}", "developer", dev(h.developerDimensionAction))
	register("GET", "/api/developer/grids", "developer", dev(h.developerGrids))
	register("POST", "/api/developer/grids", "developer", dev(h.developerGrids))
	register("PATCH", "/api/developer/grids/{id}", "developer", dev(h.developerGridAction))
	register("DELETE", "/api/developer/grids/{id}", "developer", dev(h.developerGridAction))
	register("PUT", "/api/developer/grids/{id}/metrics/order", "developer", dev(h.reorderGridMetrics))
	register("POST", "/api/developer/grids/{id}/metrics/{metricId}", "developer", dev(h.developerGridAction))
	register("DELETE", "/api/developer/grids/{id}/metrics/{metricId}", "developer", dev(h.developerGridAction))
	register("POST", "/api/developer/grids/{id}/dimensions/{dimId}", "developer", dev(h.developerGridAction))
	register("PATCH", "/api/developer/grids/{id}/dimensions/{dimId}", "developer", dev(h.developerGridAction))
	register("DELETE", "/api/developer/grids/{id}/dimensions/{dimId}", "developer", dev(h.developerGridAction))
	register("GET", "/api/developer/folders", "developer", dev(h.developerFolders))
	register("POST", "/api/developer/folders", "developer", dev(h.developerFolders))
	register("PATCH", "/api/developer/folders/{id}", "developer", dev(h.developerFolderAction))
	register("DELETE", "/api/developer/folders/{id}", "developer", dev(h.developerFolderAction))
	register("GET", "/api/developer/dashboards", "developer", dev(h.developerDashboards))
	register("POST", "/api/developer/dashboards", "developer", dev(h.developerDashboards))
	register("PATCH", "/api/developer/dashboards/{id}", "developer", dev(h.developerDashboardAction))
	register("PUT", "/api/developer/dashboards/order", "developer", dev(h.reorderDashboards))
	register("POST", "/api/developer/dashboards/{id}/arrange", "developer", dev(h.arrangeDashboard))
	register("DELETE", "/api/developer/dashboards/{id}", "developer", dev(h.developerDashboardAction))
	register("POST", "/api/developer/dashboards/{id}/widgets", "developer", dev(h.developerDashboardAction))
	register("PATCH", "/api/developer/dashboards/{id}/widgets/{widgetId}", "developer", dev(h.developerDashboardAction))
	register("DELETE", "/api/developer/dashboards/{id}/widgets/{widgetId}", "developer", dev(h.developerDashboardAction))
	register("GET", "/api/folders", "any", cors(h.businessFolders))
	// Import is open to any authenticated actor, same as /api/cells — the
	// generic write guard (writeguard.CheckWrite, applied inside
	// importpkg.Store.CommitImport) is what decides whether a given write is
	// allowed, not a platform role. A cost-center manager must be able to
	// import their own scope's facts exactly as they can write cells
	// directly; gating this to "developer" would make that structurally
	// impossible regardless of any access rule granted to them.
	register("POST", "/api/import/upload", "any", cors(h.importUpload))
	register("POST", "/api/import/dimension-members", "developer", dev(h.importDimensionMembers))
	register("POST", "/api/import/reshape-preview", "developer", dev(h.importReshapePreview))
	// "any" for the same reason as upload: fetching a link-shared sheet is
	// the read half of an import any cell-writer may perform; the commit
	// that follows is what writeguard polices.
	register("POST", "/api/import/sheets/fetch", "any", cors(h.importSheetFetch))
	register("POST", "/api/import/parse-workbook", "any", cors(h.importParseWorkbook))
	register("POST", "/api/import/template-workbook", "any", cors(h.importTemplateWorkbook))
	register("GET", "/api/import/jobs", "any", cors(h.importJobs))
	register("DELETE", "/api/import/jobs/{id}", "any", cors(h.importJobAction))
	register("GET", "/api/developer/debug/facts", "developer", dev(h.debugFacts))
	register("GET", "/api/developer/debug/calc", "developer", dev(h.debugCalc))
	register("GET", "/api/developer/integrations", "developer", dev(h.developerIntegrations))
	register("POST", "/api/developer/integrations", "developer", dev(h.developerIntegrations))
	register("GET", "/api/developer/integration-templates", "developer", dev(h.developerIntegrationTemplates))
	register("POST", "/api/developer/integration-templates", "developer", dev(h.developerIntegrationTemplates))
	register("POST", "/api/developer/integration-templates/{id}/use", "developer", dev(h.developerIntegrationTemplateUse))
	register("DELETE", "/api/developer/integration-templates/{id}", "developer", dev(h.developerIntegrationTemplateDelete))
	register("PATCH", "/api/developer/integrations/{id}/config", "developer", dev(h.developerIntegrationAction))
	register("GET", "/api/developer/integrations/{id}/runs", "developer", dev(h.developerIntegrationAction))
	register("GET", "/api/developer/integrations/{id}", "developer", dev(h.developerIntegrationAction))
	register("PATCH", "/api/developer/integrations/{id}", "developer", dev(h.developerIntegrationAction))
	register("DELETE", "/api/developer/integrations/{id}", "developer", dev(h.developerIntegrationAction))
	register("POST", "/api/developer/integrations/export-preview", "developer", dev(h.exportPreview))
	register("POST", "/api/developer/integrations/{id}/duplicate", "developer", dev(h.restAPIIntegrationSubAction))
	register("POST", "/api/developer/integrations/{id}/validate", "developer", dev(h.restAPIIntegrationSubAction))
	register("POST", "/api/developer/integrations/{id}/test", "developer", dev(h.restAPIIntegrationSubAction))
	register("GET", "/api/developer/model-links", "developer", dev(h.developerModelLinks))
	// The optional services (services.go): whether each is there, for every
	// signed-in person (a widget says when its service is stopped); jobs, for
	// the model's developers (stage 1: the widgets and automations that start
	// jobs for business users come later).
	register("GET", "/api/services/status", "any", cors(h.servicesStatus))
	register("GET", "/api/forecasting/methods", "developer", dev(h.forecastMethods))
	register("GET", "/api/forecasting/library", "developer", dev(h.forecastLibrary))
	register("PUT", "/api/forecasting/library/{methodId}", "developer", dev(h.forecastLibrarySet))
	register("GET", "/api/forecasting/jobs", "developer", dev(h.forecastJobs))
	register("POST", "/api/forecasting/jobs", "developer", dev(h.forecastJobs))
	register("GET", "/api/forecasting/jobs/{id}", "developer", dev(h.forecastJob))
	register("POST", "/api/forecasting/jobs/{id}/cancel", "developer", dev(h.forecastJobCancel))
	// The developers' API of stage 4: a forecast definition run now, as an
	// automation would run it, and saved forecasts against actuals.
	register("POST", "/api/forecasting/runs", "developer", dev(h.forecastRuns))
	register("GET", "/api/forecasting/accuracy", "developer", dev(h.forecastAccuracy))
	// Custom methods (stage 5d): the tenant's own code, in the sandbox, where
	// the server's operator allowed it.
	register("GET", "/api/forecasting/custom-methods", "developer", dev(h.customMethods))
	register("POST", "/api/forecasting/custom-methods", "developer", dev(h.customMethods))
	register("PUT", "/api/forecasting/custom-methods/{id}", "developer", dev(h.customMethod))
	register("POST", "/api/forecasting/custom-methods/{id}/test", "developer", dev(h.customMethod))
	register("POST", "/api/forecasting/custom-methods/{id}/retire", "developer", dev(h.customMethod))
	register("POST", "/api/forecasting/custom-methods/{id}/restore", "developer", dev(h.customMethod))
	// Remote methods (stage 5c): the tenant's registrations, by its developers.
	register("GET", "/api/forecasting/remote-methods", "developer", dev(h.remoteMethods))
	register("POST", "/api/forecasting/remote-methods", "developer", dev(h.remoteMethods))
	register("PUT", "/api/forecasting/remote-methods/{id}", "developer", dev(h.remoteMethod))
	register("POST", "/api/forecasting/remote-methods/{id}/test", "developer", dev(h.remoteMethod))
	register("POST", "/api/forecasting/remote-methods/{id}/retire", "developer", dev(h.remoteMethod))
	register("POST", "/api/forecasting/remote-methods/{id}/restore", "developer", dev(h.remoteMethod))
	register("GET", "/api/forecasting/remote-methods/{id}/calls", "developer", dev(h.remoteMethod))
	register("PATCH", "/api/developer/model-links/{id}", "developer", dev(h.developerModelLinkSwitch))
	register("GET", "/api/developer/model-link-sources", "developer", dev(h.developerModelLinkSources))
	register("GET", "/api/developer/integration-runs/{runId}", "developer", dev(h.integrationRunDetail))
	register("POST", "/api/developer/integration-runs/{runId}/cancel", "developer", dev(h.integrationRunDetail))
	register("GET", "/api/developer/integration-connections", "developer", dev(h.integrationConnections))
	register("POST", "/api/developer/integration-connections", "developer", dev(h.integrationConnections))
	register("PATCH", "/api/developer/integration-connections/{id}", "developer", dev(h.integrationConnectionAction))
	register("DELETE", "/api/developer/integration-connections/{id}", "developer", dev(h.integrationConnectionAction))
	register("POST", "/api/developer/integration-connections/{id}/test", "developer", dev(h.integrationConnectionAction))
	register("POST", "/api/developer/integration-connections/{id}/oauth/start", "developer", dev(h.integrationConnectionAction))
	register("POST", "/api/developer/integration-connections/{id}/oauth/disconnect", "developer", dev(h.integrationConnectionAction))
	// The provider sends the browser here after consent; the state is the
	// only credential it arrives with (rest_api_integrations.go).
	register("GET", "/api/integrations/oauth/callback", "public", cors(h.integrationOAuthCallback))
	register("GET", "/api/integrations", "any", cors(h.listIntegrations))
	register("POST", "/api/integrations/{id}/run", "any", cors(h.integrationRun))
	register("GET", "/api/integration-runs/{runId}", "any", cors(h.myIntegrationRun))
	register("GET", "/api/integrations/{id}/export", "any", cors(h.integrationExport))
	register("GET", "/api/developer/form-integrations", "developer", dev(h.developerFormIntegrations))
	register("POST", "/api/developer/form-integrations", "developer", dev(h.developerFormIntegrations))
	register("POST", "/api/developer/form-integrations/{id}/backfill", "developer", dev(h.developerFormIntegrationAction))
	register("GET", "/api/developer/form-integrations/{id}/preview", "developer", dev(h.developerFormIntegrationAction))
	register("PATCH", "/api/developer/form-integrations/{id}", "developer", dev(h.developerFormIntegrationAction))
	register("DELETE", "/api/developer/form-integrations/{id}", "developer", dev(h.developerFormIntegrationAction))
	register("GET", "/api/developer/workflows", "developer", dev(h.developerWorkflows))
	register("POST", "/api/developer/workflows", "developer", dev(h.developerWorkflows))
	register("GET", "/api/developer/workflows/{id}", "developer", dev(h.developerWorkflowAction))
	register("PATCH", "/api/developer/workflows/{id}", "developer", dev(h.developerWorkflowAction))
	register("DELETE", "/api/developer/workflows/{id}", "developer", dev(h.developerWorkflowAction))
	register("POST", "/api/developer/workflows/{id}/validate", "developer", dev(h.developerWorkflowAction))
	register("POST", "/api/developer/workflows/{id}/publish", "developer", dev(h.developerWorkflowAction))
	register("POST", "/api/developer/workflows/{id}/archive", "developer", dev(h.developerWorkflowAction))
	register("POST", "/api/developer/workflows/{id}/restore", "developer", dev(h.developerWorkflowAction))
	register("POST", "/api/developer/workflows/{id}/duplicate", "developer", dev(h.developerWorkflowAction))
	register("GET", "/api/developer/workflows/{id}/usage", "developer", dev(h.developerWorkflowAction))
	register("GET", "/api/developer/workflows/{id}/instances", "developer", dev(h.developerWorkflowAction))
	register("POST", "/api/developer/workflows/{id}/test-run", "developer", dev(h.developerWorkflowAction))
	register("GET", "/api/developer/workflow-trigger-events", "developer", dev(h.developerWorkflowTriggerEvents))
	register("GET", "/api/developer/workflow-roles", "developer", dev(h.developerWorkflowRoles))

	// AI assistant endpoints (developer only — tightened from developer_or_admin
	// to match every manual developer-console write endpoint exactly, closing
	// a real gap where an admin with no developer role could reach AI writes
	// that mutate the exact same model.* rows the dev()-gated manual endpoints
	// protect).
	register("GET", "/api/ai/sessions", "developer", dev(h.aiSessions))
	register("POST", "/api/ai/sessions", "developer", dev(h.aiSessions))
	register("DELETE", "/api/ai/sessions/{id}", "developer", dev(h.aiDeleteSession))
	register("PATCH", "/api/ai/sessions/{id}", "developer", dev(h.aiSessionDetail))
	register("GET", "/api/ai/sessions/{id}", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/messages", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/promote-draft", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/restore", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/discard-draft", "developer", dev(h.aiSessionDetail))
	register("GET", "/api/ai/sessions/{id}/proposals", "developer", dev(h.aiSessionDetail))
	register("GET", "/api/ai/sessions/{id}/memory", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/memory/compact", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/attach-plan", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/plan/approve", "developer", dev(h.aiSessionDetail))
	register("GET", "/api/ai/plans", "developer", dev(h.aiPlanRefs))
	register("POST", "/api/ai/sessions/{id}/documents", "developer", dev(h.aiSessionDetail))
	register("DELETE", "/api/ai/sessions/{id}/documents/{docId}", "developer", dev(h.aiSessionDetail))
	register("GET", "/api/ai/sessions/{id}/workbook-map", "developer", dev(h.aiWorkbookMap))
	register("GET", "/api/ai/sessions/{id}/conversions", "developer", dev(h.aiConversions))
	register("GET", "/api/ai/sessions/{id}/conversions/{cid}", "developer", dev(h.aiConversions))
	register("POST", "/api/ai/sessions/{id}/proposals/{pid}/confirm", "developer", dev(h.aiSessionDetail))
	register("POST", "/api/ai/sessions/{id}/proposals/{pid}/reject", "developer", dev(h.aiSessionDetail))
	// The chat connector's connection details, for every signed-in person
	// from the account menu (mcp.go).
	register("GET", "/api/connector", "any", cors(h.connectorInfo))
	register("GET", "/api/me/connections", "any", cors(h.listConnectorConnections))
	register("DELETE", "/api/me/connections/{client}", "any", cors(h.endConnectorConnection))
	register("GET", "/api/ai/settings", "developer", dev(h.aiSettings))
	register("PUT", "/api/ai/settings", "developer", dev(h.aiSettings))
	register("POST", "/api/ai/settings/test", "developer", dev(h.aiTestSettings))
	register("POST", "/api/ai/settings/models", "developer", dev(h.aiListModels))

	// Admin endpoints. User-management routes are shared with developers; the
	// remaining admin routes stay restricted to platform/tenant admins.
	register("GET", "/api/admin/me", "admin", adm(h.adminMe))
	register("GET", "/api/admin/model-links", "admin", adm(h.adminModelLinks))
	register("PATCH", "/api/admin/model-links/{id}", "admin", adm(h.adminModelLinkSwitch))
	register("GET", "/api/admin/infra/nodes", "admin", adm(h.adminInfraNodes))
	register("GET", "/api/admin/tenants", "admin", adm(h.adminTenants))
	register("POST", "/api/admin/tenants", "admin", adm(h.adminTenants))
	register("PATCH", "/api/admin/tenants/{id}", "admin", adm(h.adminTenantAction))
	// A tenant's own administrator or a platform administrator.
	tenantAdmOnly := func(fn http.HandlerFunc) http.HandlerFunc {
		return cors(h.guard(adminRoute(fn), "tenant_admin", "platform_admin"))
	}
	register("POST", "/api/admin/tenants/{id}/getting-started", "admin", tenantAdmOnly(h.addGettingStarted))
	register("DELETE", "/api/admin/tenants/{id}", "admin", adm(h.adminTenantAction))
	register("GET", "/api/admin/applications", "admin", adm(h.adminApplications))
	register("POST", "/api/admin/applications", "admin", adm(h.adminApplications))
	register("PATCH", "/api/admin/applications/{id}", "admin", adm(h.adminApplicationAction))
	register("DELETE", "/api/admin/applications/{id}", "admin", adm(h.adminApplicationAction))
	register("POST", "/api/admin/models", "admin", adm(h.adminModels))
	register("PATCH", "/api/admin/models/{id}", "admin", adm(h.adminModelAction))
	register("PUT", "/api/admin/models/{id}/active-revision", "admin", adm(h.adminModelAction))
	register("DELETE", "/api/admin/models/{id}", "admin", adm(h.adminModelAction))
	// Model export/import: the tenant's own administrator and the platform
	// administrator (who has every tenant's capabilities, decided
	// 2026-09-20), never a developer — moving whole models across tenants
	// is an owner action.
	tenantAdm := func(fn http.HandlerFunc) http.HandlerFunc {
		return cors(h.guard(adminRoute(fn), "tenant_admin", "platform_admin"))
	}
	register("GET", "/api/admin/models/{id}/export", "admin", tenantAdm(h.adminModelExport))
	register("POST", "/api/admin/models/import", "admin", tenantAdm(h.adminModelImport))
	register("POST", "/api/admin/revisions", "admin", adm(h.adminRevisions))
	register("PATCH", "/api/admin/revisions/{id}", "admin", adm(h.adminRevisionAction))
	register("DELETE", "/api/admin/revisions/{id}", "admin", adm(h.adminRevisionAction))
	register("GET", "/api/admin/users", "user_admin", userAdm(h.adminUsers))
	register("POST", "/api/admin/users", "user_admin", userAdm(h.adminUsers))
	// The exact trailing-slash path (no id segment) is also a real, directly
	// reachable creation route — adminUserAction's own create branch, not
	// just adminUsers' internal delegation to it. Covered by
	// admin_user_roles_test.go's TestCreateUserRoleGate, which posts here
	// directly.
	register("POST", "/api/admin/users/", "user_admin", userAdm(h.adminUserAction))
	register("PATCH", "/api/admin/users/{id}", "user_admin", userAdm(h.adminUserAction))
	register("DELETE", "/api/admin/users/{id}", "user_admin", userAdm(h.adminUserAction))
	// An account whose home is another tenant, or none, is removed from the
	// caller's tenant rather than deleted (account_boundaries.go).
	register("DELETE", "/api/admin/users/{id}/tenant-access", "user_admin", userAdm(h.adminUserAction))
	// Invitations expire, and mail gets lost. Without a resend, the only way
	// back is to delete the user and re-create them, which discards their
	// roles and access grants.
	register("POST", "/api/admin/users/{id}/invite", "user_admin", userAdm(h.adminUserAction))
	register("POST", "/api/admin/users/{id}/temporary-password", "user_admin", userAdm(h.adminUserAction))
	register("GET", "/api/admin/users/{id}/api-tokens", "user_admin", userAdm(h.adminUserAction))
	register("DELETE", "/api/admin/users/{id}/api-tokens/{token}", "user_admin", userAdm(h.adminUserAction))
	register("POST", "/api/admin/users/{id}/disable", "user_admin", userAdm(h.adminUserAction))
	register("DELETE", "/api/admin/users/{id}/two-step", "user_admin", userAdm(h.adminUserAction))
	register("POST", "/api/admin/users/{id}/enable", "user_admin", userAdm(h.adminUserAction))
	register("POST", "/api/admin/users/{id}/roles", "user_admin", userAdm(h.adminUserAction))
	register("DELETE", "/api/admin/users/{id}/roles/{role}", "user_admin", userAdm(h.adminUserAction))
	register("POST", "/api/admin/users/{id}/access/apps/{appId}", "user_admin", userAdm(h.adminUserAction))
	register("DELETE", "/api/admin/users/{id}/access/apps/{appId}", "user_admin", userAdm(h.adminUserAction))
	register("POST", "/api/admin/users/{id}/access/models/{modelId}", "user_admin", userAdm(h.adminUserAction))
	register("DELETE", "/api/admin/users/{id}/access/models/{modelId}", "user_admin", userAdm(h.adminUserAction))
	register("GET", "/api/admin/workspaces", "user_admin", userAdm(h.adminWorkspaces))
	register("GET", "/api/admin/audit", "admin", adm(h.adminAudit))
	// Enterprise: export, collector pull and retention (ee/auditexport).
	auditGate := func(fn http.HandlerFunc) http.HandlerFunc {
		return adm(h.requireFeature(license.FeatureAuditExport, fn))
	}
	register("GET", "/api/admin/usage", "admin", adm(h.requireFeature(license.FeatureUsageAnalytics, h.adminUsage)))
	// White-labelling: the console reads /api/branding before sign-in (by
	// host) and after (by tenant); the tenant admin edits it (ee/branding).
	register("GET", "/api/branding", "public", cors(h.publicBranding))
	brandGate := func(fn http.HandlerFunc) http.HandlerFunc {
		return adm(h.requireFeature(license.FeatureWhiteLabel, fn))
	}
	register("GET", "/api/admin/branding", "admin", brandGate(h.adminBranding))
	register("PUT", "/api/admin/branding", "admin", brandGate(h.adminBranding))
	register("DELETE", "/api/admin/branding", "admin", brandGate(h.adminBranding))
	register("GET", "/api/admin/audit/export", "admin", auditGate(h.auditExport))
	register("GET", "/api/admin/audit/settings", "admin", auditGate(h.auditSettings))
	register("PUT", "/api/admin/audit/settings", "admin", auditGate(h.auditSettings))
	register("DELETE", "/api/admin/audit/settings", "admin", auditGate(h.auditSettings))

	// Business-admin-only endpoints
	register("GET", "/api/business-admin/roles", "developer_or_business_admin", baOrDev(h.baRoles))
	register("POST", "/api/business-admin/roles", "developer_or_business_admin", baOrDev(h.baRoles))
	register("PATCH", "/api/business-admin/roles/{id}", "developer_or_business_admin", baOrDev(h.baRoleAction))
	register("DELETE", "/api/business-admin/roles/{id}", "developer_or_business_admin", baOrDev(h.baRoleAction))
	register("GET", "/api/business-admin/roles/{id}/dashboards", "developer_or_business_admin", baOrDev(h.baRoleAction))
	register("PUT", "/api/business-admin/roles/{id}/dashboards", "developer_or_business_admin", baOrDev(h.baRoleAction))
	register("GET", "/api/business-admin/roles/{id}/members", "developer_or_business_admin", baOrDev(h.baRoleAction))
	register("POST", "/api/business-admin/roles/{id}/members", "developer_or_business_admin", baOrDev(h.baRoleAction))
	register("DELETE", "/api/business-admin/roles/{id}/members/{userId}", "developer_or_business_admin", baOrDev(h.baRoleAction))
	register("GET", "/api/business-admin/users", "business_admin", ba(h.baUsers))
	register("GET", "/api/business-admin/users/{id}/access-rules", "business_admin", ba(h.baUserAction))
	register("PUT", "/api/business-admin/users/{id}/access-rules", "business_admin", ba(h.baUserAction))
	register("GET", "/api/business-admin/users/{id}/role-access-rules", "business_admin", ba(h.baUserRoleRules))
	register("GET", "/api/business-admin/roles/{id}/access-rules", "business_admin", ba(h.baRoleAccessRules))
	// Business context (stage 6, D27): role and model descriptions (ROL-01,
	// G6, G10) and internal documents (CTX-02).
	register("GET", "/api/business-admin/roles/{id}/description", "developer_or_business_admin", baOrDev(h.roleDescription))
	register("PUT", "/api/business-admin/roles/{id}/description", "developer_or_business_admin", baOrDev(h.roleDescription))
	register("GET", "/api/business-admin/models/{id}/description", "developer_or_business_admin", baOrDev(h.modelDescription))
	register("PUT", "/api/business-admin/models/{id}/description", "developer_or_business_admin", baOrDev(h.modelDescription))
	register("POST", "/api/business-admin/models/{id}/description/suggest", "developer_or_business_admin", baOrDev(h.modelDescriptionSuggest))
	register("GET", "/api/business-admin/models/{id}/description/suggest/{job}", "developer_or_business_admin", baOrDev(h.modelDescriptionSuggest))
	// Internal documents for the Advisor (CTX-02, D26).
	register("GET", "/api/business-admin/documents", "developer_or_business_admin", baOrDev(h.advisorDocuments))
	register("POST", "/api/business-admin/documents", "business_admin", ba(h.advisorDocuments))
	register("PATCH", "/api/business-admin/documents/{id}", "business_admin", ba(h.advisorDocument))
	register("DELETE", "/api/business-admin/documents/{id}", "business_admin", ba(h.advisorDocument))
	register("POST", "/api/business-admin/documents/{id}/versions", "business_admin", ba(h.advisorDocument))
	register("GET", "/api/business-admin/documents/{id}/versions/{version}/file", "developer_or_business_admin", baOrDev(h.advisorDocument))
	register("PUT", "/api/business-admin/roles/{id}/access-rules", "business_admin", ba(h.baRoleAccessRules))
	register("GET", "/api/business-admin/available", "business_admin", ba(h.baAvailable))
	register("POST", "/api/business-admin/copy-values", "business_admin", ba(h.baCopyValues))
	register("POST", "/api/business-admin/freeze-values", "developer_or_business_admin", baOrDev(h.baFreezeValues))

	// Workflow / notifications (any authenticated user)
	register("POST", "/api/workflow/submit", "any", cors(h.workflowSubmit))
	register("GET", "/api/workflow/history", "business_admin", ba(h.workflowHistory))
	register("GET", "/api/workflow/my-history", "any", cors(h.workflowMyHistory))
	register("GET", "/api/workflow/definitions", "any", cors(h.workflowDefinitions))
	register("GET", "/api/workflow/definitions/{id}", "any", cors(h.workflowDefinition))
	register("GET", "/api/workflow/definitions/{id}/start-defaults", "any", cors(h.workflowStartDefaults))
	register("GET", "/api/workflow/status", "any", cors(h.workflowStatus))
	register("GET", "/api/workflow/approval-changes", "any", cors(h.approvalChanges))
	register("POST", "/api/workflow/instances", "any", cors(h.workflowStartInstance))
	register("GET", "/api/workflow/instances/{id}", "any", cors(h.workflowInstanceGet))
	register("PATCH", "/api/workflow/instances/{id}", "business_admin", ba(h.workflowInstanceAction))
	register("POST", "/api/workflow/instances/{id}/cancel", "developer_or_business_admin", baOrDev(h.workflowInstanceCancel))
	// Open to anyone signed in: the handler decides — a role the definition
	// names in reopen_roles (a CFO who released a close), else the people who
	// may cancel a run (workflowInstanceReopenable).
	register("POST", "/api/workflow/instances/{id}/reopen", "any", cors(h.workflowInstanceReopen))
	register("GET", "/api/notifications", "any", cors(h.notifications))
	register("POST", "/api/notifications/mark-read", "any", cors(h.markNotifRead))
	register("DELETE", "/api/notifications", "any", cors(h.deleteNotifications))
	register("DELETE", "/api/notifications/{id}", "any", cors(h.deleteNotifications))
	// Whether a tenant's people may change grid data from a chat connection.
	register("GET", "/api/admin/connector-settings", "admin", adm(h.connectorSettings))
	register("PUT", "/api/admin/connector-settings", "admin", adm(h.connectorSettings))
	register("GET", "/api/admin/service-limits", "admin", adm(h.serviceLimits))
	// The AI Advisor's key and call limits (stage 6, D2): the tenant's, by its
	// tenant admin; an application's, by its developer; every edition.
	register("GET", "/api/admin/advisor-key", "admin", adm(h.tenantAdvisorKey))
	register("PUT", "/api/admin/advisor-key", "admin", adm(h.tenantAdvisorKey))
	register("DELETE", "/api/admin/advisor-key", "admin", adm(h.tenantAdvisorKey))
	register("GET", "/api/developer/advisor-key", "developer", dev(h.developerAdvisorKey))
	register("PUT", "/api/developer/advisor-key", "developer", dev(h.developerAdvisorKey))
	register("DELETE", "/api/developer/advisor-key", "developer", dev(h.developerAdvisorKey))
	register("GET", "/api/developer/advisor-settings", "developer", dev(h.developerAdvisorSettings))
	register("PUT", "/api/developer/advisor-settings", "developer", dev(h.developerAdvisorSettings))
	register("GET", "/api/developer/action-policy", "developer", dev(h.developerActionPolicy))
	register("PUT", "/api/developer/action-policy", "developer", dev(h.developerActionPolicy))
	register("PUT", "/api/admin/service-limits", "admin", adm(h.serviceLimits))
	// The Security check page (docs/SECURITY_CHECK.md): a tenant's checks for
	// its administrators, the installation's for platform administrators.
	register("GET", "/api/admin/security-check", "admin", adm(h.securityCheck))
	register("POST", "/api/admin/security-check/{key}/confirm", "admin", adm(h.confirmSecurityCheck))
	register("GET", "/api/admin/security-check/report", "admin", adm(h.requireFeature(license.FeatureSecurityReport, h.securityReportFile)))
	// Sign-in records: a tenant's people's for its administrators, every
	// account's for a platform administrator (sign_ins.go).
	register("GET", "/api/admin/sign-ins", "admin", adm(h.signIns))
	// Two-step sign-in required of a tenant's people, or of everyone (two_step.go).
	register("GET", "/api/admin/sign-in-policy", "admin", adm(h.signInPolicyHandler))
	register("PUT", "/api/admin/sign-in-policy", "admin", adm(h.signInPolicyHandler))
	register("GET", "/api/admin/security-alerts", "admin", adm(h.securityAlertsHandler))
	register("PUT", "/api/admin/security-alerts", "admin", adm(h.securityAlertsHandler))

	register("GET", "/api/notifications/settings", "admin", adm(h.notificationSettings))
	register("PUT", "/api/notifications/settings", "admin", adm(h.notificationSettings))
	register("DELETE", "/api/notifications/settings", "admin", adm(h.notificationSettings))
	register("POST", "/api/notifications/settings/test", "admin", adm(h.notificationTestSend))

	// Tenant-level AI provider key (enterprise). Community and commercial
	// deployments answer 403 here and keep per-user keys; see ee/aikeys.
	tenantAI := func(fn http.HandlerFunc) http.HandlerFunc {
		return adm(h.requireFeature(license.FeatureTenantAIKeys, fn))
	}
	// Enterprise identity: single sign-on and SCIM provisioning (ee/sso,
	// ee/scim). Discovery is public by nature — nobody is signed in yet.
	register("GET", "/api/sso/discover", "public", cors(h.ssoDiscover))
	ssoGate := func(fn http.HandlerFunc) http.HandlerFunc { return adm(h.requireFeature(license.FeatureSSO, fn)) }
	register("GET", "/api/admin/sso", "admin", ssoGate(h.ssoSettings))
	register("PUT", "/api/admin/sso", "admin", ssoGate(h.ssoSettings))
	register("DELETE", "/api/admin/sso", "admin", ssoGate(h.ssoSettings))
	register("POST", "/api/admin/sso/test", "admin", ssoGate(h.ssoTest))
	scimGate := func(fn http.HandlerFunc) http.HandlerFunc { return adm(h.requireFeature(license.FeatureSCIM, fn)) }
	register("GET", "/api/admin/scim/tokens", "admin", scimGate(h.scimTokens))
	register("POST", "/api/admin/scim/tokens", "admin", scimGate(h.scimTokens))
	register("DELETE", "/api/admin/scim/tokens/{id}", "admin", scimGate(h.scimTokenRevoke))
	for _, p := range []string{"/api/scim/v2/ServiceProviderConfig", "/api/scim/v2/ResourceTypes", "/api/scim/v2/Schemas"} {
		register("GET", p, "scim", h.scimEndpoint)
	}
	for _, res := range []string{"Users", "Groups"} {
		register("GET", "/api/scim/v2/"+res, "scim", h.scimEndpoint)
		register("POST", "/api/scim/v2/"+res, "scim", h.scimEndpoint)
		for _, m := range []string{"GET", "PUT", "PATCH", "DELETE"} {
			register(m, "/api/scim/v2/"+res+"/{id}", "scim", h.scimEndpoint)
		}
	}

	register("GET", "/api/admin/ai-policy", "admin", adm(h.aiPolicy))
	register("PUT", "/api/admin/ai-policy", "admin", adm(h.aiPolicy))
	register("GET", "/api/admin/ai-settings", "admin", tenantAI(h.tenantAISettings))
	register("PUT", "/api/admin/ai-settings", "admin", tenantAI(h.tenantAISettings))
	register("POST", "/api/admin/ai-settings/test", "admin", tenantAI(h.tenantAITestSettings))
	register("DELETE", "/api/admin/ai-settings/key", "admin", tenantAI(h.tenantAIKeyClear))
	// A tenant's own credentials for external systems (tenant_connections.go).
	register("GET", "/api/developer/integrations/google-service-account", "developer", devOrAdm(h.googleConnection))
	register("PUT", "/api/developer/integrations/google-service-account", "developer", devOrAdm(h.googleConnection))
	register("DELETE", "/api/developer/integrations/google-service-account", "developer", devOrAdm(h.googleConnection))
	register("POST", "/api/developer/integrations/google-service-account/test", "developer", devOrAdm(h.googleConnectionTest))

	// CRUD forms + automation (authenticated users)
	register("GET", "/api/dimensions", "any", cors(h.publicDimensions))
	// A business-maintained dimension's members, kept by users
	// (business_members.go). Narrow: these three routes only.
	bizMembers := func(fn http.HandlerFunc) http.HandlerFunc {
		return cors(h.guard(fn, "business_user", "business_admin"))
	}
	register("POST", "/api/dimensions/{dimId}/members", "business_user_or_admin", bizMembers(h.businessMemberAction))
	register("PATCH", "/api/dimensions/{dimId}/members/{memberId}", "business_user_or_admin", bizMembers(h.businessMemberAction))
	register("DELETE", "/api/dimensions/{dimId}/members/{memberId}", "business_user_or_admin", bizMembers(h.businessMemberAction))
	// Form *schema* CRUD (create/edit/delete the form definition itself) is
	// developer-only, matching the Business Console's own empty-state text
	// ("Ask a Developer to create a form"). Record-level endpoints below
	// (records, export/import/sync) stay "any" — that's the user
	// facing surface, already writeguard-gated on the write path.
	register("GET", "/api/forms", "any", cors(h.forms))
	register("POST", "/api/forms", "developer", dev(h.forms))
	register("GET", "/api/forms/{id}/export", "any", cors(h.formsRouter))
	register("POST", "/api/forms/{id}/import", "any", cors(h.formsRouter))
	register("POST", "/api/forms/{id}/sync", "any", cors(h.formsRouter))
	register("POST", "/api/forms/{id}/records/copy", "any", cors(h.formsRouter))
	register("GET", "/api/forms/{id}/records", "any", cors(h.formsRouter))
	register("POST", "/api/forms/{id}/records", "any", cors(h.formsRouter))
	register("POST", "/api/forms/{id}/records/query", "any", cors(h.formsRouter))
	register("PATCH", "/api/forms/{id}", "developer", dev(h.formsRouter))
	register("DELETE", "/api/forms/{id}", "developer", dev(h.formsRouter))
	// Every signed-in user reaches these routes; recordAction decides, per
	// record, who reaches it and who may change it (form_record_access.go).
	register("GET", "/api/records/{id}", "any", cors(h.recordAction))
	register("PUT", "/api/records/{id}", "any", cors(h.recordAction))
	register("DELETE", "/api/records/{id}", "any", cors(h.recordAction))
	register("POST", "/api/records/delete", "any", cors(h.recordsBulkDelete))
	register("GET", "/api/records/{id}/related", "any", cors(h.recordRelated))
	register("GET", "/api/records/{id}/delete-plan", "any", cors(h.recordDeletePlan))
	register("GET", "/api/records/{id}/history", "any", cors(h.recordHistory))
	register("GET", "/api/forms/{id}/board-columns", "any", cors(h.recordBoardColumns))
	register("GET", "/api/forms/{id}/choices", "any", cors(h.recordChoices))
	// Rule *management* is developer-only, matching the Developer
	// Console's own AutomationTab.tsx (never referenced from any business
	// console) and the CategoryModelChange audit category these events
	// already use, same as dimension/metric changes. Triggering an
	// EXISTING rule stays "any": AutomationButtonWidget places a real
	// user-facing "run this automation" button on dashboards —
	// automationTrigger enforces ownership internally instead (see its
	// own comment) rather than a role gate.
	register("GET", "/api/automation/rules", "any", cors(h.automationRules))
	register("POST", "/api/automation/rules", "developer", dev(h.automationRules))
	register("PATCH", "/api/automation/rules/{id}", "developer", dev(h.automationRuleAction))
	register("DELETE", "/api/automation/rules/{id}", "developer", dev(h.automationRuleAction))
	register("POST", "/api/automation/trigger/{id}", "any", cors(h.automationTrigger))
	register("GET", "/api/automation/executions", "any", cors(h.automationExecutions))

	// User dashboard rendering
	register("GET", "/api/dashboards", "any", cors(h.businessDashboards))
	register("GET", "/api/dashboards/{id}", "any", cors(h.businessDashboardDetail))

	// Chart-data endpoint (any authenticated user)
	register("POST", "/api/dashboard-widgets/{id}/chart-data", "any", cors(h.dashboardWidgetAction))
	// The Forecast widget: the forecasting routes a business user reaches
	// (D10), each for a widget on a dashboard they may open.
	// The AI Advisor's chat (stage 7): the caller's own conversations, the
	// evidence of their answers, and what the Advisor keeps about them.
	register("GET", "/api/advisor", "any", cors(h.advisorChat))
	register("POST", "/api/advisor/conversations", "any", cors(h.advisorConversations))
	register("GET", "/api/advisor/conversations/{id}", "any", cors(h.advisorConversation))
	register("PATCH", "/api/advisor/conversations/{id}", "any", cors(h.advisorConversation))
	register("DELETE", "/api/advisor/conversations/{id}", "any", cors(h.advisorConversation))
	register("POST", "/api/advisor/conversations/{id}/messages", "any", cors(h.advisorPost))
	register("GET", "/api/advisor/messages/{id}/evidence", "any", cors(h.advisorEvidence))
	register("GET", "/api/advisor/proposals", "any", cors(h.advisorProposals))
	register("POST", "/api/advisor/proposals/{id}/{act}", "any", cors(h.advisorProposalAct))
	register("GET", "/api/advisor/proposals/{id}/cells", "any", cors(h.advisorProposalCells))
	register("GET", "/api/advisor/insights", "any", cors(h.advisorInsights))
	register("POST", "/api/advisor/insights/{id}/{act}", "any", cors(h.advisorInsightAct))
	register("GET", "/api/advisor/insights/{id}/link", "any", cors(h.advisorInsightLink))
	register("POST", "/api/advisor/insights/{id}/mapping", "any", cors(h.advisorInsightMapping))
	register("DELETE", "/api/advisor/names/{id}", "any", cors(h.advisorNameDelete))
	register("GET", "/api/developer/advisor-searches", "developer", dev(h.developerAdvisorSearches))
	register("GET", "/api/developer/advisor-insights", "developer", dev(h.developerAdvisorInsights))
	register("POST", "/api/developer/advisor-insights", "developer", dev(h.developerAdvisorInsights))
	register("PATCH", "/api/developer/advisor-insights/{id}", "developer", dev(h.developerAdvisorInsightCorrect))
	register("POST", "/api/developer/advisor-insights/{id}/{act}", "developer", dev(h.developerAdvisorInsightAct))
	register("GET", "/api/advisor/notify-pref", "any", cors(h.advisorNotifyPrefRoute))
	register("PUT", "/api/advisor/notify-pref", "any", cors(h.advisorNotifyPrefRoute))
	register("GET", "/api/advisor/memory", "any", cors(h.advisorMemory))
	register("POST", "/api/advisor/feedback", "any", cors(h.advisorFeedbackRoute))
	register("DELETE", "/api/advisor/feedback/{id}", "any", cors(h.advisorFeedbackDelete))
	register("POST", "/api/advisor/memory", "any", cors(h.advisorMemory))
	register("PATCH", "/api/advisor/memory/{id}", "any", cors(h.advisorMemoryItemRoute))
	register("DELETE", "/api/advisor/memory/{id}", "any", cors(h.advisorMemoryItemRoute))
	register("POST", "/api/dashboard-widgets/{id}/insights/research", "any", cors(h.insightsWidgetResearch))
	register("GET", "/api/dashboard-widgets/{id}/insights/research", "any", cors(h.insightsWidgetResearch))
	register("GET", "/api/dashboard-widgets/{id}/forecast", "any", cors(h.forecastWidgetSetup))
	register("GET", "/api/dashboard-widgets/{id}/forecast/runs", "any", cors(h.forecastWidgetRuns))
	register("POST", "/api/dashboard-widgets/{id}/forecast/runs", "any", cors(h.forecastWidgetRuns))
	register("GET", "/api/dashboard-widgets/{id}/forecast/runs/{jobId}", "any", cors(h.forecastWidgetRun))
	register("POST", "/api/dashboard-widgets/{id}/forecast/runs/{jobId}/cancel", "any", cors(h.forecastWidgetRunCancel))
	register("POST", "/api/dashboard-widgets/{id}/forecast/runs/{jobId}/preview", "any", cors(h.forecastWidgetPreview))
	register("POST", "/api/dashboard-widgets/{id}/forecast/runs/{jobId}/save", "any", cors(h.forecastWidgetSave))
	register("GET", "/api/dashboard-widgets/{id}/forecast/runs/{jobId}/plan", "any", cors(h.forecastWidgetPlan))
	register("GET", "/api/dashboard-widgets/{id}/forecast/presets", "any", cors(h.forecastWidgetPresets))
	register("POST", "/api/dashboard-widgets/{id}/forecast/presets", "any", cors(h.forecastWidgetPresets))
	register("DELETE", "/api/dashboard-widgets/{id}/forecast/presets/{presetId}", "any", cors(h.forecastWidgetPresetDelete))
	// Optimisation widgets (D23): set up by the developer in the widget, run
	// by whoever may open its dashboard, as themselves.
	register("GET", "/api/dashboard-widgets/{id}/optimisation", "any", cors(h.optimisationWidgetSetup))
	register("GET", "/api/dashboard-widgets/{id}/optimisation/runs", "any", cors(h.optimisationWidgetRuns))
	register("POST", "/api/dashboard-widgets/{id}/optimisation/runs", "any", cors(h.optimisationWidgetRuns))
	register("GET", "/api/dashboard-widgets/{id}/optimisation/runs/{jobId}", "any", cors(h.optimisationWidgetRun))
	register("POST", "/api/dashboard-widgets/{id}/optimisation/runs/{jobId}/cancel", "any", cors(h.optimisationWidgetRunCancel))
	register("POST", "/api/dashboard-widgets/{id}/optimisation/runs/{jobId}/preview", "any", cors(h.optimisationWidgetSave))
	register("POST", "/api/dashboard-widgets/{id}/optimisation/runs/{jobId}/save", "any", cors(h.optimisationWidgetSave))
	register("GET", "/api/dashboard-widgets/{id}/optimisation/runs/{jobId}/plan", "any", cors(h.optimisationWidgetPlan))
}

// ── middleware ─────────────────────────────────────────────────────────────────

type ctxKey int

const appIDCtxKey ctxKey = iota

// appIDMiddleware reads the X-App-Id header and injects the value into the
// request context so all downstream handlers can scope to the selected app.
func appIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get("X-App-Id"); id != "" {
			r = r.WithContext(context.WithValue(r.Context(), appIDCtxKey, id))
		}
		next.ServeHTTP(w, r)
	})
}

func cors(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Dev-User, Authorization, X-HTTP-Method-Override, X-App-Id")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

// ── actor resolution ──────────────────────────────────────────────────────────

type actor struct {
	UserID string   `json:"user_id"`
	Email  string   `json:"email"`
	Name   string   `json:"display_name"`
	Roles  []string `json:"roles"`
	// CustomerID is the tenant the account belongs to, when it has one of
	// its own (self-service and admin-created tenant users); empty for
	// platform-level accounts.
	CustomerID string `json:"customer_id,omitempty"`
	// onControl: resolved from the control plane while the request runs in
	// a tenant's database (platformActorOnControl), which holds only the
	// actor's stand-in: nothing about the actor may be read from it.
	// platformWide is then the control plane's isGlobalBuilder.
	onControl, platformWide bool
}

var errAccessDenied = errors.New("access denied")

// errModelNotOpen refuses an X-Model-Id the caller may not open in the
// request's application (another application's, deleted, or one its
// user_model_access leaves out). It used to fall back silently to the
// application's default model, so a client labelling results by the model
// it asked for labelled them wrongly. The console drops the stale choice
// and retries (apiFetch).
var errModelNotOpen = errors.New("the selected model is not one you can open in this application")

// errNotSignedIn marks a request whose caller could not be resolved (no
// token, an invalid one, an account the platform does not know) on its way
// through a resolver that picks the request's application or model:
// jsonAccessErr answers it 401, as a handler calling resolveActor itself
// does. It answered 500 "resolve model: missing Bearer token" on the routes
// open to any role (2026-10-23).
var errNotSignedIn = errors.New("unauthorized")

func (a *actor) hasRole(role string) bool {
	if a == nil {
		return false
	}
	for _, have := range a.Roles {
		if have == role {
			return true
		}
	}
	return false
}

func (h *handler) resolveActor(ctx context.Context, r *http.Request) (*actor, error) {
	// The plan guard resolved the actor of a mutating request already.
	if cached, ok := ctx.Value(actorCtxKey).(*actor); ok && cached != nil {
		return cached, nil
	}
	if a, handled, err := h.platformActorOnControl(ctx, r); handled {
		return a, err
	}
	var a *actor
	var err error
	if t, ok := apiTokenOf(ctx); ok {
		// A personal API token (api_tokens.go): the person it acts as,
		// resolved like any account — never provisioned, never followed —
		// so a disabled or removed account's tokens open nothing.
		a, err = h.actorByKeycloakSub(ctx, t.Subject)
	} else if sub, ok := delegatedSubject(ctx); ok {
		// A connector's read (mcp.go): the subject of a token verified for
		// /mcp, resolved like any account — never provisioned, never
		// followed — so a disabled or removed account reads nothing.
		a, err = h.actorByKeycloakSub(ctx, sub)
	} else if h.devMode {
		a, err = h.resolveDevActor(ctx, r)
	} else if h.jwks == nil {
		return nil, fmt.Errorf("authentication not configured")
	} else {
		a, err = h.resolveJWTActor(ctx, r)
	}
	if err == nil {
		h.touchLastSeen(ctx, a.UserID)
	}
	return a, err
}

// lastSeenInterval is how often an account's last_seen_at is refreshed:
// a busy session costs one write per interval, not one per request.
const lastSeenInterval = 5 * time.Minute

// touchLastSeen records that an account was here, for the usage
// analytics' "active users". Throttled per account in memory; a restart
// costs at most one extra write per account.
func (h *handler) touchLastSeen(ctx context.Context, userID string) {
	if userID == "" {
		return
	}
	now := time.Now()
	h.lastSeenMu.Lock()
	if h.lastSeen == nil {
		h.lastSeen = map[string]time.Time{}
	}
	if last, ok := h.lastSeen[userID]; ok && now.Sub(last) < lastSeenInterval {
		h.lastSeenMu.Unlock()
		return
	}
	h.lastSeen[userID] = now
	if len(h.lastSeen) > 50000 {
		h.lastSeen = map[string]time.Time{userID: now}
	}
	h.lastSeenMu.Unlock()
	if _, err := h.db.Exec(ctx, `UPDATE identity.user SET last_seen_at = now() WHERE id = $1::uuid`, userID); err != nil {
		h.log.Debug().Err(err).Str("user_id", userID).Msg("last_seen_at not updated")
	}
}

func (h *handler) resolveDevActor(ctx context.Context, r *http.Request) (*actor, error) {
	persona := r.Header.Get("X-Dev-User")
	if persona == "" {
		persona = "dept_head"
	}
	sub, ok := devPersonas[persona]
	if !ok {
		// Not a predefined persona key: treat the header value as a
		// keycloak_sub directly, so users created through the admin console
		// (sub "admin-created-<email>") are switchable in dev mode.
		if a, err := h.actorByKeycloakSub(ctx, persona); err == nil {
			return a, nil
		}
		sub = "demo-dept-head-001"
	}
	a, err := h.actorByKeycloakSub(ctx, sub)
	if err != nil && sub != devPersonas[persona] {
		// The person asked for, not the fallback, is who could not be found.
		return nil, fmt.Errorf("persona %q not found in this request's database: %w", persona, err)
	}
	return a, err
}

// devPersonaList serves GET /api/dev/personas — every user in the database
// as a switchable dev persona. Predefined personas keep their legacy short
// key; everyone else is addressed by keycloak_sub (resolveDevActor accepts
// both). Dev mode only: 404s in production so it leaks nothing.
//
// With dedicated tenant databases a tenant's people live in its own
// database, so the control database alone listed only the platform
// administrators: every tenant database is read too, its people labelled
// with their tenant.
func (h *handler) devPersonaList(w http.ResponseWriter, r *http.Request) {
	if !h.devMode {
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()

	subToKey := make(map[string]string, len(devPersonas))
	for key, sub := range devPersonas {
		subToKey[sub] = key
	}
	list := []devPersona{}
	seen := map[string]bool{}
	add := func(db devPersonaQuerier, tenantName string) error {
		people, err := listDevPersonas(ctx, db, subToKey, tenantName)
		if err != nil {
			return err
		}
		for _, p := range people {
			if !seen[p.Key] {
				seen[p.Key] = true
				list = append(list, p)
			}
		}
		return nil
	}
	if err := add(h.db.Control(), ""); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if router := h.db.Router(); router != nil {
		if err := router.Each(ctx, func(t tenantdb.Tenant, pool *pgxpool.Pool) error {
			return add(pool, t.Name)
		}); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	jsonOK(w, list)
}

// devPersona is one switchable identity of GET /api/dev/personas.
type devPersona struct {
	Key    string   `json:"key"` // value to send as X-Dev-User
	Label  string   `json:"label"`
	Email  string   `json:"email"`
	Roles  []string `json:"roles"`
	Tenant string   `json:"tenant"`
}

type devPersonaQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// listDevPersonas lists one database's people; tenantName labels those the
// database does not name a tenant for (a dedicated tenant database's own).
func listDevPersonas(ctx context.Context, db devPersonaQuerier, subToKey map[string]string, tenantName string) ([]devPersona, error) {
	rows, err := db.Query(ctx, `
		SELECT COALESCE(u.keycloak_sub,''), u.display_name, u.email,
		       COALESCE(string_agg(DISTINCT ra.role::text, ','), ''),
		       COALESCE(c.name, (
		           -- admin-created users have no customer_id; derive the
		           -- tenant from their workspace role assignments instead
		           SELECT c2.name
		           FROM identity.role_assignment ra2
		           JOIN core.workspace w2 ON w2.id = ra2.workspace_id
		           JOIN core.customer c2 ON c2.id = w2.customer_id
		           WHERE ra2.user_id = u.id
		           ORDER BY ra2.id LIMIT 1
		       ), (
		           -- …or from explicit app-access grants (same membership
		           -- definition as everywhere else)
		           SELECT c3.name
		           FROM identity.user_app_access ua3
		           JOIN core.application app3 ON app3.id = ua3.application_id
		           JOIN core.customer c3 ON c3.id = app3.customer_id
		           WHERE ua3.user_id = u.id
		           ORDER BY c3.name LIMIT 1
		       ), '')
		FROM identity.user u
		LEFT JOIN identity.role_assignment ra ON ra.user_id = u.id
		LEFT JOIN core.customer c ON c.id = u.customer_id
		WHERE NOT u.stand_in
		GROUP BY u.id, u.keycloak_sub, u.display_name, u.email, c.name
		ORDER BY min(u.created_at)
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []devPersona
	for rows.Next() {
		var sub, name, email, rolesCSV, tenant string
		if err := rows.Scan(&sub, &name, &email, &rolesCSV, &tenant); err != nil {
			return nil, err
		}
		if sub == "" {
			continue // no sub → not addressable via X-Dev-User
		}
		if tenant == "" {
			tenant = tenantName
		}
		p := devPersona{Key: sub, Label: name, Email: email, Roles: []string{}, Tenant: tenant}
		if key, ok := subToKey[sub]; ok {
			p.Key = key
		}
		if rolesCSV != "" {
			p.Roles = strings.Split(rolesCSV, ",")
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

func (h *handler) resolveJWTActor(ctx context.Context, r *http.Request) (*actor, error) {
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return nil, fmt.Errorf("missing Bearer token")
	}
	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")

	if h.jwks == nil {
		return nil, fmt.Errorf("JWKS validator not configured")
	}
	claims, err := h.restClaims(tokenStr)
	if err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	a, err := h.actorByKeycloakSub(ctx, claims.Subject)
	if err != nil {
		// A valid token for a subject the platform has never seen: a first
		// login through a tenant's own identity provider, if the tenant
		// allows accounts to be created that way (ee/sso).
		if jit, jitErr := h.jitProvision(ctx, claims); jitErr == nil {
			// The account is made in its provider's tenant; it is never
			// served in another tenant's database.
			if routed := tenantdb.TenantFrom(ctx); routed != "" && routed != jit.CustomerID {
				return nil, fmt.Errorf("unauthorized")
			}
			return jit, nil
		} else if np := (*errNotProvisionable)(nil); errors.As(jitErr, &np) {
			return nil, jitErr
		}
		// A first sign-in with Google: a self-service sign-up
		// (google_signin.go), made in a tenant of its own.
		if g, gErr := h.googleSignUp(ctx, r, claims); gErr == nil {
			if routed := tenantdb.TenantFrom(ctx); routed != "" && routed != g.CustomerID {
				return nil, fmt.Errorf("unauthorized")
			}
			return g, nil
		} else if np := (*errNotProvisionable)(nil); errors.As(gErr, &np) {
			return nil, gErr
		}
		return nil, err
	}
	h.followIdentity(ctx, a, claims)
	return a, nil
}

// restClaims validates a REST request's bearer token: issuer, signature and
// expiry (identity.JWKSValidator), and the client it was issued to. A token
// minted for any other client of the realm opens nothing here — above all a
// chat connector's, whose grant is a narrow one served at /mcp alone: were
// it accepted here it would carry the account's full read-write reach.
func (h *handler) restClaims(token string) (*identity.Claims, error) {
	claims, err := h.jwks.Validate(token)
	if err != nil {
		return nil, err
	}
	if !claims.IssuedTo(h.tokenClients) {
		return nil, fmt.Errorf("token issued to client %q, not to this console", claims.AuthorizedParty)
	}
	return claims, nil
}

// Read once per read (internal/readmem): a KPI read resolved its caller
// three times — routing, the handler, the model's access.
func (h *handler) actorByKeycloakSub(ctx context.Context, sub string) (*actor, error) {
	return readmem.Once(ctx, "actor\x00"+sub, func() (*actor, error) { return h.readActorByKeycloakSub(ctx, sub) }, cloneActor)
}

func cloneActor(a *actor) *actor {
	if a == nil {
		return nil
	}
	c := *a
	c.Roles = slices.Clone(a.Roles)
	return &c
}

func (h *handler) readActorByKeycloakSub(ctx context.Context, sub string) (*actor, error) {
	var a actor
	var rolesCSV string
	err := h.db.QueryRow(ctx, `
		SELECT u.id::text, u.email, u.display_name, COALESCE(u.customer_id::text, ''),
		       COALESCE(string_agg(ra.role::text, ','), '') AS roles
		FROM identity.user u
		LEFT JOIN identity.role_assignment ra ON ra.user_id = u.id
		WHERE u.keycloak_sub = $1 AND u.disabled_at IS NULL
		  AND NOT u.stand_in -- a platform admin is resolved from the control plane (platformActorOnControl)
		GROUP BY u.id, u.email, u.display_name, u.customer_id
	`, sub).Scan(&a.UserID, &a.Email, &a.Name, &a.CustomerID, &rolesCSV)
	if err != nil {
		return nil, fmt.Errorf("resolve actor %q: %w", sub, err)
	}
	if rolesCSV != "" {
		a.Roles = strings.Split(rolesCSV, ",")
	} else {
		a.Roles = []string{}
	}
	// platform_admin is held only in the control plane: one found in a
	// tenant's database grants nothing (dedicatedGrantErr).
	if tenantdb.TenantFrom(ctx) != "" {
		a.Roles = slices.DeleteFunc(a.Roles, func(r string) bool { return r == "platform_admin" })
	}
	return &a, nil
}

// guard wraps a handler so it is only reachable by actors holding the given role.
func (h *handler) guard(fn http.HandlerFunc, roles ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := h.requireRole(w, r, roles...); !ok {
			return
		}
		fn(w, r)
	}
}

// requireRole resolves the actor and verifies they hold at least one of the
// required roles. Returns (actor, true) on success; writes 401/403 and returns
// (nil, false) on failure. Callers must return immediately when false.
func (h *handler) requireRole(w http.ResponseWriter, r *http.Request, roles ...string) (*actor, bool) {
	act, err := h.resolveActor(r.Context(), r)
	if err != nil {
		// A refused first login carries a reason the person can act on.
		if np := (*errNotProvisionable)(nil); errors.As(err, &np) {
			jsonErr(w, err, http.StatusForbidden)
			return nil, false
		}
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return nil, false
	}
	for _, need := range roles {
		for _, have := range act.Roles {
			if have == need {
				return act, true
			}
		}
	}
	jsonErr(w, fmt.Errorf("forbidden: requires one of %v", roles), http.StatusForbidden)
	return nil, false
}

// jsonAccessErr answers the error of a resolver that picks the request's
// model or application: 404 MODEL_NOT_OPEN for a model the caller may not
// open, 403 for an application it may not reach, 401 for a caller not
// signed in, and 500 for anything else.
func jsonAccessErr(w http.ResponseWriter, err error, label string) {
	if errors.Is(err, errModelNotOpen) {
		jsonCodeErr(w, http.StatusNotFound, "MODEL_NOT_OPEN", err.Error())
		return
	}
	if errors.Is(err, errAccessDenied) {
		jsonErr(w, fmt.Errorf("forbidden: %s", label), http.StatusForbidden)
		return
	}
	if errors.Is(err, errNotSignedIn) {
		jsonErr(w, errNotSignedIn, http.StatusUnauthorized)
		return
	}
	jsonErr(w, fmt.Errorf("%s: %w", label, err), http.StatusInternalServerError)
}

// adminScopeCustomerIDs is the tenants a administers as their tenant admin
// (adminTiers): all is set for a platform admin, and customerIDs is every
// tenant a holds tenant_admin in. Every administrator-only power reads it —
// the Applications and tenants views, audit, notification, branding, AI-key,
// single sign-on and SCIM settings, the workflow history — and a tenant
// admin's whole-tenant reach (builderAdminScope, adminCanAccessApp).
//
// It used to be every tenant a held tenant_admin OR developer in, plus the
// tenants of its application and model grants whenever it held either role
// anywhere: a developer grant in tenant C made a tenant admin of A C's
// administrator, and granting an application to another tenant's
// administrator made it an administrator of the application's tenant
// (2026-09-30). The users screen, which a developer tier also opens, reads
// the tiers themselves (loadAdminTiers).
func (h *handler) adminScopeCustomerIDs(ctx context.Context, a *actor) (all bool, customerIDs []string, err error) {
	t, err := h.loadAdminTiers(ctx, a)
	if err != nil {
		return false, nil, err
	}
	if t.platform {
		return true, nil, nil
	}
	return false, t.adminIDs(), nil
}

// userInTiers reports whether userID is a member of a tenant t holds a tier
// in (every account, when t's scope is every tenant). Tenant membership uses
// one definition everywhere (same as the users list): own customer_id, a
// workspace role in the tenant, or an explicit app/model access grant into
// it.
func (h *handler) userInTiers(ctx context.Context, t adminTiers, userID string) (bool, error) {
	if t.all {
		return true, nil
	}
	customerIDs := t.ids()
	if len(customerIDs) == 0 {
		return false, nil
	}
	var ok bool
	err := h.db.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1
		    FROM identity.user u
		    WHERE u.id=$1::uuid
		      AND (
		          u.customer_id::text = ANY($2)
		          OR EXISTS (
		              SELECT 1
		              FROM identity.role_assignment ra
		              JOIN core.workspace w ON w.id=ra.workspace_id
		              WHERE ra.user_id=u.id AND w.customer_id::text = ANY($2)
		          )
		          OR EXISTS (
		              SELECT 1 FROM identity.user_app_access ua
		              JOIN core.application app ON app.id=ua.application_id
		              WHERE ua.user_id=u.id AND app.customer_id::text = ANY($2)
		          )
		          OR EXISTS (
		              SELECT 1 FROM identity.user_model_access um
		              JOIN core.model m ON m.id=um.model_id
		              JOIN core.application app2 ON app2.id=m.application_id
		              WHERE um.user_id=u.id AND app2.customer_id::text = ANY($2)
		          )
		      )
		)
	`, userID, customerIDs).Scan(&ok)
	return ok, err
}

// adminCanAccessWorkspace reports whether a administers workspaceID's
// tenant as its tenant admin (adminScopeCustomerIDs).
func (h *handler) adminCanAccessWorkspace(ctx context.Context, a *actor, workspaceID string) (bool, error) {
	t, err := h.loadAdminTiers(ctx, a)
	if err != nil {
		return false, err
	}
	return t.tenantAdminOf(h.customerOfWorkspace(ctx, workspaceID)), nil
}

// adminCanAccessApp reports whether a opens appID on the route ctx arrived
// through as an administrator or builder: every application of a tenant it
// is tenant admin of (a platform admin every one; a platform-wide builder
// every one outside the administrator-only routes); elsewhere only what its
// roles open there (rolesReachApp) — on an administrator-only route no
// developer reach, and for an account with no tenant that holds
// tenant_admin, exactly the applications its grants name (reachSQL).
func (h *handler) adminCanAccessApp(ctx context.Context, a *actor, appID string) (bool, error) {
	t, err := h.loadAdminTiers(ctx, a)
	if err != nil {
		return false, err
	}
	if t.platform || (t.all && !onAdminRoute(ctx)) || t.tenantAdminOf(h.customerOfApplication(ctx, appID)) {
		return true, nil
	}
	return h.rolesReachApp(ctx, a, appID)
}

// adminCanAccessModel is adminCanAccessApp for a model.
func (h *handler) adminCanAccessModel(ctx context.Context, a *actor, modelID string) (bool, error) {
	t, err := h.loadAdminTiers(ctx, a)
	if err != nil {
		return false, err
	}
	if t.platform || (t.all && !onAdminRoute(ctx)) || t.tenantAdminOf(h.customerOfModel(ctx, modelID)) {
		return true, nil
	}
	return h.rolesReachModel(ctx, a, modelID)
}

// isGlobalBuilder reports whether the actor holds a developer role that is
// not scoped to any workspace — a platform-wide builder who can see and work
// on every tenant's models (the same reach platform_admin has, for building).
// Only a platform admin makes one (platformWideGrantErr); an account narrowed
// by application or model grants is not one (platformWideBuilderSQL).
func (h *handler) isGlobalBuilder(ctx context.Context, a *actor) bool {
	// A platform-level developer has no tenant of their own. An account
	// that belongs to a tenant (self-service sign-up creates its developer
	// with customer_id set and no workspace scope) is that tenant's
	// developer, never a global one: without this test such an account
	// resolved another tenant's model on its first screen (found live,
	// 2026-09-17).
	if a == nil || !a.hasRole("developer") || a.CustomerID != "" {
		return false
	}
	// Read from the control plane when the actor was: the tenant's database
	// holds only a stand-in, which holds no grant (platformActorOnControl).
	if a.onControl {
		return a.platformWide
	}
	var ok bool
	_ = h.db.QueryRow(ctx, `SELECT `+platformWideBuilderSQL("$1::uuid"), a.UserID).Scan(&ok)
	return ok
}

// platformWideBuilderSQL is isGlobalBuilder as a SQL predicate over the
// account whose id is userExpr: no tenant of its own, an unscoped developer
// grant, the platform_wide marker (migration 167: set by that grant to an
// account with no grants, cleared by any grant, so a removed grant narrows
// instead of widening), and no identity.user_app_access or user_model_access
// row. An
// account narrowed by such grants is not platform-wide: its explicit grants
// are its scope (customerlessGrantTenantSQL),
// as a platform admin who narrows a developer to some applications means.
// Without the last two conditions an account narrowed to app1 edited
// another tenant's metrics (2026-09-29).
func platformWideBuilderSQL(userExpr string) string {
	return fmt.Sprintf(`(EXISTS (
		    SELECT 1 FROM identity."user" pwb_u
		    JOIN identity.role_assignment pwb_ra ON pwb_ra.user_id = pwb_u.id
		         AND pwb_ra.role = 'developer' AND pwb_ra.workspace_id IS NULL
		    WHERE pwb_u.id = %[1]s AND pwb_u.customer_id IS NULL AND pwb_u.platform_wide
		) AND NOT EXISTS (SELECT 1 FROM identity.user_app_access pwb_ua WHERE pwb_ua.user_id = %[1]s)
		  AND NOT EXISTS (SELECT 1 FROM identity.user_model_access pwb_um WHERE pwb_um.user_id = %[1]s))`, userExpr)
}

// unnarrowedDeveloperSQL is platformWideBuilderSQL without the marker: an
// account with no tenant, an unscoped developer grant and no application or
// model grant. revokeUnnarrowed uses it to take away the developer grant of
// an account whose last grant went.
func unnarrowedDeveloperSQL(userExpr string) string {
	return fmt.Sprintf(`(EXISTS (
		    SELECT 1 FROM identity."user" und_u
		    JOIN identity.role_assignment und_ra ON und_ra.user_id = und_u.id
		         AND und_ra.role = 'developer' AND und_ra.workspace_id IS NULL
		    WHERE und_u.id = %[1]s AND und_u.customer_id IS NULL
		) AND NOT EXISTS (SELECT 1 FROM identity.user_app_access und_ua WHERE und_ua.user_id = %[1]s)
		  AND NOT EXISTS (SELECT 1 FROM identity.user_model_access und_um WHERE und_um.user_id = %[1]s))`, userExpr)
}

// customerlessGrantTenantSQL is a SQL predicate, true when the account whose
// id is userExpr has no tenant of its own, holds an unscoped developer grant
// and has an explicit application or model grant (user_app_access,
// user_model_access) into the tenant tenantExpr. That is a developer a
// platform admin created and narrowed to some applications or models
// (platformWideBuilderSQL): a builder of those tenants, where the same grants
// narrow it further to the granted applications and models, as they narrow
// every developer. An application's tenant is its own customer_id or its
// workspace's.
func customerlessGrantTenantSQL(userExpr, tenantExpr string) string {
	return fmt.Sprintf(`EXISTS (
		    SELECT 1 FROM identity."user" cgt_u
		    JOIN identity.role_assignment cgt_ra ON cgt_ra.user_id = cgt_u.id
		         AND cgt_ra.role = 'developer' AND cgt_ra.workspace_id IS NULL
		    WHERE cgt_u.id = %[1]s AND cgt_u.customer_id IS NULL
		      AND %[2]s IN (
		          SELECT COALESCE(cgt_a.customer_id, cgt_aw.customer_id)
		          FROM identity.user_app_access cgt_ua
		          JOIN core.application cgt_a ON cgt_a.id = cgt_ua.application_id
		          LEFT JOIN core.workspace cgt_aw ON cgt_aw.id = cgt_a.workspace_id
		          WHERE cgt_ua.user_id = cgt_u.id
		          UNION
		          SELECT COALESCE(cgt_ma.customer_id, cgt_mw.customer_id)
		          FROM identity.user_model_access cgt_um
		          JOIN core.model cgt_m ON cgt_m.id = cgt_um.model_id
		          JOIN core.application cgt_ma ON cgt_ma.id = cgt_m.application_id
		          LEFT JOIN core.workspace cgt_mw ON cgt_mw.id = cgt_ma.workspace_id
		          WHERE cgt_um.user_id = cgt_u.id
		      )
		)`, userExpr, tenantExpr)
}

// roleReachesAppSQL is a SQL predicate, true when the user whose id is the
// query parameter userParam holds a role that opens application app — a
// core.application alias — whose own workspace appWS is LEFT JOINed (NULL
// for a tenant-level application).
//
// Business roles (business_admin, business_user) are workspace-scoped: one
// opens the applications of the workspace it is held in, and the
// tenant-level applications (workspace_id NULL, the shape POST
// /api/admin/applications creates) of that workspace's tenant, which belong
// to every workspace of it — the boundary workflowAdminScopeSQL draws for
// workflow history. A developer is a tenant-wide builder: a developer role
// in any workspace of the tenant, or an UNSCOPED developer grant held by an
// account that belongs to the tenant (a developer tier there: adminTiers), or
// by an account with no tenant whose application or model grants are in it
// (customerlessGrantTenantSQL), opens every application of it — which the
// callers narrow by those grants. A developer role held in another tenant's
// workspace makes its holder a builder there, not in its own tenant. (Tenant
// and platform admins are decided before this predicate, by their admin
// scope.)
//
// builder narrows it to the developer arms: on a builder or administrator
// route (onBuilderRoute) a business role opens nothing, so a developer who
// is a user in another tenant's workspace does not edit that
// tenant's model through the developer routes.
//
// It used to match a role held in ANY workspace of the application's
// tenant, so a business admin of one workspace could send another
// workspace's application as X-App-Id and list and rename that workspace's
// business roles, users and access rules (baWorkspaceModel then adopted the
// application's workspace).
func roleReachesAppSQL(app, appWS, userParam string, builder bool) string {
	cond := `(reach_ws.id = %[1]s.workspace_id
		             OR (%[1]s.workspace_id IS NULL AND reach_ws.customer_id = %[1]s.customer_id)
		             OR (reach_ra.role = 'developer' AND reach_ws.customer_id = COALESCE(%[1]s.customer_id, %[2]s.customer_id)))`
	if builder {
		cond = `(reach_ra.role = 'developer' AND reach_ws.customer_id = COALESCE(%[1]s.customer_id, %[2]s.customer_id))`
	}
	return fmt.Sprintf(`(EXISTS (
		      SELECT 1 FROM identity.role_assignment reach_ra
		      JOIN core.workspace reach_ws ON reach_ws.id = reach_ra.workspace_id
		      WHERE reach_ra.user_id = %[3]s::uuid
		        AND `+cond+`
		  ) OR EXISTS (
		      SELECT 1 FROM identity."user" reach_u
		      JOIN identity.role_assignment reach_dra ON reach_dra.user_id = reach_u.id
		           AND reach_dra.role = 'developer' AND reach_dra.workspace_id IS NULL
		      WHERE reach_u.id = %[3]s::uuid AND reach_u.customer_id = COALESCE(%[1]s.customer_id, %[2]s.customer_id)
		  ) OR `, app, appWS, userParam) +
		// A developer with no tenant, narrowed by application or model
		// grants: a builder of the tenants those grants are in (every
		// caller narrows further to the granted applications and models).
		customerlessGrantTenantSQL(userParam+"::uuid", fmt.Sprintf("COALESCE(%s.customer_id, %s.customer_id)", app, appWS)) + `)`
}

// reachSQL is roleReachesAppSQL for the route a request arrived through: its
// builder arms on a builder route, and on an administrator-only route
// (adminRouteKey) none of them — a developer tier opens nothing there
// (adminTiers). Outside a developer-only route, an account with no tenant
// that holds tenant_admin also reaches the applications and models its
// grants name (customerlessAdminGrantTenantSQL; the callers narrow to them).
func reachSQL(ctx context.Context, app, appWS, userParam string) string {
	grants := customerlessAdminGrantTenantSQL(userParam+"::uuid", fmt.Sprintf("COALESCE(%s.customer_id, %s.customer_id)", app, appWS))
	switch {
	case !onBuilderRoute(ctx):
		return "(" + roleReachesAppSQL(app, appWS, userParam, false) + " OR " + grants + ")"
	case onDeveloperRoute(ctx):
		return roleReachesAppSQL(app, appWS, userParam, true)
	case onAdminRoute(ctx):
		return grants
	default:
		return "(" + roleReachesAppSQL(app, appWS, userParam, true) + " OR " + grants + ")"
	}
}

// builderRouteKey marks a request that arrived through a builder or
// administrator route — dev, adm, devOrAdm, userAdm, tenantAdm (Handler) —
// or that requireResourceAccess authorizes. There the caller acts as a
// developer or an administrator, so only those roles open an application:
// the admin scope (adminScopeCustomerIDs) and the developer arms of
// roleReachesAppSQL. A business role opens applications on the business
// routes only. Without this, a tenant admin or developer who also holds a
// business_user role in another tenant renamed that tenant's application,
// created and deleted its revisions, and edited its model: the resource
// checks behind those routes asked "does any role open this application?".
type builderRouteKey struct{}

func withBuilderRoute(ctx context.Context) context.Context {
	return context.WithValue(ctx, builderRouteKey{}, true)
}

func onBuilderRoute(ctx context.Context) bool {
	v, _ := ctx.Value(builderRouteKey{}).(bool)
	return v
}

// builderRoute marks fn's requests as arriving through a builder or
// administrator route (builderRouteKey).
func builderRoute(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fn(w, r.WithContext(withBuilderRoute(r.Context())))
	}
}

// developerRouteKey marks a request that arrived through a developer-only
// route (dev, Handler); such a request is a builder route too
// (builderRouteKey). There the caller acts as a developer and nothing else,
// so only developer reach opens an application: a developer grant in the
// application's tenant, an unscoped developer grant of an account that
// belongs to it (roleReachesAppSQL's builder arms, narrowed by the
// account's user_app_access/user_model_access grants), a global builder and
// a platform admin. A tenant_admin grant adds reach only in a tenant the
// account's developer grants reach too (builderAdminScope). Without this,
// the dev guard (which only asks whether the account holds developer in
// SOME scope) let the admin scope decide: an account that is a developer in
// tenant A and tenant_admin in tenant B built in all of B, where it holds no
// developer role. The developer-or-administrator routes (devOrAdm, userAdm)
// do not set it: there the admin scope is the point.
type developerRouteKey struct{}

func withDeveloperRoute(ctx context.Context) context.Context {
	return context.WithValue(withBuilderRoute(ctx), developerRouteKey{}, true)
}

func onDeveloperRoute(ctx context.Context) bool {
	v, _ := ctx.Value(developerRouteKey{}).(bool)
	return v
}

// developerRoute marks fn's requests as arriving through a developer-only
// route (developerRouteKey), and so a builder route.
func developerRoute(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fn(w, r.WithContext(withDeveloperRoute(r.Context())))
	}
}

// builderAdminScope is a's admin scope (adminScopeCustomerIDs: the tenants
// it is tenant admin of) as it counts on the route ctx arrived through.
// Beyond it, what a's roles open on the route decides (reachSQL): on a
// developer-or-administrator route its developer reach, on an
// administrator-only route none. A tenant admin used to open its admin scope
// and nothing else on a builder route, which then held the tenants of its
// developer grants too (adminScopeOnly, until 2026-09-30).
//
// On a developer-only route (developerRouteKey) it keeps only the tenants a's developer grants also
// reach — roleReachesAppSQL's builder arms, over the tenant alone: a
// developer grant in a workspace of it, or an unscoped developer grant of an
// account that belongs to it. So a tenant_admin grant gives no builder reach
// in a tenant where the account is no developer, while a tenant admin that
// is a developer of the same tenant (the sign-up owner) keeps what its admin
// grant opens there: applications with no model (an execution-mode
// application never gets one) and applications outside its
// user_app_access/user_model_access grants, which narrow the developer arms
// and never narrowed the admin one.
func (h *handler) builderAdminScope(ctx context.Context, a *actor) (all bool, customerIDs []string, err error) {
	all, customerIDs, err = h.adminScopeCustomerIDs(ctx, a)
	if err != nil || all || !onDeveloperRoute(ctx) || len(customerIDs) == 0 {
		return all, customerIDs, err
	}
	rows, err := h.db.Query(ctx, `
		SELECT t.customer_id::text
		FROM (SELECT c::uuid AS customer_id FROM unnest($2::text[]) c) t
		WHERE `+roleReachesAppSQL("t", "t", "$1", true)+`
		ORDER BY 1
	`, a.UserID, customerIDs)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	var reached []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, nil, err
		}
		reached = append(reached, id)
	}
	return false, reached, rows.Err()
}

// actorCanAccessApp reports whether a opens appID on the route ctx arrived
// through (openableApps, where the rule is written once for gates, lists and
// resolution alike).
//
// A tenant admin opens every application of the tenants it is tenant admin
// of — on a developer-only route, of those its developer grants reach too
// (builderAdminScope). Beyond them its roles decide, as they count on the
// route (rolesReachApps): on a business route a workspace role held in
// another tenant opens what it opens for anyone, on a
// developer-or-administrator route a developer grant what it opens a
// developer, and on an administrator-only route neither.
func (h *handler) actorCanAccessApp(ctx context.Context, a *actor, appID string) (bool, error) {
	open, err := h.openableApps(ctx, a, []string{appID})
	return open[appID], err
}

// actorCanAccessModel is actorCanAccessApp for a model (openableModels).
func (h *handler) actorCanAccessModel(ctx context.Context, a *actor, modelID string) (bool, error) {
	open, err := h.openableModels(ctx, a, []string{modelID})
	return open[modelID], err
}

// rolesReachApp reports whether a's roles open appID on the route ctx
// arrived through, narrowed by its application and model grants
// (rolesReachApps).
func (h *handler) rolesReachApp(ctx context.Context, a *actor, appID string) (bool, error) {
	ids := canonicalIDs([]string{appID})
	reached, err := h.rolesReachApps(ctx, a, ids.list)
	open := map[string]bool{}
	ids.mark(reached, open)
	return open[appID], err
}

// rolesReachModel is rolesReachApp for a model.
func (h *handler) rolesReachModel(ctx context.Context, a *actor, modelID string) (bool, error) {
	ids := canonicalIDs([]string{modelID})
	reached, err := h.rolesReachModels(ctx, a, ids.list)
	open := map[string]bool{}
	ids.mark(reached, open)
	return open[modelID], err
}

// ── resource → scope authorization ───────────────────────────────────────────
//
// Every developer/admin handler below takes its target's UUID straight from
// the URL. Route-level `guard(...)` proves the caller holds the developer or
// admin ROLE; on its own it proves nothing about whether the row that UUID
// names belongs to a tenant the caller may touch. requireResourceAccess
// closes that gap in one place: resolve the row's owning model (or
// application, for the two application-scoped kinds), then defer to the
// existing actorCanAccessModel/actorCanAccessApp, which already encode every
// per-role rule — platform_admin, tenant_admin customer scoping,
// developer tenant breadth, and the identity.user_app_access /
// user_model_access per-user restrictions. Every caller sits behind a
// developer or administrator route, so the check is always the builder one
// (builderRouteKey): a business role the caller also holds opens nothing
// here, even if a future caller forgets the route wrapper.
//
// Add a row here rather than hand-rolling a check in a handler: a per-handler
// query is exactly how the surface drifted apart in the first place.

// modelScopedResourceSQL resolves a resource ID to the model that owns it.
var modelScopedResourceSQL = map[string]string{
	"dashboard":           `SELECT model_id::text FROM model.dashboard_def WHERE id=$1::uuid`,
	"dashboard_widget":    `SELECT d.model_id::text FROM model.dashboard_widget w JOIN model.dashboard_def d ON d.id = w.dashboard_id WHERE w.id=$1::uuid`,
	"dashboard_folder":    `SELECT model_id::text FROM model.dashboard_folder WHERE id=$1::uuid`,
	"grid":                `SELECT model_id::text FROM model.grid_def WHERE id=$1::uuid`,
	"metric":              `SELECT model_id::text FROM model.metric_def WHERE id=$1::uuid`,
	"dimension":           `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`,
	"dimension_member":    `SELECT d.model_id::text FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id WHERE m.id=$1::uuid`,
	"form":                `SELECT model_id::text FROM model.form_def WHERE id=$1::uuid`,
	"integration":         `SELECT model_id::text FROM model.integration_def WHERE id=$1::uuid`,
	"form_metric_mapping": `SELECT model_id::text FROM model.form_metric_mapping WHERE id=$1::uuid`,
	"revision":            `SELECT model_id::text FROM model.revision WHERE id=$1::uuid`,
	"model":               `SELECT id::text FROM core.model WHERE id=$1::uuid`,
}

// revisionOfResourceSQL resolves a definition's id to the revision it
// belongs to (” for a revision-less one), for the system-managed refusal
// (refuseSystemManaged).
var revisionOfResourceSQL = map[string]string{
	"dashboard":           `SELECT COALESCE(revision_id::text, '') FROM model.dashboard_def WHERE id=$1::uuid`,
	"dashboard_widget":    `SELECT COALESCE(d.revision_id::text, '') FROM model.dashboard_widget w JOIN model.dashboard_def d ON d.id = w.dashboard_id WHERE w.id=$1::uuid`,
	"dashboard_folder":    `SELECT COALESCE(revision_id::text, '') FROM model.dashboard_folder WHERE id=$1::uuid`,
	"grid":                `SELECT COALESCE(revision_id::text, '') FROM model.grid_def WHERE id=$1::uuid`,
	"metric":              `SELECT COALESCE(revision_id::text, '') FROM model.metric_def WHERE id=$1::uuid`,
	"dimension":           `SELECT COALESCE(revision_id::text, '') FROM model.dimension_def WHERE id=$1::uuid`,
	"dimension_member":    `SELECT COALESCE(d.revision_id::text, '') FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id WHERE m.id=$1::uuid`,
	"form":                `SELECT COALESCE(revision_id::text, '') FROM model.form_def WHERE id=$1::uuid`,
	"integration":         `SELECT COALESCE(revision_id::text, '') FROM model.integration_def WHERE id=$1::uuid`,
	"form_metric_mapping": `SELECT COALESCE(revision_id::text, '') FROM model.form_metric_mapping WHERE id=$1::uuid`,
}

// refuseSystemManaged answers 403 to a change (any method but GET or HEAD)
// to a definition of a system-managed revision, and reports whether the
// request may go on. Such a revision holds an approval's copy
// (writeguard.SystemManaged): cell writes and imports already refused it,
// while Build changed its members and definitions — and a member delete or
// first child moves or removes its facts (2026-09-29).
func (h *handler) refuseSystemManaged(w http.ResponseWriter, r *http.Request, revisionID string) bool {
	if revisionID == "" || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	sm, err := writeguard.SystemManaged(r.Context(), h.db.For(r.Context()), revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return false
	}
	if sm {
		jsonErr(w, fmt.Errorf("this revision is system-managed and read-only"), http.StatusForbidden)
		return false
	}
	return true
}

// appScopedResourceSQL resolves a resource ID to the application that owns
// it. Workflow definitions and automation rules are application-scoped rather
// than model-scoped, so they can't go through the model map — an application
// with no model yet would resolve to nothing and 404 a legitimate request.
var appScopedResourceSQL = map[string]string{
	"application":     `SELECT id::text FROM core.application WHERE id=$1::uuid`,
	"workflow_def":    `SELECT application_id::text FROM workflow.workflow_def WHERE id=$1::uuid`,
	"automation_rule": `SELECT application_id::text FROM workflow.automation_rule WHERE id=$1::uuid`,
}

// requireResourceAccess reports whether the caller may act on the named
// resource, writing the HTTP error itself when they may not: 404 "<kind> not
// found" both when the row doesn't exist and when it sits outside the
// caller's scope. A 403 for the second told a probe that an id it held
// exists in some other tenant (private observations, 2026-09-29), which is
// what the 404 is for; the record routes already answer so.
// Callers use it as a guard: `if !h.requireResourceAccess(w, r, "grid", id) { return }`.
func (h *handler) requireResourceAccess(w http.ResponseWriter, r *http.Request, kind, id string) bool {
	ctx := withBuilderRoute(r.Context())
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return false
	}
	if id == "" {
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
		return false
	}

	if query, ok := modelScopedResourceSQL[kind]; ok {
		var modelID string
		if err := h.db.QueryRow(ctx, query, id).Scan(&modelID); err != nil {
			jsonErr(w, fmt.Errorf("%s not found", strings.ReplaceAll(kind, "_", " ")), http.StatusNotFound)
			return false
		}
		allowed, err := h.actorCanAccessModel(ctx, act, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return false
		}
		if !allowed {
			jsonErr(w, fmt.Errorf("%s not found", strings.ReplaceAll(kind, "_", " ")), http.StatusNotFound)
			return false
		}
		if revQuery, ok := revisionOfResourceSQL[kind]; ok && r.Method != http.MethodGet && r.Method != http.MethodHead {
			var revID string
			if err := h.db.QueryRow(ctx, revQuery, id).Scan(&revID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return false
			}
			return h.refuseSystemManaged(w, r, revID)
		}
		return true
	}

	if query, ok := appScopedResourceSQL[kind]; ok {
		var appID string
		if err := h.db.QueryRow(ctx, query, id).Scan(&appID); err != nil {
			jsonErr(w, fmt.Errorf("%s not found", strings.ReplaceAll(kind, "_", " ")), http.StatusNotFound)
			return false
		}
		allowed, err := h.actorCanAccessApp(ctx, act, appID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return false
		}
		if !allowed {
			jsonErr(w, fmt.Errorf("%s not found", strings.ReplaceAll(kind, "_", " ")), http.StatusNotFound)
			return false
		}
		return true
	}

	// An unknown kind is a programming error, not a caller error — fail
	// closed rather than silently authorizing.
	jsonErr(w, fmt.Errorf("unknown resource kind %q", kind), http.StatusInternalServerError)
	return false
}

// ── /healthz ──────────────────────────────────────────────────────────────────

func (h *handler) healthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// ── /api/demo ─────────────────────────────────────────────────────────────────

type demoContext struct {
	AppID      string `json:"app_id"`
	ModelID    string `json:"model_id"`
	RevisionID string `json:"revision_id"`
	Revision   string `json:"revision"`
	Actor      *actor `json:"actor"`
	// DateFormat is how the model writes dates (modeledit.DateFormats; ""
	// leaves it to the reader's browser).
	DateFormat string `json:"date_format,omitempty"`
	// PercentMode is how the model's percentage metrics hold their values:
	// "units" (25 is 25%) or "fractions" (0.25 is 25%; migration 208).
	PercentMode string `json:"percent_mode,omitempty"`
	// NoRevision: the model has no revision yet — one a tenant admin made,
	// which no developer has started (O238). RevisionID is then empty.
	NoRevision bool `json:"no_revision,omitempty"`
}

// errRevisionNotInModel reports that the caller explicitly asked for a
// revision that does not belong to the model they were authorized for.
//
// This branch used to look an explicit revision_id up globally (`WHERE id=$1`),
// using modelID only for the fallback paths below. Any authenticated caller
// could therefore name another tenant's revision. Reads came back empty — but
// only because the cell queries filter on model_id and revision_id together,
// which is incidental, not an access check — while writes stored the value:
// POST /api/developer/folders inserted a dashboard_folder whose model_id was
// the caller's own and whose revision_id pointed into another tenant's model.
// It also made the two cases distinguishable to a caller (200 for a revision
// belonging to someone else, 500 for one that exists nowhere), which is an
// existence oracle. Both now resolve to the same 404.
var errRevisionNotInModel = errors.New("revision does not belong to this model")

// rejectForeignRevision writes the 404 and reports true when err says the
// caller's explicit ?revision_id= belongs to another model.
//
// Every handler that accepts a caller-supplied revision_id must funnel through
// this. Several used to discard the error entirely, so without an explicit
// rejection they would now carry on with an empty revision — which in queries
// shaped like `($2 = ” OR revision_id::text = $2)` silently widens the result
// to every revision instead of refusing the request.
func rejectForeignRevision(w http.ResponseWriter, err error) bool {
	if errors.Is(err, errRevisionNotInModel) || errors.Is(err, errRevisionNotOpen) {
		jsonErr(w, fmt.Errorf("revision not found"), http.StatusNotFound)
		return true
	}
	// An X-Model-Id the caller may not open (resolveAppRevisionID).
	if errors.Is(err, errModelNotOpen) {
		jsonCodeErr(w, http.StatusNotFound, "MODEL_NOT_OPEN", err.Error())
		return true
	}
	return false
}

// requireRevisionInModel is the same guard for handlers that take a revision_id
// from the request BODY instead of the ?revision_id= query parameter that
// resolveRevisionCtx covers. It writes the error response and returns false
// when the revision belongs to another model.
//
// The body paths matter more than the query ones: they are writes. Without
// this, POST /api/developer/grids stored a grid_def, and POST /api/import/upload
// stored fact rows, whose model_id was the caller's own but whose revision_id
// pointed into another tenant's model.
func (h *handler) requireRevisionInModel(w http.ResponseWriter, r *http.Request, revisionID, modelID string) bool {
	if revisionID == "" {
		return true
	}
	// Compared as text, not cast: a malformed id is a revision that is not
	// in this model (404, as for ?revision_id=), not a failed query (500).
	var found bool
	if err := h.db.QueryRow(r.Context(),
		`SELECT EXISTS(SELECT 1 FROM model.revision WHERE id::text=$1 AND model_id::text=$2)`,
		revisionID, modelID,
	).Scan(&found); err != nil {
		jsonErr(w, fmt.Errorf("resolve revision: %w", err), http.StatusInternalServerError)
		return false
	}
	if !found {
		jsonErr(w, fmt.Errorf("revision not found"), http.StatusNotFound)
		return false
	}
	// A revision other than the open one is its builders' (revision_access.go).
	if act, err := h.resolveActor(r.Context(), r); err != nil || !h.revisionOpen(r.Context(), act, modelID, revisionID) {
		jsonErr(w, fmt.Errorf("revision not found"), http.StatusNotFound)
		return false
	}
	return h.refuseSystemManaged(w, r, revisionID)
}

// resolveRevisionCtx returns (revisionID, scenarioName) for the given revisionID,
// or for the model's active revision if revisionID is "".
// Falls back to the most-recently-created revision if no active revision is set.
func (h *handler) resolveRevisionCtx(ctx context.Context, revisionID, modelID string) (revID, name string, err error) {
	if revisionID != "" {
		// A malformed id is a revision not in the model, like any other:
		// cast in SQL it failed the statement, and the callers that reject
		// only errRevisionNotInModel went on with no revision at all — a
		// form created with ?revision_id=garbage became revision-global.
		err = h.db.QueryRow(ctx,
			`SELECT id::text, name FROM model.revision
			 WHERE id = CASE WHEN $1 ~* `+writeguard.UUIDPatternSQL+` THEN $1::uuid END AND model_id=$2::uuid`,
			revisionID, modelID,
		).Scan(&revID, &name)
		if errors.Is(err, pgx.ErrNoRows) {
			err = errRevisionNotInModel
		}
		return
	}
	// Try active revision
	err = h.db.QueryRow(ctx, `
		SELECT s.id::text, s.name
		FROM model.revision s
		JOIN core.model m ON m.active_revision_id = s.id
		WHERE m.id=$1::uuid`, modelID,
	).Scan(&revID, &name)
	if err != nil {
		// Fall back to most recent revision
		err = h.db.QueryRow(ctx,
			`SELECT id::text, name FROM model.revision WHERE model_id=$1::uuid ORDER BY created_at DESC LIMIT 1`,
			modelID,
		).Scan(&revID, &name)
	}
	return
}

// me returns the resolved actor for the current identity, with no model or
// application context required. The frontend uses it for role resolution —
// /api/demo can't serve that purpose because it 403s when the actor has no
// accessible model yet (e.g. a fresh developer in an empty tenant).
func (h *handler) me(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		// A refused first login (single sign-on, Google) carries a reason:
		// the console reads it here and shows it instead of an empty page.
		// It used to answer a bare 401, so the reason never reached anyone.
		if np := (*errNotProvisionable)(nil); errors.As(err, &np) {
			jsonErr(w, err, http.StatusForbidden)
			return
		}
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	// A member of a tenant learns what their plan means right now
	// (read-only and why); a platform admin has no plan.
	cid := ""
	if !act.hasRole("platform_admin") {
		cid = h.requestCustomerID(ctx, r, act)
	}
	jsonOK(w, meResponse{actor: act, Plan: h.planStateFor(ctx, cid), ContactURL: h.signupCfg.ContactURL, Preferences: h.preferencesFor(personalCtx(ctx, act), act.UserID),
		JoinNewTenant: !act.onControl && h.joinNewTenantRefusal(act) == "", TemporaryPasswords: h.tempPasswords,
		TwoStepRequired: h.twoStepBlocks(ctx, r, act, true), SecurityUpdate: h.securityUpdateNotice(ctx, act)})
}

func (h *handler) demo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}

	var appID string
	err = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
	if err != nil {
		jsonAccessErr(w, err, "resolve app")
		return
	}

	revisionID, scenario, err := h.resolveRevisionCtx(ctx, "", modelID)
	if errors.Is(err, pgx.ErrNoRows) {
		// A model with no revision yet is a state of its own (O238): it
		// used to answer 500, which the business consoles showed as
		// "Cannot reach gateway", with no way back to another model.
		jsonOK(w, demoContext{AppID: appID, ModelID: modelID, Actor: a, NoRevision: true})
		return
	}
	if err != nil {
		jsonErr(w, fmt.Errorf("no revision found for model: %w", err), http.StatusInternalServerError)
		return
	}

	var dateFormat, percentMode string
	_ = h.db.QueryRow(ctx, `SELECT date_format, percent_mode FROM core.model WHERE id = $1::uuid`, modelID).Scan(&dateFormat, &percentMode)
	jsonOK(w, demoContext{
		AppID:       appID,
		ModelID:     modelID,
		RevisionID:  revisionID,
		Revision:    scenario,
		Actor:       a,
		DateFormat:  dateFormat,
		PercentMode: percentMode,
	})
}

// ── /api/metrics ──────────────────────────────────────────────────────────────

type metricRow struct {
	ID                     string  `json:"id"`
	Name                   string  `json:"name"`
	Label                  string  `json:"label"`
	IsInput                bool    `json:"is_input"`
	Formula                *string `json:"formula,omitempty"`
	AggRule                string  `json:"agg_rule"`
	AggNumeratorMetricID   string  `json:"agg_numerator_metric_id"`
	AggDenominatorMetricID string  `json:"agg_denominator_metric_id"`
	Format                 string  `json:"format"`
	FormatDecimals         int     `json:"format_decimals"`
	FormatCurrency         string  `json:"format_currency"`
	// BlankAsZero: an input whose blank reads as 0 for charts, the AI
	// Advisor's and the connector's reads, and forecasting (migration 227).
	BlankAsZero bool `json:"blank_as_zero,omitempty"`
	// PercentFraction: a percentage of a model holding fractions (0.25 is
	// 25%; core.model percent_mode, migration 208): shown and typed ×100.
	PercentFraction bool     `json:"percent_fraction,omitempty"`
	TimeSummary     string   `json:"time_summary,omitempty"` // aggregation across a time dimension (sum|average|min|max|first|last|none)
	Value           *float64 `json:"value"`
	Readonly        bool     `json:"readonly,omitempty"`
	// DimensionIDs is the ordered dimension IDs of the grid this metric belongs
	// to (via grid_metric -> grid_dimension). Only populated in the /api/grid
	// all_metrics list, so the frontend can resolve a cross-grid-referenced
	// metric's own cell keys instead of assuming the current grid's dims.
	DimensionIDs []string `json:"dimension_ids,omitempty"`
	// AggregateEvaluated: this calculated metric's value above the leaves is
	// its formula evaluated AT the aggregate (agg_rule formula or rate, or
	// an average whose formula does not depend on the members — a pure
	// ratio), as the scheduler computes it, never a combination of the
	// cells below. Only set in /api/grid, so the client reads those parents
	// from the server's rows instead of reducing its own leaf cells.
	AggregateEvaluated bool `json:"aggregate_evaluated,omitempty"`
	// PicklistDimensionID is the dimension a pick-list metric's cells hold
	// members of (format "picklist"); PicklistOptions are its members, in
	// the dimension's order, with the key a cell stores for each. Only set
	// in /api/grid.
	PicklistDimensionID string           `json:"picklist_dimension_id,omitempty"`
	PicklistOptions     []picklistOption `json:"picklist_options,omitempty"`
	// PicklistAllowParents: its cells may hold a member with members under
	// it; otherwise the grid offers leaves only.
	PicklistAllowParents bool `json:"picklist_allow_parents,omitempty"`
	// HighlightRules tint the metric's cells (metricformula.HighlightRule).
	// Only set in /api/grid.
	HighlightRules json.RawMessage `json:"highlight_rules,omitempty"`
	// ClosedWhen: the cells that take no input (metricformula.ClosedRule,
	// migration 147). Only set in /api/grid.
	ClosedWhen json.RawMessage `json:"closed_when,omitempty"`
	// RowStyle "total" draws the metric's row as a total (migration 159).
	RowStyle string `json:"row_style,omitempty"`
	// InputRules: the values an input metric's cells accept
	// (metricformula.InputRules, migration 173); absent when any. Only set
	// in /api/grid.
	InputRules json.RawMessage `json:"input_rules,omitempty"`
}

// aggregateEvaluated reports metricRow.AggregateEvaluated for m — the
// scheduler's own useEval split (tsEvaluator.finish, oneDimSliceRows).
func aggregateEvaluated(m metricRow, dimIDToName map[string]string) bool {
	if m.IsInput {
		return false
	}
	if m.Formula == nil {
		return isFormulaRule(m.AggRule)
	}
	return isFormulaRule(calculation.EffectiveAggRule(m.AggRule, *m.Formula, dimIDToName))
}

func (h *handler) metrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Needed for hidden-metric filtering below — this endpoint used to
	// serve EVERY metric to any authenticated caller, leaking the existence
	// of metrics an identity.user_access_rule (rule_type='metric',
	// access='hidden') hides; grid() has filtered these all along. "read"
	// stays listed — only writes are restricted, elsewhere.
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}

	revisionID, _, err := h.businessRevisionCtx(ctx, r, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, err) {
		return
	}
	if err != nil {
		jsonErr(w, fmt.Errorf("no revision: %w", err), http.StatusInternalServerError)
		return
	}

	// Metric rules resolve by lineage against the requested revision, so
	// a metric hidden in the active revision stays hidden in an older one.
	dimRules, metricRules, err := loadUserAccessRules(ctx, h.db, a.UserID, revisionID)
	if err != nil {
		jsonErr(w, fmt.Errorf("load access rules: %w", err), http.StatusInternalServerError)
		return
	}
	hiddenMetricIDs := []string{}
	for id, access := range metricRules {
		if access == "hidden" {
			hiddenMetricIDs = append(hiddenMetricIDs, id)
		}
	}
	// Whether a member of this revision is hidden from the caller, from the
	// rules just read, as a grid read decides it: asking the rule view again
	// took 0.2 s for a project manager, on every dashboard (2026-11-29).
	anyHidden := false
	for _, access := range dimRules {
		if access == "hidden" {
			anyHidden = true
			break
		}
	}

	rows, err := h.db.Query(ctx, `
		-- An input's value is the grid's (calculation.inputValueMapSQL): the
		-- latest typed value, unless a table of records feeds the metric
		-- (writeguard.FedMetricsCTE's predicate), plus every posting. It
		-- was the latest row whatever its source: one posting, or a typed
		-- value every other read had set aside (2026-11-09).
		WITH fed AS MATERIALIZED (
			SELECT DISTINCT mm.target_metric_id AS metric_id
			FROM model.form_metric_mapping mm
			WHERE mm.model_id = $2::uuid AND (mm.revision_id IS NULL OR mm.revision_id = $1::uuid)
		),
		typed AS (
			SELECT DISTINCT ON (fi.metric_id)
				fi.metric_id, fi.value::float8 AS value
			FROM runtime.fact_input fi
			WHERE fi.model_id = $2::uuid
			  AND fi.dim_members = '{}'::jsonb
			  AND fi.revision_id = $1::uuid
			  AND fi.source_ref IS NULL
			ORDER BY fi.metric_id, fi.entered_at DESC, fi.id DESC
		),
		latest_input AS (
			SELECT x.metric_id, SUM(x.value)::float8 AS value
			FROM (
				SELECT t.metric_id, t.value FROM typed t
				WHERE NOT EXISTS (SELECT 1 FROM fed WHERE fed.metric_id = t.metric_id)
				UNION ALL
				SELECT fi.metric_id, fi.value::float8
				FROM runtime.fact_input fi
				WHERE fi.model_id = $2::uuid
				  AND fi.dim_members = '{}'::jsonb
				  AND fi.revision_id = $1::uuid
				  AND fi.source_ref IS NOT NULL
			) x
			GROUP BY x.metric_id
		)
		-- A calculated value is the scheduler's whole-model '{}' total,
		-- computed over every member: a caller with any hidden member ($3)
		-- gets null, never a number that includes what they cannot see.
		-- Each metric's latest total is looked up through the result index;
		-- picking them out of every result of the revision scanned a
		-- million rows, 0.25 s, per caller (2026-11-29).
		SELECT m.id::text, m.name, m.is_input, m.formula,
		       m.format, m.format_decimals, m.format_currency, m.time_summary, m.blank_as_zero,
		       CASE WHEN m.is_input THEN li.value
		            WHEN $3::boolean THEN NULL
		            ELSE lc.value END AS value
		FROM model.metric_def m
		LEFT JOIN latest_input li ON li.metric_id = m.id
		LEFT JOIN LATERAL (
			SELECT cr.value::float8 AS value
			FROM runtime.calc_result cr
			WHERE cr.model_id = $2::uuid
			  AND cr.revision_id = $1::uuid
			  AND cr.metric_id = m.id
			  AND cr.dim_members = '{}'::jsonb
			  AND NOT m.is_input
			ORDER BY cr.calc_at DESC
			LIMIT 1
		) lc ON true
		WHERE m.model_id = $2::uuid
		  AND m.revision_id = $1::uuid
		  AND NOT (m.id::text = ANY($4::text[]))
		ORDER BY m.is_input DESC, m.name
	`, revisionID, modelID, anyHidden, hiddenMetricIDs)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var result []metricRow
	for rows.Next() {
		var mr metricRow
		if err := rows.Scan(&mr.ID, &mr.Name, &mr.IsInput, &mr.Formula, &mr.Format, &mr.FormatDecimals, &mr.FormatCurrency, &mr.TimeSummary, &mr.BlankAsZero, &mr.Value); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		mr.Label = toLabel(mr.Name)
		result = append(result, mr)
	}
	if err := rows.Err(); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	h.labelMetricRows(ctx, result)
	if result == nil {
		result = []metricRow{}
	}

	// Populate each metric's own grid's dimension IDs (same source as
	// /api/grid's all_metrics) — lets callers like the dashboard KPI-scope
	// picker know which dimensions a metric can actually be scoped by,
	// without needing a whole-model grid fetch just for that.
	metricDims := map[string][]string{}
	mdRows, mdErr := h.db.Query(ctx, `
		SELECT gm.metric_id::text, gd.dimension_id::text
		FROM model.grid_metric gm
		JOIN model.grid_dimension gd ON gd.grid_id = gm.grid_id
		JOIN model.dimension_def d ON d.id = gd.dimension_id
		JOIN model.metric_def m ON m.id = gm.metric_id
		WHERE m.model_id=$1::uuid AND m.revision_id=$2::uuid
		ORDER BY gm.metric_id, d.name
	`, modelID, revisionID)
	if mdErr == nil {
		for mdRows.Next() {
			var metricID, dimID string
			if mdRows.Scan(&metricID, &dimID) == nil {
				metricDims[metricID] = append(metricDims[metricID], dimID)
			}
		}
		mdRows.Close()
	}
	for i := range result {
		result[i].DimensionIDs = metricDims[result[i].ID]
	}
	if err := h.withholdFormulas(ctx, a, modelID, result); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	markPercentFractions(h.percentFractions(ctx, modelID), result)
	jsonOK(w, result)
}

// withholdFormulas clears the formula text of lists served to someone who
// does not build modelID. A formula names the metrics it reads, hidden ones
// included, and no business screen shows it; builders keep it (Preview and
// Design read /api/grid as the developer).
func (h *handler) withholdFormulas(ctx context.Context, a *actor, modelID string, lists ...[]metricRow) error {
	builds, err := h.buildsModel(ctx, a, modelID)
	if err != nil || builds {
		return err
	}
	for _, list := range lists {
		for i := range list {
			list[i].Formula = nil
		}
	}
	return nil
}

// visibleRules leaves out "hidden" entries: echoed to their reader, the
// rules would list the ids of members and metrics hidden from them.
func visibleRules(rules map[string]string) map[string]string {
	out := make(map[string]string, len(rules))
	for id, access := range rules {
		if access != "hidden" {
			out[id] = access
		}
	}
	return out
}

// ruleErrStatus answers an automation rule's create or update error: a
// schedule or workflow that is not valid is the request's (400), anything
// else the server's.
func ruleErrStatus(err error) int {
	if errors.Is(err, workflow.ErrRuleScheduleInvalid) || errors.Is(err, workflow.ErrRuleWorkflowInvalid) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// ── /api/cells (writeback) ────────────────────────────────────────────────────

type writebackReq struct {
	ModelID    string            `json:"model_id"`
	RevisionID string            `json:"revision_id"`
	MetricID   string            `json:"metric_id"`
	DimCode    string            `json:"dim_code"`  // legacy: single dim code
	DimCodes   map[string]string `json:"dim_codes"` // preferred: {dimId -> memberCode}
	Value      float64           `json:"value"`
	// Member names the member a pick-list cell holds, by code or label,
	// instead of its key in Value ("" clears the cell).
	Member *string `json:"member,omitempty"`
	// Text is a text metric's cell ("" clears it).
	Text *string `json:"text,omitempty"`
	// Clear empties the cell — no value, not 0 (text_cells.go).
	Clear bool `json:"clear,omitempty"`
	// Expected is the cell as its writer read it (cell_conflict.go): set, a
	// cell someone changed since is refused (409 cell_changed); omitted, the
	// write is made as before.
	Expected *cellExpected `json:"expected,omitempty"`
	// Recalc "background" answers once the value is stored and recalculates
	// its dependents after; the grid read reports recalc_pending meanwhile
	// (recalc_state.go). Omitted, the write answers after the recalculation,
	// so a script reading back calculated values sees the new ones.
	Recalc string `json:"recalc,omitempty"`
}

func (h *handler) cells(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	var req writebackReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if req.ModelID == "" || req.MetricID == "" {
		jsonErr(w, fmt.Errorf("model_id and metric_id are required"), http.StatusBadRequest)
		return
	}

	revisionID, ref := h.cellRevision(ctx, a, req.ModelID, req.RevisionID)
	if ref != nil {
		ref.respond(w)
		return
	}
	req.RevisionID = revisionID
	metricInfo, ref := h.cellMetric(ctx, a, req.ModelID, req.MetricID)
	if ref != nil {
		ref.respond(w)
		return
	}

	// Resolve dim_codes (preferred) or legacy dim_code into a {dimID: code} map.
	// The legacy form names no dimension, so it goes to the one dimension of
	// this revision that has a member with that code (among the metric's own grid
	// dimensions when it has any) — never to one chosen by its name.
	if len(req.DimCodes) == 0 && req.DimCode != "" {
		dimID, status, rErr := h.resolveLegacyDimCode(ctx, req.ModelID, req.RevisionID, req.MetricID, req.DimCode)
		if rErr != nil {
			jsonErr(w, rErr, status)
			return
		}
		req.DimCodes = map[string]string{dimID: req.DimCode}
	}

	// A read-only revision is refused as such first, whatever the write names.
	if ref := h.cellRevisionWritable(ctx, req.RevisionID); ref != nil {
		ref.respond(w)
		return
	}
	cell, ref := h.prepareCell(ctx, a, req.RevisionID, req, metricInfo)
	if ref != nil {
		ref.respond(w)
		return
	}
	write := cell.write
	if err := h.checkCellLimits(ctx, req.ModelID, []preparedCell{cell}); err != nil {
		h.jsonLimitErr(w, err)
		return
	}
	changedMetrics, err := h.storeCellsChanged(ctx, req.ModelID, req.RevisionID, a.UserID, []preparedCell{cell})
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	recalc := func(ctx context.Context) {
		calcLog := h.log.With().Str("op", "cells").Logger()
		scheduler := calculation.NewScheduler(calcLog, calculation.NewStore(h.db.For(ctx)))
		if err := recalcWrittenCells(ctx, scheduler, req.ModelID, req.RevisionID, []preparedCell{cell}); err != nil {
			h.log.Warn().Err(err).Msg("recalc failed after writeback")
		}
	}
	background := req.Recalc == "background"
	if !background {
		// The value is stored: its recalculation runs to its end even if the
		// caller stops waiting, or the calculated cells would stay stale with
		// nothing saying so.
		recalc(context.WithoutCancel(ctx))
	}

	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventCellWritten,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ResourceType: "metric", ResourceID: req.MetricID, RevisionID: req.RevisionID,
		Metadata: cellWriteAudit(req, write),
	})

	// Dispatch grid_change automation rules fire-and-forget — after the
	// recalculation, so a rule's condition reads the new calculated values.
	// The changed metric's owning grid (grid_metric is unique per metric) is
	// passed as the event source so rules scoped via source_grid_id can match.
	dispatch := func() {
		if !changedMetrics[req.MetricID] {
			return // the value written is the one the cell held: nothing changed
		}
		bgCtx := context.WithoutCancel(ctx)
		appID, _ := h.appIDFromModelID(bgCtx, req.ModelID)
		if appID != "" {
			var sourceGridID string
			_ = h.db.QueryRow(bgCtx,
				`SELECT grid_id::text FROM model.grid_metric WHERE metric_id=$1::uuid LIMIT 1`,
				req.MetricID,
			).Scan(&sourceGridID)
			payload := map[string]string{
				"model_id":    req.ModelID,
				"revision_id": req.RevisionID,
				"metric_id":   req.MetricID,
				"grid_id":     sourceGridID,
			}
			// The members it touched, for investigations' check of who may
			// see the change (stage 8).
			if len(req.DimCodes) > 0 {
				one := map[string][]string{}
				for d, c := range req.DimCodes {
					one[d] = []string{c}
				}
				if raw, err := json.Marshal(one); err == nil {
					payload["members"] = string(raw)
				}
			}
			h.workflowStore(ctx).DispatchEventRules(bgCtx, appID, req.RevisionID, "grid_change", sourceGridID, a.UserID, payload)
		}
	}
	status := "ok"
	if write.clear {
		status = "cleared"
	}
	if background {
		h.recalcInBackgroundScoped(ctx, req.RevisionID, "recalculation after a cell write", pendingScopeOf([]preparedCell{cell}), func(bg context.Context) {
			recalc(bg)
			dispatch()
		})
		jsonOK(w, map[string]any{"status": status, "recalculating": true})
		return
	}
	go dispatch()
	jsonOK(w, map[string]string{"status": status})
}

// contextVarSchema mirrors one entry of a workflow_def's context_schema —
// only the fields redactHiddenContext needs.
type contextVarSchema struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	DataType    string `json:"data_type"`
	DimensionID string `json:"dimension_id"`
}

// humanContextKey is how a card names a context key nothing labels:
// "location_name" reads "Location name".
func humanContextKey(k string) string {
	k = strings.TrimSpace(strings.ReplaceAll(k, "_", " "))
	if k == "" {
		return k
	}
	return strings.ToUpper(k[:1]) + k[1:]
}

// redactHiddenContext returns a copy of taskCtx with any "Dimension member"
// context value the given user is hidden from (per
// identity.user_access_rule, cascading via writeguard.AncestorChain
// exactly like writeguard.CheckWrite) removed. taskCtx is never mutated.
// tasks()/workflowMyHistory() used to return wi.context verbatim, role
// visibility only — a hidden-scoped assignee could still see the real
// dimension-member code in their own task list. The task/instance row
// itself stays visible (the assignee legitimately needs to know it
// exists); only the specific hidden value is redacted.
func (h *handler) redactHiddenContext(ctx context.Context, userID string, schemaJSON []byte, taskCtx map[string]any) map[string]any {
	if len(taskCtx) == 0 || len(schemaJSON) == 0 {
		return taskCtx
	}
	var vars []contextVarSchema
	if json.Unmarshal(schemaJSON, &vars) != nil {
		return taskCtx
	}
	out := make(map[string]any, len(taskCtx))
	for k, v := range taskCtx {
		out[k] = v
	}
	for _, v := range vars {
		if v.DataType != "Dimension member" || v.DimensionID == "" {
			continue
		}
		code, _ := out[v.Key].(string)
		if code == "" {
			continue
		}
		var memberID string
		if err := h.db.QueryRow(ctx,
			`SELECT id::text FROM model.dimension_member WHERE dimension_id=$1::uuid AND code=$2`,
			v.DimensionID, code,
		).Scan(&memberID); err != nil {
			continue // unknown member: nothing to redact
		}
		// HiddenInChain matches rules by lineage, so a workflow bound to an
		// older revision's dimension still redacts; an unreadable rule set
		// redacts (fails closed).
		hidden, hErr := writeguard.HiddenInChain(ctx, h.db.For(ctx), userID, memberID)
		if hErr != nil {
			hidden = true
		}
		if hidden {
			delete(out, v.Key)
		}
	}
	return out
}

// ── /api/tasks ────────────────────────────────────────────────────────────────

// taskContextEntry is one human-readable line of an approval's context: the
// raw value stays (codes are stable identifiers), but the display name is
// what a person reads — an approver shown "country: CA" could not know they
// were approving Canada without opening the model (reported live).
type taskContextEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	// Display is the resolved human name (member label, metric name); falls
	// back to the raw value when nothing resolves.
	Display string `json:"display"`
	// DimensionName names the dimension a member value belongs to, so the
	// card can say "geography · Canada (CA)". Empty for non-member vars.
	DimensionName string `json:"dimension_name,omitempty"`
	// Kind "date": the value is yyyy-mm-dd, for the card to write in the
	// model's date format.
	Kind string `json:"kind,omitempty"`
}

// technicalContextLabels are what the card calls the things a start path
// names by id.
var technicalContextLabels = map[string]string{
	"model_id": "Model", "revision_id": "Revision", "form_id": "Table",
	"grid_id": "Grid", "metric_id": "Metric", "record_id": "Record",
}

// recordContextEntries are the card lines of a record-started workflow's
// context: the fields of its table (formID) present in taskCtx and not yet
// shown, in the table's field order, each by its label — a member field by
// its member's label, a date marked as one. Shown by their field names, a
// new restaurant's card read location_name, restaurant_id, seats.
func (h *handler) recordContextEntries(ctx context.Context, formID string, taskCtx map[string]any, seen map[string]bool, asString func(any) string) []taskContextEntry {
	var fieldsJSON []byte
	if err := h.db.QueryRow(ctx, `SELECT fields FROM model.form_def WHERE id::text = $1`, formID).Scan(&fieldsJSON); err != nil {
		return nil
	}
	var fields []struct {
		Name        string `json:"name"`
		Label       string `json:"label"`
		Type        string `json:"type"`
		DimensionID string `json:"dimension_id"`
	}
	_ = json.Unmarshal(fieldsJSON, &fields)
	var out []taskContextEntry
	for _, f := range fields {
		raw, ok := taskCtx[f.Name]
		if !ok || seen[f.Name] || strings.HasPrefix(f.Name, "_") {
			continue
		}
		seen[f.Name] = true
		e := taskContextEntry{Key: cmp.Or(f.Label, f.Name), Value: asString(raw)}
		e.Display = e.Value
		switch f.Type {
		case "dimension":
			// A field holding several members shows each by its label.
			codes := crudapp.FieldValues(crudapp.FormField{Multiple: true}, raw)
			labels := make([]string, 0, len(codes))
			for _, code := range codes {
				label := code
				if f.DimensionID != "" {
					_ = h.db.QueryRow(ctx, `
						SELECT COALESCE(NULLIF(label, ''), code) FROM model.dimension_member
						WHERE dimension_id::text = $1 AND code = $2`, f.DimensionID, code).Scan(&label)
				}
				labels = append(labels, label)
			}
			if _, isList := raw.([]any); isList {
				e.Value = strings.Join(codes, "; ")
			}
			e.Display = strings.Join(labels, ", ")
		case "date":
			e.Kind = "date"
		}
		out = append(out, e)
	}
	return out
}

// technicalContextQueries name the ids a workflow's start path puts in its
// context: the model and revision of a trigger, a record approval's table and
// record, a grid or metric.
var technicalContextQueries = map[string]string{
	"model_id":    `SELECT name FROM core.model WHERE id::text = $1`,
	"revision_id": `SELECT name FROM model.revision WHERE id::text = $1`,
	"form_id":     `SELECT COALESCE(NULLIF(label, ''), name) FROM model.form_def WHERE id::text = $1`,
	"grid_id":     `SELECT name FROM model.grid_def WHERE id::text = $1`,
	"metric_id":   `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id::text = $1`,
	// A record: its table and, where the table numbers its records, its code.
	"record_id": `SELECT COALESCE(NULLIF(f.label, ''), f.name) || COALESCE(' ' || (
	                  SELECT r.data->>(fld->>'name')
	                  FROM jsonb_array_elements(CASE WHEN jsonb_typeof(f.fields) = 'array' THEN f.fields ELSE '[]'::jsonb END) fld
	                  WHERE fld->>'type' = 'autocode' AND r.data->>(fld->>'name') <> '' LIMIT 1), '')
	              FROM runtime.form_record r JOIN model.form_def f ON f.id = r.form_id WHERE r.id::text = $1`,
}

// technicalContextName is the name of a technical id in a workflow context
// (technical: the key is one technicalContextQueries knows); "" when it no
// longer resolves.
func (h *handler) technicalContextName(ctx context.Context, key, value string) (name string, technical bool) {
	q, ok := technicalContextQueries[key]
	if !ok {
		return "", false
	}
	if err := h.db.QueryRow(ctx, q, value).Scan(&name); err != nil {
		return "", true
	}
	return name, true
}

// contextDisplay resolves display names for a workflow context AFTER hidden
// redaction (never resolve what redactHiddenContext removed). Schema vars
// come first in schema order; context keys the schema doesn't know keep
// their raw value so nothing silently disappears from the card.
func (h *handler) contextDisplay(ctx context.Context, schemaJSON []byte, taskCtx map[string]any) []taskContextEntry {
	if len(taskCtx) == 0 {
		return nil
	}
	var vars []contextVarSchema
	if len(schemaJSON) > 0 {
		_ = json.Unmarshal(schemaJSON, &vars)
	}
	asString := func(v any) string {
		if s, ok := v.(string); ok {
			return s
		}
		b, _ := json.Marshal(v)
		return strings.Trim(string(b), `"`)
	}
	seen := make(map[string]bool, len(taskCtx))
	var out []taskContextEntry
	for _, v := range vars {
		raw, ok := taskCtx[v.Key]
		if !ok || strings.HasPrefix(v.Key, "_") {
			continue
		}
		seen[v.Key] = true
		e := taskContextEntry{Key: cmp.Or(v.Label, v.Key), Value: asString(raw)}
		e.Display = e.Value
		switch v.DataType {
		case "Dimension member":
			if v.DimensionID != "" && e.Value != "" {
				var label, dimName string
				if err := h.db.QueryRow(ctx, `
					SELECT COALESCE(NULLIF(m.label, ''), m.code), d.name
					FROM model.dimension_member m
					JOIN model.dimension_def d ON d.id = m.dimension_id
					WHERE m.dimension_id = $1::uuid AND m.code = $2
				`, v.DimensionID, e.Value).Scan(&label, &dimName); err == nil {
					e.Display = label
					e.DimensionName = dimName
				}
			}
		case "Metric":
			if e.Value != "" {
				// The designer stores a metric id; older/manual contexts may
				// hold a name — resolve either to the metric's display name.
				var name string
				if err := h.db.QueryRow(ctx, `
					SELECT COALESCE(NULLIF(label, ''), name)
					FROM model.metric_def
					WHERE id::text = $1 OR name = $1
					ORDER BY (id::text = $1) DESC
					LIMIT 1
				`, e.Value).Scan(&name); err == nil {
					e.Display = name
				}
			}
		}
		out = append(out, e)
	}
	// A record's fields follow, in its table's order.
	if formID, ok := taskCtx["form_id"].(string); ok && formID != "" {
		out = append(out, h.recordContextEntries(ctx, formID, taskCtx, seen, asString)...)
	}
	// Unschema'd keys iterate in map order — sort them for a stable card;
	// schema entries keep their schema position at the front.
	schemaCount := len(out)
	for k, v := range taskCtx {
		if seen[k] || strings.HasPrefix(k, "_") {
			continue
		}
		// The record names its table already ("Restaurants R-011").
		if k == "form_id" && taskCtx["record_id"] != nil {
			continue
		}
		s := asString(v)
		if name, technical := h.technicalContextName(ctx, k, s); technical {
			// An id the start path stored (a trigger's model_id and
			// revision_id, a record approval's form_id and record_id): the
			// card names the thing, and leaves out an id that no longer
			// resolves — a bare UUID tells the person doing the task nothing.
			if name != "" {
				out = append(out, taskContextEntry{Key: cmp.Or(technicalContextLabels[k], strings.TrimSuffix(k, "_id")), Value: name, Display: name})
			}
			continue
		}
		// An empty value says nothing; a key nothing labels reads as words.
		if strings.TrimSpace(s) == "" {
			continue
		}
		out = append(out, taskContextEntry{Key: humanContextKey(k), Value: s, Display: s})
	}
	tail := out[schemaCount:]
	sort.Slice(tail, func(i, j int) bool { return tail[i].Key < tail[j].Key })
	return out
}

type taskRow struct {
	ID              string `json:"id"`
	StepDefID       string `json:"step_def_id"`
	StepName        string `json:"step_name"`
	StepType        string `json:"step_type"`
	Instructions    string `json:"instructions"`
	SLAHours        *int64 `json:"sla_hours,omitempty"`
	RequiredComment bool   `json:"required_comment"`
	CompletionLabel string `json:"completion_label"`
	// Condition is set for a condition step that could not be evaluated
	// automatically (its input is missing from the context) and therefore
	// waits for a human to pick the branch; the card shows what is asked.
	Condition json.RawMessage `json:"condition,omitempty"`
	// ReworkCount > 0: this step was sent back by a later decision; the
	// note says which step sent it back and why.
	ReworkCount int            `json:"rework_count"`
	ReworkNote  string         `json:"rework_note,omitempty"`
	WFName      string         `json:"workflow_name"`
	InstanceID  string         `json:"instance_id"`
	Context     map[string]any `json:"context"`
	Status      string         `json:"status"`
	DueAt       *string        `json:"due_at,omitempty"`
	CreatedAt   string         `json:"created_at"`
	// Who started the instance — an approver deciding "may this change
	// happen" needs to know who is asking, and the inbox card had no way
	// to say (found live: a business admin facing an Approve button with
	// nothing but a workflow name and a step id).
	RequestedBy string `json:"requested_by"`
	// Human-readable context: same values as Context, with dimension member
	// codes and metric ids resolved to their display names.
	ContextDisplay []taskContextEntry `json:"context_display,omitempty"`
	// TenantID is the tenant of the task's application. A person's inbox
	// spans every database that holds them (homesOf); completing the task
	// addresses this tenant (X-Tenant-Id), which routes to its database.
	TenantID string `json:"tenant_id"`
	// The model the task's run works on — the revision its context names,
	// else its workflow's revision, else its application's first model — and
	// that application: the Inbox lists every application's tasks, and a card
	// said nothing of which model it was about (owner, 2026-11-09).
	ModelID       string `json:"model_id,omitempty"`
	ModelName     string `json:"model_name,omitempty"`
	ApplicationID string `json:"application_id,omitempty"`
}

// taskAssigneeSQL is true when user $1 is an assignee of the workflow step
// whose definition is step_def.elem, in application app. It is the one
// definition of that boundary (internal/workflow/assignee, which documents
// the rule), shared with notification and reminder recipients, so no surface
// can drift from another.
//
// The gateway used to keep a copy of its own. Before that copy was scoped it
// matched a role held in any workspace of the task's tenant, and an unscoped
// role in every tenant; and even once scoped it matched a business role named
// like a platform role (a business admin may call one "developer") as that
// platform role, listing other workspaces' steps to the role's members.
var taskAssigneeSQL = "(" + assignee.SQL("app.id", assignee.StepRolesSQL("step_def.elem"), "$1::uuid") +
	" AND " + assignee.NamedSQL("ws", "step_def.elem", "app.id", "$1::uuid") + ")"

func (h *handler) tasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// Every home's inbox, each by the person's account there (homesOf).
	result := []taskRow{}
	for _, hm := range h.homesOf(ctx, r, a) {
		got, err := h.tasksIn(tenantdb.WithScope(ctx, hm.Scope), hm.Actor)
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", hm.TenantID).Msg("tasks of one database not listed")
			continue
		}
		result = append(result, got...)
	}
	// Due first, then newest, as each database orders its own.
	sort.SliceStable(result, func(i, j int) bool {
		di, dj := result[i].DueAt, result[j].DueAt
		switch {
		case di != nil && dj != nil && *di != *dj:
			return *di < *dj
		case (di == nil) != (dj == nil):
			return di != nil
		}
		return result[i].CreatedAt > result[j].CreatedAt
	})
	jsonOK(w, result)
}

// tasksIn lists the in-progress steps a is an assignee of in the database
// ctx is routed to.
func (h *handler) tasksIn(ctx context.Context, a *actor) ([]taskRow, error) {
	// Only return steps whose assignee_roles name a role the current user
	// holds for the task's application (taskAssigneeSQL). Steps with no
	// assignee_roles defined are visible to everyone who reaches the
	// application.
	rows, err := h.db.Query(ctx, `
		SELECT ws.id::text, ws.step_def_id, ws.status::text,
		       wd.name, ws.instance_id::text,
		       wi.context, ws.created_at::text,
		       COALESCE(step_def.elem->>'name', ws.step_def_id),
		       CASE WHEN step_def.elem->>'type' IN ('2','approval')      THEN 'approval'
		            WHEN step_def.elem->>'type' IN ('3','notification') THEN 'notification'
		            WHEN step_def.elem->>'type' IN ('4','condition')    THEN 'condition'
		            ELSE 'task' END,
		       COALESCE(step_def.elem->>'instructions', ''),
		       (step_def.elem->>'sla_hours')::bigint,
		       COALESCE((step_def.elem->>'required_comment')::boolean, false),
		       COALESCE(step_def.elem->>'completion_label', 'Complete'),
		       ws.due_at::text,
		       COALESCE(wi.context_schema_snapshot, wd.context_schema),
		       COALESCE(NULLIF(u.display_name, ''), u.email, ''),
		       step_def.elem->'condition',
		       ws.rework_count, CASE WHEN ws.rework_count > 0 THEN COALESCE(ws.comment, '') ELSE '' END,
		       COALESCE(app.customer_id, appws.customer_id)::text,
		       COALESCE(run_model.id::text, ''), COALESCE(run_model.name, ''), app.id::text
		FROM workflow.workflow_step ws
		JOIN workflow.workflow_instance wi ON wi.id = ws.instance_id
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		JOIN core.application app ON app.id = wd.application_id
		LEFT JOIN core.workspace appws ON appws.id = app.workspace_id
		LEFT JOIN identity.user u ON u.id = wi.started_by
		CROSS JOIN LATERAL (
			SELECT elem
			FROM jsonb_array_elements(COALESCE(wi.steps_snapshot, wd.steps)) AS elem
			WHERE elem->>'id' = ws.step_def_id
			LIMIT 1
		) step_def
		LEFT JOIN LATERAL (
			SELECT m.id, m.name FROM core.model m
			WHERE m.application_id = app.id
			ORDER BY (m.id = (SELECT r.model_id FROM model.revision r WHERE r.id::text = wi.context->>'revision_id')) DESC NULLS LAST,
			         (m.id = (SELECT r.model_id FROM model.revision r WHERE r.id = wd.revision_id)) DESC NULLS LAST,
			         m.created_at
			LIMIT 1
		) run_model ON true
		WHERE ws.status = 'in_progress'
		  -- A developer's test run is a dry run: its human steps must not
		  -- land in anyone's real inbox (found live 2026-09-13: a business
		  -- user approved a test-run step and its notification was "skipped").
		  AND wi.test_run = false
		  -- A condition held for the model's recalculation decides itself
		  -- when it finishes (workflow.ResumeHeldConditions): no one's task.
		  AND ws.comment IS DISTINCT FROM $2
		  AND `+taskAssigneeSQL+`
		ORDER BY ws.due_at ASC NULLS LAST, ws.created_at DESC
	`, a.UserID, workflow.HeldConditionComment)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := []taskRow{}
	for rows.Next() {
		var t taskRow
		var ctxJSON, schemaJSON []byte
		var conditionJSON []byte
		if err := rows.Scan(&t.ID, &t.StepDefID, &t.Status, &t.WFName, &t.InstanceID, &ctxJSON, &t.CreatedAt,
			&t.StepName, &t.StepType, &t.Instructions, &t.SLAHours, &t.RequiredComment, &t.CompletionLabel, &t.DueAt, &schemaJSON, &t.RequestedBy, &conditionJSON, &t.ReworkCount, &t.ReworkNote, &t.TenantID,
			&t.ModelID, &t.ModelName, &t.ApplicationID); err != nil {
			return nil, err
		}
		if t.StepType == "condition" && len(conditionJSON) > 0 {
			t.Condition = json.RawMessage(conditionJSON)
		}
		_ = json.Unmarshal(ctxJSON, &t.Context)
		t.Context = h.redactHiddenContext(ctx, a.UserID, schemaJSON, t.Context)
		t.ContextDisplay = h.contextDisplay(ctx, schemaJSON, t.Context)
		result = append(result, t)
	}
	return result, rows.Err()
}

type completeTaskReq struct {
	Decision string `json:"decision"`
	Comment  string `json:"comment"`
}

func (h *handler) taskAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	// Parse /api/tasks/{stepId}/complete
	tail := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	parts := strings.SplitN(tail, "/", 2)
	if len(parts) != 2 || parts[1] != "complete" {
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
		return
	}
	stepID := parts[0]

	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// The inbox lists a step for the person's own account in each home
	// (homesOf). A platform admin or builder is resolved as their stand-in
	// in a tenant, which is no assignee of anything there; their own
	// account in that tenant, when they have one, decides the step, as it
	// listed it. It grants nothing beyond what that account holds.
	if a.onControl {
		if own, err := h.actorByKeycloakSub(ctx, h.subjectOf(r)); err == nil {
			a = own
		}
	}

	var req completeTaskReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}

	// Look up instance ID, revision_id, and verify the user has an eligible role for this step.
	var instanceID, taskRevisionID, taskStepDefID string
	var instCtxJSON []byte
	if err := h.db.QueryRow(ctx,
		`SELECT ws.instance_id::text, ws.step_def_id, wi.context FROM workflow.workflow_step ws JOIN workflow.workflow_instance wi ON wi.id = ws.instance_id WHERE ws.id=$1::uuid`,
		stepID,
	).Scan(&instanceID, &taskStepDefID, &instCtxJSON); err != nil {
		jsonErr(w, fmt.Errorf("step not found"), http.StatusNotFound)
		return
	}

	// The inbox's boundary (taskAssigneeSQL) holds for deciding a step as
	// well: a role held in another workspace or tenant must not decide it,
	// whether or not the step ever showed in this user's inbox
	// (taskAssigneeSQL, from package assignee).
	var isAssignee bool
	if err := h.db.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1
		    FROM workflow.workflow_step ws
		    JOIN workflow.workflow_instance wi ON wi.id = ws.instance_id
		    JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		    JOIN core.application app ON app.id = wd.application_id
		    LEFT JOIN core.workspace appws ON appws.id = app.workspace_id
		    CROSS JOIN LATERAL (
		        SELECT elem FROM jsonb_array_elements(COALESCE(wi.steps_snapshot, wd.steps)) AS elem
		        WHERE elem->>'id' = ws.step_def_id LIMIT 1
		    ) step_def
		    WHERE ws.id = $2::uuid AND `+taskAssigneeSQL+`
		)
	`, a.UserID, stepID).Scan(&isAssignee); err != nil || !isAssignee {
		jsonErr(w, fmt.Errorf("forbidden"), http.StatusForbidden)
		return
	}

	var instCtx map[string]string
	if json.Unmarshal(instCtxJSON, &instCtx) == nil {
		taskRevisionID = instCtx["revision_id"]
	}

	// Guard: required_comment is already surfaced to the UI as a hint
	// (tasks(), above) but was never enforced server-side — a client that
	// skips the hint (or calls this endpoint directly) could complete a
	// step with no comment regardless. Blanket requirement (not just on
	// reject), matching the UI's own existing interpretation of the flag.
	var requiresComment bool
	var stepType string
	_ = h.db.QueryRow(ctx, `
		SELECT COALESCE((step_def.elem->>'required_comment')::boolean, false),
		       COALESCE(step_def.elem->>'type', '')
		FROM workflow.workflow_step ws
		JOIN workflow.workflow_instance wi ON wi.id = ws.instance_id
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		CROSS JOIN LATERAL (
			SELECT elem FROM jsonb_array_elements(COALESCE(wi.steps_snapshot, wd.steps)) AS elem
			WHERE elem->>'id' = ws.step_def_id LIMIT 1
		) step_def
		WHERE ws.id = $1::uuid
	`, stepID).Scan(&requiresComment, &stepType)
	if requiresComment && strings.TrimSpace(req.Comment) == "" {
		jsonErr(w, fmt.Errorf("a comment is required to complete this step"), http.StatusBadRequest)
		return
	}
	// A condition step reaches a human only when the engine could not
	// evaluate it (its input is missing from the context). The human picks
	// the branch — the engine routes a condition by decision "true"/"false"
	// and any other decision routes nowhere, which used to close the
	// instance silently when the inbox's generic "Complete" button sent
	// "complete" (found by the 2026-09-13 scenario run).
	if stepType == "condition" || stepType == "4" {
		if req.Decision != "true" && req.Decision != "false" {
			jsonErr(w, fmt.Errorf("a condition step is routed by deciding \"true\" or \"false\""), http.StatusBadRequest)
			return
		}
		// Held for the model's recalculation, it decides itself when that
		// finishes; a person deciding it as well sent the run down both
		// branches (2026-11-21).
		var comment string
		_ = h.db.QueryRow(ctx, `SELECT COALESCE(comment, '') FROM workflow.workflow_step WHERE id = $1::uuid`, stepID).Scan(&comment)
		if comment == workflow.HeldConditionComment {
			jsonErr(w, fmt.Errorf("this condition is decided by the model as soon as its recalculation finishes"), http.StatusConflict)
			return
		}
	}

	// An approval in a run that decides a record's status approves the
	// record: refused, saying why, when the record could not post where it
	// would — a record posts within its creator's access, and its creator
	// may have lost write access since saving it. The approval used to go
	// through and the posting be dropped with only a log line.
	// The run's own lock (a member field naming what its record posts into)
	// does not refuse what it decides (writeguard.WithDecidingRun); the
	// status the run sets is posted under the same context.
	ctx = writeguard.WithDecidingRun(ctx, instanceID)
	if req.Decision == "approve" || req.Decision == "approved" {
		if code, msg, err := h.approvalRefusal(ctx, a, instanceID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if code != 0 {
			jsonErr(w, errors.New(msg), code)
			return
		}
	}

	// An approval that freezes values (on_approve.freeze: the forecast of the
	// coming week kept for its review) is checked before it is decided — a
	// value it could not write refuses the approval, saying why — and made
	// once it is. The values are written as the person who started the run
	// (the approver may only read them), read as the approver.
	var freeze *freezeSpec
	var freezeWriter *actor
	var freezeModel, freezeRevision string
	if req.Decision == "approve" || req.Decision == "approved" {
		spec, ferr := h.approvalFreeze(ctx, stepID, instCtx)
		if ferr != nil {
			jsonErr(w, ferr, http.StatusBadRequest)
			return
		}
		if spec != nil {
			var startedBy string
			if err := h.db.QueryRow(ctx, `
				SELECT COALESCE(NULLIF(wi.context->>'model_id', ''), rv.model_id::text, ''),
				       COALESCE(NULLIF(wi.context->>'revision_id', ''), wd.revision_id::text, ''),
				       COALESCE(wi.started_by::text, '')
				FROM workflow.workflow_instance wi
				JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
				LEFT JOIN model.revision rv ON rv.id = wd.revision_id
				WHERE wi.id = $1::uuid`, instanceID).Scan(&freezeModel, &freezeRevision, &startedBy); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			freezeWriter = a
			if startedBy != "" {
				if sa, err := h.actorByUserID(ctx, startedBy); err == nil {
					freezeWriter = sa
				}
			}
			if _, ref, err := h.freezeValues(ctx, r, freezeWriter, freezeModel, freezeRevision, *spec, true); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			} else if ref != nil {
				jsonErr(w, fmt.Errorf("this approval freezes values and one cannot be written: %s", ref.message), ref.status)
				return
			}
			freeze = spec
		}
	}

	// Complete the step and advance the instance through the workflow
	// store's route-aware engine (approve/reject branch routing,
	// notification auto-dispatch, skipping untaken branches, instance
	// close with completed/cancelled) — workflow.Store.CompleteStep, so a
	// reject can never fall through to the
	// approve branch's steps. For an approval, this also atomically runs
	// the step's declared on_approve action (fact copy + dirty-marking), if
	// any — a no-op for any step with no such config.
	if _, err := h.workflowStore(ctx).CompleteStep(ctx, stepID, a.UserID, req.Decision, req.Comment); err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "cannot complete") {
			status = http.StatusConflict
		}
		jsonErr(w, err, status)
		return
	}
	if freeze != nil {
		if values, ref, err := h.freezeValues(ctx, r, freezeWriter, freezeModel, freezeRevision, *freeze, false); err != nil || ref != nil {
			msg := ""
			if ref != nil {
				msg = ref.message
			}
			h.log.Warn().Err(err).Str("instance_id", instanceID).Str("refusal", msg).Msg("the approval's freeze was not made")
		} else {
			auditlog.Log(context.WithoutCancel(ctx), h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryDataChange, EventType: auditlog.EventCellsWritten,
				ActorUserID: freezeWriter.UserID, ResourceType: "revision", ResourceID: freezeRevision, RevisionID: freezeRevision,
				Metadata: map[string]string{"model_id": freezeModel, "cells": strconv.Itoa(len(values)), "via": "approval_freeze",
					"instance_id": instanceID, "approved_by": a.UserID},
			})
			h.keepFrozenApproval(ctx, instanceID, freezeRevision)
		}
	}

	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventTaskCompleted,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ResourceType: "workflow_step", ResourceID: stepID, RevisionID: taskRevisionID,
		// The step and the comment too: the step row is reused when a run
		// goes round again, so the audit event is each pass's lasting record
		// of who decided what and why.
		Metadata: map[string]string{"instance_id": instanceID, "step": taskStepDefID, "decision": req.Decision,
			"comment": req.Comment},
	})

	jsonOK(w, map[string]string{"status": "ok"})
}

// ── /api/notifications ────────────────────────────────────────────────────────

type notifRow struct {
	ID           string  `json:"id"`
	TemplateID   string  `json:"template_id"`
	Status       string  `json:"status"`
	TemplateVar  any     `json:"template_vars"`
	CreatedAt    string  `json:"created_at"`
	DeliveredAt  *string `json:"delivered_at,omitempty"`
	ResourceType *string `json:"resource_type,omitempty"`
	ResourceID   *string `json:"resource_id,omitempty"`
}

func (h *handler) notifications(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// Every home's notifications, each by the person's account there
	// (homesOf): one a second tenant sent — "you were added" among them —
	// was never seen.
	result := []notifRow{}
	for _, hm := range h.homesOf(ctx, r, a) {
		got, err := h.notificationsIn(tenantdb.WithScope(ctx, hm.Scope), hm.Actor)
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", hm.TenantID).Msg("notifications of one database not listed")
			continue
		}
		result = append(result, got...)
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].CreatedAt > result[j].CreatedAt })
	if len(result) > 50 {
		result = result[:50]
	}
	jsonOK(w, result)
}

// notificationsIn lists a's latest notifications in the database ctx is
// routed to.
func (h *handler) notificationsIn(ctx context.Context, a *actor) ([]notifRow, error) {
	rows, err := h.db.Query(ctx, `
		SELECT id::text, template_id, status::text, template_vars,
		       created_at::text,
		       CASE WHEN delivered_at IS NOT NULL THEN delivered_at::text END,
		       resource_type, resource_id
		FROM notification.notification
		WHERE recipient_user_id = $1::uuid AND deleted_at IS NULL
		ORDER BY created_at DESC
		LIMIT 50
	`, a.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []notifRow{}
	for rows.Next() {
		var n notifRow
		var varsJSON []byte
		if err := rows.Scan(&n.ID, &n.TemplateID, &n.Status, &varsJSON, &n.CreatedAt, &n.DeliveredAt, &n.ResourceType, &n.ResourceID); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(varsJSON, &n.TemplateVar)
		result = append(result, n)
	}
	return result, rows.Err()
}

type markReadReq struct {
	IDs []string `json:"ids"`
}

func (h *handler) markNotifRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	var req markReadReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if len(req.IDs) == 0 {
		jsonOK(w, map[string]int{"updated": 0})
		return
	}

	// Scoped to the caller's own notifications — without this, any
	// authenticated caller could mark another user's notification as read
	// by ID (guessed/enumerated/observed elsewhere). The list spans every
	// home (notifications), so each home marks its own, by the person's
	// account there.
	placeholders := make([]string, len(req.IDs))
	args := make([]any, len(req.IDs)+1)
	for i, id := range req.IDs {
		placeholders[i] = fmt.Sprintf("$%d::uuid", i+1)
		args[i] = id
	}
	var updated int64
	for _, hm := range h.homesOf(ctx, r, a) {
		args[len(req.IDs)] = hm.Actor.UserID
		tag, err := h.db.Exec(tenantdb.WithScope(ctx, hm.Scope),
			fmt.Sprintf(`UPDATE notification.notification SET status = 'read'
			             WHERE id IN (%s) AND status != 'read' AND recipient_user_id = $%d::uuid`,
				strings.Join(placeholders, ","), len(req.IDs)+1),
			args...,
		)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		updated += tag.RowsAffected()
	}
	jsonOK(w, map[string]int64{"updated": updated})
}

// deleteNotifications clears the caller's bell: DELETE
// /api/notifications/{id} one notification, DELETE /api/notifications all of
// them, not only the 50 the list shows, in every home (the list spans them),
// each by the person's account there. Another person's notification reads as
// not found. The rows stay, marked (migration 155): history and the
// access-granted notice read them, and queued mail still goes out.
func (h *handler) deleteNotifications(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	if id != "" {
		if _, err := uuid.Parse(id); err != nil {
			jsonErr(w, fmt.Errorf("notification not found"), http.StatusNotFound)
			return
		}
	}
	var deleted int64
	for _, hm := range h.homesOf(ctx, r, a) {
		tag, err := h.db.Exec(tenantdb.WithScope(ctx, hm.Scope), `
			UPDATE notification.notification SET deleted_at = now()
			WHERE recipient_user_id = $1::uuid AND deleted_at IS NULL AND ($2 = '' OR id::text = $2)`,
			hm.Actor.UserID, id)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		deleted += tag.RowsAffected()
	}
	if id != "" && deleted == 0 {
		jsonErr(w, fmt.Errorf("notification not found"), http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]int64{"deleted": deleted})
}

// ── /api/grid ─────────────────────────────────────────────────────────────────

type deptRow struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

type gridDimMember struct {
	ID             string          `json:"id"`
	Code           string          `json:"code"`
	Label          string          `json:"label"`
	PeriodStart    *string         `json:"period_start,omitempty"` // time members only: YYYY-MM-DD
	PeriodEnd      *string         `json:"period_end,omitempty"`
	TimeIndex      *int            `json:"time_index,omitempty"`  // time members only: server-owned chronological ordinal
	ParentCode     string          `json:"parent_code,omitempty"` // parent member's code; empty = root node
	ParentMemberID string          `json:"-"`                     // parent member's ID (own dimension or, when the owning dimension declares parent_dimension_id, cross-dimension); internal only, drives writeguard.ExpandHidden — the frontend uses ParentCode instead
	Readonly       bool            `json:"readonly,omitempty"`    // true = "read" access rule applied
	Properties     json.RawMessage `json:"properties,omitempty"`  // arbitrary per-member key/values (e.g. {"region":"LUX"}); consumed by property-derived dimensions (source_property below)
	// Formula marks a calculated member: computed from its siblings for every
	// metric (rollup.CalculatedMember), in no total, holding no input.
	Formula string `json:"formula,omitempty"`
}

type gridDimension struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Label is the dimension's display name ("Plan case" for plan_case),
	// shown on selectors and headers; empty: the name is shown. Formulas
	// and every API keep naming the dimension by Name.
	Label             string  `json:"label,omitempty"`
	DimensionType     string  `json:"dimension_type"`                    // "standard" | "time"
	TimeGranularity   *string `json:"time_granularity,omitempty"`        // time dimensions only
	FiscalYearStart   *int    `json:"fiscal_year_start_month,omitempty"` // time dimensions only
	DisplayLevel      *int    `json:"display_level"`                     // null=all, 0=roots, -1=leaves, n=depth n
	ParentDimensionID *string `json:"parent_dimension_id"`
	SourceDimensionID *string `json:"source_dimension_id,omitempty"` // set = this dimension's members are a grouping of SourceDimensionID's members by their properties[SourceProperty] value
	SourceProperty    *string `json:"source_property,omitempty"`
	// BusinessMaintained: users add, rename and remove this
	// dimension's members (business_members.go).
	BusinessMaintained bool `json:"business_maintained,omitempty"`
	// FormatProperty: the property whose value at a member — percentage,
	// number, currency — is the format of the cells there (migration 190).
	FormatProperty string          `json:"format_property,omitempty"`
	Members        []gridDimMember `json:"members"`
	// MembersOmitted: a grid read left this dimension's members out of
	// all_dimensions (leanAllDimensions) — MemberCount says how many it has;
	// the model-wide read (meta_only) and all_members=1 carry them all.
	MembersOmitted bool `json:"members_omitted,omitempty"`
	MemberCount    int  `json:"member_count,omitempty"`
	// TotalRule is how its members total (migration 174): "first", "last"
	// or "none"; absent, they add up. MetricRules are the metrics' own
	// rules over it, by metric id, which win (rollup.RuleCombo).
	TotalRule   string            `json:"total_rule,omitempty"`
	MetricRules map[string]string `json:"metric_rules,omitempty"`
}

// applyGridTotalRules sets each dimension's total rules from rules.
func applyGridTotalRules(dims []gridDimension, rules rollup.RevisionTotalRules) {
	for i := range dims {
		dims[i].TotalRule = rules.Dimension[dims[i].ID]
		dims[i].MetricRules = rules.Metric[dims[i].ID]
	}
}

// dimNamesOf maps each dimension's id to its name.
func dimNamesOf(dims []gridDimension) map[string]string {
	out := make(map[string]string, len(dims))
	for _, d := range dims {
		out[d.ID] = d.Name
	}
	return out
}

// gridAccessRules echoes the reader's own rules, its hidden ones left out.
type gridAccessRules struct {
	DimMembers map[string]string `json:"dim_members"` // memberID → "write"|"read"
	Metrics    map[string]string `json:"metrics"`     // metricID → "write"|"read"
}

// filterHiddenMembers drops members whose dimRules entry is "hidden" and
// marks "read" ones Readonly. Applied to both a grid's own Dimensions and to
// AllDimensions, so a rollup grid's cross-dimension aggregation (which reads
// AllDimensions, not Dimensions) can never see a member the caller can't.
func filterHiddenMembers(members []gridDimMember, dimRules map[string]string) []gridDimMember {
	if len(dimRules) == 0 {
		return members
	}
	kept := members[:0]
	for _, m := range members {
		switch dimRules[m.ID] {
		case "hidden":
			// skip
		case "read":
			m.Readonly = true
			kept = append(kept, m)
		default:
			kept = append(kept, m)
		}
	}
	return kept
}

// hiddenCodesByDim converts member-ID-keyed dimRules ("hidden" entries only)
// into a dimensionID -> hidden-code-set map, scanning the full (unfiltered)
// dimension list. Must run before filterHiddenMembers removes the very rows
// this needs to read.
func hiddenCodesByDim(allDims []gridDimension, dimRules map[string]string) map[string]map[string]bool {
	if len(dimRules) == 0 {
		return nil
	}
	out := map[string]map[string]bool{}
	for _, d := range allDims {
		for _, m := range d.Members {
			if dimRules[m.ID] != "hidden" {
				continue
			}
			if out[d.ID] == nil {
				out[d.ID] = map[string]bool{}
			}
			out[d.ID][m.Code] = true
		}
	}
	return out
}

// factRowHidden reports whether a fact's dim_members map (dimensionID ->
// member code) touches any dimension member the caller has hidden access to.
func factRowHidden(dm map[string]string, hidden map[string]map[string]bool) bool {
	if len(hidden) == 0 {
		return false
	}
	for dimID, code := range dm {
		if hidden[dimID][code] {
			return true
		}
	}
	return false
}

// toRollupDims converts allDims (already hidden-member-filtered) into the
// map[string]*rollup.Dimension shape rollup.Resolve/rollup.LeafCombos need.
// Pure, in-memory — chart.go and calculation.Store each already load this
// shape directly from the DB; grid() builds its own richer []gridDimension
// shape for its JSON response regardless, so converting avoids a fourth
// near-duplicate query.
func toRollupDims(allDims []gridDimension) map[string]*rollup.Dimension {
	out := make(map[string]*rollup.Dimension, len(allDims))
	for _, d := range allDims {
		rd := &rollup.Dimension{ID: d.ID, IsTime: d.DimensionType == "time", TotalRule: d.TotalRule, MetricRules: d.MetricRules}
		if d.TimeGranularity != nil {
			rd.TimeGranularity = *d.TimeGranularity
		}
		if d.FiscalYearStart != nil {
			rd.FiscalYearStartMonth = *d.FiscalYearStart
		}
		if d.ParentDimensionID != nil {
			rd.ParentDimensionID = *d.ParentDimensionID
		}
		if d.SourceDimensionID != nil {
			rd.SourceDimensionID = *d.SourceDimensionID
		}
		if d.SourceProperty != nil {
			rd.SourceProperty = *d.SourceProperty
		}
		rd.Members = make([]rollup.Member, 0, len(d.Members))
		for _, m := range d.Members {
			if m.Formula != "" {
				rd.Calculated = append(rd.Calculated, rollup.CalculatedMember{Code: m.Code, Formula: m.Formula})
				continue
			}
			props := rollup.DecodedProperties(m.Properties)
			rm := rollup.Member{ID: m.ID, Code: m.Code, ParentCode: m.ParentCode, Properties: props, TimeIndex: -1}
			if m.TimeIndex != nil {
				rm.TimeIndex = *m.TimeIndex
			}
			rd.Members = append(rd.Members, rm)
		}
		out[d.ID] = rd
	}
	return out
}

type gridResponse struct {
	RevisionID string `json:"revision_id"`
	// PercentFractions: the model holds percentages as fractions (0.25 is
	// 25%, migration 208) — a cell a member formats as a percentage is shown
	// and taken ×100 too.
	PercentFractions bool               `json:"percent_fractions,omitempty"`
	Metrics          []metricRow        `json:"metrics"`
	AllMetrics       []metricRow        `json:"all_metrics"`    // every metric in the revision, regardless of grid membership — lets formulas reference metrics outside this grid
	Dimensions       []gridDimension    `json:"dimensions"`     // all configured dims, ordered
	AllDimensions    []gridDimension    `json:"all_dimensions"` // every dimension in the revision, regardless of grid — lets cross-dimension formula refs resolve hierarchy/members outside this grid
	Departments      []deptRow          `json:"departments"`    // = first dim members (compat)
	Cells            map[string]float64 `json:"cells"`          // "metricId:code1[:code2...]" composite key, keyed per each metric's OWN grid dims
	// Texts holds the text metrics' cells, keyed as cells (a dimensionless
	// one by its bare ID). Omitted when empty.
	Texts map[string]string `json:"texts,omitempty"`
	// PostedFrom maps each metric a table of records posts into to that
	// table: its cells take no typed value (writeguard.PostedReason).
	// Omitted when empty.
	PostedFrom map[string]string  `json:"posted_from,omitempty"`
	Totals     map[string]float64 `json:"totals"` // "metricId" -> aggregate
	// Withheld lists the calculated values withheld from this caller
	// (contract C7): cell keys in the cells format, and bare metric IDs for
	// totals. Such a value exists but reads a member the caller cannot see;
	// it is absent from cells/totals, and a client must never rebuild a
	// parent from children when one of them is withheld. Omitted when empty.
	Withheld    []string        `json:"withheld,omitempty"`
	AccessRules gridAccessRules `json:"access_rules"`
	// WorkflowLocks are the workflow locks in force over the grid's input
	// metrics, for the grid to draw those cells read-only: a business user
	// learned a region was locked only by a refused save (2026-10-25).
	WorkflowLocks      []writeguard.LockScope `json:"workflow_locks,omitempty"`
	RollupSourceGridID *string                `json:"rollup_source_grid_id,omitempty"` // set = this grid mirrors another grid's metrics via cross-dimension rollup; its cells are read-only
	// RecalcPending: a write answered before its dependents were
	// recalculated and that pass has not landed — the calculated cells are
	// about to change (recalc_state.go).
	RecalcPending bool `json:"recalc_pending,omitempty"`
	// DimensionsWithoutMembers are the grid's dimensions that have no member
	// yet, which Dimensions leaves out: the grid shows no rows along them
	// until members are added, and says so. No member is made for them. A
	// review of the AI build read a grid of three dimensions as one of one
	// (2026-11-08). Omitted when every dimension has members.
	DimensionsWithoutMembers []emptyGridDimension `json:"dimensions_without_members,omitempty"`
}

// gridTotalsResponse is a totals_only read with fields=totals: the fields of
// gridResponse a KPI tile polls, the other required ones empty.
type gridTotalsResponse struct {
	RevisionID    string             `json:"revision_id"`
	Metrics       []metricRow        `json:"metrics"`
	Dimensions    []gridDimension    `json:"dimensions"`
	Departments   []deptRow          `json:"departments"`
	Cells         map[string]float64 `json:"cells"`
	Totals        map[string]float64 `json:"totals"`
	Texts         map[string]string  `json:"texts,omitempty"`
	Withheld      []string           `json:"withheld,omitempty"`
	RecalcPending bool               `json:"recalc_pending,omitempty"`
}

// keepAskedMetrics narrows a grid's metrics to the comma-separated ids
// asked, in the grid's order. None asked, or none of the grid's: all of them,
// as the widget then shows all (pickMetrics in the console).
func keepAskedMetrics(metrics []metricRow, asked string) []metricRow {
	want := map[string]bool{}
	for _, id := range strings.Split(asked, ",") {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return metrics
	}
	kept := make([]metricRow, 0, len(want))
	for _, m := range metrics {
		if want[m.ID] {
			kept = append(kept, m)
		}
	}
	if len(kept) == 0 {
		return metrics
	}
	return kept
}

// gridCellsResponse is a grid read with fields=cells: the fields of
// gridResponse a grid widget takes from its cells read (PlanningGrid), the
// other required ones empty.
type gridCellsResponse struct {
	RevisionID    string             `json:"revision_id"`
	Metrics       []metricRow        `json:"metrics"`
	Dimensions    []gridDimension    `json:"dimensions"`
	Departments   []deptRow          `json:"departments"`
	Cells         map[string]float64 `json:"cells"`
	Texts         map[string]string  `json:"texts,omitempty"`
	PostedFrom    map[string]string  `json:"posted_from,omitempty"`
	Totals        map[string]float64 `json:"totals"`
	Withheld      []string           `json:"withheld,omitempty"`
	RecalcPending bool               `json:"recalc_pending,omitempty"`
	// Collapsed: the context dimensions the read added up at their selected
	// member (collapse=), each with the sum metrics whose cells under it
	// became one cell at it.
	Collapsed map[string]collapsedDim `json:"collapsed,omitempty"`
}

// emptyGridDimension is a grid dimension with no member: its name, display
// name, and the table whose records are its members, when one keeps it.
type emptyGridDimension struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Label    string `json:"label,omitempty"`
	KeptBy   string `json:"kept_by,omitempty"`
	Guidance string `json:"guidance"`
}

// gridDimensionsWithoutMembers lists gridDefID's dimensions that have no
// member, with what to do about each.
func gridDimensionsWithoutMembers(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, gridDefID string) []emptyGridDimension {
	rows, err := q.Query(ctx, `
		SELECT d.id::text, d.name, COALESCE(d.label, ''),
		       COALESCE((SELECT COALESCE(NULLIF(btrim(f.label), ''), f.name) FROM model.form_def f WHERE f.keeps_dimension_id = d.id LIMIT 1), '')
		FROM model.grid_dimension gd JOIN model.dimension_def d ON d.id = gd.dimension_id
		WHERE gd.grid_id = $1::uuid
		  AND NOT EXISTS (SELECT 1 FROM model.dimension_member m WHERE m.dimension_id = d.id)
		ORDER BY d.name`, gridDefID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []emptyGridDimension
	for rows.Next() {
		var e emptyGridDimension
		if rows.Scan(&e.ID, &e.Name, &e.Label, &e.KeptBy) != nil {
			continue
		}
		shown := e.Label
		if shown == "" {
			shown = e.Name
		}
		e.Guidance = shown + " has no members yet: add members first — the grid shows no rows along it until it has some"
		if e.KeptBy != "" {
			e.Guidance = shown + " has no members yet: its members are the records of the table " + e.KeptBy + " — they appear as records are added"
		}
		out = append(out, e)
	}
	return out
}

func (h *handler) grid(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	gridDefID := r.URL.Query().Get("grid_def_id")

	// The caller first, as every other route: an unauthenticated read
	// answered 500 (and 401 only for a grid that exists, telling the two
	// apart).
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	// ── resolve model ID ─────────────────────────────────────────────────────
	var modelID string
	if gridDefID != "" {
		if uuid.Validate(gridDefID) != nil {
			jsonErr(w, fmt.Errorf("grid not found"), http.StatusNotFound)
			return
		}
		if err := h.db.QueryRow(ctx,
			`SELECT model_id::text FROM model.grid_def WHERE id=$1::uuid`, gridDefID,
		).Scan(&modelID); errors.Is(err, pgx.ErrNoRows) {
			jsonErr(w, fmt.Errorf("grid not found"), http.StatusNotFound)
			return
		} else if err != nil {
			jsonErr(w, fmt.Errorf("resolve grid def: %w", err), http.StatusInternalServerError)
			return
		}
	} else {
		var mErr error
		modelID, mErr = h.resolveDemoModelID(ctx, r)
		if mErr != nil {
			jsonAccessErr(w, mErr, "resolve model")
			return
		}
	}
	canAccessModel, err := h.actorCanAccessModel(ctx, act, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !canAccessModel {
		jsonErr(w, fmt.Errorf("forbidden: model is outside your access scope"), http.StatusForbidden)
		return
	}
	// A poll of a read whose definitions, code, reader and request are as
	// they were, and whose values and results changed nowhere it reads, is
	// answered 304 at once: no turn, no work (grid_change_scope.go).
	answeredUnchanged, tagHash := h.gridUnchanged(w, r, act, modelID)
	if answeredUnchanged {
		return
	}
	// Every read but metadata takes a turn of its tenant's (heavyTurn): a
	// full read holds the grid's cells in memory, and a totals or scoped
	// read (a dashboard's KPIs) works the calculated metrics out at the
	// scope — 39 at once of one tenant's took a gateway's processors from
	// every other tenant (2026-11-18). A tenant's reads beyond its share
	// wait behind its own, never behind another tenant's.
	if r.URL.Query().Get("meta_only") != "1" {
		turnCtx, release, slotErr := h.heavyTurn(ctx, act)
		if slotErr != nil {
			jsonErr(w, fmt.Errorf("the read was cancelled while waiting its turn"), http.StatusServiceUnavailable)
			return
		}
		defer release()
		ctx = turnCtx
		r = r.WithContext(ctx)
	}
	// The whole-revision aggregates a read asks for (each metric's total, a
	// slice, a metric's stored values, the input totals) are answered once
	// per data generation for every read of the model: a dashboard's widgets
	// asked the database the same questions each (calculation/readmemo.go).
	ctx = h.withReadGeneration(ctx, modelID)
	r = r.WithContext(ctx)

	// ── resolve revision ─────────────────────────────────────────────────────
	revisionID, _, err := h.businessRevisionCtx(ctx, r, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, err) {
		return
	}
	if err != nil {
		jsonErr(w, fmt.Errorf("no revision: %w", err), http.StatusInternalServerError)
		return
	}

	// ── redirect stale grid_def to viewer's revision ──────────────────────────
	// Dashboard widgets store a fixed grid_def_id that may have been created for
	// an older revision. When the viewer's revision differs, find the same-named
	// grid_def in the viewer's revision so they always see the current config.
	if gridDefID != "" {
		var gridRevision string
		_ = h.db.QueryRow(ctx,
			`SELECT COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`, gridDefID,
		).Scan(&gridRevision)
		if gridRevision != "" && gridRevision != revisionID {
			redirected := false
			var gridName string
			if err2 := h.db.QueryRow(ctx,
				`SELECT name FROM model.grid_def WHERE id=$1::uuid`, gridDefID,
			).Scan(&gridName); err2 == nil {
				var altID string
				if err3 := h.db.QueryRow(ctx,
					`SELECT id::text FROM model.grid_def WHERE model_id=$1::uuid AND name=$2 AND revision_id=$3::uuid`,
					modelID, gridName, revisionID,
				).Scan(&altID); err3 == nil {
					gridDefID, redirected = altID, true
				}
			}
			// No counterpart in the revision read: the grid's own layout
			// would be read through it, and a revision other than the open
			// one is its builders' (revision_access.go).
			if !redirected && !h.revisionOpen(ctx, act, modelID, gridRevision) {
				jsonErr(w, fmt.Errorf("grid not found"), http.StatusNotFound)
				return
			}
		}
	}

	// ── all dimensions (ordered) with their members ──────────────────────────
	// Revision scoping is not optional here: without it every revision's
	// copy of every dimension shipped in one response — 27 entries with
	// five same-named geographies — and the hidden-member filter only
	// touches the ACTIVE revision's rows, so a user restricted to Canada
	// was served the stale copies' UK/DE/US members intact (found live
	// via a restricted user's own payload). NULL revision_id rows are
	// pre-revision legacy and stay visible. Dimensions order by name
	// alone, the grid-definition branch's rule: no name is special.
	dims, err := h.gridDims(ctx, modelID, revisionID, gridDefID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	// ── all_dimensions: every dimension in the revision, regardless of grid ──
	// Needed so cross-dimension formula references (e.g. a Department metric
	// referencing a Cabinet metric) can resolve the referenced dimension's
	// members and parent_dimension_id even when it isn't configured on this grid.
	var allDims []gridDimension
	if gridDefID != "" {
		var adErr error
		if allDims, adErr = h.gridDims(ctx, modelID, revisionID, ""); adErr != nil {
			jsonErr(w, adErr, http.StatusInternalServerError)
			return
		}
	} else {
		allDims = dims
	}
	// How each dimension's members total (migration 174): the totals below
	// and the console's own follow them.
	totalRules, trErr := h.keptTotalRules(ctx, modelID, revisionID)
	if trErr != nil {
		jsonErr(w, trErr, http.StatusInternalServerError)
		return
	}
	applyGridTotalRules(dims, totalRules)
	applyGridTotalRules(allDims, totalRules)

	// ── access rules for the requesting user ─────────────────────────────────
	// Resolved once (act, above) and applied to every representation of the
	// data below — dims/allDims member lists, cells, totals — so a caller
	// with a hidden dimension_member rule can never observe that member or
	// its facts through any path (direct grid, rollup grid, or a metric
	// total), matching the write-side check cells() already applies.
	// Fails CLOSED: a caller whose rules cannot be read is never served as
	// if it had none (it used to be, silently: an unreadable rule set meant
	// an unrestricted grid).
	dimRules, metricRules, err := loadUserAccessRules(ctx, h.db, act.UserID, revisionID)
	if err != nil {
		jsonErr(w, fmt.Errorf("load access rules: %w", err), http.StatusInternalServerError)
		return
	}
	// Cascade hidden-member rules down the dimension hierarchy: a rule set
	// directly on a cost_centers member must also hide every employees
	// member that rolls up to it (walking parent_member_id, which crosses
	// dimensions in one hop exactly like writeguard.AncestorChain), not just
	// the exact member_id the rule names. allDims — not dims — is the source
	// here because it's the full, unfiltered member universe regardless of
	// what this specific grid is dimensioned by. Expands dimRules in place
	// (most-restrictive-wins: a cascaded "hidden" overrides a member's own
	// direct "read") so hiddenCodesByDim/filterHiddenMembers below, and the
	// access_rules echoed in the response, need no changes of their own.
	{
		edges := make([]writeguard.MemberEdge, 0, len(allDims)*4)
		for _, d := range allDims {
			for _, m := range d.Members {
				edges = append(edges, writeguard.MemberEdge{ID: m.ID, ParentID: m.ParentMemberID, DimID: d.ID})
			}
		}
		writeguard.Cascade(edges, dimRules)
	}
	// ── context scoping ────────────────────────────────────────────────────
	// Optional `scope` param (URL-encoded JSON {dimensionID: memberCode}) is
	// the caller's pinned context — the dashboard's fixed selectors. When
	// present, the cell/calc queries below return ONLY the slice at that
	// context instead of the whole model, so a 500-product grid pinned to a
	// period+geography returns ~its row dimension's worth of cells rather
	// than the full 121k-cell cross-product (the whole-model read was ~9s;
	// scoped is sub-second).
	//
	// A pinned member is expanded to its SUBTREE codes, not matched exactly:
	// pinning a rollup node (period=FY26) must still return the leaf facts
	// (Q1..Q4) so input-metric rollups compute, plus that node's own calc
	// rollup rows. Built from the member tree already loaded above.
	var scopeConds []string
	var scopeArgs []any
	var scopePinned map[string]string            // dimID -> pinned code, for context-total lookup below
	var scopeSubtrees map[string]map[string]bool // dimID -> pinned member's subtree codes
	if rawScope := r.URL.Query().Get("scope"); rawScope != "" {
		var pinned map[string]string
		if json.Unmarshal([]byte(rawScope), &pinned) == nil && len(pinned) > 0 {
			scopePinned = map[string]string{}
			// children map per dim: parentCode -> []childCode, from allDims.
			for _, d := range allDims {
				code, ok := pinned[d.ID]
				if !ok || code == "" {
					continue
				}
				childrenOf := map[string][]string{}
				for _, m := range d.Members {
					if m.ParentCode != "" {
						childrenOf[m.ParentCode] = append(childrenOf[m.ParentCode], m.Code)
					}
				}
				// BFS the subtree rooted at the pinned code.
				subtree := []string{}
				seen := map[string]bool{}
				queue := []string{code}
				for len(queue) > 0 {
					c := queue[0]
					queue = queue[1:]
					if seen[c] {
						continue
					}
					seen[c] = true
					subtree = append(subtree, c)
					queue = append(queue, childrenOf[c]...)
				}
				// A pin whose subtree covers EVERY member (the dimension's sole
				// universal root, e.g. WORLD / ALL_PROD) constrains nothing —
				// drop it. This collapses a dashboard's "one selector drilled,
				// the rest on All" into the minimal real scope: all-roots →
				// unscoped fast path, one drill → a one-dimension slice. A dim
				// with several top-level members (DEPT_A, DEPT_B — each its own
				// root) never triggers this: one member's subtree ≠ all.
				if len(subtree) == len(d.Members) {
					continue
				}
				scopePinned[d.ID] = code
				if scopeSubtrees == nil {
					scopeSubtrees = map[string]map[string]bool{}
				}
				scopeSubtrees[d.ID] = seen
				// A pin reaches DOWN the cross-dimension hierarchy too: the
				// facts of a metric dimensioned by department, whose members
				// roll up into region (parent_dimension_id), carry no region
				// key at all — pinning region=APAC has to admit the facts of
				// the departments under APAC, or a regional total computes
				// from nothing (found live: "Regional Total Cost $0" on the
				// Regional Expense Planning demo). The same rule
				// rollup.descendantsInChain applies: level by level, a child
				// dimension's members whose parent code is in the level
				// above. Each dimension reached gets its own alternative in
				// the fact filter and its own subtree for the combo trim.
				alternatives := []string{}
				var altDims []string // this pin's dimension and the child dimensions it reaches
				addAlt := func(dimID string, codes []string) {
					altDims = append(altDims, dimID)
					scopeArgs = append(scopeArgs, dimID, codes)
					n := len(scopeArgs)
					// $2+n-1 = dimID, $2+n = codes (args after modelID=$1,
					// revisionID=$2; scope args begin at $3).
					alternatives = append(alternatives,
						fmt.Sprintf("(dim_members ? $%d AND dim_members->>$%d = ANY($%d))", 2+n-1, 2+n-1, 2+n))
				}
				addAlt(d.ID, subtree)
				frontier := map[string]map[string]bool{d.ID: seen}
				for len(frontier) > 0 {
					next := map[string]map[string]bool{}
					for _, child := range allDims {
						if child.ParentDimensionID == nil {
							continue
						}
						parentCodes, ok := frontier[*child.ParentDimensionID]
						if !ok {
							continue
						}
						codes := map[string]bool{}
						list := []string{}
						for _, m := range child.Members {
							if m.ParentCode != "" && parentCodes[m.ParentCode] {
								codes[m.Code] = true
								list = append(list, m.Code)
							}
						}
						if _, done := scopeSubtrees[child.ID]; done {
							continue // a dimension is reached once (the dimension graph is a tree)
						}
						scopeSubtrees[child.ID] = codes
						addAlt(child.ID, list)
						next[child.ID] = codes
					}
					frontier = next
				}
				// A fact carrying none of these dimensions belongs to a metric
				// not dimensioned by them (an input a line reads across a
				// Scenario it lacks): the same at every member, so the pin
				// leaves it in. Dropped, a line reading it under the pin read
				// nothing (IF(scenario = "RF", rev_rf, rev_ly) was 0 at LY).
				scopeArgs = append(scopeArgs, altDims)
				alternatives = append(alternatives, fmt.Sprintf("NOT (dim_members ?| $%d::text[])", 2+len(scopeArgs)))
				scopeConds = append(scopeConds, "("+strings.Join(alternatives, " OR ")+")")
			}
		}
	}
	scopeSQL := ""
	if len(scopeConds) > 0 {
		scopeSQL = " AND " + strings.Join(scopeConds, " AND ")
	}

	// Must run before filterHiddenMembers below removes the rows it reads.
	hiddenByDim := hiddenCodesByDim(allDims, dimRules)
	// A scoped read (hidden members or a pin) serves persisted calculated
	// rows and evaluates member metadata against the UNFILTERED dimensions
	// (contracts C1, C7): a member's property, and whether a criterion
	// matches a hidden member, do not change with who is looking. The
	// filter below compacts the member slices in place, so the copy is
	// taken here — toRollupDims builds fresh structures.
	var unfilteredDims map[string]*rollup.Dimension
	if len(hiddenByDim) > 0 || len(scopePinned) > 0 {
		unfilteredDims = toRollupDims(allDims)
	}
	for i := range dims {
		dims[i].Members = filterHiddenMembers(dims[i].Members, dimRules)
	}
	if gridDefID != "" { // else allDims aliases dims, already filtered above
		for i := range allDims {
			allDims[i].Members = filterHiddenMembers(allDims[i].Members, dimRules)
		}
	}

	// backward compat: departments = first dim members (leaf members only)
	var depts []deptRow
	if len(dims) > 0 {
		for _, m := range dims[0].Members {
			if m.ParentCode == "" { // include root nodes (leaves + top-level agg nodes)
				depts = append(depts, deptRow{Code: m.Code, Label: m.Label})
			}
		}
		if len(depts) == 0 { // fallback: include all
			for _, m := range dims[0].Members {
				depts = append(depts, deptRow{Code: m.Code, Label: m.Label})
			}
		}
	}

	// ── metrics ──────────────────────────────────────────────────────────────
	// A grid with no grid_metric rows of its own can mirror another grid's
	// metrics (rollup_source_grid_id), rendering them via cross-dimension
	// rollup against its own dims instead of direct fact lookups — see
	// resolveCrossDimensionValue in BusinessConsole.tsx. Only the metrics
	// *list* comes from the source grid; dims/cells/access rules below all
	// stay scoped to the grid actually requested.
	metricsGridID := gridDefID
	var rollupSourceGridID *string
	if gridDefID != "" {
		if err := h.db.QueryRow(ctx,
			`SELECT rollup_source_grid_id::text FROM model.grid_def WHERE id=$1::uuid`, gridDefID,
		).Scan(&rollupSourceGridID); err == nil && rollupSourceGridID != nil {
			metricsGridID = *rollupSourceGridID
		}
	}

	metricsOf := ""
	if gridDefID != "" {
		metricsOf = metricsGridID
	}
	metrics, err := h.gridMetricRows(ctx, modelID, revisionID, metricsOf)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	// Each metric's OWN grid's dimension IDs (ordered like `dims` above), so the
	// frontend can build that metric's native cell key instead of assuming the
	// current grid's dims — this is what makes cross-grid/cross-dimension
	// formula references resolvable rather than falling back to a broadcast total.
	// Computed unconditionally: the `cells` map below is keyed per-metric using
	// this, regardless of whether the current request itself targets a specific grid.
	metricDims, mdErr := h.gridMetricDims(ctx, modelID, revisionID)
	if mdErr != nil {
		jsonErr(w, mdErr, http.StatusInternalServerError)
		return
	}

	// ── all_metrics: every metric in the revision, regardless of grid ────────
	// Calculated metrics may reference metrics assigned to a different grid;
	// the frontend formula evaluator needs the full universe to resolve them.
	var allMetrics []metricRow
	if gridDefID != "" {
		var aErr error
		if allMetrics, aErr = h.gridMetricRows(ctx, modelID, revisionID, ""); aErr != nil {
			jsonErr(w, aErr, http.StatusInternalServerError)
			return
		}
		for i := range allMetrics {
			allMetrics[i].DimensionIDs = metricDims[allMetrics[i].ID]
		}
	} else {
		// Whole-model call (no grid_def_id) — `metrics` wasn't run through the
		// mr.DimensionIDs assignment above (that only happens in the gridDefID
		// branch), so without this, every all_metrics entry silently has a nil
		// DimensionIDs here even though metricDims has the real data — bit the
		// KPI dimension-scope picker, which reads all_metrics from exactly
		// this call shape (MetricKpiWidget fetches with no grid_def_id).
		allMetrics = make([]metricRow, len(metrics))
		for i, mr := range metrics {
			mr.DimensionIDs = metricDims[mr.ID]
			allMetrics[i] = mr
			// The `metrics` array itself carried nil dimension_ids on this
			// call shape, breaking any client that binds metrics to
			// dimensions from `metrics` rather than `all_metrics`.
			metrics[i].DimensionIDs = metricDims[mr.ID]
		}
	}

	// ── apply metric rules to metrics AND all_metrics ─────────────────────────
	// Must run before the cells/totals computation below: all_metrics feeds
	// scopeCalcCells' dependency resolution, and a metric_kpi widget reads
	// its value straight from all_metrics/totals — a "hidden" metric
	// surviving in either would leak its real value the same way an
	// un-filtered hidden dimension member would. Applying only to the old
	// end-of-function `metrics` list (kept below for compatibility, though
	// it's now redundant with this) left all_metrics, cells, and totals
	// completely unfiltered by metric-level rules.
	applyMetricRules := func(list []metricRow) []metricRow {
		if len(metricRules) == 0 {
			return list
		}
		kept := make([]metricRow, 0, len(list))
		for _, m := range list {
			switch metricRules[m.ID] {
			case "hidden":
				// omit entirely
			case "read":
				m.Readonly = true
				kept = append(kept, m)
			default:
				kept = append(kept, m)
			}
		}
		return kept
	}
	// The read sets of served metrics follow every metric a formula reads,
	// hidden metrics included (a read reaches them whatever the caller may
	// see), so the whole revision is kept for them.
	revisionMetrics := allMetrics
	metrics = applyMetricRules(metrics)
	allMetrics = applyMetricRules(allMetrics)
	// metric_ids with fields=cells: a grid widget showing some of its grid's
	// metrics (widget_props.metric_ids) reads and is answered those alone.
	// A portfolio grid of 13 metrics shown for one worked out 445,200 cells
	// to draw 70 (2026-11-28). Only with fields=cells, whose answer carries
	// no metadata: a read that describes the grid still lists all of it.
	if gridDefID != "" && r.URL.Query().Get("fields") == "cells" && r.URL.Query().Get("meta_only") != "1" &&
		r.URL.Query().Get("totals_only") != "1" {
		metrics = keepAskedMetrics(metrics, r.URL.Query().Get("metric_ids"))
	}

	// ── cell values + is_input totals: single scoped pass ─────────────────────
	// Fetch every fact in the revision (scalar and per-member alike) and, for
	// each row not touching a hidden member (factRowHidden), build BOTH the
	// composite-key `cells` map (using that metric's OWN grid dims, not the
	// current request's `dims` — lets a cross-grid formula reference resolve
	// real per-member values instead of a flat broadcast) AND accumulate
	// `totals` for is_input metrics. One pass, one source of truth: a fact
	// row a hidden-member caller can't see contributes to neither.
	cells := make(map[string]float64)
	var texts map[string]string // text metrics' cells (text_cells.go)
	// The metrics a table of records posts into, each with its table
	// (posted_cells.go): their cells take no typed value.
	var postedFrom map[string]string
	totals := make(map[string]float64)
	var withheld []string // calculated values withheld from this caller (contract C7)
	// meta_only skips ALL cell/calc work — the client fetches dimensions and
	// metrics first (cheap) to learn the context selectors, then makes a
	// scoped cells request. Splitting the one expensive whole-model read
	// into meta + scoped-slice is what keeps a 500-member grid sub-second.
	metaOnly := r.URL.Query().Get("meta_only") == "1"
	// totals_only returns per-metric totals but no per-combo cells — what a
	// KPI needs. Serializing/transferring tens of thousands of cells is the
	// dominant cost of a whole-model read on a large model. When the caller
	// is also unscoped with no hidden members (fastTotals), the DB work
	// collapses too: per-metric input SUMs and only the '{}' calc rows,
	// instead of the whole per-combo lattice.
	totalsOnly := r.URL.Query().Get("totals_only") == "1"
	fastTotals := !metaOnly && totalsOnly && len(scopePinned) == 0 && len(hiddenByDim) == 0
	// members: a grid following the dashboard's selection names the members
	// it shows on a followed axis ({"<dimension id>": [codes]}). A read served
	// from stored rows alone — a grid's, unscoped, nothing hidden from the
	// reader, no calculated member on that dimension — reads only the rows
	// naming those members on it (or not dimensioned by it); its cells are
	// the same, the others are not read. A project's activity grid read every
	// activity of the portfolio, ~18,000 cells, and showed eleven
	// (2026-11-27). memberSQL/memberArgs narrow the calculated read below.
	// A pinned (scoped) read narrows only the calculated metrics it serves as
	// stored (readAmong, loadServedReads): what it works out reads its inputs
	// whole.
	var memberSQL string
	var memberArgs []any
	var readAmong map[string][]string
	var narrowed map[string][]string // the members memberSQL reads, by dimension (gridChangeScope)
	// A pinned read's metrics served as stored, for gridChangeScope.
	servedPath, servedIDs := false, map[string]bool{}
	if raw := r.URL.Query().Get("members"); raw != "" && gridDefID != "" && !metaOnly && !totalsOnly && len(hiddenByDim) == 0 {
		var asked map[string][]string
		if json.Unmarshal([]byte(raw), &asked) == nil {
			for _, d := range dims {
				codes := asked[d.ID]
				if len(codes) == 0 || len(codes) > maxReadMembers || hasCalculatedMember(d.Members) {
					continue
				}
				if _, pinned := scopePinned[d.ID]; pinned {
					continue
				}
				if len(scopePinned) > 0 {
					if readAmong == nil {
						readAmong = map[string][]string{}
					}
					readAmong[d.ID] = codes
					continue
				}
				scopeArgs = append(scopeArgs, d.ID, codes) // the input reads: $3 on
				n := 2 + len(scopeArgs)
				scopeSQL += fmt.Sprintf(" AND (NOT (dim_members ? $%d) OR dim_members->>$%d = ANY($%d))", n-1, n-1, n)
				memberArgs = append(memberArgs, d.ID, codes) // the calculated read: $4 on ($3 its metrics)
				if narrowed == nil {
					narrowed = map[string][]string{}
				}
				narrowed[d.ID] = codes
				k := 3 + len(memberArgs)
				memberSQL += fmt.Sprintf(" AND (NOT (dim_members ? $%d) OR dim_members->>$%d = ANY($%d))", k-1, k-1, k)
			}
		}
	}
	// metric_ids (with totals_only, a model-wide read): the metrics a KPI
	// tile shows. The answer carries their totals alone, and a scoped read
	// works out only them and what they read. Absent: every metric.
	var askedMetrics []string
	if totalsOnly && gridDefID == "" {
		for _, id := range strings.Split(r.URL.Query().Get("metric_ids"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				askedMetrics = append(askedMetrics, id)
			}
		}
	}

	// Single-dimension slice fast path: a totals_only read pinning EXACTLY one
	// dimension (no hidden members) can serve each calc metric's total from a
	// precomputed slice row instead of re-resolving the slice.
	//
	// Coverage is PARTIAL by design. Per metric:
	//   - has a slice row → served from it;
	//   - dimensionless → served its '{}' scalar (a pin can't change it);
	//   - not dimensioned by the pin, whole-model total zero → skipped (a sum
	//     of non-negative parts is zero only when every part is — the Test
	//     model's `sales`);
	//   - dimensioned by the pin but NO slice row → OMITTED from totals. The
	//     scheduler deliberately writes no row where the formula can't
	//     evaluate (no data at the slice), and "absent" is the platform's
	//     no-false-numbers answer — the KPI renders "—". This used to force
	//     the ENTIRE read onto the multi-second recompute for every
	//     sparse-data pin (a product item with facts in only some cells).
	// The one remaining full-fallback trigger: a metric not dimensioned by
	// the pin with a NON-zero total — a pin on a dimension related to its own
	// reaches it through its inputs, and only the scoped read tells that from
	// a pin that leaves it as it is (readsAcrossScope).
	sliceFast := false
	var sliceVals map[string]float64
	if totalsOnly && len(scopePinned) == 1 && len(hiddenByDim) == 0 {
		var pinnedDim string
		for d := range scopePinned {
			pinnedDim = d
		}
		store := calculation.NewStore(h.db.For(ctx))
		sj, _ := json.Marshal(scopePinned)
		sv, sErr := store.LoadCalcSlice(ctx, modelID, revisionID, string(sj))
		var calcTotals map[string]float64 // '{}' rows, loaded lazily
		var reach map[string]bool         // the metrics the pin can change, computed when first needed
		loadTotals := func() {
			if calcTotals == nil {
				calcTotals, _ = store.LoadCalcTotals(ctx, modelID, revisionID)
			}
		}
		if sErr == nil {
			served := make(map[string]float64, len(sv))
			for id, v := range sv {
				served[id] = v // slice rows
			}
			covered := true
			for _, m := range allMetrics {
				if m.IsInput || metricRules[m.ID] == "hidden" {
					continue
				}
				if _, ok := served[m.ID]; ok {
					continue // has a slice row
				}
				if len(metricDims[m.ID]) == 0 {
					// Dimensionless metric (no grid dims): it holds a single
					// '{}' scalar and has no per-member breakdown, so a pin on
					// any dimension leaves it unchanged — serve that scalar.
					loadTotals()
					if v, ok := calcTotals[m.ID]; ok {
						served[m.ID] = v
					}
					continue // no '{}' row → legitimately absent
				}
				dimmedByPin := false
				for _, did := range metricDims[m.ID] {
					if did == pinnedDim {
						dimmedByPin = true
						break
					}
				}
				if dimmedByPin {
					continue // no slice row → omitted from totals (renders "—")
				}
				// Dimensioned, but by other dimensions than the pin. When
				// nothing the metric reads reaches the pinned dimension, the
				// pin cannot change it: its whole-model total is its total
				// under the pin (pinReach).
				if reach == nil {
					names := make(map[string]string, len(allDims))
					for _, d := range allDims {
						names[d.ID] = d.Name
					}
					reach = pinReach(allMetrics, metricDims, toRollupDims(allDims), names, pinnedDim)
				}
				if !reach[m.ID] {
					loadTotals()
					if v, ok := calcTotals[m.ID]; ok {
						served[m.ID] = v
					}
					continue
				}
				// Otherwise left to the scoped read — unless it's zero
				// everywhere (a sum of non-negative parts), in which case its
				// slice is zero too.
				loadTotals()
				if calcTotals[m.ID] == 0 {
					continue
				}
				h.log.Debug().Str("metric", m.Name).Str("metric_id", m.ID).
					Int("slice_rows", len(sv)).
					Msg("slice fast path: non-pinned-dim metric with nonzero total, falling back")
				covered = false
				break
			}
			if covered {
				sliceFast = true
				sliceVals = served
			}
		}
	}

	// Both fast paths read input totals as one grouped SUM per metric (no
	// per-combo cells). scopeSQL is empty for fastTotals (whole model) and the
	// one-dimension pin for sliceFast, injected into both fact branches.
	groupedInput := fastTotals || sliceFast
	if groupedInput {
		// One deduped SUM per input metric (latest-wins per combo, form
		// 'replace'/'last' overriding direct entry), no per-combo rows built.
		inputTotalsSQL := `
			WITH covered AS MATERIALIZED (
				SELECT DISTINCT fi.metric_id, fi.dim_members
				FROM runtime.fact_input fi
				JOIN model.form_metric_mapping fmm ON fmm.id = fi.source_ref
				WHERE fi.model_id = $1::uuid AND fi.revision_id = $2::uuid
				  AND fmm.aggregation IN ('replace', 'last')
			), ` + writeguard.FedMetricsCTE + `
			SELECT metric_id::text, SUM(v)::float8 FROM (
				SELECT metric_id, dim_members, SUM(value)::float8 AS v
				FROM (
					SELECT direct.metric_id, direct.dim_members, direct.value FROM (
						SELECT DISTINCT ON (metric_id, dim_members)
							metric_id, dim_members, value
						FROM runtime.fact_input
						WHERE model_id=$1::uuid AND revision_id=$2::uuid AND source_ref IS NULL` + scopeSQL + `
						ORDER BY metric_id, dim_members, entered_at DESC, id DESC
					) direct
					WHERE NOT EXISTS (
						SELECT 1 FROM covered c
						WHERE c.metric_id = direct.metric_id AND c.dim_members = direct.dim_members
					)
					  -- A metric records feed shows its records only.
					  AND NOT EXISTS (SELECT 1 FROM fed f WHERE f.metric_id = direct.metric_id)
					UNION ALL
					SELECT metric_id, dim_members, value
					FROM runtime.fact_input
					WHERE model_id=$1::uuid AND revision_id=$2::uuid AND source_ref IS NOT NULL` + scopeSQL + `
				) fi
				GROUP BY metric_id, dim_members
			) per_combo
			GROUP BY metric_id
		`
		inputArgs := append([]any{modelID, revisionID}, scopeArgs...)
		inputTotals, terr := calculation.MemoFloats(ctx, "input_totals", []string{inputTotalsSQL, fmt.Sprint(inputArgs...)}, func() (map[string]float64, error) {
			trows, err := h.db.Query(ctx, inputTotalsSQL, inputArgs...)
			if err != nil {
				return nil, err
			}
			defer trows.Close()
			out := map[string]float64{}
			for trows.Next() {
				var metricID string
				var val float64
				if err := trows.Scan(&metricID, &val); err != nil {
					return nil, err
				}
				out[metricID] += val
			}
			return out, trows.Err()
		})
		if terr != nil {
			jsonErr(w, terr, http.StatusInternalServerError)
			return
		}
		for metricID, val := range inputTotals {
			if metricRules[metricID] == "hidden" {
				continue
			}
			totals[metricID] += val
		}
	} else if !metaOnly {
		// Latest direct-entry per cell + all active form-integration entries.
		// For cells covered by a "replace"/"last" mapping, the direct-entry row
		// is excluded so the form value fully replaces it (without deleting it).
		// `covered` is MATERIALIZED deliberately: it is the (normally empty,
		// always small) set of cells a replace/last form mapping owns, so the
		// direct-entry anti-join below hashes against a tiny precomputed
		// relation instead of correlating a per-row rescan of all of
		// fact_input. Without this, right after a bulk import — before
		// autovacuum has ANALYZEd the fresh rows — the planner estimated the
		// fact scan at 1 row, chose a nested-loop anti-join, and rescanned
		// 20k rows per distinct cell (80M form-mapping probes, ~15s for a
		// 10k-row import). Materializing removes the stats dependency: the
		// plan is robust whether or not statistics are current.
		cellArgs := append([]any{modelID, revisionID}, scopeArgs...)
		cellSQL := `
			WITH covered AS MATERIALIZED (
				SELECT DISTINCT fi.metric_id, fi.dim_members
				FROM runtime.fact_input fi
				JOIN model.form_metric_mapping fmm ON fmm.id = fi.source_ref
				WHERE fi.model_id = $1::uuid AND fi.revision_id = $2::uuid
				  AND fmm.aggregation IN ('replace', 'last')
			), ` + writeguard.FedMetricsCTE + `
			SELECT metric_id::text, dim_members::text, SUM(value)::float8
			FROM (
				SELECT direct.metric_id, direct.dim_members, direct.value FROM (
					SELECT DISTINCT ON (metric_id, dim_members)
						metric_id, dim_members, value
					FROM runtime.fact_input
					WHERE model_id=$1::uuid AND revision_id=$2::uuid AND source_ref IS NULL` + scopeSQL + `
					ORDER BY metric_id, dim_members, entered_at DESC, id DESC
				) direct
				WHERE NOT EXISTS (
					SELECT 1 FROM covered c
					WHERE c.metric_id = direct.metric_id
					  AND c.dim_members = direct.dim_members
				)
				  -- A metric records feed shows its records only.
				  AND NOT EXISTS (SELECT 1 FROM fed f WHERE f.metric_id = direct.metric_id)
				UNION ALL
				SELECT metric_id, dim_members, value
				FROM runtime.fact_input
				WHERE model_id=$1::uuid AND revision_id=$2::uuid AND source_ref IS NOT NULL` + scopeSQL + `
			) fi
			GROUP BY metric_id, dim_members
		`
		// The rows are shared by every read of this generation
		// (calculation.MemoRows): read here, never changed.
		inputCells, err := calculation.MemoRows(ctx, "input_cells", []string{cellSQL, fmt.Sprint(cellArgs...)}, func() ([]calculation.InputCellRow, error) {
			cellRows, err := h.db.Query(ctx, cellSQL, cellArgs...)
			if err != nil {
				return nil, err
			}
			defer cellRows.Close()
			var out []calculation.InputCellRow
			for cellRows.Next() {
				var c calculation.InputCellRow
				if err := cellRows.Scan(&c.MetricID, &c.DimMembers, &c.Value); err != nil {
					return nil, err
				}
				out = append(out, c)
			}
			return out, cellRows.Err()
		})
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for _, ic := range inputCells {
			metricID, dmJSON, val := ic.MetricID, ic.DimMembers, ic.Value
			var dm map[string]string
			if err := json.Unmarshal([]byte(dmJSON), &dm); err != nil {
				continue
			}
			if factRowHidden(dm, hiddenByDim) {
				continue // hidden-member fact: excluded from both cells and totals
			}
			if metricRules[metricID] == "hidden" {
				continue // hidden-metric fact: this loop reads fact_input directly, bypassing all_metrics' own filtering above
			}
			totals[metricID] += val
			ownDims := metricDims[metricID]
			if len(ownDims) == 0 {
				continue // scalar-only metric: no composite cell key, covered by totals
			}
			codes := make([]string, 0, len(ownDims))
			valid := true
			for _, dimID := range ownDims {
				code, ok := dm[dimID]
				if !ok {
					valid = false
					break
				}
				codes = append(codes, code)
			}
			if !valid {
				continue
			}
			cells[metricID+":"+strings.Join(codes, ":")] = val
		}
		if !totalsOnly {
			var textMetrics, textCalcs []string
			for _, m := range allMetrics {
				switch {
				case m.Format != metricformula.FormatText:
				case m.IsInput:
					textMetrics = append(textMetrics, m.ID)
				default:
					textCalcs = append(textCalcs, m.ID)
				}
			}
			if texts, err = h.loadTextCells(ctx, modelID, revisionID, textMetrics, metricDims, hiddenByDim, metricRules, scopeSQL, scopeArgs); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			calcTexts, err := h.loadCalcTextCells(ctx, modelID, revisionID, textCalcs, metricDims, hiddenByDim, metricRules)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			for k, v := range calcTexts {
				if texts == nil {
					texts = map[string]string{}
				}
				texts[k] = v
			}
			var inputMetrics []string
			for _, m := range allMetrics {
				if m.IsInput {
					inputMetrics = append(inputMetrics, m.ID)
				}
			}
			if postedFrom, err = h.loadPostedMetrics(ctx, revisionID, inputMetrics); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
	}

	// Inputs total by their agg_rule (average and count combine the leaves
	// flat) and, on a time dimension, by their time_summary (a closing
	// balance is its LAST period, not the sum of every period's balance):
	// non-time dimensions combine per period, then the periods reduce. See
	// applyInputAggregation.
	if !metaOnly {
		if err := h.applyInputAggregation(ctx, modelID, revisionID, allMetrics, metricDims, allDims, cells, totals, groupedInput, scopeSubtrees, scopePinned); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}

	// ── calculated-metric cells + totals ──────────────────────────────────────
	// runtime.calc_result holds one row per leaf combo per calc metric (plus
	// one '{}' company-wide aggregate row), computed by the calculation
	// scheduler over ALL facts with no per-user access concept. That's correct
	// and cheap to reuse verbatim for a caller with no hidden-member rules —
	// merged into `cells`/`totals` exactly like input values already are. A
	// scoped caller instead gets every calc metric's per-combo value
	// re-resolved (scopeCalcCells, internal/rollup + internal/formula — the
	// same engines the calculation service itself runs) from the already
	// hidden-member-scoped input `cells` just built above: reusing
	// calc_result's own rows for a scoped caller would leak a hidden,
	// finer-grained dependency's contribution into a coarser calc metric's
	// value (see scopeCalcCells's doc comment).
	// The metrics a collapsed cells read loaded added up already (O010).
	var pre preCollapsed
	if fastTotals {
		// totals-only, unscoped, no hidden: each calc metric's total is its
		// '{}' aggregate row — read those rows alone, not the whole lattice.
		calcStore := calculation.NewStore(h.db.For(ctx))
		ct, ccErr := calcStore.LoadCalcTotals(ctx, modelID, revisionID)
		if ccErr != nil {
			jsonErr(w, ccErr, http.StatusInternalServerError)
			return
		}
		for metricID, v := range ct {
			if metricRules[metricID] == "hidden" {
				continue
			}
			totals[metricID] = v
		}
		ratioTotals(inputRates(allMetrics, nil), allMetrics, totals)
	} else if sliceFast {
		// totals-only, one-dimension pin: each calc metric's slice total is
		// its precomputed {oneDim: member} row (loaded above), consistent with
		// scopeCalcCells by construction (TestSalesDemoSliceRowsMatchScopedRead).
		for metricID, v := range sliceVals {
			if metricRules[metricID] == "hidden" {
				continue
			}
			totals[metricID] = v
		}
		ratioTotals(inputRates(allMetrics, nil), allMetrics, totals)
	} else if !metaOnly && len(hiddenByDim) == 0 && len(scopePinned) == 0 {
		// Fully-unscoped, no-hidden caller: reuse the scheduler's own
		// calc_result rows verbatim, including the '{}' company-wide
		// aggregate as each metric's total. Cheapest path.
		calcStore := calculation.NewStore(h.db.For(ctx))
		var allCalc map[string]map[string]float64
		var ccErr error
		if gridDefID != "" {
			// A grid's read needs its own metrics' results alone (see
			// keepGridMetrics): the whole model's were the bulk of a read's
			// memory.
			ids := gridMetricIDs(metrics)
			// A cells read collapsing a context adds its calculated sums up in
			// SQL, at the selected member (collapseInSQL): reading every leaf
			// to add them up here was most of the read (O010).
			var grouped map[string]map[string]float64
			if r.URL.Query().Get("fields") == "cells" && memberSQL == "" {
				if dimID, top, leaves, sums, ok := collapseInSQL(r.URL.Query().Get("collapse"), r.URL.Query().Get("scope"), dims, metrics, metricDims); ok {
					grouped, ccErr = calcStore.LoadCalcSumsAt(ctx, modelID, revisionID, sums, dimID, top, leaves)
					if ccErr != nil {
						jsonErr(w, ccErr, http.StatusInternalServerError)
						return
					}
					pre = preCollapsed{dimID: map[string]bool{}}
					for _, id := range sums {
						pre[dimID][id] = true
					}
					ids = slices.DeleteFunc(ids, func(id string) bool { return pre[dimID][id] })
				}
			}
			allCalc, ccErr = calcStore.LoadAllCalcValueMapsScoped(ctx, modelID, revisionID,
				` AND metric_id = ANY($3::text[]::uuid[])`+memberSQL, append([]any{ids}, memberArgs...))
			if ccErr == nil && len(grouped) > 0 {
				if allCalc == nil {
					allCalc = map[string]map[string]float64{}
				}
				for id, byCombo := range grouped {
					allCalc[id] = byCombo
				}
			}
		} else {
			allCalc, ccErr = calcStore.LoadAllCalcValueMaps(ctx, modelID, revisionID)
		}
		if ccErr != nil {
			jsonErr(w, ccErr, http.StatusInternalServerError)
			return
		}
		for metricID, byCombo := range allCalc {
			if metricRules[metricID] == "hidden" {
				continue // this branch reads calc_result directly, bypassing all_metrics' own filtering above
			}
			ownDims := metricDims[metricID]
			// Each key's members are read in place (calculation.KeyMembers),
			// not decoded into a map per cell: 77 MB of a 108,900-cell read's
			// 195 MB (O139, 2026-12-13).
			var ks, vs [8]string
			var key strings.Builder
			for dk, val := range byCombo {
				n, fast := calculation.KeyMembers(dk, &ks, &vs)
				var dm map[string]string
				if !fast {
					if json.Unmarshal([]byte(dk), &dm) != nil {
						continue
					}
					n = len(dm)
				}
				if n == 0 {
					totals[metricID] = val // the '{}' aggregate row
					continue
				}
				if len(ownDims) == 0 {
					continue // scalar-only metric: already covered by the aggregate above
				}
				key.Reset()
				key.WriteString(metricID)
				valid := true
				for _, dimID := range ownDims {
					code, ok := "", false
					if fast {
						for j := 0; j < n; j++ {
							if ks[j] == dimID {
								code, ok = vs[j], true
								break
							}
						}
					} else {
						code, ok = dm[dimID]
					}
					if !ok {
						valid = false
						break
					}
					key.WriteByte(':')
					key.WriteString(code)
				}
				if valid {
					cells[key.String()] = val
				}
			}
		}
		// An input totalled as a rate has no rows of the scheduler's: its
		// subtotals and total are its operands' ratio, worked out as a
		// scoped read works them out (scopeCalcCells), for those metrics
		// and what they read alone — nothing at all for a read without one.
		var shown map[string]bool
		if gridDefID != "" {
			shown = gridMetricSet(metrics)
		} else if len(askedMetrics) > 0 {
			shown = map[string]bool{}
			for _, id := range askedMetrics {
				shown[id] = true
			}
		}
		if rates := inputRates(allMetrics, shown); len(rates) > 0 {
			rollupDims := toRollupDims(allDims)
			dimIDToName := make(map[string]string, len(allDims))
			for _, d := range allDims {
				dimIDToName[d.ID] = d.Name
			}
			sr, sErr := h.loadScopedReads(ctx, modelID, revisionID, rollupDims, dimIDToName, allMetrics, revisionMetrics,
				metricDims, nil, nil, nil, readsClosure(rates, allMetrics))
			if sErr != nil {
				jsonErr(w, sErr, http.StatusInternalServerError)
				return
			}
			rateCells, rateTotals, _ := scopeCalcCells(ctx, rollupDims, metricDims, dimIDToName, allMetrics,
				withDimensionlessInputs(cells, totals, allMetrics, metricDims), sr)
			mergeInputRates(rates, rateCells, rateTotals, cells, totals)
		}
	} else if !metaOnly {
		// Scoped and/or hidden-member caller: calc_result cannot be reused
		// verbatim. Its '{}' total is the WHOLE model (filtered out by a
		// scope pin anyway), and it holds only leaf combos — no partial
		// rollup rows — so a pinned slice has no precomputed total to read.
		// Re-resolve every calc metric per combo from the already
		// scope/hidden-filtered input `cells` (scopeCalcCells, same
		// rollup+formula engines as the scheduler) and derive the scoped
		// total via CombineAgg — correct ratio-of-sums for average metrics,
		// and no hidden-finer-grain dependency leak.
		rollupDims := toRollupDims(allDims)
		// A scope pin must restrict the COMBO UNIVERSE, not only the input
		// values: scopeCalcCells enumerates rollup.LeafCombos over these
		// dims, and a formula that doesn't read any scoped input — a
		// dimension-conditional SWITCH(period,...), an IFS over constants, a
		// COUNT of always-present refs — produces a real value at EVERY
		// combo. Left unrestricted, a period=Q1 pin still summed such a
		// metric over all four quarters' combos (found live: quarter_weight
		// 2016 vs the correct Q1-only 403.2, exactly 4x), disagreeing with
		// the precomputed slice rows, which evaluate at the pin. Trim each
		// pinned dimension's member list to the pinned subtree so the combo
		// enumeration matches the pin.
		for dimID, subtree := range scopeSubtrees {
			d := rollupDims[dimID]
			if d == nil {
				continue
			}
			kept := make([]rollup.Member, 0, len(subtree))
			for _, m := range d.Members {
				if subtree[m.Code] {
					kept = append(kept, m)
				}
			}
			trimmed := *d
			trimmed.Members = kept
			rollupDims[dimID] = &trimmed
		}
		dimIDToName := make(map[string]string, len(allDims))
		for _, d := range allDims {
			dimIDToName[d.ID] = d.Name
		}
		// Only the metrics the read answers for are worked out, with what
		// they read: a grid's own, or the ones a KPI tile asked for
		// (metric_ids). A whole-model read still works out every metric.
		var only map[string]bool
		if gridDefID != "" {
			only = readsClosure(gridMetricIDs(metrics), allMetrics)
		} else if len(askedMetrics) > 0 {
			only = readsClosure(askedMetrics, allMetrics)
		}
		var sr *scopedReads
		var sErr error
		if direct := readMetricIDs(gridDefID, metrics, askedMetrics); len(hiddenByDim) == 0 && direct != nil {
			sr, sErr = h.loadServedReads(ctx, modelID, revisionID, unfilteredDims, dimIDToName, allMetrics, revisionMetrics,
				metricDims, scopePinned, scopeSubtrees, direct, readAmong)
			if sErr == nil {
				only = sr.Only
				servedPath = true
				for id, m := range sr.Served {
					if m != nil {
						servedIDs[id] = true
					}
				}
			}
		} else {
			sr, sErr = h.loadScopedReads(ctx, modelID, revisionID, unfilteredDims, dimIDToName, allMetrics, revisionMetrics,
				metricDims, hiddenByDim, scopePinned, scopeSubtrees, only)
		}
		if sErr != nil {
			jsonErr(w, sErr, http.StatusInternalServerError)
			return
		}
		// A dimensionless input (a Control-style setting) has no cell key:
		// the read above keeps it in totals only. The recompute reads it
		// under its bare id (cellKeyOf), so it is handed over there; left
		// out, every plain formula reading it saw 0 in a filtered read
		// (opening_ppe + … / life: 208 instead of 32,351, found 2026-10-31).
		inputCells := withDimensionlessInputs(cells, totals, allMetrics, metricDims)
		scopedCells, scopedTotals, scopedWithheld := scopeCalcCells(ctx, rollupDims, metricDims, dimIDToName, allMetrics, inputCells, sr)
		// An input totalled as a rate was worked out there too: its total is
		// its operands' ratio, or none, never the plain sum read above.
		mergeInputRates(inputRates(allMetrics, only), nil, nil, nil, totals)
		for k, v := range scopedCells {
			cells[k] = v
		}
		for id, v := range scopedTotals {
			totals[id] = v
		}
		withheld = scopedWithheld
	}

	// Calculated members (Variance = {RF} - {LY}): computed at each leaf
	// cell from their siblings' cells, after both paths above.
	withheld = addCalculatedMemberCells(cells, withheld, allMetrics, metricDims, allDims, scopePinned)

	// totals_only under a scope/hidden caller still had to build per-combo
	// cells to aggregate the calc totals correctly — but the caller wants
	// only the numbers, so drop the cells before serializing. (fastTotals
	// never populated cells in the first place.)
	if totalsOnly {
		cells = map[string]float64{}
		// Only the totals' own withheld markers (bare metric IDs) mean
		// anything without cells.
		kept := withheld[:0]
		for _, k := range withheld {
			if !strings.Contains(k, ":") {
				kept = append(kept, k)
			}
		}
		withheld = kept
	}

	// A grid's read answers for the metrics it shows: every other metric's
	// cells rode along in every answer, so reading one grid of a 618-metric
	// model carried the whole model (a six-metric grid answered 132,183
	// cells, 135 of them its own), and a few reads at once took the gateway
	// past its memory. A whole-model read (no grid_def_id) still answers for
	// every metric.
	if gridDefID != "" {
		// A child dimension's rows grouped by its parent dimension's members
		// (a territory's region): the ratios' values at those members, from
		// every metric's cells, before the grid keeps its own.
		if !totalsOnly && !metaOnly {
			for i := range metrics {
				metrics[i].AggregateEvaluated = aggregateEvaluated(metrics[i], dimNamesOf(allDims))
			}
			for i := range allMetrics {
				allMetrics[i].AggregateEvaluated = aggregateEvaluated(allMetrics[i], dimNamesOf(allDims))
			}
			addParentDimensionCells(dims, allDims, metrics, allMetrics, metricDims, hiddenByDim, scopePinned, cells)
		}
		withheld = keepGridMetrics(gridMetricSet(metrics), cells, texts, totals, withheld)
	} else if len(askedMetrics) > 0 {
		asked := make(map[string]bool, len(askedMetrics))
		for _, id := range askedMetrics {
			asked[id] = true
		}
		withheld = keepGridMetrics(asked, cells, texts, totals, withheld)
	}

	allDimNames := make(map[string]string, len(allDims))
	for _, d := range allDims {
		allDimNames[d.ID] = d.Name
	}
	for _, ms := range [][]metricRow{metrics, allMetrics} {
		for i := range ms {
			ms[i].AggregateEvaluated = aggregateEvaluated(ms[i], allDimNames)
		}
	}

	var lockMetrics []writeguard.LockMetric
	for _, m := range metrics {
		if m.IsInput {
			lockMetrics = append(lockMetrics, writeguard.LockMetric{ID: m.ID, Name: m.Name})
		}
	}
	var workflowLocks []writeguard.LockScope
	if len(lockMetrics) > 0 {
		if workflowLocks, err = writeguard.WorkflowLockScopes(ctx, h.db.For(ctx), modelID, lockMetrics); err != nil {
			h.log.Warn().Err(err).Str("model", modelID).Msg("grid: read workflow locks")
			workflowLocks = nil
		}
	}

	if err := h.withholdFormulas(ctx, act, modelID, metrics, allMetrics); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	pctFractions := h.percentFractions(ctx, modelID)
	markPercentFractions(pctFractions, metrics, allMetrics)
	// What the answer reads among the revision's values and results, for the
	// polls sending its tag back and for its recalculating flag.
	var targets []string
	if gridDefID != "" {
		targets = gridMetricIDs(metrics)
	} else {
		targets = askedMetrics
	}
	// A description's members: the outline carries none, a members read its
	// dimension's, a grid's own description its dimensions'; nil any.
	var memberDims map[string]map[string]bool
	switch fields := r.URL.Query().Get("fields"); {
	case metaOnly && gridDefID == "" && fields == "outline":
		memberDims = map[string]map[string]bool{}
	case metaOnly && gridDefID == "" && fields == "members":
		memberDims = memberDimsOf(allDims, r.URL.Query().Get("dimension_id"))
	case metaOnly && gridDefID != "" && fields == "grid":
		ids := make([]string, 0, len(dims))
		for _, d := range dims {
			ids = append(ids, d.ID)
		}
		memberDims = memberDimsOf(allDims, ids...)
	}
	changeScope := buildGridChangeScope(gridScopeIn{
		revisionID: revisionID,
		noValues:   metaOnly,
		memberDims: memberDims,
		everything: gridDefID == "" && len(askedMetrics) == 0,
		targets:    targets,
		allMetrics: allMetrics,
		metricDims: metricDims,
		pinned:     scopeSubtrees,
		narrowed:   narrowed,
		allDims:    allDims,
		servedPath: servedPath,
		served:     servedIDs,
		// fields=cells and fields=totals answers carry no dimension or member.
		showsMembers: !bareValuesRead(r, metaOnly, totalsOnly, gridDefID),
	})
	recalculating := h.gridRecalcPending(ctx, revisionID, changeScope)
	h.keepGridScope(w, tagHash, changeScope, recalculating)
	if totalsOnly && r.URL.Query().Get("fields") == "totals" {
		// fields=totals (opt-in): the totals and what qualifies them, without
		// the model's metadata. A KPI tile reads its metadata once (meta_only)
		// and polls this every two seconds: the full answer was ~340 KB on a
		// 250-metric model, almost all of it dimensions and members.
		bareTexts := map[string]string{}
		for k, v := range texts {
			if !strings.Contains(k, ":") {
				bareTexts[k] = v
			}
		}
		jsonOK(w, gridTotalsResponse{RevisionID: revisionID, Metrics: []metricRow{}, Dimensions: []gridDimension{},
			Departments: []deptRow{}, Cells: map[string]float64{}, Totals: totals, Texts: bareTexts, Withheld: withheld,
			RecalcPending: recalculating})
		return
	}
	if !metaOnly && !totalsOnly && gridDefID != "" && r.URL.Query().Get("fields") == "cells" {
		// fields=cells (opt-in): a grid's cells and what qualifies them,
		// without the model's metadata. A grid widget reads that apart
		// (meta_only, every 30 s) and polls this every two seconds: on a
		// 31-dimension model the metadata was ~950 KB of a ~1 MB answer whose
		// cells were 60 KB, sent again by every grid of a dashboard as it
		// opened (2026-11-28).
		// collapse= (opt-in): context dimensions added up at their selected
		// member, as the console would (collapseContext).
		collapsed := collapseContext(r.URL.Query().Get("collapse"), r.URL.Query().Get("scope"), cells, postedFrom, withheld,
			dims, metrics, metricDims, pre)
		jsonOK(w, gridCellsResponse{RevisionID: revisionID, Metrics: []metricRow{}, Dimensions: []gridDimension{},
			Departments: []deptRow{}, Cells: cells, Texts: texts, PostedFrom: postedFrom, Totals: totals,
			Withheld: withheld, RecalcPending: recalculating, Collapsed: collapsed})
		return
	}
	respDims := allDims
	if !metaOnly && gridDefID != "" && r.URL.Query().Get("all_members") != "1" {
		respDims = leanAllDimensions(allDims, dims, metrics)
	}
	respAllMetrics, respMetrics, respGridDims := allMetrics, metrics, dims
	if metaOnly && gridDefID != "" && r.URL.Query().Get("fields") == "grid" {
		// fields=grid (opt-in, with meta_only): the grid's own description —
		// its dimensions, metrics, access and locks — without every dimension
		// and metric of the model, which a dashboard's widgets take from the
		// model-wide description they share (fields=model). Each grid and
		// chart carried its own copy of the model's members, 1.25 MB on the
		// development-programme model, 0.2–0.7 s apiece as a dashboard
		// opened (2026-11-29).
		respDims, respAllMetrics = []gridDimension{}, []metricRow{}
	}
	if metaOnly && gridDefID == "" && r.URL.Query().Get("fields") == "model" {
		// fields=model (opt-in, with meta_only and no grid): the model's
		// dimensions and metrics once, in all_dimensions and all_metrics.
		// Without a grid, dimensions and metrics repeat them: 48% of the
		// answer.
		respGridDims, respMetrics = []gridDimension{}, []metricRow{}
	}
	switch fields := r.URL.Query().Get("fields"); {
	case metaOnly && gridDefID == "" && fields == "outline":
		// fields=outline: fields=model without the members, which a reader
		// takes per dimension (fields=members). A record kept as a member
		// changes its member: the whole model's description, 1.25 MB on the
		// development-programme model, was read again by every open
		// dashboard every 30 s; now only the members of the dimension that
		// changed are (gridChangeScope.memberDims).
		respGridDims, respMetrics = []gridDimension{}, []metricRow{}
		respDims = outlineDimensions(allDims)
	case metaOnly && gridDefID == "" && fields == "members":
		// fields=members&dimension_id=: one dimension, with the members
		// this reader may see.
		respGridDims, respMetrics, respAllMetrics = []gridDimension{}, []metricRow{}, []metricRow{}
		respDims = []gridDimension{}
		for _, d := range allDims {
			if d.ID == r.URL.Query().Get("dimension_id") {
				respDims = append(respDims, d)
			}
		}
	}
	jsonOK(w, gridResponse{
		RevisionID:         revisionID,
		PercentFractions:   pctFractions,
		Metrics:            respMetrics,
		AllMetrics:         respAllMetrics,
		Dimensions:         respGridDims,
		AllDimensions:      respDims,
		Departments:        depts,
		Cells:              cells,
		Texts:              texts,
		PostedFrom:         postedFrom,
		Totals:             totals,
		Withheld:           withheld,
		AccessRules:        gridAccessRules{DimMembers: visibleRules(dimRules), Metrics: visibleRules(metricRules)},
		WorkflowLocks:      workflowLocks,
		RollupSourceGridID: rollupSourceGridID,
		RecalcPending:      recalculating,
		DimensionsWithoutMembers: func() []emptyGridDimension {
			if gridDefID == "" {
				return nil
			}
			return gridDimensionsWithoutMembers(ctx, h.db.For(ctx), gridDefID)
		}(),
	})
}

// ── /api/workflow/submit ──────────────────────────────────────────────────────

type submitReq struct {
	RevisionID string `json:"revision_id"`
	ModelID    string `json:"model_id"`
}

func (h *handler) workflowSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	var req submitReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if req.ModelID == "" {
		jsonErr(w, fmt.Errorf("model_id required"), http.StatusBadRequest)
		return
	}

	// Guard: model_id arrives in the request body and this route is registered
	// for role "any", so holding an authenticated session proves nothing about
	// whether the caller may act on the model they named. Without this check a
	// user in one tenant could start a REAL workflow instance in another
	// tenant's application — instance, steps, assignments and the notifications
	// they dispatch — simply by naming its model_id.
	//
	// /api/cells, which takes model_id from the body in exactly the same shape,
	// has always guarded it this way; this handler was the outlier.
	if canAccess, caErr := h.actorCanAccessModel(ctx, a, req.ModelID); caErr != nil {
		jsonErr(w, caErr, http.StatusInternalServerError)
		return
	} else if !canAccess {
		jsonErr(w, fmt.Errorf("forbidden: model is outside your access scope"), http.StatusForbidden)
		return
	}
	// The revision is caller-supplied too, and is stored on the instance
	// context and used to select the workflow def below.
	if !h.requireRevisionInModel(w, r, req.RevisionID, req.ModelID) {
		return
	}

	// Resolve revision: fall back to active revision if not specified.
	if req.RevisionID == "" {
		_ = h.db.QueryRow(ctx,
			`SELECT COALESCE(active_revision_id::text,'') FROM core.model WHERE id=$1::uuid`,
			req.ModelID,
		).Scan(&req.RevisionID)
	}

	// Look up the workflow def for this application, preferring the
	// request's revision (defs are revision-scoped; NULL = revision-global)
	// Legacy convenience start ("submit this model/revision for approval"):
	// the newest PUBLISHED definition of the model's application at this
	// revision, started through the same engine path as every other start.
	// It used to pick the newest def regardless of status (a draft could
	// start), skip ResolveStartContext (no publish/required-context/dedup/
	// hidden-member checks) and hand-insert step rows without the routing
	// engine (auto steps never ran) — found by the 2026-09-13 scenario run.
	var wfDefID string
	err = h.db.QueryRow(ctx, `
		SELECT wd.id::text
		FROM workflow.workflow_def wd
		JOIN core.application app ON app.id = wd.application_id
		JOIN core.model m ON m.application_id = app.id
		WHERE m.id = $1::uuid
		  AND wd.status = 'published'
		  AND ($2 = '' OR wd.revision_id IS NULL OR wd.revision_id::text = $2)
		ORDER BY wd.created_at DESC LIMIT 1
	`, req.ModelID, req.RevisionID).Scan(&wfDefID)
	if err != nil {
		jsonErr(w, fmt.Errorf("no published workflow def found: %w", err), http.StatusNotFound)
		return
	}
	if h.refuseNonStarter(ctx, w, a, wfDefID) {
		return
	}

	ws := h.workflowStore(ctx)
	resolvedContext, err := ws.ResolveStartContext(ctx, wfDefID, a.UserID, map[string]string{
		"revision_id": req.RevisionID,
		"model_id":    req.ModelID,
	})
	if err != nil {
		switch {
		case errors.Is(err, workflow.ErrWorkflowNotPublished):
			jsonErr(w, err, http.StatusBadRequest)
		case errors.Is(err, workflow.ErrNoRACIScope), errors.Is(err, workflow.ErrHiddenScope), errors.Is(err, workflow.ErrReadOnlyScope):
			jsonErr(w, err, http.StatusForbidden)
		case errors.Is(err, workflow.ErrDuplicateInstance):
			jsonErr(w, err, http.StatusConflict)
		case errors.Is(err, workflow.ErrUnknownMetric), errors.Is(err, workflow.ErrMissingContext), errors.Is(err, workflow.ErrUnknownMember), errors.Is(err, workflow.ErrContextDefault):
			jsonErr(w, err, http.StatusBadRequest)
		default:
			jsonErr(w, err, http.StatusInternalServerError)
		}
		return
	}
	instance, err := ws.StartWorkflow(ctx, wfDefID, a.UserID, resolvedContext)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	instanceID := instance.Id

	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventWorkflowSubmitted,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ResourceType: "workflow_instance", ResourceID: instanceID, RevisionID: req.RevisionID,
		Metadata: map[string]string{"model_id": req.ModelID},
	})

	jsonOK(w, map[string]string{"instance_id": instanceID, "status": "running"})
}

// ── /api/developer/revisions ─────────────────────────────────────────────────

type devRevision struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
	IsActive    bool   `json:"is_active"`
}

func (h *handler) developerRevisions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	// Resolve model — use explicit model_id param or derive from selected app context
	modelID := r.URL.Query().Get("model_id")
	if modelID == "" {
		modelID, err = h.resolveDemoModelID(ctx, r)
		if err != nil {
			jsonAccessErr(w, err, "resolve model")
			return
		}
	} else {
		canAccessModel, err := h.actorCanAccessModel(ctx, act, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !canAccessModel {
			jsonErr(w, fmt.Errorf("forbidden: model is outside your access scope"), http.StatusForbidden)
			return
		}
	}
	var activeRevName *string
	var activeRevID *string
	_ = h.db.QueryRow(ctx,
		`SELECT active_revision_name, active_revision_id::text FROM core.model WHERE id=$1::uuid`, modelID,
	).Scan(&activeRevName, &activeRevID)

	if r.Method == http.MethodPost {
		var body struct {
			Name             string `json:"name"`
			SourceRevisionID string `json:"source_revision_id"`
			// ModelID may name the model in the body, as scripts do: the
			// query's, or without one in the query, the model it is made in.
			ModelID string `json:"model_id"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil || body.Name == "" {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("name is required")), http.StatusBadRequest)
			return
		}
		if body.ModelID != "" && body.ModelID != modelID {
			if r.URL.Query().Get("model_id") != "" {
				jsonErr(w, fmt.Errorf("model_id: the body names another model than the query's"), http.StatusBadRequest)
				return
			}
			if ok, err := h.actorCanAccessModel(ctx, act, body.ModelID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			} else if !ok {
				jsonErr(w, fmt.Errorf("forbidden: model is outside your access scope"), http.StatusForbidden)
				return
			}
			modelID = body.ModelID
			activeRevName, activeRevID = nil, nil
			_ = h.db.QueryRow(ctx,
				`SELECT active_revision_name, active_revision_id::text FROM core.model WHERE id=$1::uuid`, modelID,
			).Scan(&activeRevName, &activeRevID)
		}

		// A copy of a named revision is made in that revision's own model.
		// The model otherwise resolved here is the selected or default one,
		// and duplicateRevision, finding the source outside it, used to copy
		// that model's live revision instead — a copy of another model's
		// working revision came out as a copy of the default model.
		if body.SourceRevisionID != "" {
			srcModel, err := h.revisionModelForCaller(ctx, act, body.SourceRevisionID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if srcModel == "" {
				jsonErr(w, fmt.Errorf("source revision not found"), http.StatusNotFound)
				return
			}
			if srcModel != modelID {
				if r.URL.Query().Get("model_id") != "" || body.ModelID != "" {
					jsonErr(w, fmt.Errorf("source_revision_id is a revision of another model than model_id"), http.StatusBadRequest)
					return
				}
				modelID = srcModel
				activeRevName, activeRevID = nil, nil
				_ = h.db.QueryRow(ctx,
					`SELECT active_revision_name, active_revision_id::text FROM core.model WHERE id=$1::uuid`, modelID,
				).Scan(&activeRevName, &activeRevID)
			}
		}

		tx, err := h.db.Begin(ctx)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck

		newID, err := h.duplicateRevision(ctx, tx, modelID, body.Name, body.SourceRevisionID, activeRevID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}

		// The copy carries facts but no calc_result rows (see Step B), and
		// nothing else ever recalculates a revision nobody has edited yet —
		// without this, every calc metric in the new revision rendered blank
		// until a user happened to write a cell (found live, 2026-09-10).
		// Nor does it carry the records' postings.
		revAct, _ := h.resolveActor(ctx, r)
		settler := ""
		if revAct != nil {
			settler = revAct.UserID
		}
		h.settleRevision(ctx, modelID, newID, settler)

		revActorID, revActorRole := "", ""
		if revAct != nil {
			revActorID, revActorRole = revAct.UserID, strings.Join(revAct.Roles, ",")
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventRevisionCreated,
			ActorUserID: revActorID, ActorRole: revActorRole,
			ResourceType: "revision", ResourceID: newID, RevisionID: newID,
			Metadata: map[string]string{"name": body.Name, "model_id": modelID},
		})
		jsonOK(w, map[string]string{"id": newID})
		return
	}

	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	rows, err := h.db.Query(ctx, `
		SELECT id::text, name, description, created_at::text
		FROM model.revision WHERE model_id=$1::uuid ORDER BY created_at
	`, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var revisions []devRevision
	for rows.Next() {
		var rev devRevision
		if err := rows.Scan(&rev.ID, &rev.Name, &rev.Description, &rev.CreatedAt); err != nil {
			continue
		}
		rev.IsActive = activeRevID != nil && rev.ID == *activeRevID
		revisions = append(revisions, rev)
	}
	if revisions == nil {
		revisions = []devRevision{}
	}
	jsonOK(w, revisions)
}

// revisionModelForCaller returns the model of revision revID when the caller
// may open that model — a model of the application the request names
// (X-App-Id), when it names one — else "", the same for a revision that
// does not exist, so the answer does not confirm another tenant's.
func (h *handler) revisionModelForCaller(ctx context.Context, act *actor, revID string) (string, error) {
	var modelID, modelAppID string
	if err := h.db.QueryRow(ctx, `
		SELECT rv.model_id::text, COALESCE(m.application_id::text, '')
		FROM model.revision rv JOIN core.model m ON m.id = rv.model_id
		WHERE rv.id::text = $1`, revID).Scan(&modelID, &modelAppID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("resolve revision: %w", err)
	}
	if appID, _ := ctx.Value(appIDCtxKey).(string); appID != "" && appID != modelAppID {
		return "", nil
	}
	ok, err := h.actorCanAccessModel(ctx, act, modelID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return modelID, nil
}

// duplicateRevision deep-copies all revision-scoped data (metrics,
// dependencies, dimensions with members and typed properties, grids,
// dashboards with widgets and folders, forms with records and metric
// mappings, integrations, workflow defs and automation rules, plus
// latest-wins fact values) from an existing revision into a freshly created
// one — entirely through tx, so any step failing leaves nothing behind (the
// caller rolls tx back). Mirrors the entity set of model_transfer.go's
// export/import package, which duplicates the same shape for a different
// transport.
func (h *handler) duplicateRevision(ctx context.Context, tx pgx.Tx, modelID, name, sourceRevisionID string, activeRevID *string) (string, error) {
	var newID string
	if err := tx.QueryRow(ctx,
		`INSERT INTO model.revision (model_id, name, description) VALUES ($1::uuid, $2, '') RETURNING id::text`,
		modelID, name).Scan(&newID); err != nil {
		return "", err
	}

	// Resolve copy source: prefer explicit source_revision_id from request body,
	// then fall back to the model's active_revision_id, then the oldest revision.
	srcRevID := sourceRevisionID
	// Validate that the requested source revision actually belongs to this model.
	// If it doesn't (e.g. a revision from a different model was passed), clear it
	// so we fall back to a safe default. This prevents silently copying from the
	// wrong model which results in empty dimensions/metrics.
	if srcRevID != "" {
		var belongs bool
		_ = tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM model.revision WHERE id=$1::uuid AND model_id=$2::uuid)`,
			srcRevID, modelID).Scan(&belongs)
		if !belongs {
			srcRevID = ""
		}
	}
	if srcRevID == "" && activeRevID != nil {
		srcRevID = *activeRevID
	}
	if srcRevID == "" {
		// Fall back to the oldest revision for this model
		_ = tx.QueryRow(ctx,
			`SELECT id::text FROM model.revision WHERE model_id=$1::uuid ORDER BY created_at ASC LIMIT 1`,
			modelID).Scan(&srcRevID)
	}
	// Deep-copy all revision data: metrics, dimensions, members, facts, calc results,
	// dependencies, and dashboards. Uses a CTE chain so ID remapping is done atomically.
	// $1=modelID  $2=newID (destination)  $3=srcRevID (source)
	srcArgs := []any{modelID, newID, srcRevID}

	// Step A: structural copy — metrics, deps, dimensions, members, dashboards, widgets.
	// Kept in one CTE so ID remapping (metric_map/dim_map) is consistent.
	// calc_result is intentionally excluded: it has a NOT NULL partition_key with no default
	// and will be recalculated by the engine once the new revision is activated.
	if _, err := tx.Exec(ctx, `
		WITH
		-- 1. Copy metrics; capture old→new ID mapping via name join
		new_metrics AS (
			INSERT INTO model.metric_def
			  (model_id, name, label, formula, storage_type, is_input, agg_rule, format, format_decimals, format_currency, time_summary, tags, revision_id, lineage_id, highlight_rules, picklist_allow_parents, closed_when, row_style, input_rules, approval_watch, blank_as_zero)
			SELECT model_id, name, label, formula, storage_type, is_input, agg_rule, format, format_decimals, format_currency, time_summary, tags, $2::uuid, lineage_id, highlight_rules, picklist_allow_parents, closed_when, row_style, input_rules, approval_watch, blank_as_zero
			FROM model.metric_def WHERE model_id=$1::uuid AND revision_id=$3::uuid
			RETURNING id AS new_id, name
		),
		metric_map AS (
			SELECT o.id AS old_id, n.new_id
			FROM model.metric_def o
			JOIN new_metrics n ON n.name = o.name
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		-- 2. Copy calc_dependency with remapped metric IDs
		new_deps AS (
			INSERT INTO model.calc_dependency
			  (metric_id, depends_on_metric_id, min_time_offset, max_time_offset, unbounded_past, unbounded_future)
			SELECT mm.new_id, dm.new_id, cd.min_time_offset, cd.max_time_offset, cd.unbounded_past, cd.unbounded_future
			FROM model.calc_dependency cd
			JOIN metric_map mm ON mm.old_id = cd.metric_id
			JOIN metric_map dm ON dm.old_id = cd.depends_on_metric_id
			RETURNING metric_id
		),
		-- 3. Copy dimensions; capture old→new ID mapping via name join
		new_dims AS (
			INSERT INTO model.dimension_def
			  (model_id, name, agg_rule, properties, revision_id, source_property,
			   dimension_type, time_granularity, fiscal_year_start_month, tags, lineage_id, business_maintained, label, editor_roles, format_property)
			SELECT model_id, name, agg_rule, properties, $2::uuid, source_property,
			       dimension_type, time_granularity, fiscal_year_start_month, tags, lineage_id, business_maintained, label, editor_roles, format_property
			FROM model.dimension_def WHERE model_id=$1::uuid AND revision_id=$3::uuid
			RETURNING id AS new_id, name
		),
		dim_map AS (
			SELECT o.id AS old_id, n.new_id
			FROM model.dimension_def o
			JOIN new_dims n ON n.name = o.name
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		-- 4. Copy dimension members. parent_dimension_id / parent_member_id are
		-- remapped in a SEPARATE follow-up Exec below, not here: within a single
		-- WITH query every sub-statement shares one pre-statement snapshot, so an
		-- UPDATE CTE in THIS statement cannot see rows new_dims/new_members just
		-- inserted (same reasoning as the "Step B" fact copy below, which already
		-- has to rebuild its own mapping for the same reason).
		new_members AS (
			INSERT INTO model.dimension_member
			  (dimension_id, code, label, properties, sort_order, period_start, period_end, time_index, lineage_id, formula)
			SELECT dm.new_id, m.code, m.label, m.properties, m.sort_order, m.period_start, m.period_end, m.time_index, m.lineage_id, m.formula
			FROM model.dimension_member m
			JOIN dim_map dm ON dm.old_id = m.dimension_id
			RETURNING id
		),
		-- 5. Copy dashboards (folder_id is remapped in Step F below, after
		-- folders themselves are copied)
		new_dashes AS (
			INSERT INTO model.dashboard_def (model_id, name, tags, category, revision_id, selector_bar, sort_order)
			SELECT model_id, name, tags, category, $2::uuid, selector_bar, sort_order
			FROM model.dashboard_def WHERE model_id=$1::uuid AND revision_id=$3::uuid
			RETURNING id AS new_id, name
		),
		-- 6. Copy widgets for the new dashboards
		new_widgets AS (
			INSERT INTO model.dashboard_widget
			  (dashboard_id, widget_type, ref_id, content, sort_order, col_start, col_span, pos_x, pos_y, size_w, size_h, title, show_title, widget_props)
			SELECT nd.new_id, w.widget_type, w.ref_id, w.content,
			       w.sort_order, w.col_start, w.col_span, w.pos_x, w.pos_y, w.size_w, w.size_h,
			       w.title, w.show_title, w.widget_props
			FROM new_dashes nd
			JOIN model.dashboard_def old_d
			  ON old_d.model_id=$1::uuid AND old_d.name=nd.name AND old_d.revision_id=$3::uuid
			JOIN model.dashboard_widget w ON w.dashboard_id = old_d.id
			RETURNING id
		)
		-- Reference all CTEs so PostgreSQL executes every INSERT branch
		SELECT
			(SELECT count(*) FROM new_metrics) +
			(SELECT count(*) FROM new_deps) +
			(SELECT count(*) FROM new_members) +
			(SELECT count(*) FROM new_dashes) +
			(SELECT count(*) FROM new_widgets)
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision structural copy failed: %w", err)
	}

	// Step A2: remap parent_dimension_id / parent_member_id in a SEPARATE Exec so
	// the mapping queries run against the now-inserted rows from Step A above
	// (see comment on new_members).
	if _, err := tx.Exec(ctx, `
		WITH dim_map AS (
			SELECT o.id AS old_id, n.id AS new_id
			FROM model.dimension_def o
			JOIN model.dimension_def n ON n.name = o.name AND n.revision_id = $2::uuid
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		dim_parent_fix AS (
			UPDATE model.dimension_def nd
			SET parent_dimension_id = pm.new_id
			FROM model.dimension_def od
			JOIN dim_map dm ON dm.old_id = od.id
			JOIN dim_map pm ON pm.old_id = od.parent_dimension_id
			WHERE nd.id = dm.new_id AND od.parent_dimension_id IS NOT NULL
			RETURNING nd.id
		),
		-- A copied revision must be fully self-contained (no references
		-- back into the source revision it was duplicated from), so
		-- source_dimension_id (the property-derived-dimension link,
		-- migration 055) is remapped the same way parent_dimension_id
		-- is above.
		dim_source_fix AS (
			UPDATE model.dimension_def nd
			SET source_dimension_id = sm.new_id
			FROM model.dimension_def od
			JOIN dim_map dm ON dm.old_id = od.id
			JOIN dim_map sm ON sm.old_id = od.source_dimension_id
			WHERE nd.id = dm.new_id AND od.source_dimension_id IS NOT NULL
			RETURNING nd.id
		),
		member_map AS (
			SELECT om.id AS old_id, nm.id AS new_id
			FROM model.dimension_member om
			JOIN dim_map dm ON dm.old_id = om.dimension_id
			JOIN model.dimension_member nm ON nm.dimension_id = dm.new_id AND nm.code = om.code
		),
		member_parent_fix AS (
			UPDATE model.dimension_member nmem
			SET parent_member_id = pmm.new_id
			FROM model.dimension_member omem
			JOIN member_map mm ON mm.old_id = omem.id
			JOIN member_map pmm ON pmm.old_id = omem.parent_member_id
			WHERE nmem.id = mm.new_id AND omem.parent_member_id IS NOT NULL
			RETURNING nmem.id
		)
		SELECT (SELECT count(*) FROM dim_parent_fix) + (SELECT count(*) FROM dim_source_fix) + (SELECT count(*) FROM member_parent_fix)
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision dimension-hierarchy remap failed: %w", err)
	}

	// Step A3: remap agg_rule='rate' operands, for the same self-containment
	// reason as A2. Step A's metric INSERT deliberately omits these two
	// columns, because the new metric they must point at does not exist until
	// that INSERT has run — copying the old ids verbatim would leave a copied
	// ratio reading the SOURCE revision's numerator and denominator, so it
	// would keep answering with the old revision's numbers while every other
	// metric moved on. Matched by name, exactly as metric_map does.
	if _, err := tx.Exec(ctx, `
		UPDATE model.metric_def nm
		SET agg_numerator_metric_id = (
		        SELECT n.id FROM model.metric_def n
		        WHERE n.model_id = nm.model_id AND n.revision_id = nm.revision_id
		          AND n.name = (SELECT o.name FROM model.metric_def o WHERE o.id = om.agg_numerator_metric_id)
		    ),
		    agg_denominator_metric_id = (
		        SELECT n.id FROM model.metric_def n
		        WHERE n.model_id = nm.model_id AND n.revision_id = nm.revision_id
		          AND n.name = (SELECT o.name FROM model.metric_def o WHERE o.id = om.agg_denominator_metric_id)
		    )
		FROM model.metric_def om
		WHERE nm.model_id = $1::uuid AND nm.revision_id = $2::uuid
		  AND om.model_id = $1::uuid AND om.revision_id = $3::uuid
		  AND om.name = nm.name
		  AND (om.agg_numerator_metric_id IS NOT NULL OR om.agg_denominator_metric_id IS NOT NULL)
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision ratio-operand remap failed: %w", err)
	}
	// Step A4: a pick-list holds members of the copy's own dimension.
	if err := modeledit.RemapPicklistDimensions(ctx, tx, modelID, newID, srcRevID); err != nil {
		return "", err
	}
	// Step A5: the metrics' own total rules, over the copy's dimensions.
	if err := modeledit.CopyMetricDimensionRules(ctx, tx, modelID, newID, srcRevID); err != nil {
		return "", err
	}

	// Step B: fact copy (user-entered values). dim_map must be rebuilt here
	// via a join since it's not shared across Exec calls. source_ref and
	// entered_at are copied verbatim (not defaulted) — dropping them here
	// used to misclassify every copied form-posted row as direct-entry
	// (source_ref becomes NULL), which then collapsed a summed
	// multi-record cell down to one arbitrary row's value via the grid
	// read's "latest direct entry wins" ORDER BY entered_at DESC. The
	// sibling internal/modeltransfer package documents this exact hazard
	// by name (FactsPolicy) and avoids it.
	//
	// The values are carried, not entered: a metric's input rules (migration
	// 173) do not refuse a value stored before a rule was added.
	if err := writeguard.SkipInputRules(ctx, tx, func() error {
		_, err := tx.Exec(ctx, `
		INSERT INTO runtime.fact_input
		  (model_id, revision_name, metric_id, dim_members, value, entered_by, revision_id, source_ref, entered_at, text_value, link_ref)
		SELECT
			fi.model_id, fi.revision_name,
			new_m.id,
			(SELECT COALESCE(jsonb_object_agg(new_d.id::text, kv.val), '{}'::jsonb)
			 FROM jsonb_each_text(fi.dim_members) kv(old_key, val)
			 JOIN model.dimension_def old_d ON old_d.id::text = kv.old_key
			 JOIN model.dimension_def new_d ON new_d.model_id = old_d.model_id
			                               AND new_d.name = old_d.name
			                               AND new_d.revision_id = $2::uuid),
			fi.value, fi.entered_by,
			$2::uuid,
			-- link_ref names a model link by its link_id, the same in
			-- every revision (migration 169): copied as it is.
			fi.source_ref, fi.entered_at, fi.text_value, fi.link_ref
		FROM runtime.fact_input fi
		JOIN model.metric_def old_m ON old_m.id = fi.metric_id
		JOIN model.metric_def new_m ON new_m.model_id = old_m.model_id
		                           AND new_m.name = old_m.name
		                           AND new_m.revision_id = $2::uuid
		WHERE fi.revision_id = $3::uuid AND fi.model_id = $1::uuid
	`, srcArgs...)
		return err
	}); err != nil {
		return "", fmt.Errorf("revision fact copy failed: %w", err)
	}

	// Step C: copy grid definitions with remapped metric/dimension IDs
	if _, err := tx.Exec(ctx, `
		WITH
		new_grids AS (
			INSERT INTO model.grid_def (model_id, name, revision_id, tags)
			SELECT model_id, name, $2::uuid, tags
			FROM model.grid_def WHERE model_id=$1::uuid AND revision_id=$3::uuid
			RETURNING id AS new_id, name
		),
		new_grid_metrics AS (
			INSERT INTO model.grid_metric (grid_id, metric_id, sort_order)
			SELECT ng.new_id, new_m.id, gm.sort_order
			FROM model.grid_metric gm
			JOIN model.grid_def old_g ON old_g.id = gm.grid_id AND old_g.revision_id = $3::uuid
			JOIN new_grids ng ON ng.name = old_g.name
			JOIN model.metric_def old_m ON old_m.id = gm.metric_id
			JOIN model.metric_def new_m ON new_m.model_id = old_m.model_id
			                          AND new_m.name = old_m.name
			                          AND new_m.revision_id = $2::uuid
			RETURNING grid_id
		),
		new_grid_dims AS (
			INSERT INTO model.grid_dimension (grid_id, dimension_id, display_level)
			SELECT ng.new_id, new_d.id, gd.display_level
			FROM model.grid_dimension gd
			JOIN model.grid_def old_g ON old_g.id = gd.grid_id AND old_g.revision_id = $3::uuid
			JOIN new_grids ng ON ng.name = old_g.name
			JOIN model.dimension_def old_d ON old_d.id = gd.dimension_id
			JOIN model.dimension_def new_d ON new_d.model_id = old_d.model_id
			                             AND new_d.name = old_d.name
			                             AND new_d.revision_id = $2::uuid
			RETURNING grid_id
		)
		SELECT (SELECT count(*) FROM new_grid_metrics) + (SELECT count(*) FROM new_grid_dims)
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision grid copy failed: %w", err)
	}

	// Step C2: remap rollup_source_grid_id in a separate Exec, same
	// reasoning as Step A2 — the referenced grid (e.g. Grid 1) and the
	// referencing grid (e.g. Grid 2) are both new rows from Step C
	// above, so this can't run in the same WITH query that inserted
	// them. A copied revision must be fully self-contained: Grid 2's
	// copy should mirror the copied Grid 1, never the source revision's.
	if _, err := tx.Exec(ctx, `
		WITH grid_map AS (
			SELECT o.id AS old_id, n.id AS new_id
			FROM model.grid_def o
			JOIN model.grid_def n ON n.name = o.name AND n.revision_id = $2::uuid
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		)
		UPDATE model.grid_def ng
		SET rollup_source_grid_id = sm.new_id
		FROM model.grid_def og
		JOIN grid_map gm ON gm.old_id = og.id
		JOIN grid_map sm ON sm.old_id = og.rollup_source_grid_id
		WHERE ng.id = gm.new_id AND og.rollup_source_grid_id IS NOT NULL
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision grid rollup-source remap failed: %w", err)
	}

	// Step D: copy dimension properties (typed member-attribute schemas,
	// model.dimension_property — distinct from the properties JSONB copied
	// with dimension_def in Step A).
	if _, err := tx.Exec(ctx, `
		INSERT INTO model.dimension_property (dimension_id, name, data_type, label)
		SELECT nd.id, p.name, p.data_type, p.label
		FROM model.dimension_property p
		JOIN model.dimension_def od ON od.id = p.dimension_id
		JOIN model.dimension_def nd ON nd.model_id = od.model_id AND nd.name = od.name AND nd.revision_id = $2::uuid
		WHERE od.model_id=$1::uuid AND od.revision_id=$3::uuid
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision dimension-property copy failed: %w", err)
	}

	// Step E: copy forms, their records, and form-metric mappings. Field
	// definitions embed dimension_id/metric_id refs and mapping rows embed
	// form/grid/metric/dimension refs — all remapped by name join against
	// the rows Steps A/C inserted. Unresolvable refs (e.g. a field
	// pointing at a dimension deleted from the source revision) are kept
	// as-is rather than dropped.
	if _, err := tx.Exec(ctx, `
		WITH
		dim_map AS (
			SELECT o.id AS old_id, n.id AS new_id
			FROM model.dimension_def o
			JOIN model.dimension_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		metric_map AS (
			SELECT o.id AS old_id, n.id AS new_id
			FROM model.metric_def o
			JOIN model.metric_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		new_forms AS (
			INSERT INTO model.form_def (model_id, name, label, fields, revision_id, own_records_only,
				edit_access, keeps_dimension_id, member_label_field, member_root_label, create_roles, member_label_with_code, delete_access, delete_roles, record_scope, existing_codes, editor_field, editor_roles)
			SELECT f.model_id, f.name, f.label,
				COALESCE((
					SELECT jsonb_agg(
						e.elem
						|| COALESCE((SELECT jsonb_build_object('dimension_id', dm.new_id::text) FROM dim_map dm WHERE dm.old_id::text = e.elem->>'dimension_id'), '{}'::jsonb)
						|| COALESCE((SELECT jsonb_build_object('metric_id', mm.new_id::text) FROM metric_map mm WHERE mm.old_id::text = e.elem->>'metric_id'), '{}'::jsonb)
						ORDER BY e.ord)
					FROM jsonb_array_elements(CASE WHEN jsonb_typeof(f.fields) = 'array' THEN f.fields ELSE '[]'::jsonb END) WITH ORDINALITY AS e(elem, ord)
				), '[]'::jsonb),
				$2::uuid, f.own_records_only,
				f.edit_access, (SELECT dm.new_id FROM dim_map dm WHERE dm.old_id = f.keeps_dimension_id),
				f.member_label_field, f.member_root_label, f.create_roles, f.member_label_with_code, f.delete_access, f.delete_roles, f.record_scope, f.existing_codes, f.editor_field, f.editor_roles
			FROM model.form_def f
			WHERE f.model_id=$1::uuid AND f.revision_id=$3::uuid
			RETURNING id AS new_id, name
		),
		form_map AS (
			SELECT o.id AS old_id, n.new_id
			FROM model.form_def o
			JOIN new_forms n ON n.name = o.name
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		new_records AS (
			INSERT INTO runtime.form_record (form_id, data, status, created_by)
			SELECT fm.new_id, rec.data, rec.status, rec.created_by
			FROM runtime.form_record rec
			JOIN form_map fm ON fm.old_id = rec.form_id
			RETURNING id
		),
		new_mappings AS (
			INSERT INTO model.form_metric_mapping
			  (model_id, form_id, grid_id, name, source_field, target_metric_id, aggregation,
			   posting_statuses, dimension_mappings, live_posting, revision_id, row_filter)
			SELECT fmm.model_id, fm.new_id,
				(SELECT ng.id FROM model.grid_def og
				 JOIN model.grid_def ng ON ng.model_id = og.model_id AND ng.name = og.name AND ng.revision_id = $2::uuid
				 WHERE og.id = fmm.grid_id),
				fmm.name, fmm.source_field,
				mm.new_id, fmm.aggregation, fmm.posting_statuses,
				COALESCE((
					SELECT jsonb_object_agg(COALESCE(dm.new_id::text, kv.key), kv.value)
					FROM jsonb_each(fmm.dimension_mappings) kv
					LEFT JOIN dim_map dm ON dm.old_id::text = kv.key
				), '{}'::jsonb),
				fmm.live_posting, $2::uuid, fmm.row_filter
			FROM model.form_metric_mapping fmm
			JOIN form_map fm ON fm.old_id = fmm.form_id
			JOIN metric_map mm ON mm.old_id = fmm.target_metric_id
			RETURNING id
		)
		SELECT
			(SELECT count(*) FROM new_forms) +
			(SELECT count(*) FROM new_records) +
			(SELECT count(*) FROM new_mappings)
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision form copy failed: %w", err)
	}

	// Step E2: point the copied form-posted facts (Step B copied source_ref
	// verbatim — see the comment there for why it must not be NULLed) at
	// the NEW revision's mapping instead of the source revision's. Left
	// verbatim, every copied revision's form-posted rows referenced a
	// mapping in a different revision: a model export of that revision
	// tagged them with a mapping ID that wasn't in the package and the
	// import silently dropped them (found live, 2026-09-10), and a re-post
	// from the copied mapping could not find and replace its own rows.
	// Same snapshot-visibility reason as Step A2 for being a separate Exec.
	if _, err := tx.Exec(ctx, `
		UPDATE runtime.fact_input nf
		SET source_ref = n.id
		FROM model.form_metric_mapping o
		JOIN model.form_def od ON od.id = o.form_id
		JOIN model.form_def nd ON nd.model_id = od.model_id AND nd.name = od.name AND nd.revision_id = $2::uuid
		JOIN model.form_metric_mapping n ON n.form_id = nd.id AND n.name = o.name AND n.source_field = o.source_field
		WHERE nf.model_id = $1::uuid AND nf.revision_id = $2::uuid
		  AND nf.source_ref = o.id AND o.id <> n.id
	`, modelID, newID); err != nil {
		return "", fmt.Errorf("revision fact source_ref remap failed: %w", err)
	}

	// The model check's ignored findings: keyed by names, they hold for the
	// copy as they are.
	if _, err := tx.Exec(ctx, `
		INSERT INTO model.check_ignore (revision_id, key, rule, reason, ignored_by, ignored_at)
		SELECT $2::uuid, key, rule, reason, ignored_by, ignored_at
		FROM model.check_ignore WHERE revision_id = $3::uuid AND $1::uuid IS NOT NULL
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision model-check ignores copy failed: %w", err)
	}
	// The workbook reconciliation: workbook, map and cases (names, not
	// ids), without the source's last run.
	if _, err := tx.Exec(ctx, `
		INSERT INTO model.reconciliation (revision_id, file_name, workbook, uploaded_by, uploaded_at, map, cases)
		SELECT $2::uuid, file_name, workbook, uploaded_by, uploaded_at, map, cases
		FROM model.reconciliation WHERE revision_id = $3::uuid AND $1::uuid IS NOT NULL
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision reconciliation copy failed: %w", err)
	}

	// Step F: copy dashboard folders, then remap folder parents and the
	// copied dashboards' folder assignments. Two Execs for the same
	// snapshot-visibility reason as Step A2.
	if _, err := tx.Exec(ctx, `
		INSERT INTO model.dashboard_folder (model_id, name, revision_id)
		SELECT model_id, name, $2::uuid
		FROM model.dashboard_folder WHERE model_id=$1::uuid AND revision_id=$3::uuid
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision dashboard-folder copy failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		WITH folder_map AS (
			SELECT o.id AS old_id, n.id AS new_id
			FROM model.dashboard_folder o
			JOIN model.dashboard_folder n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		parent_fix AS (
			UPDATE model.dashboard_folder nf
			SET parent_id = pm.new_id
			FROM model.dashboard_folder ofo
			JOIN folder_map fmap ON fmap.old_id = ofo.id
			JOIN folder_map pm ON pm.old_id = ofo.parent_id
			WHERE nf.id = fmap.new_id AND ofo.parent_id IS NOT NULL
			RETURNING nf.id
		),
		dash_folder_fix AS (
			UPDATE model.dashboard_def nd
			SET folder_id = fmap.new_id
			FROM model.dashboard_def od
			JOIN folder_map fmap ON fmap.old_id = od.folder_id
			WHERE od.model_id=$1::uuid AND od.revision_id=$3::uuid
			  AND nd.model_id = od.model_id AND nd.name = od.name AND nd.revision_id = $2::uuid
			RETURNING nd.id
		)
		SELECT (SELECT count(*) FROM parent_fix) + (SELECT count(*) FROM dash_folder_fix)
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision dashboard-folder remap failed: %w", err)
	}

	// Step G: copy integrations. A connector names its target twice — the
	// target_id column and config.target_id, the copy its runs read and
	// write (integration.Config.TargetID) — and both are pointed at the new
	// revision's copy of the row, of whichever kind: grid, form, dashboard,
	// dimension or metric, matched by name as the steps above match them
	// (idmap). Every other top-level *_id field of the config goes through
	// the same map; the rest of the config is the external system's. Copied
	// verbatim, a connector in the new revision wrote into the source one.
	// A target in another revision of the model — what a copy made before
	// this remap still holds — is pointed at this revision's copy too, as
	// the model export does (resolveSiblingRefs); an ID naming no such row
	// is left as it is. The connector's own settings (direction, connection,
	// status, tags, description, test state) travel with it.
	// internal/aiassistant's createRevision runs the same statement.
	if _, err := tx.Exec(ctx, `
		WITH idmap(kind, old_id, new_id) AS (
			          SELECT 'grid', o.id, n.id FROM model.grid_def o
			            JOIN model.grid_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			           WHERE o.model_id = $1::uuid AND o.revision_id <> $2::uuid
			UNION ALL SELECT 'form', o.id, n.id FROM model.form_def o
			            JOIN model.form_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			           WHERE o.model_id = $1::uuid AND o.revision_id <> $2::uuid
			UNION ALL SELECT 'dashboard', o.id, n.id FROM model.dashboard_def o
			            JOIN model.dashboard_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			           WHERE o.model_id = $1::uuid AND o.revision_id <> $2::uuid
			UNION ALL SELECT 'dimension', o.id, n.id FROM model.dimension_def o
			            JOIN model.dimension_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			           WHERE o.model_id = $1::uuid AND o.revision_id <> $2::uuid
			UNION ALL SELECT 'metric', o.id, n.id FROM model.metric_def o
			            JOIN model.metric_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			           WHERE o.model_id = $1::uuid AND o.revision_id <> $2::uuid
		)
		-- A model link keeps link_id, its source columns and its owner: its source is
		-- another model, which a revision copy does not remap (migration 126).
		INSERT INTO model.integration_def (model_id, revision_id, name, description, type, target_type, target_id, config,
		                                   status, tags, direction, enabled, connection_id, config_version,
		                                   last_tested_hash, last_tested_at,
		                                   link_id, source_model_id, source_enabled, source_switched_by, source_switched_at, link_owner)
		SELECT i.model_id, $2::uuid, i.name, i.description, i.type, i.target_type,
			COALESCE((SELECT m.new_id FROM idmap m WHERE m.old_id = i.target_id
			          ORDER BY m.kind = COALESCE(NULLIF(i.target_type,''), 'grid') DESC LIMIT 1),
			         CASE WHEN `+integration.RevisionlessTargetSQL("i.target_id::text", "i.model_id")+` THEN i.target_id END),
			CASE WHEN jsonb_typeof(i.config) = 'object' THEN COALESCE((
				SELECT jsonb_object_agg(e.key, COALESCE((
					SELECT to_jsonb(m.new_id::text) FROM idmap m
					 WHERE e.key LIKE '%\_id' AND jsonb_typeof(e.value) = 'string'
					   AND replace(m.old_id::text, '-', '') = lower(regexp_replace(btrim(e.value #>> '{}'), '^urn:uuid:|[{}-]', '', 'gi'))
					 ORDER BY m.kind = CASE WHEN e.key = 'target_id'
					                        THEN COALESCE(NULLIF(i.config->>'target_type',''), NULLIF(i.target_type,''), 'grid')
					                        ELSE regexp_replace(e.key, '^(.*_)?([^_]+)_id$', '\2') END DESC
					 LIMIT 1),
				CASE WHEN e.key = 'target_id' AND jsonb_typeof(e.value) = 'string'
				          AND NOT `+integration.RevisionlessTargetSQL("(e.value #>> '{}')", "i.model_id")+`
				     THEN 'null'::jsonb ELSE e.value END))
				FROM jsonb_each(i.config) e), i.config)
			ELSE i.config END,
			i.status, i.tags, i.direction, i.enabled, i.connection_id, i.config_version,
			i.last_tested_hash, i.last_tested_at,
			i.link_id, i.source_model_id, i.source_enabled, i.source_switched_by, i.source_switched_at, i.link_owner
		FROM model.integration_def i
		WHERE i.model_id=$1::uuid AND i.revision_id=$3::uuid
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision integration copy failed: %w", err)
	}
	if _, err := tx.Exec(ctx, integration.CopySchedulesSQL, srcArgs...); err != nil {
		return "", fmt.Errorf("revision connector schedule copy failed: %w", err)
	}
	// A copy whose only change is its remapped target keeps its source's
	// test (TestedOrRemappedCopy): the target is in the test's hash.
	if err := integration.NewStoreOn(tx).CarryRemappedTests(ctx, modelID, newID); err != nil {
		return "", fmt.Errorf("revision connector tests: %w", err)
	}

	// Step H: copy workflow definitions and automation rules (application-
	// scoped, resolved through this model's application). context_schema
	// entries binding a context variable to a dimension are remapped to
	// the new revision's dimension; rules' workflow/form/grid/integration
	// refs are remapped the same way. A rule scoped to one connector
	// (source_integration_id) points at the copy of it Step G made: left
	// NULL it fired on EVERY connector's run. Connector names are not
	// unique, so a ref with no single same-named copy keeps its value: it
	// stays scoped rather than widening to "any" or failing the copy. A
	// schedule rule carries its cron settings (a schedule rule without
	// cron_expr fails automation_rule_schedule_cron_chk, which failed the
	// whole duplication); next_fire_at stays NULL, so the copy is not
	// armed: the scheduler arms a revision's schedule rules once it is live
	// and disarms them when another one is (armActiveSchedules).
	// internal/aiassistant's createRevision runs the same statement.
	if _, err := tx.Exec(ctx, `
		WITH
		dim_map AS (
			SELECT o.id AS old_id, n.id AS new_id
			FROM model.dimension_def o
			JOIN model.dimension_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			WHERE o.model_id=$1::uuid AND o.revision_id=$3::uuid
		),
		app AS (SELECT application_id FROM core.model WHERE id=$1::uuid),
		new_wfs AS (
			INSERT INTO workflow.workflow_def
			  (application_id, name, description, trigger_event, subject_type, subject_config, steps,
			   status, created_by, updated_by, published_at, archived_at, context_schema, revision_id,
			   single_active_instance, approver_may_start, start_roles, reopen_roles)
			SELECT wd.application_id, wd.name, wd.description, wd.trigger_event, wd.subject_type,
				-- subject_config binds the workflow to a form ({"form_id"}) or a
				-- grid metric ({"grid_id","metric_id"}) of THIS revision; copied
				-- verbatim it kept pointing at the source revision's objects.
				COALESCE(wd.subject_config, '{}'::jsonb)
				|| COALESCE((SELECT jsonb_build_object('form_id', nfd.id::text) FROM model.form_def ofd
				             JOIN model.form_def nfd ON nfd.model_id = ofd.model_id AND nfd.name = ofd.name AND nfd.revision_id = $2::uuid
				             WHERE ofd.id::text = wd.subject_config->>'form_id'), '{}'::jsonb)
				|| COALESCE((SELECT jsonb_build_object('grid_id', ngd.id::text) FROM model.grid_def ogd
				             JOIN model.grid_def ngd ON ngd.model_id = ogd.model_id AND ngd.name = ogd.name AND ngd.revision_id = $2::uuid
				             WHERE ogd.id::text = wd.subject_config->>'grid_id'), '{}'::jsonb)
				|| COALESCE((SELECT jsonb_build_object('metric_id', nmd.id::text) FROM model.metric_def omd
				             JOIN model.metric_def nmd ON nmd.model_id = omd.model_id AND nmd.name = omd.name AND nmd.revision_id = $2::uuid
				             WHERE omd.id::text = wd.subject_config->>'metric_id'), '{}'::jsonb),
				wd.steps,
				wd.status, wd.created_by, wd.updated_by, wd.published_at, wd.archived_at,
				COALESCE((
					SELECT jsonb_agg(
						e.elem
						|| COALESCE((SELECT jsonb_build_object('dimension_id', dm.new_id::text) FROM dim_map dm WHERE dm.old_id::text = e.elem->>'dimension_id'), '{}'::jsonb)
						ORDER BY e.ord)
					FROM jsonb_array_elements(wd.context_schema) WITH ORDINALITY AS e(elem, ord)
				), '[]'::jsonb),
				$2::uuid,
				wd.single_active_instance, wd.approver_may_start, wd.start_roles, wd.reopen_roles
			FROM workflow.workflow_def wd
			WHERE wd.application_id = (SELECT application_id FROM app)
			  AND wd.revision_id = $3::uuid
			RETURNING id AS new_id, name
		),
		wf_map AS (
			SELECT o.id AS old_id, n.new_id
			FROM workflow.workflow_def o
			JOIN new_wfs n ON n.name = o.name
			WHERE o.application_id = (SELECT application_id FROM app)
			  AND o.revision_id = $3::uuid
		),
		new_rules AS (
			INSERT INTO workflow.automation_rule
			  (application_id, name, description, trigger_type, workflow_name, enabled,
			   workflow_def_id, source_form_id, source_grid_id, source_integration_id,
			   cron_expr, timezone, misfire_policy, max_retries, retry_backoff_seconds, fires_on_import, watch_fields,
			   action, forecast, optimisation, advisor, trigger_config, saved_by, revision_id)
			SELECT ar.application_id, ar.name, ar.description, ar.trigger_type, ar.workflow_name, ar.enabled,
				wm.new_id,
				(SELECT nf.id FROM model.form_def ofd
				 JOIN model.form_def nf ON nf.model_id = ofd.model_id AND nf.name = ofd.name AND nf.revision_id = $2::uuid
				 WHERE ofd.id = ar.source_form_id),
				(SELECT ng.id FROM model.grid_def og
				 JOIN model.grid_def ng ON ng.model_id = og.model_id AND ng.name = og.name AND ng.revision_id = $2::uuid
				 WHERE og.id = ar.source_grid_id),
				COALESCE((SELECT min(ni.id::text)::uuid FROM model.integration_def oi
				          JOIN model.integration_def ni ON ni.model_id = oi.model_id AND ni.name = oi.name AND ni.revision_id = $2::uuid
				          WHERE oi.id = ar.source_integration_id AND oi.model_id = $1::uuid
				          HAVING count(*) = 1), ar.source_integration_id),
				ar.cron_expr, ar.timezone, ar.misfire_policy, ar.max_retries, ar.retry_backoff_seconds, ar.fires_on_import, ar.watch_fields,
				ar.action, ar.forecast, ar.optimisation, ar.advisor, ar.trigger_config, ar.saved_by,
				$2::uuid
			FROM workflow.automation_rule ar
			LEFT JOIN wf_map wm ON wm.old_id = ar.workflow_def_id
			WHERE ar.application_id = (SELECT application_id FROM app)
			  AND ar.revision_id = $3::uuid
			RETURNING id
		)
		SELECT (SELECT count(*) FROM new_wfs) + (SELECT count(*) FROM new_rules)
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision workflow/automation copy failed: %w", err)
	}

	// Step I: remap dashboard_widget.ref_id to the new revision's copy of
	// whatever it points at. Must run LAST — ref_id can point at a grid
	// (widget_type grid/chart/import — "import" resolves against grid_def
	// too, not integration_def, confirmed against
	// web/src/consoles/business/DashboardWidgets.tsx's ImportWidget), a
	// form, a metric, an integration, or an automation rule, and none of
	// those have their new-revision copies until Steps C/E/G/H above have
	// all run. Widgets are copied verbatim in Step A (before any of those
	// exist yet), so this step corrects ref_id afterward instead. Widgets
	// have no name, so old→new correlation uses
	// (dashboard, widget_type, sort_order) via the dashboard name-map;
	// unresolvable refs are left as-is via COALESCE, same tolerance Step E
	// already documents for form fields pointing at a deleted dimension.
	if _, err := tx.Exec(ctx, `
		WITH
		app AS (SELECT application_id FROM core.model WHERE id=$1::uuid),
		dash_map AS (
			SELECT od.id AS old_id, nd.id AS new_id
			FROM model.dashboard_def od
			JOIN model.dashboard_def nd ON nd.model_id = od.model_id AND nd.name = od.name AND nd.revision_id = $2::uuid
			WHERE od.model_id=$1::uuid AND od.revision_id=$3::uuid
		),
		-- The copied widget still holds the source revision's ref_id, so it
		-- is read off the copy itself. Matching old to new widgets by
		-- (type, sort_order) paired every KPI tile with every other when they
		-- shared a sort_order (0 for every widget added), and all of them
		-- came out pointing at one metric.
		widget_map AS (
			SELECT nw.id AS new_widget_id, nw.widget_type, nw.ref_id AS old_ref_id
			FROM model.dashboard_widget nw
			JOIN dash_map dm ON dm.new_id = nw.dashboard_id
			WHERE nw.ref_id IS NOT NULL AND nw.ref_id <> ''
		),
		remap AS (
			UPDATE model.dashboard_widget w
			SET ref_id = COALESCE(
				(SELECT ng.id::text FROM model.grid_def og
				 JOIN model.grid_def ng ON ng.model_id = og.model_id AND ng.name = og.name AND ng.revision_id = $2::uuid
				 WHERE og.id::text = wm.old_ref_id AND wm.widget_type IN ('grid', 'chart', 'import', 'forecast', 'optimisation')),
				(SELECT nf.id::text FROM model.form_def ofd
				 JOIN model.form_def nf ON nf.model_id = ofd.model_id AND nf.name = ofd.name AND nf.revision_id = $2::uuid
				 WHERE ofd.id::text = wm.old_ref_id AND wm.widget_type IN ('form', 'board', 'gantt')),
				(SELECT nm.id::text FROM model.metric_def om
				 JOIN model.metric_def nm ON nm.model_id = om.model_id AND nm.name = om.name AND nm.revision_id = $2::uuid
				 WHERE om.id::text = wm.old_ref_id AND wm.widget_type = 'metric_kpi'),
				(SELECT ni.id::text FROM model.integration_def oi
				 JOIN model.integration_def ni ON ni.model_id = oi.model_id AND ni.name = oi.name AND ni.revision_id = $2::uuid
				 WHERE oi.id::text = wm.old_ref_id AND wm.widget_type = 'integration_button'),
				(SELECT nr.id::text FROM workflow.automation_rule oar
				 JOIN workflow.automation_rule nr ON nr.application_id = oar.application_id AND nr.name = oar.name AND nr.revision_id = $2::uuid
				 WHERE oar.id::text = wm.old_ref_id AND wm.widget_type = 'automation_button'
				   AND oar.application_id = (SELECT application_id FROM app)),
				wm.old_ref_id
			)
			FROM widget_map wm
			WHERE w.id = wm.new_widget_id
			RETURNING w.id
		)
		SELECT count(*) FROM remap
	`, srcArgs...); err != nil {
		return "", fmt.Errorf("revision dashboard-widget ref_id remap failed: %w", err)
	}

	// Step J: remap the metric/dimension IDs that live INSIDE
	// dashboard_widget.widget_props. Step I above covers ref_id only, but a
	// chart widget also stores its plotted dimension, its series metrics and
	// its saved context defaults in the JSON blob, and a metric_kpi widget
	// stores the dimension it is scoped to — all of them revision-scoped rows
	// that Step A gave new IDs. A stale chart config is rejected outright by
	// the chart endpoint; a stale kpi_scope fails silently, showing the
	// metric's whole-model total in a widget that promised one member's.
	// Done in Go rather than as jsonb surgery so the rewrite stays readable
	// and shares one implementation with the package-import path.
	{
		metricMap, err := loadRevisionNameMap(ctx, tx,
			`SELECT o.id::text, n.id::text FROM model.metric_def o
			 JOIN model.metric_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			 WHERE o.model_id = $1::uuid AND o.revision_id = $3::uuid`, srcArgs)
		if err != nil {
			return "", fmt.Errorf("revision widget-props metric map failed: %w", err)
		}
		dimMap, err := loadRevisionNameMap(ctx, tx,
			`SELECT o.id::text, n.id::text FROM model.dimension_def o
			 JOIN model.dimension_def n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			 WHERE o.model_id = $1::uuid AND o.revision_id = $3::uuid`, srcArgs)
		if err != nil {
			return "", fmt.Errorf("revision widget-props dimension map failed: %w", err)
		}

		type widgetProps struct {
			id    string
			props []byte
		}
		var pending []widgetProps
		propRows, err := tx.Query(ctx, `
			SELECT w.id::text, w.widget_props
			FROM model.dashboard_widget w
			JOIN model.dashboard_def d ON d.id = w.dashboard_id
			WHERE d.model_id = $1::uuid AND d.revision_id = $2::uuid AND w.widget_props IS NOT NULL
		`, modelID, newID)
		if err != nil {
			return "", fmt.Errorf("revision widget-props load failed: %w", err)
		}
		for propRows.Next() {
			var wp widgetProps
			if err := propRows.Scan(&wp.id, &wp.props); err != nil {
				propRows.Close()
				return "", fmt.Errorf("revision widget-props scan failed: %w", err)
			}
			pending = append(pending, wp)
		}
		propRows.Close()
		if err := propRows.Err(); err != nil {
			return "", fmt.Errorf("revision widget-props load failed: %w", err)
		}

		for _, wp := range pending {
			remapped, changed := modeltransfer.RemapWidgetPropsIDs(wp.props, metricMap, dimMap)
			if !changed {
				continue
			}
			if _, err := tx.Exec(ctx,
				`UPDATE model.dashboard_widget SET widget_props = $2::jsonb WHERE id = $1::uuid`,
				wp.id, string(remapped)); err != nil {
				return "", fmt.Errorf("revision widget-props remap failed: %w", err)
			}
		}

		// A dashboard's selector bar names its dimensions by id too.
		if err := modeltransfer.RemapRevisionSelectorBars(ctx, tx, modelID, newID, dimMap, metricMap); err != nil {
			return "", fmt.Errorf("revision selector-bar remap failed: %w", err)
		}
	}
	// Tables keep who edits them and the dimension they keep.
	if err := modeltransfer.RemapRevisionTables(ctx, tx, modelID, newID, srcRevID); err != nil {
		return "", fmt.Errorf("revision table settings remap failed: %w", err)
	}
	// The forecasts its rules and "Run forecast" steps run read its own grids.
	if err := modeltransfer.RemapRevisionForecasts(ctx, tx, modelID, newID, srcRevID); err != nil {
		return "", fmt.Errorf("revision forecast remap failed: %w", err)
	}

	// Step K: carry business-role dashboard grants onto the copies. Business
	// users only ever see dashboards belonging to their model's ACTIVE
	// revision, so without this the first activation of a duplicated revision
	// revokes every dashboard from everyone at once — silently, since an
	// empty grant set is indistinguishable from "no dashboards yet".
	// Old→new correlation is by dashboard name, the same key Steps F and I
	// already use; the live revision's grants win where it has the
	// dashboard (modeltransfer.CopyDashboardGrantsSQL).
	if _, err := tx.Exec(ctx, modeltransfer.CopyDashboardGrantsSQL, srcArgs...); err != nil {
		return "", fmt.Errorf("revision dashboard-grant copy failed: %w", err)
	}

	return newID, nil
}

// loadRevisionNameMap runs a two-column (old_id, new_id) mapping query
// against the duplication transaction and collects it into a map. The query
// takes duplicateRevision's standard $1=modelID/$2=newRevisionID/$3=sourceRevisionID
// argument triple.
func loadRevisionNameMap(ctx context.Context, tx pgx.Tx, query string, args []any) (map[string]string, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var oldID, newID string
		if err := rows.Scan(&oldID, &newID); err != nil {
			return nil, err
		}
		out[oldID] = newID
	}
	return out, rows.Err()
}

// activateRevision makes revisionID its model's active revision. Returns
// the model ID so callers that already need it (audit logging, etc.) don't
// have to look it up again.
func (h *handler) activateRevision(ctx context.Context, revisionID string) (modelID string, err error) {
	if err := h.db.QueryRow(ctx, `SELECT model_id::text FROM model.revision WHERE id=$1::uuid`, revisionID).Scan(&modelID); err != nil {
		return "", fmt.Errorf("revision not found")
	}
	// Dimensional time validation (spec §4.4): a revision cannot become
	// active while a time-series metric has no (or more than one) time
	// dimension, reads a series on another calendar, or sits in a cycle
	// time does not break. Formula save cannot check these — a metric's
	// dimensions come from grid placement — so publication does.
	if err := metricformula.ValidateTime(ctx, h.db.For(ctx), modelID, revisionID); err != nil {
		return "", err
	}
	if _, err := h.db.Exec(ctx, `
		UPDATE core.model
		SET active_revision_id   = $2::uuid,
		    active_revision_name = (SELECT name FROM model.revision WHERE id=$2::uuid)
		WHERE id=$1::uuid
	`, modelID, revisionID); err != nil {
		return "", err
	}
	if err := h.remapAccessRulesToRevision(ctx, modelID, revisionID); err != nil {
		return "", fmt.Errorf("remap access rules: %w", err)
	}
	// A revision can reach activation with calculated values nothing
	// computed: an AI draft (its member, property and formula writes never
	// recalculate — write_executor has no scheduler) or a duplicate (the copy
	// skips calc_result). Every door to activation — this one serves both the
	// developer's activate and the AI promote-draft — recomputes the whole
	// revision once, so what becomes live is what its definitions say
	// (contract C8).
	h.recalcRevisionInBackground(ctx, modelID, revisionID)
	return modelID, nil
}

// renameRevision is modeledit.RenameRevision on the request's database.
func (h *handler) renameRevision(ctx context.Context, id, name string, description *string) (string, error) {
	return modeledit.RenameRevision(ctx, h.db.For(ctx), "", id, name, description)
}

// renameRevisionStatus is the status of each of modeledit.RenameRevision's
// refusals.
func renameRevisionStatus(err error) int {
	switch {
	case errors.Is(err, modeledit.ErrRevisionNameTaken):
		return http.StatusConflict
	case errors.Is(err, modeledit.ErrRevisionNameEmpty):
		return http.StatusBadRequest
	case errors.Is(err, modeledit.ErrRevisionNotFound):
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

// remapAccessRulesToRevision is writeguard.RemapRulesToRevision on the
// request's database.
func (h *handler) remapAccessRulesToRevision(ctx context.Context, modelID, revisionID string) error {
	return writeguard.RemapRulesToRevision(ctx, h.db.For(ctx), modelID, revisionID)
}

func (h *handler) developerRevisionAction(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/developer/revisions/")
	parts := strings.SplitN(tail, "/", 2)
	id := parts[0]
	subPath := ""
	if len(parts) == 2 {
		subPath = parts[1]
	}
	ctx := r.Context()

	// Activating a revision decides which definitions every user of
	// that model sees, so an unscoped {id} here was a cross-tenant WRITE, not
	// just a read.
	if !h.requireResourceAccess(w, r, "revision", id) {
		return
	}

	if subPath == "activate" && r.Method == http.MethodPut {
		if _, err := h.activateRevision(ctx, id); err != nil {
			if metricformula.IsValidationError(err) {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			jsonErr(w, err, http.StatusNotFound)
			return
		}
		act, _ := h.resolveActor(ctx, r)
		actorID, actorRole := "", ""
		if act != nil {
			actorID, actorRole = act.UserID, strings.Join(act.Roles, ",")
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventRevisionActivated,
			ActorUserID: actorID, ActorRole: actorRole,
			ResourceType: "revision", ResourceID: id, RevisionID: id,
		})
		jsonOK(w, map[string]string{"status": "activated"})
		return
	}

	if subPath == "" && r.Method == http.MethodPatch {
		var body struct {
			Name        string  `json:"name"`
			Description *string `json:"description"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		name, err := h.renameRevision(ctx, id, body.Name, body.Description)
		if err != nil {
			jsonErr(w, err, renameRevisionStatus(err))
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventRevisionUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ResourceType: "revision", ResourceID: id, RevisionID: id,
				Metadata: map[string]string{"name": name},
			})
		}
		jsonOK(w, map[string]string{"id": id, "name": name})
		return
	}

	if r.Method != http.MethodDelete {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	// Prevent deleting the active revision
	var isActive bool
	_ = h.db.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM core.model WHERE active_revision_id=$1::uuid
		)`, id).Scan(&isActive)
	if isActive {
		jsonErr(w, fmt.Errorf("cannot delete the active revision"), http.StatusConflict)
		return
	}
	var revModelID string
	_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.revision WHERE id=$1::uuid`, id).Scan(&revModelID)
	if err := h.deleteAndRemeasure(ctx, h.customerOfModel(ctx, revModelID), `DELETE FROM model.revision WHERE id=$1::uuid`, id); err != nil {
		jsonErr(w, err, deleteStatus(err))
		return
	}
	delAct, _ := h.resolveActor(ctx, r)
	delActorID, delActorRole := "", ""
	if delAct != nil {
		delActorID, delActorRole = delAct.UserID, strings.Join(delAct.Roles, ",")
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventRevisionDeleted,
		ActorUserID: delActorID, ActorRole: delActorRole,
		// RevisionID intentionally left unset: the FK on audit_event.revision_id
		// (migration 060) would reject a reference to the revision this same
		// row is announcing the deletion of. resource_id already carries it
		// (plain TEXT, no FK) — that's the durable record of which revision
		// this was.
		ResourceType: "revision", ResourceID: id,
	})
	jsonOK(w, map[string]string{"status": "deleted"})
}

// ── /api/developer/model ─────────────────────────────────────────────────────

// optionalTags is tags.Clean for a PATCH field: nil (tags not sent) stays nil
// so `tags = COALESCE($n, tags)` keeps what the row has.
func optionalTags(in *[]string) []string {
	if in == nil {
		return nil
	}
	return tags.Clean(*in)
}

type devMetric struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Label          string  `json:"label"`
	LabelSet       bool    `json:"label_set"` // a label stored on the metric, not derived from its name
	IsInput        bool    `json:"is_input"`
	Formula        *string `json:"formula,omitempty"`
	AggRule        string  `json:"agg_rule"`
	Format         string  `json:"format"`
	FormatDecimals int     `json:"format_decimals"`
	FormatCurrency string  `json:"format_currency"`
	// BlankAsZero: as metricRow's.
	BlankAsZero bool `json:"blank_as_zero"`
	// PercentFraction: as metricRow's.
	PercentFraction bool `json:"percent_fraction,omitempty"`
	// TimeSummary is how the metric aggregates across a time dimension
	// (spec §3.3); agg_rule stays the rule for every other dimension.
	TimeSummary string `json:"time_summary"`
	// Operands for agg_rule "rate", so the console can show which two metrics
	// the ratio currently divides.
	AggNumeratorMetricID   string `json:"agg_numerator_metric_id,omitempty"`
	AggDenominatorMetricID string `json:"agg_denominator_metric_id,omitempty"`
	// PicklistDimensionID: the dimension a pick-list metric's cells hold
	// members of (format "picklist").
	PicklistDimensionID string `json:"picklist_dimension_id,omitempty"`
	// PicklistAllowParents: its cells may hold a member with members under it.
	PicklistAllowParents bool `json:"picklist_allow_parents,omitempty"`
	// HighlightRules tint its cells (metricformula.HighlightRule).
	HighlightRules json.RawMessage `json:"highlight_rules"`
	// ClosedWhen: the cells that take no input (metricformula.ClosedRule).
	ClosedWhen json.RawMessage `json:"closed_when"`
	// RowStyle: "total" draws the metric's row as a total; "" as any row.
	RowStyle string `json:"row_style"`
	// ApprovalWatch: approved runs keep its figures and report when they
	// change (migration 189); false for a view that moves with the calendar.
	ApprovalWatch bool `json:"approval_watch"`
	// InputRules: the values its cells accept (metricformula.InputRules),
	// {} for any.
	InputRules json.RawMessage `json:"input_rules"`
	// DimensionRules: its own total rules by dimension id (migration 174),
	// {} for none: the dimensions' rules apply.
	DimensionRules json.RawMessage `json:"dimension_rules"`
	DependsOn      []string        `json:"depends_on"`
	DependedBy     []string        `json:"depended_by"`
	// Tags: free-form labels the developer console filters by.
	Tags []string `json:"tags"`
	// CalcError is set when this metric's most recent calculation attempt
	// failed (runtime.metric_partition_state.status='error') — e.g. a
	// formula referencing an identifier that no longer resolves after a
	// rename. RecalcAffected already persists this via Store.MarkError,
	// but nothing read it back out before, so a frozen calc value had no
	// visible indication anything was wrong.
	CalcError *string `json:"calc_error,omitempty"`
}

type devModelResponse struct {
	AppName   string `json:"app_name"`
	ModelName string `json:"model_name"`
	ModelID   string `json:"model_id"`
	// PercentMode: how the model's percentage metrics hold their values,
	// "units" (25 is 25%) or "fractions" (0.25 is 25%; migration 208).
	PercentMode string      `json:"percent_mode"`
	Metrics     []devMetric `json:"metrics"`
}

func (h *handler) developerModel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	var appName, modelName, percentMode string
	if err := h.db.QueryRow(ctx, `
		SELECT a.name, m.name, m.percent_mode
		FROM core.application a
		JOIN core.model m ON m.application_id = a.id
		WHERE m.id = $1::uuid
	`, modelID).Scan(&appName, &modelName, &percentMode); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	// Filter by the requested revision; when none specified, show all metrics for the model
	revisionID := r.URL.Query().Get("revision_id")
	// A revision deleted since — alone, or with its model — is a 404, which
	// is what makes the console drop it as the working revision. It used to
	// answer the application's default model with no metrics, so the console
	// went on showing the deleted model's revision with nothing in it
	// (reported 2026-10-29).
	if !h.requireRevisionInModel(w, r, revisionID, modelID) {
		return
	}
	revFilter := `TRUE`
	revArgs := []any{modelID}
	if revisionID != "" {
		revFilter = `m.revision_id = $2::uuid`
		revArgs = []any{modelID, revisionID}
	}
	rows, err := h.db.Query(ctx, `
		SELECT m.id::text, m.name, m.is_input, m.formula, m.agg_rule,
		       COALESCE(m.agg_numerator_metric_id::text,''), COALESCE(m.agg_denominator_metric_id::text,''),
		       m.format, m.format_decimals, m.format_currency, m.time_summary, m.tags,
		       COALESCE(m.picklist_dimension_id::text,''), m.picklist_allow_parents, m.highlight_rules, m.closed_when, m.row_style, m.approval_watch, m.input_rules, m.blank_as_zero,
		       COALESCE((SELECT jsonb_object_agg(r.dimension_id::text, r.rule) FROM model.metric_dimension_rule r WHERE r.metric_id = m.id), '{}'::jsonb),
		       COALESCE(
		           (SELECT string_agg(dep.name, ',')
		            FROM model.calc_dependency cd
		            JOIN model.metric_def dep ON dep.id = cd.depends_on_metric_id
		            WHERE cd.metric_id = m.id), ''
		       ) AS depends_on,
		       COALESCE(
		           (SELECT string_agg(parent.name, ',')
		            FROM model.calc_dependency cd2
		            JOIN model.metric_def parent ON parent.id = cd2.metric_id
		            WHERE cd2.depends_on_metric_id = m.id), ''
		       ) AS depended_by,
		       (SELECT s.error FROM runtime.metric_partition_state s
		        WHERE s.metric_id = m.id AND s.revision_id = m.revision_id AND s.status = 'error'
		        ORDER BY s.updated_at DESC LIMIT 1) AS calc_error
		FROM model.metric_def m
		WHERE m.model_id = $1::uuid AND `+revFilter+`
		ORDER BY m.is_input DESC, m.name
	`, revArgs...)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var metrics []devMetric
	for rows.Next() {
		var dm devMetric
		var dependsOnCSV, dependedByCSV string
		if err := rows.Scan(&dm.ID, &dm.Name, &dm.IsInput, &dm.Formula, &dm.AggRule,
			&dm.AggNumeratorMetricID, &dm.AggDenominatorMetricID,
			&dm.Format, &dm.FormatDecimals, &dm.FormatCurrency, &dm.TimeSummary, &dm.Tags, &dm.PicklistDimensionID, &dm.PicklistAllowParents, &dm.HighlightRules, &dm.ClosedWhen, &dm.RowStyle, &dm.ApprovalWatch, &dm.InputRules, &dm.BlankAsZero, &dm.DimensionRules, &dependsOnCSV, &dependedByCSV, &dm.CalcError); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		dm.Label = toLabel(dm.Name)
		if dm.Tags == nil {
			dm.Tags = []string{}
		}
		if dependsOnCSV != "" {
			dm.DependsOn = strings.Split(dependsOnCSV, ",")
		} else {
			dm.DependsOn = []string{}
		}
		if dependedByCSV != "" {
			dm.DependedBy = strings.Split(dependedByCSV, ",")
		} else {
			dm.DependedBy = []string{}
		}
		metrics = append(metrics, dm)
	}
	if err := rows.Err(); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	{
		ids := make([]string, len(metrics))
		for i, m := range metrics {
			ids[i] = m.ID
		}
		labels := h.storedMetricLabels(ctx, ids)
		for i := range metrics {
			if l, ok := labels[metrics[i].ID]; ok {
				metrics[i].Label = l
				metrics[i].LabelSet = true
			}
		}
	}
	if metrics == nil {
		metrics = []devMetric{}
	}

	if percentMode == modeledit.PercentFractions {
		for i := range metrics {
			metrics[i].PercentFraction = metrics[i].Format == "percentage"
		}
	}
	jsonOK(w, devModelResponse{
		AppName:     appName,
		ModelName:   modelName,
		ModelID:     modelID,
		PercentMode: percentMode,
		Metrics:     metrics,
	})
}

// ── /api/developer/metrics ────────────────────────────────────────────────────

type addMetricReq struct {
	Name string `json:"name"`
	// Label is the display label (migration 108); empty keeps the label
	// derived from the name.
	Label      string `json:"label"`
	IsInput    bool   `json:"is_input"`
	Formula    string `json:"formula"` // empty for input metrics
	RevisionID string `json:"revision_id"`
	AggRule    string `json:"agg_rule"`
	// Required when AggRule is "rate": the total becomes numerator ÷
	// denominator, taken from these two metrics rather than from this one's
	// own member values.
	AggNumeratorMetricID   string `json:"agg_numerator_metric_id"`
	AggDenominatorMetricID string `json:"agg_denominator_metric_id"`
	Format                 string `json:"format"`
	FormatDecimals         int    `json:"format_decimals"`
	FormatCurrency         string `json:"format_currency"`
	// BlankAsZero: an input's blank reads as 0 (migration 227); ignored
	// for a calculated metric.
	BlankAsZero bool `json:"blank_as_zero"`
	// TimeSummary: aggregation across a time dimension (spec §3.3). Empty
	// defaults to sum.
	TimeSummary string   `json:"time_summary"`
	Tags        []string `json:"tags"`
	// PicklistDimensionID is the dimension (id or name) whose members a
	// pick-list metric's cells hold; required for format "picklist".
	PicklistDimensionID string `json:"picklist_dimension_id"`
	// PicklistAllowParents lets its cells hold a member with members under
	// it (an approval level); off, a cell holds a leaf.
	PicklistAllowParents bool `json:"picklist_allow_parents"`
	// HighlightRules tint its cells (metricformula.CheckHighlightRules).
	HighlightRules json.RawMessage `json:"highlight_rules"`
	// ClosedWhen closes cells to input (metricformula.CheckClosedRules).
	ClosedWhen json.RawMessage `json:"closed_when"`
	// InputRules: the values its cells accept (metricformula.InputRules).
	InputRules json.RawMessage `json:"input_rules"`
	// DimensionRules: its own total rule over a dimension, {"<dimension id
	// or name>": "sum" | "first" | "last" | "none"} (migration 174).
	DimensionRules json.RawMessage `json:"dimension_rules"`
	// RowStyle "total" draws its row as a total (metricformula.RowStyle).
	RowStyle string `json:"row_style"`
	// ApprovalWatch false: approvals do not keep its figures (migration
	// 189); omitted or true: they do.
	ApprovalWatch *bool `json:"approval_watch"`
}

func (h *handler) developerMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()

	var req addMetricReq
	if err := h.decodeKnownFields(r, &req); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		jsonErr(w, fmt.Errorf("name is required"), http.StatusBadRequest)
		return
	}
	if !req.IsInput && req.Formula == "" {
		jsonErr(w, fmt.Errorf("formula is required for calculated metrics"), http.StatusBadRequest)
		return
	}

	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	// The body's revision names the model when the application has
	// several (pinModelForRevision reads only the query string).
	modelID = h.pinModelForBodyRevision(ctx, r, modelID, req.RevisionID)
	if !h.requireRevisionInModel(w, r, req.RevisionID, modelID) {
		return
	}
	if err := metricformula.ValidMetricName(req.Name); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if err := metricformula.ValidMetricFormat(req.Format); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if err := metricformula.CheckNameFreeOfOtherKind(ctx, h.db.For(ctx), modelID, req.RevisionID, req.Name, "metric"); err != nil {
		nameKindErr(w, err)
		return
	}
	picklist, err := metricformula.ResolvePicklist(ctx, h.db.For(ctx), modelID, req.RevisionID, req.Format,
		req.PicklistDimensionID, req.AggRule, req.TimeSummary, req.IsInput, req.Formula)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	req.AggRule, req.TimeSummary = picklist.AggRule, picklist.TimeSummary
	highlights, err := metricformula.CheckHighlightRules(ctx, h.db.For(ctx), modelID, req.RevisionID, req.Name, req.HighlightRules)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	closedRules, err := metricformula.CheckClosedRules(ctx, h.db.For(ctx), modelID, req.RevisionID, "", req.ClosedWhen)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	rowStyle, err := metricformula.RowStyle(req.RowStyle)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if string(closedRules) != "[]" && !req.IsInput {
		jsonErr(w, fmt.Errorf("closed_when is for input metrics: a calculated metric takes no input anyway"), http.StatusBadRequest)
		return
	}
	inputRules, err := metricformula.CheckInputRules(req.InputRules, req.IsInput, req.Format)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	dimensionRules, err := metricformula.CheckMetricDimensionRules(ctx, h.db.For(ctx), modelID, req.RevisionID, req.DimensionRules)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}

	// Validate the formula before inserting — parse, function names,
	// self-reference, cycles and revision-scoped references, in one shared
	// service (see internal/metricformula). The previous check ran through
	// extractFormulaRefs, which returns nil on a parse error, so anything
	// that didn't parse produced zero refs and was accepted.
	var formulaEdges []metricformula.Edge
	if !req.IsInput && req.Formula != "" {
		res, vErr := metricformula.Validate(ctx, h.db.For(ctx), metricformula.Request{
			ModelID: modelID, RevisionID: req.RevisionID, Name: req.Name, Formula: req.Formula,
			Text: req.Format == metricformula.FormatText,
		})
		if vErr != nil {
			var invalid *metricformula.ValidationError
			if errors.As(vErr, &invalid) {
				jsonErr(w, vErr, http.StatusBadRequest)
			} else {
				jsonErr(w, vErr, http.StatusInternalServerError)
			}
			return
		}
		formulaEdges = res.Edges
	}

	// Insert metric
	var newID string
	formulaVal := &req.Formula
	if req.IsInput {
		formulaVal = nil
	}
	if req.Format == "" {
		req.Format = "number"
	}
	if req.FormatCurrency == "" {
		req.FormatCurrency = "$"
	}
	if req.AggRule == "" {
		req.AggRule = "sum"
	}
	if req.TimeSummary == "" {
		req.TimeSummary = "sum"
	}
	if !timedim.ValidTimeSummary(req.TimeSummary) {
		jsonErr(w, fmt.Errorf("time_summary must be one of %s", strings.Join(timedim.TimeSummaries, ", ")), http.StatusBadRequest)
		return
	}
	if err := metricformula.ValidateAggRule(req.AggRule, req.IsInput, req.AggNumeratorMetricID, req.AggDenominatorMetricID, ""); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if err := metricformula.ValidateAggOperands(ctx, h.db.For(ctx), req.AggRule, modelID, req.RevisionID, req.AggNumeratorMetricID, req.AggDenominatorMetricID); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}

	if cid := h.customerOfModel(ctx, modelID); cid != "" && h.plans != nil {
		if err := h.plans.CheckMetrics(ctx, h.db.For(ctx), cid, modelID, 1); err != nil {
			h.jsonLimitErr(w, err)
			return
		}
	}

	// The metric and its dependency edges go in together: the edges used to
	// be a best-effort follow-up that resolved each reference again (this
	// time model-wide, so it could bind to another revision's metric) and
	// discarded every insert error, leaving a saved metric with a silently
	// incomplete graph.
	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck

	var metricInsertErr error
	if req.RevisionID != "" {
		metricInsertErr = tx.QueryRow(ctx, `
			INSERT INTO model.metric_def (model_id, name, formula, is_input, revision_id, agg_rule, format, format_decimals, format_currency,
			                              agg_numerator_metric_id, agg_denominator_metric_id, time_summary, tags, blank_as_zero)
			VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6, $7, $8, $9, NULLIF($10,'')::uuid, NULLIF($11,'')::uuid, $12, $13, $14)
			RETURNING id::text
		`, modelID, req.Name, formulaVal, req.IsInput, req.RevisionID, req.AggRule, req.Format, req.FormatDecimals, req.FormatCurrency,
			req.AggNumeratorMetricID, req.AggDenominatorMetricID, req.TimeSummary, tags.Clean(req.Tags), req.IsInput && req.BlankAsZero).Scan(&newID)
	} else {
		metricInsertErr = tx.QueryRow(ctx, `
			INSERT INTO model.metric_def (model_id, name, formula, is_input, agg_rule, format, format_decimals, format_currency,
			                              agg_numerator_metric_id, agg_denominator_metric_id, time_summary, tags, blank_as_zero)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, NULLIF($9,'')::uuid, NULLIF($10,'')::uuid, $11, $12, $13)
			RETURNING id::text
		`, modelID, req.Name, formulaVal, req.IsInput, req.AggRule, req.Format, req.FormatDecimals, req.FormatCurrency,
			req.AggNumeratorMetricID, req.AggDenominatorMetricID, req.TimeSummary, tags.Clean(req.Tags), req.IsInput && req.BlankAsZero).Scan(&newID)
	}
	if metricInsertErr == nil && strings.TrimSpace(req.Label) != "" {
		_, metricInsertErr = tx.Exec(ctx, `UPDATE model.metric_def SET label=$2 WHERE id=$1::uuid`, newID, strings.TrimSpace(req.Label))
	}
	if metricInsertErr == nil && picklist.DimensionID != "" {
		_, metricInsertErr = tx.Exec(ctx, `UPDATE model.metric_def SET picklist_dimension_id=$2::uuid, picklist_allow_parents=$3 WHERE id=$1::uuid`,
			newID, picklist.DimensionID, req.PicklistAllowParents)
	}
	if metricInsertErr == nil && string(highlights) != "[]" {
		_, metricInsertErr = tx.Exec(ctx, `UPDATE model.metric_def SET highlight_rules=$2::jsonb WHERE id=$1::uuid`, newID, string(highlights))
	}
	if metricInsertErr == nil && string(closedRules) != "[]" {
		_, metricInsertErr = tx.Exec(ctx, `UPDATE model.metric_def SET closed_when=$2::jsonb WHERE id=$1::uuid`, newID, string(closedRules))
	}
	if metricInsertErr == nil && string(inputRules) != "{}" {
		_, metricInsertErr = tx.Exec(ctx, `UPDATE model.metric_def SET input_rules=$2::jsonb WHERE id=$1::uuid`, newID, string(inputRules))
	}
	if metricInsertErr == nil && len(dimensionRules) > 0 {
		metricInsertErr = metricformula.SetMetricDimensionRules(ctx, tx, newID, dimensionRules)
	}
	if metricInsertErr == nil && rowStyle != "" {
		_, metricInsertErr = tx.Exec(ctx, `UPDATE model.metric_def SET row_style=$2 WHERE id=$1::uuid`, newID, rowStyle)
	}
	if metricInsertErr == nil && req.ApprovalWatch != nil && !*req.ApprovalWatch {
		_, metricInsertErr = tx.Exec(ctx, `UPDATE model.metric_def SET approval_watch=false WHERE id=$1::uuid`, newID)
	}
	if metricInsertErr != nil {
		if metricformula.IsUniqueViolation(metricInsertErr) {
			jsonErr(w, metricformula.MetricNameTaken(metricInsertErr, req.Name), http.StatusConflict)
			return
		}
		jsonErr(w, fmt.Errorf("insert metric: %w", metricInsertErr), http.StatusInternalServerError)
		return
	}

	if err := metricformula.WriteDependencies(ctx, tx, newID, formulaEdges); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	act, _ := h.resolveActor(ctx, r)
	actorID, actorRole := "", ""
	if act != nil {
		actorID, actorRole = act.UserID, strings.Join(act.Roles, ",")
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventMetricCreated,
		ActorUserID: actorID, ActorRole: actorRole,
		ResourceType: "metric", ResourceID: newID, RevisionID: req.RevisionID,
		Metadata: map[string]string{"name": req.Name, "revision_id": req.RevisionID},
	})

	jsonOK(w, map[string]any{"id": newID, "status": "created",
		"warnings": h.saveWarnings(ctx, modelID, req.RevisionID, "metric", newID)})
}

// extractFormulaRefs returns all identifier references from a formula string.
// Handles both new Excel-style syntax (=hc_cost + hr_cost) and legacy {name} syntax.
// ── /api/formula/refs ─────────────────────────────────────────────────────────

func (h *handler) formulaRefs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Formula string `json:"formula"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	refs, err := formula.ExtractRefs(body.Formula)
	if err != nil {
		jsonOK(w, map[string]any{"refs": []string{}, "error": err.Error()})
		return
	}
	if refs == nil {
		refs = []string{}
	}
	jsonOK(w, map[string]any{"refs": refs})
}

// ── /api/workflow/history ─────────────────────────────────────────────────────

type historyStep struct {
	ID          string  `json:"id"`
	StepDefID   string  `json:"step_def_id"`
	StepName    string  `json:"step_name"`
	StepType    string  `json:"step_type"`
	Status      string  `json:"status"`
	Decision    *string `json:"decision,omitempty"`
	Comment     *string `json:"comment,omitempty"`
	AssigneeID  *string `json:"assignee_user_id,omitempty"`
	CompletedAt *string `json:"completed_at,omitempty"`
}

type historyInstance struct {
	ID          string         `json:"id"`
	WFName      string         `json:"workflow_name"`
	Status      string         `json:"status"`
	Context     map[string]any `json:"context"`
	StartedAt   string         `json:"started_at"`
	CompletedAt *string        `json:"completed_at,omitempty"`
	// ApplicationID is the application the run belongs to: the console
	// switches to it to show a run another application's notification names.
	ApplicationID string `json:"application_id,omitempty"`
	// SubmittedBy is who started the run (name, else e-mail); ModelName the
	// model it is about — what the history's search finds a run by.
	SubmittedBy string        `json:"submitted_by,omitempty"`
	ModelName   string        `json:"model_name,omitempty"`
	Steps       []historyStep `json:"steps"`
	// Reopenable: finished and approved, so only the reopen route may take it
	// out of completed.
	Reopenable bool `json:"reopenable,omitempty"`
	// Same resolution as taskRow.ContextDisplay — history readers need
	// "Canada", not "CA", exactly as much as approvers do.
	ContextDisplay []taskContextEntry `json:"context_display,omitempty"`
}

// workflowAdminScope is the set of applications whose workflow instances a
// business admin lists (GET /api/workflow/history) and overrides (PATCH
// /api/workflow/instances/{id}). Business administration is scoped to a
// workspace, as in baWorkspaceModel: an application kept in a workspace
// belongs to the business admins of that workspace; one created under a
// tenant with no workspace (POST /api/admin/applications) to the business
// admins of any workspace of that tenant. A business_admin grant with no
// workspace covers nothing (isBusinessRole: a NULL-workspace business grant
// is inert) — reading it as "the tenants the user belongs to" let a grant
// made in one tenant reach every tenant where the user held any workspace
// role. user_app_access narrows the scope as it narrows actorCanAccessApp. A tenant admin covers its tenants and a
// platform admin or platform-level developer every application — the
// boundary adminCanAccessApp and actorCanAccessApp draw for them.
type workflowAdminScope struct {
	userID      string
	all         bool
	customerIDs []string
}

func (h *handler) resolveWorkflowAdminScope(ctx context.Context, act *actor) (workflowAdminScope, error) {
	scope := workflowAdminScope{userID: act.UserID, customerIDs: []string{}}
	if act.hasRole("platform_admin") || h.isGlobalBuilder(ctx, act) {
		scope.all = true
		return scope, nil
	}
	if act.hasRole("tenant_admin") {
		all, customerIDs, err := h.adminScopeCustomerIDs(ctx, act)
		if err != nil {
			return scope, err
		}
		scope.all = all
		if customerIDs != nil {
			scope.customerIDs = customerIDs
		}
	}
	return scope, nil
}

// args are workflowAdminScopeSQL's $1..$3, then extra.
func (s workflowAdminScope) args(extra ...any) []any {
	return append([]any{s.userID, s.all, s.customerIDs}, extra...)
}

// workflowAdminScopeSQL is true when application "app" (a core.application
// row in the query) is inside a workflowAdminScope: $1 the user, $2 all,
// $3 the tenant admin's customer ids.
const workflowAdminScopeSQL = `(
	$2::bool
	OR app.customer_id::text = ANY($3::text[])
	OR (EXISTS (
	        SELECT 1 FROM identity.role_assignment ra
	        JOIN core.workspace rws ON rws.id = ra.workspace_id
	        WHERE ra.user_id = $1::uuid AND ra.role = 'business_admin'
	          AND (rws.id = app.workspace_id
	               OR (app.workspace_id IS NULL AND rws.customer_id = app.customer_id))
	    )
	    AND (NOT EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id = $1::uuid)
	         OR EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id = $1::uuid AND application_id = app.id)))
)`

// historyPageSize is how many runs a history page lists; ?before= (the id of
// the last run shown) asks for the page of older runs after it.
const historyPageSize = 50

// historyRunJoinSQL and historyRunColumnsSQL add what a run is searched by
// in the history: who started it (submitter) and the model it is about
// (run_model, the same choice as the Inbox's taskRow.ModelName). The join
// goes after "FROM workflow.workflow_instance wi JOIN workflow.workflow_def wd".
const historyRunJoinSQL = `
		LEFT JOIN identity.user submitter ON submitter.id = wi.started_by
		LEFT JOIN LATERAL (
			SELECT m.name FROM core.model m
			WHERE m.application_id = wd.application_id
			ORDER BY (m.id = (SELECT r.model_id FROM model.revision r WHERE r.id::text = wi.context->>'revision_id')) DESC NULLS LAST,
			         (m.id = (SELECT r.model_id FROM model.revision r WHERE r.id = wd.revision_id)) DESC NULLS LAST,
			         m.created_at
			LIMIT 1
		) run_model ON true`

const historyRunColumnsSQL = `COALESCE(NULLIF(submitter.display_name, ''), submitter.email, ''), COALESCE(run_model.name, '')`

// historyBeforeSQL keeps the runs older than the one $n names (keyset on
// started_at, id: runs one automation started in a single transaction
// share a started_at). An empty $n keeps every run.
func historyBeforeSQL(n int) string {
	return fmt.Sprintf(`($%[1]d = '' OR (wi.started_at, wi.id) < (SELECT b.started_at, b.id FROM workflow.workflow_instance b WHERE b.id::text = $%[1]d))`, n)
}

// loadHistorySteps fills in the steps of every listed run with one query
// (it used to be one query per run).
func (h *handler) loadHistorySteps(ctx context.Context, instances []historyInstance) error {
	if len(instances) == 0 {
		return nil
	}
	ids := make([]string, len(instances))
	at := make(map[string]int, len(instances))
	for i, inst := range instances {
		ids[i] = inst.ID
		at[inst.ID] = i
	}
	rows, err := h.db.Query(ctx, `
		SELECT ws.instance_id::text, ws.id::text, ws.step_def_id, ws.status::text, ws.decision, ws.comment,
		       ws.assignee_user_id::text,
		       CASE WHEN ws.completed_at IS NOT NULL THEN ws.completed_at::text END,
		       COALESCE(step_def.elem->>'name', ws.step_def_id),
		       CASE step_def.elem->>'type'
		            WHEN '2' THEN 'approval'   WHEN 'approval'      THEN 'approval'
		            WHEN '3' THEN 'notification' WHEN 'notification' THEN 'notification'
		            WHEN '4' THEN 'condition'  WHEN 'condition'     THEN 'condition'
		            ELSE 'task' END
		FROM workflow.workflow_step ws
		JOIN workflow.workflow_instance wi ON wi.id = ws.instance_id
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		LEFT JOIN LATERAL (
			SELECT elem FROM jsonb_array_elements(COALESCE(wi.steps_snapshot, wd.steps)) AS elem
			WHERE elem->>'id' = ws.step_def_id LIMIT 1
		) step_def ON true
		WHERE ws.instance_id = ANY($1::uuid[])
		ORDER BY ws.instance_id, ws.created_at
	`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instanceID string
		var s historyStep
		if err := rows.Scan(&instanceID, &s.ID, &s.StepDefID, &s.Status, &s.Decision, &s.Comment, &s.AssigneeID, &s.CompletedAt, &s.StepName, &s.StepType); err != nil {
			return err
		}
		if i, ok := at[instanceID]; ok {
			instances[i].Steps = append(instances[i].Steps, s)
		}
	}
	return rows.Err()
}

// workflowHistory serves GET /api/workflow/history: the latest instances of
// the workflows this business admin administers (workflowAdminScopeSQL) —
// of the application the console has open when it names one — without a
// developer's test runs, which are dry runs (as /api/tasks leaves them out).
// It used to list the latest 50 instances of every tenant.
func (h *handler) workflowHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	scope, err := h.resolveWorkflowAdminScope(ctx, act)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	appID, _ := ctx.Value(appIDCtxKey).(string)

	rows, err := h.db.Query(ctx, `
		SELECT wi.id::text, wd.name, CASE WHEN wi.reopened_at IS NOT NULL THEN 'reopened' ELSE wi.status::text END, wi.context,
		       wi.started_at::text,
		       CASE WHEN wi.completed_at IS NOT NULL THEN wi.completed_at::text END,
		       COALESCE(wi.context_schema_snapshot, wd.context_schema),
		       (`+writeguard.ReopenableSQL+` AND (jsonb_array_length(COALESCE(wd.reopen_roles, '[]'::jsonb)) = 0
		        OR `+assignee.SQL("wd.application_id", "wd.reopen_roles", "$1::uuid")+`)),
		       `+historyRunColumnsSQL+`
		FROM workflow.workflow_instance wi
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		JOIN core.application app ON app.id = wd.application_id
		`+writeguard.LastApprovalJoinSQL+`
		`+historyRunJoinSQL+`
		WHERE wi.test_run = false
		  AND ($4 = '' OR app.id::text = $4)
		  AND `+historyBeforeSQL(5)+`
		  AND `+workflowAdminScopeSQL+`
		ORDER BY wi.started_at DESC, wi.id DESC
		LIMIT `+strconv.Itoa(historyPageSize)+`
	`, scope.args(appID, strings.TrimSpace(r.URL.Query().Get("before")))...)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var instances []historyInstance
	for rows.Next() {
		var inst historyInstance
		var ctxJSON, schemaJSON []byte
		if err := rows.Scan(&inst.ID, &inst.WFName, &inst.Status, &ctxJSON, &inst.StartedAt, &inst.CompletedAt, &schemaJSON, &inst.Reopenable, &inst.SubmittedBy, &inst.ModelName); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		_ = json.Unmarshal(ctxJSON, &inst.Context)
		inst.ContextDisplay = h.contextDisplay(ctx, schemaJSON, inst.Context)
		instances = append(instances, inst)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	if err := h.loadHistorySteps(ctx, instances); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	if instances == nil {
		instances = []historyInstance{}
	}
	jsonOK(w, instances)
}

// workflowMyHistory returns only instances where the caller is a participant.
// workflowDefinitions serves GET /api/workflow/definitions — the published
// workflow definitions of the caller's application, WITH their context
// schemas. This is what lets a user define what they are
// submitting: the Planning workspace renders a start dialog from each def's
// context_schema (a "Dimension member" variable becomes a member picker,
// already filtered by the caller's hidden rules via /api/dimensions), so
// scope is chosen at submit time instead of being frozen into a
// per-scope dashboard button. Read-only and role "any" for the same reason
// /api/workflow/instances is: starting a workflow is a business action, and
// ResolveStartContext re-validates whatever context arrives.
func (h *handler) workflowDefinitions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	var appID, activeRev string
	if err := h.db.QueryRow(ctx, `
		SELECT application_id::text, COALESCE(active_revision_id::text,'')
		FROM core.model WHERE id=$1::uuid
	`, modelID).Scan(&appID, &activeRev); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// may_start: whether the caller may start it by hand — the start
	// endpoint's two refusals, its start roles (workflow.Store.StartRefusal)
	// and an approver's (onlyApprover), so the inbox offers only what starts.
	rows, err := h.db.Query(ctx, `
		SELECT id::text, name, COALESCE(description,''), trigger_event, COALESCE(context_schema, '[]'::jsonb),
		       (jsonb_array_length(start_roles) = 0 OR `+assignee.SQL("application_id", "start_roles", "$3::uuid")+`)
		       AND (NOT $4 OR approver_may_start)
		FROM workflow.workflow_def
		WHERE application_id=$1::uuid AND status='published'
		  AND (revision_id IS NULL OR revision_id::text=$2)
		ORDER BY name
	`, appID, activeRev, a.UserID, onlyApprover(a))
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type defRow struct {
		ID            string          `json:"id"`
		Name          string          `json:"name"`
		Description   string          `json:"description"`
		TriggerEvent  string          `json:"trigger_event"`
		ContextSchema json.RawMessage `json:"context_schema"`
		MayStart      bool            `json:"may_start"`
	}
	out := []defRow{}
	for rows.Next() {
		var d defRow
		if err := rows.Scan(&d.ID, &d.Name, &d.Description, &d.TriggerEvent, &d.ContextSchema, &d.MayStart); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		d.ContextSchema = publicContextSchema(d.ContextSchema)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, out)
}

// myHistoryReachSQL keeps My history to the applications whose workflows
// the caller is still part of: an assignee of a step naming no role there,
// or of one naming a business role it is a member of — the boundary the
// inbox and notifications draw (package assignee), grants narrowing it.
// Having taken part is not reach: an account removed from the tenant (whose
// hidden-member rules went with it, so nothing would be redacted any more),
// narrowed away from the application, or notified across a boundary since
// closed reads nothing of its instances here.
var myHistoryReachSQL = "(" + assignee.SQL("wd.application_id", "NULL::jsonb", "$1::uuid") + " OR " +
	assignee.SQL("wd.application_id", `(SELECT jsonb_agg(mh_br.name) FROM identity.business_role_member mh_brm
		JOIN identity.business_role mh_br ON mh_br.id = mh_brm.role_id WHERE mh_brm.user_id = $1::uuid)`, "$1::uuid") + ")"

// myHistoryReopensSQL is true for an approved run (not a developer's test run)
// whose workflow names reopen roles the caller holds: the CFO who reopens
// closes. Such a run is listed in their My history with Reopen even when they
// took no part in it — one a previous CFO approved, or an approval a model
// import carried — since nobody else may reopen it (2026-11-19).
var myHistoryReopensSQL = "(" + writeguard.ReopenableSQL + ` AND NOT COALESCE(wi.test_run, false)
		AND jsonb_array_length(COALESCE(wd.reopen_roles, '[]'::jsonb)) > 0
		AND ` + assignee.SQL("wd.application_id", "wd.reopen_roles", "$1::uuid") + ")"

// workflowMyHistory is the person's own runs — started, worked, notified of,
// theirs to reopen (myHistoryReopensSQL) or reopened by them — in the selected
// application (X-App-Id), as the business admin's
// history is the application's: with one model chosen both pages answer for
// it. The person's list used to span every application they reach, and showed
// another application's closes beside an admin list of none (owner, 2026-11-09).
// ?instance_id= is one run of theirs in any application, with its
// application_id, so a notification about it can switch there.
func (h *handler) workflowMyHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	appID, _ := ctx.Value(appIDCtxKey).(string)
	instanceID := strings.TrimSpace(r.URL.Query().Get("instance_id"))
	if instanceID != "" {
		appID = "" // the run's own application, whichever it is
	}

	rows, err := h.db.Query(ctx, `
		SELECT wi.id::text, wd.name, CASE WHEN wi.reopened_at IS NOT NULL THEN 'reopened' ELSE wi.status::text END, wi.context,
		       wi.started_at::text,
		       CASE WHEN wi.completed_at IS NOT NULL THEN wi.completed_at::text END,
		       COALESCE(wi.context_schema_snapshot, wd.context_schema),
		       wd.application_id::text,
		       -- Reopen is offered here to whoever holds a role the definition
		       -- names as reopening it (a CFO who released a close); the
		       -- administrators' Reopen is in Business Admin › History.
		       `+myHistoryReopensSQL+`,
		       `+historyRunColumnsSQL+`
		FROM workflow.workflow_instance wi
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		`+writeguard.LastApprovalJoinSQL+`
		`+historyRunJoinSQL+`
		WHERE `+myHistoryReachSQL+`
		  AND ($2 = '' OR wd.application_id::text = $2)
		  AND ($3 = '' OR wi.id::text = $3)
		  AND `+historyBeforeSQL(4)+`
		  AND (wi.started_by = $1::uuid
		   OR `+myHistoryReopensSQL+`
		   OR wi.reopened_by = $1::uuid -- and stays listed once they reopened it
		   OR EXISTS (
		       SELECT 1 FROM workflow.workflow_step ws
		       WHERE ws.instance_id = wi.id AND ws.assignee_user_id = $1::uuid
		   )
		   -- A role-matched notification recipient (business_role member or
		   -- platform-role match, resolveNotificationRecipients in
		   -- internal/workflow/store.go) is neither the requester nor a step
		   -- assignee — without this, "navigate to workflow" from their
		   -- notification center would silently find nothing here.
		   OR EXISTS (
		       SELECT 1 FROM notification.notification n
		       WHERE n.recipient_user_id = $1::uuid
		         AND n.resource_type = 'workflow_instance' AND n.resource_id = wi.id::text
		   ))
		ORDER BY wi.started_at DESC, wi.id DESC
		LIMIT `+strconv.Itoa(historyPageSize)+`
	`, a.UserID, appID, instanceID, strings.TrimSpace(r.URL.Query().Get("before")))
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var instances []historyInstance
	for rows.Next() {
		var inst historyInstance
		var ctxJSON, schemaJSON []byte
		if err := rows.Scan(&inst.ID, &inst.WFName, &inst.Status, &ctxJSON, &inst.StartedAt, &inst.CompletedAt, &schemaJSON, &inst.ApplicationID, &inst.Reopenable, &inst.SubmittedBy, &inst.ModelName); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		_ = json.Unmarshal(ctxJSON, &inst.Context)
		inst.Context = h.redactHiddenContext(ctx, a.UserID, schemaJSON, inst.Context)
		inst.ContextDisplay = h.contextDisplay(ctx, schemaJSON, inst.Context)
		instances = append(instances, inst)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	if err := h.loadHistorySteps(ctx, instances); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	if instances == nil {
		instances = []historyInstance{}
	}
	jsonOK(w, instances)
}

// workflowStartInstance handles POST /api/workflow/instances — starts a workflow instance by def ID.
func (h *handler) workflowStartInstance(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	var body struct {
		WorkflowDefID string            `json:"workflow_def_id"`
		Context       map[string]string `json:"context"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.WorkflowDefID == "" {
		jsonErr(w, fmt.Errorf("workflow_def_id is required"), http.StatusBadRequest)
		return
	}
	// Separation of duties (owner-decided): business ADMINS decide approval
	// requests, they do not submit them — unless the definition lets its
	// approver start it (a planning round). An actor whose business-facing
	// role is only business_admin is refused; someone who also holds a
	// submitter or builder role (business_user, developer, admins)
	// legitimately wears that other hat.
	if onlyApprover(a) && !h.workflowStore(ctx).ApproverMayStart(ctx, body.WorkflowDefID) {
		jsonErr(w, errApproverStarts, http.StatusForbidden)
		return
	}
	if h.refuseNonStarter(ctx, w, a, body.WorkflowDefID) {
		return
	}

	ws := h.workflowStore(ctx)

	if body.Context == nil {
		body.Context = map[string]string{}
	}
	// ResolveStartContext is the one shared implementation of "is this
	// workflow startable right now, and with what final context" — also
	// used by every automation_button click (TriggerRule). See its doc
	// comment in internal/workflow/store.go for the published/RACI/dedup
	// checks it runs.
	resolvedContext, err := ws.ResolveStartContext(ctx, body.WorkflowDefID, a.UserID, body.Context)
	if err != nil {
		switch {
		case errors.Is(err, workflow.ErrWorkflowNotPublished):
			jsonErr(w, err, http.StatusBadRequest)
		case errors.Is(err, workflow.ErrNoRACIScope):
			jsonErr(w, err, http.StatusForbidden)
		case errors.Is(err, workflow.ErrHiddenScope), errors.Is(err, workflow.ErrReadOnlyScope):
			jsonErr(w, err, http.StatusForbidden)
		case errors.Is(err, workflow.ErrDuplicateInstance):
			jsonErr(w, err, http.StatusConflict)
		case errors.Is(err, workflow.ErrUnknownMetric), errors.Is(err, workflow.ErrMissingContext), errors.Is(err, workflow.ErrUnknownMember),
			errors.Is(err, workflow.ErrContextDefault):
			// Bad start context, not a missing workflow: these used to fall
			// through to 404 "workflow not found".
			jsonErr(w, err, http.StatusBadRequest)
		default:
			jsonErr(w, fmt.Errorf("workflow not found: %w", err), http.StatusNotFound)
		}
		return
	}

	instance, err := ws.StartWorkflow(ctx, body.WorkflowDefID, a.UserID, resolvedContext)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	var appID string
	_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM workflow.workflow_def WHERE id=$1::uuid`, body.WorkflowDefID).Scan(&appID)
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventWorkflowInstanceStarted,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ApplicationID: appID, ResourceType: "workflow_instance", ResourceID: instance.Id,
		Metadata: map[string]string{"workflow_def_id": body.WorkflowDefID},
	})
	jsonOK(w, map[string]string{"instance_id": instance.Id})
}

// workflowInstanceAction handles PATCH /api/workflow/instances/{id} — admin status override.
func (h *handler) workflowInstanceAction(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPatch {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	instanceID := strings.TrimPrefix(r.URL.Path, "/api/workflow/instances/")
	if instanceID == "" {
		jsonErr(w, fmt.Errorf("missing instance id"), http.StatusBadRequest)
		return
	}

	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Status == "" {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}

	allowed := map[string]bool{"running": true, "completed": true, "cancelled": true, "failed": true}
	if !allowed[body.Status] {
		jsonErr(w, fmt.Errorf("invalid status"), http.StatusBadRequest)
		return
	}

	// Only an instance this admin administers (workflowAdminScopeSQL), and
	// not a developer's test run — the ones GET /api/workflow/history lists.
	// Anything else answers 404, the same as an id that does not exist, so
	// the answer does not confirm another tenant's instance. The override
	// used to update any instance whose id the caller named.
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	scope, err := h.resolveWorkflowAdminScope(ctx, act)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var appID string
	if err := h.db.QueryRow(ctx, `
		SELECT app.id::text FROM workflow.workflow_instance wi
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
		JOIN core.application app ON app.id = wd.application_id
		WHERE wi.id::text = $4 AND wi.test_run = false
		  AND `+workflowAdminScopeSQL, scope.args(instanceID)...).Scan(&appID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			jsonErr(w, fmt.Errorf("workflow instance not found"), http.StatusNotFound)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	// A finished, approved run leaves "completed" only by the reopen route,
	// with its reason: this override released its lock without one.
	if body.Status != "completed" {
		reopenable, err := h.workflowStore(ctx).Reopenable(ctx, instanceID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if reopenable {
			jsonErr(w, fmt.Errorf("this run is approved: reopen it and say why"), http.StatusConflict)
			return
		}
	}

	// Cancelling a running instance is CancelInstance, as from the cancel
	// route: its execution follows and the people it involved are told.
	// One that already ended takes the override.
	if body.Status == "cancelled" {
		res, err := h.workflowStore(ctx).CancelInstance(ctx, instanceID, act.UserID, "")
		if err == nil {
			h.auditInstanceCancelled(ctx, act, res, instanceID, "")
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}
		if !errors.Is(err, workflow.ErrInstanceNotRunning) {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}

	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// The automation execution that started the instance follows it: the
	// Triggers execution log showed "running" for an instance an admin had
	// ended.
	if _, err := tx.Exec(ctx, `
		UPDATE workflow.execution
		SET status = $2::text::workflow.execution_status,
		    completed_at = CASE WHEN $3::bool THEN NULL ELSE now() END
		WHERE instance_id = $1::uuid
	`, instanceID, body.Status, body.Status == "running"); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	if body.Status == "running" {
		// Clear completed_at and set instance back to running
		_, err = tx.Exec(ctx, `
			UPDATE workflow.workflow_instance
			SET status = 'running', completed_at = NULL
			WHERE id = $1::uuid
		`, instanceID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// Reactivate the most recent non-completed step so it appears in Inbox
		_, _ = tx.Exec(ctx, `
			UPDATE workflow.workflow_step
			SET status = 'in_progress', completed_at = NULL, task_notified_at = NULL
			WHERE id = (
				SELECT id FROM workflow.workflow_step
				WHERE instance_id = $1::uuid AND status != 'in_progress'
				ORDER BY created_at DESC LIMIT 1
			)
		`, instanceID)
	} else {
		completedAt := "NULL"
		var execErr error
		if body.Status == "completed" {
			_, execErr = tx.Exec(ctx, `
				UPDATE workflow.workflow_instance
				SET status = $2, completed_at = now()
				WHERE id = $1::uuid
			`, instanceID, body.Status)
		} else {
			_, execErr = tx.Exec(ctx, `
				UPDATE workflow.workflow_instance
				SET status = $2, completed_at = NULL
				WHERE id = $1::uuid
			`, instanceID, body.Status)
			_ = completedAt
		}
		if execErr != nil {
			jsonErr(w, execErr, http.StatusInternalServerError)
			return
		}
		// Cancel any remaining in_progress or pending steps. workflow.step_status
		// has no 'cancelled' value (pending/in_progress/completed/rejected/
		// skipped) — 'skipped' is the established status for "never executed
		// because the instance moved on without it" (see the condition/approval
		// branch-not-taken case in internal/workflow/store.go).
		_, _ = tx.Exec(ctx, `
			UPDATE workflow.workflow_step
			SET status = 'skipped'
			WHERE instance_id = $1::uuid AND status IN ('in_progress', 'pending')
		`, instanceID)
	}

	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if body.Status == "running" {
		// The step it put back in progress is announced to its people.
		actorID := ""
		if a, e := h.resolveActor(ctx, r); e == nil {
			actorID = a.UserID
		}
		h.workflowStore(ctx).NotifyNewTasks(ctx, instanceID, actorID)
	}
	if a, e := h.resolveActor(ctx, r); e == nil {
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryDataChange, EventType: auditlog.EventWorkflowInstanceStatusOverridden,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: appID, ResourceType: "workflow_instance", ResourceID: instanceID,
			Metadata: map[string]string{"status": body.Status},
		})
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// ── /api/developer/dimensions ────────────────────────────────────────────────

type devMember struct {
	ID             string  `json:"id"`
	Code           string  `json:"code"`
	Label          string  `json:"label"`
	ParentMemberID *string `json:"parent_member_id"`
	// Access is "read" for a member the caller may only read (GET
	// /api/dimensions, where a record's member picker cannot offer it for a
	// save that would post into it).
	Access string `json:"access,omitempty"`
	// Formula marks a calculated member ({RF} - {LY}).
	Formula string `json:"formula,omitempty"`
	// Time members only (spec §3.2): the period and the server-owned
	// chronological ordinal time functions move by.
	PeriodStart *string `json:"period_start,omitempty"`
	PeriodEnd   *string `json:"period_end,omitempty"`
	TimeIndex   *int    `json:"time_index,omitempty"`
	// Per-member property values (dimension_member.properties) — the
	// Dimensions tab shows them and property-derived dimensions group by
	// them. Populated by the developer endpoint; omitted elsewhere.
	Properties map[string]string `json:"properties,omitempty"`
}

type devDimension struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Label is the display name (gridDimension.Label); empty: the name.
	Label             string   `json:"label,omitempty"`
	AggRule           string   `json:"agg_rule"`
	ParentDimensionID *string  `json:"parent_dimension_id"`
	DimensionType     string   `json:"dimension_type"` // "standard" | "time" — explicit, immutable
	TimeGranularity   *string  `json:"time_granularity,omitempty"`
	FiscalYearStart   *int     `json:"fiscal_year_start_month,omitempty"`
	Tags              []string `json:"tags,omitempty"` // developer endpoint only
	// A property grouping: members group SourceDimensionID's members by
	// their SourceProperty value (developer endpoint only).
	SourceDimensionID *string `json:"source_dimension_id,omitempty"`
	SourceProperty    *string `json:"source_property,omitempty"`
	// BusinessMaintained: users add, rename and remove members.
	BusinessMaintained bool `json:"business_maintained"`
	// FormatProperty: the property its members take their number format
	// from (migration 190); "" for none.
	FormatProperty string `json:"format_property"`
	// EditorRoles: the business roles that may change its members ([] for
	// any user who may; dimension_editors.go).
	EditorRoles []string    `json:"editor_roles"`
	Members     []devMember `json:"members"`
	// keptBy is the table whose records are the dimension's members, ""
	// for none (GET /api/dimensions reads it with the dimension).
	keptBy string
}

func (h *handler) developerDimensions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}

	revisionID := r.URL.Query().Get("revision_id")

	if r.Method == http.MethodPost {
		var body struct {
			Name              string  `json:"name"`
			AggRule           string  `json:"agg_rule"`
			RevisionID        string  `json:"revision_id"`
			ParentDimensionID *string `json:"parent_dimension_id"`
			// Time dimension marker (spec §4.1). Omitted = standard; a
			// name like "month" never implies time.
			DimensionType   string   `json:"dimension_type"`
			TimeGranularity string   `json:"time_granularity"`
			FiscalYearStart int      `json:"fiscal_year_start_month"`
			Tags            []string `json:"tags"`
			// A property grouping (metricformula.ValidateGrouping): this
			// dimension's members group source_dimension_id's members by
			// their value of the declared property source_property.
			// derive_members also adds one member per distinct value.
			SourceDimensionID *string `json:"source_dimension_id"`
			SourceProperty    string  `json:"source_property"`
			DeriveMembers     bool    `json:"derive_members"`
			// Users maintain its members (business_members.go).
			BusinessMaintained bool `json:"business_maintained"`
			// Label: its display name (migration 146), as a PATCH sets it.
			Label string `json:"label"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		if body.BusinessMaintained && (body.DimensionType == timedim.TypeTime || body.SourceDimensionID != nil) {
			jsonErr(w, fmt.Errorf("a time dimension or a property grouping cannot be business-maintained: its members are not typed"), http.StatusBadRequest)
			return
		}
		if body.Name == "" {
			jsonErr(w, fmt.Errorf("name required"), http.StatusBadRequest)
			return
		}
		if len(strings.TrimSpace(body.Label)) > 80 {
			jsonErr(w, fmt.Errorf("label: at most 80 characters"), http.StatusBadRequest)
			return
		}
		// The body's revision names the model when the application has
		// several (pinModelForRevision reads only the query string).
		modelID = h.pinModelForBodyRevision(ctx, r, modelID, body.RevisionID)
		if !h.requireRevisionInModel(w, r, body.RevisionID, modelID) {
			return
		}
		if body.AggRule == "" {
			body.AggRule = "sum"
		}
		timeCfg := timedim.Config{Type: body.DimensionType, Granularity: body.TimeGranularity, FiscalYearStartMonth: body.FiscalYearStart}
		if err := timedim.ValidateConfig(&timeCfg); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		// How its members total (migration 174).
		if err := metricformula.CheckDimensionTotalRule(body.AggRule, timeCfg.Type); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if body.ParentDimensionID != nil {
			// The shared rules (metricformula.ValidateParentDimension, also
			// the AI Developer's): same model AND revision, not a time
			// dimension.
			if err := metricformula.ValidateParentDimension(ctx, h.db.For(ctx), metricformula.ParentDimension{
				ModelID: modelID, RevisionID: body.RevisionID, DimensionType: timeCfg.Type,
				ParentDimensionID: *body.ParentDimensionID,
			}); err != nil {
				groupingErr(w, err)
				return
			}
		}
		var sourceDimID, sourceProp *string
		var groupValues []string
		if body.SourceDimensionID != nil || body.SourceProperty != "" {
			declared, gErr := metricformula.ValidateGrouping(ctx, h.db.For(ctx), metricformula.Grouping{
				ModelID: modelID, RevisionID: body.RevisionID, DimensionType: timeCfg.Type,
				HasParentDimension: body.ParentDimensionID != nil,
				SourceDimensionID:  deref(body.SourceDimensionID), SourceProperty: body.SourceProperty,
			})
			if gErr != nil {
				groupingErr(w, gErr)
				return
			}
			sourceDimID, sourceProp = body.SourceDimensionID, &declared
			if body.DeriveMembers {
				if groupValues, gErr = metricformula.GroupingValues(ctx, h.db.For(ctx), *sourceDimID, declared); gErr != nil {
					jsonErr(w, gErr, http.StatusInternalServerError)
					return
				}
				if cid := h.customerOfModel(ctx, modelID); cid != "" && h.plans != nil && len(groupValues) > 0 {
					if err := h.plans.CheckMembers(ctx, h.db.For(ctx), cid, "", len(groupValues)); err != nil {
						h.jsonLimitErr(w, err)
						return
					}
				}
			}
		} else if body.DeriveMembers {
			jsonErr(w, fmt.Errorf("%s: derive_members needs source_dimension_id and source_property", metricformula.CodeInvalidGrouping), http.StatusBadRequest)
			return
		}
		if err := metricformula.CheckNameFreeOfOtherKind(ctx, h.db.For(ctx), modelID, body.RevisionID, body.Name, "dimension"); err != nil {
			nameKindErr(w, err)
			return
		}
		var newID string
		var dimInsertErr error
		var granularity *string
		var fiscalStart *int
		if timeCfg.Type == timedim.TypeTime {
			granularity, fiscalStart = &timeCfg.Granularity, &timeCfg.FiscalYearStartMonth
		}
		if body.RevisionID != "" {
			dimInsertErr = h.db.QueryRow(ctx, `
				INSERT INTO model.dimension_def (model_id, name, agg_rule, revision_id, parent_dimension_id, dimension_type, time_granularity, fiscal_year_start_month, tags,
				                                 source_dimension_id, source_property)
				VALUES ($1::uuid, $2, $3, $4::uuid, $5::uuid, $6, $7, $8, $9, $10::uuid, $11) RETURNING id::text
			`, modelID, body.Name, body.AggRule, body.RevisionID, body.ParentDimensionID, timeCfg.Type, granularity, fiscalStart, tags.Clean(body.Tags),
				sourceDimID, sourceProp).Scan(&newID)
		} else {
			dimInsertErr = h.db.QueryRow(ctx, `
				INSERT INTO model.dimension_def (model_id, name, agg_rule, parent_dimension_id, dimension_type, time_granularity, fiscal_year_start_month, tags,
				                                 source_dimension_id, source_property)
				VALUES ($1::uuid, $2, $3, $4::uuid, $5, $6, $7, $8, $9::uuid, $10) RETURNING id::text
			`, modelID, body.Name, body.AggRule, body.ParentDimensionID, timeCfg.Type, granularity, fiscalStart, tags.Clean(body.Tags),
				sourceDimID, sourceProp).Scan(&newID)
		}
		if dimInsertErr != nil {
			if metricformula.IsUniqueViolation(dimInsertErr) {
				jsonErr(w, metricformula.DimensionNameTaken(dimInsertErr, body.Name), http.StatusConflict)
				return
			}
			jsonErr(w, fmt.Errorf("insert dimension: %w", dimInsertErr), http.StatusInternalServerError)
			return
		}
		if strings.TrimSpace(body.Label) != "" {
			if _, err := h.db.Exec(ctx, `UPDATE model.dimension_def SET label = btrim($2) WHERE id=$1::uuid`, newID, body.Label); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if body.BusinessMaintained {
			if _, err := h.db.Exec(ctx, `UPDATE model.dimension_def SET business_maintained = true WHERE id=$1::uuid`, newID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		var derived []string
		if len(groupValues) > 0 {
			var dErr error
			if derived, dErr = metricformula.DeriveGroupingMembers(ctx, h.db.For(ctx), newID, groupValues); dErr != nil {
				jsonErr(w, fmt.Errorf("derive grouping members: %w", dErr), http.StatusInternalServerError)
				return
			}
		}
		dimAct, _ := h.resolveActor(ctx, r)
		dimActorID, dimActorRole := "", ""
		if dimAct != nil {
			dimActorID, dimActorRole = dimAct.UserID, strings.Join(dimAct.Roles, ",")
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventDimensionCreated,
			ActorUserID: dimActorID, ActorRole: dimActorRole,
			ResourceType: "dimension", ResourceID: newID, RevisionID: body.RevisionID,
			Metadata: map[string]string{"name": body.Name, "revision_id": body.RevisionID},
		})
		if sourceDimID != nil {
			if derived == nil {
				derived = []string{}
			}
			jsonOK(w, map[string]any{"id": newID, "status": "created", "derived_members": derived})
			return
		}
		jsonOK(w, map[string]string{"id": newID, "status": "created"})
		return
	}

	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// A revision deleted since (alone or with its model) is a 404, as in the
	// model read below: an empty 200 kept it as the console's working revision.
	if !h.requireRevisionInModel(w, r, revisionID, modelID) {
		return
	}

	dimFilter := `TRUE`
	dimArgs := []any{modelID}
	if revisionID != "" {
		dimFilter = `(revision_id=$2::uuid OR revision_id IS NULL)`
		dimArgs = []any{modelID, revisionID}
	}
	dimRows, err := h.db.Query(ctx,
		`SELECT id::text, name, COALESCE(label, ''), agg_rule, parent_dimension_id::text, dimension_type, time_granularity, fiscal_year_start_month, tags,
		        source_dimension_id::text, source_property, business_maintained, editor_roles, format_property
		 FROM model.dimension_def WHERE model_id=$1::uuid AND `+dimFilter+` ORDER BY created_at`,
		dimArgs...)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer dimRows.Close()

	var dims []devDimension
	for dimRows.Next() {
		var d devDimension
		if err := dimRows.Scan(&d.ID, &d.Name, &d.Label, &d.AggRule, &d.ParentDimensionID, &d.DimensionType, &d.TimeGranularity, &d.FiscalYearStart, &d.Tags,
			&d.SourceDimensionID, &d.SourceProperty, &d.BusinessMaintained, &d.EditorRoles, &d.FormatProperty); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		dims = append(dims, d)
	}
	dimRows.Close()

	// Resolve + cascade the caller's own dimension_member access rules
	// (same ExpandHidden/MemberEdge pattern grid()/publicDimensions use)
	// so a developer whose own account carries a hidden rule sees the
	// same restricted view here as everywhere else — this endpoint used
	// to apply no filtering at all.
	// Rules resolve by lineage against the listed revision, so an older
	// revision hides what the active one does.
	dimRules, _, arErr := writeguard.RuleMaps(ctx, h.db, act.UserID, revisionID)
	if arErr != nil {
		jsonErr(w, arErr, http.StatusInternalServerError)
		return
	}
	if len(dimRules) > 0 {
		allRows, aErr := h.db.Query(ctx, `
			SELECT m.id::text, m.dimension_id::text, COALESCE(m.parent_member_id::text,'')
			FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id
			WHERE d.model_id = $1::uuid`, modelID)
		if aErr == nil {
			edges := make([]writeguard.MemberEdge, 0, 256)
			for allRows.Next() {
				var id, dimID, parentID string
				if allRows.Scan(&id, &dimID, &parentID) == nil {
					edges = append(edges, writeguard.MemberEdge{ID: id, ParentID: parentID, DimID: dimID})
				}
			}
			allRows.Close()
			writeguard.Cascade(edges, dimRules)
		}
	}

	for i, d := range dims {
		// Time members come back in chronological order (time_index), never
		// in code order — the console shows periods as the engine walks them.
		mRows, err := h.db.Query(ctx, `
			SELECT id::text, code, label, parent_member_id::text, properties,
			       period_start::text, period_end::text, time_index, COALESCE(btrim(formula),'')
			FROM model.dimension_member
			WHERE dimension_id=$1::uuid ORDER BY time_index NULLS LAST, sort_order, code
		`, d.ID)
		if err != nil {
			continue
		}
		for mRows.Next() {
			var m devMember
			var propsJSON []byte
			if err := mRows.Scan(&m.ID, &m.Code, &m.Label, &m.ParentMemberID, &propsJSON, &m.PeriodStart, &m.PeriodEnd, &m.TimeIndex, &m.Formula); err != nil {
				continue
			}
			if len(propsJSON) > 0 {
				_ = json.Unmarshal(propsJSON, &m.Properties)
			}
			if dimRules[m.ID] == "hidden" {
				continue
			}
			dims[i].Members = append(dims[i].Members, m)
		}
		mRows.Close()
		if dims[i].Members == nil {
			dims[i].Members = []devMember{}
		}
	}

	if dims == nil {
		dims = []devDimension{}
	}
	jsonOK(w, dims)
}

// ── /api/admin/* ──────────────────────────────────────────────────────────────

type adminRevisionItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

type adminModelItem struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	StorageType    string `json:"storage_type"`
	ActiveRevision string `json:"active_revision"`
	// The app's business-default model: what every business console
	// resolves when no revision pins another model.
	IsDefault bool                `json:"is_default"`
	Revisions []adminRevisionItem `json:"revisions"`
	// How the model's dates read ("DD/MM/YYYY", …; "" for the reader's
	// browser): what the developer set (modeledit.SetDateFormat).
	DateFormat string `json:"date_format"`
	// PercentMode: "units" (25 is 25%) or "fractions" (0.25 is 25%).
	PercentMode string `json:"percent_mode"`
	// The model's share of the tenant's storage as the edition-limits sweep
	// last measured it (internal/plan); absent where the edition sets no
	// storage limit, or before the first measurement.
	StorageBytes *int64 `json:"storage_bytes,omitempty"`
}

type adminAppItem struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Mode        string           `json:"mode"`
	Status      string           `json:"status"`
	Models      []adminModelItem `json:"models"`
	// CanBuild and CanAdmin: as appInfo's (appCapabilities). Developer ›
	// Models lists an application its tenant admin opens but cannot build
	// in without its revisions, and never falls back to it (O201).
	CanBuild bool `json:"can_build"`
	CanAdmin bool `json:"can_admin"`
}

type adminTenantItem struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Plan         string         `json:"plan"`
	CreatedAt    string         `json:"created_at"`
	Applications []adminAppItem `json:"applications"`
	// PlanState is the plan as it applies right now: its limits, and whether
	// the tenant is read-only and why (plan.go).
	PlanState *plan.State `json:"plan_state,omitempty"`
	// Dedicated is whether the tenant has a database of its own: the
	// platform console addresses it by id (X-Tenant-Id) to act on its people.
	Dedicated bool `json:"dedicated,omitempty"`
	// Status and Error say why a dedicated tenant's database could not be
	// read (provisioning, failed, disabled); empty when it was.
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
	// GettingStarted: the tenant holds the Getting started application's
	// models (core.starter_model). Without it, its administrator can add it
	// (POST /api/admin/tenants/{id}/getting-started, O141).
	GettingStarted bool `json:"getting_started"`
}

func (h *handler) adminMe(w http.ResponseWriter, r *http.Request) {
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	jsonOK(w, map[string]any{
		"user_id":      act.UserID,
		"email":        act.Email,
		"display_name": act.Name,
		"roles":        act.Roles,
	})
}

// adminInfraNodes serves GET /api/admin/infra/nodes — the latest health
// sample per cluster node (disk/memory/load), fed by the node-stats
// DaemonSet (deploy/k8s/base/infra/node-stats.yaml), so a filling node disk
// is seen before the kubelet starts evicting pods. A node
// whose newest sample is older than 15 minutes is flagged stale — a stale
// collector is itself a signal (node down, DaemonSet broken).
func (h *handler) adminInfraNodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	// Node health is the platform's, not any tenant's: the console shows
	// the tab at platform scope only, and the API says the same.
	if _, ok := h.requireRole(w, r, "platform_admin"); !ok {
		return
	}
	ctx := r.Context()
	type nodeHealth struct {
		Node           string  `json:"node"`
		DiskTotalGB    float64 `json:"disk_total_gb"`
		DiskUsedGB     float64 `json:"disk_used_gb"`
		DiskPct        int     `json:"disk_pct"`
		MemTotalMB     int     `json:"mem_total_mb"`
		MemAvailableMB int     `json:"mem_available_mb"`
		Load1          float64 `json:"load1"`
		CollectedAt    string  `json:"collected_at"`
		Stale          bool    `json:"stale"`
	}
	rows, err := h.db.Control().Query(ctx, `
		SELECT DISTINCT ON (node) node, disk_total_gb::float8, disk_used_gb::float8, disk_pct,
		       mem_total_mb, mem_available_mb, load1::float8, collected_at::text,
		       collected_at < now() - interval '15 minutes'
		FROM ops.node_stat
		ORDER BY node, collected_at DESC
	`)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	out := []nodeHealth{}
	for rows.Next() {
		var n nodeHealth
		if rows.Scan(&n.Node, &n.DiskTotalGB, &n.DiskUsedGB, &n.DiskPct, &n.MemTotalMB, &n.MemAvailableMB, &n.Load1, &n.CollectedAt, &n.Stale) == nil {
			out = append(out, n)
		}
	}
	jsonOK(w, out)
}

func (h *handler) adminTenants(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin", "developer")
	if !ok {
		return
	}
	isPlatformAdmin := false
	for _, role := range act.Roles {
		if role == "platform_admin" {
			isPlatformAdmin = true
		}
	}

	if r.Method == http.MethodPost {
		if !isPlatformAdmin {
			jsonErr(w, fmt.Errorf("forbidden: only platform_admin can create tenants"), http.StatusForbidden)
			return
		}
		var body createTenantRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
			jsonErr(w, fmt.Errorf("name is required"), http.StatusBadRequest)
			return
		}
		out, status, err := h.createTenant(ctx, act, body)
		if err != nil {
			jsonErr(w, err, status)
			return
		}
		jsonOK(w, out)
		return
	}

	// GET: every database for a platform admin or a platform-wide builder;
	// every home of anyone else, each with their own account there
	// (homesOf). It used to read the routed database, append the person's
	// other dedicated tenants and list their applications by the routed
	// database's roles: a tenant admin of one tenant, a mere member of
	// another, saw all of the other's applications and models (2026-09-30).
	var homes []home
	var unavailable []tenantdb.Tenant
	if isPlatformAdmin || h.isGlobalBuilder(ctx, act) {
		homes, unavailable = h.platformHomes(ctx, act)
	} else {
		homes = h.homesOf(ctx, r, act)
	}
	inCatalog := map[string]bool{}
	if router := h.db.Router(); router != nil {
		if all, err := router.Catalog().List(ctx); err == nil {
			for _, t := range all {
				inCatalog[t.CustomerID] = true
			}
		} else {
			h.log.Warn().Err(err).Msg("tenant catalog listing failed")
		}
	}
	tenants := []adminTenantItem{}
	seen := map[string]bool{}
	for _, hm := range homes {
		// A home lists only by what the person holds there: tenant_admin, or
		// on the developer route developer too. A user there lists
		// nothing — the routed home's roles used to decide every home's.
		holds := hm.Actor.hasRole("platform_admin") || hm.Actor.hasRole("tenant_admin") ||
			(!onAdminRoute(ctx) && hm.Actor.hasRole("developer"))
		if !holds {
			continue
		}
		got, err := h.tenantsIn(tenantdb.WithScope(ctx, hm.Scope), hm.Actor)
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", hm.TenantID).Msg("tenants of one database not listed")
			continue
		}
		for _, t := range got {
			if seen[t.ID] {
				continue
			}
			seen[t.ID] = true
			t.Dedicated = inCatalog[t.ID]
			tenants = append(tenants, t)
		}
	}
	// A dedicated tenant whose database cannot be read is still listed, with
	// why: it used to show with no applications and no explanation.
	for _, t := range unavailable {
		tenants = append(tenants, adminTenantItem{
			ID: t.CustomerID, Name: t.Name, Plan: t.Plan, CreatedAt: t.CreatedAt.Format(time.RFC3339),
			Dedicated: true, Status: t.Status, Error: t.Error, Applications: []adminAppItem{},
		})
	}
	jsonOK(w, tenants)
}

// tenantsIn lists the tenants act reaches in the database ctx is routed to,
// with their applications, models and revisions: every one for a platform
// admin or a platform-wide builder; for a tenant admin, its tenants (on the
// administrator route) or those it administers or builds in; for a
// developer, those its roles and grants reach.
func (h *handler) tenantsIn(ctx context.Context, act *actor) ([]adminTenantItem, error) {
	isPlatformAdmin := act.hasRole("platform_admin")
	isTenantAdmin := false
	isDeveloper := false
	for _, role := range act.Roles {
		if role == "tenant_admin" {
			isTenantAdmin = true
		}
		if role == "developer" {
			isDeveloper = true
		}
	}

	// GET: platform_admin sees all tenants; tenant_admin sees only their own;
	// developer sees tenants for every workspace they have any role assignment in.
	var cRows interface {
		Next() bool
		Scan(...any) error
		Close()
	}
	// scanGrantOnly: the rows carry a fifth column, whether only the
	// account's grants reach the tenant (the tenant_admin branch).
	scanGrantOnly := false
	if isPlatformAdmin || h.isGlobalBuilder(ctx, act) {
		// Platform admins and platform-level developers (no workspace scope)
		// see every tenant.
		rows, err := h.db.Query(ctx, `SELECT id::text, name, plan, created_at::text FROM core.customer ORDER BY created_at`)
		if err != nil {
			return nil, err
		}
		cRows = rows
	} else if isTenantAdmin {
		// tenant_admin: the tenants it is tenant admin of on the
		// administrator route; on the developer-or-administrator one, the
		// tenants it is a developer of too (adminTiers), whose applications
		// it then sees as a developer (isScopedDeveloper below).
		tiers, scopeErr := h.loadAdminTiers(ctx, act)
		if scopeErr != nil {
			return nil, scopeErr
		}
		customerIDs := tiers.ids()
		if onAdminRoute(ctx) {
			customerIDs = tiers.adminIDs()
		}
		// An account with no tenant also sees each tenant its application
		// and model grants are in, with exactly the granted applications
		// (grantOnly, below): its reach there, not its administration.
		rows, err := h.db.Query(ctx,
			`SELECT id::text, name, plan, created_at::text, NOT (id::text = ANY($1)) FROM core.customer c
			 WHERE id::text = ANY($1) OR `+customerlessAdminGrantTenantSQL("$2::uuid", "c.id")+`
			 ORDER BY created_at`,
			customerIDs, act.UserID)
		if err != nil {
			return nil, err
		}
		cRows = rows
		scanGrantOnly = true
	} else {
		// developer: customers reachable through accessible workspace/app/model scope
		rows, err := h.db.Query(ctx, `
				SELECT DISTINCT c.id::text, c.name, c.plan, c.created_at::text
				FROM core.customer c
				JOIN core.workspace w ON w.customer_id = c.id
				JOIN core.application app ON (app.workspace_id = w.id OR app.customer_id = w.customer_id)
				LEFT JOIN identity.role_assignment ra ON ra.workspace_id = w.id AND ra.user_id = $1::uuid
				WHERE (ra.id IS NOT NULL
				       -- or the tenant is the developer's own (identity.user.customer_id)
				       OR c.id = (SELECT customer_id FROM identity."user" WHERE id = $1::uuid)
				       -- or, for a developer with no tenant, one its grants are in
				       OR `+customerlessGrantTenantSQL("$1::uuid", "c.id")+`)
				  AND (
				      NOT EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id=$1::uuid)
				      OR EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id=$1::uuid AND application_id=app.id)
				  )
				  AND (NOT EXISTS (SELECT 1 FROM core.model WHERE application_id=app.id)
				       OR EXISTS (
				      SELECT 1 FROM core.model m
				      WHERE m.application_id=app.id
				        AND (
				            NOT EXISTS (SELECT 1 FROM identity.user_model_access WHERE user_id=$1::uuid)
				            OR EXISTS (SELECT 1 FROM identity.user_model_access WHERE user_id=$1::uuid AND model_id=m.id)
				        )
				  ))
				ORDER BY c.name
			`, act.UserID)
		if err != nil {
			return nil, err
		}
		cRows = rows
	}
	defer cRows.Close()
	tenants := []adminTenantItem{}
	grantOnly := map[string]bool{}
	for cRows.Next() {
		var t adminTenantItem
		dest := []any{&t.ID, &t.Name, &t.Plan, &t.CreatedAt}
		var onlyGranted bool
		if scanGrantOnly {
			dest = append(dest, &onlyGranted)
		}
		if err := cRows.Scan(dest...); err != nil {
			return nil, err
		}
		grantOnly[t.ID] = onlyGranted
		tenants = append(tenants, t)
	}
	cRows.Close()

	isScopedDeveloper := isDeveloper && !isPlatformAdmin && !h.isGlobalBuilder(ctx, act)
	for i, t := range tenants {
		tenants[i].PlanState = h.planStateFor(ctx, t.ID)
		tenants[i].Applications = []adminAppItem{}
		// Every application of the tenant — belonging to it directly
		// (customer_id) or through its workspace (workspace_id, customer_id
		// NULL) — then the ones act opens on this route, and of each the
		// models it opens (openableApps, openableModels: the gate's own rule).
		// The list used to restate the gate per role and narrowed a tenant
		// admin that is also a developer by its application and model grants,
		// which never narrow the admin arm: an application of its own tenant
		// it opened was missing here (2026-10-31).
		order := "a.created_at"
		if isScopedDeveloper && !grantOnly[t.ID] {
			order = "a.name"
		}
		apps, err := h.tenantApplications(ctx, t.ID, order)
		if err == nil {
			apps, err = h.openTenantApplications(ctx, act, apps)
		}
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", t.ID).Msg("applications of a tenant not listed")
			continue
		}
		for j := range apps {
			h.addModelDetails(ctx, apps[j].ID, apps[j].Models)
		}
		tenants[i].Applications = apps
	}
	// Which of them hold the Getting started application (O141).
	if rows, err := h.db.Query(ctx, `SELECT DISTINCT customer_id::text FROM core.starter_model WHERE model_id IS NOT NULL`); err == nil {
		held := map[string]bool{}
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				held[id] = true
			}
		}
		rows.Close()
		for i := range tenants {
			tenants[i].GettingStarted = held[tenants[i].ID]
		}
	}

	return tenants, nil
}

// tenantApplications is every application of tenant customerID, each with
// every one of its models, in order (an SQL ORDER BY over
// core.application a). addModelDetails adds what a listed model shows.
func (h *handler) tenantApplications(ctx context.Context, customerID, order string) ([]adminAppItem, error) {
	aRows, err := h.db.Query(ctx, `
		SELECT a.id::text, a.name, a.mode::text, a.status::text, a.description
		FROM core.application a
		LEFT JOIN core.workspace aw ON aw.id = a.workspace_id
		WHERE a.customer_id=$1::uuid OR aw.customer_id=$1::uuid
		ORDER BY `+order, customerID)
	if err != nil {
		return nil, err
	}
	var apps []adminAppItem
	for aRows.Next() {
		var ap adminAppItem
		if err := aRows.Scan(&ap.ID, &ap.Name, &ap.Mode, &ap.Status, &ap.Description); err == nil {
			apps = append(apps, ap)
		}
	}
	aRows.Close()
	if err := aRows.Err(); err != nil {
		return nil, err
	}
	for i := range apps {
		apps[i].Models = h.applicationModels(ctx, apps[i].ID)
	}
	return apps, nil
}

// applicationModels is every model of appID. Models created in one
// transaction (sign-up's starter models) share a created_at; the
// application's default goes first among them, then name and id, so the
// list does not reshuffle.
func (h *handler) applicationModels(ctx context.Context, appID string) []adminModelItem {
	models := []adminModelItem{}
	mRows, err := h.db.Query(ctx,
		`SELECT id::text, name, storage_type::text, COALESCE(active_revision_name,''), description,
		        (id = (SELECT default_model_id FROM core.application WHERE id=$1::uuid)) IS TRUE, date_format, percent_mode
		 FROM core.model WHERE application_id=$1::uuid
		 ORDER BY created_at,
		          (id = (SELECT default_model_id FROM core.application WHERE id=$1::uuid)) IS TRUE DESC,
		          name, id`, appID)
	if err != nil {
		return models
	}
	for mRows.Next() {
		var m adminModelItem
		if mRows.Scan(&m.ID, &m.Name, &m.StorageType, &m.ActiveRevision, &m.Description, &m.IsDefault, &m.DateFormat, &m.PercentMode) == nil {
			models = append(models, m)
		}
	}
	mRows.Close()
	return models
}

// addModelDetails adds to models, all of appID, their revisions and the
// storage each takes.
func (h *handler) addModelDetails(ctx context.Context, appID string, models []adminModelItem) {
	// Read apart from the models, so a tenant whose sizes cannot be read
	// still lists its models.
	sizes := map[string]int64{}
	if sRows, err := h.db.Query(ctx, `SELECT s.model_id::text, s.bytes FROM runtime.model_storage s
		JOIN core.model m ON m.id = s.model_id WHERE m.application_id = $1::uuid`, appID); err == nil {
		for sRows.Next() {
			var id string
			var b int64
			if sRows.Scan(&id, &b) == nil {
				sizes[id] = b
			}
		}
		sRows.Close()
	}
	for i := range models {
		if b, ok := sizes[models[i].ID]; ok {
			models[i].StorageBytes = &b
		}
		models[i].Revisions = []adminRevisionItem{}
		rRows, rErr := h.db.Query(ctx,
			`SELECT id::text, name, created_at::text FROM model.revision WHERE model_id=$1::uuid ORDER BY created_at`, models[i].ID)
		if rErr != nil {
			continue
		}
		for rRows.Next() {
			var r adminRevisionItem
			if rRows.Scan(&r.ID, &r.Name, &r.CreatedAt) == nil {
				models[i].Revisions = append(models[i].Revisions, r)
			}
		}
		rRows.Close()
	}
}

// openTenantApplications keeps the applications of apps that act opens on
// the route ctx arrived through, each with only the models it opens
// (openableApps, openableModels).
func (h *handler) openTenantApplications(ctx context.Context, act *actor, apps []adminAppItem) ([]adminAppItem, error) {
	var appIDs, modelIDs []string
	for _, ap := range apps {
		appIDs = append(appIDs, ap.ID)
		for _, m := range ap.Models {
			modelIDs = append(modelIDs, m.ID)
		}
	}
	open, err := h.openableApps(ctx, act, appIDs)
	if err != nil {
		return nil, err
	}
	modelOpen, err := h.openableModels(ctx, act, modelIDs)
	if err != nil {
		return nil, err
	}
	build, admin, err := h.appCapabilities(ctx, act, appIDs)
	if err != nil {
		return nil, err
	}
	out := []adminAppItem{}
	for _, ap := range apps {
		if !open[ap.ID] {
			continue
		}
		ap.CanBuild, ap.CanAdmin = build[ap.ID], admin[ap.ID]
		kept := []adminModelItem{}
		for _, m := range ap.Models {
			if modelOpen[m.ID] {
				kept = append(kept, m)
			}
		}
		ap.Models = kept
		out = append(out, ap)
	}
	return out, nil
}

type userAssignment struct {
	Role          string `json:"role"`
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
	CustomerName  string `json:"customer_name"`
}

type adminUserItem struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	// DisabledAt is set when the account was deactivated (SCIM, or an
	// administrator: POST /api/admin/users/{id}/disable); such a
	// user cannot sign in.
	DisabledAt  *string          `json:"disabled_at,omitempty"`
	CreatedAt   string           `json:"created_at"`
	Assignments []userAssignment `json:"assignments"`
	AppIDs      []string         `json:"app_ids"`
	ModelIDs    []string         `json:"model_ids"`
	// HomeTenant is where the account's own tenant is, seen from the caller:
	// "own", "other" or "none" (homeTenant); Permissions the account-level
	// actions the caller may take on it (accountPermissionsFor).
	HomeTenant  string             `json:"home_tenant"`
	Permissions accountPermissions `json:"permissions"`
	// GrantableRoles are the roles the caller may grant the account with
	// no workspace (unscopedGrantableRoles); inside a workspace, the
	// workspace's grantable_roles (GET /api/admin/workspaces) apply.
	GrantableRoles []string `json:"grantable_roles"`
	// PlatformAccount is set, for a caller that is no platform admin, on a
	// platform admin's or platform-wide builder's account other than its
	// own: its roles are a platform admin's to change
	// (platformAccountRolesAllowed), so none are offered.
	PlatformAccount bool `json:"platform_account,omitempty"`
	// TenantID is the database the row lives in, as the console addresses
	// it (X-Tenant-Id): a dedicated tenant's id, controlPlaneAddress for the
	// control plane, or "" with a single database. The same person has a
	// row, and an id, in each database that holds them. TenantName names a
	// dedicated tenant.
	TenantID   string `json:"tenant_id"`
	TenantName string `json:"tenant_name,omitempty"`
}

func (h *handler) adminUsers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	if r.Method == http.MethodPost {
		// delegate to action handler with empty id (create path)
		r2 := r.Clone(ctx)
		r2.URL.Path = "/api/admin/users/"
		h.adminUserAction(w, r2)
		return
	}

	// One list across databases (homesOf, platformHomes): every database for
	// a platform admin or a platform-wide builder, every home for anyone
	// else, each read with the caller's account there; X-Tenant-Id names one.
	// Each row says which database it lives in (tenant_id), and the console
	// addresses what it does with the row there. It used to list the
	// database the request was routed to — for a platform admin, the control
	// plane, or whichever tenant the application last opened belonged to.
	var homes []home
	switch {
	case r.Header.Get(tenantHeader) != "" || h.db.Router() == nil:
		homes = []home{{TenantID: tenantdb.TenantFrom(ctx), Scope: routedScope(ctx), Actor: act}}
	case h.isPlatformLevel(ctx, act):
		homes, _ = h.platformHomes(ctx, act)
	default:
		homes = h.homesOf(ctx, r, act)
	}
	names := h.tenantNames(ctx)
	users := []adminUserItem{}
	for _, hm := range homes {
		got, err := h.usersIn(tenantdb.WithScope(ctx, hm.Scope), hm.Actor)
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", hm.TenantID).Msg("users of one database not listed")
			continue
		}
		for i := range got {
			got[i].TenantID, got[i].TenantName = h.homeAddress(hm.TenantID), names[hm.TenantID]
		}
		users = append(users, got...)
	}
	jsonOK(w, users)
}

// usersIn lists the people act may see in the database ctx is routed to,
// with what act may do to each.
func (h *handler) usersIn(ctx context.Context, act *actor) ([]adminUserItem, error) {
	// Every tenant the caller holds a tier in (adminTiers): a developer tier
	// lists its tenant's people too, and acts on them as a developer.
	tiers, err := h.loadAdminTiers(ctx, act)
	if err != nil {
		return nil, err
	}
	all, customerIDs := tiers.all, tiers.ids()
	if !all && len(customerIDs) == 0 {
		return []adminUserItem{}, nil
	}
	scopeWhere := ""
	args := []any{}
	if !all {
		scopeWhere = `
			AND (
			    u.customer_id::text = ANY($1)
			    OR u.id = $2::uuid
			    OR EXISTS (
			        SELECT 1
			        FROM identity.role_assignment ra_scope
			        JOIN core.workspace w_scope ON w_scope.id=ra_scope.workspace_id
			        WHERE ra_scope.user_id=u.id AND w_scope.customer_id::text = ANY($1)
			    )
			    OR EXISTS (
			        SELECT 1 FROM identity.user_app_access ua_scope
			        JOIN core.application app_scope ON app_scope.id=ua_scope.application_id
			        WHERE ua_scope.user_id=u.id AND app_scope.customer_id::text = ANY($1)
			    )
			    OR EXISTS (
			        SELECT 1 FROM identity.user_model_access um_scope
			        JOIN core.model m_scope ON m_scope.id=um_scope.model_id
			        JOIN core.application app_scope2 ON app_scope2.id=m_scope.application_id
			        WHERE um_scope.user_id=u.id AND app_scope2.customer_id::text = ANY($1)
			    )
			)`
		args = append(args, customerIDs, act.UserID)
	}
	// Of each account listed, only what it holds in the caller's tenants is
	// shown: its roles in their workspaces (and, when its home is one of
	// them or it has none, its roles without a workspace, which apply
	// there), its grants to their applications and models. Adding an
	// existing account to a tenant (addExistingAccount) brings any account
	// into the list, which then showed every tenant it belonged to, by
	// name, and every application and model it was granted (2026-09-30).
	assignmentShown, appShown, modelShown := "TRUE", "TRUE", "TRUE"
	if !all {
		// The caller's own account it sees whole.
		assignmentShown = `(u.id = $2::uuid OR w.customer_id::text = ANY($1)
		    OR (ra.workspace_id IS NULL AND (u.customer_id IS NULL OR u.customer_id::text = ANY($1))))`
		appShown = `(u.id = $2::uuid OR ua.application_id IN (SELECT a.id FROM core.application a
		    LEFT JOIN core.workspace aw ON aw.id = a.workspace_id WHERE COALESCE(a.customer_id, aw.customer_id)::text = ANY($1)))`
		modelShown = `(u.id = $2::uuid OR um.model_id IN (SELECT m.id FROM core.model m JOIN core.application a ON a.id = m.application_id
		    LEFT JOIN core.workspace aw ON aw.id = a.workspace_id WHERE COALESCE(a.customer_id, aw.customer_id)::text = ANY($1)))`
	}

	rows, err := h.db.Query(ctx, `
			SELECT u.id::text, u.email, u.display_name, u.created_at::text, u.disabled_at::text,
			       COALESCE(
			           json_agg(
		               json_build_object(
		                   'role',           ra.role::text,
		                   'workspace_id',   COALESCE(ra.workspace_id::text, ''),
		                   'workspace_name', COALESCE(w.name, ''),
		                   'customer_name',  COALESCE(cust.name, '')
		               ) ORDER BY cust.name, w.name, ra.role
		           ) FILTER (WHERE ra.id IS NOT NULL AND `+assignmentShown+`),
		           '[]'::json
		       ) AS assignments,
		       COALESCE(
		           (SELECT ARRAY_AGG(ua.application_id::text) FROM identity.user_app_access ua WHERE ua.user_id = u.id AND `+appShown+`),
		           ARRAY[]::text[]
		       ) AS app_ids,
		       COALESCE(
		           (SELECT ARRAY_AGG(um.model_id::text) FROM identity.user_model_access um WHERE um.user_id = u.id AND `+modelShown+`),
		           ARRAY[]::text[]
		       ) AS model_ids
			FROM identity.user u
			LEFT JOIN identity.role_assignment ra ON ra.user_id = u.id
			LEFT JOIN core.workspace w ON w.id = ra.workspace_id
			LEFT JOIN core.customer cust ON cust.id = w.customer_id
			WHERE NOT u.stand_in `+scopeWhere+`
			GROUP BY u.id, u.email, u.display_name, u.created_at, u.disabled_at
			ORDER BY u.created_at
		`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []adminUserItem
	for rows.Next() {
		var u adminUserItem
		var assignmentsJSON []byte
		if err := rows.Scan(&u.ID, &u.Email, &u.DisplayName, &u.CreatedAt, &u.DisabledAt, &assignmentsJSON, &u.AppIDs, &u.ModelIDs); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(assignmentsJSON, &u.Assignments); err != nil || u.Assignments == nil {
			u.Assignments = []userAssignment{}
		}
		if u.AppIDs == nil {
			u.AppIDs = []string{}
		}
		if u.ModelIDs == nil {
			u.ModelIDs = []string{}
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if users == nil {
		users = []adminUserItem{}
	}
	if err := h.withUserPermissions(ctx, act, tiers, users); err != nil {
		return nil, err
	}
	if !all {
		refused, err := h.refusedInvitations(ctx, act, tiers, users)
		if err != nil {
			return nil, err
		}
		users = append(users, refused...)
	}
	return users, nil
}

// refusedInvitations lists the caller's tenants' refused invitations
// (identity.refused_invitation) as pending people with nothing granted, as
// a person of the tenant with no roles is listed — leaving out an address a
// listed account already has. A platform admin sees the accounts
// themselves, so they are listed to tenant callers only.
func (h *handler) refusedInvitations(ctx context.Context, act *actor, tiers adminTiers, listed []adminUserItem) ([]adminUserItem, error) {
	known := map[string]bool{}
	for _, u := range listed {
		known[strings.ToLower(strings.TrimSpace(u.Email))] = true
	}
	rows, err := h.db.Query(ctx, `
		SELECT id::text, customer_id::text, email, display_name, created_at::text
		FROM identity.refused_invitation WHERE customer_id::text = ANY($1) ORDER BY created_at`, tiers.ids())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminUserItem
	for rows.Next() {
		var u adminUserItem
		var tenant string
		if err := rows.Scan(&u.ID, &tenant, &u.Email, &u.DisplayName, &u.CreatedAt); err != nil {
			return nil, err
		}
		if known[strings.ToLower(strings.TrimSpace(u.Email))] {
			continue
		}
		f := accountFacts{ID: u.ID, CustomerID: tenant}
		u.Assignments, u.AppIDs, u.ModelIDs = []userAssignment{}, []string{}, []string{}
		u.HomeTenant, u.Permissions = accountPermissionsFor(act, tiers, f)
		u.GrantableRoles = unscopedGrantableRoles(ctx, act, tiers, tenant)
		out = append(out, u)
	}
	return out, rows.Err()
}

type auditEventItem struct {
	ID              string `json:"id"`
	Category        string `json:"category"`
	EventType       string `json:"event_type"`
	ActorName       string `json:"actor_name"`
	ActorRole       string `json:"actor_role"`
	ApplicationID   string `json:"application_id"`
	ApplicationName string `json:"application_name"`
	ResourceType    string `json:"resource_type"`
	ResourceID      string `json:"resource_id"`
	RevisionID      string `json:"revision_id"`
	RevisionName    string `json:"revision_name"`
	Metadata        any    `json:"metadata"`
	OccurredAt      string `json:"occurred_at"`
	// TenantID and TenantName are the database the event was recorded in,
	// as adminUserItem's: a platform admin's log spans every database.
	TenantID   string `json:"tenant_id"`
	TenantName string `json:"tenant_name,omitempty"`
}

func (h *handler) adminAudit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// The admin gate admits tenant_admin as well as platform_admin, and this
	// endpoint used to return the most recent 200 events across EVERY tenant
	// with no filter at all — leaking other customers' event types, actor
	// names, resource IDs and metadata. platform_admin keeps the global view;
	// a tenant admin sees only events attributable to their own customers,
	// via the same adminScopeCustomerIDs the rest of the admin surface uses.
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// Across databases as the users list is (adminUsers): a platform admin's
	// log is every database's newest events, each naming its tenant; it used
	// to be the control plane's alone, or the routed tenant's. X-Tenant-Id
	// names one tenant: a shared-database tenant's own events, which used to
	// be the whole control plane's under its name.
	want := r.Header.Get(tenantHeader)
	var homes []home
	switch {
	case want != "" || h.db.Router() == nil:
		homes = []home{{TenantID: tenantdb.TenantFrom(ctx), Scope: routedScope(ctx), Actor: act}}
	case h.isPlatformLevel(ctx, act):
		homes, _ = h.platformHomes(ctx, act)
	default:
		homes = h.homesOf(ctx, r, act)
	}
	narrowTo := ""
	if act.hasRole("platform_admin") && want != "" && want != controlPlaneAddress && tenantdb.TenantFrom(ctx) == "" {
		narrowTo = want
	}
	names := h.tenantNames(ctx)
	events := []auditEventItem{}
	for _, hm := range homes {
		got, err := h.auditEventsIn(tenantdb.WithScope(ctx, hm.Scope), hm.Actor, narrowTo)
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", hm.TenantID).Msg("audit events of one database not listed")
			continue
		}
		for i := range got {
			got[i].TenantID, got[i].TenantName = h.homeAddress(hm.TenantID), names[hm.TenantID]
		}
		events = append(events, got...)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].OccurredAt > events[j].OccurredAt })
	if len(events) > 200 {
		events = events[:200]
	}
	jsonOK(w, events)
}

// auditEventsIn lists the newest 200 audit events act may see in the
// database ctx is routed to (auditScope), or — narrowTo set, for a platform
// admin — that tenant's events only.
func (h *handler) auditEventsIn(ctx context.Context, act *actor, narrowTo string) ([]auditEventItem, error) {
	cond, args, visible, err := h.auditScope(ctx, act)
	if err != nil {
		return nil, err
	}
	if !visible {
		return []auditEventItem{}, nil
	}
	if narrowTo != "" {
		cond, args = auditTenantsCond, []any{[]string{narrowTo}}
	}
	scopeWhere := ""
	if cond != "" {
		scopeWhere = " WHERE " + cond
	}

	rows, err := h.db.Query(ctx, `
		SELECT ae.id::text, ae.category::text, ae.event_type,
		       COALESCE(u.display_name, 'system') AS actor_name,
		       COALESCE(ae.actor_role, '') AS actor_role,
		       COALESCE(ae.application_id::text, '') AS application_id,
		       COALESCE(app.name, '') AS application_name,
		       COALESCE(ae.resource_type, '') AS resource_type,
		       COALESCE(ae.resource_id, '') AS resource_id,
		       COALESCE(ae.revision_id::text, '') AS revision_id,
		       COALESCE(s.name, '') AS revision_name,
		       ae.metadata,
		       ae.occurred_at::text
		FROM audit.audit_event ae
		LEFT JOIN identity.user u ON u.id = ae.actor_user_id
		LEFT JOIN core.application app ON app.id = ae.application_id
		LEFT JOIN model.revision s ON s.id = ae.revision_id`+scopeWhere+`
		ORDER BY ae.occurred_at DESC
		LIMIT 200
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := []auditEventItem{}
	for rows.Next() {
		var e auditEventItem
		var metaJSON []byte
		if err := rows.Scan(&e.ID, &e.Category, &e.EventType, &e.ActorName, &e.ActorRole, &e.ApplicationID, &e.ApplicationName, &e.ResourceType, &e.ResourceID, &e.RevisionID, &e.RevisionName, &metaJSON, &e.OccurredAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(metaJSON, &e.Metadata)
		events = append(events, e)
	}
	return events, rows.Err()
}

// auditScope is the one definition of which audit events an administrator
// may see, shared by the listing and the enterprise export so the two can
// never disagree. It returns a boolean SQL condition over the aliases ae
// (audit.audit_event), u (the actor) and app (the application), with its
// arguments numbered from $1; an empty condition means everything (a
// platform admin). visible is false for an admin with no tenant at all.
//
// An event is in scope when its application belongs to one of the admin's
// customers, or (for events with no application — user/tenant admin
// actions) when its actor is a user of one of them. Events with neither are
// platform-level and stay platform_admin-only.
func (h *handler) auditScope(ctx context.Context, act *actor) (cond string, args []any, visible bool, err error) {
	all, customerIDs, err := h.adminScopeCustomerIDs(ctx, act)
	if err != nil {
		return "", nil, false, err
	}
	if all {
		return "", nil, true, nil
	}
	if len(customerIDs) == 0 {
		return "", nil, false, nil
	}
	// An event marked for the platform only (auditPlatformOnly) is never a
	// tenant's: refusing to add an existing account to a tenant is recorded
	// with why, which said whose the address was (refuseExistingAccount).
	return auditTenantsCond + ` AND ae.metadata->>'` + auditVisibilityKey + `' IS DISTINCT FROM '` + auditPlatformOnly + `'`,
		[]any{customerIDs}, true, nil
}

// auditTenantsCond is true for an audit event of one of the tenants $1
// names: its application's, or — with no application — its actor's, or —
// with no actor either, a change the server itself made to a person (a
// second step removed with its command) — the person's.
const auditTenantsCond = `(
		    app.customer_id::text = ANY($1)
		    OR EXISTS (
		        SELECT 1 FROM core.workspace w_scope
		        WHERE w_scope.id = app.workspace_id AND w_scope.customer_id::text = ANY($1)
		    )
		    OR (ae.application_id IS NULL AND u.customer_id::text = ANY($1))
		    OR (ae.application_id IS NULL AND ae.actor_user_id IS NULL AND ae.resource_type = 'identity_user'
		        AND EXISTS (SELECT 1 FROM identity.user r_scope
		                    WHERE r_scope.id::text = ae.resource_id AND r_scope.customer_id::text = ANY($1)))
		)`

// ── /api/admin/workspaces ─────────────────────────────────────────────────────

func (h *handler) adminWorkspaces(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// Across databases as the users list is (adminUsers): each workspace
	// says which database it lives in (tenant_id), where a role in it is
	// granted.
	var homes []home
	switch {
	case r.Header.Get(tenantHeader) != "" || h.db.Router() == nil:
		homes = []home{{TenantID: tenantdb.TenantFrom(ctx), Scope: routedScope(ctx), Actor: act}}
	case h.isPlatformLevel(ctx, act):
		homes, _ = h.platformHomes(ctx, act)
	default:
		homes = h.homesOf(ctx, r, act)
	}
	out := []adminWorkspaceItem{}
	for _, hm := range homes {
		got, err := h.workspacesIn(tenantdb.WithScope(ctx, hm.Scope), hm.Actor)
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", hm.TenantID).Msg("workspaces of one database not listed")
			continue
		}
		for i := range got {
			got[i].TenantID = h.homeAddress(hm.TenantID)
		}
		out = append(out, got...)
	}
	jsonOK(w, out)
}

// adminWorkspaceItem is one workspace of GET /api/admin/workspaces.
// GrantableRoles and ManageAccess are what the caller may do in the
// workspace, by its tier in the workspace's tenant: the console offers those
// and no more. It used to offer what the caller's roles merged across its
// tenants allowed, and each attempt the tier forbade was refused
// (2026-09-30). TenantID is the database it lives in, as adminUserItem's.
type adminWorkspaceItem struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	CustomerName   string   `json:"customer_name"`
	CustomerID     string   `json:"customer_id"`
	GrantableRoles []string `json:"grantable_roles"`
	ManageAccess   bool     `json:"manage_access"`
	TenantID       string   `json:"tenant_id"`
}

// workspacesIn lists the workspaces of every tenant act holds a tier in
// (adminTiers), in the database ctx is routed to: a developer places people
// in its tenant's workspaces too.
func (h *handler) workspacesIn(ctx context.Context, act *actor) ([]adminWorkspaceItem, error) {
	tiers, err := h.loadAdminTiers(ctx, act)
	if err != nil {
		return nil, err
	}
	all, customerIDs := tiers.all, tiers.ids()
	if !all && len(customerIDs) == 0 {
		return []adminWorkspaceItem{}, nil
	}
	scopeWhere := ""
	args := []any{}
	if !all {
		scopeWhere = `WHERE c.id::text = ANY($1)`
		args = append(args, customerIDs)
	}
	rows, err := h.db.Query(ctx, `
		SELECT w.id::text, w.name, c.name AS customer_name, c.id::text AS customer_id
		FROM core.workspace w
		JOIN core.customer c ON c.id = w.customer_id
		`+scopeWhere+`
		ORDER BY c.name, w.name
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []adminWorkspaceItem{}
	for rows.Next() {
		var item adminWorkspaceItem
		if err := rows.Scan(&item.ID, &item.Name, &item.CustomerName, &item.CustomerID); err != nil {
			return nil, err
		}
		tierRoles := tiers.rolesIn(item.CustomerID)
		item.GrantableRoles = slices.DeleteFunc(workspaceGrantableRoles(act, tierRoles), func(role string) bool {
			return dedicatedGrantErr(ctx, role, item.ID, "") != nil
		})
		item.ManageAccess = canManageResourceAccess(tierRoles)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ── Import ────────────────────────────────────────────────────────────────────

// importUpload serves POST /api/import/upload. Open to any authenticated
// actor (no role gate) — a cost-center manager must be able to import their
// own scope's facts exactly as they can write cells directly; the only
// generic write guard is writeguard.CheckWrite (called from inside
// importpkg.Store.CommitImport), applied identically regardless of caller.
//
// Accepts either "csv" (text) or "xlsx_base64" (a native .xlsx workbook,
// base64-encoded — multipart/form-data would be the more natural transport
// but this keeps the endpoint's existing pure-JSON contract). Either way,
// rows are resolved through importpkg.ResolveRows: column headers map to
// metric/dimension NAMES (no UUID pasting required — see its doc comment),
// every referenced member is validated as a leaf, every value must be a
// non-negative number, and if ANY row fails validation the WHOLE file is
// rejected atomically — nothing is staged or committed.
func (h *handler) importUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	extendImportDeadlines(w)
	started := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20) // 16 MB limit
	key, ok := importIdempotencyKey(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	// A file import takes a turn of the tenant's heavy work (O040).
	turnCtx, releaseTurn, turnOK := h.heavyWork(ctx, w, r)
	if !turnOK {
		return
	}
	defer releaseTurn()
	ctx = turnCtx
	r = r.WithContext(ctx)

	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}

	var body struct {
		CSV        string `json:"csv"`
		XLSXBase64 string `json:"xlsx_base64"`
		RevisionID string `json:"revision_id"`
		ImportMode string `json:"import_mode"` // "incremental" (default) | "replace" | "full_reload"
		// DryRun reads and checks every row and imports nothing: the
		// wizard's Validate step, which used to pass a row naming a member
		// the model does not have and leave the refusal to the commit.
		DryRun bool `json:"dry_run"`
		// RowLines is the line in the person's file of each data row of
		// csv, when csv was written out of it (the Import Wizard's):
		// every answer about a row names that line (importpkg.RenumberRows).
		RowLines []int `json:"row_lines"`
		// GridID and FileName describe the import in Recent Imports: the
		// grid the file was mapped for (one of the revision's) and the
		// person's file. Neither changes what is imported.
		GridID   string `json:"grid_id"`
		FileName string `json:"file_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.CSV == "" && body.XLSXBase64 == "") {
		jsonErr(w, fmt.Errorf("the file is empty (send its rows as csv, or the workbook as xlsx_base64)"), http.StatusBadRequest)
		return
	}

	// The body's revision picks WHICH of the app's models this import is
	// for (multi-model apps) — must happen before the revision/model
	// consistency check below.
	modelID = h.pinModelForBodyRevision(ctx, r, modelID, body.RevisionID)

	// Resolve revision — use provided revision_id or fall back to model's active revision.
	if !h.requireRevisionInModel(w, r, body.RevisionID, modelID) {
		return
	}
	revisionID := body.RevisionID
	if revisionID == "" {
		err = h.db.QueryRow(ctx, `
			SELECT COALESCE(active_revision_id::text,
			       (SELECT id::text FROM model.revision WHERE model_id=$1::uuid ORDER BY created_at LIMIT 1))
			FROM core.model WHERE id=$1::uuid
		`, modelID).Scan(&revisionID)
		if err != nil {
			jsonErr(w, fmt.Errorf("resolve revision: %w", err), http.StatusInternalServerError)
			return
		}
	}

	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	userID := act.UserID
	store := importpkg.NewStore(h.db.For(ctx))
	if key != "" && !body.DryRun && !h.replayKeyedImport(w, ctx, store, modelID, userID, key, "grid", gridImportReplay) {
		return
	}

	// Check system_managed FIRST, before any file parsing: a system_managed
	// revision typically has no metric_def/dimension_def rows of its own
	// (it's only ever populated by an approval-triggered copy), so column
	// classification against it would fail with a confusing "unknown
	// column" error that masks the real reason — this revision isn't
	// writable through import at all, regardless of the file's contents.
	systemManaged, smErr := writeguard.SystemManaged(ctx, h.db.For(ctx), revisionID)
	if smErr != nil {
		jsonErr(w, fmt.Errorf("check system-managed: %w", smErr), http.StatusInternalServerError)
		return
	}
	if systemManaged {
		jsonErr(w, fmt.Errorf("this revision is system-managed and read-only"), http.StatusForbidden)
		return
	}

	var header []string
	var rawRows []importpkg.RawRow
	if body.XLSXBase64 != "" {
		raw, decErr := base64.StdEncoding.DecodeString(body.XLSXBase64)
		if decErr != nil {
			jsonErr(w, fmt.Errorf("xlsx_base64: %w", decErr), http.StatusBadRequest)
			return
		}
		header, rawRows, err = importpkg.ParseXLSXRows(raw)
	} else {
		header, rawRows, err = importpkg.ParseCSVRows([]byte(body.CSV))
		importpkg.RenumberRows(rawRows, body.RowLines)
	}
	if err != nil {
		jsonErr(w, fmt.Errorf("parse file: %w", err), http.StatusBadRequest)
		return
	}

	staged, importErrs, err := importpkg.ResolveRows(ctx, h.db.For(ctx), modelID, revisionID, header, rawRows)
	if err != nil {
		jsonErr(w, fmt.Errorf("parse file: %w", err), http.StatusBadRequest)
		return
	}
	okRows, failedRows := fileRows(staged, importErrs)
	if body.DryRun {
		jsonOK(w, map[string]any{
			"dry_run": true, "rows": okRows, "values": len(staged),
			"error_rows": failedRows, "errors": importErrorRows(importErrs),
		})
		return
	}
	// Atomic: any row failing validation rejects the whole file. Nothing is
	// staged or committed — the caller fixes the file and re-uploads, rather
	// than silently getting a partial import. The refused import is kept in
	// Recent Imports with its reasons: it used to leave no line there.
	mode := importpkg.ImportMode(body.ImportMode)
	details := h.gridJobDetails(ctx, revisionID, body.GridID, mode, body.FileName, started)
	if len(importErrs) > 0 {
		if job, jErr := store.CreateImportJob(ctx, modelID, revisionID, "upload", userID, nil); jErr != nil {
			h.log.Warn().Err(jErr).Msg("record a refused import")
		} else {
			if sErr := store.StageRows(ctx, job.Id, nil, importErrs); sErr != nil {
				h.log.Warn().Err(sErr).Msg("record a refused import's errors")
			}
			h.describeImportJob(ctx, store, job.Id, details)
		}
		jsonGridRowErrs(w, staged, importErrs)
		return
	}
	if len(staged) == 0 {
		jsonErr(w, fmt.Errorf("file contained no data rows"), http.StatusBadRequest)
		return
	}

	if cid := h.customerOfModel(ctx, modelID); cid != "" && h.plans != nil {
		if err := cmp.Or(h.plans.CheckFactRows(ctx, h.db.For(ctx), cid, modelID, len(staged)), h.plans.CheckStorage(ctx, h.db.For(ctx), cid)); err != nil {
			h.jsonLimitErr(w, err)
			return
		}
	}
	job, err := store.CreateImportJob(ctx, modelID, revisionID, "upload", userID, nil)
	if err != nil {
		jsonErr(w, fmt.Errorf("create job: %w", err), http.StatusInternalServerError)
		return
	}
	if key != "" {
		if err := store.SetJobKey(ctx, job.Id, key); errors.Is(err, importpkg.ErrImportKeyInUse) {
			_ = store.ReleaseKey(ctx, job.Id)
			jsonErr(w, err, http.StatusConflict)
			return
		} else if err != nil {
			jsonErr(w, fmt.Errorf("record the idempotency key: %w", err), http.StatusInternalServerError)
			return
		}
	}
	h.describeImportJob(ctx, store, job.Id, details)
	// An import refused before its commit saved nothing: its key is freed
	// (the job aborted), so sent again it runs — and is refused again —
	// instead of being answered "still running" for ten minutes.
	releaseKey := func() {
		if key != "" {
			if err := store.ReleaseKey(context.WithoutCancel(ctx), job.Id); err != nil {
				h.log.Warn().Err(err).Str("job_id", job.Id).Msg("release the idempotency key of a refused import")
			}
		}
	}
	if err := store.StageRows(ctx, job.Id, staged, nil); err != nil {
		releaseKey()
		jsonErr(w, fmt.Errorf("stage: %w", err), http.StatusInternalServerError)
		return
	}

	metricIDs, err := store.CommitImport(ctx, job.Id, modelID, revisionID, userID, mode)
	if err != nil {
		releaseKey()
		if errors.Is(err, importpkg.ErrWriteDenied) {
			jsonErr(w, err, http.StatusForbidden)
			return
		}
		jsonErr(w, fmt.Errorf("commit: %w", err), http.StatusInternalServerError)
		return
	}

	if len(metricIDs) > 0 {
		h.recalcAfterImport(ctx, modelID, revisionID, "import", metricIDs)
	}
	h.afterImportCommit(ctx, modelID, mode)

	var appID string
	_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventImportUploaded,
		ActorUserID: userID, ActorRole: strings.Join(act.Roles, ","),
		ApplicationID: appID, ResourceType: "import_job", ResourceID: job.Id, RevisionID: revisionID,
		Metadata: map[string]string{"rows": strconv.Itoa(len(staged)), "import_mode": string(mode)},
	})
	jsonOK(w, map[string]any{
		"job_id":      job.Id,
		"status":      "committed",
		"total_rows":  len(staged),
		"valid_rows":  len(staged),
		"error_rows":  0,
		"revision_id": revisionID,
		"rows":        okRows,
		"values":      len(staged),
		// The calculated metrics the values reach are being recalculated:
		// a read right away can still show them from before the load (the
		// grid read says recalc_pending until the pass lands).
		"recalculating": h.recalcPending(ctx, revisionID),
	})
}

func (h *handler) importJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// ?revision_id= names the model (resolveDemoModelID): the Integrations
	// page asks for the history of the model it builds, which listed the
	// application's default model's instead when that was another. The list
	// is that revision's (ListImportJobs).
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	store := importpkg.NewStore(h.db.For(ctx))
	// The newest 20, or ?limit= up to 200: Recent Imports asks for more so
	// its search finds older imports (2026-11-21).
	limit := int32(20)
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = int32(min(n, 200))
	}
	jobs, err := store.ListImportJobs(ctx, modelID, r.URL.Query().Get("revision_id"), limit)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// Each job with its revision's name, what it imported from which file,
	// by whom and how long it took, and, refused, its first problem: Recent
	// Imports read a revision_name the list never had, a refused import left
	// no line at all, and the rest could be read only in the audit log.
	type jobView struct {
		*importpkgv1.ImportJob
		RevisionName string `json:"revision_name,omitempty"`
		Error        string `json:"error,omitempty"`
		Source       string `json:"source,omitempty"`
		TargetType   string `json:"target_type,omitempty"`
		TargetName   string `json:"target_name,omitempty"`
		ImportMode   string `json:"import_mode,omitempty"`
		FileName     string `json:"file_name,omitempty"`
		By           string `json:"by,omitempty"`
		DurationMS   *int64 `json:"duration_ms,omitempty"`
	}
	out := make([]jobView, len(jobs))
	ids := make([]string, len(jobs))
	byID := make(map[string]*jobView, len(jobs))
	for i, j := range jobs {
		out[i].ImportJob, ids[i] = j, j.Id
		byID[j.Id] = &out[i]
	}
	// Someone else's import is described to the model's builders only: a
	// business user's Import widget lists every import of the model, and the
	// grid or table it went into, its file and a value its first problem
	// quotes may be ones that user does not reach.
	// A tenant admin builds the models of the tenants it administers only:
	// tenant_admin held anywhere counted for every model, so tenant 1's
	// administrator who was a user of tenant 2 read others' imports there
	// (the 2026-09-29 audit of tenant_admin branches).
	builder := act.hasRole("platform_admin")
	if !builder && act.hasRole("tenant_admin") {
		builder, _ = h.actorCanAccessModel(withBuilderRoute(ctx), act, modelID)
	}
	if !builder {
		builder, _ = h.buildsModel(ctx, act, modelID)
	}
	if rows, qErr := h.db.For(ctx).Query(ctx, `
		SELECT j.id::text, COALESCE(r.name, ''),
		       COALESCE((SELECT CASE WHEN e.row_number > 0 THEN 'row ' || e.row_number || COALESCE(', ' || NULLIF(e.column_name, ''), '') || ': ' ELSE '' END || e.message
		                 FROM import.import_error e WHERE e.job_id = j.id ORDER BY e.row_number, e.created_at LIMIT 1), ''),
		       j.file_url, j.target_type, j.target_name, j.import_mode, j.file_name,
		       COALESCE(NULLIF(u.display_name, ''), u.email, ''), COALESCE(j.created_by::text, ''),
		       (EXTRACT(EPOCH FROM (j.completed_at - j.created_at)) * 1000)::bigint
		FROM import.import_job j
		LEFT JOIN model.revision r ON r.id = j.revision_id
		LEFT JOIN identity."user" u ON u.id = j.created_by
		WHERE j.id = ANY($1::uuid[])`, ids); qErr == nil {
		for rows.Next() {
			var v jobView
			var id, createdBy string
			if rows.Scan(&id, &v.RevisionName, &v.Error, &v.Source, &v.TargetType, &v.TargetName, &v.ImportMode,
				&v.FileName, &v.By, &createdBy, &v.DurationMS) != nil {
				continue
			}
			if !builder && createdBy != act.UserID {
				// The source (the stored file's address) names the file too.
				v.Error, v.TargetName, v.FileName, v.By, v.Source = "", "", "", "", ""
			}
			if j := byID[id]; j != nil {
				v.ImportJob = j.ImportJob
				*j = v
			}
		}
		rows.Close()
	} else {
		h.log.Warn().Err(qErr).Msg("describe import jobs")
	}
	jsonOK(w, out)
}

// dimensionImportJob is the Recent Imports line of a file of a dimension's
// members: the members written and the rows skipped, or the error that
// refused the whole file (a time dimension's periods, a plan's limit).
func (h *handler) dimensionImportJob(ctx context.Context, dimensionID, source, userID, fileName string, started time.Time, imported, errRows int, fatal error) importpkg.FinishedJob {
	j := importpkg.FinishedJob{Source: source, UserID: userID, Rows: imported, ErrorRows: errRows,
		Details: importpkg.JobDetails{TargetType: "dimension", FileName: fileName, StartedAt: started}}
	_ = h.db.For(ctx).QueryRow(ctx, `
		SELECT model_id::text, COALESCE(revision_id::text, ''), COALESCE(NULLIF(label, ''), name)
		FROM model.dimension_def WHERE id::text = $1`, dimensionID).Scan(&j.ModelID, &j.RevisionID, &j.Details.TargetName)
	if fatal != nil {
		j.Failed, j.Rows = true, 0
		j.Errors = []*importpkgv1.ImportError{{Message: fatal.Error()}}
		if fe := (*dimensionFileError)(nil); errors.As(fatal, &fe) {
			j.Errors = fe.rows
		}
	}
	return j
}

// tableImportJob is the Recent Imports line of a file of a table's records:
// the records created, or — the file refused whole — its failing rows.
func (h *handler) tableImportJob(ctx context.Context, formID, source, userID, fileName string, started time.Time, created int, rowErrs []formRowError, fatal error) importpkg.FinishedJob {
	j := importpkg.FinishedJob{Source: source, UserID: userID, Rows: created,
		Details: importpkg.JobDetails{TargetType: "table", FileName: fileName, StartedAt: started}}
	_ = h.db.For(ctx).QueryRow(ctx, `
		SELECT model_id::text, COALESCE(revision_id::text, ''), COALESCE(NULLIF(label, ''), name)
		FROM model.form_def WHERE id::text = $1`, formID).Scan(&j.ModelID, &j.RevisionID, &j.Details.TargetName)
	switch {
	case fatal != nil:
		j.Failed, j.Rows = true, 0
		j.Errors = []*importpkgv1.ImportError{{Message: fatal.Error()}}
	case len(rowErrs) > 0:
		j.Failed, j.Rows, j.ErrorRows = true, 0, len(rowErrs)
		for _, e := range rowErrs {
			j.Errors = append(j.Errors, &importpkgv1.ImportError{RowNumber: int32(e.Row), Column: e.Column, Message: e.Message})
		}
	}
	return j
}

// gridJobDetails describes a grid import for its line in Recent Imports:
// the grid the file was mapped for when one of the revision's own is named
// (any other id is ignored), the mode it was imported in, the person's file.
func (h *handler) gridJobDetails(ctx context.Context, revisionID, gridID string, mode importpkg.ImportMode, fileName string, started time.Time) importpkg.JobDetails {
	var name string
	if gridID != "" {
		_ = h.db.For(ctx).QueryRow(ctx, `SELECT name FROM model.grid_def WHERE id::text = $1 AND revision_id = $2::uuid`, gridID, revisionID).Scan(&name)
	}
	if mode == "" {
		mode = importpkg.ModeIncremental // CommitImport's default
	}
	return importpkg.JobDetails{TargetType: "grid", TargetName: name, Mode: string(mode), FileName: fileName, StartedAt: started}
}

// describeImportJob records d on a grid import's job — best-effort: the
// description must never fail the import it describes.
func (h *handler) describeImportJob(ctx context.Context, store *importpkg.Store, jobID string, d importpkg.JobDetails) {
	if err := store.DescribeJob(ctx, jobID, d); err != nil {
		h.log.Warn().Err(err).Str("job_id", jobID).Msg("describe an import job")
	}
}

// recordImportJob adds a dimension's or a table's import to Recent Imports
// — best-effort, like describeImportJob.
func (h *handler) recordImportJob(ctx context.Context, j importpkg.FinishedJob) {
	if j.ModelID == "" { // its dimension or table was not found: nothing was imported
		return
	}
	if _, err := importpkg.NewStore(h.db.For(ctx)).RecordJob(ctx, j); err != nil {
		h.log.Warn().Err(err).Str("model_id", j.ModelID).Msg("record an import job")
	}
}

func (h *handler) importJobAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/import/jobs/")
	if id == "" {
		jsonErr(w, fmt.Errorf("missing job id"), http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	store := importpkg.NewStore(h.db.For(ctx))
	if err := store.DeleteImportJob(ctx, id, modelID); err != nil {
		if errors.Is(err, importpkg.ErrImportJobNotFound) {
			jsonErr(w, err, http.StatusNotFound)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if a, e := h.resolveActor(ctx, r); e == nil {
		var appID string
		_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryDataChange, EventType: auditlog.EventImportJobDeleted,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: appID, ResourceType: "import_job", ResourceID: id,
		})
	}
	jsonOK(w, map[string]string{"status": "deleted"})
}

func (h *handler) debugFacts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	revisionID, _, revErr := h.resolveRevisionCtx(ctx, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}
	hiddenByDim, metricRules, err := h.hiddenMemberFilter(ctx, act, modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	rows, err := h.db.Query(ctx, `
		SELECT fi.metric_id::text, md.name AS metric_name,
		       fi.dim_members::text, fi.value::float8,
		       COALESCE(fi.revision_name, '') AS revision_name, fi.revision_id::text,
		       fi.entered_at
		FROM runtime.fact_input fi
		LEFT JOIN model.metric_def md ON md.id = fi.metric_id
		WHERE fi.model_id = $1::uuid
		ORDER BY fi.entered_at DESC
		LIMIT 50
	`, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type factRow struct {
		MetricID     string  `json:"metric_id"`
		MetricName   string  `json:"metric_name"`
		DimMembers   string  `json:"dim_members"`
		Value        float64 `json:"value"`
		RevisionName string  `json:"revision_name"`
		RevisionID   *string `json:"revision_id"`
		EnteredAt    string  `json:"entered_at"`
	}
	type revisionRules struct {
		hidden  map[string]map[string]bool
		metrics map[string]string
	}
	byRevision := map[string]revisionRules{}
	var facts []factRow
	for rows.Next() {
		var f factRow
		var t interface{}
		if err := rows.Scan(&f.MetricID, &f.MetricName, &f.DimMembers, &f.Value, &f.RevisionName, &f.RevisionID, &t); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// The listing spans every revision of the model; a fact is keyed by
		// ITS revision's dimension IDs and its rules resolve against that
		// revision, so each fact is filtered by its own revision's hidden
		// members and metric rules — never only the requested one's.
		factHidden, factMetricRules := hiddenByDim, metricRules
		if f.RevisionID != nil && *f.RevisionID != revisionID {
			rs, ok := byRevision[*f.RevisionID]
			if !ok {
				hd, mr, fErr := h.hiddenMemberFilter(ctx, act, modelID, *f.RevisionID)
				if fErr != nil {
					jsonErr(w, fErr, http.StatusInternalServerError)
					return
				}
				rs = revisionRules{hd, mr}
				byRevision[*f.RevisionID] = rs
			}
			factHidden, factMetricRules = rs.hidden, rs.metrics
		}
		if factMetricRules[f.MetricID] == "hidden" || metricRules[f.MetricID] == "hidden" {
			continue
		}
		var dm map[string]string
		if json.Unmarshal([]byte(f.DimMembers), &dm) == nil && factRowHidden(dm, factHidden) {
			continue
		}
		f.EnteredAt = fmt.Sprintf("%v", t)
		facts = append(facts, f)
	}
	if facts == nil {
		facts = []factRow{}
	}
	jsonOK(w, facts)
}

// debugCalc is debugFacts's runtime.calc_result twin: the developer's window
// into what the calculation scheduler actually persisted. With ?dim_members=
// (exact JSON, e.g. {"<dimID>":"Q1"}) it lists every metric's row AT that
// combo — the way to check whether a precomputed slice exists. Without it, a
// per-metric summary: total rows, whether the '{}' aggregate exists, and how
// many single-dimension slice rows are present.
func (h *handler) debugCalc(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	revisionID, _, revErr := h.resolveRevisionCtx(ctx, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}
	hiddenByDim, metricRules, err := h.hiddenMemberFilter(ctx, act, modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	if dmFilter := r.URL.Query().Get("dim_members"); dmFilter != "" {
		var probe map[string]string // validate it's a flat JSON object
		if json.Unmarshal([]byte(dmFilter), &probe) != nil {
			jsonErr(w, fmt.Errorf("dim_members must be a JSON object of dimension id -> member code"), http.StatusBadRequest)
			return
		}
		// Persisted rows are the unrestricted values: a row above the
		// leaves aggregates hidden members, and a LOOKUP / SUMIFS / time
		// window row at a visible combo can read one. The grid withholds
		// those (contract C7); this raw view cannot tell them apart, so a
		// caller with any hidden member gets none of it.
		if len(hiddenByDim) > 0 {
			jsonErr(w, fmt.Errorf("persisted calculation rows are not available to a user with hidden members: they include values derived from those members"), http.StatusForbidden)
			return
		}
		rows, qErr := h.db.Query(ctx, `
			SELECT DISTINCT ON (cr.metric_id) cr.metric_id::text, COALESCE(md.name,''), cr.value::float8, cr.calc_at::text
			FROM runtime.calc_result cr
			LEFT JOIN model.metric_def md ON md.id = cr.metric_id
			WHERE cr.model_id=$1::uuid AND cr.revision_id=$2::uuid AND cr.dim_members=$3::jsonb
			ORDER BY cr.metric_id, cr.calc_at DESC
		`, modelID, revisionID, dmFilter)
		if qErr != nil {
			jsonErr(w, qErr, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		type calcRow struct {
			MetricID   string  `json:"metric_id"`
			MetricName string  `json:"metric_name"`
			Value      float64 `json:"value"`
			CalcAt     string  `json:"calc_at"`
		}
		out := []calcRow{}
		for rows.Next() {
			var c calcRow
			if err := rows.Scan(&c.MetricID, &c.MetricName, &c.Value, &c.CalcAt); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if metricRules[c.MetricID] == "hidden" {
				continue
			}
			out = append(out, c)
		}
		jsonOK(w, out)
		return
	}

	rows, qErr := h.db.Query(ctx, `
		SELECT cr.metric_id::text, COALESCE(md.name,''),
		       COUNT(*)::int,
		       COUNT(*) FILTER (WHERE cr.dim_members = '{}'::jsonb)::int,
		       COUNT(*) FILTER (WHERE cr.dim_members != '{}'::jsonb
		           AND (SELECT COUNT(*) FROM jsonb_object_keys(cr.dim_members)) = 1)::int
		FROM runtime.calc_result cr
		LEFT JOIN model.metric_def md ON md.id = cr.metric_id
		WHERE cr.model_id=$1::uuid AND cr.revision_id=$2::uuid
		GROUP BY cr.metric_id, md.name
		ORDER BY md.name
	`, modelID, revisionID)
	if qErr != nil {
		jsonErr(w, qErr, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type summaryRow struct {
		MetricID     string `json:"metric_id"`
		MetricName   string `json:"metric_name"`
		TotalRows    int    `json:"total_rows"`
		HasAggregate bool   `json:"has_aggregate"`
		OneDimSlices int    `json:"one_dim_slices"`
	}
	out := []summaryRow{}
	for rows.Next() {
		var s summaryRow
		var aggCount int
		if err := rows.Scan(&s.MetricID, &s.MetricName, &s.TotalRows, &aggCount, &s.OneDimSlices); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if metricRules[s.MetricID] == "hidden" {
			continue
		}
		s.HasAggregate = aggCount > 0
		out = append(out, s)
	}
	jsonOK(w, out)
}

// ── Integrations ──────────────────────────────────────────────────────────────

type integrationDef struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	TargetType string `json:"target_type"`
	TargetID   string `json:"target_id"`
	// Status "draft" = saved work-in-progress from the Import Wizard, not
	// runnable yet; "active" = a complete, runnable integration.
	Status string          `json:"status"`
	Tags   []string        `json:"tags"`
	Config json.RawMessage `json:"config"`
	// MayRun: whether the caller could load anything with it (see
	// integrationMayRun); set on the business list only.
	MayRun *bool `json:"may_run,omitempty"`
}

// integrationMayRun reports whether act could load anything with an import
// integration, so its dashboard button shows only to someone it works for:
// a table's when they may create its records (its create_roles) and write a
// metric its records post into, a grid's when an input metric
// of the grid is neither hidden nor read-only for them (the import refuses
// those, internal/importpkg). An export, or any other target, always may.
func (h *handler) integrationMayRun(ctx context.Context, act *actor, d integrationDef) bool {
	if act == nil || d.Type == "file_export" {
		return true
	}
	switch d.TargetType {
	case "form":
		scope, err := h.resolveFormRecordScope(ctx, act, d.TargetID)
		if err != nil || !scope.formPermissions().Create {
			return false
		}
		// A table whose records post into metrics: the load works only
		// for someone who may write one of them (2026-11-07: a plant
		// manager saw the GL loader, chose a file, and every row was
		// refused). A table that posts nowhere is the records alone.
		rows, err := h.db.Query(ctx, `
			SELECT DISTINCT target_metric_id::text FROM model.form_metric_mapping
			WHERE form_id::text = $1 AND target_metric_id IS NOT NULL`, d.TargetID)
		if err != nil {
			return true
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return true
		}
		for _, id := range ids {
			if access, aErr := writeguard.MetricAccess(ctx, h.db.For(ctx), act.UserID, id); aErr == nil && access != "hidden" && access != "read" {
				return true
			}
		}
		return false
	case "grid":
		rows, err := h.db.Query(ctx, `
			SELECT md.id::text FROM model.grid_metric gm
			JOIN model.metric_def md ON md.id = gm.metric_id
			WHERE gm.grid_id::text = $1 AND md.is_input`, d.TargetID)
		if err != nil {
			return true
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return true
		}
		for _, id := range ids {
			if access, aErr := writeguard.MetricAccess(ctx, h.db.For(ctx), act.UserID, id); aErr == nil && access != "hidden" && access != "read" {
				return true
			}
		}
		return false
	}
	return true
}

// importDimensionMembersCSV upserts dimension members from CSV records.
// colIdx maps LOGICAL field name (lowercased) → column index; logical
// fields are "code", "label", "parent_code" and any number of
// "property:<name>" entries (stored into dimension_member.properties,
// merged over existing keys so re-imports converge). code is optional:
// a row without one gets a code auto-generated from its label — an
// uppercased slug, reused when the same label was auto-coded before (so
// re-imports stay idempotent) and suffixed when a different label
// collides. Rows with neither code nor label count as errors.

// importDimensionMembers serves POST /api/import/dimension-members — the
// Import Wizard's one-off dimension import. This used to be impossible: the
// wizard routed EVERY no-integration commit to /api/import/upload, the GRID
// importer, which rejected dimension CSVs with 'column header "label"
// matches no metric or dimension' (reported live). The CSV's headers are
// already logical field names (code, label, parent_code, property:<name>);
// the same shared importer backs saved-integration runs.
func (h *handler) importDimensionMembers(w http.ResponseWriter, r *http.Request) {
	extendImportDeadlines(w)
	started := time.Now()
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	var body struct {
		DimensionID string `json:"dimension_id"`
		CSV         string `json:"csv"`
		// FileName names the person's file in Recent Imports.
		FileName string `json:"file_name"`
		// RowLines: each data row's line in the person's file, which a
		// refusal names (the CSV sent is the wizard's, rebuilt).
		RowLines []int `json:"row_lines"`
	}
	if err := h.decodeKnownFields(r, &body); err != nil || body.DimensionID == "" || body.CSV == "" {
		jsonErr(w, unknownFieldOr(err, fmt.Errorf("dimension_id and csv are required")), http.StatusBadRequest)
		return
	}
	if !h.requireResourceAccess(w, r, "dimension", body.DimensionID) {
		return
	}

	cr := csv.NewReader(strings.NewReader(body.CSV))
	header, err := cr.Read()
	if err != nil {
		jsonErr(w, fmt.Errorf("empty csv"), http.StatusBadRequest)
		return
	}
	colIdx, err := fileColumnIndex(header)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	imported, errs, notices, importErr := h.importDimensionMembersCSV(ctx, body.DimensionID, cr, colIdx)
	if fe := (*dimensionFileError)(nil); errors.As(importErr, &fe) {
		for _, e := range fe.rows {
			if k := int(e.RowNumber) - 2; k >= 0 && k < len(body.RowLines) && body.RowLines[k] > 0 {
				e.RowNumber = int32(body.RowLines[k])
			}
		}
	}
	job := h.dimensionImportJob(ctx, body.DimensionID, "upload", act.UserID, body.FileName, started, imported, errs, importErr)
	h.recordImportJob(ctx, job)
	if fe := (*dimensionFileError)(nil); errors.As(importErr, &fe) {
		jsonDimensionFileErr(w, fe)
		return
	}
	if le := (*plan.LimitError)(nil); errors.As(importErr, &le) {
		h.jsonLimitErr(w, importErr)
		return
	} else if importErr != nil {
		// A time dimension imports as one unit: an invalid period set
		// (overlap, gap, bad boundary) rejects the whole file.
		jsonErr(w, importErr, http.StatusBadRequest)
		return
	}

	var appID string
	_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id = $1::uuid`, job.ModelID).Scan(&appID)
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventImportUploaded,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ApplicationID: appID, ResourceType: "dimension", ResourceID: body.DimensionID, RevisionID: job.RevisionID,
		Metadata: map[string]string{"rows_imported": fmt.Sprintf("%d", imported), "error_rows": fmt.Sprintf("%d", errs)},
	})
	jsonOK(w, dimensionImportAnswer(imported, errs, notices))
}

// consoleClearValuesOffer follows a metricformula.PreexistingValuesNote in
// a console's answer: the property editor clears a property's values
// (PATCH …/properties/{propId} with clear_values).
const consoleClearValuesOffer = " — if they are stale, clear them with Clear values on the property (Dimensions › Properties)"

// dimensionImportAnswer is a dimension file import's answer, with the
// notices of a property the file declared again, each offering to clear
// the values from before.
func dimensionImportAnswer(imported, errs int, notices []string) map[string]any {
	resp := map[string]any{"rows_imported": imported, "error_rows": errs}
	if len(notices) > 0 {
		offered := make([]string, len(notices))
		for i, n := range notices {
			offered[i] = n + consoleClearValuesOffer
		}
		resp["notices"] = offered
	}
	return resp
}

// importDimensionMembersCSV imports a dimension file and recalculates what
// reads the dimension. notices are what the person should know although
// nothing failed: a property the file declared whose name members already
// held values under (metricformula.PreexistingValuesNote).
func (h *handler) importDimensionMembersCSV(ctx context.Context, dimensionID string, cr *csv.Reader, colIdx map[string]int) (imported, errs int, notices []string, fatal error) {
	cr, err := h.checkMemberImport(ctx, dimensionID, cr, colIdx)
	if err != nil {
		return 0, 0, nil, err
	}
	imported, errs, isTime, notices, fatal := h.importDimensionMembersOn(ctx, h.db.For(ctx), dimensionID, cr, colIdx)
	if fatal != nil || imported == 0 {
		return imported, errs, notices, fatal
	}
	if isTime {
		var modelID string
		_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimensionID).Scan(&modelID)
		if modelID != "" {
			go h.recalcDimensionRevision(context.WithoutCancel(ctx), modelID, dimensionID) //nolint:contextcheck
		}
	}
	// Imported codes, parents and properties are what LOOKUP, PARENT and
	// dim.property read (contract C8); imported periods are what a metric
	// reading the period set counts, in a revision without typed values too.
	h.recalcDimensionLater(context.WithoutCancel(ctx), dimensionID, false, "") //nolint:contextcheck
	return imported, errs, notices, nil
}

// checkMemberImport holds a dimension file to the plan's member limit, as
// the member routes and the AI Developer's tools are held: the file's new
// codes (and its rows with a label but no code, which get one) are counted
// before anything is written. A file passed the limit by any number of
// members. It reads the rows the import would (up to the first unreadable
// one) and returns a reader over them.
func (h *handler) checkMemberImport(ctx context.Context, dimensionID string, cr *csv.Reader, colIdx map[string]int) (*csv.Reader, error) {
	var records [][]string
	for {
		rec, err := cr.Read()
		if err != nil {
			break
		}
		records = append(records, rec)
	}
	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	_ = cw.WriteAll(records)
	again := csv.NewReader(&buf)
	if h.plans == nil {
		return again, nil
	}
	var modelID string
	if err := h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimensionID).Scan(&modelID); err != nil {
		return again, nil //nolint:nilerr // an unknown dimension is the import's to refuse
	}
	cid := h.customerOfModel(ctx, modelID)
	if cid == "" {
		return again, nil
	}
	existing := map[string]bool{}
	rows, err := h.db.Query(ctx, `SELECT code FROM model.dimension_member WHERE dimension_id=$1::uuid`, dimensionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			existing[c] = true
		}
	}
	rows.Close()
	codeCol, hasCode := colIdx["code"]
	labelCol, hasLabel := colIdx["label"]
	added, seen := 0, map[string]bool{}
	for _, rec := range records {
		code := ""
		if hasCode && codeCol < len(rec) {
			code = strings.TrimSpace(rec[codeCol])
		}
		switch {
		case code == "":
			if hasLabel && labelCol < len(rec) && strings.TrimSpace(rec[labelCol]) != "" {
				added++ // a code is made for it
			}
		case !existing[code] && !seen[code]:
			added++
		}
		seen[code] = true
	}
	if added == 0 {
		return again, nil
	}
	if err := h.plans.CheckMembers(ctx, h.db.For(ctx), cid, dimensionID, added); err != nil {
		return nil, err
	}
	return again, nil
}

// importDimensionMembersOn writes a dimension file's members through db — the
// pool, or the AI Developer's proposal check's transaction — and reports
// whether the dimension is a time dimension. It recalculates nothing: that
// is importDimensionMembersCSV's, after a real import.
func (h *handler) importDimensionMembersOn(ctx context.Context, db dbx.DB, dimensionID string, cr *csv.Reader, colIdx map[string]int) (imported, errs int, isTime bool, notices []string, fatal error) {
	codeCol, hasCode := colIdx["code"]
	labelCol, hasLabel := colIdx["label"]
	parentCol, hasParent := colIdx["parent_code"]
	// Time dimensions (spec §4.2): period_start / period_end columns are
	// required (a row with both empty is an aggregate period, parent_code
	// works as on any hierarchy), and the whole file is validated and
	// reindexed together in one transaction.
	startCol, hasStart := colIdx["period_start"]
	endCol, hasEnd := colIdx["period_end"]
	timeCfg, cfgErr := timedim.LoadConfig(ctx, db, dimensionID)
	if cfgErr != nil {
		return 0, 0, isTime, nil, fmt.Errorf("dimension not found")
	}
	isTime = timeCfg.Type == timedim.TypeTime
	if isTime && (!hasStart || !hasEnd) {
		return 0, 0, isTime, nil, &timedim.Error{Code: timedim.CodeInvalidTimeMember, Message: "a time dimension import needs period_start and period_end columns"}
	}
	if !isTime && (hasStart || hasEnd) {
		return 0, 0, isTime, nil, &timedim.Error{Code: timedim.CodeInvalidTimeMember, Message: "period_start/period_end apply only to a time dimension"}
	}
	// One transaction for the file, imported whole or not at all, as grid
	// and table files are (the owner's decision, 2026-10-26): a time
	// dimension is validated and reindexed whole, a file that would take the
	// workspace past its storage limit is refused whole (isStorageRefusal),
	// and a row that fails otherwise is rolled back to a savepoint of its
	// own so the rest of the file is still checked — every failing row is
	// then named by its line (*dimensionFileError) and nothing is kept. A
	// failing row used to be skipped and counted ("N rows had errors"), the
	// rest of the file loaded, and no line named; an unknown parent was not
	// even counted.
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, 0, isTime, nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	type propCol struct {
		header, name, dataType string
		idx                    int
	}
	var headers []string
	headerIdx := map[string]int{}
	for field, idx := range colIdx {
		if name, ok := strings.CutPrefix(field, "property:"); ok && strings.TrimSpace(name) != "" {
			headers = append(headers, strings.TrimSpace(name))
			headerIdx[strings.TrimSpace(name)] = idx
		}
	}
	sort.Strings(headers)
	// Every mapped property is a declared dimension_property, not just a
	// value on members: without that a property:X import wrote values that
	// showed as a column but were absent from the dimension's property
	// definitions ("category — what is it, I can't find it in the
	// properties"). A header fills the property declared under its name
	// whatever its case, or under its identifier, and any other header is
	// declared as its identifier, as text — the one normalisation the REST
	// connector shares (metricformula.DeclareImportedProperties). Headers
	// are lower-cased here, and used to be declared as written: "segment"
	// next to the developer's "Segment", holding values no formula read.
	names, declaredNow, err := metricformula.DeclareImportedProperties(ctx, tx, dimensionID, headers)
	if err != nil {
		return 0, 0, isTime, nil, err
	}
	types, err := metricformula.DeclaredPropertyTypes(ctx, tx, dimensionID)
	if err != nil {
		return 0, 0, isTime, nil, err
	}
	var propCols []propCol
	for _, header := range headers {
		propCols = append(propCols, propCol{header: header, name: names[header], dataType: types[names[header]], idx: headerIdx[header]})
	}
	// The members this file gives a value under each property: the others
	// holding one are values from before, which a declaration made again
	// lets formulas read — the answer says so (notices).
	wroteValue := map[string][]string{}

	cell := func(record []string, idx int) string {
		if idx < 0 || idx >= len(record) {
			return ""
		}
		return strings.TrimSpace(record[idx])
	}

	// New members are appended after the dimension's last (MAX+1, as the
	// connector and AI paths do), counted here once rather than looked up
	// per row — a scan of the whole dimension each time, which made a large
	// file quadratic.
	var lastSort int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(sort_order), 0) FROM model.dimension_member WHERE dimension_id = $1::uuid`, dimensionID).Scan(&lastSort); err != nil {
		return 0, 0, isTime, nil, err
	}
	var rowErrs []*importpkgv1.ImportError
	rowErr := func(line int, column, code, message, raw string) {
		rowErrs = append(rowErrs, &importpkgv1.ImportError{RowNumber: int32(line), Column: column, ErrorCode: code, Message: message, RawValue: raw})
	}
	// A parent named before it is listed is found once every row is in.
	type laterParent struct {
		code, parent string
		line         int
	}
	var later []laterParent
	line := 1 // the header
	for {
		record, err := cr.Read()
		if err != nil {
			break
		}
		line++
		code := ""
		if hasCode {
			code = cell(record, codeCol)
		}
		label := ""
		if hasLabel {
			label = cell(record, labelCol)
		}
		if label == "" {
			label = code
		}
		if code == "" {
			if label == "" {
				rowErr(line, "code", "MISSING_CODE", "the row has neither a code nor a label", "")
				continue
			}
			code, err = h.autoMemberCodeOn(ctx, tx, dimensionID, label)
			if err != nil {
				rowErr(line, "label", "INVALID_CODE", "no code could be made from this label: "+err.Error(), label)
				continue
			}
		}
		var parentID *string
		if hasParent && !isTime {
			if parentCode := cell(record, parentCol); parentCode != "" {
				var pid string
				if err := tx.QueryRow(ctx,
					`SELECT id::text FROM model.dimension_member WHERE dimension_id=$1::uuid AND code=$2`,
					dimensionID, parentCode,
				).Scan(&pid); err == nil {
					parentID = &pid
				} else {
					later = append(later, laterParent{code: code, parent: parentCode, line: line})
				}
			}
		}
		props := map[string]string{}
		var replaced []string
		badValue := false
		for _, pc := range propCols {
			if v := cell(record, pc.idx); v != "" {
				// A value its number or date property cannot read refuses
				// the file, as a member edit refuses it.
				if err := metricformula.PropertyValueError(pc.name, pc.dataType, v); err != nil {
					rowErr(line, "property:"+pc.header, metricformula.CodeInvalidPropertyValue, err.Error(), v)
					badValue = true
					continue
				}
				props[pc.name] = v
				// The value replaces the member's value under the name in
				// any other case.
				replaced = append(replaced, strings.ToLower(pc.name))
			}
		}
		if badValue {
			continue
		}
		propsJSON, _ := json.Marshal(props)
		if replaced == nil {
			replaced = []string{}
		}
		if isTime {
			var start, end *time.Time
			var idx *int
			if cell(record, startCol) != "" || cell(record, endCol) != "" {
				ps, perr := timedim.ParseDate(cell(record, startCol))
				pe, perr2 := timedim.ParseDate(cell(record, endCol))
				if perr != nil || perr2 != nil {
					return 0, 0, isTime, nil, &timedim.Error{Code: timedim.CodeInvalidTimeMember, Message: fmt.Sprintf("member %q: period_start and period_end must be YYYY-MM-DD dates (both empty for an aggregate period)", code)}
				}
				start, end = &ps, &pe
				zero := 0
				idx = &zero
			}
			var parentID *string
			if hasParent {
				if parentCode := cell(record, parentCol); parentCode != "" {
					var pid string
					if err := tx.QueryRow(ctx,
						`SELECT id::text FROM model.dimension_member WHERE dimension_id=$1::uuid AND code=$2`,
						dimensionID, parentCode).Scan(&pid); err != nil {
						return 0, 0, isTime, nil, &timedim.Error{Code: timedim.CodeInvalidTimeMember, Message: fmt.Sprintf("member %q: parent %q not found (list parents before their children)", code, parentCode)}
					}
					parentID = &pid
				}
			}
			if _, err = tx.Exec(ctx,
				`INSERT INTO model.dimension_member (dimension_id, code, label, properties, period_start, period_end, time_index, parent_member_id)
				 VALUES ($1::uuid, $2, $3, $4::jsonb, $5::date, $6::date, $7, $8::uuid)
				 ON CONFLICT (dimension_id, code) DO UPDATE SET
				   label = EXCLUDED.label,
				   period_start = EXCLUDED.period_start, period_end = EXCLUDED.period_end, time_index = EXCLUDED.time_index,
				   parent_member_id = COALESCE(EXCLUDED.parent_member_id, model.dimension_member.parent_member_id),
				   properties = `+metricformula.MergeImportedPropertiesSQL("$9"),
				dimensionID, code, label, string(propsJSON), start, end, idx, parentID, replaced); err != nil {
				return 0, 0, isTime, nil, fmt.Errorf("member %q: %w", code, err)
			}
			for name := range props {
				wroteValue[name] = append(wroteValue[name], code)
			}
			imported++
			continue
		}
		row, err := tx.Begin(ctx)
		if err != nil {
			return 0, 0, isTime, nil, err
		}
		// A new member is appended; a re-imported one keeps its place.
		var inserted bool
		err = row.QueryRow(ctx,
			`INSERT INTO model.dimension_member (dimension_id, code, label, parent_member_id, properties, sort_order)
			 VALUES ($1::uuid, $2, $3, NULLIF($4,'')::uuid, $5::jsonb, $6)
			 ON CONFLICT (dimension_id, code) DO UPDATE SET
			   label = EXCLUDED.label,
			   parent_member_id = COALESCE(EXCLUDED.parent_member_id, model.dimension_member.parent_member_id),
			   properties = `+metricformula.MergeImportedPropertiesSQL("$7")+`
			 RETURNING xmax = 0`,
			dimensionID, code, label, deref(parentID), string(propsJSON), lastSort+1, replaced).Scan(&inserted)
		if err == nil && inserted {
			lastSort++
		}
		if err != nil {
			_ = row.Rollback(ctx)
			if isStorageRefusal(err) {
				return 0, 0, isTime, nil, err
			}
			rowErr(line, "code", "INVALID_MEMBER", fmt.Sprintf("member %q could not be saved: %v", code, err), code)
			continue
		}
		if err := row.Commit(ctx); err != nil {
			return 0, 0, isTime, nil, err
		}
		for name := range props {
			wroteValue[name] = append(wroteValue[name], code)
		}
		imported++
	}
	for _, p := range later {
		if p.parent == p.code {
			rowErr(p.line, "parent_code", "INVALID_PARENT", fmt.Sprintf("member %q cannot be its own parent", p.code), p.parent)
			continue
		}
		tag, err := tx.Exec(ctx, `
			UPDATE model.dimension_member m SET parent_member_id = p.id
			FROM model.dimension_member p
			WHERE m.dimension_id = $1::uuid AND m.code = $2 AND p.dimension_id = $1::uuid AND p.code = $3`,
			dimensionID, p.code, p.parent)
		if err != nil {
			return 0, 0, isTime, nil, err
		}
		if tag.RowsAffected() == 0 {
			rowErr(p.line, "parent_code", "UNKNOWN_PARENT", fmt.Sprintf("parent %q is not a member of this dimension, nor a row of the file", p.parent), p.parent)
		}
	}
	if len(rowErrs) > 0 {
		sort.SliceStable(rowErrs, func(i, j int) bool { return rowErrs[i].RowNumber < rowErrs[j].RowNumber })
		return 0, len(rowErrs), isTime, nil, &dimensionFileError{rows: rowErrs}
	}
	if isTime {
		if err := timedim.ValidateAndReindex(ctx, tx, dimensionID); err != nil {
			return 0, 0, isTime, nil, err
		}
	}
	for _, name := range declaredNow {
		n, err := metricformula.ValuesFromBefore(ctx, tx, dimensionID, name, wroteValue[name])
		if err != nil {
			return 0, 0, isTime, nil, err
		}
		if note := metricformula.PreexistingValuesNote(name, n); note != "" {
			notices = append(notices, note)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, isTime, nil, err
	}
	return imported, errs, isTime, notices, nil
}

// dimensionFileError refuses a dimension file whole: every row with a
// problem, by its line in the file. Nothing of the file was imported.
type dimensionFileError struct{ rows []*importpkgv1.ImportError }

func (e *dimensionFileError) Error() string {
	return fmt.Sprintf("import rejected: %d row(s) failed, nothing was imported — %s", len(e.rows), firstRowProblem(e.rows))
}

// jsonDimensionFileErr answers a refused dimension file as a refused grid
// file is answered: 422, every failing row listed.
func jsonDimensionFileErr(w http.ResponseWriter, e *dimensionFileError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":      e.Error(),
		"error_rows": len(e.rows),
		"errors":     importErrorRows(e.rows),
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// autoMemberCodeOn is the code for an imported row with a label and no code
// (modeledit.MemberCode: at most 10 characters, a same-labelled member's
// own code on a re-import).
//
// It reads through db: the pool, or the AI Developer's proposal check's
// transaction.
func (h *handler) autoMemberCodeOn(ctx context.Context, db dbx.DB, dimensionID, label string) (string, error) {
	return modeledit.MemberCode(ctx, db, dimensionID, label)
}

// setApplicationDefaultModel makes modelID its application's business default
// and returns that application's id; any error, pgx.ErrNoRows included, means
// there is no such model. It is the one statement for the setting: a
// developer's choice (developerSetDefaultModel) and sign-up, which names the
// tour inside its provisioning transaction, both run it — q is the tenant
// handle for the one and the transaction for the other.
func setApplicationDefaultModel(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, modelID string) (string, error) {
	var appID string
	err := q.QueryRow(ctx, `
		UPDATE core.application SET default_model_id = $1::uuid
		WHERE id = (SELECT application_id FROM core.model WHERE id = $1::uuid)
		RETURNING id::text`, modelID).Scan(&appID)
	return appID, err
}

// developerSetDefaultModel serves POST /api/developer/models/{id}/set-default
// — marks the model as its application's business default: what every
// business console resolves when nothing pins another model. Without an
// explicit default, "newest model wins" made creating an experimental model
// blank every business surface (reported live).
func (h *handler) developerSetDefaultModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/developer/models/"), "/set-default")
	if modelID == "" {
		jsonErr(w, fmt.Errorf("missing model id"), http.StatusBadRequest)
		return
	}
	allowed, aErr := h.actorCanAccessModel(ctx, act, modelID)
	if aErr != nil {
		jsonErr(w, aErr, http.StatusInternalServerError)
		return
	}
	if !allowed {
		jsonErr(w, fmt.Errorf("forbidden: model is outside your access scope"), http.StatusForbidden)
		return
	}
	appID, err := setApplicationDefaultModel(ctx, h.db, modelID)
	if err != nil {
		jsonErr(w, fmt.Errorf("model not found"), http.StatusNotFound)
		return
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventApplicationUpdated,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ApplicationID: appID, ResourceType: "model", ResourceID: modelID,
		Metadata: map[string]string{"action": "set_default_model"},
	})
	jsonOK(w, map[string]string{"status": "ok"})
}

func (h *handler) developerIntegrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	revisionID, _, revErr := h.resolveRevisionCtx(ctx, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}

	if r.Method == http.MethodPost {
		raw, rerr := readAll(r)
		if rerr != nil {
			jsonErr(w, rerr, http.StatusBadRequest)
			return
		}
		// rest_api integrations take the atomic typed path (metadata +
		// config + schedule in one call) — see rest_api_integrations.go.
		var probe struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &probe)
		if probe.Type == "rest_api" {
			h.restAPICreate(w, r, modelID, revisionID, raw)
			return
		}
		// file_export: the spec is validated against its grid at create.
		if probe.Type == "file_export" {
			h.fileExportCreate(w, r, modelID, revisionID, raw)
			return
		}
		var body struct {
			Name       string   `json:"name"`
			Type       string   `json:"type"`
			TargetType string   `json:"target_type"`
			TargetID   string   `json:"target_id"`
			Status     string   `json:"status"`
			Tags       []string `json:"tags"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || body.Name == "" {
			jsonErr(w, fmt.Errorf("name required"), http.StatusBadRequest)
			return
		}
		if body.Type == "" {
			body.Type = "csv_import"
		}
		if body.Status != "draft" {
			body.Status = "active"
		}
		if body.Tags == nil {
			body.Tags = []string{}
		}
		// The target must be this model's own: a run writes into it.
		if err := h.checkIntegrationTarget(ctx, modelID, revisionID, body.TargetType, body.TargetID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		var newID string
		if err := h.db.QueryRow(ctx,
			`INSERT INTO model.integration_def (model_id, name, type, target_type, target_id, revision_id, status, tags)
			 VALUES ($1::uuid, $2, $3, $4, NULLIF($5,'')::uuid, NULLIF($6,'')::uuid, $7, $8) RETURNING id::text`,
			modelID, body.Name, body.Type, body.TargetType, body.TargetID, revisionID, body.Status, body.Tags,
		).Scan(&newID); err != nil {
			writeIntegrationErr(w, err, body.Name)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			var appID string
			_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventIntegrationCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "integration", ResourceID: newID, RevisionID: revisionID,
				Metadata: map[string]string{"name": body.Name, "type": body.Type},
			})
		}
		jsonOK(w, map[string]string{"id": newID, "status": "created"})
		return
	}

	rows, err := h.db.Query(ctx,
		`SELECT id::text, name, type, target_type, COALESCE(target_id::text,''), status, tags, config
		 FROM model.integration_def
		 WHERE model_id=$1::uuid
		   AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
		 ORDER BY created_at`, modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	var list []integrationDef
	for rows.Next() {
		var d integrationDef
		_ = rows.Scan(&d.ID, &d.Name, &d.Type, &d.TargetType, &d.TargetID, &d.Status, &d.Tags, &d.Config)
		if d.Config == nil {
			d.Config = json.RawMessage("{}")
		}
		list = append(list, d)
	}
	if list == nil {
		list = []integrationDef{}
	}
	jsonOK(w, list)
}

func (h *handler) developerIntegrationAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tail := strings.TrimPrefix(r.URL.Path, "/api/developer/integrations/")
	if tail == "" {
		jsonErr(w, fmt.Errorf("missing id"), http.StatusBadRequest)
		return
	}
	// Support /{id}/config sub-path
	parts := strings.SplitN(tail, "/", 2)
	intID := parts[0]
	subPath := ""
	if len(parts) == 2 {
		subPath = parts[1]
	}

	if !h.requireResourceAccess(w, r, "integration", intID) {
		return
	}

	// rest_api integrations: typed GET/PATCH and the extended run shape.
	var intType string
	_ = h.db.QueryRow(ctx, `SELECT type FROM model.integration_def WHERE id=$1::uuid`, intID).Scan(&intType)
	if intType == "rest_api" {
		var restModelID string
		_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.integration_def WHERE id=$1::uuid`, intID).Scan(&restModelID)
		switch {
		case subPath == "runs" && r.Method == http.MethodGet:
			h.restAPIListRuns(w, r, intID)
			return
		case subPath == "" && r.Method == http.MethodGet:
			h.restAPIRespond(w, r, restModelID, intID)
			return
		case subPath == "" && r.Method == http.MethodPatch:
			h.restAPIUpdate(w, r, restModelID, intID)
			return
		case subPath == "config" && r.Method == http.MethodPatch:
			// The typed path, not the verbatim legacy write: the config
			// names the target the worker reads and writes.
			h.restAPIConfigPatch(w, r, restModelID, intID)
			return
		}
		// DELETE falls through to the shared legacy path (cascade + audit).
	}
	if intType == "file_export" {
		switch {
		case subPath == "config" && r.Method == http.MethodPatch:
			h.fileExportConfigPatch(w, r, intID)
			return
		case subPath == "" && r.Method == http.MethodPatch:
			// The shared PATCH below saves name/target/status/tags; an
			// active export must still fit the grid it targets.
			raw, rerr := readAll(r)
			if rerr != nil {
				jsonErr(w, rerr, http.StatusBadRequest)
				return
			}
			var probe struct {
				TargetType string  `json:"target_type"`
				TargetID   string  `json:"target_id"`
				Status     *string `json:"status"`
			}
			_ = json.Unmarshal(raw, &probe)
			if err := h.fileExportCheckRetarget(r, intID, probe.TargetType, probe.TargetID, probe.Status != nil && *probe.Status == "active"); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
	}

	if subPath == "runs" && r.Method == http.MethodGet {
		type runRow struct {
			ID           string `json:"id"`
			Status       string `json:"status"`
			RowsImported int    `json:"rows_imported"`
			ErrorRows    int    `json:"error_rows"`
			Message      string `json:"message"`
			CreatedAt    string `json:"created_at"`
			RunBy        string `json:"run_by"`
		}
		rows, err := h.db.Query(ctx, `
			SELECT ir.id::text, ir.status, ir.rows_imported, ir.error_rows, ir.message,
			       ir.created_at::text, COALESCE(NULLIF(u.display_name,''), u.email, '')
			FROM model.integration_run ir
			LEFT JOIN identity.user u ON u.id = ir.run_by
			WHERE ir.integration_id = $1::uuid
			ORDER BY ir.created_at DESC LIMIT 50
		`, intID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		out := []runRow{}
		for rows.Next() {
			var rr runRow
			if rows.Scan(&rr.ID, &rr.Status, &rr.RowsImported, &rr.ErrorRows, &rr.Message, &rr.CreatedAt, &rr.RunBy) == nil {
				out = append(out, rr)
			}
		}
		jsonOK(w, out)
		return
	}

	if subPath == "config" && r.Method == http.MethodPatch {
		var body struct {
			Config json.RawMessage `json:"config"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil || len(body.Config) == 0 {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("config required")), http.StatusBadRequest)
			return
		}
		// A table loader's replace_by must be a field it may replace by,
		// and its match_by one it may match by.
		var rb struct {
			ReplaceBy replaceBySpec `json:"replace_by"`
			MatchBy   string        `json:"match_by"`
		}
		if err := json.Unmarshal(body.Config, &rb); err != nil && strings.Contains(err.Error(), "replace_by") {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(string(rb.ReplaceBy)) != "" {
			var targetType, targetID string
			_ = h.db.QueryRow(ctx, `SELECT target_type, COALESCE(target_id::text,'') FROM model.integration_def WHERE id=$1::uuid`, intID).Scan(&targetType, &targetID)
			if targetType != "form" {
				jsonErr(w, fmt.Errorf("replace_by applies to a table's loader; a grid's import_mode says what a file replaces"), http.StatusBadRequest)
				return
			}
			if err := h.checkReplaceBy(ctx, targetID, string(rb.ReplaceBy)); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if strings.TrimSpace(rb.MatchBy) != "" {
			var targetType, targetID string
			_ = h.db.QueryRow(ctx, `SELECT target_type, COALESCE(target_id::text,'') FROM model.integration_def WHERE id=$1::uuid`, intID).Scan(&targetType, &targetID)
			if targetType != "form" {
				jsonErr(w, fmt.Errorf("match_by applies to a table's loader"), http.StatusBadRequest)
				return
			}
			if strings.TrimSpace(string(rb.ReplaceBy)) != "" {
				jsonErr(w, fmt.Errorf("match_by: a load either replaces records (replace_by) or updates them by a field (match_by), not both"), http.StatusBadRequest)
				return
			}
			if err := h.checkMatchBy(ctx, targetID, rb.MatchBy); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		// A table loader's column map names its fields: a column mapped to
		// no field is refused here, not dropped at every run.
		var cm struct {
			ColumnMap map[string]string `json:"column_map"`
		}
		if json.Unmarshal(body.Config, &cm) == nil && len(cm.ColumnMap) > 0 {
			var targetType, targetID string
			_ = h.db.QueryRow(ctx, `SELECT target_type, COALESCE(target_id::text,'') FROM model.integration_def WHERE id=$1::uuid`, intID).Scan(&targetType, &targetID)
			if targetType == "form" && targetID != "" {
				if err := recordpost.CheckColumnMapFields(ctx, h.db.For(ctx), targetID, cm.ColumnMap); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
		}
		if _, err := h.db.Exec(ctx,
			`UPDATE model.integration_def SET config=$2 WHERE id=$1::uuid`,
			intID, body.Config,
		); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			revisionID, appID := h.integrationScope(ctx, intID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventIntegrationUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "integration", ResourceID: intID, RevisionID: revisionID,
				Metadata: map[string]string{"sub_action": "config"},
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Name       string    `json:"name"`
			TargetType string    `json:"target_type"`
			TargetID   string    `json:"target_id"`
			Status     *string   `json:"status"`
			Tags       *[]string `json:"tags"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil || body.Name == "" {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		if body.Status != nil && *body.Status != "draft" && *body.Status != "active" {
			jsonErr(w, fmt.Errorf("status must be draft or active"), http.StatusBadRequest)
			return
		}
		// A new target must be the integration's own model's: a run
		// writes into it. A target resent unchanged (rename, tags) is
		// refused only if it is another model's — one deleted since it
		// was chosen must not block a rename (checkIntegrationSave).
		var intModelID, intRevisionID string
		var stored integrationRefs
		_ = h.db.QueryRow(ctx, `SELECT model_id::text, COALESCE(revision_id::text,''), target_type, COALESCE(target_id::text,'') FROM model.integration_def WHERE id=$1::uuid`, intID).Scan(&intModelID, &intRevisionID, &stored.TargetType, &stored.TargetID)
		next := integrationRefs{TargetType: body.TargetType, TargetID: body.TargetID}
		if err := h.checkIntegrationSave(ctx, h.db, intModelID, intRevisionID, stored, next, body.Status != nil && *body.Status == "active"); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if _, err := h.db.Exec(ctx,
			`UPDATE model.integration_def SET name=$2, target_type=$3, target_id=NULLIF($4,'')::uuid,
			   status = COALESCE($5, status), tags = COALESCE($6, tags)
			 WHERE id=$1::uuid`,
			intID, body.Name, body.TargetType, body.TargetID, body.Status, body.Tags,
		); err != nil {
			writeIntegrationErr(w, err, body.Name)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			revisionID, appID := h.integrationScope(ctx, intID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventIntegrationUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "integration", ResourceID: intID, RevisionID: revisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})
	case http.MethodDelete:
		revisionID, appID := h.integrationScope(ctx, intID)
		h.dropWidgetsReferencing(ctx, intID)
		if _, err := h.db.Exec(ctx, `DELETE FROM model.integration_def WHERE id=$1::uuid`, intID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventIntegrationDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "integration", ResourceID: intID, RevisionID: revisionID,
			})
		}
		jsonOK(w, map[string]string{"status": "deleted"})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// integrationScope resolves the revision_id/application_id an integration
// belongs to, for audit logging call sites in developerIntegrationAction.
func (h *handler) integrationScope(ctx context.Context, intID string) (revisionID, appID string) {
	_ = h.db.QueryRow(ctx, `
		SELECT COALESCE(i.revision_id::text,''), COALESCE(m.application_id::text,'')
		FROM model.integration_def i JOIN core.model m ON m.id = i.model_id
		WHERE i.id = $1::uuid`, intID).Scan(&revisionID, &appID)
	return
}

// listIntegrations returns integrations visible to users (for button labels).
func (h *handler) listIntegrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	revisionID, _, revErr := h.businessRevisionCtx(ctx, r, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}
	rows, err := h.db.Query(ctx,
		`SELECT id::text, name, type, target_type, COALESCE(target_id::text,''), status, tags, config
		 FROM model.integration_def
		 WHERE model_id=$1::uuid
		   AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
		 ORDER BY created_at`, modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var list []integrationDef
	for rows.Next() {
		var d integrationDef
		_ = rows.Scan(&d.ID, &d.Name, &d.Type, &d.TargetType, &d.TargetID, &d.Status, &d.Tags, &d.Config)
		if d.Config == nil {
			d.Config = json.RawMessage("{}")
		}
		list = append(list, d)
	}
	rows.Close()
	act, _ := h.resolveActor(ctx, r)
	for i := range list {
		may := h.integrationMayRun(ctx, act, list[i])
		list[i].MayRun = &may
	}
	if list == nil {
		list = []integrationDef{}
	}
	jsonOK(w, list)
}

// integrationRun handles POST /api/integrations/{id}/run — executes a CSV import.
func (h *handler) integrationRun(w http.ResponseWriter, r *http.Request) {
	extendImportDeadlines(w)
	started := time.Now()
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Sent again under the same Idempotency-Key — a dashboard button or Run
	// clicked again after a 502 or a closed connection — a run into a grid
	// or a table is answered from the first and loads nothing. Without one,
	// it created every record twice and added incremental values twice
	// (2026-11-09). A dimension's run needs none: loading its members again
	// adds none.
	key, ok := importIdempotencyKey(w, r)
	if !ok {
		return
	}
	tail := strings.TrimPrefix(r.URL.Path, "/api/integrations/")
	parts := strings.SplitN(tail, "/", 2)
	intID := parts[0]
	if len(parts) < 2 || parts[1] != "run" || r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
		return
	}
	ctx := r.Context()
	// A run loads a file, a connector's records or a model link: a turn of
	// the tenant's heavy work (O040).
	turnCtx, releaseTurn, turnOK := h.heavyWork(ctx, w, r)
	if !turnOK {
		return
	}
	defer releaseTurn()
	ctx = turnCtx
	r = r.WithContext(ctx)

	// Load integration definition
	var intg integrationDef
	if err := h.db.QueryRow(ctx,
		`SELECT id::text, name, type, target_type, COALESCE(target_id::text,''), status, config
		 FROM model.integration_def WHERE id=$1::uuid`, intID,
	).Scan(&intg.ID, &intg.Name, &intg.Type, &intg.TargetType, &intg.TargetID, &intg.Status, &intg.Config); err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	if intg.Status == "draft" {
		jsonErr(w, fmt.Errorf("this integration is a draft — finish it in the Import Wizard (Continue draft) before running"), http.StatusBadRequest)
		return
	}

	// Authenticate and verify ownership. This used to discard the
	// resolveActor error (`act, _ := ...`) and fall back to a synthetic
	// zero-UUID actor while still executing the write — the one confirmed
	// unauthenticated write path found across two audits this session. It
	// also never checked that the integration's app belongs to the
	// caller, unlike every other mutating endpoint touched this session.
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// The integration's own model and revision: a run writes there, never
	// into whatever model the request's X-App-Id resolves to.
	var appID, intModelID, intRevisionID string
	if err := h.db.QueryRow(ctx, `
		SELECT m.application_id::text, m.id::text,
		       COALESCE(i.revision_id::text, m.active_revision_id::text,
		                (SELECT id::text FROM model.revision WHERE model_id = m.id ORDER BY created_at LIMIT 1), '')
		FROM model.integration_def i
		JOIN core.model m ON m.id = i.model_id WHERE i.id=$1::uuid`, intID).Scan(&appID, &intModelID, &intRevisionID); err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	if canAccess, caErr := h.actorCanAccessApp(ctx, act, appID); caErr != nil {
		jsonErr(w, caErr, http.StatusInternalServerError)
		return
	} else if !canAccess {
		jsonErr(w, fmt.Errorf("forbidden: integration is outside your access scope"), http.StatusForbidden)
		return
	}
	// A run writes into its integration's revision: the open one, unless
	// the caller builds the model (revision_access.go).
	if !h.revisionOpen(ctx, act, intModelID, intRevisionID) {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	if cid := h.customerOfApplication(ctx, appID); cid != "" && h.plans != nil {
		if err := h.plans.CheckIntegrationRuns(ctx, h.db.For(ctx), cid); err != nil {
			h.jsonLimitErr(w, err)
			return
		}
	}

	if intg.Type == "file_export" {
		jsonErr(w, fmt.Errorf("%q is an export: download it with GET /api/integrations/%s/export", intg.Name, intID), http.StatusBadRequest)
		return
	}
	// rest_api runs are asynchronous: the worker executes them (the gateway
	// never makes external requests). 202 + run id; poll the run endpoint.
	if intg.Type == "rest_api" {
		h.restAPIRunEnqueue(w, r, intID)
		return
	}
	// A legacy row's target must be its own model's, checked here before
	// anything is fetched, read or written: a row saved before the
	// save-time check existed (or copied from one by revision duplication)
	// can name another tenant's form or dimension. Refused like a rest_api
	// run of a foreign target — 400, no run recorded.
	if err := h.checkIntegrationTarget(ctx, intModelID, intRevisionID, intg.TargetType, intg.TargetID); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}

	if intg.Config == nil {
		intg.Config = json.RawMessage("{}")
	}
	// Parse optional settings from config. sheet_url applies to a
	// google_sheets integration; column_map and import_mode to both kinds.
	var cfg struct {
		Reshape    *importpkg.Reshape `json:"reshape"`
		ColumnMap  map[string]string  `json:"column_map"`
		SheetURL   string             `json:"sheet_url"`
		ImportMode string             `json:"import_mode"`
		// Sheet is the workbook sheet a csv_import integration reads when a
		// run's workbook names none: the one it was built from.
		Sheet string `json:"sheet"`
		// ReplaceBy (a table's loader) names the field whose values a file
		// replaces: loading July again replaces July's records. Several
		// fields replace by their combination (an entity's month).
		ReplaceBy replaceBySpec `json:"replace_by"`
		// MatchBy (a table's loader) names the field a row is matched to the
		// record it updates by: a source system's id, loaded again each
		// month, refreshes its records instead of adding them again.
		MatchBy string `json:"match_by"`
		// Parameters are values the person gives at each run, stamped on
		// every row as a column ("Period end"): what the file means but
		// does not say, and changes from one run to the next.
		Parameters []runParameter `json:"parameters"`
	}
	_ = json.Unmarshal(intg.Config, &cfg)
	// ?dry_run=true reads and checks the file as the run would and imports
	// nothing, records no run: the Import Wizard's Validate step for a saved
	// integration. A grid or a table's file only.
	dryRun := r.URL.Query().Get("dry_run") == "true"
	if dryRun && intg.TargetType == "dimension" {
		jsonErr(w, fmt.Errorf("a dry run checks a file for a grid or a table, not a dimension"), http.StatusBadRequest)
		return
	}
	keyKind := "grid"
	switch intg.TargetType {
	case "form":
		keyKind = "table"
	case "dimension":
		key = ""
	}
	if key != "" && !dryRun && !h.replayKeyedImport(w, ctx, importpkg.NewStore(h.db.For(ctx)), intModelID, act.UserID, key, keyKind, integrationRunReplay) {
		return
	}

	// A csv_import integration carries its file in the request body — CSV
	// text, or a workbook as xlsx_base64 (+ sheet); a google_sheets one
	// carries none: the sheet its config names is re-fetched at run time,
	// which is what makes "run" a sync. See integration_file_run.go.
	var header []string
	var rows []importpkg.RawRow
	var fileName string                 // the person's file, for Recent Imports; a sheet has none
	var mapped bool                     // the Import Wizard mapped the file already
	var shapeStats importpkg.ShapeStats // what the saved reshape left out
	if intg.Type == "google_sheets" {
		if strings.TrimSpace(cfg.SheetURL) == "" {
			jsonErr(w, fmt.Errorf("integration has no sheet_url configured"), http.StatusBadRequest)
			return
		}
		sheetID, gid, perr := importpkg.ParseSheetURL(cfg.SheetURL)
		if perr != nil {
			jsonErr(w, perr, http.StatusBadRequest)
			return
		}
		data, ferr := h.fetchSheetCSV(ctx, h.requestCustomerID(ctx, r, act), sheetID, gid)
		if ferr != nil {
			jsonSheetErr(w, ferr)
			return
		}
		header, rows, shapeStats, err = importpkg.ReadShapedStats("file.csv", data, "", cfg.Reshape)
	} else {
		header, rows, fileName, mapped, shapeStats, err = parseRunFile(w, r, cfg.Reshape, cfg.Sheet, cfg.Parameters)
	}
	ctx = withSkippedNote(ctx, shapeStats)
	if note := shapeStats.Note(); note != "" {
		w.Header().Set("X-Rows-Skipped", strconv.Itoa(shapeStats.SkippedRows))
	}
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	// The saved column map, in the Import Wizard's vocabulary: a source
	// column renamed to a metric, dimension or field name ("metric" and
	// "value" for a long file), "ignore" dropped, any other kept as is.
	// Not on a file the Import Wizard mapped already (its Run Import): its
	// columns are the model's names, which the map would read as source
	// columns.
	if !mapped {
		if intg.TargetType == "form" {
			if err := recordpost.CheckColumnMapFields(ctx, h.db.For(ctx), intg.TargetID, cfg.ColumnMap); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if header, err = importpkg.ApplyColumnMapTo(header, rows, cfg.ColumnMap, intg.TargetType); err != nil {
			jsonErr(w, fmt.Errorf("column map: %w", err), http.StatusBadRequest)
			return
		}
	}

	if !dryRun {
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryDataChange, EventType: auditlog.EventIntegrationRun,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ApplicationID: appID, ResourceType: "integration", ResourceID: intID, RevisionID: intRevisionID,
			Metadata: map[string]string{"target_type": intg.TargetType, "target_id": intg.TargetID, "integration_type": intg.Type},
		})
	}

	switch intg.TargetType {
	case "form":
		// The form import's own path: fields typed and required, statuses
		// the caller may create, each record posted through its mappings.
		// The run used to insert into a table no migration creates, so
		// every row failed while the run answered 200.
		scope, sErr := h.resolveFormRecordScope(ctx, act, intg.TargetID)
		if sErr != nil {
			jsonErr(w, sErr, http.StatusInternalServerError)
			return
		}
		if !scope.reach {
			jsonRecordErr(w, errRecordNotReached, "table")
			return
		}
		form, fErr := crudapp.NewStore(h.db.For(ctx)).GetForm(ctx, intg.TargetID)
		if fErr != nil {
			jsonErr(w, fmt.Errorf("table not found"), http.StatusNotFound)
			return
		}
		// A file with a header and no rows "loaded" a month with nothing in it
		// (2026-11-07): it is refused, and a run counts as failed.
		if len(rows) == 0 {
			const msg = "the file holds no data rows: nothing was loaded"
			if !dryRun {
				h.recordIntegrationRun(ctx, intID, act.UserID, 0, 0, "error", msg)
			}
			jsonErr(w, errors.New(msg), http.StatusBadRequest)
			return
		}
		tableJob := func(created int) importpkg.FinishedJob {
			job := h.tableImportJob(ctx, intg.TargetID, intg.Type, act.UserID, fileName, started, created, nil, nil)
			if cfg.ReplaceBy != "" {
				job.Details.Mode = string(importpkg.ModeReplace)
			}
			return job
		}
		// The run's Recent Imports line, with its key, commits with the
		// records it created — or, the key taken by another request sent at
		// the same time, nothing of the file does (as formImport).
		var recordJob func(context.Context, pgx.Tx, recordpost.ImportResult) error
		jobRecorded := false
		if !dryRun {
			recordJob = func(ctx context.Context, tx pgx.Tx, res recordpost.ImportResult) error {
				job := tableJob(res.Written())
				if job.ModelID == "" || res.Written() == 0 {
					return nil
				}
				_, err := importpkg.RecordJobTx(ctx, tx, job, key)
				jobRecorded = err == nil
				return err
			}
		}
		res, iErr := h.importFormRows(ctx, act, scope, form, header, rows, tableLoad{dryRun: dryRun, replaceBy: string(cfg.ReplaceBy), matchBy: cfg.MatchBy, beforeCommit: recordJob})
		imported, rowErrs := res.Written(), res.Errors
		if dryRun && iErr == nil {
			jsonOK(w, map[string]any{"dry_run": true, "rows": imported, "rows_added": res.Created, "rows_updated": res.Updated, "rows_unchanged": res.Unchanged,
				"rows_replaced": res.Replaced, "error_rows": len(rowErrs), "errors": rowErrs})
			return
		}
		if errors.Is(iErr, importpkg.ErrImportKeyInUse) {
			// Sent twice at once: the other send created the records.
			if h.replayKeyedImport(w, ctx, importpkg.NewStore(h.db.For(ctx)), intModelID, act.UserID, key, "table", integrationRunReplay) {
				jsonErr(w, iErr, http.StatusConflict)
			}
			return
		}
		if iErr != nil {
			if dryRun {
				h.jsonImportErr(w, iErr)
				return
			}
			h.recordIntegrationRun(ctx, intID, act.UserID, 0, 0, "error", iErr.Error())
			h.recordImportJob(ctx, h.tableImportJob(ctx, intg.TargetID, intg.Type, act.UserID, fileName, started, 0, nil, iErr))
			h.jsonImportErr(w, iErr)
			return
		}
		if len(rowErrs) > 0 {
			h.recordIntegrationRun(ctx, intID, act.UserID, 0, len(rowErrs), "error", "rows failed validation, nothing was imported")
			h.recordImportJob(ctx, h.tableImportJob(ctx, intg.TargetID, intg.Type, act.UserID, fileName, started, 0, rowErrs, nil))
			jsonFormRowErrs(w, rowErrs)
			return
		}
		h.recordIntegrationRun(ctx, intID, act.UserID, imported, 0, "success", loadNote(res))
		if !jobRecorded && imported > 0 {
			h.recordImportJob(ctx, tableJob(imported))
		}
		jsonOK(w, map[string]any{"rows_imported": imported, "rows_added": res.Created, "rows_updated": res.Updated, "rows_unchanged": res.Unchanged,
			"rows_replaced": res.Replaced, "error_rows": 0})

	case "dimension":
		cr, colIdx, cErr := rowsCSV(header, rows)
		if cErr != nil {
			jsonErr(w, cErr, http.StatusBadRequest)
			return
		}
		imported, errs, notices, importErr := h.importDimensionMembersCSV(ctx, intg.TargetID, cr, colIdx)
		if importErr != nil {
			h.recordIntegrationRun(ctx, intID, act.UserID, 0, errs, "error", importErr.Error())
			h.recordImportJob(ctx, h.dimensionImportJob(ctx, intg.TargetID, intg.Type, act.UserID, fileName, started, 0, errs, importErr))
			if fe := (*dimensionFileError)(nil); errors.As(importErr, &fe) {
				jsonDimensionFileErr(w, fe)
				return
			}
			if le := (*plan.LimitError)(nil); errors.As(importErr, &le) {
				h.jsonLimitErr(w, importErr)
				return
			}
			jsonErr(w, importErr, http.StatusBadRequest)
			return
		}
		h.recordIntegrationRun(ctx, intID, act.UserID, imported, errs, "success", strings.Join(notices, "; "))
		h.recordImportJob(ctx, h.dimensionImportJob(ctx, intg.TargetID, intg.Type, act.UserID, fileName, started, imported, errs, nil))
		jsonOK(w, dimensionImportAnswer(imported, errs, notices))

	default: // "grid"
		// A sheet is re-synced against the same living sheet, so its default
		// must converge ("replace"); a file run keeps CommitImport's
		// "incremental" default. A saved import_mode wins either way.
		mode := importpkg.ImportMode(cfg.ImportMode)
		if mode == "" {
			mode = importpkg.ModeIncremental
			if intg.Type == "google_sheets" {
				mode = importpkg.ModeReplace
			}
		}
		h.runGridIntegration(w, ctx, act, intID, intModelID, intRevisionID, header, rows, mode, intg.Type,
			h.gridJobDetails(ctx, intRevisionID, intg.TargetID, mode, fileName, started), dryRun, key)
	}
}

// recordIntegrationRun appends one row of a saved integration's run history
// (model.integration_run) — best-effort: a history write must never fail
// the run whose outcome it records.
func (h *handler) recordIntegrationRun(ctx context.Context, intID, userID string, imported, errRows int, status, message string) {
	if note := skippedNote(ctx); note != "" {
		message = strings.TrimPrefix(strings.TrimSpace(message+"; "+note), "; ")
	}
	if _, err := h.db.Exec(ctx, `
		INSERT INTO model.integration_run (integration_id, run_by, rows_imported, error_rows, status, message)
		VALUES ($1::uuid, NULLIF($2,'')::uuid, $3, $4, $5, $6)
	`, intID, userID, imported, errRows, status, message); err != nil {
		h.log.Warn().Err(err).Str("integration_id", intID).Msg("record integration run")
	}
	h.dispatchFileRunEvent(ctx, intID, userID, imported, status, message)
}

// dispatchFileRunEvent fires the integration_completed or integration_failed
// rules of a finished file run. The runner does this for REST and model-link
// runs (integration.DispatchRunEvents); a file run ends here and started no
// rule, though the trigger catalog offers both events for it.
func (h *handler) dispatchFileRunEvent(ctx context.Context, intID, userID string, imported int, status, message string) {
	triggerType, outcome := "integration_completed", "success"
	if status != "success" {
		triggerType, outcome = "integration_failed", "failed"
	}
	var appID, revisionID string
	if err := h.db.QueryRow(ctx, `
		SELECT m.application_id::text, COALESCE(d.revision_id::text, '')
		FROM model.integration_def d JOIN core.model m ON m.id = d.model_id
		WHERE d.id = $1::uuid`, intID).Scan(&appID, &revisionID); err != nil {
		h.log.Warn().Err(err).Str("integration_id", intID).Msg("resolve application for integration event")
		return
	}
	payload := map[string]string{"integration_id": intID, "record_count": strconv.Itoa(imported), "status": outcome}
	if message != "" {
		payload["error_message"] = message
	}
	go h.workflowStore(ctx).DispatchEventRules(context.WithoutCancel(ctx), appID, revisionID, triggerType, intID, userID, payload)
}

// ── Form-to-Metric Integrations (Phase 3B) ────────────────────────────────────

func (h *handler) developerFormIntegrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	revisionID, _, revErr := h.resolveRevisionCtx(ctx, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}

	if r.Method == http.MethodPost {
		var body struct {
			FormID            string            `json:"form_id"`
			GridID            string            `json:"grid_id"`
			Name              string            `json:"name"`
			SourceField       string            `json:"source_field"`
			TargetMetricID    string            `json:"target_metric_id"`
			Aggregation       string            `json:"aggregation"`
			PostingStatuses   []string          `json:"posting_statuses"`
			DimensionMappings map[string]string `json:"dimension_mappings"`
			LivePosting       *bool             `json:"live_posting"`
			// RowFilter: the conditions a record meets to post (migration 161).
			RowFilter []crudapp.RowCondition `json:"row_filter"`
		}
		if err := decodePostingBody(r, &body); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if body.FormID == "" || body.Name == "" {
			jsonErr(w, fmt.Errorf("form_id and name required"), http.StatusBadRequest)
			return
		}
		body.Aggregation = crudapp.MappingAggregation(ctx, h.db.For(ctx), body.TargetMetricID, body.Aggregation)
		if len(body.PostingStatuses) == 0 {
			body.PostingStatuses = []string{"approved"}
		}
		if body.DimensionMappings == nil {
			body.DimensionMappings = map[string]string{}
		}
		// Only this model's table, grid, metric and dimensions, in this
		// revision: a mapping naming another tenant's table read its
		// records into this model's facts.
		if err := crudapp.CheckMappingRefs(ctx, h.db.For(ctx), modelID, revisionID, crudapp.MappingRefs{
			FormID: body.FormID, GridID: body.GridID, TargetMetricID: body.TargetMetricID,
			SourceField: body.SourceField, DimensionMappings: body.DimensionMappings, RowFilter: body.RowFilter,
			Aggregation: body.Aggregation,
		}); crudapp.IsMappingRefError(err) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		dimJSON, _ := json.Marshal(body.DimensionMappings)
		filterJSON := rowFilterJSON(body.RowFilter)

		livePosting := true
		if body.LivePosting != nil {
			livePosting = *body.LivePosting
		}
		var newID string
		if err := h.db.QueryRow(ctx, `
			INSERT INTO model.form_metric_mapping
			  (model_id, form_id, grid_id, name, source_field, target_metric_id, aggregation,
			   posting_statuses, dimension_mappings, live_posting, revision_id, row_filter)
			VALUES ($1::uuid, $2::uuid, NULLIF($3,'')::uuid, $4, $5, $6::uuid, $7, $8, $9, $10, NULLIF($11,'')::uuid, $12::jsonb)
			RETURNING id::text`,
			modelID, body.FormID, body.GridID, body.Name, body.SourceField, body.TargetMetricID,
			body.Aggregation, body.PostingStatuses, dimJSON, livePosting, revisionID, filterJSON,
		).Scan(&newID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			var appID string
			_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFormIntegrationCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "form_metric_mapping", ResourceID: newID, RevisionID: revisionID,
				Metadata: map[string]string{"name": body.Name, "form_id": body.FormID},
			})
		}
		// The metric now shows its records only: the values typed into it
		// are set aside, and the answer says how many (the developer
		// console shows it; Metrics > Clear values removes them).
		setAside, err := writeguard.TypedSetAside(ctx, h.db.For(ctx), revisionID, body.TargetMetricID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// The records already in the table post too, in the background, as
		// after a change to a mapping: a new posting stayed empty until
		// someone ran Post records or Sync (2026-11-13). A lock or an access
		// rule that keeps postings out is logged; Sync reports it.
		if livePosting {
			userID := h.resolveUserID(r)
			go func(ctx context.Context) {
				n, skipped, reasons, err := h.backfillFormMapping(ctx, newID, userID)
				switch {
				case err != nil:
					h.log.Warn().Err(err).Str("mapping_id", newID).Msg("posting the existing records of a new mapping failed")
				case skipped > 0:
					h.log.Warn().Int("records", n).Int("postings_skipped", skipped).Str("reason", reasons[0].Reason).
						Str("mapping_id", newID).Msg("a new mapping's existing records: postings kept out")
				}
			}(context.WithoutCancel(ctx))
		}
		jsonOK(w, map[string]any{"id": newID, "status": "created", "typed_set_aside": setAside, "posts_existing_records": livePosting})
		return
	}

	rows, err := h.db.Query(ctx, `
		SELECT id::text, form_id::text, COALESCE(grid_id::text,''), name, source_field,
		       target_metric_id::text, aggregation, posting_statuses, dimension_mappings, live_posting, row_filter
		FROM model.form_metric_mapping
		WHERE model_id=$1::uuid
		  AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
		ORDER BY created_at`, modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	var list []map[string]any
	for rows.Next() {
		var (
			id, formID, gridID, name, sourceField, targetMetricID string
			aggregation                                           string
			postingStatuses                                       []string
			dimMappingsRaw, rowFilterRaw                          []byte
			livePosting                                           bool
		)
		if err := rows.Scan(&id, &formID, &gridID, &name, &sourceField, &targetMetricID,
			&aggregation, &postingStatuses, &dimMappingsRaw, &livePosting, &rowFilterRaw,
		); err != nil {
			continue
		}
		var dimMappings map[string]string
		_ = json.Unmarshal(dimMappingsRaw, &dimMappings)
		rowFilter := []crudapp.RowCondition{}
		_ = json.Unmarshal(rowFilterRaw, &rowFilter)
		list = append(list, map[string]any{
			"id": id, "form_id": formID, "grid_id": gridID, "name": name,
			"source_field": sourceField, "target_metric_id": targetMetricID,
			"aggregation": aggregation, "posting_statuses": postingStatuses,
			"dimension_mappings": dimMappings, "live_posting": livePosting, "row_filter": rowFilter,
		})
	}
	if list == nil {
		list = []map[string]any{}
	}
	jsonOK(w, list)
}

// postingKeys are the keys a posting's body takes.
const postingKeys = "form_id, grid_id, name, source_field, target_metric_id, aggregation, posting_statuses, dimension_mappings, live_posting and row_filter (field, is, is_not)"

// decodePostingBody decodes a posting's create or update body into v,
// refusing a key it does not take: "statuses" for posting_statuses was
// dropped without a word, so every posting kept posting approved records
// only (2026-12-01).
func decodePostingBody(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		return nil
	}
	if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return fmt.Errorf("%s is no key of a posting: it takes %s", field, postingKeys)
	}
	return fmt.Errorf("invalid body: %w", err)
}

func (h *handler) developerFormIntegrationAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tail := strings.TrimPrefix(r.URL.Path, "/api/developer/form-integrations/")
	parts := strings.SplitN(tail, "/", 2)
	mappingID := parts[0]

	if !h.requireResourceAccess(w, r, "form_metric_mapping", mappingID) {
		return
	}
	subPath := ""
	if len(parts) == 2 {
		subPath = parts[1]
	}

	if subPath == "backfill" && r.Method == http.MethodPost {
		count, skipped, reasons, err := h.backfillFormMapping(ctx, mappingID, h.resolveUserID(r))
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			revisionID, appID := h.formIntegrationScope(ctx, mappingID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryDataChange, EventType: auditlog.EventFormIntegrationBackfilled,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "form_metric_mapping", ResourceID: mappingID, RevisionID: revisionID,
				Metadata: map[string]string{"records_processed": strconv.Itoa(count), "postings_skipped": strconv.Itoa(skipped)},
			})
		}
		jsonOK(w, postingReport(map[string]any{"records_processed": count}, skipped, reasons))
		return
	}

	if subPath == "preview" && r.Method == http.MethodGet {
		previews, err := h.previewFormMapping(ctx, mappingID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, previews)
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var body struct {
			// FormID: the console sends the mapping's table back; a
			// mapping keeps its table.
			FormID            string                 `json:"form_id"`
			GridID            string                 `json:"grid_id"`
			Name              string                 `json:"name"`
			SourceField       string                 `json:"source_field"`
			TargetMetricID    string                 `json:"target_metric_id"`
			Aggregation       string                 `json:"aggregation"`
			PostingStatuses   []string               `json:"posting_statuses"`
			DimensionMappings map[string]string      `json:"dimension_mappings"`
			LivePosting       *bool                  `json:"live_posting"`
			RowFilter         []crudapp.RowCondition `json:"row_filter"`
		}
		// The mapping keeps its model, revision and table; what it names
		// now must be theirs. A field the body leaves out keeps its value:
		// the body is decoded over the mapping as it is (2026-11-07: a PATCH
		// of dimension_mappings alone was refused for a target_metric_id it
		// never named, and would have blanked the rest).
		var mapModel, mapRevision, mapForm string
		var dimRaw, filterRaw []byte
		var live bool
		if err := h.db.QueryRow(ctx, `
			SELECT model_id::text, COALESCE(revision_id::text, ''), form_id::text,
			       COALESCE(grid_id::text, ''), name, COALESCE(source_field, ''), COALESCE(target_metric_id::text, ''),
			       COALESCE(aggregation, 'sum'), COALESCE(posting_statuses, '{}'), COALESCE(dimension_mappings, '{}'::jsonb), live_posting, row_filter
			FROM model.form_metric_mapping WHERE id = $1::uuid`, mappingID).Scan(&mapModel, &mapRevision, &mapForm,
			&body.GridID, &body.Name, &body.SourceField, &body.TargetMetricID, &body.Aggregation, &body.PostingStatuses, &dimRaw, &live, &filterRaw); err != nil {
			jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
			return
		}
		_ = json.Unmarshal(dimRaw, &body.DimensionMappings)
		_ = json.Unmarshal(filterRaw, &body.RowFilter)
		body.LivePosting = &live
		oldTarget := body.TargetMetricID
		if err := decodePostingBody(r, &body); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if body.FormID != "" && body.FormID != mapForm {
			jsonErr(w, fmt.Errorf("form_id names another table: a posting keeps its table, so create a posting of that table instead"), http.StatusBadRequest)
			return
		}
		// "sum", the editor's default, into a text or pick-list metric is
		// the latest record's, as when the posting is created.
		body.Aggregation = crudapp.MappingAggregation(ctx, h.db.For(ctx), body.TargetMetricID, body.Aggregation)
		if err := crudapp.CheckMappingRefs(ctx, h.db.For(ctx), mapModel, mapRevision, crudapp.MappingRefs{
			FormID: mapForm, GridID: body.GridID, TargetMetricID: body.TargetMetricID,
			SourceField: body.SourceField, DimensionMappings: body.DimensionMappings, RowFilter: body.RowFilter,
			Aggregation: body.Aggregation,
		}); crudapp.IsMappingRefError(err) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		dimJSON, _ := json.Marshal(body.DimensionMappings)
		livePosting := true
		if body.LivePosting != nil {
			livePosting = *body.LivePosting
		}
		// A change that would move, add up again or withdraw values the
		// posting holds in a period a workflow locks waits for the period
		// to be reopened.
		if msg, err := recordpost.MappingChangeRefusal(ctx, h.db.For(ctx), mappingID, recordpost.MappingChange{
			TargetMetricID: body.TargetMetricID, SourceField: body.SourceField, Aggregation: body.Aggregation,
			PostingStatuses: body.PostingStatuses, DimensionMappings: body.DimensionMappings, RowFilter: body.RowFilter, Live: livePosting,
		}); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if msg != "" {
			jsonErr(w, errors.New(msg), http.StatusConflict)
			return
		}
		if _, err := h.db.Exec(ctx, `
			UPDATE model.form_metric_mapping SET
			  grid_id=NULLIF($2,'')::uuid, name=$3, source_field=$4,
			  target_metric_id=$5::uuid, aggregation=$6,
			  posting_statuses=$7, dimension_mappings=$8, live_posting=$9, row_filter=$10::jsonb
			WHERE id=$1::uuid`,
			mappingID, body.GridID, body.Name, body.SourceField, body.TargetMetricID, body.Aggregation,
			body.PostingStatuses, dimJSON, livePosting, rowFilterJSON(body.RowFilter),
		); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// A new target metric: the old one's posted totals go (the re-post
		// below writes only the new target's).
		posted, err := crudapp.NewStore(h.db.For(ctx)).DeleteMappingPostings(ctx, []string{mappingID}, body.TargetMetricID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.recalcWithdrawnPostings(ctx, posted)
		// Re-apply immediately so changes (aggregation, posting statuses, etc.) take effect.
		// Resolve actor/scope synchronously (before spawning) so the
		// goroutine below can log the backfill it performs — this write is
		// identical to what the dedicated POST .../backfill endpoint does,
		// which already audits it; this call site previously didn't.
		userID := h.resolveUserID(r)
		auditActor, _ := h.resolveActor(ctx, r)
		revisionID, appID := h.formIntegrationScope(ctx, mappingID)
		go func(ctx context.Context) {
			count, skipped, _, err := h.backfillFormMapping(ctx, mappingID, userID)
			if err != nil {
				h.log.Warn().Err(err).Str("mapping_id", mappingID).Msg("re-apply after mapping update failed")
				return
			}
			if skipped > 0 {
				h.log.Warn().Int("postings_skipped", skipped).Str("mapping_id", mappingID).Msg("re-apply after mapping update: postings kept out by a lock or access")
			}
			if auditActor != nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryDataChange, EventType: auditlog.EventFormIntegrationBackfilled,
					ActorUserID: auditActor.UserID, ActorRole: strings.Join(auditActor.Roles, ","),
					ApplicationID: appID, ResourceType: "form_metric_mapping", ResourceID: mappingID, RevisionID: revisionID,
					Metadata: map[string]string{"records_processed": strconv.Itoa(count), "trigger": "mapping_updated"},
				})
			}
		}(context.WithoutCancel(ctx))
		if auditActor != nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFormIntegrationUpdated,
				ActorUserID: auditActor.UserID, ActorRole: strings.Join(auditActor.Roles, ","),
				ApplicationID: appID, ResourceType: "form_metric_mapping", ResourceID: mappingID, RevisionID: revisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		resp := map[string]any{"status": "ok"}
		if body.TargetMetricID != oldTarget {
			// A new target sets its typed values aside, as creating does.
			setAside, err := writeguard.TypedSetAside(ctx, h.db.For(ctx), mapRevision, body.TargetMetricID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			resp["typed_set_aside"] = setAside
		}
		jsonOK(w, resp)
	case http.MethodDelete:
		revisionID, appID := h.formIntegrationScope(ctx, mappingID)
		// Its values in a period a workflow locks stay there.
		if msg, err := recordpost.PostingDeleteRefusal(ctx, h.db.For(ctx), mappingID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if msg != "" {
			jsonErr(w, errors.New(msg), http.StatusConflict)
			return
		}
		posted, err := crudapp.NewStore(h.db.For(ctx)).DeleteMappings(ctx, []string{mappingID})
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.recalcWithdrawnPostings(ctx, posted)
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFormIntegrationDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "form_metric_mapping", ResourceID: mappingID, RevisionID: revisionID,
			})
		}
		jsonOK(w, map[string]string{"status": "deleted"})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// recalcWithdrawnPostings recalculates, in the background, the metrics a
// deleted or retargeted mapping's posted totals were taken out of.
func (h *handler) recalcWithdrawnPostings(ctx context.Context, posted []crudapp.PostedMetric) {
	if len(posted) == 0 {
		return
	}
	byModel := map[string][]struct{ RevisionID, MetricID string }{}
	for _, p := range posted {
		byModel[p.ModelID] = append(byModel[p.ModelID], struct{ RevisionID, MetricID string }{p.RevisionID, p.MetricID})
	}
	bg := context.WithoutCancel(ctx)
	go func() {
		for modelID, affected := range byModel {
			h.recalcAfterDimChange(bg, modelID, affected)
		}
	}()
}

// formIntegrationScope resolves the revision_id/application_id a
// form-metric mapping belongs to, for audit logging call sites in
// developerFormIntegrationAction.
func (h *handler) formIntegrationScope(ctx context.Context, mappingID string) (revisionID, appID string) {
	_ = h.db.QueryRow(ctx, `
		SELECT COALESCE(fm.revision_id::text,''), COALESCE(m.application_id::text,'')
		FROM model.form_metric_mapping fm JOIN core.model m ON m.id = fm.model_id
		WHERE fm.id = $1::uuid`, mappingID).Scan(&revisionID, &appID)
	return
}

// previewFormMapping returns what postings would be created for eligible records.
func (h *handler) previewFormMapping(ctx context.Context, mappingID string) ([]map[string]any, error) {
	rows, err := h.db.Query(ctx, `
		SELECT p.form_record_id::text, p.target_metric_id::text,
		       COALESCE(p.revision_id::text,''), p.dim_members, p.posted_value, p.posted_at
		FROM runtime.form_record_posting p
		WHERE p.mapping_id=$1::uuid
		ORDER BY p.posted_at DESC LIMIT 100`, mappingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []map[string]any
	for rows.Next() {
		var recID, metricID, revisionID string
		var dimRaw []byte
		var val *float64
		var postedAt time.Time
		if err := rows.Scan(&recID, &metricID, &revisionID, &dimRaw, &val, &postedAt); err != nil {
			continue
		}
		var dims map[string]string
		_ = json.Unmarshal(dimRaw, &dims)
		result = append(result, map[string]any{
			"form_record_id":   recID,
			"target_metric_id": metricID,
			"revision_id":      revisionID,
			"dim_members":      dims,
			"posted_value":     val,
			"posted_at":        postedAt.Format(time.RFC3339),
		})
	}
	if result == nil {
		result = []map[string]any{}
	}
	return result, nil
}

// ── CRUD Forms ────────────────────────────────────────────────────────────────

func (h *handler) appIDFromFormID(ctx context.Context, formID string) (string, error) {
	var appID string
	err := h.db.QueryRow(ctx, `
		SELECT a.id::text
		FROM model.form_def fd
		JOIN core.model m ON m.id = fd.model_id
		JOIN core.application a ON a.id = m.application_id
		WHERE fd.id = $1::uuid
	`, formID).Scan(&appID)
	return appID, err
}

// resolveAppRevisionID resolves the working revision for application-scoped
// endpoints (workflows, automation rules): explicit ?revision_id wins, then
// the active revision of the model X-Model-Id selects, else that of the
// app's oldest model. Returns "" (revision-global) when
// the app has no revisions yet.
func (h *handler) resolveAppRevisionID(ctx context.Context, r *http.Request, appID string) (string, error) {
	// A caller-named revision must be one of this application's own: it is
	// stored on the workflow definitions and automation rules created here,
	// and used to be taken verbatim, so a revision of another application's
	// model could be written into this one's rows.
	if rev := r.URL.Query().Get("revision_id"); rev != "" {
		var found bool
		if err := h.db.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM model.revision rv JOIN core.model m ON m.id = rv.model_id
			              WHERE rv.id::text = $1 AND m.application_id = $2::uuid)`, rev, appID,
		).Scan(&found); err != nil {
			return "", fmt.Errorf("resolve revision: %w", err)
		}
		if !found {
			return "", errRevisionNotInModel
		}
		if act, err := h.resolveActor(ctx, r); err != nil || !h.revisionOpen(ctx, act, h.revisionModel(ctx, rev), rev) {
			return "", errRevisionNotOpen
		}
		return rev, nil
	}
	// The model the request selects (X-Model-Id), as forms, grids and
	// integrations follow it: a client naming no revision got the
	// application's oldest model — on a signed-up tenant the tour — while
	// working in another (owner decision 2026-11-09). A foreign or closed
	// model id is refused, as everywhere else.
	if r.Header.Get("X-Model-Id") != "" {
		act, err := h.resolveActor(ctx, r)
		if err != nil {
			return "", errRevisionNotOpen
		}
		modelID, err := h.headerModelInApp(ctx, r, appID, act)
		if err != nil {
			return "", err
		}
		revID, _, _ := h.resolveRevisionCtx(ctx, "", modelID)
		return revID, nil
	}
	var modelID string
	if err := h.db.QueryRow(ctx, appWorkingModelQuery, appID).Scan(&modelID); err != nil {
		return "", nil
	}
	revID, _, _ := h.resolveRevisionCtx(ctx, "", modelID)
	return revID, nil
}

// appWorkingModelQuery picks the model whose active revision an
// application's own rows (automation rules, workflow definitions, the
// trigger-event catalog) are kept against when the request names no
// revision: the oldest, which is where every existing application's rules
// already are. Models created in one transaction share a created_at
// (sign-up's starter models), so among those the application's default goes
// first, then name and id. $1 is the application.
//
//nolint:gosec // SQL text, no credential in it
const appWorkingModelQuery = `
	SELECT id::text FROM core.model WHERE application_id=$1::uuid
	ORDER BY created_at ASC,
	         (id = (SELECT default_model_id FROM core.application WHERE id=$1::uuid)) IS TRUE DESC,
	         name, id
	LIMIT 1`

func (h *handler) appIDFromModelID(ctx context.Context, modelID string) (string, error) {
	var appID string
	err := h.db.QueryRow(ctx, `
		SELECT application_id::text FROM core.model WHERE id = $1::uuid
	`, modelID).Scan(&appID)
	return appID, err
}

// ── /api/apps ─────────────────────────────────────────────────────────────────

type appModelInfo struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	IsDefault      bool   `json:"is_default"`
	ActiveRevision string `json:"active_revision"`
}

type appInfo struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Mode           string `json:"mode"`
	WorkspaceName  string `json:"workspace_name"`
	ModelName      string `json:"model_name"`
	ActiveRevision string `json:"active_revision"`
	// Every model of the app the caller may access — the business Models
	// tab switches between them (X-Model-Id header); default first.
	Models []appModelInfo `json:"models"`
	// TenantID and TenantName are the tenant the application belongs to.
	// A person's applications come from every database that holds them
	// (homesOf); opening one routes by its id (X-App-Id).
	TenantID   string `json:"tenant_id"`
	TenantName string `json:"tenant_name"`
	// CanBuild and CanAdmin say what the person may do in the application
	// beyond opening it: build (the developer-only routes) and administer
	// it (the administrator-only routes). The console keeps a group it
	// cannot use there out of the sidebar (appCapabilities, O201).
	CanBuild bool `json:"can_build"`
	CanAdmin bool `json:"can_admin"`
}

// userApps returns applications accessible to the current user, scoped by
// tenant/workspace membership plus app/model whitelists.
func (h *handler) userApps(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		// No account to list for — a missing or invalid token, or one
		// disabled since: an authentication failure like on every other
		// route, not a server error.
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	// Every database for a platform admin or a platform-wide builder;
	// every home, each with the person's own account there, for anyone else.
	var homes []home
	if h.isPlatformLevel(ctx, a) {
		homes, _ = h.platformHomes(ctx, a)
	} else {
		homes = h.homesOf(ctx, r, a)
	}
	apps := []appInfo{}
	for _, hm := range homes {
		got, err := h.appsIn(tenantdb.WithScope(ctx, hm.Scope), hm.Actor)
		if err != nil {
			h.log.Warn().Err(err).Str("tenant", hm.TenantID).Msg("applications of one database not listed")
			continue
		}
		apps = append(apps, got...)
	}
	jsonOK(w, apps)
}

// appsIn lists the applications a opens in the database ctx is routed to
// (openableAppsBy), each with the models it opens there (openableModels),
// default first. An application with no model is listed only to a caller
// whose scope opens it — a platform admin, a tenant admin of its tenant —
// as it was before the list asked the gate: there is nothing in it to
// switch to, and it is built from the developer's screens. The list used to
// restate the gate in three queries of its own; one of them narrowed a
// tenant admin's models by its grants while the gate does not, so a model it
// opened was missing from the switcher and the connector (2026-10-31).
func (h *handler) appsIn(ctx context.Context, a *actor) ([]appInfo, error) {
	rows, err := h.db.Query(ctx, `
		SELECT a.id::text, a.name, a.description, COALESCE(a.mode, 'planning'), w.name,
		       w.customer_id::text, COALESCE((SELECT c.name FROM core.customer c WHERE c.id = w.customer_id), '')
		FROM core.application a
		JOIN core.workspace w ON w.id = COALESCE(a.workspace_id,
		    (SELECT w2.id FROM core.workspace w2 WHERE w2.customer_id = a.customer_id ORDER BY w2.created_at LIMIT 1))
		ORDER BY w.name, a.name
	`)
	if err != nil {
		return nil, err
	}
	var candidates []appInfo
	var ids []string
	for rows.Next() {
		var app appInfo
		if err := rows.Scan(&app.ID, &app.Name, &app.Description, &app.Mode, &app.WorkspaceName, &app.TenantID, &app.TenantName); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, app)
		ids = append(ids, app.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	open, byScope, err := h.openableAppsBy(ctx, a, ids)
	if err != nil {
		return nil, err
	}
	var openIDs []string
	for _, id := range ids {
		if open[id] {
			openIDs = append(openIDs, id)
		}
	}

	// The models of those applications, in the switcher's order. is_default
	// is "IS TRUE": with no default set the comparison is NULL, which does
	// not scan into a bool, and a row that fails to scan is skipped — an
	// application whose default had been cleared (its default model deleted)
	// listed no models at all.
	models := map[string][]appModelInfo{}
	var modelIDs []string
	if len(openIDs) > 0 {
		mRows, err := h.db.Query(ctx, `
			SELECT m.application_id::text, m.id::text, m.name, m.description,
			       (m.id = app.default_model_id) IS TRUE, COALESCE(m.active_revision_name, '')
			FROM core.model m
			JOIN core.application app ON app.id = m.application_id
			WHERE m.application_id = ANY($1::uuid[])
			ORDER BY (m.id = app.default_model_id) IS TRUE DESC, m.created_at DESC, m.name, m.id
		`, openIDs)
		if err != nil {
			return nil, err
		}
		for mRows.Next() {
			var appID string
			var mi appModelInfo
			if mRows.Scan(&appID, &mi.ID, &mi.Name, &mi.Description, &mi.IsDefault, &mi.ActiveRevision) == nil {
				models[appID] = append(models[appID], mi)
				modelIDs = append(modelIDs, mi.ID)
			}
		}
		mRows.Close()
		if err := mRows.Err(); err != nil {
			return nil, err
		}
	}
	modelOpen, err := h.openableModels(ctx, a, modelIDs)
	if err != nil {
		return nil, err
	}

	build, admin, err := h.appCapabilities(ctx, a, openIDs)
	if err != nil {
		return nil, err
	}

	apps := []appInfo{}
	for _, app := range candidates {
		if !open[app.ID] {
			continue
		}
		app.CanBuild, app.CanAdmin = build[app.ID], admin[app.ID]
		for _, m := range models[app.ID] {
			if modelOpen[m.ID] {
				app.Models = append(app.Models, m)
			}
		}
		switch {
		case len(app.Models) > 0:
			app.ModelName, app.ActiveRevision = app.Models[0].Name, app.Models[0].ActiveRevision
		case len(models[app.ID]) > 0 || !byScope[app.ID]:
			// Models, none of them the caller's; or no model, and nothing to
			// administer here.
			continue
		}
		apps = append(apps, app)
	}
	return apps, nil
}

// pinModelForRevision switches a resolved model to the one owning revID —
// but only within the same, already-authorized application, and only to a
// model a opens (openableModels). A foreign or unknown revision leaves
// modelID as-is. See resolveDemoModelID for why: multi-model apps need the
// request's revision to identify WHICH model the caller works in.
func (h *handler) pinModelForRevision(ctx context.Context, a *actor, appID, modelID, revID string) string {
	if revID == "" || appID == "" {
		return modelID
	}
	var revModel string
	if err := h.db.QueryRow(ctx, `
		SELECT rev.model_id::text
		FROM model.revision rev
		JOIN core.model m ON m.id = rev.model_id
		WHERE rev.id::text = $1 AND m.application_id = $2::uuid
	`, revID, appID).Scan(&revModel); err != nil {
		return modelID
	}
	if ok, err := h.actorCanAccessModel(ctx, a, revModel); err != nil || !ok {
		return modelID
	}
	return revModel
}

// pinModelForBodyRevision is pinModelForRevision for endpoints whose
// revision arrives in the request BODY rather than the query string (e.g.
// /api/import/upload) — without it a grid import scoped to an older
// model's revision resolved the app's newest model and rejected every
// column ("matches no metric or dimension", reported live with a second
// model in the app).
func (h *handler) pinModelForBodyRevision(ctx context.Context, r *http.Request, modelID, revID string) string {
	appID, _ := ctx.Value(appIDCtxKey).(string)
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		return modelID
	}
	return h.pinModelForRevision(ctx, act, appID, modelID, revID)
}

func (h *handler) resolveDemoModelID(ctx context.Context, r *http.Request) (string, error) {
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNotSignedIn, err)
	}
	if appID, _ := ctx.Value(appIDCtxKey).(string); appID != "" {
		// The first model of the application the caller opens on this route
		// (openableModels, the gate's own rule): the default, the newest,
		// name, id. It used to restate the gate in three queries of its own,
		// which narrowed a tenant admin by its grants on some routes and not
		// on others (2026-10-31).
		modelID, err := h.firstOpenableModel(ctx, act, appID)
		if err != nil || modelID == "" {
			return "", errAccessDenied
		}
		// Resolution used to take the app's NEWEST model — with no way
		// for the caller to pick another one, creating a second model in an
		// app made the first one's data vanish from every console view (the
		// selected revision belonged to the "wrong" model and each query
		// came back foreign/empty — reported live). When the request names
		// a revision, that revision identifies the model the caller is
		// actually working in; honoring it is safe because the resolution
		// above already authorized the APP, and the join pins the revision's
		// model to that same app (a foreign revision changes nothing).
		// Explicit model selection (X-Model-Id, set by the Models tab's
		// switcher): validated to the SAME already-authorized app and to a
		// model the caller opens — a foreign or inaccessible model id
		// changes nothing. The revision pin below still wins when a request
		// names a revision (the developer console's more specific signal).
		hdrModel, hErr := h.headerModelInApp(ctx, r, appID, act)
		if hErr != nil {
			return "", hErr
		}
		if hdrModel != "" {
			modelID = hdrModel
		}
		modelID = h.pinModelForRevision(ctx, act, appID, modelID, r.URL.Query().Get("revision_id"))
		return modelID, nil
	}
	// No application named: a request that has not chosen an application
	// yet (the console's first load, before AppPicker stores one). A caller
	// scoped to its own tenant gets an application's default model first —
	// sign-up makes its tour the default — then the largest model, the
	// newest application, name and id. Platform-wide callers keep the
	// largest model first: every signed-up tenant has a default, so there it
	// would open an arbitrary tenant's tour — unless they have a tenant of
	// their own (a self-hosted deployment's first administrator, who took
	// theirs with every role: createTenantRequest.Join), whose default they
	// open first, as a sign-up does. resolveDemoAppID orders by the same
	// keys, so the application and the model agree.
	var modelID string
	if act.hasRole("platform_admin") || h.isGlobalBuilder(ctx, act) {
		err = h.db.QueryRow(ctx, `
			SELECT m.id::text
			FROM core.application a
			JOIN core.model m ON m.application_id = a.id
			ORDER BY (a.customer_id = NULLIF($1, '')::uuid AND m.id = a.default_model_id) IS TRUE DESC,
			         (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
			         a.created_at DESC,
			         (m.id = a.default_model_id) IS TRUE DESC, m.name, m.id
			LIMIT 1
		`, act.CustomerID).Scan(&modelID)
	} else {
		scoped := false
		if act.hasRole("tenant_admin") { // narrowed on a developer-only route (builderAdminScope)
			all, customerIDs, scopeErr := h.builderAdminScope(ctx, act)
			if scopeErr != nil {
				return "", scopeErr
			}
			if all {
				err = h.db.QueryRow(ctx, `
					SELECT m.id::text
					FROM core.application a
					JOIN core.model m ON m.application_id = a.id
					ORDER BY (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
					         a.created_at DESC,
					         (m.id = a.default_model_id) IS TRUE DESC, m.name, m.id
					LIMIT 1
				`).Scan(&modelID)
				scoped = true
			} else if len(customerIDs) > 0 {
				err = h.db.QueryRow(ctx, `
					SELECT m.id::text
					FROM core.application a
					JOIN core.model m ON m.application_id = a.id
					WHERE a.customer_id::text = ANY($1)
					ORDER BY (m.id = a.default_model_id) IS TRUE DESC,
					         (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
					         a.created_at DESC, m.name, m.id
					LIMIT 1
				`, customerIDs).Scan(&modelID)
				scoped = err == nil
			}
		}
		if !scoped {
			// Same developer/customer-wide broadening as the appID branch above.
			err = h.db.QueryRow(ctx, `
			SELECT m.id::text
			FROM core.application a
			JOIN core.model m ON m.application_id = a.id
			LEFT JOIN core.workspace aws ON aws.id = a.workspace_id
			WHERE `+reachSQL(ctx, "a", "aws", "$1")+`
			  AND (
			      NOT EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id=$1::uuid)
			      OR EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id=$1::uuid AND application_id=a.id)
			  )
			  AND (
			      NOT EXISTS (SELECT 1 FROM identity.user_model_access WHERE user_id=$1::uuid)
			      OR EXISTS (SELECT 1 FROM identity.user_model_access WHERE user_id=$1::uuid AND model_id=m.id)
			  )
			ORDER BY (m.id = a.default_model_id) IS TRUE DESC,
			         (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
			         a.created_at DESC, m.name, m.id
			LIMIT 1
		`, act.UserID).Scan(&modelID)
		}
	}
	if err != nil {
		return "", errAccessDenied
	}
	return modelID, nil
}

// headerModelInApp returns the model the request's X-Model-Id names (the
// model switcher's choice) when it is a model of appID that a opens
// (openableModels), "" when the request names none, and errModelNotOpen for
// any other id: a foreign or inaccessible id is refused, never replaced by
// the default. The caller has already authorized appID.
func (h *handler) headerModelInApp(ctx context.Context, r *http.Request, appID string, a *actor) (string, error) {
	hdrModel := r.Header.Get("X-Model-Id")
	if hdrModel == "" {
		return "", nil
	}
	var inApp bool
	if err := h.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM core.model m WHERE m.id::text = $1 AND m.application_id = $2::uuid)
	`, hdrModel, appID).Scan(&inApp); err != nil {
		return "", err
	}
	if !inApp {
		return "", errModelNotOpen
	}
	ok, err := h.actorCanAccessModel(ctx, a, hdrModel)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errModelNotOpen
	}
	return hdrModel, nil
}

// resolveDemoAppID resolves the application for a request, the one whose
// model resolveDemoModelID opens: with no application named, every branch
// orders by the same keys as resolveDemoModelID's, so the two agree.
func (h *handler) resolveDemoAppID(ctx context.Context, r *http.Request) (string, error) {
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNotSignedIn, err)
	}
	if appID, _ := ctx.Value(appIDCtxKey).(string); appID != "" {
		ok, err := h.actorCanAccessApp(ctx, act, appID)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errAccessDenied
		}
		return appID, nil
	}
	var appID string
	if act.hasRole("platform_admin") || h.isGlobalBuilder(ctx, act) {
		err = h.db.QueryRow(ctx, `
			SELECT a.id::text
			FROM core.application a
			JOIN core.model m ON m.application_id = a.id
			ORDER BY (a.customer_id = NULLIF($1, '')::uuid AND m.id = a.default_model_id) IS TRUE DESC,
			         (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
			         a.created_at DESC,
			         (m.id = a.default_model_id) IS TRUE DESC, m.name, m.id
			LIMIT 1
		`, act.CustomerID).Scan(&appID)
	} else {
		scoped := false
		if act.hasRole("tenant_admin") { // narrowed on a developer-only route (builderAdminScope)
			all, customerIDs, scopeErr := h.builderAdminScope(ctx, act)
			if scopeErr != nil {
				return "", scopeErr
			}
			if all {
				err = h.db.QueryRow(ctx, `
					SELECT a.id::text
					FROM core.application a
					JOIN core.model m ON m.application_id = a.id
					ORDER BY (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
					         a.created_at DESC,
					         (m.id = a.default_model_id) IS TRUE DESC, m.name, m.id
					LIMIT 1
				`).Scan(&appID)
				scoped = true
			} else if len(customerIDs) > 0 {
				err = h.db.QueryRow(ctx, `
					SELECT a.id::text
					FROM core.application a
					JOIN core.model m ON m.application_id = a.id
					WHERE a.customer_id::text = ANY($1)
					ORDER BY (m.id = a.default_model_id) IS TRUE DESC,
					         (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
					         a.created_at DESC, m.name, m.id
					LIMIT 1
				`, customerIDs).Scan(&appID)
				scoped = err == nil
			}
		}
		if !scoped {
			// The applications the caller's roles open (roleReachesAppSQL,
			// as resolveDemoModelID): a business role's own workspace, not
			// every workspace of its tenant.
			err = h.db.QueryRow(ctx, `
			SELECT a.id::text
			FROM core.application a
			JOIN core.model m ON m.application_id = a.id
			LEFT JOIN core.workspace aws ON aws.id = a.workspace_id
			WHERE `+reachSQL(ctx, "a", "aws", "$1")+`
			  AND (
			      NOT EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id=$1::uuid)
			      OR EXISTS (SELECT 1 FROM identity.user_app_access WHERE user_id=$1::uuid AND application_id=a.id)
			  )
			  AND (
			      NOT EXISTS (SELECT 1 FROM identity.user_model_access WHERE user_id=$1::uuid)
			      OR EXISTS (SELECT 1 FROM identity.user_model_access WHERE user_id=$1::uuid AND model_id=m.id)
			  )
			ORDER BY (m.id = a.default_model_id) IS TRUE DESC,
			         (SELECT COUNT(*) FROM model.metric_def WHERE model_id = m.id) DESC,
			         a.created_at DESC, m.name, m.id
			LIMIT 1
		`, act.UserID).Scan(&appID)
		}
	}
	if err != nil {
		return "", errAccessDenied
	}
	return appID, nil
}

func (h *handler) forms(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	store := crudapp.NewStore(h.db.For(ctx))

	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	// Forms are revision-scoped; default to the active revision when the
	// caller doesn't pass one.
	revisionID, _, revErr := h.businessRevisionCtx(ctx, r, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}

	if r.Method == http.MethodPost {
		var body struct {
			Name   string              `json:"name"`
			Label  string              `json:"label"`
			Fields []crudapp.FormField `json:"fields"`
			// OwnRecordsOnly: each person who does not administer the
			// application sees only the records they created.
			OwnRecordsOnly bool `json:"own_records_only"`
			tableSettings
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil || json.Unmarshal(raw, &body) != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		if err := crudapp.UnknownFieldOptions(rawField(raw, "fields")); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := crudapp.ValidateFields(body.Fields); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		// The table and its settings are made together or not at all: a
		// setting refused (a member label field that is not a text field)
		// used to answer 400 "the table was created, but …" with the table
		// left behind (2026-11-13).
		tx, err := h.db.Begin(ctx)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
		txStore := crudapp.NewStoreOn(tx)
		form, err := txStore.CreateForm(ctx, modelID, revisionID, body.Name, body.Label, body.Fields)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if body.OwnRecordsOnly {
			if err := txStore.SetOwnRecordsOnly(ctx, form.ID, true); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			form.OwnRecordsOnly = true
		}
		added, err := recordpost.ApplyTableSettingsOn(ctx, tx, form, body.tableSettings)
		var se *recordpost.SettingError
		if errors.As(err, &se) {
			jsonErr(w, err, se.Status)
			return
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if added > 0 {
			h.recalcDimensionLater(context.WithoutCancel(ctx), form.KeepsDimensionID, false, "") //nolint:contextcheck
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			var appID string
			_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFormCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "form", ResourceID: form.ID, RevisionID: revisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, form)
		return
	}

	forms, err := store.ListForms(ctx, modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// Every form carries what this caller may do with its records (sync,
	// the statuses a create may take), decided by the scope the record
	// routes decide by, so the interface offers only what they accept.
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		act = nil
	}
	served, err := h.withFormPermissions(ctx, act, forms)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, served)
}

// publicDimensions serves GET /api/dimensions — returns all dimensions with
// their members for the current demo model. Available to all authenticated users.
func (h *handler) publicDimensions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}

	revisionID, _, revErr := h.businessRevisionCtx(ctx, r, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}
	dimRows, err := h.db.Query(ctx,
		`SELECT id::text, name, agg_rule,
		        COALESCE((SELECT f.id::text FROM model.form_def f WHERE f.keeps_dimension_id = dimension_def.id LIMIT 1), '')
		 FROM model.dimension_def
		 WHERE model_id=$1::uuid
		   AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
		 ORDER BY created_at`,
		modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer dimRows.Close()

	var dims []devDimension
	for dimRows.Next() {
		var d devDimension
		if err := dimRows.Scan(&d.ID, &d.Name, &d.AggRule, &d.keptBy); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		dims = append(dims, d)
	}
	dimRows.Close()

	for i, d := range dims {
		// The same member order as the grid, chart and developer endpoints
		// (period first on a time dimension), so a form field or an inbox
		// picker lists JAN..DEC as the grid does, not alphabetically.
		mRows, err := h.db.Query(ctx,
			`SELECT id::text, code, label, parent_member_id::text FROM model.dimension_member
			 WHERE dimension_id=$1::uuid ORDER BY time_index NULLS LAST, sort_order, code`,
			d.ID)
		if err != nil {
			continue
		}
		for mRows.Next() {
			var m devMember
			if err := mRows.Scan(&m.ID, &m.Code, &m.Label, &m.ParentMemberID); err != nil {
				continue
			}
			dims[i].Members = append(dims[i].Members, m)
		}
		mRows.Close()
		if dims[i].Members == nil {
			dims[i].Members = []devMember{}
		}
	}

	// Filter hidden members — this feeds the Forms UI's dimension-member
	// picker, which (unlike grid()) had never applied
	// identity.user_access_rule at all, leaking the existence of every
	// member of every dimension to any authenticated user regardless of
	// hidden/read restrictions. Mirrors grid()'s own dimRules+cascade
	// block (handler.go ~2139-2196): a "hidden" rule, direct or cascaded
	// through the dimension hierarchy via ExpandHidden, removes the
	// member; "read" leaves it in the picker, marked, so a record's picker
	// can refuse it where the save would post into it (the server refuses
	// that save too: postingRefusal).
	// Rules resolve by lineage against the requested revision; an
	// unreadable rule set fails closed.
	dimRules, _, arErr := loadUserAccessRules(ctx, h.db, a.UserID, revisionID)
	if arErr != nil {
		jsonErr(w, fmt.Errorf("load access rules: %w", arErr), http.StatusInternalServerError)
		return
	}
	if len(dimRules) > 0 {
		edges := make([]writeguard.MemberEdge, 0, len(dims)*4)
		for _, d := range dims {
			for _, m := range d.Members {
				parentID := ""
				if m.ParentMemberID != nil {
					parentID = *m.ParentMemberID
				}
				edges = append(edges, writeguard.MemberEdge{ID: m.ID, ParentID: parentID, DimID: d.ID})
			}
		}
		writeguard.Cascade(edges, dimRules)
		for i, d := range dims {
			kept := d.Members[:0]
			for _, m := range d.Members {
				if dimRules[m.ID] != "hidden" {
					if dimRules[m.ID] == "read" {
						m.Access = "read"
					}
					kept = append(kept, m)
				}
			}
			dims[i].Members = kept
		}
	}

	// A dimension a table keeps: a member whose record the caller does not
	// see is no member to them either (a contact of an account they are
	// kept from), as the records naming it are withheld.
	if err := h.dropWithheldKeptMembers(ctx, a, dims); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	if dims == nil {
		dims = []devDimension{}
	}
	jsonOK(w, dims)
}

// formsRouter handles /api/forms/{id} and /api/forms/{id}/records
func (h *handler) formsRouter(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	path := strings.TrimPrefix(r.URL.Path, "/api/forms/")
	parts := strings.SplitN(path, "/", 2)
	formID := parts[0]
	store := crudapp.NewStore(h.db.For(ctx))

	// /api/forms/{id}/export — export this form's records as CSV or XLSX
	if len(parts) == 2 && parts[1] == "export" && r.Method == http.MethodGet {
		h.formExport(w, r, formID)
		return
	}

	// /api/forms/{id}/import — bulk-create records from an uploaded CSV or XLSX
	if len(parts) == 2 && parts[1] == "import" && r.Method == http.MethodPost {
		// A table load takes a turn of the tenant's heavy work (O040).
		turnCtx, releaseTurn, turnOK := h.heavyWork(r.Context(), w, r)
		if !turnOK {
			return
		}
		defer releaseTurn()
		h.formImport(w, r.WithContext(turnCtx), formID)
		return
	}

	// /api/forms/{id}/records/copy — copies of records with a date field moved (record_copy.go)
	if len(parts) == 2 && parts[1] == "records/copy" && r.Method == http.MethodPost {
		h.recordsCopy(w, r, formID)
		return
	}

	// /api/forms/{id}/sync — re-apply all live mappings for every record in this form
	if len(parts) == 2 && parts[1] == "sync" && r.Method == http.MethodPost {
		// A sync re-posts every record of the form, other people's
		// included, so it is for a caller who may change every record
		// (formRecordScope.changesEveryRecord: an administrator, or anyone
		// with no member of a table everyone edits kept from them): a caller
		// who reaches the form but may not change others' records gets 403,
		// anyone else the 404 a missing form gets. It was open to every
		// caller who reached the form, and a reader's sync withdrew the
		// postings their own write guard refused.
		act, err := h.resolveActor(ctx, r)
		if err != nil {
			jsonErr(w, err, http.StatusUnauthorized)
			return
		}
		scope, err := h.resolveFormRecordScope(ctx, act, formID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !scope.reach {
			jsonRecordErr(w, errRecordNotReached, "table")
			return
		}
		if !scope.changesEveryRecord() {
			jsonErr(w, fmt.Errorf("forbidden: a table's records are synced by its administrator, or by someone who may change every record of it"), http.StatusForbidden)
			return
		}

		res := h.repostTable(ctx, formID, act.UserID)
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryDataChange, EventType: auditlog.EventFormSynced,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ApplicationID: scope.appID, ResourceType: "form", ResourceID: formID,
			Metadata: map[string]string{"mappings": strconv.Itoa(res.Mappings), "records_processed": strconv.Itoa(res.Processed),
				"postings_skipped": strconv.Itoa(res.Skipped)},
		})
		jsonOK(w, postingReport(map[string]any{"mappings": res.Mappings, "records_processed": res.Processed}, res.Skipped, res.SkippedReasons))
		return
	}

	// /api/forms/{id}/records/query — the records query: a page of records
	// matching filters, a search and a sort, or totals grouped by fields.
	if len(parts) == 2 && parts[1] == "records/query" && r.Method == http.MethodPost {
		h.recordsQuery(w, r, formID)
		return
	}

	// /api/forms/{id}/records
	if len(parts) == 2 && parts[1] == "records" {
		// Records are reached through their form's application
		// (resolveFormRecordScope): anyone else gets the 404 a missing form
		// gets, and every record returned carries what this caller may do
		// to it.
		act, err := h.resolveActor(ctx, r)
		if err != nil {
			jsonErr(w, err, http.StatusUnauthorized)
			return
		}
		scope, err := h.resolveFormRecordScope(ctx, act, formID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !scope.reach {
			jsonRecordErr(w, errRecordNotReached, "table")
			return
		}
		userID := act.UserID
		if r.Method == http.MethodPost {
			var body struct {
				Data       map[string]any `json:"data"`
				Status     string         `json:"status"`
				RevisionID string         `json:"revision_id"`
				Revision   string         `json:"revision"`
				Version    string         `json:"version"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil {
				jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
				return
			}
			if body.Status == "" {
				body.Status = scope.newRecordStatus()
			}
			switch {
			case !scope.hasStatus() && body.Status != "":
				jsonErr(w, errors.New(crudapp.ErrNoStatus), http.StatusBadRequest)
				return
			case scope.hasStatus() && !crudapp.ValidRecordStatus(body.Status):
				jsonErr(w, fmt.Errorf("status must be one of draft, submitted, approved, rejected"), http.StatusBadRequest)
				return
			}
			// Anyone who reaches the table creates drafts and submissions;
			// a decided record is an administrator's.
			if scope.noAdd {
				jsonErr(w, fmt.Errorf("forbidden: %s", scope.noAddReason()), http.StatusForbidden)
				return
			}
			if !scope.createAccess().CanCreate(body.Status) {
				jsonErr(w, fmt.Errorf("forbidden: only an administrator of this application creates a record as %s", body.Status), http.StatusForbidden)
				return
			}
			if body.Data == nil {
				body.Data = map[string]any{}
			}
			if msg := crudapp.StatusInDataProblem(scope.form, body.Data, body.Status); msg != "" {
				jsonErr(w, errors.New(msg), http.StatusBadRequest)
				return
			}
			crudapp.ApplyDefaults(scope.form, body.Data, time.Now().UTC().Format("2006-01-02"))
			if code, msg, problems, err := h.checkRecordSave(ctx, scope, nil, &recordState{Status: body.Status, Data: body.Data}, true); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			} else if len(problems) > 0 {
				jsonFieldProblems(w, problems)
				return
			} else if code != 0 {
				jsonErr(w, errors.New(msg), code)
				return
			}
			// A record added under an approved or rejected record is an
			// administrator's, and sends that record back to draft.
			parentMsg, decidedParent, err := h.parentRefusal(ctx, &scope, body.Data)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			} else if parentMsg != "" {
				jsonErr(w, errors.New(parentMsg), http.StatusForbidden)
				return
			}
			// A record of a table keeping a dimension is a new member: within
			// the edition's members per dimension.
			if scope.form.KeepsDimension() {
				if cid, _ := h.customerOfDimension(ctx, scope.form.KeepsDimensionID); cid != "" && h.plans != nil {
					if err := h.plans.CheckMembers(ctx, h.db.For(ctx), cid, scope.form.KeepsDimensionID, 1); err != nil {
						h.jsonLimitErr(w, err)
						return
					}
				}
			}
			membersAdded := false
			rec, err := store.CreateRecordThen(ctx, formID, userID, body.Status, body.Data, h.records().AfterRecordCreated(userID, &membersAdded))
			if errors.Is(err, crudapp.ErrCodeTaken) {
				jsonErr(w, err, http.StatusConflict)
				return
			}
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if decidedParent != nil {
				h.reopenParents(ctx, &scope, act, body.Data)
			}
			scope.permit(rec)
			bgCtx := context.WithoutCancel(ctx)
			if membersAdded {
				h.recalcDimensionLater(bgCtx, scope.form.KeepsDimensionID, false, "") //nolint:contextcheck
			}
			appID, revisionID := scope.appID, scope.revisionID
			// Apply form-metric mappings (status-based posting rules).
			go func() { _ = h.applyFormMappings(bgCtx, rec.ID, formID, rec.Status, body.Data, userID) }()
			h.dispatchRecordCreated(ctx, appID, revisionID, formID, rec.ID, rec.Status, userID)
			h.notifyNamedPeople(ctx, scope, rec.ID, nil, body.Data, act.UserID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryDataChange, EventType: auditlog.EventFormRecordCreated,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ApplicationID: appID, ResourceType: "form_record", ResourceID: rec.ID,
				Metadata: map[string]string{"form_id": formID, "status": rec.Status},
			})
			jsonOK(w, rec)
			return
		}
		limit, after, err := recordPageParams(r)
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		records, next, err := h.visibleRecordPage(ctx, scope, store, after, limit)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if next != "" {
			w.Header().Set(nextCursorHeader, next)
		}
		if records == nil {
			jsonOK(w, []any{})
			return
		}
		if err := h.prefetchParents(ctx, &scope, records); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for _, rec := range records {
			scope.permit(rec)
		}
		jsonOK(w, records)
		return
	}

	// /api/forms/{id} — PATCH or DELETE, a builder's change to the form
	// itself: only within the caller's builder scope (requireResourceAccess).
	// dev() checks only that the caller holds a developer role somewhere, so
	// a developer of any tenant renamed, re-fielded or deleted another
	// tenant's form by id — and a delete cascades to every record of it.
	if (r.Method == http.MethodPatch || r.Method == http.MethodDelete) && !h.requireResourceAccess(w, r, "form", formID) {
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Name   string              `json:"name"`
			Label  string              `json:"label"`
			Fields []crudapp.FormField `json:"fields"`
			// Omitted, the table keeps its setting.
			OwnRecordsOnly *bool `json:"own_records_only"`
			tableSettings
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
			return
		}
		if err := crudapp.UnknownFieldOptions(rawField(raw, "fields")); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		before, err := store.GetForm(ctx, formID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// What the body leaves out the table keeps: a label change alone used
		// to answer "invalid body" for want of the name and fields (2026-11-13).
		if body.Name == "" {
			body.Name = before.Name
		}
		if body.Label == "" {
			body.Label = before.Label
		}
		if body.Fields == nil {
			body.Fields = before.Fields
		}
		if err := crudapp.ValidateFields(body.Fields); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := crudapp.CheckFieldChange(before, body.Fields); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		change, err := store.UpdateForm(ctx, formID, body.Name, body.Label, body.Fields)
		if crudapp.IsQueryError(err) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if body.OwnRecordsOnly != nil {
			if err := store.SetOwnRecordsOnly(ctx, formID, *body.OwnRecordsOnly); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		// The fields are saved: the settings apply to the table as it now is.
		if after, err := store.GetForm(ctx, formID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if code, err := h.applyTableSettings(ctx, after, body.tableSettings); err != nil {
			jsonErr(w, fmt.Errorf("the fields were saved, but %w", err), code)
			return
		}
		a, actErr := h.resolveActor(ctx, r)
		// A table that gained or lost its status field counts other records
		// in its metrics: every record is posted again.
		if change.StatusChanged && actErr == nil {
			userID := a.UserID
			bgCtx := context.WithoutCancel(ctx)
			go func() { h.repostTable(bgCtx, formID, userID) }()
		}
		if actErr == nil {
			appID, _ := h.appIDFromFormID(ctx, formID)
			meta := map[string]string{"name": body.Name}
			if change.CodesAssigned > 0 {
				meta["codes_assigned"] = strconv.Itoa(change.CodesAssigned)
			}
			if change.StatusChanged {
				meta["status_field_changed"] = "true"
			}
			if body.OwnRecordsOnly != nil {
				meta["own_records_only"] = strconv.FormatBool(*body.OwnRecordsOnly)
			}
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFormUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "form", ResourceID: formID,
				Metadata: meta,
			})
		}
		jsonOK(w, map[string]any{"status": "ok", "codes_assigned": change.CodesAssigned, "status_field_changed": change.StatusChanged})
	case http.MethodDelete:
		appID, _ := h.appIDFromFormID(ctx, formID)
		// Its postings' values in a period a workflow locks stay there.
		if msg, err := recordpost.TableDeleteRefusal(ctx, h.db.For(ctx), formID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if msg != "" {
			jsonErr(w, errors.New(msg), http.StatusConflict)
			return
		}
		posted, err := store.DeleteForm(ctx, formID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.recalcWithdrawnPostings(ctx, posted)
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFormDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "form", ResourceID: formID,
			})
		}
		jsonOK(w, map[string]string{"status": "deleted"})
	default:
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
	}
}

// recordAction handles /api/records/{recordId} (GET, PUT, DELETE).
//
// A record is reached through its form's application (reachRecord): a
// caller who does not reach it gets the 404 a missing record gets. What a
// caller who does may do is crudapp.RecordAccess's rule ("submitter +
// admins") — the same access that fills the record's "permissions" — and
// anything else is a 403. The write is conditional on the status the check
// was made against, so a record decided in the meantime is not overwritten
// (409).
//
// PUT takes either data (every field: one left out is emptied) or fields
// (only the fields named change; the others keep their values, including
// ones the caller's access withholds), and dry_run checks the change as a
// save would and writes nothing. A chat connection's PUT is also refused
// when the tenant has turned chat writes off.
func (h *handler) recordAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	recordID := strings.TrimPrefix(r.URL.Path, "/api/records/")
	store := crudapp.NewStore(h.db.For(ctx))

	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodGet:
		rec, _, _, err := h.reachRecord(ctx, act, store, recordID)
		if err != nil {
			jsonRecordErr(w, err, "record")
			return
		}
		jsonOK(w, rec)

	case http.MethodPut:
		var body struct {
			// Omitted, the record keeps its fields.
			Data map[string]any `json:"data"`
			// Fields changes only the fields it names. Not with data.
			Fields map[string]any `json:"fields"`
			// Omitted, the record keeps its status.
			Status string `json:"status"`
			// DryRun checks the change and writes nothing.
			DryRun bool `json:"dry_run"`
			// ExpectedUpdatedAt, when sent, is the record's updated_at as the
			// caller read it: a record changed since is not written over
			// (409). Omitted, the save is checked as before.
			ExpectedUpdatedAt string `json:"expected_updated_at"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		if body.Data != nil && body.Fields != nil {
			jsonErr(w, fmt.Errorf("give data (every field) or fields (only those to change), not both"), http.StatusBadRequest)
			return
		}
		rec, scope, access, err := h.reachRecord(ctx, act, store, recordID)
		if err != nil {
			jsonRecordErr(w, err, "record")
			return
		}
		var readAt *time.Time
		if body.ExpectedUpdatedAt != "" {
			t, err := time.Parse(time.RFC3339Nano, body.ExpectedUpdatedAt)
			if err != nil {
				jsonErr(w, fmt.Errorf("expected_updated_at is a time (RFC 3339), not %q", body.ExpectedUpdatedAt), http.StatusBadRequest)
				return
			}
			if !t.Equal(rec.UpdatedAt) {
				jsonErr(w, errRecordChangedSince, http.StatusConflict)
				return
			}
			readAt = &t
		}
		via, chat := delegatedWrite(ctx)
		if chat {
			if ref := h.chatWritesAllowed(ctx, scope.modelID); ref != nil {
				ref.respond(w)
				return
			}
		}
		// sent is what the caller gave for the record's fields: data whole,
		// or fields over the record's current values.
		sent, changed := body.Data, body.Data
		if body.Fields != nil {
			if msg := unknownRecordFields(scope.form, body.Fields); msg != "" {
				jsonErr(w, errors.New(msg), http.StatusBadRequest)
				return
			}
			sent = make(map[string]any, len(rec.Data)+len(body.Fields))
			maps.Copy(sent, rec.Data)
			maps.Copy(sent, body.Fields)
			changed = body.Fields
		}
		formID, oldStatus := rec.FormID, rec.Status
		newStatus := body.Status
		if newStatus == "" {
			newStatus = oldStatus
		}
		switch {
		case body.Status != "" && !scope.hasStatus():
			jsonErr(w, errors.New(crudapp.ErrNoStatus), http.StatusBadRequest)
			return
		case newStatus != "" && !crudapp.ValidRecordStatus(newStatus):
			jsonErr(w, fmt.Errorf("status must be one of draft, submitted, approved, rejected"), http.StatusBadRequest)
			return
		}
		if access.ParentDecided && !access.Admin {
			msg, _, err := h.parentRefusal(ctx, &scope, rec.Data)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			jsonErr(w, errors.New(msg), http.StatusForbidden)
			return
		}
		if !access.CanUpdate(oldStatus, newStatus) {
			if newStatus != oldStatus && rec.Permissions.Edit {
				jsonErr(w, fmt.Errorf("forbidden: you may not move this record from %s to %s", oldStatus, newStatus), http.StatusForbidden)
			} else {
				jsonErr(w, fmt.Errorf("forbidden: you may not change this record"), http.StatusForbidden)
			}
			return
		}
		if msg := crudapp.StatusInDataProblem(scope.form, changed, newStatus); msg != "" {
			jsonErr(w, errors.New(msg), http.StatusBadRequest)
			return
		}
		data := rec.Data
		if sent != nil {
			// A code the server gave and the status are not the person's to change.
			data = crudapp.KeepServerValues(scope.form, rec.Data, sent)
		}
		if code, msg, problems, err := h.checkRecordSave(ctx, scope, rec, &recordState{Status: newStatus, Data: data}, sent != nil); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if len(problems) > 0 {
			jsonFieldProblems(w, problems)
			return
		} else if code != 0 {
			jsonErr(w, errors.New(msg), code)
			return
		}
		// Moved under an approved or rejected record: the same rule.
		parentMsg, decidedParent, err := h.parentRefusal(ctx, &scope, rec.Data, data)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if parentMsg != "" {
			jsonErr(w, errors.New(parentMsg), http.StatusForbidden)
			return
		}
		if body.DryRun {
			preview := *rec
			preview.Data, preview.Status = data, newStatus
			scope.permit(&preview)
			jsonOK(w, map[string]any{"status": "valid", "record": preview})
			return
		}
		keptChanged := false
		updatedAt, err := store.UpdateRecordSince(ctx, recordID, oldStatus, readAt, newStatus, data, recordSavedHook(scope.form, recordID, rec.Data, data, act.UserID, &keptChanged))
		if errors.Is(err, crudapp.ErrRecordChanged) {
			if readAt != nil {
				jsonErr(w, errRecordChangedSince, http.StatusConflict)
				return
			}
			jsonErr(w, fmt.Errorf("the record changed since it was read; reload it and try again"), http.StatusConflict)
			return
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		userID := act.UserID
		appID, revisionID := scope.appID, scope.revisionID
		bgCtx := context.WithoutCancel(ctx)
		// A member property the record's fields fill changed: what reads it
		// is recalculated.
		if keptChanged {
			if h.groupedFieldChanged(ctx, scope.form, rec.Data, data) {
				h.recalcDimensionLater(bgCtx, scope.form.KeepsDimensionID, false, "") //nolint:contextcheck
			} else {
				// Only this record's member changed: the pass follows it,
				// from what reads the properties that changed
				// (calculation.RecalcMemberPropertiesChanged).
				h.recalcMemberPropertiesLater(bgCtx, scope.form.KeepsDimensionID, true, scope.form.MemberCode(data), //nolint:contextcheck
					changedFieldKeys(scope.form, rec.Data, data))
			}
		}
		go func() { _ = h.applyFormMappings(bgCtx, recordID, formID, newStatus, data, userID) }()
		statusChanged := newStatus != oldStatus
		payload := map[string]string{"form_id": formID, "record_id": recordID, "status": newStatus}
		// form_submit fires when the record transitions INTO submitted.
		if statusChanged && newStatus == crudapp.StatusSubmitted {
			go h.workflowStore(ctx).DispatchEventRules(bgCtx, appID, revisionID, "form_submit", formID, userID, payload)
		}
		// form_approval fires when the record transitions INTO approved.
		if statusChanged && newStatus == crudapp.StatusApproved {
			go h.workflowStore(ctx).DispatchEventRules(bgCtx, appID, revisionID, "form_approval", formID, userID, payload)
		}
		// record_updated fires for any change of the record, with the fields
		// that changed (recordpost/record_updated.go).
		h.records().DispatchRecordUpdated(ctx, appID, revisionID, formID, recordID, oldStatus, newStatus, rec.Data, data, userID, false)
		meta := map[string]string{"form_id": formID, "status": newStatus, "fields_changed": strconv.FormatBool(sent != nil)}
		if statusChanged {
			meta["previous_status"] = oldStatus
		}
		if chat {
			meta["via"] = via
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryDataChange, EventType: auditlog.EventRecordUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ApplicationID: appID, ResourceType: "form_record", ResourceID: recordID,
			Metadata: meta,
		})
		if decidedParent != nil {
			h.reopenParents(ctx, &scope, act, rec.Data, data)
		}
		h.notifyNamedPeople(ctx, scope, recordID, rec.Data, data, act.UserID)
		rec.Data, rec.Status, rec.UpdatedAt = data, newStatus, updatedAt
		scope.permit(rec)
		jsonOK(w, map[string]any{"status": "ok", "record": rec})

	case http.MethodDelete:
		rec, scope, access, err := h.reachRecord(ctx, act, store, recordID)
		if err != nil {
			jsonRecordErr(w, err, "record")
			return
		}
		res, err := h.deleteRecord(ctx, act, store, rec, scope, access, false, nil)
		switch {
		case err != nil:
			jsonRecordDeleteErr(w, err)
		case res.kept:
			jsonOK(w, map[string]any{"status": "deleted", "deleted": res.deleted, "cleared": res.cleared})
		default:
			jsonOK(w, map[string]string{"status": "deleted"})
		}

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// unknownRecordFields says which of fields' names are not fields of form,
// with the names it has ("" when all are).
func unknownRecordFields(form *crudapp.FormDef, fields map[string]any) string {
	if form == nil {
		return ""
	}
	names := make([]string, 0, len(form.Fields))
	known := make(map[string]bool, len(form.Fields))
	for _, f := range form.Fields {
		names = append(names, f.Name)
		known[f.Name] = true
	}
	var unknown []string
	for k := range fields {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return ""
	}
	slices.Sort(unknown)
	return fmt.Sprintf("%s: not a field of %s (its fields: %s)", strings.Join(unknown, ", "), form.Label, strings.Join(names, ", "))
}

// resolveUserID extracts the acting user UUID from the request.
func (h *handler) resolveUserID(r *http.Request) string {
	a, err := h.resolveActor(r.Context(), r)
	if err != nil {
		return "00000000-0000-0000-0000-000000000001"
	}
	return a.UserID
}

// ── Automation / Execution ────────────────────────────────────────────────────

func (h *handler) automationRules(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	store := h.workflowStore(ctx)

	appID, err := h.resolveDemoAppID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve app")
		return
	}
	revisionID, revErr := h.resolveAppRevisionID(ctx, r, appID)
	if rejectForeignRevision(w, revErr) {
		return
	} else if revErr != nil {
		jsonErr(w, revErr, http.StatusInternalServerError)
		return
	}

	if r.Method == http.MethodPost {
		var body struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			// Enabled: false makes the rule switched off; left out, on.
			Enabled             *bool  `json:"enabled"`
			TriggerType         string `json:"trigger_type"`
			WorkflowName        string `json:"workflow_name"`
			WorkflowDefID       string `json:"workflow_def_id"`
			SourceFormID        string `json:"source_form_id"`
			SourceGridID        string `json:"source_grid_id"`
			SourceIntegrationID string `json:"source_integration_id"`
			CronExpr            string `json:"cron_expr"`
			Timezone            string `json:"timezone"`
			MisfirePolicy       string `json:"misfire_policy"`
			MaxRetries          int    `json:"max_retries"`
			RetryBackoffSeconds int    `json:"retry_backoff_seconds"`
			FiresOnImport       *bool  `json:"fires_on_import"`
			// WatchFields: a record_updated rule's fields (migration 199).
			WatchFields *[]string `json:"watch_fields"`
			// Action: "workflow" (default), "forecast" with Forecast's
			// settings (forecast_auto.go) or "optimise" with
			// Optimisation's (optimisation_auto.go).
			Action       string          `json:"action"`
			Forecast     json.RawMessage `json:"forecast"`
			Optimisation json.RawMessage `json:"optimisation"`
			Advisor      json.RawMessage `json:"advisor"`
			// TriggerConfig: a kpi_threshold's or workflow_event's settings
			// (trigger_checks.go).
			TriggerConfig json.RawMessage `json:"trigger_config"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		if body.TriggerType == "" {
			body.TriggerType = "manual"
		}
		triggerConfig, err := h.checkTriggerConfig(ctx, revisionID, body.TriggerType, body.TriggerConfig)
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		if body.Action == workflow.RuleActionAdvisor {
			if _, err := h.checkAdvisorRuleSettings(ctx, appID, body.Advisor); err != nil {
				writeStatusErr(w, err)
				return
			}
		}
		if body.Action == "" {
			body.Action = "workflow"
		}
		if body.Action == workflow.RuleActionForecast || body.Action == workflow.RuleActionOptimise {
			if msg := forecastRuleRefusal(body.TriggerType); msg != "" {
				jsonErr(w, errors.New(msg), http.StatusBadRequest)
				return
			}
		}
		if body.Action == workflow.RuleActionForecast {
			if _, _, err := h.checkForecastDef(ctx, appID, revisionID, body.Forecast); err != nil {
				writeStatusErr(w, err)
				return
			}
		}
		if body.Action == workflow.RuleActionOptimise {
			if _, _, err := h.checkOptimisationDef(ctx, appID, revisionID, body.Optimisation); err != nil {
				writeStatusErr(w, err)
				return
			}
		}
		var sched *workflow.ScheduleConfig
		if body.TriggerType == "schedule" {
			sched = &workflow.ScheduleConfig{
				CronExpr:            body.CronExpr,
				Timezone:            body.Timezone,
				MisfirePolicy:       body.MisfirePolicy,
				MaxRetries:          body.MaxRetries,
				RetryBackoffSeconds: body.RetryBackoffSeconds,
			}
		}
		if body.WatchFields != nil {
			if msg := h.watchFieldsRefusal(ctx, body.TriggerType, body.SourceFormID, *body.WatchFields); msg != "" {
				jsonErr(w, fmt.Errorf("%s", msg), http.StatusBadRequest)
				return
			}
		}
		rule, err := store.CreateAutomationRuleScoped(ctx, appID, revisionID, body.Name, body.Description, body.TriggerType, body.WorkflowName, body.WorkflowDefID, body.SourceFormID, body.SourceGridID, body.SourceIntegrationID, sched)
		if err != nil {
			jsonErr(w, err, ruleErrStatus(err))
			return
		}
		if body.FiresOnImport != nil {
			if err := store.SetRuleFiresOnImport(ctx, rule.ID, *body.FiresOnImport); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			rule.FiresOnImport = *body.FiresOnImport
		}
		if body.WatchFields != nil {
			if err := store.SetRuleWatchFields(ctx, rule.ID, *body.WatchFields); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			rule.WatchFields = *body.WatchFields
		}
		settings := body.Forecast
		switch body.Action {
		case workflow.RuleActionOptimise:
			settings = body.Optimisation
		case workflow.RuleActionAdvisor:
			settings = body.Advisor
		}
		if err := store.SetRuleAction(ctx, rule.ID, body.Action, settings); err != nil {
			jsonErr(w, err, ruleErrStatus(err))
			return
		}
		if triggerConfig != nil {
			if err := store.SetRuleTrigger(ctx, rule.ID, triggerConfig); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			rule.TriggerConfig = triggerConfig
		}
		rule.Action, rule.Forecast, rule.Optimisation, rule.Advisor = body.Action, nil, nil, nil
		switch body.Action {
		case workflow.RuleActionForecast:
			rule.Forecast = body.Forecast
		case workflow.RuleActionOptimise:
			rule.Optimisation = body.Optimisation
		case workflow.RuleActionAdvisor:
			rule.Advisor = body.Advisor
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			if err := store.SetRuleSavedBy(ctx, rule.ID, a.UserID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			rule.SavedBy = a.UserID
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventAutomationRuleCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: rule.ApplicationID, ResourceType: "automation_rule", ResourceID: rule.ID, RevisionID: rule.RevisionID,
				Metadata: map[string]string{"name": body.Name, "trigger_type": body.TriggerType},
			})
		}
		// A rule made switched off (scripts send "enabled": false, which
		// was dropped without a word, and the rule ran).
		if body.Enabled != nil && !*body.Enabled {
			if _, err := h.db.For(ctx).Exec(ctx, `UPDATE workflow.automation_rule SET enabled = false WHERE id = $1::uuid`, rule.ID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			rule.Enabled = false
		}
		jsonOK(w, rule)
		return
	}

	rules, err := store.ListAutomationRules(ctx, appID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// may_run: whether the caller may run it by hand — a rule that starts a
	// workflow is the trigger endpoint's two refusals (an approver's, and
	// the workflow's start roles) — so a dashboard button shows only to
	// someone it works for.
	type servedRule struct {
		*workflow.AutomationRule
		MayRun bool `json:"may_run"`
	}
	act, _ := h.resolveActor(ctx, r)
	out := make([]servedRule, 0, len(rules))
	for _, rule := range rules {
		may := true
		if act != nil {
			if onlyApprover(act) && !h.ruleApproverMayStart(ctx, rule.ID) {
				may = false
			} else if defID := h.ruleWorkflowDefID(ctx, rule.ID); defID != "" {
				if reason, rErr := store.StartRefusal(ctx, defID, act.UserID); rErr != nil || reason != "" {
					may = false
				}
			}
		}
		out = append(out, servedRule{rule, may})
	}
	jsonOK(w, out)
}

func (h *handler) automationTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	ruleID := strings.TrimPrefix(r.URL.Path, "/api/automation/trigger/")
	store := h.workflowStore(ctx)

	// Ownership guard: this route is deliberately "any" (AutomationButtonWidget
	// puts a real user-facing "run this automation" button on
	// dashboards — a role gate would break that), so it can't rely on
	// dev()/ba() the way rule management now does. Without this, any
	// authenticated caller could fire ANY tenant's rule by guessing its
	// UUID. Reuses actorCanAccessApp, same as automationRuleAction.
	// Deliberately does NOT restrict by trigger_type — real dashboard data
	// has manual-trigger buttons wired to non-"manual"-type rules (e.g.
	// form_submit) as an intentional "manual override" pattern, and
	// store.TriggerRule is also called internally for real event dispatch
	// (internal/workflow/store.go's DispatchEventRules), so any
	// restriction belongs here at the HTTP layer only, and only on
	// ownership, not trigger_type.
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// Same separation of duties as POST /api/workflow/instances: a caller who
	// is ONLY an approver does not start approval workflows, whichever door
	// they use — this one was left open (found by the 2026-09-13 scenario
	// run) — unless the rule's workflow lets its approver start it. Holding
	// business_user (an admin who is also a user), developer or an
	// admin role alongside lifts it, as it does there.
	if onlyApprover(act) && !h.ruleApproverMayStart(ctx, ruleID) {
		jsonErr(w, errApproverStarts, http.StatusForbidden)
		return
	}
	if defID := h.ruleWorkflowDefID(ctx, ruleID); defID != "" && h.refuseNonStarter(ctx, w, act, defID) {
		return
	}
	var ruleAppID string
	if err := h.db.QueryRow(ctx,
		`SELECT application_id::text FROM workflow.automation_rule WHERE id=$1::uuid`, ruleID,
	).Scan(&ruleAppID); err != nil {
		jsonErr(w, fmt.Errorf("automation rule not found"), http.StatusNotFound)
		return
	}
	if canAccess, caErr := h.actorCanAccessApp(ctx, act, ruleAppID); caErr != nil {
		jsonErr(w, caErr, http.StatusInternalServerError)
		return
	} else if !canAccess {
		jsonErr(w, fmt.Errorf("forbidden: automation rule is outside your access scope"), http.StatusForbidden)
		return
	}
	// A rule of a revision being built is its builders' to fire
	// (revision_access.go).
	var ruleRevision string
	_ = h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text,'') FROM workflow.automation_rule WHERE id=$1::uuid`, ruleID).Scan(&ruleRevision)
	if ruleRevision != "" && !h.revisionOpen(ctx, act, h.revisionModel(ctx, ruleRevision), ruleRevision) {
		jsonErr(w, fmt.Errorf("automation rule not found"), http.StatusNotFound)
		return
	}
	userID := act.UserID

	var body struct {
		Payload map[string]string `json:"payload"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Payload == nil {
		body.Payload = map[string]string{}
	}

	exec, err := store.TriggerRuleByHand(ctx, ruleID, userID, body.Payload)
	if err != nil {
		var se *statusError
		var unavailable errServiceUnavailable
		switch {
		case errors.As(err, &unavailable):
			h.answerEnqueued(w, r, nil, err) // a forecast rule, and the engine is not running
		case errors.As(err, &se):
			writeStatusErr(w, err) // a forecast rule's refusal (forecast_auto.go)
		case errors.Is(err, workflow.ErrWorkflowNotPublished):
			jsonErr(w, err, http.StatusBadRequest)
		case errors.Is(err, workflow.ErrNoRACIScope):
			jsonErr(w, err, http.StatusForbidden)
		case errors.Is(err, workflow.ErrHiddenScope), errors.Is(err, workflow.ErrReadOnlyScope):
			jsonErr(w, err, http.StatusForbidden)
		case errors.Is(err, workflow.ErrDuplicateInstance):
			jsonErr(w, err, http.StatusConflict)
		default:
			jsonErr(w, err, http.StatusInternalServerError)
		}
		return
	}
	var revisionID string
	_ = h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text,'') FROM workflow.automation_rule WHERE id=$1::uuid`, ruleID).Scan(&revisionID)
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventAutomationRuleTriggeredManually,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ApplicationID: ruleAppID, ResourceType: "automation_rule", ResourceID: ruleID, RevisionID: revisionID,
	})
	jsonOK(w, exec)
}

func (h *handler) automationExecutions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	store := h.workflowStore(ctx)

	appID, err := h.resolveDemoAppID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve app")
		return
	}

	execs, err := store.ListExecutions(ctx, appID, 50)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if execs == nil {
		jsonOK(w, []any{})
		return
	}
	jsonOK(w, execs)
}

// ── /api/developer/metrics/{id} ───────────────────────────────────────────────

func (h *handler) developerMetricAction(w http.ResponseWriter, r *http.Request) {
	metricID := strings.TrimPrefix(r.URL.Path, "/api/developer/metrics/")
	if metricID == "" {
		jsonErr(w, fmt.Errorf("metric id required"), http.StatusBadRequest)
		return
	}
	ctx := r.Context()

	if !h.requireResourceAccess(w, r, "metric", metricID) {
		return
	}

	switch r.Method {
	case http.MethodPatch:
		// A partial update: an omitted field keeps the stored value (a body
		// carrying only the formula once overwrote the name with "" and
		// reset every other setting — a 500 on the revision's second such
		// PATCH). A field sent empty takes its default, as before.
		var patch struct {
			Name                   *string `json:"name"`
			Formula                *string `json:"formula"`
			AggRule                *string `json:"agg_rule"`
			AggNumeratorMetricID   *string `json:"agg_numerator_metric_id"`
			AggDenominatorMetricID *string `json:"agg_denominator_metric_id"`
			Format                 *string `json:"format"`
			FormatDecimals         *int    `json:"format_decimals"`
			FormatCurrency         *string `json:"format_currency"`
			TimeSummary            *string `json:"time_summary"`
			// PicklistDimensionID: the dimension (id or name) a pick-list's
			// cells hold members of; "" clears it.
			PicklistDimensionID *string `json:"picklist_dimension_id"`
			// PicklistAllowParents: omitted keeps it.
			PicklistAllowParents *bool `json:"picklist_allow_parents"`
			// BlankAsZero: an input's blank reads as 0 (migration 227);
			// omitted keeps it, and a calculated metric holds none.
			BlankAsZero *bool `json:"blank_as_zero"`
			// Omitted leaves the metric's tags as they are.
			Tags *[]string `json:"tags"`
			// Omitted leaves the label; "" clears it back to the label
			// derived from the name.
			Label *string `json:"label"`
			// Omitted leaves the highlight rules; [] removes them.
			HighlightRules *json.RawMessage `json:"highlight_rules"`
			// Omitted leaves the closed rules; [] removes them.
			ClosedWhen *json.RawMessage `json:"closed_when"`
			// InputRules: the values its cells accept
			// (metricformula.InputRules); omitted leaves them, {} removes
			// them.
			InputRules *json.RawMessage `json:"input_rules"`
			// DimensionRules: its own total rules by dimension (migration
			// 174); omitted leaves them, {} removes them.
			DimensionRules *json.RawMessage `json:"dimension_rules"`
			// RowStyle "total" draws the metric's row as a total; ""
			// as any row; omitted leaves it.
			RowStyle *string `json:"row_style"`
			// ApprovalWatch: whether approvals keep its figures
			// (migration 189); omitted leaves it.
			ApprovalWatch *bool `json:"approval_watch"`
			// IsInput switches the metric between input and calculated
			// (modeledit.SwitchMetricKind); omitted keeps it. Becoming
			// calculated takes a formula, and DropValues for an input that
			// holds values. A text input changing format converts its notes
			// (modeledit.ConvertTextNotes); DropValues clears the ones that
			// do not convert.
			IsInput    *bool `json:"is_input"`
			DropValues bool  `json:"drop_values"`
		}
		if err := h.decodeKnownFields(r, &patch); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		// Resolve model for dependency lookup and formula validation, and the
		// stored settings an omitted field keeps.
		var modelID, metricRevisionID, metricAppID, storedName string
		var metricIsInput bool
		var body struct {
			Name, Formula, AggRule, AggNumeratorMetricID, AggDenominatorMetricID string
			Format, FormatCurrency, TimeSummary                                  string
			FormatDecimals                                                       int
			Tags                                                                 *[]string
			PicklistDimensionID                                                  string
		}
		if err := h.db.QueryRow(ctx, `
			SELECT md.model_id::text, COALESCE(md.revision_id::text,''), COALESCE(m.application_id::text,''), md.is_input, md.name,
			       COALESCE(md.formula,''), COALESCE(md.agg_rule,''), COALESCE(md.agg_numerator_metric_id::text,''),
			       COALESCE(md.agg_denominator_metric_id::text,''), COALESCE(md.format,''), COALESCE(md.format_decimals,0),
			       COALESCE(md.format_currency,''), COALESCE(md.time_summary,''), COALESCE(md.picklist_dimension_id::text,'')
			FROM model.metric_def md JOIN core.model m ON m.id = md.model_id
			WHERE md.id = $1::uuid`, metricID,
		).Scan(&modelID, &metricRevisionID, &metricAppID, &metricIsInput, &storedName,
			&body.Formula, &body.AggRule, &body.AggNumeratorMetricID, &body.AggDenominatorMetricID,
			&body.Format, &body.FormatDecimals, &body.FormatCurrency, &body.TimeSummary, &body.PicklistDimensionID); err != nil {
			jsonErr(w, fmt.Errorf("metric not found"), http.StatusNotFound)
			return
		}
		storedFormat, storedIsInput, storedPicklist := body.Format, metricIsInput, body.PicklistDimensionID
		body.Name = storedName
		if patch.Name != nil && *patch.Name != "" {
			body.Name = *patch.Name
			if err := metricformula.CheckRenameFreeOfOtherKind(ctx, h.db.For(ctx), metricID, body.Name, "metric"); err != nil {
				nameKindErr(w, err)
				return
			}
			if body.Name != storedName {
				if err := metricformula.ValidMetricName(body.Name); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
		}
		for _, f := range []struct{ dst, src *string }{
			{&body.Formula, patch.Formula}, {&body.AggRule, patch.AggRule},
			{&body.AggNumeratorMetricID, patch.AggNumeratorMetricID}, {&body.AggDenominatorMetricID, patch.AggDenominatorMetricID},
			{&body.Format, patch.Format}, {&body.FormatCurrency, patch.FormatCurrency}, {&body.TimeSummary, patch.TimeSummary},
		} {
			if f.src != nil {
				*f.dst = *f.src
			}
		}
		if patch.Format != nil {
			if err := metricformula.ValidMetricFormat(*patch.Format); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if patch.FormatDecimals != nil {
			body.FormatDecimals = *patch.FormatDecimals
		}
		body.Tags = patch.Tags
		// Only a sent formula is validated and rewrites the dependency
		// edges; an omitted one is left exactly as stored.
		formulaSent := patch.Formula != nil && *patch.Formula != ""
		switchKind := patch.IsInput != nil && *patch.IsInput != metricIsInput
		if switchKind {
			if *patch.IsInput {
				if formulaSent {
					jsonErr(w, fmt.Errorf("an input metric has no formula — send is_input true without one"), http.StatusBadRequest)
					return
				}
				body.Formula = ""
				if patch.AggRule == nil && (body.AggRule == string(rollup.AggFormula) || body.AggRule == string(rollup.AggRate)) {
					body.AggRule = "sum" // an input's total adds up; say otherwise with agg_rule
				}
			} else if !formulaSent {
				jsonErr(w, fmt.Errorf("a calculated metric needs a formula — send it with is_input false"), http.StatusBadRequest)
				return
			}
			metricIsInput = *patch.IsInput
		}
		var highlights json.RawMessage  // set when the request sends highlight_rules
		var closedRules json.RawMessage // set when the request sends closed_when
		if patch.ClosedWhen != nil {
			var cErr error
			if closedRules, cErr = metricformula.CheckClosedRules(ctx, h.db.For(ctx), modelID, metricRevisionID, metricID, *patch.ClosedWhen); cErr != nil {
				jsonErr(w, cErr, http.StatusBadRequest)
				return
			}
			if string(closedRules) != "[]" && !metricIsInput {
				jsonErr(w, fmt.Errorf("closed_when is for input metrics: a calculated metric takes no input anyway"), http.StatusBadRequest)
				return
			}
		}
		{
			// A pick-list keeps its dimension unless the request changes it;
			// leaving the format drops it. Becoming one takes the pick-list's
			// own aggregation and time summary unless the request sets them.
			format := body.Format
			if format == "" {
				format = "number"
			}
			if patch.PicklistDimensionID != nil {
				body.PicklistDimensionID = *patch.PicklistDimensionID
			} else if format != metricformula.FormatPicklist {
				body.PicklistDimensionID = ""
			}
			agg, ts := body.AggRule, body.TimeSummary
			// A text input's notes have no total: an old one's stored rule
			// gives way unless the request sets one.
			if format == metricformula.FormatText && metricIsInput {
				if patch.AggRule == nil {
					agg = ""
				}
				if patch.TimeSummary == nil {
					ts = ""
				}
			}
			if format == metricformula.FormatPicklist || (format == metricformula.FormatText && !metricIsInput) {
				// A pick-list's and a calculated text's totals are none or formula.
				if patch.AggRule == nil && agg != string(rollup.AggNone) && agg != string(rollup.AggFormula) {
					agg = ""
				}
				if patch.TimeSummary == nil {
					ts = ""
				}
			}
			pl, err := metricformula.ResolvePicklist(ctx, h.db.For(ctx), modelID, metricRevisionID, format,
				body.PicklistDimensionID, agg, ts, metricIsInput, body.Formula)
			if err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			body.PicklistDimensionID, body.AggRule, body.TimeSummary = pl.DimensionID, pl.AggRule, pl.TimeSummary
			if patch.HighlightRules != nil {
				var hErr error
				if highlights, hErr = metricformula.CheckHighlightRules(ctx, h.db.For(ctx), modelID, metricRevisionID, body.Name, *patch.HighlightRules); hErr != nil {
					jsonErr(w, hErr, http.StatusBadRequest)
					return
				}
			}
		}
		// Input rules are checked against the metric as it is saved; rules
		// left on one that no longer takes a number in its cells (now
		// calculated, text, a pick-list…) are dropped unless the request
		// sends them, and then refused.
		var inputRules json.RawMessage
		if patch.InputRules != nil {
			var iErr error
			if inputRules, iErr = metricformula.CheckInputRules(*patch.InputRules, metricIsInput, body.Format); iErr != nil {
				jsonErr(w, iErr, http.StatusBadRequest)
				return
			}
		} else if !metricIsInput || !slices.Contains(metricformula.InputRuleFormats, body.Format) {
			inputRules = json.RawMessage("{}")
		}
		var dimensionRules map[string]string // set when the request sends dimension_rules
		if patch.DimensionRules != nil {
			var dErr error
			if dimensionRules, dErr = metricformula.CheckMetricDimensionRules(ctx, h.db.For(ctx), modelID, metricRevisionID, *patch.DimensionRules); dErr != nil {
				jsonErr(w, dErr, http.StatusBadRequest)
				return
			}
		}
		if body.AggRule == "" {
			body.AggRule = "sum"
		}
		if body.AggRule != string(rollup.AggRate) {
			// Operands belong to a ratio only: moving off it drops them
			// unless the request sets them.
			if patch.AggNumeratorMetricID == nil {
				body.AggNumeratorMetricID = ""
			}
			if patch.AggDenominatorMetricID == nil {
				body.AggDenominatorMetricID = ""
			}
		}
		if body.TimeSummary == "" {
			body.TimeSummary = "sum"
		}
		if !timedim.ValidTimeSummary(body.TimeSummary) {
			jsonErr(w, fmt.Errorf("time_summary must be one of %s", strings.Join(timedim.TimeSummaries, ", ")), http.StatusBadRequest)
			return
		}
		if body.Format == "" {
			body.Format = "number"
		}
		if body.FormatCurrency == "" {
			body.FormatCurrency = "$"
		}
		var formulaPtr *string
		if body.Formula != "" {
			formulaPtr = &body.Formula
		}
		// is_input is the stored row's, or the one the request switches to
		// (is_input): that decides whether 'formula' is a legal rule here.
		if err := metricformula.ValidateAggRule(body.AggRule, metricIsInput, body.AggNumeratorMetricID, body.AggDenominatorMetricID, metricID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := metricformula.ValidateAggOperands(ctx, h.db.For(ctx), body.AggRule, modelID, metricRevisionID, body.AggNumeratorMetricID, body.AggDenominatorMetricID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		// Same shared validation as create, with MetricID set so self-reference
		// and cycles are caught here too — the scheduler would otherwise only
		// discover a cycle at calculation time.
		var formulaEdges []metricformula.Edge
		if formulaSent {
			// A body carrying only the formula keeps the stored name, which
			// the validation messages name.
			validateName := body.Name
			if validateName == "" {
				validateName = storedName
			}
			res, vErr := metricformula.Validate(ctx, h.db.For(ctx), metricformula.Request{
				ModelID: modelID, RevisionID: metricRevisionID, MetricID: metricID,
				Name: validateName, Formula: body.Formula,
				Text: body.Format == metricformula.FormatText && !metricIsInput,
			})
			if vErr != nil {
				var invalid *metricformula.ValidationError
				if errors.As(vErr, &invalid) {
					jsonErr(w, vErr, http.StatusBadRequest)
				} else {
					jsonErr(w, vErr, http.StatusInternalServerError)
				}
				return
			}
			formulaEdges = res.Edges
		}

		// Metric row and dependency graph move together, so a failed edge
		// write can't leave the metric claiming a formula the graph doesn't
		// reflect.
		tx, txErr := h.db.Begin(ctx)
		if txErr != nil {
			jsonErr(w, txErr, http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck

		if patch.Label != nil {
			if _, err := tx.Exec(ctx, `UPDATE model.metric_def SET label=NULLIF(btrim($2),'') WHERE id=$1::uuid`, metricID, *patch.Label); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if highlights != nil {
			if _, err := tx.Exec(ctx, `UPDATE model.metric_def SET highlight_rules=$2::jsonb WHERE id=$1::uuid`, metricID, string(highlights)); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if closedRules != nil {
			if _, err := tx.Exec(ctx, `UPDATE model.metric_def SET closed_when=$2::jsonb WHERE id=$1::uuid`, metricID, string(closedRules)); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if inputRules != nil {
			if _, err := tx.Exec(ctx, `UPDATE model.metric_def SET input_rules=$2::jsonb WHERE id=$1::uuid AND input_rules IS DISTINCT FROM $2::jsonb`, metricID, string(inputRules)); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if dimensionRules != nil {
			if err := metricformula.SetMetricDimensionRules(ctx, tx, metricID, dimensionRules); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if patch.RowStyle != nil {
			style, err := metricformula.RowStyle(*patch.RowStyle)
			if err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			if _, err := tx.Exec(ctx, `UPDATE model.metric_def SET row_style=$2 WHERE id=$1::uuid`, metricID, style); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if patch.ApprovalWatch != nil {
			if _, err := tx.Exec(ctx, `UPDATE model.metric_def SET approval_watch=$2 WHERE id=$1::uuid`, metricID, *patch.ApprovalWatch); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if switchKind {
			if err := modeledit.SwitchMetricKind(ctx, tx, metricID, metricIsInput, patch.DropValues); err != nil {
				if errors.Is(err, modeledit.ErrMetricHoldsValues) {
					jsonErr(w, err, http.StatusConflict)
				} else {
					jsonErr(w, err, http.StatusInternalServerError)
				}
				return
			}
		}
		// A text input moving to another format takes its notes with it,
		// converted, or refuses (409) while some do not convert.
		if storedIsInput && metricIsInput && storedFormat == metricformula.FormatText && body.Format != metricformula.FormatText {
			var actorID string
			if a, e := h.resolveActor(ctx, r); e == nil {
				actorID = a.UserID
			}
			if err := modeledit.ConvertTextNotes(ctx, tx, metricID, body.Format, body.PicklistDimensionID, actorID, patch.DropValues); err != nil {
				var notes *modeledit.NotesDoNotConvertError
				if errors.As(err, &notes) {
					jsonErr(w, err, http.StatusConflict)
				} else {
					jsonErr(w, err, http.StatusInternalServerError)
				}
				return
			}
		}
		// And an input becoming text takes its values with it, as notes.
		if storedIsInput && metricIsInput && storedFormat != metricformula.FormatText && body.Format == metricformula.FormatText {
			var actorID string
			if a, e := h.resolveActor(ctx, r); e == nil {
				actorID = a.UserID
			}
			if err := modeledit.ConvertValuesToNotes(ctx, tx, metricID, storedFormat, storedPicklist, actorID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE model.metric_def
			SET name=$2, formula=$3, agg_rule=$4, format=$5, format_decimals=$6, format_currency=$7,
			    agg_numerator_metric_id=NULLIF($8,'')::uuid, agg_denominator_metric_id=NULLIF($9,'')::uuid,
			    time_summary=$10, tags=COALESCE($11, tags), picklist_dimension_id=NULLIF($12,'')::uuid,
			    picklist_allow_parents = CASE WHEN NULLIF($12,'') IS NULL THEN false ELSE COALESCE($13, picklist_allow_parents) END,
			    is_input=$14,
			    blank_as_zero = CASE WHEN $14 THEN COALESCE($15, blank_as_zero) ELSE false END
			WHERE id=$1::uuid`,
			metricID, body.Name, formulaPtr, body.AggRule, body.Format, body.FormatDecimals, body.FormatCurrency,
			body.AggNumeratorMetricID, body.AggDenominatorMetricID, body.TimeSummary, optionalTags(body.Tags), body.PicklistDimensionID,
			patch.PicklistAllowParents, metricIsInput, patch.BlankAsZero); err != nil {
			if metricformula.IsUniqueViolation(err) {
				jsonErr(w, metricformula.MetricNameTaken(err, body.Name), http.StatusConflict)
				return
			}
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// A rename carries into the highlight rules, closed rules and data
		// exports naming the metric, in the same transaction.
		if body.Name != storedName {
			if _, err := metricformula.RenameMetricInRules(ctx, tx, metricID, storedName, body.Name); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if formulaSent {
			if err := metricformula.WriteDependencies(ctx, tx, metricID, formulaEdges); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		// A rename carries into the formulas and workflow conditions naming
		// the metric, in the same transaction.
		if body.Name != storedName {
			if _, err := metricformula.RenameMetricInFormulas(ctx, tx, metricID, storedName, body.Name); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}

		// Recalculate the metric's own revision: a metric belongs to one
		// revision, so the edit cannot change another one, and recalculating
		// every revision with data touched approved revisions and answered an
		// entry per revision (2026-11-09). A legacy metric with no revision
		// keeps the model-wide pass. Every input of that scope is a seed so
		// each calculated metric is derived again.
		inputRows, _ := h.db.Query(ctx,
			`SELECT id::text FROM model.metric_def WHERE model_id=$1::uuid AND is_input=true
			   AND ($2 = '' OR revision_id = NULLIF($2,'')::uuid OR revision_id IS NULL)`, modelID, metricRevisionID)
		var inputIDs []string
		for inputRows.Next() {
			var id string
			_ = inputRows.Scan(&id)
			inputIDs = append(inputIDs, id)
		}
		inputRows.Close()

		revIDs := h.metricRecalcRevisions(ctx, modelID, metricRevisionID)
		// A change that moves no value — tags, the label, highlight rules,
		// the row style — saves without recalculating the model: each tag a
		// developer gave a metric recalculated all of it (2026-11-08).
		if patch.Name == nil && patch.Formula == nil && patch.AggRule == nil && patch.AggNumeratorMetricID == nil &&
			patch.AggDenominatorMetricID == nil && patch.Format == nil && patch.FormatDecimals == nil &&
			patch.FormatCurrency == nil && patch.TimeSummary == nil && patch.PicklistDimensionID == nil &&
			patch.PicklistAllowParents == nil && patch.ClosedWhen == nil && patch.IsInput == nil && !patch.DropValues &&
			patch.DimensionRules == nil {
			revIDs = nil
		}

		calcStore := calculation.NewStore(h.db.For(ctx))
		sched := calculation.NewScheduler(h.log, calcStore)
		type recalcResult struct {
			RevisionID string   `json:"revision_id"`
			Metric     string   `json:"metric"`
			Value      *float64 `json:"value"`
		}
		var results []recalcResult
		var mName string
		_ = h.db.QueryRow(ctx, `SELECT name FROM model.metric_def WHERE id=$1::uuid`, metricID).Scan(&mName)
		for _, rid := range revIDs {
			if len(inputIDs) > 0 {
				_ = sched.RecalcAffected(ctx, modelID, rid, inputIDs)
			}
			// Read the just-updated metric's new aggregate value
			var val *float64
			_ = h.db.QueryRow(ctx, `
				SELECT value::float8 FROM runtime.calc_result
				WHERE model_id=$1::uuid AND revision_id=$2::uuid AND metric_id=$3::uuid
				  AND dim_members='{}'
				ORDER BY calc_at DESC LIMIT 1
			`, modelID, rid, metricID).Scan(&val)
			results = append(results, recalcResult{
				RevisionID: rid,
				Metric:     mName,
				Value:      val,
			})
		}

		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventMetricUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: metricAppID, ResourceType: "metric", ResourceID: metricID, RevisionID: metricRevisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, map[string]any{"status": "ok", "recalc": results,
			"warnings": h.saveWarnings(ctx, modelID, metricRevisionID, "metric", metricID)})

	case http.MethodDelete:
		var modelID, metricRevisionID, metricAppID string
		_ = h.db.QueryRow(ctx, `
			SELECT md.model_id::text, COALESCE(md.revision_id::text,''), COALESCE(m.application_id::text,'')
			FROM model.metric_def md JOIN core.model m ON m.id = md.model_id
			WHERE md.id=$1::uuid`, metricID).Scan(&modelID, &metricRevisionID, &metricAppID)

		// ?with=<id>,<id>: metrics deleted together with this one — metrics
		// that read each other go in one delete, refused only while a metric
		// outside them reads one (2026-11-11: nine stray copies in a LAG
		// cycle each refused while another of them read it).
		together := []string{metricID}
		for _, id := range strings.Split(r.URL.Query().Get("with"), ",") {
			if id = strings.TrimSpace(id); id != "" && id != metricID {
				var sameModel bool
				_ = h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.metric_def WHERE id::text=$1 AND model_id::text=$2 AND COALESCE(revision_id::text,'')=$3)`,
					id, modelID, metricRevisionID).Scan(&sameModel)
				if !sameModel {
					jsonErr(w, fmt.Errorf("with: %s is no metric of this metric's model and revision", id), http.StatusBadRequest)
					return
				}
				together = append(together, id)
			}
		}

		// Refused while another metric reads it — its formula, or its Rate
		// total's operands — (409 names them), as a property, dimension or
		// member delete is refused: those metrics would fail at every cell
		// and keep serving their last values.
		if err := metricformula.CheckMetricsNotInUse(ctx, h.db.For(ctx), together); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			if metricformula.IsValidationError(err) {
				jsonErr(w, err, http.StatusConflict)
				return
			}
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}

		// Capture the full transitive-dependent set BEFORE deleting: the
		// DELETE cascades away every model.calc_dependency row pointing at
		// this metric, so once it's gone, RecalcAffected's own graph walk
		// can no longer discover these dependents from any input at all —
		// they'd stay silently frozen at their stale pre-deletion value
		// forever instead of surfacing a #NAME? error. RecalcSpecific below
		// force-recomputes exactly this captured set regardless of the
		// (now-severed) graph. After CheckMetricNotInUse no formula reads the
		// metric, so this set is normally empty; it still catches an edge an
		// unguarded path left behind.
		var dependentIDs []string
		if depRows, depErr := h.db.Query(ctx, `
			WITH RECURSIVE deps AS (
				SELECT metric_id FROM model.calc_dependency WHERE depends_on_metric_id = ANY($1::uuid[])
				UNION
				SELECT cd.metric_id FROM model.calc_dependency cd JOIN deps d ON cd.depends_on_metric_id = d.metric_id
			)
			SELECT metric_id::text FROM deps WHERE NOT (metric_id::text = ANY($1))`, together); depErr == nil {
			for depRows.Next() {
				var id string
				if depRows.Scan(&id) == nil {
					dependentIDs = append(dependentIDs, id)
				}
			}
			depRows.Close()
		}

		for _, id := range together {
			h.dropWidgetsReferencing(ctx, id)
		}
		if err := h.deleteAndRemeasure(ctx, h.customerOfModel(ctx, modelID), `DELETE FROM model.metric_def WHERE id = ANY($1::uuid[])`, together); err != nil {
			jsonErr(w, err, deleteStatus(err))
			return
		}
		if modelID != "" && len(dependentIDs) > 0 {
			revIDs := h.metricRecalcRevisions(ctx, modelID, metricRevisionID)
			calcStore := calculation.NewStore(h.db.For(ctx))
			sched := calculation.NewScheduler(h.log, calcStore)
			for _, rid := range revIDs {
				if err := sched.RecalcSpecific(ctx, modelID, rid, dependentIDs); err != nil {
					h.log.Warn().Err(err).Str("model", modelID).Str("revision", rid).
						Msg("recalc dependents after metric deletion failed")
				}
			}
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			for _, id := range together {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryModelChange, EventType: auditlog.EventMetricDeleted,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ApplicationID: metricAppID, ResourceType: "metric", ResourceID: id, RevisionID: metricRevisionID,
				})
			}
		}
		jsonOK(w, map[string]string{"status": "deleted"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// dimensionScope resolves the model_id/revision_id/application_id a
// dimension (or one of its members/properties) belongs to, for audit
// logging call sites in developerDimensionAction below.
func (h *handler) dimensionScope(ctx context.Context, dimID string) (modelID, revisionID, appID string) {
	_ = h.db.QueryRow(ctx, `
		SELECT dd.model_id::text, COALESCE(dd.revision_id::text,''), COALESCE(m.application_id::text,'')
		FROM model.dimension_def dd JOIN core.model m ON m.id = dd.model_id
		WHERE dd.id = $1::uuid`, dimID).Scan(&modelID, &revisionID, &appID)
	return
}

// auditDimensionUpdated logs a dimension.updated event with a metadata
// discriminator identifying which sub-action (dimension itself, a member,
// or a property) actually changed — member/property edits deliberately
// fold into this one event type rather than getting their own constants.
func (h *handler) auditDimensionUpdated(ctx context.Context, r *http.Request, dimID, subAction string, extra map[string]string) {
	a, e := h.resolveActor(ctx, r)
	if e != nil {
		return
	}
	_, revisionID, appID := h.dimensionScope(ctx, dimID)
	meta := map[string]string{"sub_action": subAction}
	for k, v := range extra {
		meta[k] = v
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventDimensionUpdated,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ApplicationID: appID, ResourceType: "dimension", ResourceID: dimID, RevisionID: revisionID,
		Metadata: meta,
	})
}

// ── PUT /api/developer/grids/{id}/metrics/order ──────────────────────────────

// reorderGridMetrics sets the order a grid shows its metrics in:
// {metric_ids: exactly the grid's metrics, in the wanted order}. The edit is
// modeledit.ReorderGridMetrics, which the AI Developer's reorder_grid_metrics
// runs too. Developer only, in a model the caller may build in; a grid
// outside the caller's scope answers 404 like an unknown one. No
// recalculation: the order changes no value.
func (h *handler) reorderGridMetrics(w http.ResponseWriter, r *http.Request) {
	gridID := r.PathValue("id")
	ctx := withBuilderRoute(r.Context())
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	var modelID string
	if err := h.db.QueryRow(ctx, modelScopedResourceSQL["grid"], gridID).Scan(&modelID); err != nil {
		jsonErr(w, fmt.Errorf("grid not found"), http.StatusNotFound)
		return
	}
	allowed, err := h.actorCanAccessModel(ctx, act, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !allowed {
		jsonErr(w, fmt.Errorf("grid not found"), http.StatusNotFound)
		return
	}
	var body struct {
		MetricIDs []string `json:"metric_ids"`
	}
	if err := h.decodeKnownFields(r, &body); err != nil || body.MetricIDs == nil {
		jsonErr(w, unknownFieldOr(err, fmt.Errorf("metric_ids is required: every metric of the grid, in the wanted order")), http.StatusBadRequest)
		return
	}
	if err := modeledit.ReorderGridMetrics(ctx, h.db, gridID, body.MetricIDs); err != nil {
		var oe *modeledit.GridOrderError
		if errors.As(err, &oe) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		jsonErr(w, fmt.Errorf("reorder grid metrics: %w", err), http.StatusInternalServerError)
		return
	}
	h.auditGridUpdated(ctx, r, gridID, "metrics_reordered", map[string]string{"metric_ids": strings.Join(body.MetricIDs, ",")})
	jsonOK(w, map[string]string{"status": "ok"})
}

// ── PUT /api/developer/dimensions/{id}/members/order ─────────────────────────

// reorderDimensionMembers sets the order of one level of a dimension's
// members: {parent_member_id (null = the top level), member_ids (exactly that
// level's members, in the wanted order)}. The edit itself is
// modeledit.ReorderMembers, which the AI Developer's
// reorder_dimension_members runs too: it renumbers the whole dimension in
// tree order, so every reader that sorts by sort_order shows the new order
// (until a member is added or re-parented, which appends — see there).
//
// Developer only (the route's dev guard), in a model the caller may build in:
// the check requireResourceAccess makes for the other member edits, except
// that a dimension outside the caller's scope answers 404 like an unknown
// one, so the route cannot tell another tenant's dimension ids from missing
// ones. No recalculation: only a time dimension's order feeds a value
// (time_index, LAST/FIRST over periods), and a time dimension is refused.
func (h *handler) reorderDimensionMembers(w http.ResponseWriter, r *http.Request) {
	dimID := r.PathValue("dimId")
	ctx := withBuilderRoute(r.Context())
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	var modelID string
	if err := h.db.QueryRow(ctx, modelScopedResourceSQL["dimension"], dimID).Scan(&modelID); err != nil {
		jsonErr(w, fmt.Errorf("dimension not found"), http.StatusNotFound)
		return
	}
	allowed, err := h.actorCanAccessModel(ctx, act, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !allowed {
		jsonErr(w, fmt.Errorf("dimension not found"), http.StatusNotFound)
		return
	}
	var dimRevision string
	if err := h.db.QueryRow(ctx, revisionOfResourceSQL["dimension"], dimID).Scan(&dimRevision); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !h.refuseSystemManaged(w, r, dimRevision) {
		return
	}

	var body struct {
		ParentMemberID *string  `json:"parent_member_id"`
		MemberIDs      []string `json:"member_ids"`
	}
	if err := h.decodeKnownFields(r, &body); err != nil {
		jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
		return
	}
	if body.MemberIDs == nil {
		jsonErr(w, fmt.Errorf("member_ids is required: the members of one level, in the wanted order"), http.StatusBadRequest)
		return
	}
	if body.ParentMemberID != nil && strings.TrimSpace(*body.ParentMemberID) == "" {
		body.ParentMemberID = nil
	}

	res, err := modeledit.ReorderMembers(ctx, h.db, dimID, body.ParentMemberID, body.MemberIDs)
	if err != nil {
		var re *modeledit.ReorderError
		switch {
		case errors.As(err, &re):
			jsonErr(w, err, http.StatusBadRequest)
		case errors.Is(err, pgx.ErrNoRows):
			jsonErr(w, fmt.Errorf("dimension not found"), http.StatusNotFound)
		default:
			jsonErr(w, fmt.Errorf("reorder members: %w", err), http.StatusInternalServerError)
		}
		return
	}

	_, revisionID, appID := h.dimensionScope(ctx, dimID)
	parent := ""
	if body.ParentMemberID != nil {
		parent = strings.ToLower(strings.TrimSpace(*body.ParentMemberID))
	}
	ids := make([]string, len(body.MemberIDs))
	for i, id := range body.MemberIDs {
		ids[i] = strings.ToLower(strings.TrimSpace(id))
	}
	codes, _ := json.Marshal(res.Codes)
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventDimensionMembersReordered,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ApplicationID: appID, ResourceType: "dimension", ResourceID: dimID, RevisionID: revisionID,
		Metadata: map[string]string{
			"parent_member_id": parent,
			"parent_code":      res.ParentCode,
			"member_ids":       strings.Join(ids, ","),
			"codes":            string(codes),
		},
	})
	jsonOK(w, map[string]string{"status": "ok"})
}

// ── /api/developer/dimensions/{id}[/members|/properties[/{subId}]] ───────────

func (h *handler) developerDimensionAction(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/developer/dimensions/")
	parts := strings.SplitN(tail, "/", 3)
	dimID := parts[0]
	ctx := r.Context()

	if !h.requireResourceAccess(w, r, "dimension", dimID) {
		return
	}

	// PATCH/DELETE on the dimension itself
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodPatch:
			// A partial update: a field left out keeps its value. The rename
			// form sends only the name, and this used to reset agg_rule to
			// "sum" and detach the dimension from its parent dimension.
			// parent_dimension_id is cleared only by sending it as null.
			var body struct {
				Name              string    `json:"name"`
				AggRule           string    `json:"agg_rule"`
				ParentDimensionID *string   `json:"parent_dimension_id"`
				Tags              *[]string `json:"tags"`
				// Label: the display name; "" clears it (the name is shown).
				Label *string `json:"label"`
				// Users maintain its members (business_members.go).
				BusinessMaintained *bool `json:"business_maintained"`
				// Who of them may (dimension_editors.go); [] lifts it.
				EditorRoles *[]string `json:"editor_roles"`
				// FormatProperty: the property its members take their number
				// format from (migration 190); "" for none.
				FormatProperty *string `json:"format_property"`
			}
			var sent map[string]json.RawMessage
			raw, err := io.ReadAll(r.Body)
			if err != nil || json.Unmarshal(raw, &body) != nil || json.Unmarshal(raw, &sent) != nil {
				jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
				return
			}
			_, parentSent := sent["parent_dimension_id"]
			if err := metricformula.CheckRenameFreeOfOtherKind(ctx, h.db.For(ctx), dimID, body.Name, "dimension"); err != nil {
				nameKindErr(w, err)
				return
			}
			// agg_rule: how its members total (migration 174). A change
			// moves every total over the dimension: the revision
			// recalculates.
			var ruleModelID, storedRule string
			ruleChanged := false
			if body.AggRule != "" {
				var dimType string
				if err := h.db.QueryRow(ctx, `SELECT model_id::text, dimension_type, agg_rule FROM model.dimension_def WHERE id=$1::uuid`, dimID).
					Scan(&ruleModelID, &dimType, &storedRule); err != nil {
					jsonErr(w, fmt.Errorf("dimension not found"), http.StatusNotFound)
					return
				}
				if err := metricformula.CheckDimensionTotalRule(body.AggRule, dimType); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				ruleChanged = body.AggRule != storedRule
			}
			if body.ParentDimensionID != nil {
				// The shared rules (metricformula.ValidateParentDimension, also
				// the AI Developer's): same model AND revision, not itself, no
				// cycle, not a time dimension.
				var ownModelID, ownRevisionID, ownType string
				if err := h.db.QueryRow(ctx, `SELECT model_id::text, COALESCE(revision_id::text,''), dimension_type
					FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&ownModelID, &ownRevisionID, &ownType); err != nil {
					jsonErr(w, fmt.Errorf("load dimension: %w", err), http.StatusInternalServerError)
					return
				}
				if err := metricformula.ValidateParentDimension(ctx, h.db.For(ctx), metricformula.ParentDimension{
					ModelID: ownModelID, RevisionID: ownRevisionID, DimensionID: dimID, DimensionType: ownType,
					ParentDimensionID: *body.ParentDimensionID,
				}); err != nil {
					groupingErr(w, err)
					return
				}
			}
			// source_dimension_id / source_property / derive_members: the
			// property grouping (dimension_grouping.go).
			grouping, ok := h.planGroupingPatch(ctx, w, dimID, raw, sent, parentSent, body.ParentDimensionID)
			if !ok {
				return
			}
			if body.BusinessMaintained != nil {
				if *body.BusinessMaintained {
					if err := metricformula.CheckBusinessMaintainable(ctx, h.db.For(ctx), dimID); err != nil {
						jsonErr(w, err, http.StatusBadRequest)
						return
					}
				}
				if _, err := h.db.Exec(ctx, `UPDATE model.dimension_def SET business_maintained=$2 WHERE id=$1::uuid`, dimID, *body.BusinessMaintained); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if body.FormatProperty != nil {
				prop, err := metricformula.CheckFormatProperty(ctx, h.db.For(ctx), dimID, *body.FormatProperty)
				if err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				if _, err := h.db.Exec(ctx, `UPDATE model.dimension_def SET format_property=$2 WHERE id=$1::uuid`, dimID, prop); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if body.EditorRoles != nil {
				roles := *body.EditorRoles
				if roles == nil {
					roles = []string{}
				}
				if err := crudapp.CheckEditorRoles(ctx, h.db.For(ctx), dimID, roles); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				if _, err := h.db.Exec(ctx, `UPDATE model.dimension_def SET editor_roles=$2 WHERE id=$1::uuid`, dimID, roles); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if body.Label != nil {
				label := strings.TrimSpace(*body.Label)
				if len(label) > 80 {
					jsonErr(w, fmt.Errorf("label: at most 80 characters"), http.StatusBadRequest)
					return
				}
				if _, err := h.db.Exec(ctx, `UPDATE model.dimension_def SET label=NULLIF($2,'') WHERE id=$1::uuid`, dimID, label); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			// A rename carries into the formulas, highlight rules and data
			// exports naming the dimension, in the rename's transaction
			// (metricformula.RenameDimensionInFormulas).
			var storedName string
			if err := h.db.QueryRow(ctx, `SELECT name FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&storedName); err != nil {
				jsonErr(w, fmt.Errorf("load dimension: %w", err), http.StatusInternalServerError)
				return
			}
			tx, err := h.db.Begin(ctx)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
			// dimension_type / time_granularity / fiscal_year_start_month are
			// deliberately not updatable: they are immutable after creation
			// (a DB trigger enforces it too).
			if _, err := tx.Exec(ctx, `
				UPDATE model.dimension_def
				SET name=COALESCE(NULLIF($2,''), name), agg_rule=COALESCE(NULLIF($3,''), agg_rule),
				    parent_dimension_id=CASE WHEN $5::boolean THEN $4::uuid ELSE parent_dimension_id END,
				    tags=COALESCE($6, tags),
				    source_dimension_id=CASE WHEN $7::boolean THEN $8::uuid ELSE source_dimension_id END,
				    source_property=CASE WHEN $7::boolean THEN $9 ELSE source_property END
				WHERE id=$1::uuid`,
				dimID, body.Name, body.AggRule, body.ParentDimensionID, parentSent, optionalTags(body.Tags),
				grouping.Write, grouping.Source, grouping.Property); err != nil {
				if metricformula.IsUniqueViolation(err) {
					jsonErr(w, metricformula.DimensionNameTaken(err, body.Name), http.StatusConflict)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// A changed or cleared parent dimension takes along the members'
			// parents in the old one (O078), in the same transaction.
			var clearedParents int64
			if parentSent {
				if clearedParents, err = metricformula.ClearStrayMemberParents(ctx, tx, dimID); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if body.Name != "" && body.Name != storedName {
				if _, err := metricformula.RenameDimensionInFormulas(ctx, tx, dimID, storedName, body.Name); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if err := tx.Commit(ctx); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			var derived []string
			if grouping.Derive {
				var dErr error
				if derived, dErr = h.deriveGroupingMembers(ctx, w, dimID, *grouping.Source, *grouping.Property); dErr != nil {
					if !errors.Is(dErr, errPlanLimit) {
						jsonErr(w, fmt.Errorf("derive grouping members: %w", dErr), http.StatusInternalServerError)
					}
					return
				}
			}
			if grouping.Changed || len(derived) > 0 || clearedParents > 0 {
				// What the dimension's members stand for changed: every
				// formula reading through the grouping recalculates.
				h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
			}
			if ruleChanged {
				go h.recalcDimensionRevision(context.WithoutCancel(ctx), ruleModelID, dimID) //nolint:contextcheck
			}
			auditMeta := map[string]string{"name": body.Name}
			if body.Label != nil {
				auditMeta["label"] = strings.TrimSpace(*body.Label)
			}
			h.auditDimensionUpdated(ctx, r, dimID, "dimension", auditMeta)
			if grouping.Write {
				if derived == nil {
					derived = []string{}
				}
				jsonOK(w, map[string]any{"status": "ok", "derived_members": derived, "cleared_member_parents": clearedParents})
				return
			}
			if clearedParents > 0 {
				jsonOK(w, map[string]any{"status": "ok", "cleared_member_parents": clearedParents})
				return
			}
			jsonOK(w, map[string]string{"status": "ok"})
		case http.MethodDelete:
			_, dimRevisionID, dimAppID := h.dimensionScope(ctx, dimID)
			// Refused while a formula names the dimension: its cells would
			// all fail and keep their last values (409 names the metrics),
			// as a property delete is refused (PROPERTY_IN_USE).
			if err := metricformula.CheckDimensionNotInUse(ctx, h.db.For(ctx), dimID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				if metricformula.IsValidationError(err) {
					jsonErr(w, err, http.StatusConflict)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// And while a property grouping groups its members.
			if err := metricformula.CheckDimensionNotGrouped(ctx, h.db.For(ctx), dimID); err != nil {
				groupingDeleteErr(w, err)
				return
			}
			// And while pick-lists hold its members.
			if err := modeledit.CheckDimensionDeletable(ctx, h.db.For(ctx), dimID); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, modeledit.ErrDimensionHasPicklists) {
					status = http.StatusConflict
				}
				jsonErr(w, err, status)
				return
			}
			if _, err := h.db.Exec(ctx, `DELETE FROM model.dimension_def WHERE id=$1::uuid`, dimID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryModelChange, EventType: auditlog.EventDimensionDeleted,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ApplicationID: dimAppID, ResourceType: "dimension", ResourceID: dimID, RevisionID: dimRevisionID,
				})
			}
			jsonOK(w, map[string]string{"status": "deleted"})
		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}
		return
	}

	subResource := parts[1]
	subID := ""
	if len(parts) == 3 {
		subID = parts[2]
	}

	switch subResource {
	case "members":
		// requireResourceAccess vouched only for {dimId}; every statement
		// below the PATCH and DELETE branches addresses the member by its
		// own id. Without this, a developer of one tenant could rename,
		// re-parent, write properties into or delete another tenant's
		// member by pairing its id with a dimension of their own.
		if subID != "" && subID != "generate" && (r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
			var inDim bool
			if err := h.db.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM model.dimension_member WHERE id=$1::uuid AND dimension_id=$2::uuid)`,
				subID, dimID).Scan(&inDim); err != nil || !inDim {
				jsonErr(w, fmt.Errorf("member not found"), http.StatusNotFound)
				return
			}
		}
		switch {
		case r.Method == http.MethodPost && subID == "generate":
			// Bulk period generator (spec §4.2): start, end → one member per
			// period of the dimension's granularity, through the same
			// validation + reindex path as a single member.
			h.generateTimeMembers(w, r, dimID)

		case r.Method == http.MethodPost && subID == "":
			var body struct {
				Code           string  `json:"code"`
				Label          string  `json:"label"`
				ParentMemberID *string `json:"parent_member_id"`
				PeriodStart    string  `json:"period_start"`
				PeriodEnd      string  `json:"period_end"`
				// Optional property values, held to the dimension's declared
				// properties like an edit's. They used to be dropped while the
				// create answered 200.
				Properties map[string]string `json:"properties"`
				// Formula makes it a calculated member ({RF} - {LY}).
				Formula string `json:"formula"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil {
				jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
				return
			}
			props, err := metricformula.CheckMemberProperties(ctx, h.db.For(ctx), dimID, body.Properties, nil)
			if err != nil {
				if metricformula.IsValidationError(err) {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if err := h.validateMemberParent(ctx, dimID, body.ParentMemberID); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			period, isTime, dated, err := h.memberPeriod(ctx, dimID, body.PeriodStart, body.PeriodEnd)
			if err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			if cid, _ := h.customerOfDimension(ctx, dimID); cid != "" && h.plans != nil {
				if err := h.plans.CheckMembers(ctx, h.db.For(ctx), cid, dimID, 1); err != nil {
					h.jsonLimitErr(w, err)
					return
				}
			}
			var newID string
			if isTime {
				// Insert + full-dimension validation + reindex in one
				// transaction: the deferred unique constraints let the
				// renumbering happen, and an invalid period (overlap, gap,
				// bad boundary, a leaf under a leaf) rolls the insert back.
				newID, err = h.writeTimeMember(ctx, dimID, "", body.Code, body.Label, period, dated, body.ParentMemberID)
			} else {
				// Appended after the dimension's members, as every other
				// create path (connector, AI, grouping) does: sort_order is
				// the member order grids and pickers show, and 0 put a
				// hand-added member ahead of all of them.
				err = h.db.QueryRow(ctx, `
					INSERT INTO model.dimension_member (dimension_id, code, label, parent_member_id, sort_order)
					VALUES ($1::uuid, $2, $3, $4::uuid,
					        (SELECT COALESCE(MAX(sort_order),0)+1 FROM model.dimension_member WHERE dimension_id=$1::uuid))
					RETURNING id::text
				`, dimID, body.Code, body.Label, body.ParentMemberID).Scan(&newID)
			}
			if err != nil {
				var te *timedim.Error
				if errors.As(err, &te) {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				if metricformula.IsMemberCodeTaken(err) {
					jsonErr(w, metricformula.MemberCodeTaken(err, body.Code), http.StatusConflict)
					return
				}
				if isCheckViolation(err) {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if len(props) > 0 {
				propsJSON, _ := json.Marshal(props)
				if _, err := h.db.Exec(ctx, `UPDATE model.dimension_member SET properties = $2::jsonb WHERE id=$1::uuid`, newID, string(propsJSON)); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if strings.TrimSpace(body.Formula) != "" {
				if err := modeledit.SetMemberFormula(ctx, h.db.For(ctx), dimID, body.Code, body.Formula); err != nil {
					_, _ = h.db.Exec(ctx, `DELETE FROM model.dimension_member WHERE id=$1::uuid`, newID)
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
			if isTime {
				// Every metric on this time dimension and their dependents
				// move with the period set (spec §8.3).
				var modelID string
				_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&modelID)
				if modelID != "" {
					go h.recalcDimensionRevision(context.WithoutCancel(ctx), modelID, dimID) //nolint:contextcheck
				}
			}
			if body.ParentMemberID != nil {
				var childCount int
				_ = h.db.QueryRow(ctx,
					`SELECT COUNT(*) FROM model.dimension_member WHERE dimension_id=$1::uuid AND parent_member_id=$2::uuid`,
					dimID, *body.ParentMemberID).Scan(&childCount)
				if childCount == 1 {
					var modelID string
					_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&modelID)
					if affected, splitErr := h.splitParentFactData(ctx, dimID, *body.ParentMemberID, body.Code, modelID); splitErr == nil {
						go h.recalcAfterDimChange(context.WithoutCancel(ctx), modelID, affected)
					}
				}
			}
			// A new member changes what LOOKUP, the conditional aggregations
			// and PARENT see (contract C8) — and a new period what a metric
			// reading the period set counts, in a revision with no typed
			// value too, which the pass above never visits.
			h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
			h.auditDimensionUpdated(ctx, r, dimID, "member_added", map[string]string{"member_id": newID, "code": body.Code})
			jsonOK(w, map[string]string{"id": newID})

		case r.Method == http.MethodPatch && subID != "":
			var body struct {
				Code           string  `json:"code"`
				Label          string  `json:"label"`
				ParentMemberID *string `json:"parent_member_id"`
				PeriodStart    string  `json:"period_start"`
				PeriodEnd      string  `json:"period_end"`
				// Optional per-member property values. Nil = leave properties
				// untouched (a rename/reparent must not blank them); a map
				// merges over existing keys, so setting one property keeps the
				// rest. Feeds property-derived dimensions and metric formulas.
				Properties map[string]string `json:"properties"`
				// Formula: nil leaves it; "" makes an ordinary member again;
				// else a calculated member ({RF} - {LY}).
				Formula *string `json:"formula"`
			}
			raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
				return
			}
			var sent map[string]json.RawMessage
			if json.Unmarshal(raw, &body) != nil || json.Unmarshal(raw, &sent) != nil {
				jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
				return
			}
			// A PATCH changes what it names. Until 2026-11-13 it replaced the
			// whole member: {"label": …} alone emptied the code and dropped
			// the parent, formulas still named the old code, and an approved
			// period's statements moved (net profit 471.5 → −90.5 in the
			// consolidation kit). The console sends code, label and parent
			// every time, so it behaves as before.
			if err := h.fillUnsentMemberFields(ctx, subID, sent, &body.Code, &body.Label, &body.ParentMemberID,
				&body.PeriodStart, &body.PeriodEnd); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					jsonErr(w, fmt.Errorf("member not found"), http.StatusNotFound)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if strings.TrimSpace(body.Code) == "" {
				jsonErr(w, fmt.Errorf("MEMBER_CODE_REQUIRED: a member's code cannot be empty; formulas, filters and stored values name members by their code"), http.StatusBadRequest)
				return
			}
			if body.Properties != nil {
				var stored map[string]string
				var storedJSON []byte
				if err := h.db.QueryRow(ctx, `SELECT COALESCE(properties,'{}'::jsonb) FROM model.dimension_member WHERE id=$1::uuid`, subID).Scan(&storedJSON); err == nil {
					_ = json.Unmarshal(storedJSON, &stored)
				}
				props, err := metricformula.CheckMemberProperties(ctx, h.db.For(ctx), dimID, body.Properties, stored)
				if err != nil {
					if metricformula.IsValidationError(err) {
						jsonErr(w, err, http.StatusBadRequest)
						return
					}
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
				body.Properties = props
			}
			if err := h.validateMemberParent(ctx, dimID, body.ParentMemberID); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			period, isTime, dated, err := h.memberPeriod(ctx, dimID, body.PeriodStart, body.PeriodEnd)
			if err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			if body.ParentMemberID != nil {
				if *body.ParentMemberID == subID {
					jsonErr(w, fmt.Errorf("a member cannot be its own parent"), http.StatusBadRequest)
					return
				}
				if h.memberHasAncestor(ctx, *body.ParentMemberID, subID) {
					jsonErr(w, fmt.Errorf("this would create a member hierarchy cycle"), http.StatusBadRequest)
					return
				}
			}
			var prevParentID *string
			var oldCode string
			_ = h.db.QueryRow(ctx,
				`SELECT parent_member_id::text, code FROM model.dimension_member WHERE id=$1::uuid`, subID,
			).Scan(&prevParentID, &oldCode)
			if isTime {
				if _, err := h.writeTimeMember(ctx, dimID, subID, body.Code, body.Label, period, dated, body.ParentMemberID); err != nil {
					var te *timedim.Error
					if errors.As(err, &te) {
						jsonErr(w, err, http.StatusBadRequest)
						return
					}
					if metricformula.IsMemberCodeTaken(err) {
						jsonErr(w, metricformula.MemberCodeTaken(err, body.Code), http.StatusConflict)
						return
					}
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			} else if _, err := h.db.Exec(ctx, `
				UPDATE model.dimension_member SET code=$2, label=$3, parent_member_id=$4::uuid WHERE id=$1::uuid
			`, subID, body.Code, body.Label, body.ParentMemberID); err != nil {
				if metricformula.IsMemberCodeTaken(err) {
					jsonErr(w, metricformula.MemberCodeTaken(err, body.Code), http.StatusConflict)
					return
				}
				if isCheckViolation(err) {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if body.Properties != nil {
				pj, _ := json.Marshal(body.Properties)
				if _, err := h.db.Exec(ctx,
					`UPDATE model.dimension_member SET properties = properties || $2::jsonb WHERE id=$1::uuid`,
					subID, string(pj)); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			// Facts, calc results and widget settings file data under the
			// member's CODE; carry a rename into them. Best-effort, as
			// before: a failure here does not undo the rename.
			if err := modeledit.RekeyMemberCode(ctx, h.db, dimID, oldCode, body.Code); err != nil {
				h.log.Error().Err(err).Str("member_id", subID).Msg("re-key data after member rename")
			}
			if body.Formula != nil {
				if err := modeledit.SetMemberFormula(ctx, h.db.For(ctx), dimID, body.Code, *body.Formula); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
			if body.ParentMemberID != nil && prevParentID == nil {
				var childCount int
				_ = h.db.QueryRow(ctx,
					`SELECT COUNT(*) FROM model.dimension_member WHERE dimension_id=$1::uuid AND parent_member_id=$2::uuid`,
					dimID, *body.ParentMemberID).Scan(&childCount)
				if childCount == 1 {
					var modelID string
					_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&modelID)
					if affected, splitErr := h.splitParentFactData(ctx, dimID, *body.ParentMemberID, body.Code, modelID); splitErr == nil {
						go h.recalcAfterDimChange(context.WithoutCancel(ctx), modelID, affected)
					}
				}
			}
			if isTime {
				// A re-dated period shifts every position after it.
				var modelID string
				_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&modelID)
				if modelID != "" {
					go h.recalcDimensionRevision(context.WithoutCancel(ctx), modelID, dimID) //nolint:contextcheck
				}
			}
			if isTime || body.Code != oldCode || !sameOptionalID(prevParentID, body.ParentMemberID) || body.Properties != nil {
				// Formulas read a member's code (bare dimension, LOOKUP),
				// parent (PARENT) and properties (dim.property, criteria):
				// recompute the metrics that do (contract C8). A period's
				// change reaches a revision without typed values only here.
				h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
			}
			h.auditDimensionUpdated(ctx, r, dimID, "member_updated", map[string]string{"member_id": subID, "code": body.Code})
			jsonOK(w, map[string]string{"status": "ok"})

		case r.Method == http.MethodDelete && subID != "":
			var memberModelID string
			_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&memberModelID)
			// Refused while a formula names the member's code (a literal
			// LOOKUP member, TIMESUM code, equality criterion or
			// comparison): its cells would fail or silently stop matching
			// (409 MEMBER_IN_USE names the metrics), as a dimension or
			// property delete is refused.
			if err := metricformula.CheckMemberNotInUse(ctx, h.db.For(ctx), dimID, subID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				if metricformula.IsValidationError(err) {
					jsonErr(w, err, http.StatusConflict)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if err := h.deleteMemberReindexed(ctx, dimID, subID); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, modeledit.ErrMemberInPicklist) {
					status = http.StatusConflict
				}
				jsonErr(w, err, status)
				return
			}
			// Every aggregate calc metric declared over this dimension
			// stays frozen at its last computed value until something
			// forces a recalc — unlike the rename/create/reparent cases
			// just above, deleting a member never triggered one.
			if memberModelID != "" {
				go h.recalcDimensionRevision(context.WithoutCancel(ctx), memberModelID, dimID) //nolint:contextcheck
			}
			// The walk from inputs misses a metric reading the dimension
			// only through dependency-free metrics; this one does not
			// (contract C8).
			h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
			h.auditDimensionUpdated(ctx, r, dimID, "member_deleted", map[string]string{"member_id": subID})
			jsonOK(w, map[string]string{"status": "deleted"})

		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}

	case "properties":
		propID := subID
		switch {
		case r.Method == http.MethodGet && propID == "":
			rows, err := h.db.Query(ctx,
				`SELECT id::text, dimension_id::text, name, data_type, COALESCE(label, '') FROM model.dimension_property WHERE dimension_id=$1 ORDER BY name`, dimID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			defer rows.Close()
			type prop struct {
				ID          string `json:"id"`
				DimensionID string `json:"dimension_id"`
				Name        string `json:"name"`
				DataType    string `json:"data_type"`
				// Label is what the console shows (an imported column's
				// header, migration 175); "" shows the name.
				Label string `json:"label,omitempty"`
			}
			var props []prop
			for rows.Next() {
				var p prop
				if err := rows.Scan(&p.ID, &p.DimensionID, &p.Name, &p.DataType, &p.Label); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
				props = append(props, p)
			}
			if props == nil {
				props = []prop{}
			}
			jsonOK(w, props)

		case r.Method == http.MethodPost && propID == "":
			var body struct {
				Name     string `json:"name"`
				DataType string `json:"data_type"`
				// Label: what the console shows; "" shows the name.
				Label string `json:"label"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil {
				jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
				return
			}
			body.Name = strings.TrimSpace(body.Name)
			if body.DataType == "" {
				body.DataType = "text"
			}
			if err := metricformula.ValidatePropertyDeclaration(ctx, h.db.For(ctx), dimID, "", body.Name, body.DataType); err != nil {
				if metricformula.IsPropertyNameConflict(err) {
					jsonErr(w, err, http.StatusConflict)
					return
				}
				if metricformula.IsValidationError(err) {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			var newID string
			err := h.db.QueryRow(ctx, `
				INSERT INTO model.dimension_property (dimension_id, name, data_type, label)
				VALUES ($1, $2, $3, NULLIF(btrim($4), '')) RETURNING id::text
			`, dimID, body.Name, body.DataType, body.Label).Scan(&newID)
			if err != nil {
				// Another change declared the name, in some case, at the
				// same moment: the unique index (migration 170) refused
				// this one.
				if err := metricformula.PropertyNameConflict(ctx, h.db.For(ctx), dimID, body.Name, err); metricformula.IsPropertyNameConflict(err) {
					jsonErr(w, err, http.StatusConflict)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// Values stored under the name in another case move under the
			// declared spelling, as the AI Developer's declare does.
			withValue, _, err := metricformula.AdoptPropertyValues(ctx, h.db.For(ctx), dimID, body.Name)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// A table keeping the dimension fills it from its field of that
			// name, and keeps it up to date (recordpost.KeepMember).
			if _, err := recordpost.FillKeptProperties(ctx, h.db.For(ctx), dimID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// A formula saved before the property was (re)declared reads it
			// now (contract C8).
			h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
			h.auditDimensionUpdated(ctx, r, dimID, "property_added", map[string]string{"property_id": newID, "name": body.Name})
			// Values members already held under the name — kept from a
			// declaration deleted before, or set before it was declared —
			// are read by formulas now: the answer says how many, and the
			// console offers to clear them (PATCH clear_values).
			resp := map[string]any{"id": newID, "existing_values": withValue}
			if withValue > 0 {
				resp["notice"] = metricformula.PreexistingValuesNote(body.Name, withValue) + consoleClearValuesOffer
			}
			jsonOK(w, resp)

		case r.Method == http.MethodPatch && propID != "":
			var body struct {
				Name     string `json:"name"`
				DataType string `json:"data_type"`
				// ClearValues removes the property's value from every
				// member of the dimension — what a developer asks for
				// when a declaration made again brought back stale values.
				ClearValues bool `json:"clear_values"`
				// Label: what the console shows; "" shows the name;
				// omitted keeps it.
				Label *string `json:"label"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil {
				jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
				return
			}
			// A partial update: a field left out keeps its value.
			var oldName, oldType string
			if err := h.db.QueryRow(ctx,
				`SELECT name, data_type FROM model.dimension_property WHERE id=$1::uuid AND dimension_id=$2::uuid`,
				propID, dimID).Scan(&oldName, &oldType); err != nil {
				jsonErr(w, fmt.Errorf("property not found"), http.StatusNotFound)
				return
			}
			body.Name = strings.TrimSpace(body.Name)
			nameGiven, typeGiven := body.Name != "", body.DataType != ""
			if !nameGiven {
				body.Name = oldName
			}
			if !typeGiven {
				body.DataType = oldType
			}
			if err := metricformula.ValidatePropertyDeclaration(ctx, h.db.For(ctx), dimID, propID, body.Name, body.DataType); err != nil {
				if metricformula.IsPropertyNameConflict(err) {
					jsonErr(w, err, http.StatusConflict)
					return
				}
				if metricformula.IsValidationError(err) {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// The declaration, every member's value under it and any
			// dimension grouped by it are renamed together (contract C8):
			// renaming only the declaration orphaned every value.
			tx, err := h.db.Begin(ctx)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
			// The declaration is read again under a row lock: a rename sent
			// at the same moment may have renamed it, and renaming the
			// values from the name read before would leave them under the
			// other request's name while the declaration took this one's.
			if err := tx.QueryRow(ctx,
				`SELECT name, data_type FROM model.dimension_property WHERE id=$1::uuid AND dimension_id=$2::uuid FOR UPDATE`,
				propID, dimID).Scan(&oldName, &oldType); err != nil {
				jsonErr(w, fmt.Errorf("property not found"), http.StatusNotFound)
				return
			}
			if !nameGiven {
				body.Name = oldName
			}
			if !typeGiven {
				body.DataType = oldType
			}
			var cleared int64
			if body.ClearValues {
				if cleared, err = metricformula.ClearPropertyValues(ctx, tx, dimID, oldName); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			// A new type must read every value the members hold.
			if body.DataType != oldType {
				if err := metricformula.CheckPropertyValues(ctx, tx, dimID, oldName, body.DataType); err != nil {
					if metricformula.IsValidationError(err) {
						jsonErr(w, err, http.StatusBadRequest)
						return
					}
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE model.dimension_property SET name=$2, data_type=$3,
				    label = CASE WHEN $4::boolean THEN NULLIF(btrim($5), '') ELSE label END WHERE id=$1::uuid`,
				propID, body.Name, body.DataType, body.Label != nil, deref(body.Label)); err != nil {
				if err := metricformula.PropertyNameConflict(ctx, h.db.For(ctx), dimID, body.Name, err); metricformula.IsPropertyNameConflict(err) {
					jsonErr(w, err, http.StatusConflict)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if err := metricformula.RenamePropertyValues(ctx, tx, dimID, oldName, body.Name); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// Formulas reading dim.old are rewritten to dim.new in the same
			// transaction; otherwise every one of them would start failing
			// and keep serving its last values.
			if _, err := metricformula.RenamePropertyInFormulas(ctx, tx, dimID, oldName, body.Name); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if err := tx.Commit(ctx); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if body.Name != oldName || body.DataType != oldType || cleared > 0 {
				h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
			}
			meta := map[string]string{"property_id": propID, "name": body.Name}
			resp := map[string]any{"status": "ok"}
			if body.ClearValues {
				meta["values_cleared"] = strconv.FormatInt(cleared, 10)
				resp["values_cleared"] = cleared
			}
			h.auditDimensionUpdated(ctx, r, dimID, "property_updated", meta)
			jsonOK(w, resp)

		case r.Method == http.MethodDelete && propID != "":
			// Scoped to {dimId} like the PATCH above: requireResourceAccess
			// vouched only for the dimension, so an unscoped id here let a
			// developer delete another tenant's property.
			var propName string
			if err := h.db.QueryRow(ctx,
				`SELECT name FROM model.dimension_property WHERE id=$1::uuid AND dimension_id=$2::uuid`,
				propID, dimID).Scan(&propName); err != nil {
				jsonErr(w, fmt.Errorf("property not found"), http.StatusNotFound)
				return
			}
			// Refused while a formula reads it: the formula would fail every
			// cell and keep serving its last values (409 names the metrics).
			if err := metricformula.CheckPropertyNotInUse(ctx, h.db.For(ctx), dimID, propName); err != nil {
				if metricformula.IsValidationError(err) {
					jsonErr(w, err, http.StatusConflict)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			tag, err := h.db.Exec(ctx, `DELETE FROM model.dimension_property WHERE id=$1::uuid AND dimension_id=$2::uuid`, propID, dimID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if tag.RowsAffected() == 0 {
				jsonErr(w, fmt.Errorf("property not found"), http.StatusNotFound)
				return
			}
			h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
			h.auditDimensionUpdated(ctx, r, dimID, "property_deleted", map[string]string{"property_id": propID})
			jsonOK(w, map[string]string{"status": "deleted"})

		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}

	default:
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
	}
}

// ── /api/admin/tenants/{id} ───────────────────────────────────────────────────

// removeUserAccount is the one way a person leaves the platform: their
// tenant membership (dedicated databases), their identity row — what they
// entered, posted, started or imported stays with the tenant, authored by
// "a former user" (migration 094) — and, last, their identity-provider
// account. Deleting only the row would leave an account that can still
// authenticate against Keycloak: it resolves to no user so requests 401,
// but it keeps the address occupied, so the same person could never sign
// up again and re-creating them later would silently adopt the old
// account. Keycloak is best effort, and deliberately after the row is
// gone: a Keycloak that is briefly unreachable must not block removing
// someone's access. Synthetic dev subjects have no account to remove.
//
// With a database per tenant one identity can have a user row in several
// databases (platform.user_directory lists the dedicated ones). Removing
// one of them removes the person from that database only: the
// identity-provider account stays while another database still holds the
// subject (identityHeldElsewhere). Deleting it cut the person off every
// other tenant, at the word of one tenant's administrator (2026-09-30).
func (h *handler) removeUserAccount(ctx context.Context, userID, keycloakSub string) error {
	h.forgetUser(ctx, keycloakSub)
	if _, err := h.db.Exec(ctx, `DELETE FROM identity.user WHERE id=$1::uuid`, userID); err != nil {
		return err
	}
	h.removeIdentityAccount(ctx, userID, keycloakSub)
	return nil
}

// removeIdentityAccount deletes keycloakSub's identity-provider account
// once its application row is gone, unless another tenant database still
// holds the identity.
//
// A failed lookup keeps the identity-provider account, as before, but says
// so: it used to count as held and log that another tenant database held
// the identity, though none might (2026-09-30). It is tried twice.
func (h *handler) removeIdentityAccount(ctx context.Context, userID, keycloakSub string) {
	if h.kc != nil && keycloakSub != "" {
		held, _, err := h.identityHeldIn(ctx, "", keycloakSub)
		if err != nil {
			held, _, err = h.identityHeldIn(ctx, "", keycloakSub)
		}
		if err != nil {
			h.log.Error().Err(err).Str("user_id", userID).Str("keycloak_sub", keycloakSub).
				Msg("application user deleted, but whether another tenant database holds the identity could not be read; " +
					"the identity provider account stays: delete it by hand if no database holds it")
			return
		}
		if held != heldNowhere {
			h.log.Info().Str("user_id", userID).
				Msg("application user deleted; the identity provider account stays, another tenant database still holds it")
			return
		}
	}
	if h.kc != nil && keycloakSub != "" && !strings.HasPrefix(keycloakSub, "admin-created-") {
		if err := h.kc.DeleteUser(ctx, keycloakSub); err != nil {
			h.log.Error().Err(err).Str("user_id", userID).
				Msg("application user deleted but the identity provider account remains; remove it by hand")
		}
	}
}

// identityHeldElsewhere reports whether a database other than the one ctx
// is routed to still holds a user row for keycloakSub: a dedicated tenant
// the directory lists it in, or — from a dedicated tenant — the control
// plane (identityHeldIn). Always false with a single database. An error
// counts as held: the identity-provider account is not deleted on a guess.
func (h *handler) identityHeldElsewhere(ctx context.Context, keycloakSub string) bool {
	held, _, err := h.identityHeldIn(ctx, "", keycloakSub)
	return err != nil || held != heldNowhere
}

func (h *handler) adminTenantAction(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/admin/tenants/")
	ctx := r.Context()
	// Same split as above: data in the tenant's database, audit where the
	// actor is.
	tctx := h.tenantCtx(ctx, id)
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	isPlatformAdmin := false
	for _, role := range act.Roles {
		if role == "platform_admin" {
			isPlatformAdmin = true
			break
		}
	}
	// A tenant admin touches only a tenant it is tenant admin of — by the
	// roles it holds there (adminTiers). It used to be any holder of
	// tenant_admin anywhere whose own account belonged to the tenant: an
	// account of tenant C that was tenant_admin only in a workspace of A
	// renamed C (2026-09-30).
	if !isPlatformAdmin {
		tiers, err := h.loadAdminTiers(ctx, act)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !tiers.tenantAdminOf(id) {
			jsonErr(w, fmt.Errorf("forbidden: not your tenant"), http.StatusForbidden)
			return
		}
	}
	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Name string `json:"name"`
			// The plan half (plan.go): a plan key. Platform administrators
			// only.
			Plan *string `json:"plan"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		meta := map[string]string{}
		if body.Name != "" {
			if _, err := h.db.Exec(tctx, `UPDATE core.customer SET name=$2 WHERE id=$1::uuid`, id, body.Name); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			// Keep the catalog's copy of the name in step, since that is what
			// tenant listings read for a dedicated tenant.
			if router := h.db.Router(); router != nil {
				if t, gErr := router.Catalog().Get(ctx, id); gErr == nil {
					_ = router.Catalog().Rename(ctx, id, body.Name, t.Plan)
				}
			}
			meta["name"] = body.Name
		}
		if body.Plan != nil {
			// The plan is the platform's side of the relationship: a tenant
			// admin cannot lift their own tenant's limits.
			if !isPlatformAdmin {
				jsonErr(w, fmt.Errorf("forbidden: only platform_admin can change a tenant's edition"), http.StatusForbidden)
				return
			}
			changed, err := h.applyTenantPlan(ctx, tctx, id, body.Plan)
			if err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			for k, v := range changed {
				meta[k] = v
			}
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventTenantUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "tenant", ResourceID: id,
			Metadata: meta,
		})
		jsonOK(w, map[string]string{"status": "ok"})
	case http.MethodDelete:
		if !isPlatformAdmin {
			jsonErr(w, fmt.Errorf("forbidden: only platform_admin can delete tenants"), http.StatusForbidden)
			return
		}
		if _, err := h.deleteTenant(ctx, id, act.UserID, act.UserID, strings.Join(act.Roles, ","), ""); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, map[string]string{"status": "deleted"})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// deleteTenant removes a tenant: its applications (models and scenarios
// cascade from them), the people it owns, the customer row and, for a tenant
// with a database of its own, that database. It is the one deletion path:
// DELETE /api/admin/tenants/{id} and retiring unused workspaces
// (internal/dormancy) both come here. keep is a user never removed this way
// (the platform administrator asking); actorID and actorRole sign the audit
// events, and reason, when set, is recorded with them. It returns how many
// people were removed.
func (h *handler) deleteTenant(ctx context.Context, id, keep, actorID, actorRole, reason string) (int, error) {
	if keep == "" {
		keep = "00000000-0000-0000-0000-000000000000"
	}
	tctx := h.tenantCtx(ctx, id)
	if _, err := h.db.Exec(tctx, `DELETE FROM core.application WHERE customer_id=$1::uuid`, id); err != nil {
		return 0, err
	}
	// The tenant's people go with it — the ones it owns (signed up into it
	// or created by its administrators), each removed exactly as deleting
	// them one by one would, Keycloak account included. The customer's ON
	// DELETE SET NULL alone would leave orphan logins that resolve to no
	// tenant and keep their addresses. A platform administrator is never a
	// tenant's to delete, and the caller never deletes themselves this way.
	rows, err := h.db.Query(tctx, `
		SELECT u.id::text, u.keycloak_sub FROM identity.user u
		WHERE u.customer_id = $1::uuid AND u.id <> $2::uuid
		  AND NOT EXISTS (SELECT 1 FROM identity.role_assignment ra WHERE ra.user_id = u.id AND ra.role = 'platform_admin')`,
		id, keep)
	if err != nil {
		return 0, err
	}
	type member struct{ id, sub string }
	var members []member
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.id, &m.sub); err == nil {
			members = append(members, m)
		}
	}
	rows.Close()
	userMeta := map[string]string{"tenant_id": id, "reason": "tenant deleted"}
	for _, m := range members {
		if err := h.removeUserAccount(tctx, m.id, m.sub); err != nil {
			return 0, err
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserDeleted,
			ActorUserID: actorID, ActorRole: actorRole,
			ResourceType: "identity_user", ResourceID: m.id,
			Metadata: userMeta,
		})
	}
	if _, err := h.db.Exec(tctx, `DELETE FROM core.customer WHERE id=$1::uuid`, id); err != nil {
		return 0, err
	}
	meta := map[string]string{"users_removed": strconv.Itoa(len(members))}
	if reason != "" {
		meta["reason"] = reason
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventTenantDeleted,
		ActorUserID: actorID, ActorRole: actorRole,
		ResourceType: "tenant", ResourceID: id,
		Metadata: meta,
	})
	if router := h.db.Router(); router != nil {
		// For a dedicated tenant the deletion IS dropping the database; the
		// statements above ran inside it and are moot, while keeping the
		// shared-database path working unchanged.
		if err := router.Deprovision(ctx, id); err != nil {
			h.log.Error().Err(err).Str("tenant", id).Msg("tenant database was not dropped")
		}
	}
	return len(members), nil
}

// ── /api/admin/applications[/{id}] ───────────────────────────────────────────

func (h *handler) adminApplications(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodPost {
		var body struct {
			CustomerID string `json:"customer_id"`
			Name       string `json:"name"`
			Mode       string `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		if body.Mode == "" {
			body.Mode = "planning"
		}
		// The tenant comes from the body, so the body is where the scope
		// check belongs: a tenant admin creates applications in their own
		// tenant only (parity audit, 2026-09-20).
		if act, err := h.resolveActor(ctx, r); err != nil {
			jsonErr(w, err, http.StatusUnauthorized)
			return
		} else if all, mine, err := h.adminScopeCustomerIDs(ctx, act); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if !all && !slices.Contains(mine, body.CustomerID) {
			jsonErr(w, fmt.Errorf("forbidden: not your tenant"), http.StatusForbidden)
			return
		}
		var id, createdAt string
		// A platform admin creating an application for a tenant is not routed
		// to it by the middleware (they have no membership), so the target
		// comes from the request itself. ctx keeps pointing at the database
		// that holds the actor, which is where the audit row belongs.
		tctx := h.tenantCtx(ctx, body.CustomerID)
		if h.plans != nil {
			if err := h.plans.CheckApplications(tctx, h.db.For(tctx), body.CustomerID, 1); err != nil {
				h.jsonLimitErr(w, err)
				return
			}
		}
		if err := h.db.QueryRow(tctx,
			`INSERT INTO core.application (customer_id, name, mode) VALUES ($1::uuid, $2, $3::core.application_mode) RETURNING id::text, created_at::text`,
			body.CustomerID, body.Name, body.Mode).Scan(&id, &createdAt); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			// The event names the application, so it is recorded where the
			// application is. For an actor of another database — a platform
			// admin creating a dedicated tenant's application — that is the
			// tenant's, under the actor's stand-in there; written to the
			// control plane, its application id broke a foreign key and the
			// event was lost (2026-09-30).
			actx := ctx
			if tenantdb.TenantFrom(tctx) != tenantdb.TenantFrom(ctx) {
				if err := h.ensureStandIn(tctx, a); err == nil {
					actx = tctx
				}
			}
			fields := auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventApplicationCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: id, ResourceType: "application", ResourceID: id,
				Metadata: map[string]string{"name": body.Name, "mode": body.Mode},
			}
			if tenantdb.TenantFrom(actx) != tenantdb.TenantFrom(tctx) {
				fields.ApplicationID = ""
			}
			auditlog.Log(actx, h.db.For(actx), h.log, fields)
		}
		h.noteApplication(tctx, id)
		jsonOK(w, map[string]string{"id": id, "created_at": createdAt})
		return
	}
	// GET: every application in the caller's scope — all of them for a
	// platform admin, the tenants' it is tenant admin of for a tenant admin,
	// and for one with no tenant the applications its grants name
	// (customerlessAdminGrantTenantSQL, grantedAppSQL).
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	all, mine, err := h.adminScopeCustomerIDs(ctx, act)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if mine == nil {
		mine = []string{}
	}
	rows, err := h.db.Query(ctx, `
		SELECT a.id::text, COALESCE(a.customer_id::text,''), a.name, a.mode::text, a.status::text, a.created_at::text
		FROM core.application a
		LEFT JOIN core.workspace aw ON aw.id = a.workspace_id
		WHERE $1 OR a.customer_id::text = ANY($2)
		   OR (`+customerlessAdminGrantTenantSQL("$3::uuid", "COALESCE(a.customer_id, aw.customer_id)")+` AND `+grantedAppSQL("a", "$3::uuid")+`)
		ORDER BY a.created_at DESC`, all, mine, act.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type app struct {
		ID         string `json:"id"`
		CustomerID string `json:"customer_id"`
		Name       string `json:"name"`
		Mode       string `json:"mode"`
		Status     string `json:"status"`
		CreatedAt  string `json:"created_at"`
	}
	var list []app
	for rows.Next() {
		var item app
		if err := rows.Scan(&item.ID, &item.CustomerID, &item.Name, &item.Mode, &item.Status, &item.CreatedAt); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		list = append(list, item)
	}
	if list == nil {
		list = []app{}
	}
	jsonOK(w, list)
}

func (h *handler) adminApplicationAction(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/admin/applications/")
	ctx := r.Context()
	// An admin acting on an application of a tenant they are not a member of
	// is not routed by the middleware; the directory says which database
	// holds it. The audit rows go there too: the actor's own database holds
	// no such application, and the rows' foreign key refused them.
	tctx := h.tenantCtxForApplication(ctx, id)
	// A tenant admin renames or deletes applications of their own tenant
	// only; the platform admin any (parity audit, 2026-09-20).
	if !h.requireResourceAccess(w, r, "application", id) {
		return
	}
	switch r.Method {
	case http.MethodPatch:
		// Its name, its description, or both.
		var body detailsPatch
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		if err := body.clean(); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if _, err := h.db.Exec(tctx, `
			UPDATE core.application
			SET name = COALESCE($2, name), description = COALESCE($3, description), updated_at = now()
			WHERE id=$1::uuid`, id, body.Name, body.Description); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(tctx, h.db.For(tctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventApplicationUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: id, ResourceType: "application", ResourceID: id,
				Metadata: body.auditMetadata(),
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})
	case http.MethodDelete:
		// The grants on the application and its models go with it
		// (ON DELETE CASCADE), and with them, perhaps, the last thing
		// narrowing a developer with no tenant, whose developer grant then
		// goes too (removeGrants).
		delAct, err := h.resolveActor(ctx, r)
		if err != nil {
			jsonErr(w, err, http.StatusUnauthorized)
			return
		}
		appCustomer := h.customerOfApplication(tctx, id)
		revoked, ok := h.removeGrants(tctx, w, delAct, grantRemoval{appID: id, modelsOfApp: id},
			map[string]string{"cause": "application_deleted", "application_id": id},
			func(tx pgx.Tx) error {
				h.forgetApplication(ctx, id)
				if _, err := tx.Exec(tctx, `DELETE FROM core.application WHERE id=$1::uuid`, id); err != nil {
					return err
				}
				_, err := tx.Exec(tctx, flushStatsSQL)
				return err
			})
		if !ok {
			return
		}
		h.remeasureStorage(tctx, appCustomer)
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(tctx, h.db.For(tctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventApplicationDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				// ApplicationID intentionally left unset: the FK (migration
				// 060) would reject a reference to the application this row
				// is announcing the deletion of. resource_id already carries
				// it (plain TEXT, no FK).
				ResourceType: "application", ResourceID: id,
			})
		}
		jsonOK(w, withRevoked(map[string]any{"status": "deleted"}, revoked))
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// ── /api/admin/models[/{id}] ──────────────────────────────────────────────────

func (h *handler) adminModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Resolved after the body is read, below: the application decides the
	// database.
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ApplicationID string `json:"application_id"`
		Name          string `json:"name"`
		StorageType   string `json:"storage_type"`
		// PercentMode: how its percentage metrics hold values — "fractions"
		// (0.25 is 25%, the default for a new model) or "units" (25 is 25%,
		// as every model made before 2026-12-13).
		PercentMode string `json:"percent_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	if body.StorageType == "" {
		body.StorageType = "oltp"
	}
	if body.PercentMode == "" {
		body.PercentMode = modeledit.PercentFractions
	}
	if modeledit.PercentMode(body.PercentMode) == "" {
		jsonErr(w, fmt.Errorf("percent_mode is %q or %q", modeledit.PercentFractions, modeledit.PercentUnits), http.StatusBadRequest)
		return
	}
	tctx := h.tenantCtxForApplication(ctx, body.ApplicationID)
	// The application is named in the body, so it is checked here: a tenant
	// admin adds models to their own tenant's applications only.
	if act, err := h.resolveActor(ctx, r); err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	} else if ok, err := h.actorCanAccessApp(tctx, act, body.ApplicationID); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	} else if !ok {
		jsonErr(w, fmt.Errorf("forbidden: application is outside your access scope"), http.StatusForbidden)
		return
	}
	if cid := h.customerOfApplication(tctx, body.ApplicationID); cid != "" && h.plans != nil {
		if err := h.plans.CheckModels(tctx, h.db.For(tctx), cid, 1); err != nil {
			h.jsonLimitErr(w, err)
			return
		}
	}
	// The model comes with its first revision, in the same statement: every
	// developer screen works in a revision, and a model without one could
	// not be built until someone made it by hand. It is not made active —
	// that stays the developer's decision (Set active).
	var id, createdAt string
	if err := h.db.QueryRow(tctx, `
		WITH m AS (
			INSERT INTO core.model (application_id, name, storage_type, percent_mode) VALUES ($1::uuid, $2, $3::core.storage_type, $5)
			RETURNING id, created_at
		), rev AS (
			INSERT INTO model.revision (model_id, name, description) SELECT id, $4, '' FROM m
		)
		SELECT id::text, created_at::text FROM m`,
		body.ApplicationID, body.Name, body.StorageType, modeledit.FirstRevisionName, body.PercentMode).Scan(&id, &createdAt); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// The event is written where the application is: with a database per
	// tenant, a platform admin's own database holds no such application.
	if a, e := h.resolveActor(ctx, r); e == nil {
		auditlog.Log(tctx, h.db.For(tctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventModelCreated,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: body.ApplicationID, ResourceType: "model", ResourceID: id,
			Metadata: map[string]string{"name": body.Name, "storage_type": body.StorageType, "percent_mode": body.PercentMode},
		})
	}
	jsonOK(w, map[string]string{"id": id, "created_at": createdAt, "percent_mode": body.PercentMode})
}

func (h *handler) adminModelAction(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/admin/models/")
	parts := strings.SplitN(tail, "/", 2)
	id := parts[0]
	subPath := ""
	if len(parts) == 2 {
		subPath = parts[1]
	}
	ctx := r.Context()

	// The admin gate admits tenant_admin as well as platform_admin, so
	// without this a tenant admin could delete another customer's model or
	// repoint its active revision.
	if !h.requireResourceAccess(w, r, "model", id) {
		return
	}

	if subPath == "active-revision" && r.Method == http.MethodPut {
		var body struct {
			Revision string `json:"revision_name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		var newActiveRevisionID string
		if err := h.db.QueryRow(ctx, `
			UPDATE core.model
			SET active_revision_name    = $2,
			    active_revision_id      = (SELECT id FROM model.revision WHERE model_id=$1::uuid AND name=$2 LIMIT 1)
			WHERE id=$1::uuid
			RETURNING COALESCE(active_revision_id::text, '')`,
			id, body.Revision).Scan(&newActiveRevisionID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// Same remap the activateRevision path runs — this admin by-name
		// route is the third door to activation and must not be the one that
		// still strands member/metric access rules on the old revision.
		if newActiveRevisionID != "" {
			if err := h.remapAccessRulesToRevision(ctx, id, newActiveRevisionID); err != nil {
				jsonErr(w, fmt.Errorf("remap access rules: %w", err), http.StatusInternalServerError)
				return
			}
			// Same recompute activateRevision runs (contract C8).
			h.recalcRevisionInBackground(ctx, id, newActiveRevisionID)
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventModelActiveRevisionSet,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ResourceType: "model", ResourceID: id, RevisionID: newActiveRevisionID,
				Metadata: map[string]string{"revision_name": body.Revision},
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	// Its name, its description, or both — as for an application.
	if subPath == "" && r.Method == http.MethodPatch {
		var body detailsPatch
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		if err := body.cleanModel(); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		var appID string
		if err := h.db.QueryRow(ctx, `
			UPDATE core.model
			SET name = COALESCE($2, name), description = COALESCE($3, description), updated_at = now()
			WHERE id=$1::uuid RETURNING application_id::text`, id, body.Name, body.Description).Scan(&appID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventModelUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "model", ResourceID: id,
				Metadata: body.auditMetadata(),
			})
			if body.Description != nil {
				h.logDescription(ctx, "model", id, *body.Description, a)
			}
		}
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	if r.Method != http.MethodDelete {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	// The model's grants go with it (ON DELETE CASCADE): as for an
	// application (adminApplicationAction).
	delAct, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	var deletedAppID string
	revoked, ok := h.removeGrants(ctx, w, delAct, grantRemoval{modelID: id},
		map[string]string{"cause": "model_deleted", "model_id": id},
		func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, id).Scan(&deletedAppID)
			if _, err := tx.Exec(ctx, `DELETE FROM core.model WHERE id=$1::uuid`, id); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, flushStatsSQL)
			return err
		})
	if !ok {
		return
	}
	// Everything the model held went with it (ON DELETE CASCADE, and its
	// cell history by trigger); the workspace's storage shows it now.
	h.remeasureStorage(ctx, h.customerOfApplication(ctx, deletedAppID))
	if a, e := h.resolveActor(ctx, r); e == nil {
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventModelDeleted,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: deletedAppID, ResourceType: "model", ResourceID: id,
		})
	}
	jsonOK(w, withRevoked(map[string]any{"status": "deleted"}, revoked))
}

// ── /api/admin/revisions[/{id}] ────────────────────────────────────────────────

func (h *handler) adminRevisions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ModelID     string `json:"model_id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	if !h.requireResourceAccess(w, r, "model", body.ModelID) {
		return
	}

	// One implementation of "copy a revision", shared with the developer
	// console's POST /api/developer/revisions. This handler used to carry its
	// own: it copied metric_def and dimension_def only — no members, grids,
	// dashboards, widgets, forms, facts or calc_dependency — discarded every
	// copy error (`_, _ = Exec`), ran outside a transaction, and dropped the
	// metrics' format columns. The result looked like a revision and blanked
	// the model when activated.
	var activeRevID *string
	_ = h.db.QueryRow(ctx,
		`SELECT active_revision_id::text FROM core.model WHERE id=$1::uuid`, body.ModelID,
	).Scan(&activeRevID)

	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck

	id, err := h.duplicateRevision(ctx, tx, body.ModelID, body.Name, "", activeRevID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if body.Description != "" {
		if _, err := tx.Exec(ctx, `UPDATE model.revision SET description=$2 WHERE id=$1::uuid`, id, body.Description); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// As the developer's revision copy: the records' postings, then the
	// calculated metrics.
	settler := ""
	if a, e := h.resolveActor(ctx, r); e == nil {
		settler = a.UserID
	}
	h.settleRevision(ctx, body.ModelID, id, settler)

	if a, e := h.resolveActor(ctx, r); e == nil {
		var appID string
		_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, body.ModelID).Scan(&appID)
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventRevisionCreated,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: appID, ResourceType: "revision", ResourceID: id, RevisionID: id,
			Metadata: map[string]string{"name": body.Name, "model_id": body.ModelID},
		})
	}
	jsonOK(w, map[string]string{"id": id})
}

func (h *handler) adminRevisionAction(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/admin/revisions/")
	ctx := r.Context()

	if !h.requireResourceAccess(w, r, "revision", id) {
		return
	}

	switch r.Method {
	case http.MethodDelete:
		var appID string
		_ = h.db.QueryRow(ctx, `
			SELECT m.application_id::text FROM model.revision r
			JOIN core.model m ON m.id = r.model_id WHERE r.id=$1::uuid`, id).Scan(&appID)
		if err := h.deleteAndRemeasure(ctx, h.customerOfApplication(ctx, appID), `DELETE FROM model.revision WHERE id=$1::uuid`, id); err != nil {
			jsonErr(w, err, deleteStatus(err))
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventRevisionDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				// RevisionID intentionally left unset — see the identical
				// note on the developer-console revision-delete path above;
				// the FK would reject a self-reference to the just-deleted row.
				ApplicationID: appID, ResourceType: "revision", ResourceID: id,
			})
		}
		jsonOK(w, map[string]string{"status": "deleted"})
	case http.MethodPatch:
		var body struct {
			Name        string  `json:"name"`
			Description *string `json:"description"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		// The developer's rename: the live revision's name kept on the
		// model follows, and a name another revision has is a 409, not a
		// constraint's 500.
		if _, err := h.renameRevision(ctx, id, body.Name, body.Description); err != nil {
			jsonErr(w, err, renameRevisionStatus(err))
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			var appID string
			_ = h.db.QueryRow(ctx, `
				SELECT m.application_id::text FROM model.revision r
				JOIN core.model m ON m.id = r.model_id WHERE r.id=$1::uuid`, id).Scan(&appID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventRevisionUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "revision", ResourceID: id, RevisionID: id,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// assignableRoles returns the identity.user_role values an actor holding
// actorRoles may grant to (or revoke from) another user, regardless of
// whether the grant is workspace-scoped or platform-level. Strictly below
// the actor's own tier: a tenant_admin can never mint another tenant_admin,
// a developer can never mint another developer or a tenant_admin — otherwise
// any tenant_admin/developer account could self-replicate or escalate peers
// to platform_admin via the workspace-scoped role-grant path. It also
// decides what deleting, disabling or removing an account from a tenant may
// take (revokesEvery, removeFromTenant). The role endpoints alone add a
// tenant_admin's grant and revoke of tenant_admin (roleIsGrantableBy).
func assignableRoles(actorRoles []string) []string {
	has := func(role string) bool {
		for _, r := range actorRoles {
			if r == role {
				return true
			}
		}
		return false
	}
	switch {
	case has("platform_admin"):
		return []string{"platform_admin", "tenant_admin", "developer", "business_admin", "business_user"}
	case has("tenant_admin"):
		return []string{"developer", "business_admin", "business_user"}
	case has("developer"):
		return []string{"business_admin", "business_user"}
	default:
		return nil
	}
}

// platformWideGrantErr refuses, to anyone but a platform admin, a grant of
// developer or tenant_admin with no workspace that would reach beyond the
// caller's own tenants. Such a grant is read against the account's own
// tenant (identity.user customer_id): it makes the account builder and
// administrator of that tenant (roleReachesAppSQL, adminTiers).
// On an account with no tenant a developer grant is platform-wide — builder
// of every tenant (isGlobalBuilder) and, through adminTiers, a developer of
// every tenant's people — and a tenant_admin grant administers every
// tenant the account holds a role in. On an account of another tenant it
// makes the account builder or administrator there, where that tenant's own
// administrators granted nothing. assignableRoles lets a tenant admin grant
// developer, and the grant used to be inserted without looking at the
// target's tenant — nor at whether the target was the caller: a tenant admin
// made a member, and itself, builder and admin of every tenant, and a member
// belonging to another tenant a builder of that one (2026-09-29). The check
// is on the account, so it holds the same for the caller's own account as
// for anyone else's. targetCustomer is the account's customer_id ("" =
// none); scopeAll and scope are the caller's adminTiers all and ids. A grant
// inside a workspace is unaffected: it reaches that workspace's tenant only
// (roleReachesAppSQL), and the callers check the caller's tier in that
// tenant (adminTiers.rolesIn).
func platformWideGrantErr(act *actor, role, workspaceID, targetCustomer string, scopeAll bool, scope []string) error {
	if act.hasRole("platform_admin") || workspaceID != "" || (role != "developer" && role != "tenant_admin") {
		return nil
	}
	if targetCustomer == "" {
		if role == "developer" {
			return fmt.Errorf("forbidden: this account belongs to no tenant, so developer without a workspace would make it " +
				"a builder of every tenant; only a platform admin can grant that. Grant developer inside a workspace of your tenant instead")
		}
		return fmt.Errorf("forbidden: this account belongs to no tenant, so tenant_admin without a workspace would make it " +
			"an administrator of every tenant it holds a role in; only a platform admin can grant that. Grant tenant_admin inside a workspace instead")
	}
	if !scopeAll && !slices.Contains(scope, targetCustomer) {
		return fmt.Errorf("forbidden: this account belongs to another tenant, so %[1]s without a workspace would apply to that tenant, "+
			"whose administrators have not granted it. Grant %[1]s inside a workspace of your tenant instead", role)
	}
	return nil
}

// grantRemoval names the identity.user_app_access and user_model_access rows
// a request is about to remove, directly or by deleting what they grant. The
// ids are as the request spelled them.
type grantRemoval struct {
	userID      string // only this account's rows; "" = every account's
	appID       string // the rows granting this application
	modelsOfApp string // the rows granting a model of this application
	modelID     string // the rows granting this model
}

// args are rm's ids as the parameters $1-$4 of grantRemovalLockSQL, which
// casts them to uuid ("" = NULL) and compares uuids, never text: the DELETE
// that follows accepts any spelling of a uuid (upper case, no hyphens), and a
// text comparison missed those — an upper-cased id removed the last grant the
// check had refused in lower case (2026-09-29).
func (rm grantRemoval) args() []any {
	return []any{rm.userID, rm.appID, rm.modelsOfApp, rm.modelID}
}

// grantRemovalLockSQL locks the accounts holding a row rm removes, so that
// removals touching one account run one after the other.
const grantRemovalLockSQL = `
	SELECT u.id::text FROM identity."user" u
	WHERE (NULLIF($1,'') IS NULL OR u.id = NULLIF($1,'')::uuid)
	  AND (EXISTS (SELECT 1 FROM identity.user_app_access ua
	               WHERE ua.user_id = u.id AND ua.application_id = NULLIF($2,'')::uuid)
	       OR EXISTS (SELECT 1 FROM identity.user_model_access um
	                  JOIN core.model m ON m.id = um.model_id
	                  WHERE um.user_id = u.id
	                    AND (m.application_id = NULLIF($3,'')::uuid OR um.model_id = NULLIF($4,'')::uuid)))
	ORDER BY u.id
	FOR NO KEY UPDATE OF u`

// removeGrants runs del — which removes the rows rm names, directly or by
// deleting the application or model they grant (ON DELETE CASCADE). An
// account with no tenant and an unscoped developer grant is narrowed by its
// application and model grants (platformWideBuilderSQL); removing the last of
// them would make it a builder of every tenant, which only a platform admin
// may do (platformWideGrantErr). Such a removal by anyone else used to be
// refused (2026-09-29); now it goes ahead and, in the same transaction, takes
// that developer grant away too (revokeUnnarrowed), so the account ends with
// no builder reach, never platform-wide (decided 2026-09-30). Each grant so
// revoked is audited as its own event, with cause, and returned. A platform
// admin's removal is as it was: it may mean to leave the account
// platform-wide.
//
// The transaction first locks the accounts holding the rows. Checked apart,
// two concurrent removals of an account's last two grants each saw the other
// still there, and the account was left with none (20 of 30 accounts in a
// concurrent test, 2026-09-29); locked, the second sees the first's removal.
// On failure it answers the error itself and returns false.
func (h *handler) removeGrants(ctx context.Context, w http.ResponseWriter, act *actor, rm grantRemoval,
	cause map[string]string, del func(pgx.Tx) error) ([]revokedGrant, bool) {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, false
	}
	defer func() { _ = tx.Rollback(ctx) }()
	platformAdmin := act.hasRole("platform_admin")
	var locked []string
	if !platformAdmin {
		// Deleting an application or a model locks it — and an application
		// its models — before the accounts are read: a grant to it takes a
		// key-share lock on its row, which this waits for, so the accounts
		// read next include every committed grant it will take away, and a
		// grant sent after this waits and then fails. Read unlocked, a grant
		// committed while the delete waited for it was cascaded away from an
		// account the delete had not locked, while a removal of that
		// account's other grant, seeing it still there, left the developer
		// grant: the account ended platform-wide (2026-09-30).
		if rm.userID == "" {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM core.application WHERE id = NULLIF($1,'')::uuid FOR UPDATE`, rm.appID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return nil, false
			}
			if _, err := tx.Exec(ctx, `
				SELECT 1 FROM core.model WHERE application_id = NULLIF($1,'')::uuid OR id = NULLIF($2,'')::uuid
				ORDER BY id FOR UPDATE`, rm.modelsOfApp, rm.modelID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return nil, false
			}
		}
		rows, err := tx.Query(ctx, grantRemovalLockSQL, rm.args()...)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return nil, false
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				jsonErr(w, err, http.StatusInternalServerError)
				return nil, false
			}
			locked = append(locked, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return nil, false
		}
	}
	if err := del(tx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, false
	}
	var revoked []revokedGrant
	if !platformAdmin {
		if revoked, err = revokeUnnarrowed(ctx, tx, locked); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return nil, false
		}
	}
	// The grants it also took are recorded with it (O217).
	if err := h.auditRevoked(ctx, tx, act, revoked, cause); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, false
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, false
	}
	return revoked, true
}

// businessRoles are the operational roles whose whole purpose is to be scoped
// to a workspace: unlike the platform tiers, a NULL-workspace grant of one is
// inert, because actorCanAccessApp resolves access by joining
// role_assignment.workspace_id to the application's workspace.
func isBusinessRole(role string) bool {
	return role == "business_admin" || role == "business_user"
}

// canGrantWorkspaceRole reports whether an actor may grant or revoke role
// inside a specific workspace.
//
// canManageResourceAccess holds developers out of resource decisions on the
// grounds that "developers build within a model, while deciding who may open
// it belongs to whoever owns the tenant". That is still the rule for
// applications and models. It cannot be the rule for business roles, though,
// because it left a developer able to assign business_admin/business_user —
// roleIsAssignableBy has always permitted it — but only unscoped, and an
// unscoped business role grants no application access at all. The capability
// existed and produced users who could not open anything.
//
// So developers may place people in workspaces, and only in workspaces they
// already reach (adminCanAccessWorkspace, checked by the caller), and only
// with the business roles already below their tier. Granting developer or
// tenant_admin inside a workspace stays closed to them, as does app/model
// access itself.
func canGrantWorkspaceRole(actorRoles []string, role string) bool {
	if canManageResourceAccess(actorRoles) {
		return true
	}
	for _, r := range actorRoles {
		if r == "developer" && isBusinessRole(role) {
			return true
		}
	}
	return false
}

func roleIsAssignableBy(actorRoles []string, role string) bool {
	for _, r := range assignableRoles(actorRoles) {
		if r == role {
			return true
		}
	}
	return false
}

// canManageResourceAccess reports whether an actor may grant or revoke access
// to specific applications and models, and workspace-scoped roles — the
// "Resource access" section of the users screen.
//
// A developer may administer users (create, invite, rename, grant the business
// roles below their tier) but not decide who reaches which application or
// model. That is a tenant-shaped decision: developers build within a model,
// while deciding who may open it belongs to whoever owns the tenant.
//
// Enforced here rather than only in the console, because hiding a control is
// not the same as refusing the request behind it.
func canManageResourceAccess(actorRoles []string) bool {
	for _, r := range actorRoles {
		if r == "platform_admin" || r == "tenant_admin" {
			return true
		}
	}
	return false
}

// ── /api/admin/users/{id} ─────────────────────────────────────────────────────

func (h *handler) adminUserAction(w http.ResponseWriter, r *http.Request) {
	// Also handles POST on /api/admin/users/ (trailing slash)
	path := strings.TrimPrefix(r.URL.Path, "/api/admin/users/")
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	// The caller's tier in each tenant (adminTiers): what it may grant,
	// revoke and change in a tenant is decided by the roles it holds there.
	tiers, err := h.loadAdminTiers(ctx, act)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	// POST with no ID = create user
	if r.Method == http.MethodPost && path == "" {
		var body struct {
			Email string `json:"email"`
			// Both are required. Keycloak's realm marks first and last name
			// mandatory, so an account created without them is met with an
			// "Update Account Information" form the moment the invitation is
			// opened — asking the new user for something whoever invited them
			// already knew. DisplayName remains accepted for older callers and
			// is split when the two are not given separately.
			FirstName   string `json:"first_name"`
			LastName    string `json:"last_name"`
			DisplayName string `json:"display_name"`
			Role        string `json:"role"`
			// Optional. A business role only does anything when it is scoped
			// to a workspace, so an invite that assigns one has to be able to
			// say which — otherwise the new user is created with a role that
			// grants no application access.
			WorkspaceID string `json:"workspace_id"`
			// Optional, a platform admin's only: a password the caller
			// hands over instead of an invitation e-mail, on a deployment
			// that sends invitations — for someone who cannot receive
			// e-mail, such as a demo account. The person keeps it
			// (temporary_passwords.go). Without it nothing changes.
			TemporaryPassword bool `json:"temporary_password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		if body.TemporaryPassword && !h.tempPasswords && !tiers.platform {
			jsonErr(w, errTemporaryPasswordPlatformOnly, http.StatusForbidden)
			return
		}
		// withPassword: this account gets a temporary password, not an
		// invitation — on a deployment with no e-mail always, elsewhere when
		// a platform admin asked for one.
		withPassword := h.tempPasswords || body.TemporaryPassword
		// Anyone but a platform admin invites with a role inside a workspace
		// (decided 2026-09-30). An address that already has an account is
		// only ever added that way (addExistingAccount), so an invitation
		// without both used to be answered as done for it, and grant nothing
		// — told apart from a new address by nothing but that nothing
		// happened. Refused here, before the address is looked at, alike for
		// both.
		if !tiers.platform && (body.Role == "" || body.WorkspaceID == "") {
			jsonErr(w, errInviteNeedsRoleAndWorkspace, http.StatusBadRequest)
			return
		}
		if body.Role != "" && !roleIsGrantableBy(act.Roles, body.Role) {
			jsonErr(w, fmt.Errorf("forbidden: you may not assign the %q role", body.Role), http.StatusForbidden)
			return
		}
		// The new account belongs to the tenant of the workspace it is
		// invited into — whoever invites it, a platform admin too (decided
		// 2026-09-30): a platform admin's used to belong to no tenant, and a
		// tenant admin's to the first of its tenants, whichever workspace it
		// was given. A platform admin's with no workspace belongs to none.
		// tierRoles is the caller's tier there (adminTiers).
		customerID := ""
		tierRoles := tiers.rolesIn("")
		if body.WorkspaceID != "" {
			// Same checks the standalone grant endpoint applies, for the
			// same reason: creating a user is not a way around them.
			if body.Role == "" {
				jsonErr(w, fmt.Errorf("workspace_id given without a role"), http.StatusBadRequest)
				return
			}
			customerID = h.customerOfWorkspace(ctx, body.WorkspaceID)
			if customerID == "" && tiers.platform {
				jsonErr(w, fmt.Errorf("workspace not found"), http.StatusBadRequest)
				return
			}
			if customerID == "" || !tiers.inScope(customerID) {
				jsonErr(w, fmt.Errorf("forbidden: workspace is outside your tenant scope"), http.StatusForbidden)
				return
			}
			tierRoles = tiers.rolesIn(customerID)
			if !roleIsGrantableBy(tierRoles, body.Role) {
				jsonErr(w, fmt.Errorf("forbidden: you may not assign the %q role in this workspace's tenant", body.Role), http.StatusForbidden)
				return
			}
			if !canGrantWorkspaceRole(tierRoles, body.Role) {
				jsonErr(w, fmt.Errorf("forbidden: you may not grant the %q role inside a workspace", body.Role), http.StatusForbidden)
				return
			}
		}
		// Given developer or tenant_admin with no workspace, an account of
		// no tenant would be platform-wide, which only a platform admin may
		// make (and only a platform admin gets this far without one).
		if body.Role != "" {
			if err := platformWideGrantErr(act, body.Role, body.WorkspaceID, customerID, tiers.all, tiers.ids()); err != nil {
				jsonErr(w, err, http.StatusForbidden)
				return
			}
			if err := dedicatedGrantErr(ctx, body.Role, body.WorkspaceID, customerID); err != nil {
				jsonErr(w, err, http.StatusForbidden)
				return
			}
		}
		if body.Email == "" {
			jsonErr(w, fmt.Errorf("email is required"), http.StatusBadRequest)
			return
		}
		if reservedAddress(body.Email) {
			jsonErr(w, fmt.Errorf("that address is reserved and cannot be invited"), http.StatusBadRequest)
			return
		}
		firstName, lastName := strings.TrimSpace(body.FirstName), strings.TrimSpace(body.LastName)
		if firstName == "" && lastName == "" {
			firstName, lastName = keycloak.SplitDisplayName(body.DisplayName)
		}
		if firstName == "" || lastName == "" {
			jsonErr(w, fmt.Errorf("first_name and last_name are both required: Keycloak asks the invited user "+
				"for whichever is missing before they can finish signing in"), http.StatusBadRequest)
			return
		}
		if body.DisplayName == "" {
			body.DisplayName = firstName + " " + lastName
		}
		// A refused invitation is listed under the name it was given.
		ctx = context.WithValue(ctx, inviteNameKey{}, strings.TrimSpace(body.DisplayName))
		// The tenant's plan may cap its users. The tenant is the admin's
		// own scope, the routed one, or the workspace the role goes into;
		// a platform-level creation with none of those is not capped. Only
		// an account new to the tenant counts (decided 2026-10-06): giving
		// an existing member another role adds nobody, and used to be
		// refused at the cap.
		capCID := firstNonEmpty(customerID, tenantdb.TenantFrom(ctx), h.customerOfWorkspace(ctx, body.WorkspaceID))
		withinCap := func(accountID string) bool {
			if capCID == "" || h.plans == nil {
				return true
			}
			if accountID != "" {
				var member bool
				if err := h.db.QueryRow(ctx, `
					SELECT u.customer_id IS NOT DISTINCT FROM $2::uuid
					    OR EXISTS (SELECT 1 FROM identity.role_assignment ra JOIN core.workspace w ON w.id = ra.workspace_id
					               WHERE ra.user_id = u.id AND w.customer_id = $2::uuid)
					FROM identity."user" u WHERE u.id = $1::uuid`, accountID, capCID).Scan(&member); err == nil && member {
					return true
				}
			}
			if err := h.plans.CheckUsers(ctx, h.db.For(ctx), capCID, 1); err != nil {
				h.jsonLimitErr(w, err)
				return false
			}
			return true
		}

		// An address that already has an account — by e-mail, compared
		// case-insensitively, or by the subject a creation here resolves to
		// — is added to the caller's tenant, never adopted, by anyone but a
		// platform admin (addExistingAccount). Everything above is checked
		// first, alike for both, so the answers do not tell them apart —
		// but for the cap, which an existing member of the tenant never
		// meets.
		platformCreator := act.hasRole("platform_admin")
		if !platformCreator {
			existingID, err := h.existingAccountID(ctx, body.Email, "admin-created-"+body.Email)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if existingID != "" {
				if !withinCap(existingID) {
					return
				}
				h.addExistingAccount(ctx, w, act, tierRoles, existingID, body.Email, body.Role, body.WorkspaceID)
				return
			}
		}
		if !withinCap("") {
			return
		}

		// Resolve the subject this user will authenticate as.
		//
		// The synthetic "admin-created-<email>" form below is a DEV-ONLY
		// arrangement: resolveDevActor accepts it as an X-Dev-User persona.
		// Under JWKS validation the subject in a real token is a UUID minted
		// by Keycloak, so a synthetic one matches nothing and the account is
		// unusable — silently, because the console reports success either way.
		// Outside dev mode, therefore, provisioning must actually happen.
		sub := "admin-created-" + body.Email
		createdInKeycloak := false
		if h.kc == nil && !h.devMode {
			jsonErr(w, fmt.Errorf("identity provider is not configured: cannot create a user who would be able to sign in "+
				"(set KEYCLOAK_ADMIN_CLIENT_ID and KEYCLOAK_ADMIN_CLIENT_SECRET)"), http.StatusServiceUnavailable)
			return
		}
		// An account may already exist from a previous attempt that failed
		// after this point; adopt it rather than erroring, and do not delete
		// it during cleanup since this request did not create it.
		existing := ""
		if h.kc != nil {
			var err error
			existing, err = h.kc.FindUserByEmail(ctx, body.Email)
			if err != nil {
				jsonErr(w, fmt.Errorf("look up identity provider account: %w", err), http.StatusBadGateway)
				return
			}
			// The identity provider may know the address under an account the
			// application stores with another e-mail: the same, by subject.
			if existing != "" && !platformCreator {
				existingID, err := h.existingAccountID(ctx, "", existing)
				if err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
				if existingID != "" {
					h.addExistingAccount(ctx, w, act, tierRoles, existingID, body.Email, body.Role, body.WorkspaceID)
					return
				}
			}
		}
		// With a database per tenant, the lookups above saw this database
		// only; another may hold the person (identityHeldIn). Then they are
		// added here as a member, never adopted (addMemberFromElsewhere):
		// the control plane and every dedicated tenant are reachable homes of
		// one person (tenantRouting). Someone with platform reach in the
		// control plane is changed only by a platform admin, as in one
		// database (addExistingAccount). A platform admin's creation for
		// someone another database holds adopts as it does in one database,
		// and the row gets no tenant: its tenant is in another database, and
		// this one's admin would own it. Refusals get the answer a new
		// invitation gets; a platform admin is told why.
		lookupSub := sub
		if h.kc != nil {
			lookupSub = existing
		}
		held, heldSub, err := h.identityHeldIn(ctx, body.Email, lookupSub)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// heldElsewhere: a platform admin adds someone another database
		// holds — under their own subject, with nothing on their
		// identity-provider account and no set-password e-mail: they have
		// one already.
		heldElsewhere := false
		if held != heldNowhere {
			memberSub := heldSub
			if h.kc != nil {
				memberSub = existing
			}
			switch {
			case memberSub == "" && platformCreator:
				jsonErr(w, errors.New(heldElsewhereRefusal), http.StatusConflict)
				return
			case memberSub == "":
				h.refuseExistingAccount(ctx, w, act, "", body.Email, body.Role, body.WorkspaceID, heldElsewhereRefusal)
				return
			case platformCreator:
				customerID, heldElsewhere, sub = "", true, memberSub
			case h.controlPresenceOf(ctx, memberSub).platformReach:
				h.refuseExistingAccount(ctx, w, act, "", body.Email, body.Role, body.WorkspaceID,
					"a platform admin or platform-wide builder is modified only by a platform admin")
				return
			default:
				h.addMemberFromElsewhere(ctx, w, act, tierRoles, memberSub, body.Email, body.Role, body.WorkspaceID)
				return
			}
		}
		if h.kc != nil && !heldElsewhere {
			if existing == "" {
				existing, err = h.kc.CreateUser(ctx, body.Email, firstName, lastName)
				if err != nil {
					jsonErr(w, fmt.Errorf("create identity provider account: %w", err), http.StatusBadGateway)
					return
				}
				createdInKeycloak = true
			}
			sub = existing
		}

		// Undo the identity-provider side of a half-finished creation. Without
		// this, a failure below strands an account that can authenticate but
		// resolves to no application user — and nothing in the console shows it.
		abort := func(status int, err error) {
			if createdInKeycloak {
				if delErr := h.kc.DeleteUser(ctx, sub); delErr != nil {
					h.log.Error().Err(delErr).Str("email", body.Email).
						Msg("could not remove identity provider account after a failed user creation; it is now an orphan")
				}
			}
			jsonErr(w, err, status)
		}

		if h.kc != nil && body.Role != "" && !heldElsewhere {
			if err := h.kc.AssignRealmRole(ctx, sub, body.Role); err != nil {
				abort(http.StatusBadGateway, fmt.Errorf("assign role in identity provider: %w", err))
				return
			}
		}

		// customerID is the tenant of a NEW account only. An account this
		// adopts (a platform admin creating over an address that already has
		// one, or a retry of a half-finished creation) keeps its own:
		// filling in one it has none of turned a platform-wide builder into
		// one tenant's developer, took an unscoped tenant_admin's
		// administration of its other tenants away, and handed the account
		// to the invited workspace's tenant admin to delete (2026-09-30).
		// Migration 102 leaves the same accounts alone for the same reason.
		// accountCustomer is what the account belongs to afterwards, and
		// insertedRow whether this request made the row (xmax is 0 on a
		// row an INSERT ... ON CONFLICT inserted, set on one it updated).
		var userID, accountCustomer string
		var insertedRow bool
		if err := h.db.QueryRow(ctx, `
			INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
			VALUES ($1, $2, $3, NULLIF($4, '')::uuid)
			ON CONFLICT (keycloak_sub) DO UPDATE
			SET email=EXCLUDED.email, display_name=EXCLUDED.display_name
			RETURNING id::text, COALESCE(customer_id::text, ''), (xmax = 0)
		`, sub, body.Email, body.DisplayName, customerID).Scan(&userID, &accountCustomer, &insertedRow); err != nil {
			abort(http.StatusInternalServerError, err)
			return
		}
		// A row this request did not make is an existing account's — one
		// made at the same moment for another tenant, say — and is given
		// tenant_admin only as addExistingAccount gives it.
		if !insertedRow && body.WorkspaceID != "" {
			if err := tenantAdminGrantErr(act, body.Role, customerID, accountCustomer); err != nil {
				h.refuseExistingAccount(ctx, w, act, userID, body.Email, body.Role, body.WorkspaceID, err.Error())
				return
			}
		}
		// The directory is what routes this person to their database on
		// their next request.
		h.noteUser(ctx, sub, body.Email)
		// grantedRoleID is the role row this request added ("" when the
		// account held it already), which a failed invitation takes back.
		var grantedRoleID string
		if body.Role != "" {
			// assigned_by records who made the grant, as sign-up and the
			// identity service do: it is what tells a platform admin's grant
			// from anyone else's afterwards.
			_ = h.db.QueryRow(ctx, `
				INSERT INTO identity.role_assignment (user_id, role, workspace_id, assigned_by)
				VALUES ($1::uuid, $2::identity.user_role, NULLIF($3,'')::uuid, (SELECT id FROM identity.user WHERE id = NULLIF($4,'')::uuid))
				ON CONFLICT DO NOTHING
				RETURNING id::text
			`, userID, body.Role, body.WorkspaceID, act.UserID).Scan(&grantedRoleID)
		}

		// The invitation is what makes the account reachable: creation sets no
		// password, so until the recipient completes it they cannot sign in.
		// A failure here therefore rolls the whole thing back rather than
		// reporting a success that leaves an account nobody can use. On a
		// deployment without e-mail a temporary password, which the caller
		// hands over, does instead; an account that already signs in its
		// own way gets none (temporaryPasswordFor).
		invited := false
		temporaryPassword := ""
		if h.kc != nil && !heldElsewhere {
			var err error
			hint := "check the realm's SMTP settings (a deployment with no e-mail sets TEMPORARY_PASSWORDS=true instead)"
			if withPassword {
				// A platform admin's, where invitations are sent, is kept
				// (setGeneratedPassword); one on a deployment with no
				// e-mail is replaced at the first sign-in.
				temporaryPassword, err = h.temporaryPasswordFor(ctx, userID, sub, createdInKeycloak, !h.tempPasswords)
				hint = "the temporary password could not be set"
			} else {
				err = h.sendInvitation(ctx, sub, h.adminInvitation(ctx, act, customerID))
			}
			if err != nil {
				// Only what this request made is undone: an account it
				// adopted was someone's before, with what they authored —
				// deleting its row cut the person off (2026-09-30). It
				// loses only the role this invitation gave it.
				if insertedRow {
					_, _ = h.db.Exec(ctx, `DELETE FROM identity.user WHERE id=$1::uuid`, userID)
				} else if grantedRoleID != "" {
					_, _ = h.db.Exec(ctx, `DELETE FROM identity.role_assignment WHERE id=$1::uuid`, grantedRoleID)
				}
				abort(http.StatusBadGateway, fmt.Errorf("%w — no user was created; %s", err, hint))
				return
			}
			invited = !withPassword
		}

		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserCreated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "identity_user", ResourceID: userID,
			Metadata: map[string]string{"email": body.Email, "role": body.Role, "workspace_id": body.WorkspaceID,
				"customer_id": accountCustomer, "invited": strconv.FormatBool(invited),
				"temporary_password": strconv.FormatBool(temporaryPassword != "")},
		})
		out := map[string]any{"id": userID, "status": "created", "invited": invited}
		if temporaryPassword != "" {
			out["temporary_password"] = temporaryPassword
		}
		jsonOK(w, out)
		return
	}

	// Split path into all segments: "{id}", "{id}/roles", "{id}/roles/{role}",
	// "{id}/access/apps/{appId}", "{id}/access/models/{modelId}"
	parts := strings.Split(path, "/")
	userID := parts[0]
	if userID == "" {
		jsonErr(w, fmt.Errorf("user id required"), http.StatusBadRequest)
		return
	}
	// A platform admin's stand-in in a tenant's database is no account of
	// the tenant's, for anyone: the platform admin's is in the control plane.
	if h.isStandIn(ctx, userID) {
		jsonErr(w, fmt.Errorf("user not found"), http.StatusNotFound)
		return
	}
	// A refused invitation the tenant's list shows as a pending person
	// (refusedInvitations) is deleted as that person would be, by an
	// administrator of its tenant.
	if len(parts) == 1 && r.Method == http.MethodDelete {
		if tag, err := h.db.Exec(ctx, `
			DELETE FROM identity.refused_invitation
			WHERE id = CASE WHEN $1 ~* `+writeguard.UUIDPatternSQL+` THEN $1::uuid END AND customer_id::text = ANY($2)`,
			userID, tiers.ids()); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if tag.RowsAffected() > 0 {
			jsonOK(w, map[string]string{"status": "deleted"})
			return
		}
	}
	canTouchUser, err := h.userInTiers(ctx, tiers, userID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !canTouchUser {
		jsonErr(w, fmt.Errorf("forbidden: user is outside your tenant scope"), http.StatusForbidden)
		return
	}

	// A platform admin may only be modified by another platform admin —
	// developers and tenant admins can see them but never edit, re-role,
	// change access for, or delete them.
	// The same holds for a platform-wide builder (platformWideBuilderSQL),
	// which only a platform admin makes (platformWideGrantErr): a tenant
	// admin whose member it also was could otherwise narrow it to the
	// tenant's own applications for good — only a platform admin can undo
	// that (removeGrants) — re-role, rename or delete it.
	if r.Method != http.MethodGet && !act.hasRole("platform_admin") {
		var targetIsPlatformAdmin, targetIsPlatformWide bool
		if err := h.db.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM identity.role_assignment WHERE user_id=$1::uuid AND role='platform_admin'),
			       `+platformWideBuilderSQL("$1::uuid"), userID).Scan(&targetIsPlatformAdmin, &targetIsPlatformWide); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// In a tenant's database the control plane says it (platformReachOf).
		var targetSub string
		_ = h.db.QueryRow(ctx, `SELECT keycloak_sub FROM identity.user WHERE id::text = $1`, userID).Scan(&targetSub)
		if reach, err := h.platformReachOf(ctx, []string{targetSub}); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		} else if reach[targetSub] {
			targetIsPlatformAdmin = true
		}
		if targetIsPlatformAdmin {
			jsonErr(w, fmt.Errorf("forbidden: only a platform admin can modify a platform admin"), http.StatusForbidden)
			return
		}
		if targetIsPlatformWide {
			jsonErr(w, fmt.Errorf("forbidden: this account is a platform-wide builder (developer with no tenant and no workspace); "+
				"only a platform admin can modify it"), http.StatusForbidden)
			return
		}
	}

	// DELETE /api/admin/users/{id}/tenant-access — take away everything an
	// account whose home is elsewhere holds in the caller's tenant.
	if len(parts) == 2 && parts[1] == "tenant-access" && r.Method == http.MethodDelete {
		h.adminRemoveFromTenant(ctx, w, act, tiers, userID)
		return
	}

	// POST /api/admin/users/{id}/invite — resend the set-your-password email
	if len(parts) == 2 && parts[1] == "invite" && r.Method == http.MethodPost {
		// The sign-in account is its own tenant's (accountPermissionsFor).
		if !h.accountActionAllowed(ctx, w, act, tiers, userID, "re-invite",
			func(p accountPermissions) bool { return p.Reinvite }) {
			return
		}
		if h.kc == nil {
			jsonErr(w, fmt.Errorf("identity provider is not configured; cannot send invitations"), http.StatusServiceUnavailable)
			return
		}
		var inviteSub, inviteEmail, inviteTenant string
		if err := h.db.QueryRow(ctx,
			`SELECT keycloak_sub, email, COALESCE(customer_id::text, '') FROM identity.user WHERE id=$1::uuid`, userID,
		).Scan(&inviteSub, &inviteEmail, &inviteTenant); err != nil {
			jsonErr(w, fmt.Errorf("user not found"), http.StatusNotFound)
			return
		}
		// Users predating identity-provider provisioning carry a synthetic
		// subject and have no account to invite. Say so plainly rather than
		// letting Keycloak fail on a subject it has never seen.
		if strings.HasPrefix(inviteSub, "admin-created-") {
			jsonErr(w, fmt.Errorf("this user has no identity provider account (created before provisioning existed); "+
				"delete and re-create them to issue an invitation"), http.StatusConflict)
			return
		}
		if err := h.sendInvitation(ctx, inviteSub, h.adminInvitation(ctx, act, inviteTenant)); err != nil {
			jsonErr(w, fmt.Errorf("%w — check the realm's SMTP settings", err), http.StatusBadGateway)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "identity_user", ResourceID: userID,
			Metadata: map[string]string{"action": "invitation_resent", "email": inviteEmail},
		})
		jsonOK(w, map[string]string{"status": "invited", "email": inviteEmail})
		return
	}

	// POST /api/admin/users/{id}/temporary-password — a new temporary
	// password, on a deployment without e-mail (adminTemporaryPassword).
	if len(parts) == 2 && parts[1] == "temporary-password" && r.Method == http.MethodPost {
		h.adminTemporaryPassword(ctx, w, act, tiers, userID)
		return
	}

	// GET /api/admin/users/{id}/api-tokens and DELETE …/api-tokens/{token}:
	// the person's API tokens, and stopping one (adminUserAPITokens, O140).
	if len(parts) >= 2 && parts[1] == "api-tokens" {
		h.adminUserAPITokens(ctx, w, r, act, tiers, userID, parts[2:])
		return
	}

	// POST /api/admin/users/{id}/disable and /enable — suspend an account,
	// or let it sign in again (adminSetAccountEnabled).
	// DELETE /api/admin/users/{id}/two-step — a lost phone (adminResetTwoStep).
	if len(parts) == 2 && parts[1] == "two-step" && r.Method == http.MethodDelete {
		h.adminResetTwoStep(ctx, w, act, tiers, userID)
		return
	}
	if len(parts) == 2 && (parts[1] == "disable" || parts[1] == "enable") && r.Method == http.MethodPost {
		h.adminSetAccountEnabled(ctx, w, act, tiers, userID, parts[1] == "enable")
		return
	}

	// POST /api/admin/users/{id}/roles — add a role (optionally scoped to a workspace)
	if len(parts) == 2 && parts[1] == "roles" && r.Method == http.MethodPost {
		var body struct {
			Role        string `json:"role"`
			WorkspaceID string `json:"workspace_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Role == "" {
			jsonErr(w, fmt.Errorf("role required"), http.StatusBadRequest)
			return
		}
		if !roleIsGrantableBy(act.Roles, body.Role) {
			jsonErr(w, fmt.Errorf("forbidden: you may not assign the %q role", body.Role), http.StatusForbidden)
			return
		}
		// The caller's tier where the grant applies decides (adminTiers):
		// the workspace's tenant, or — with no workspace — the account's own.
		var tierRoles []string
		var wsCustomer string
		if body.WorkspaceID != "" {
			// A workspace-scoped grant is resource access, not a platform
			// role — it decides which workspace someone reaches. Developers
			// are admitted for business roles only; see canGrantWorkspaceRole.
			wsCustomer = h.customerOfWorkspace(ctx, body.WorkspaceID)
			if wsCustomer == "" || !tiers.inScope(wsCustomer) {
				jsonErr(w, fmt.Errorf("forbidden: workspace is outside your tenant scope"), http.StatusForbidden)
				return
			}
			tierRoles = tiers.rolesIn(wsCustomer)
			if !roleIsGrantableBy(tierRoles, body.Role) {
				jsonErr(w, fmt.Errorf("forbidden: you may not assign the %q role in this workspace's tenant", body.Role), http.StatusForbidden)
				return
			}
			if !canGrantWorkspaceRole(tierRoles, body.Role) {
				jsonErr(w, fmt.Errorf("forbidden: you may not grant the %q role inside a workspace", body.Role), http.StatusForbidden)
				return
			}
		}
		var targetCustomer string
		if err := h.db.QueryRow(ctx, `SELECT COALESCE(customer_id::text, '') FROM identity.user WHERE id=$1::uuid`, userID).Scan(&targetCustomer); err != nil {
			jsonErr(w, fmt.Errorf("user not found"), http.StatusNotFound)
			return
		}
		if err := platformWideGrantErr(act, body.Role, body.WorkspaceID, targetCustomer, tiers.all, tiers.ids()); err != nil {
			jsonErr(w, err, http.StatusForbidden)
			return
		}
		if err := dedicatedGrantErr(ctx, body.Role, body.WorkspaceID, targetCustomer); err != nil {
			jsonErr(w, err, http.StatusForbidden)
			return
		}
		if body.WorkspaceID != "" {
			if err := tenantAdminGrantErr(act, body.Role, wsCustomer, targetCustomer); err != nil {
				jsonErr(w, err, http.StatusForbidden)
				return
			}
		}
		// Any role in a new tenant's workspace makes an account with no
		// tenant and tenant_admin without a workspace that tenant's
		// administrator (customerlessAdminGainsTenant), which only a
		// platform admin decides.
		if body.WorkspaceID != "" && !slices.Contains(tierRoles, "platform_admin") {
			gains, err := h.customerlessAdminGainsTenant(ctx, userID, body.WorkspaceID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if gains {
				jsonErr(w, fmt.Errorf("forbidden: %s", customerlessAdminRefusal), http.StatusForbidden)
				return
			}
		}
		// Of an account whose home is elsewhere, only what it holds in the
		// caller's tenant is the caller's: a grant with no workspace is not.
		if body.WorkspaceID == "" && !act.hasRole("platform_admin") && !accountIsCallers(targetCustomer, tiers.all, tiers.ids()) {
			jsonErr(w, fmt.Errorf("forbidden: this account does not belong to your tenant, so a role without a workspace is not yours to give it. "+
				"Grant %s inside a workspace of your tenant instead", body.Role), http.StatusForbidden)
			return
		}
		if body.WorkspaceID == "" && !roleIsGrantableBy(tiers.rolesIn(targetCustomer), body.Role) {
			jsonErr(w, fmt.Errorf("forbidden: you may not assign the %q role in this account's tenant", body.Role), http.StatusForbidden)
			return
		}
		if !h.platformAccountRolesAllowed(ctx, w, act, tiers, userID) {
			return
		}
		// The grant and its record commit together (O217).
		execErr := h.guardNothing(ctx, func(tx pgx.Tx) error {
			var err error
			if body.WorkspaceID != "" {
				_, err = tx.Exec(ctx, `
					INSERT INTO identity.role_assignment (user_id, role, workspace_id, assigned_by)
					VALUES ($1::uuid, $2::identity.user_role, $3::uuid, (SELECT id FROM identity.user WHERE id = NULLIF($4,'')::uuid))
					ON CONFLICT DO NOTHING
				`, userID, body.Role, body.WorkspaceID, act.UserID)
			} else {
				_, err = tx.Exec(ctx, `
					INSERT INTO identity.role_assignment (user_id, role, assigned_by)
					VALUES ($1::uuid, $2::identity.user_role, (SELECT id FROM identity.user WHERE id = NULLIF($3,'')::uuid))
					ON CONFLICT DO NOTHING
				`, userID, body.Role, act.UserID)
			}
			if err != nil {
				return err
			}
			return auditlog.Write(ctx, tx, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserRoleGranted,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ResourceType: "identity_user", ResourceID: userID,
				Metadata: map[string]string{"role": body.Role, "workspace_id": body.WorkspaceID},
			})
		}, nil)
		if execErr != nil {
			jsonErr(w, execErr, http.StatusInternalServerError)
			return
		}
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	// DELETE /api/admin/users/{id}/roles/{role}[?workspace_id=...] — remove a role
	if len(parts) == 3 && parts[1] == "roles" && r.Method == http.MethodDelete {
		role := parts[2]
		wsID := r.URL.Query().Get("workspace_id")
		if !roleIsGrantableBy(act.Roles, role) {
			jsonErr(w, fmt.Errorf("forbidden: you may not remove the %q role", role), http.StatusForbidden)
			return
		}
		// The tenant whose administrators a tenant_admin revocation counts
		// against (revokeRole): the workspace's, or with none the account's
		// own. A platform admin's revocations are not counted.
		guardTenant := ""
		if wsID != "" {
			// Symmetric with the grant above: revoking workspace-scoped access
			// is the same decision as granting it, by the caller's tier in the
			// workspace's tenant (adminTiers).
			if !canGrantWorkspaceRole(act.Roles, role) {
				jsonErr(w, fmt.Errorf("forbidden: you may not remove the %q role from a workspace", role), http.StatusForbidden)
				return
			}
			wsCustomer := h.customerOfWorkspace(ctx, wsID)
			if wsCustomer == "" || !tiers.inScope(wsCustomer) {
				jsonErr(w, fmt.Errorf("forbidden: workspace is outside your tenant scope"), http.StatusForbidden)
				return
			}
			if tierRoles := tiers.rolesIn(wsCustomer); !roleIsGrantableBy(tierRoles, role) || !canGrantWorkspaceRole(tierRoles, role) {
				jsonErr(w, fmt.Errorf("forbidden: you may not remove the %q role in this workspace's tenant", role), http.StatusForbidden)
				return
			}
			if !tiers.platform {
				guardTenant = wsCustomer
			}
		} else if !act.hasRole("platform_admin") {
			// A role held with no workspace applies to the account's own
			// tenant (or, with none, beyond any one tenant): of an account
			// whose home is elsewhere it is not the caller's to take away
			// (accountPermissionsFor).
			var targetCustomer string
			if err := h.db.QueryRow(ctx, `SELECT COALESCE(customer_id::text, '') FROM identity.user WHERE id=$1::uuid`, userID).Scan(&targetCustomer); err != nil {
				jsonErr(w, fmt.Errorf("user not found"), http.StatusNotFound)
				return
			}
			if !accountIsCallers(targetCustomer, tiers.all, tiers.ids()) {
				jsonErr(w, fmt.Errorf("forbidden: this account does not belong to your tenant, so a role it holds without a workspace "+
					"is not yours to remove. Remove its roles in your workspaces, or remove it from your tenant"), http.StatusForbidden)
				return
			}
			if !roleIsGrantableBy(tiers.rolesIn(targetCustomer), role) {
				jsonErr(w, fmt.Errorf("forbidden: you may not remove the %q role in this account's tenant", role), http.StatusForbidden)
				return
			}
			guardTenant = targetCustomer
		}
		// The same lock-yourself-out hazard as self-deletion, reached through
		// the other control on the same screen: a platform_admin removing
		// their own platform_admin grant, or a tenant_admin its own
		// tenant_admin with no developer grant beside it — and for the sole
		// platform admin that ends user administration for the whole
		// deployment as surely as deleting the account would. Stated as "your
		// last admin-capable grant" rather than naming a role, so it keeps
		// holding if the assignable-role matrix changes.
		var keepsAdminAccess bool
		if err := h.db.QueryRow(ctx, `
			SELECT $1::uuid <> $2::uuid OR EXISTS (
			    SELECT 1 FROM identity.role_assignment
			    WHERE user_id=$2::uuid
			      AND role IN ('developer','platform_admin','tenant_admin')
			      AND NOT (role=$3::identity.user_role
			               AND workspace_id IS NOT DISTINCT FROM NULLIF($4,'')::uuid)
			)
		`, userID, act.UserID, role, wsID).Scan(&keepsAdminAccess); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !keepsAdminAccess {
			jsonErr(w, fmt.Errorf("you cannot remove your own %q role: it is what grants you user administration; "+
				"ask another administrator to do it", role), http.StatusForbidden)
			return
		}

		if !h.platformAccountRolesAllowed(ctx, w, act, tiers, userID) {
			return
		}
		if role != "tenant_admin" {
			guardTenant = ""
		}
		revokedRecord := func(tx pgx.Tx) error {
			return auditlog.Write(ctx, tx, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserRoleRevoked,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ResourceType: "identity_user", ResourceID: userID,
				Metadata: map[string]string{"role": role, "workspace_id": wsID},
			})
		}
		if execErr := h.revokeRole(ctx, userID, role, wsID, guardTenant, revokedRecord); execErr != nil {
			if errors.Is(execErr, errLastTenantAdmin) {
				jsonErr(w, execErr, http.StatusConflict)
				return
			}
			jsonErr(w, execErr, http.StatusInternalServerError)
			return
		}
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	// POST/DELETE /api/admin/users/{id}/access/apps/{appId}
	if len(parts) == 4 && parts[1] == "access" && parts[2] == "apps" {
		if !canManageResourceAccess(act.Roles) {
			jsonErr(w, fmt.Errorf("forbidden: you may not manage resource access"), http.StatusForbidden)
			return
		}
		// Deciding who opens an application is its tenant's administrator's
		// (adminTiers): an application grant, or a developer tier, in its
		// tenant is no part of it.
		appID := parts[3]
		if !tiers.tenantAdminOf(h.customerOfApplication(ctx, appID)) {
			jsonErr(w, fmt.Errorf("forbidden: app is outside your tenant scope: only a tenant admin of its tenant manages access to it"), http.StatusForbidden)
			return
		}
		var event auditlog.EventType
		var revoked []revokedGrant
		switch r.Method {
		case http.MethodPost:
			if _, err := h.db.Exec(ctx, `
				INSERT INTO identity.user_app_access (user_id, application_id)
				VALUES ($1::uuid, $2::uuid) ON CONFLICT DO NOTHING
			`, userID, appID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			event = auditlog.EventUserAppAccessGranted
		case http.MethodDelete:
			var ok bool
			revoked, ok = h.removeGrants(ctx, w, act, grantRemoval{userID: userID, appID: appID},
				map[string]string{"cause": "app_access_revoked", "application_id": appID},
				func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `
						DELETE FROM identity.user_app_access WHERE user_id=$1::uuid AND application_id=$2::uuid
					`, userID, appID)
					return err
				})
			if !ok {
				return
			}
			event = auditlog.EventUserAppAccessRevoked
		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: event,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ApplicationID: appID, ResourceType: "identity_user", ResourceID: userID,
			Metadata: map[string]string{"application_id": appID},
		})
		jsonOK(w, withRevoked(map[string]any{"status": "ok"}, revoked))
		return
	}

	// POST/DELETE /api/admin/users/{id}/access/models/{modelId}
	if len(parts) == 4 && parts[1] == "access" && parts[2] == "models" {
		if !canManageResourceAccess(act.Roles) {
			jsonErr(w, fmt.Errorf("forbidden: you may not manage resource access"), http.StatusForbidden)
			return
		}
		modelID := parts[3]
		if !tiers.tenantAdminOf(h.customerOfModel(ctx, modelID)) {
			jsonErr(w, fmt.Errorf("forbidden: model is outside your tenant scope: only a tenant admin of its tenant manages access to it"), http.StatusForbidden)
			return
		}
		var event auditlog.EventType
		var revoked []revokedGrant
		switch r.Method {
		case http.MethodPost:
			if _, err := h.db.Exec(ctx, `
				INSERT INTO identity.user_model_access (user_id, model_id)
				VALUES ($1::uuid, $2::uuid) ON CONFLICT DO NOTHING
			`, userID, modelID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			event = auditlog.EventUserModelAccessGranted
		case http.MethodDelete:
			var ok bool
			revoked, ok = h.removeGrants(ctx, w, act, grantRemoval{userID: userID, modelID: modelID},
				map[string]string{"cause": "model_access_revoked", "model_id": modelID},
				func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `
						DELETE FROM identity.user_model_access WHERE user_id=$1::uuid AND model_id=$2::uuid
					`, userID, modelID)
					return err
				})
			if !ok {
				return
			}
			event = auditlog.EventUserModelAccessRevoked
		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		var appID string
		_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: event,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ApplicationID: appID, ResourceType: "identity_user", ResourceID: userID,
			Metadata: map[string]string{"model_id": modelID},
		})
		jsonOK(w, withRevoked(map[string]any{"status": "ok"}, revoked))
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Email       string `json:"email"`
			DisplayName string `json:"display_name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		// Name and address are the account's, so its own tenant's
		// (accountPermissionsFor).
		if !h.accountActionAllowed(ctx, w, act, tiers, userID, "rename",
			func(p accountPermissions) bool { return p.Rename }) {
			return
		}

		// The address is the sign-in identity in the identity provider, and
		// this endpoint only ever wrote the application's copy. Changing it
		// here would leave the account signing in under the old address while
		// the console displayed the new one, and invitations would go to
		// whichever the provider still held. Rejected rather than silently
		// ignored, so a caller that tries is told why.
		var currentEmail string
		if err := h.db.QueryRow(ctx, `SELECT email FROM identity.user WHERE id=$1::uuid`, userID).Scan(&currentEmail); err != nil {
			jsonErr(w, fmt.Errorf("user not found"), http.StatusNotFound)
			return
		}
		if body.Email != "" && body.Email != currentEmail {
			jsonErr(w, fmt.Errorf("email cannot be changed: it is the sign-in identity; "+
				"delete this user and invite them at the new address"), http.StatusBadRequest)
			return
		}

		// display_name only. The previous statement also wrote email=$2, so a
		// request carrying just a display name blanked the address — the
		// column is NOT NULL but "" satisfies it, which would have broken
		// sign-in for that user with nothing to show why.
		if body.DisplayName != "" {
			if _, err := h.db.Exec(ctx, `UPDATE identity.user SET display_name=$2 WHERE id=$1::uuid`,
				userID, body.DisplayName); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserUpdated,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ResourceType: "identity_user", ResourceID: userID,
				Metadata: map[string]string{"display_name": body.DisplayName},
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})

	case http.MethodDelete:
		// Deleting your own account is not undoable from the console: the
		// application row and the identity-provider account both go, and the
		// session that asked for it no longer resolves to anyone. For the sole
		// platform admin — the shape a fresh deployment starts in — that locks
		// everyone out of user administration permanently, with no path back
		// through the product. Another administrator can always do it instead.
		//
		// Compared as uuid rather than as text: the ::uuid casts below accept
		// uppercase, braced and unhyphenated spellings of the same id, so a
		// string comparison here would miss a self-delete written any of those
		// ways while the DELETE still found the row.
		var isSelf bool
		if err := h.db.QueryRow(ctx, `SELECT $1::uuid = $2::uuid`, userID, act.UserID).Scan(&isSelf); err != nil {
			jsonErr(w, fmt.Errorf("invalid user id"), http.StatusBadRequest)
			return
		}
		if isSelf {
			jsonErr(w, fmt.Errorf("you cannot delete your own account; ask another administrator to remove it"),
				http.StatusForbidden)
			return
		}
		// The account, and its identity-provider account, are its own
		// tenant's to delete (accountPermissionsFor): an account of another
		// tenant, or of none, is removed from this tenant instead.
		if !h.accountActionAllowed(ctx, w, act, tiers, userID, "delete",
			func(p accountPermissions) bool { return p.Delete }) {
			return
		}

		// Remove the identity-provider account too. Deleting only the
		// application row leaves an account that can still authenticate
		// against Keycloak — it resolves to no user so requests 401, but it
		// keeps the address occupied, so re-creating the same person later
		// silently adopts the old account instead of provisioning a new one.
		var delSub string
		_ = h.db.QueryRow(ctx, `SELECT keycloak_sub FROM identity.user WHERE id=$1::uuid`, userID).Scan(&delSub)
		// A tenant admin's delete is serialised with tenant_admin
		// revocations and re-checks that an enabled one remains
		// (guardLastTenantAdmin); a platform admin may delete the last.
		h.forgetUser(ctx, delSub)
		// Recorded in the delete's transaction (O217).
		del := func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM identity.user WHERE id=$1::uuid`, userID); err != nil {
				return err
			}
			return auditlog.Write(ctx, tx, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserDeleted,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ResourceType: "identity_user", ResourceID: userID,
			})
		}
		var delErr error
		if tiers.platform {
			delErr = h.guardNothing(ctx, del, nil)
		} else {
			delErr = h.guardLastTenantAdmin(ctx, userID, del, nil)
		}
		if errors.Is(delErr, errLastTenantAdmin) {
			jsonErr(w, fmt.Errorf("forbidden: this account is its tenant's last tenant admin; make someone else tenant admin before you delete it"), http.StatusForbidden)
			return
		}
		if delErr != nil {
			jsonErr(w, delErr, deleteStatus(delErr))
			return
		}
		h.removeIdentityAccount(ctx, userID, delSub)
		jsonOK(w, map[string]string{"status": "deleted"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// ── /api/automation/rules/{id} ────────────────────────────────────────────────

func (h *handler) automationRuleAction(w http.ResponseWriter, r *http.Request) {
	ruleID := strings.TrimPrefix(r.URL.Path, "/api/automation/rules/")
	ctx := r.Context()
	store := h.workflowStore(ctx)

	// Ownership guard: the route's dev() gate only confirms the caller
	// holds "developer" globally — it says nothing about which tenant/app
	// this specific rule belongs to. Without this, a developer in one
	// tenant could PATCH/DELETE another tenant's automation rule just by
	// guessing its UUID. Reuses the same actorCanAccessApp helper
	// resolveDemoAppID already calls elsewhere in this file.
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	var ruleAppID string
	if err := h.db.QueryRow(ctx,
		`SELECT application_id::text FROM workflow.automation_rule WHERE id=$1::uuid`, ruleID,
	).Scan(&ruleAppID); err != nil {
		jsonErr(w, fmt.Errorf("automation rule not found"), http.StatusNotFound)
		return
	}
	if canAccess, caErr := h.actorCanAccessApp(ctx, act, ruleAppID); caErr != nil {
		jsonErr(w, caErr, http.StatusInternalServerError)
		return
	} else if !canAccess {
		jsonErr(w, fmt.Errorf("forbidden: automation rule is outside your access scope"), http.StatusForbidden)
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Name                string `json:"name"`
			Description         string `json:"description"`
			TriggerType         string `json:"trigger_type"`
			WorkflowName        string `json:"workflow_name"`
			WorkflowDefID       string `json:"workflow_def_id"`
			SourceFormID        string `json:"source_form_id"`
			SourceGridID        string `json:"source_grid_id"`
			SourceIntegrationID string `json:"source_integration_id"`
			Enabled             *bool  `json:"enabled"`
			CronExpr            string `json:"cron_expr"`
			Timezone            string `json:"timezone"`
			MisfirePolicy       string `json:"misfire_policy"`
			MaxRetries          int    `json:"max_retries"`
			RetryBackoffSeconds int    `json:"retry_backoff_seconds"`
			FiresOnImport       *bool  `json:"fires_on_import"`
			// WatchFields: a record_updated rule's fields (migration 199).
			WatchFields *[]string `json:"watch_fields"`
			// Action, Forecast and Optimisation: what the rule does
			// (forecast_auto.go, optimisation_auto.go).
			Action        *string         `json:"action"`
			Forecast      json.RawMessage `json:"forecast"`
			Optimisation  json.RawMessage `json:"optimisation"`
			Advisor       json.RawMessage `json:"advisor"`
			TriggerConfig json.RawMessage `json:"trigger_config"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		// What the rule does after this change, checked before anything
		// changes: a forecast's settings against the rule's revision.
		var curAction, curTrigger, curRevision string
		var curForecast, curOptimisation, curAdvisor []byte
		if err := h.db.QueryRow(ctx, `SELECT action, trigger_type::text, COALESCE(revision_id::text, ''), forecast, optimisation, advisor
			FROM workflow.automation_rule WHERE id = $1::uuid`, ruleID).Scan(&curAction, &curTrigger, &curRevision, &curForecast, &curOptimisation, &curAdvisor); err != nil {
			jsonErr(w, fmt.Errorf("automation rule not found"), http.StatusNotFound)
			return
		}
		newAction, newForecast, newOptimisation, newTrigger := curAction, json.RawMessage(curForecast), json.RawMessage(curOptimisation), curTrigger
		newAdvisor := json.RawMessage(curAdvisor)
		if len(body.Advisor) > 0 {
			newAdvisor = body.Advisor
		}
		if body.Action != nil {
			newAction = *body.Action
		}
		if newAction == workflow.RuleActionAdvisor && (body.Action != nil || len(body.Advisor) > 0) {
			if _, err := h.checkAdvisorRuleSettings(ctx, ruleAppID, newAdvisor); err != nil {
				writeStatusErr(w, err)
				return
			}
		}
		if len(body.Forecast) > 0 {
			newForecast = body.Forecast
		}
		if len(body.Optimisation) > 0 {
			newOptimisation = body.Optimisation
		}
		if body.TriggerType != "" {
			newTrigger = body.TriggerType
		}
		if newAction == workflow.RuleActionForecast || newAction == workflow.RuleActionOptimise {
			if msg := forecastRuleRefusal(newTrigger); msg != "" {
				jsonErr(w, errors.New(msg), http.StatusBadRequest)
				return
			}
		}
		if newAction == workflow.RuleActionForecast && (body.Action != nil || len(body.Forecast) > 0) {
			if _, _, err := h.checkForecastDef(ctx, ruleAppID, curRevision, newForecast); err != nil {
				writeStatusErr(w, err)
				return
			}
		}
		if newAction == workflow.RuleActionOptimise && (body.Action != nil || len(body.Optimisation) > 0) {
			if _, _, err := h.checkOptimisationDef(ctx, ruleAppID, curRevision, newOptimisation); err != nil {
				writeStatusErr(w, err)
				return
			}
		}
		// A CronExpr in the body means the caller means to (re)configure
		// scheduling; omitting it leaves an existing schedule untouched.
		var sched *workflow.ScheduleConfig
		if body.CronExpr != "" {
			sched = &workflow.ScheduleConfig{
				CronExpr:            body.CronExpr,
				Timezone:            body.Timezone,
				MisfirePolicy:       body.MisfirePolicy,
				MaxRetries:          body.MaxRetries,
				RetryBackoffSeconds: body.RetryBackoffSeconds,
			}
		}
		if body.WatchFields != nil {
			trigger, form := h.ruleTriggerAndForm(ctx, ruleID)
			if body.TriggerType != "" {
				trigger = body.TriggerType
			}
			if body.SourceFormID != "" {
				form = body.SourceFormID
			}
			if msg := h.watchFieldsRefusal(ctx, trigger, form, *body.WatchFields); msg != "" {
				jsonErr(w, fmt.Errorf("%s", msg), http.StatusBadRequest)
				return
			}
		}
		// A trigger's settings follow its type: given anew, or kept when the
		// type stays (a type that needs none drops them).
		var triggerConfig json.RawMessage
		changeTrigger := len(body.TriggerConfig) > 0 || (body.TriggerType != "" && body.TriggerType != curTrigger)
		if changeTrigger {
			cfg := body.TriggerConfig
			if len(cfg) == 0 && newTrigger == curTrigger {
				_ = h.db.QueryRow(ctx, `SELECT trigger_config FROM workflow.automation_rule WHERE id = $1::uuid`, ruleID).Scan(&cfg)
			}
			if triggerConfig, err = h.checkTriggerConfig(ctx, curRevision, newTrigger, cfg); err != nil {
				writeStatusErr(w, err)
				return
			}
		}
		updated, err := store.UpdateAutomationRuleScoped(ctx, ruleID, body.Name, body.Description, body.TriggerType, body.WorkflowName, body.WorkflowDefID, body.SourceFormID, body.SourceGridID, body.SourceIntegrationID, body.Enabled, sched)
		if err != nil {
			jsonErr(w, err, ruleErrStatus(err))
			return
		}
		if changeTrigger {
			if err := store.SetRuleTrigger(ctx, ruleID, triggerConfig); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			updated.TriggerConfig = triggerConfig
		}
		if body.FiresOnImport != nil {
			if err := store.SetRuleFiresOnImport(ctx, ruleID, *body.FiresOnImport); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			updated.FiresOnImport = *body.FiresOnImport
		}
		if body.WatchFields != nil {
			if err := store.SetRuleWatchFields(ctx, ruleID, *body.WatchFields); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			updated.WatchFields = *body.WatchFields
		}
		if body.Action != nil || len(body.Forecast) > 0 || len(body.Optimisation) > 0 || len(body.Advisor) > 0 {
			settings := newForecast
			switch newAction {
			case workflow.RuleActionOptimise:
				settings = newOptimisation
			case workflow.RuleActionAdvisor:
				settings = newAdvisor
			}
			if err := store.SetRuleAction(ctx, ruleID, newAction, settings); err != nil {
				jsonErr(w, err, ruleErrStatus(err))
				return
			}
		}
		if err := store.SetRuleSavedBy(ctx, ruleID, act.UserID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		updated.Action, updated.SavedBy, updated.Forecast, updated.Optimisation, updated.Advisor = newAction, act.UserID, nil, nil, nil
		switch newAction {
		case workflow.RuleActionForecast:
			updated.Forecast = newForecast
		case workflow.RuleActionOptimise:
			updated.Optimisation = newOptimisation
		case workflow.RuleActionAdvisor:
			updated.Advisor = newAdvisor
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventAutomationRuleUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: updated.ApplicationID, ResourceType: "automation_rule", ResourceID: ruleID, RevisionID: updated.RevisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, updated)

	case http.MethodDelete:
		var delAppID, delRevisionID string
		_ = h.db.QueryRow(ctx, `SELECT application_id::text, COALESCE(revision_id::text,'') FROM workflow.automation_rule WHERE id=$1::uuid`, ruleID).Scan(&delAppID, &delRevisionID)
		if err := store.DeleteAutomationRule(ctx, ruleID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventAutomationRuleDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: delAppID, ResourceType: "automation_rule", ResourceID: ruleID, RevisionID: delRevisionID,
			})
		}
		jsonOK(w, map[string]string{"status": "deleted"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// ── helpers ───────────────────────────────────────────────────────────────────

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, err error, code int) {
	w.Header().Set("Content-Type", "application/json")
	// A checked cell save over a cell someone changed (cell_conflict.go).
	if ce := asCellChanged(err); ce != nil {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(ce.body())
		return
	}
	// A write the storage guard refused (migration 135), on whichever path
	// it came: 402 with the guard's sentence, as a refused creation is.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == plan.StorageGuardCode {
		w.WriteHeader(http.StatusPaymentRequired)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": pgErr.Message, "code": "plan_limit", "limit": "max_storage_mb"})
		return
	}
	// A value its metric's input rules refuse (migration 173), on whichever
	// path it came: 422 with the guard's sentence, naming metric, value and
	// cell.
	if vr := writeguard.AsValueRefused(err); vr != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": vr.Message, "code": writeguard.CodeInputRule})
		return
	}
	// A member write the kept-member guard refused (migration 144), on
	// whichever path: the dimension's members are a table's records.
	if errors.As(err, &pgErr) && pgErr.Code == keptMemberCode {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": pgErr.Message, "code": "kept_by_table"})
		return
	}
	// A body the JSON decoder could not read, on whichever path: in words,
	// not the decoder's ("json: cannot unmarshal string into Go struct
	// field …", read by the UAT of 2026-12-31).
	if msg, ok := plainDecodeError(err); ok {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
		return
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func toLabel(name string) string {
	parts := strings.Split(name, "_")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

// ── /api/developer/grids ─────────────────────────────────────────────────────

type gridDefResponse struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	RevisionID      string          `json:"revision_id"`
	Tags            []string        `json:"tags"`
	MetricIDs       []string        `json:"metric_ids"`
	DimensionIDs    []string        `json:"dimension_ids"`
	DimensionLevels map[string]*int `json:"dimension_levels"` // dim_id → display_level (null=all)
	// RollupSourceGridID: the grid this one mirrors, when it does.
	RollupSourceGridID *string `json:"rollup_source_grid_id,omitempty"`
}

func (h *handler) developerGrids(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}

	// A named revision must be one of the resolved model's (which
	// resolveDemoModelID already pinned to the revision's model when it is
	// in the application). It used to be taken verbatim: a malformed id
	// answered 500, and a create with no revision in its body stored a grid
	// of the caller's model tagged with whatever revision the query named.
	// With none named, the list keeps listing every revision's grids.
	revisionID := r.URL.Query().Get("revision_id")
	if revisionID != "" {
		var inModel bool
		if err := h.db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM model.revision WHERE id::text = $1 AND model_id = $2::uuid)`,
			revisionID, modelID).Scan(&inModel); err != nil {
			jsonErr(w, fmt.Errorf("resolve revision: %w", err), http.StatusInternalServerError)
			return
		}
		if !inModel {
			rejectForeignRevision(w, errRevisionNotInModel)
			return
		}
	}

	switch r.Method {
	case http.MethodGet:
		gridQ := `SELECT id::text, name, COALESCE(revision_id::text,''), tags, rollup_source_grid_id::text FROM model.grid_def WHERE model_id=$1::uuid ORDER BY created_at`
		gridArgs := []any{modelID}
		if revisionID != "" {
			gridQ = `SELECT id::text, name, COALESCE(revision_id::text,''), tags, rollup_source_grid_id::text FROM model.grid_def WHERE model_id=$1::uuid AND revision_id=$2::uuid ORDER BY created_at`
			gridArgs = []any{modelID, revisionID}
		}
		rows, err := h.db.Query(ctx, gridQ, gridArgs...)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var grids []gridDefResponse
		for rows.Next() {
			var g gridDefResponse
			if err := rows.Scan(&g.ID, &g.Name, &g.RevisionID, &g.Tags, &g.RollupSourceGridID); err != nil {
				continue
			}
			grids = append(grids, g)
		}
		rows.Close()
		for i, g := range grids {
			// Ties broken as /api/grid breaks them, so the Grids tab lists a
			// grid's metrics in the order the grid shows them.
			mRows, mErr := h.db.Query(ctx, `
				SELECT gm.metric_id::text FROM model.grid_metric gm JOIN model.metric_def m ON m.id = gm.metric_id
				WHERE gm.grid_id=$1::uuid ORDER BY gm.sort_order, m.is_input DESC, m.name`, g.ID)
			if mErr == nil {
				for mRows.Next() {
					var id string
					_ = mRows.Scan(&id)
					grids[i].MetricIDs = append(grids[i].MetricIDs, id)
				}
				mRows.Close()
			}
			if grids[i].MetricIDs == nil {
				grids[i].MetricIDs = []string{}
			}
			grids[i].DimensionLevels = map[string]*int{}
			dRows, dErr := h.db.Query(ctx, `SELECT dimension_id::text, display_level FROM model.grid_dimension WHERE grid_id=$1::uuid`, g.ID)
			if dErr == nil {
				for dRows.Next() {
					var id string
					var lvl *int
					_ = dRows.Scan(&id, &lvl)
					grids[i].DimensionIDs = append(grids[i].DimensionIDs, id)
					grids[i].DimensionLevels[id] = lvl
				}
				dRows.Close()
			}
			if grids[i].DimensionIDs == nil {
				grids[i].DimensionIDs = []string{}
			}
		}
		if grids == nil {
			grids = []gridDefResponse{}
		}
		jsonOK(w, grids)

	case http.MethodPost:
		var body struct {
			Name       string   `json:"name"`
			RevisionID string   `json:"revision_id"`
			Tags       []string `json:"tags"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil || body.Name == "" {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("name required")), http.StatusBadRequest)
			return
		}
		modelID = h.pinModelForBodyRevision(ctx, r, modelID, body.RevisionID)
		if !h.requireRevisionInModel(w, r, body.RevisionID, modelID) {
			return
		}
		if body.RevisionID == "" {
			body.RevisionID = revisionID
		}
		if err := metricformula.CheckGridNameFree(ctx, h.db.For(ctx), modelID, body.RevisionID, body.Name, ""); err != nil {
			jsonErr(w, err, gridNameStatus(err))
			return
		}
		var newID string
		var gridErr error
		if body.RevisionID != "" {
			gridErr = h.db.QueryRow(ctx,
				`INSERT INTO model.grid_def (model_id, name, revision_id, tags) VALUES ($1::uuid,$2,$3::uuid,$4) RETURNING id::text`,
				modelID, body.Name, body.RevisionID, tags.Clean(body.Tags)).Scan(&newID)
		} else {
			gridErr = h.db.QueryRow(ctx,
				`INSERT INTO model.grid_def (model_id, name, tags) VALUES ($1::uuid,$2,$3) RETURNING id::text`,
				modelID, body.Name, tags.Clean(body.Tags)).Scan(&newID)
		}
		if gridErr != nil {
			jsonErr(w, gridErr, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			var appID string
			_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventGridCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "grid", ResourceID: newID, RevisionID: body.RevisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, map[string]string{"id": newID, "status": "created"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// gridScope resolves the revision_id/application_id a grid belongs to, for
// audit logging call sites in developerGridAction below.
func (h *handler) gridScope(ctx context.Context, gridID string) (revisionID, appID string) {
	_ = h.db.QueryRow(ctx, `
		SELECT COALESCE(gd.revision_id::text,''), COALESCE(m.application_id::text,'')
		FROM model.grid_def gd JOIN core.model m ON m.id = gd.model_id
		WHERE gd.id = $1::uuid`, gridID).Scan(&revisionID, &appID)
	return
}

// auditGridUpdated logs a grid.updated event with a metadata discriminator,
// mirroring auditDimensionUpdated's fold-in convention for sub-actions
// (metric/dimension attach-detach) that aren't independently
// security-sensitive enough to deserve their own event type.
func (h *handler) auditGridUpdated(ctx context.Context, r *http.Request, gridID, subAction string, extra map[string]string) {
	a, e := h.resolveActor(ctx, r)
	if e != nil {
		return
	}
	revisionID, appID := h.gridScope(ctx, gridID)
	meta := map[string]string{"sub_action": subAction}
	for k, v := range extra {
		meta[k] = v
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventGridUpdated,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ApplicationID: appID, ResourceType: "grid", ResourceID: gridID, RevisionID: revisionID,
		Metadata: meta,
	})
}

// ── /api/developer/grids/{id}[/metrics/{mId}|/dimensions/{dId}] ─────────────

func (h *handler) developerGridAction(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/developer/grids/")
	parts := strings.SplitN(tail, "/", 3)
	gridID := parts[0]
	ctx := r.Context()

	if !h.requireResourceAccess(w, r, "grid", gridID) {
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodPatch:
			// Partial: an omitted name or tags field keeps what the grid
			// has, so a rename cannot drop its tags nor a retag its name.
			var body struct {
				Name *string   `json:"name"`
				Tags *[]string `json:"tags"`
				// RollupSourceGridID: the grid whose metrics this one
				// mirrors through the cross-dimension rollup; "" mirrors
				// none (modeledit.SetGridRollupSource).
				RollupSourceGridID *string `json:"rollup_source_grid_id"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil {
				jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid JSON body")), http.StatusBadRequest)
				return
			}
			if body.Name == nil && body.Tags == nil && body.RollupSourceGridID == nil {
				jsonErr(w, fmt.Errorf("nothing to change: send name, tags and/or rollup_source_grid_id"), http.StatusBadRequest)
				return
			}
			if body.Name != nil && strings.TrimSpace(*body.Name) == "" {
				jsonErr(w, fmt.Errorf("name must not be empty"), http.StatusBadRequest)
				return
			}
			if body.RollupSourceGridID != nil {
				if err := modeledit.SetGridRollupSource(ctx, h.db.For(ctx), gridID, strings.TrimSpace(*body.RollupSourceGridID)); err != nil {
					if errors.Is(err, modeledit.ErrRollupSource) {
						jsonErr(w, err, http.StatusBadRequest)
					} else {
						jsonErr(w, err, http.StatusInternalServerError)
					}
					return
				}
			}
			if body.Name != nil {
				if err := metricformula.CheckGridRenameFree(ctx, h.db.For(ctx), gridID, *body.Name); err != nil {
					jsonErr(w, err, gridNameStatus(err))
					return
				}
			}
			if _, err := h.db.Exec(ctx, `UPDATE model.grid_def SET name=COALESCE($2, name), tags=COALESCE($3, tags) WHERE id=$1::uuid`,
				gridID, body.Name, optionalTags(body.Tags)); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			meta := map[string]string{}
			if body.RollupSourceGridID != nil {
				meta["rollup_source_grid_id"] = *body.RollupSourceGridID
			}
			if body.Name != nil {
				meta["name"] = *body.Name
			}
			if body.Tags != nil {
				meta["tags"] = strings.Join(optionalTags(body.Tags), ",")
			}
			h.auditGridUpdated(ctx, r, gridID, "grid", meta)
			jsonOK(w, map[string]string{"status": "ok"})
		case http.MethodDelete:
			gridRevisionID, gridAppID := h.gridScope(ctx, gridID)
			h.dropWidgetsReferencing(ctx, gridID)
			if _, err := h.db.Exec(ctx, `DELETE FROM model.grid_def WHERE id=$1::uuid`, gridID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryModelChange, EventType: auditlog.EventGridDeleted,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ApplicationID: gridAppID, ResourceType: "grid", ResourceID: gridID, RevisionID: gridRevisionID,
				})
			}
			jsonOK(w, map[string]string{"status": "deleted"})
		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}
		return
	}

	sub := parts[1]
	subID := ""
	if len(parts) == 3 {
		subID = parts[2]
	}

	switch sub {
	case "metrics":
		switch {
		case r.Method == http.MethodPost && subID != "":
			// Validate that the metric belongs to the same revision as the grid.
			var gridRev, metricRev string
			_ = h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`, gridID).Scan(&gridRev)
			_ = h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text,'') FROM model.metric_def WHERE id=$1::uuid`, subID).Scan(&metricRev)
			if gridRev != metricRev {
				jsonErr(w, fmt.Errorf("metric does not belong to the same revision as the grid"), http.StatusBadRequest)
				return
			}
			// A metric may only belong to one grid at a time. Block the add and
			// name the grid that already owns it rather than silently moving it.
			var existingGridName string
			gmErr := h.db.QueryRow(ctx, `
				SELECT gd.name FROM model.grid_metric gm
				JOIN model.grid_def gd ON gd.id = gm.grid_id
				WHERE gm.metric_id=$1::uuid AND gm.grid_id!=$2::uuid
				LIMIT 1
			`, subID, gridID).Scan(&existingGridName)
			if gmErr == nil {
				jsonErr(w, fmt.Errorf("metric is already in grid %q — a metric can only belong to one grid; remove it there first", existingGridName), http.StatusConflict)
				return
			}
			// Optional {"members": {dimension id: member}}: the member of
			// each grid dimension the metric's values lack that they belong
			// to (modeledit.AttachGridMetric moves them, and combines values
			// kept along a dimension the grid has not got by the metric's own
			// rule). Appended after the grid's metrics, as the AI's add does.
			var body struct {
				Members map[string]string `json:"members"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil && !errors.Is(err, io.EOF) {
				jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
				return
			}
			var actorID string
			if a, e := h.resolveActor(ctx, r); e == nil {
				actorID = a.UserID
			}
			var res modeledit.GridValuesResult
			if err := h.gridValuesTx(ctx, func(tx pgx.Tx) (err error) {
				res, err = modeledit.AttachGridMetric(ctx, tx, gridID, subID, body.Members, actorID)
				return err
			}); err != nil {
				gridValuesErr(w, err)
				return
			}
			h.auditGridUpdated(ctx, r, gridID, "metric_attached", map[string]string{"metric_id": subID,
				"moved": strconv.FormatInt(res.Moved, 10), "combined": strconv.Itoa(res.Combined)})
			h.recalcGridMetrics(ctx, gridID)
			jsonOK(w, map[string]any{"status": "ok", "moved": res.Moved, "combined": res.Combined})
		case r.Method == http.MethodDelete && subID != "":
			if _, err := h.db.Exec(ctx,
				`DELETE FROM model.grid_metric WHERE grid_id=$1::uuid AND metric_id=$2::uuid`,
				gridID, subID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if err := modeledit.DropGridRowSort(ctx, h.db, gridID, subID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			h.auditGridUpdated(ctx, r, gridID, "metric_detached", map[string]string{"metric_id": subID})
			jsonOK(w, map[string]string{"status": "deleted"})
		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}

	case "dimensions":
		switch {
		case r.Method == http.MethodPost && subID != "":
			// The dimension must be of the grid's own revision, as a metric
			// must (above). Unchecked, a grid could be given another
			// revision's — or another model's — dimension.
			var gridRev, dimRev string
			_ = h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`, gridID).Scan(&gridRev)
			if err := h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text,'') FROM model.dimension_def WHERE id=$1::uuid`, subID).Scan(&dimRev); err != nil {
				jsonErr(w, fmt.Errorf("dimension not found"), http.StatusNotFound)
				return
			}
			if gridRev != dimRev {
				jsonErr(w, fmt.Errorf("dimension does not belong to the same revision as the grid"), http.StatusBadRequest)
				return
			}
			// Optional {"member": code or id}: the member of the dimension
			// the grid's metrics' values belong to. Required while they hold
			// any (modeledit.AddGridDimension): without one they stayed keyed
			// without the dimension, and the grid and every formula found none.
			var body struct {
				Member string `json:"member"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil && !errors.Is(err, io.EOF) {
				jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
				return
			}
			var res modeledit.GridValuesResult
			if err := h.gridValuesTx(ctx, func(tx pgx.Tx) (err error) {
				res, err = modeledit.AddGridDimension(ctx, tx, gridID, subID, body.Member)
				return err
			}); err != nil {
				gridValuesErr(w, err)
				return
			}
			meta := map[string]string{"dimension_id": subID}
			if res.Moved > 0 {
				meta["member"], meta["moved"] = body.Member, strconv.FormatInt(res.Moved, 10)
			}
			h.auditGridUpdated(ctx, r, gridID, "dimension_attached", meta)
			h.recalcGridMetrics(ctx, gridID)
			jsonOK(w, map[string]any{"status": "ok", "moved": res.Moved})
		case r.Method == http.MethodPatch && subID != "":
			// Update display_level for this grid-dimension pair.
			// Body: {"display_level": null | 0 | -1 | n}
			var body struct {
				DisplayLevel *int `json:"display_level"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil {
				jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
				return
			}
			if _, err := h.db.Exec(ctx,
				`UPDATE model.grid_dimension SET display_level=$3 WHERE grid_id=$1::uuid AND dimension_id=$2::uuid`,
				gridID, subID, body.DisplayLevel); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			h.auditGridUpdated(ctx, r, gridID, "dimension_display_level_updated", map[string]string{"dimension_id": subID})
			jsonOK(w, map[string]string{"status": "ok"})
		case r.Method == http.MethodDelete && subID != "":
			// The grid's metrics lose the dimension: refuse the removal when
			// a LOOKUP or criteria range elsewhere still reads them along it
			// (DIMENSION_NOT_ON_SOURCE), as adding it is checked, or while a
			// posting into one of them still maps it.
			if msg, err := crudapp.GridDimensionPostedRefusal(ctx, h.db.For(ctx), gridID, subID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			} else if msg != "" {
				jsonErr(w, errors.New(msg), http.StatusConflict)
				return
			}
			// The values the grid's metrics kept along it go with it
			// (crudapp.RemoveGridDimensionSQL); what reads them recalculates.
			if err := h.gridChangeTx(ctx, gridID, metricformula.ValidateGridRemoval,
				crudapp.RemoveGridDimensionSQL, gridID, subID); err != nil {
				if metricformula.IsValidationError(err) {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			h.auditGridUpdated(ctx, r, gridID, "dimension_detached", map[string]string{"dimension_id": subID})
			h.recalcGridMetrics(ctx, gridID)
			jsonOK(w, map[string]string{"status": "deleted"})
		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}

	default:
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
	}
}

// ── /api/developer/folders ────────────────────────────────────────────────────

type dashboardFolderItem struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	ParentID *string `json:"parent_id"`
}

func (h *handler) developerFolders(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	revisionID, _, revErr := h.resolveRevisionCtx(ctx, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		rows, err := h.db.Query(ctx,
			`SELECT id::text, name, parent_id::text FROM model.dashboard_folder
			 WHERE model_id=$1::uuid
			   AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
			 ORDER BY created_at`,
			modelID, revisionID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var folders []dashboardFolderItem
		for rows.Next() {
			var f dashboardFolderItem
			_ = rows.Scan(&f.ID, &f.Name, &f.ParentID)
			folders = append(folders, f)
		}
		if folders == nil {
			folders = []dashboardFolderItem{}
		}
		jsonOK(w, folders)

	case http.MethodPost:
		var body struct {
			Name     string `json:"name"`
			ParentID string `json:"parent_id"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil || strings.TrimSpace(body.Name) == "" {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("name required")), http.StatusBadRequest)
			return
		}
		if err := h.validateFolderParent(ctx, modelID, revisionID, "", body.ParentID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		var newID string
		if err := h.db.QueryRow(ctx,
			`INSERT INTO model.dashboard_folder (model_id, name, parent_id, revision_id) VALUES ($1::uuid, $2, NULLIF($3,'')::uuid, NULLIF($4,'')::uuid) RETURNING id::text`,
			modelID, body.Name, body.ParentID, revisionID).Scan(&newID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			var appID string
			_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFolderCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "dashboard_folder", ResourceID: newID, RevisionID: revisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, map[string]string{"id": newID, "status": "created"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// folderScope resolves the revision_id/application_id a dashboard folder
// belongs to, for audit logging call sites in developerFolderAction below.
func (h *handler) folderScope(ctx context.Context, folderID string) (revisionID, appID string) {
	_ = h.db.QueryRow(ctx, `
		SELECT COALESCE(f.revision_id::text,''), COALESCE(m.application_id::text,'')
		FROM model.dashboard_folder f JOIN core.model m ON m.id = f.model_id
		WHERE f.id = $1::uuid`, folderID).Scan(&revisionID, &appID)
	return
}

func (h *handler) developerFolderAction(w http.ResponseWriter, r *http.Request) {
	folderID := strings.TrimPrefix(r.URL.Path, "/api/developer/folders/")
	ctx := r.Context()

	if !h.requireResourceAccess(w, r, "dashboard_folder", folderID) {
		return
	}
	switch r.Method {
	case http.MethodPatch:
		// Partial, like the dashboard PATCH: an omitted field keeps what the
		// folder has, so a rename no longer moves it to the top level.
		// parent_id is RawMessage so absent, null and "" can be told apart:
		// absent leaves the folder where it is, null or "" moves it to the
		// top level, an id files it under that folder.
		var body struct {
			Name     *string         `json:"name"`
			ParentID json.RawMessage `json:"parent_id"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid JSON body")), http.StatusBadRequest)
			return
		}
		if body.Name == nil && len(body.ParentID) == 0 {
			jsonErr(w, fmt.Errorf("nothing to change: send name and/or parent_id"), http.StatusBadRequest)
			return
		}
		if body.Name != nil && strings.TrimSpace(*body.Name) == "" {
			jsonErr(w, fmt.Errorf("name must not be empty"), http.StatusBadRequest)
			return
		}
		move, parentTarget := false, ""
		if len(body.ParentID) > 0 {
			move = true
			if string(body.ParentID) != "null" {
				if err := json.Unmarshal(body.ParentID, &parentTarget); err != nil {
					jsonErr(w, fmt.Errorf("parent_id must be a folder id, an empty string, or null"), http.StatusBadRequest)
					return
				}
			}
		}
		var folderModelID, folderRevisionID string
		if err := h.db.QueryRow(ctx, `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.dashboard_folder WHERE id=$1::uuid`,
			folderID).Scan(&folderModelID, &folderRevisionID); err != nil {
			jsonErr(w, fmt.Errorf("folder not found"), http.StatusNotFound)
			return
		}
		if move {
			if err := h.validateFolderParent(ctx, folderModelID, folderRevisionID, folderID, parentTarget); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if _, err := h.db.Exec(ctx,
			`UPDATE model.dashboard_folder SET name=COALESCE($2,name),
			        parent_id = CASE WHEN $3::boolean THEN NULLIF($4,'')::uuid ELSE parent_id END
			 WHERE id=$1::uuid`,
			folderID, body.Name, move, parentTarget); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			revisionID, appID := h.folderScope(ctx, folderID)
			meta := map[string]string{}
			if body.Name != nil {
				meta["name"] = *body.Name
			}
			if move {
				meta["parent_id"] = parentTarget
			}
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFolderUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "dashboard_folder", ResourceID: folderID, RevisionID: revisionID,
				Metadata: meta,
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})

	case http.MethodDelete:
		folderRevisionID, folderAppID := h.folderScope(ctx, folderID)
		if _, err := h.db.Exec(ctx, `DELETE FROM model.dashboard_folder WHERE id=$1::uuid`, folderID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventFolderDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: folderAppID, ResourceType: "dashboard_folder", ResourceID: folderID, RevisionID: folderRevisionID,
			})
		}
		jsonOK(w, map[string]string{"status": "deleted"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

func (h *handler) businessFolders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	revisionID, _, revErr := h.businessRevisionCtx(ctx, r, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, revErr) {
		return
	}
	// There's no per-folder ACL table, so a folder is visible if it either
	// has no dashboards yet (an empty/new folder — benign) or contains at
	// least one dashboard the caller can see, using the same
	// business_role_member/business_role_dashboard/workspace-fallback
	// check as businessDashboards, administrators included
	// (dashboardAdminBypass): they were listed dashboards whose folders
	// were withheld. Without this, GET /api/folders leaked every folder
	// name regardless of business-role assignment.
	rows, err := h.db.Query(ctx,
		`SELECT f.id::text, f.name, f.parent_id::text FROM model.dashboard_folder f
		 WHERE f.model_id=$1::uuid
		   AND ($2 = '' OR f.revision_id IS NULL OR f.revision_id::text = $2)
		   AND (
		       $4::boolean
		       OR NOT EXISTS (SELECT 1 FROM model.dashboard_def dd WHERE dd.folder_id = f.id)
		       OR EXISTS (
		           SELECT 1 FROM model.dashboard_def dd
		           WHERE dd.folder_id = f.id
		             AND (
		                 EXISTS (
		                     SELECT 1 FROM identity.business_role_member brm
		                     JOIN identity.business_role_dashboard brd ON brd.role_id = brm.role_id
		                     WHERE brm.user_id = $3::uuid AND brd.dashboard_id = dd.id
		                 )
		                 OR NOT EXISTS (
		                     SELECT 1 FROM identity.business_role_member brm2
		                     JOIN identity.business_role br ON br.id = brm2.role_id
		                     JOIN core.workspace w ON w.id = br.workspace_id
		                     JOIN core.application app ON app.workspace_id = w.id
		                                               OR (app.workspace_id IS NULL AND app.customer_id = w.customer_id)
		                     JOIN core.model m ON m.application_id = app.id
		                     WHERE brm2.user_id = $3::uuid AND m.id = dd.model_id
		                 )
		             )
		       )
		   )
		 ORDER BY f.created_at`,
		modelID, revisionID, a.UserID, h.dashboardAdminBypass(ctx, a, modelID))
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	var folders []dashboardFolderItem
	for rows.Next() {
		var f dashboardFolderItem
		_ = rows.Scan(&f.ID, &f.Name, &f.ParentID)
		folders = append(folders, f)
	}
	if folders == nil {
		folders = []dashboardFolderItem{}
	}
	jsonOK(w, folders)
}

// ── /api/developer/dashboards ─────────────────────────────────────────────────

type dashboardWidget struct {
	ID          string          `json:"id"`
	WidgetType  string          `json:"widget_type"`
	RefID       *string         `json:"ref_id"`
	Content     *string         `json:"content"`
	Title       *string         `json:"title"`
	ShowTitle   bool            `json:"show_title"`
	WidgetProps json.RawMessage `json:"widget_props,omitempty"`
	SortOrder   int             `json:"sort_order"`
	ColStart    int             `json:"col_start"`
	ColSpan     int             `json:"col_span"`
	PosX        int             `json:"pos_x"`
	PosY        int             `json:"pos_y"`
	SizeW       int             `json:"size_w"`
	SizeH       int             `json:"size_h"`
	// GridDimensionIDs: a chart widget's grid's dimensions, in a business
	// dashboard's answer — the chart sends the page's selector values on
	// them alone, and no longer reads its grid's description first to learn
	// them (one request less before every chart's data, 2026-11-29).
	GridDimensionIDs []string `json:"grid_dimension_ids,omitempty"`
}

type dashboardDefResponse struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Tags     []string `json:"tags"`
	FolderID *string  `json:"folder_id"`
	// SelectorBar: the selectors drawn once at the top of the dashboard,
	// [{"dimension_id", "default"}] (modeledit.SelectorBarEntry).
	SelectorBar json.RawMessage   `json:"selector_bar"`
	Widgets     []dashboardWidget `json:"widgets"`
}

func (h *handler) developerDashboards(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}

	switch r.Method {
	case http.MethodGet:
		revisionID := r.URL.Query().Get("revision_id")
		if !h.requireRevisionInModel(w, r, revisionID, modelID) {
			return
		}
		// When no revision specified, fall back to the active revision so developers
		// always see the same dashboards as users.
		if revisionID == "" {
			_ = h.db.QueryRow(ctx,
				`SELECT COALESCE(active_revision_id::text,'') FROM core.model WHERE id=$1::uuid`, modelID,
			).Scan(&revisionID)
		}
		var rows interface {
			Next() bool
			Scan(...any) error
			Close()
		}
		if revisionID != "" {
			rows, err = h.db.Query(ctx,
				`SELECT id::text, name, COALESCE(tags, '{}'), folder_id::text, selector_bar FROM model.dashboard_def WHERE model_id=$1::uuid AND revision_id=$2::uuid ORDER BY sort_order NULLS LAST, name`,
				modelID, revisionID)
		} else {
			rows, err = h.db.Query(ctx,
				`SELECT id::text, name, COALESCE(tags, '{}'), folder_id::text, selector_bar FROM model.dashboard_def WHERE model_id=$1::uuid ORDER BY sort_order NULLS LAST, name`,
				modelID)
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var dashboards []dashboardDefResponse
		for rows.Next() {
			var d dashboardDefResponse
			if err := rows.Scan(&d.ID, &d.Name, &d.Tags, &d.FolderID, &d.SelectorBar); err != nil {
				continue
			}
			if d.Tags == nil {
				d.Tags = []string{}
			}
			dashboards = append(dashboards, d)
		}
		rows.Close()
		for i, d := range dashboards {
			// A selector following a metric opens on the member the data
			// says (modeledit.SelectorBarEntry.DefaultMetricID).
			if revisionID != "" {
				dashboards[i].SelectorBar = modeledit.ResolveSelectorDefaults(ctx, h.db, revisionID, d.SelectorBar)
			}
			wRows, wErr := h.db.Query(ctx,
				`SELECT id::text, widget_type, ref_id, content, title, show_title, widget_props, sort_order, col_start, col_span, pos_x, pos_y, size_w, size_h FROM model.dashboard_widget WHERE dashboard_id=$1::uuid ORDER BY pos_y, pos_x`, d.ID)
			if wErr == nil {
				for wRows.Next() {
					var w dashboardWidget
					_ = wRows.Scan(&w.ID, &w.WidgetType, &w.RefID, &w.Content, &w.Title, &w.ShowTitle, &w.WidgetProps, &w.SortOrder, &w.ColStart, &w.ColSpan, &w.PosX, &w.PosY, &w.SizeW, &w.SizeH)
					dashboards[i].Widgets = append(dashboards[i].Widgets, w)
				}
				wRows.Close()
			}
			if dashboards[i].Widgets == nil {
				dashboards[i].Widgets = []dashboardWidget{}
			}
		}
		if dashboards == nil {
			dashboards = []dashboardDefResponse{}
		}
		jsonOK(w, dashboards)

	case http.MethodPost:
		var body struct {
			Name        string                       `json:"name"`
			Tags        []string                     `json:"tags"`
			RevisionID  string                       `json:"revision_id"`
			FolderID    string                       `json:"folder_id"`
			SelectorBar []modeledit.SelectorBarEntry `json:"selector_bar"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil || body.Name == "" {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("name required")), http.StatusBadRequest)
			return
		}
		body.Tags = tags.Clean(body.Tags)
		// The body's revision names the model when the application has
		// several (pinModelForRevision reads only the query string).
		modelID = h.pinModelForBodyRevision(ctx, r, modelID, body.RevisionID)
		if !h.requireRevisionInModel(w, r, body.RevisionID, modelID) {
			return
		}
		// Not named: the revision the model opens in — the active one, else
		// the newest. With no active revision this used to file the
		// dashboard under no revision at all, where no revision's list
		// showed it.
		if body.RevisionID == "" {
			body.RevisionID, _, _ = h.resolveRevisionCtx(ctx, "", modelID)
		}
		if err := h.validateDashboardFolder(ctx, modelID, body.RevisionID, body.FolderID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		bar, err := modeledit.NormalizeSelectorBar(ctx, h.db, modelID, body.RevisionID, body.SelectorBar)
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		var newID string
		if body.RevisionID != "" {
			if err := h.db.QueryRow(ctx,
				`INSERT INTO model.dashboard_def (model_id, name, tags, revision_id, folder_id, selector_bar) VALUES ($1::uuid,$2,$3,$4::uuid,NULLIF($5,'')::uuid,$6::jsonb) RETURNING id::text`,
				modelID, body.Name, body.Tags, body.RevisionID, body.FolderID, modeledit.SelectorBarJSON(bar)).Scan(&newID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		} else {
			if err := h.db.QueryRow(ctx,
				`INSERT INTO model.dashboard_def (model_id, name, tags, folder_id, selector_bar) VALUES ($1::uuid,$2,$3,NULLIF($4,'')::uuid,$5::jsonb) RETURNING id::text`,
				modelID, body.Name, body.Tags, body.FolderID, modeledit.SelectorBarJSON(bar)).Scan(&newID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			var appID string
			_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventDashboardCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "dashboard", ResourceID: newID, RevisionID: body.RevisionID,
				Metadata: map[string]string{"name": body.Name},
			})
		}
		jsonOK(w, map[string]string{"id": newID, "status": "created"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// widgetRefOwnerSQL resolves a widget's ref_id to the model that owns the
// referenced row, per widget_type. "import" and "chart" both point at a
// grid_def (confirmed against DashboardWidgets.tsx's ImportWidget/ChartWidget),
// not an integration. automation_button is application-scoped and handled
// separately below.
var widgetRefOwnerSQL = map[string]string{
	"grid":               `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`,
	"chart":              `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`,
	"import":             `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`,
	"form":               `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.form_def WHERE id=$1::uuid`,
	"board":              `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.form_def WHERE id=$1::uuid`,
	"metric_kpi":         `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.metric_def WHERE id=$1::uuid`,
	"integration_button": `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.integration_def WHERE id=$1::uuid`,
	"forecast":           `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`,
	"optimisation":       `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`,
}

// validateWidgetRef rejects a widget whose ref_id points outside its own
// dashboard's model (and, when both sides are revision-scoped, outside its
// revision). ref_id is a bare TEXT column with no foreign key, so nothing in
// the schema stops a widget on your dashboard from naming another tenant's
// grid — and chart-data resolves the model to query FROM that grid, so such a
// widget reads the other tenant's numbers. Unknown widget types and empty
// refs are allowed through: text widgets carry no ref, and a new widget type
// shouldn't fail closed on a check that doesn't know about it yet.
// validateWidgetContent checks what a widget's content column is allowed to
// hold. Only the image widget constrains it: its content IS the picture, a
// base64 data URL kept inline so the image travels with the dashboard
// through revision copies, exports and imports (internal/imagedata). Text
// widgets take prose, and every other type ignores the column.
func validateWidgetContent(widgetType string, content *string) error {
	if widgetType != "image" || content == nil {
		return nil
	}
	return imagedata.Validate("the image", *content, imagedata.MaxWidgetBytes)
}

func (h *handler) validateWidgetRef(ctx context.Context, dashID, widgetType string, refID *string) error {
	if refID == nil || *refID == "" {
		return nil
	}
	var dashModelID, dashRevisionID, dashAppID string
	if err := h.db.QueryRow(ctx, `
		SELECT d.model_id::text, COALESCE(d.revision_id::text,''), COALESCE(m.application_id::text,'')
		FROM model.dashboard_def d JOIN core.model m ON m.id = d.model_id
		WHERE d.id=$1::uuid`, dashID).Scan(&dashModelID, &dashRevisionID, &dashAppID); err != nil {
		return fmt.Errorf("dashboard not found")
	}

	if widgetType == "automation_button" {
		var ruleAppID string
		if err := h.db.QueryRow(ctx,
			`SELECT application_id::text FROM workflow.automation_rule WHERE id=$1::uuid`, *refID,
		).Scan(&ruleAppID); err != nil {
			return fmt.Errorf("automation rule not found")
		}
		if ruleAppID != dashAppID {
			return fmt.Errorf("automation rule belongs to a different application")
		}
		return nil
	}

	query, ok := widgetRefOwnerSQL[widgetType]
	if !ok {
		return nil
	}
	var refModelID, refRevisionID string
	if err := h.db.QueryRow(ctx, query, *refID).Scan(&refModelID, &refRevisionID); err != nil {
		return fmt.Errorf("%s widget references a row that does not exist", widgetType)
	}
	if refModelID != dashModelID {
		return fmt.Errorf("%s widget references a resource in a different model", widgetType)
	}
	// Legacy rows carry a NULL revision and are visible in every revision, so
	// only compare when both sides are actually revision-scoped.
	if dashRevisionID != "" && refRevisionID != "" && dashRevisionID != refRevisionID {
		return fmt.Errorf("%s widget references a resource in a different revision", widgetType)
	}
	return nil
}

// validateDashboardFolder rejects a folder_id that isn't a folder of this
// model. "" means "no folder" (the dashboard sits at the root) and is always
// legal. model.dashboard_def.folder_id has an ON DELETE SET NULL FK but no
// same-model constraint, so without this a dashboard could be filed under
// another model's — or another tenant's — folder and then vanish from its own
// tree.
//
// Folders are per revision too (the folder list shows a revision's own and
// those with no revision), so a folder of another revision of the same model
// is refused as well: it would not show in the dashboard's revision.
func (h *handler) validateDashboardFolder(ctx context.Context, modelID, revisionID, folderID string) error {
	if folderID == "" {
		return nil
	}
	var ok bool
	if err := h.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM model.dashboard_folder WHERE id=$1::uuid AND model_id=$2::uuid
		   AND (revision_id IS NULL OR revision_id IS NOT DISTINCT FROM NULLIF($3,'')::uuid))`,
		folderID, modelID, revisionID).Scan(&ok); err != nil {
		return fmt.Errorf("folder not found")
	}
	if !ok {
		return fmt.Errorf("folder does not belong to this model's revision")
	}
	return nil
}

// validateFolderParent rejects a parent_id for folderID ("" for a new
// folder) that is not a folder of the same model and revision, or that is the
// folder itself or one of its descendants (which would cut the subtree off
// the tree). "" means the top level and is always legal.
func (h *handler) validateFolderParent(ctx context.Context, modelID, revisionID, folderID, parentID string) error {
	if parentID == "" {
		return nil
	}
	if err := h.validateDashboardFolder(ctx, modelID, revisionID, parentID); err != nil {
		return err
	}
	if folderID == "" {
		return nil
	}
	if parentID == folderID {
		return fmt.Errorf("a folder cannot be moved inside itself")
	}
	var inside bool
	if err := h.db.QueryRow(ctx, `
		WITH RECURSIVE sub AS (
			SELECT id FROM model.dashboard_folder WHERE id=$1::uuid
			UNION
			SELECT f.id FROM model.dashboard_folder f JOIN sub ON f.parent_id = sub.id
		)
		SELECT EXISTS (SELECT 1 FROM sub WHERE id=$2::uuid)`, folderID, parentID).Scan(&inside); err != nil {
		return fmt.Errorf("check folder parent: %w", err)
	}
	if inside {
		return fmt.Errorf("a folder cannot be moved inside itself or one of its own folders")
	}
	return nil
}

// dashboardModelInScope reports whether the dashboard's own model is inside
// the caller's access scope, reusing the same actorCanAccessModel check the
// developer endpoints use. The user dashboard endpoints that take a
// dashboard ID directly (detail, chart-data) resolve no model of their own,
// so without this their business-role check alone decides access — and its
// "this workspace has no business roles" fallback grants every tenant.
// An unknown dashboard ID returns false, so callers can 404 uniformly.
func (h *handler) dashboardModelInScope(ctx context.Context, a *actor, dashID string) bool {
	var modelID, revisionID string
	if err := h.db.QueryRow(ctx,
		`SELECT model_id::text, COALESCE(revision_id::text, '') FROM model.dashboard_def WHERE id=$1::uuid`, dashID,
	).Scan(&modelID, &revisionID); err != nil {
		return false
	}
	ok, err := h.actorCanAccessModel(ctx, a, modelID)
	// A dashboard of a revision being built is its builders' (revision_access.go).
	return err == nil && ok && h.revisionOpen(ctx, a, modelID, revisionID)
}

// dropWidgetsReferencing: see modeledit.DropWidgetsReferencing.
func (h *handler) dropWidgetsReferencing(ctx context.Context, refID string) {
	if err := modeledit.DropWidgetsReferencing(ctx, h.db, refID); err != nil {
		h.log.Warn().Err(err).Str("ref_id", refID).Msg("drop widgets referencing deleted entity")
	}
}

func (h *handler) dashboardScope(ctx context.Context, dashID string) (revisionID, appID string) {
	_ = h.db.QueryRow(ctx, `
		SELECT COALESCE(d.revision_id::text,''), COALESCE(m.application_id::text,'')
		FROM model.dashboard_def d JOIN core.model m ON m.id = d.model_id
		WHERE d.id = $1::uuid`, dashID).Scan(&revisionID, &appID)
	return
}

// ── /api/developer/dashboards/{id}[/widgets[/{wId}]] ────────────────────────

func (h *handler) developerDashboardAction(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/developer/dashboards/")
	parts := strings.SplitN(tail, "/", 3)
	dashID := parts[0]
	ctx := r.Context()

	// Holding the developer role says nothing about whether THIS dashboard
	// is yours — see requireResourceAccess. Widgets are covered by their
	// parent dashboard's scope, which is the same check their own
	// dashboard_widget row would resolve to.
	if !h.requireResourceAccess(w, r, "dashboard", dashID) {
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodPatch:
			// Partial: an omitted field keeps what the dashboard has, so
			// adding a tag cannot rename it, nor a rename drop its tags.
			var body struct {
				Name *string   `json:"name"`
				Tags *[]string `json:"tags"`
				// RawMessage, not *string: encoding/json can't tell an absent
				// field from an explicit null through a pointer, and all three
				// cases mean different things here — omitted leaves the
				// dashboard where it is, null or "" moves it to the root, an
				// ID files it in that folder.
				FolderID json.RawMessage `json:"folder_id"`
				// Replaces the whole bar; [] removes it.
				SelectorBar *[]modeledit.SelectorBarEntry `json:"selector_bar"`
			}
			if err := h.decodeKnownFields(r, &body); err != nil {
				jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid JSON body")), http.StatusBadRequest)
				return
			}
			if body.Name == nil && body.Tags == nil && len(body.FolderID) == 0 && body.SelectorBar == nil {
				jsonErr(w, fmt.Errorf("nothing to change: send name, tags, folder_id and/or selector_bar"), http.StatusBadRequest)
				return
			}
			if body.Name != nil && strings.TrimSpace(*body.Name) == "" {
				jsonErr(w, fmt.Errorf("name must not be empty"), http.StatusBadRequest)
				return
			}
			moveFolder, folderTarget := false, ""
			if len(body.FolderID) > 0 {
				moveFolder = true
				if string(body.FolderID) != "null" {
					if err := json.Unmarshal(body.FolderID, &folderTarget); err != nil {
						jsonErr(w, fmt.Errorf("folder_id must be a folder id, an empty string, or null"), http.StatusBadRequest)
						return
					}
				}
			}
			var dashModelID, dashRevisionID string
			if err := h.db.QueryRow(ctx, `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.dashboard_def WHERE id=$1::uuid`, dashID).Scan(&dashModelID, &dashRevisionID); err != nil {
				jsonErr(w, fmt.Errorf("dashboard not found"), http.StatusNotFound)
				return
			}
			if moveFolder {
				if err := h.validateDashboardFolder(ctx, dashModelID, dashRevisionID, folderTarget); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
			var barJSON *string
			if body.SelectorBar != nil {
				bar, err := modeledit.NormalizeSelectorBar(ctx, h.db, dashModelID, dashRevisionID, *body.SelectorBar)
				if err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
				j := modeledit.SelectorBarJSON(bar)
				barJSON = &j
			}
			if _, err := h.db.Exec(ctx,
				`UPDATE model.dashboard_def
				 SET name=COALESCE($2, name), tags=COALESCE($3, tags),
				     folder_id = CASE WHEN $4::boolean THEN NULLIF($5,'')::uuid ELSE folder_id END,
				     selector_bar = COALESCE($6::jsonb, selector_bar)
				 WHERE id=$1::uuid`,
				dashID, body.Name, optionalTags(body.Tags), moveFolder, folderTarget, barJSON); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				revisionID, appID := h.dashboardScope(ctx, dashID)
				meta := map[string]string{}
				if body.Name != nil {
					meta["name"] = *body.Name
				}
				if body.Tags != nil {
					meta["tags"] = strings.Join(optionalTags(body.Tags), ",")
				}
				if moveFolder {
					meta["folder_id"] = folderTarget
				}
				if barJSON != nil {
					meta["selector_bar"] = *barJSON
				}
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryModelChange, EventType: auditlog.EventDashboardUpdated,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ApplicationID: appID, ResourceType: "dashboard", ResourceID: dashID, RevisionID: revisionID,
					Metadata: meta,
				})
			}
			jsonOK(w, map[string]string{"status": "ok"})
		case http.MethodDelete:
			dashRevisionID, dashAppID := h.dashboardScope(ctx, dashID)
			if _, err := h.db.Exec(ctx, `DELETE FROM model.dashboard_def WHERE id=$1::uuid`, dashID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryModelChange, EventType: auditlog.EventDashboardDeleted,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ApplicationID: dashAppID, ResourceType: "dashboard", ResourceID: dashID, RevisionID: dashRevisionID,
				})
			}
			jsonOK(w, map[string]string{"status": "deleted"})
		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}
		return
	}

	if parts[1] != "widgets" {
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
		return
	}
	widgetID := ""
	if len(parts) == 3 {
		widgetID = parts[2]
	}

	switch {
	case r.Method == http.MethodPost && widgetID == "":
		var body struct {
			WidgetType  string          `json:"widget_type"`
			RefID       *string         `json:"ref_id"`
			Content     *string         `json:"content"`
			SortOrder   int             `json:"sort_order"`
			ColStart    int             `json:"col_start"`
			ColSpan     int             `json:"col_span"`
			PosX        int             `json:"pos_x"`
			PosY        int             `json:"pos_y"`
			SizeW       int             `json:"size_w"`
			SizeH       int             `json:"size_h"`
			WidgetProps json.RawMessage `json:"widget_props"`
			// Title and ShowTitle set the header at placement (it used to
			// take a PATCH after the POST); show_title defaults to on with
			// a title.
			Title     *string `json:"title"`
			ShowTitle *bool   `json:"show_title"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil || body.WidgetType == "" {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("widget_type required")), http.StatusBadRequest)
			return
		}
		if body.SizeW < 20 {
			body.SizeW = 200
		}
		if body.SizeH < 20 {
			body.SizeH = 60
		}
		if err := modeledit.CheckWidgetType(body.WidgetType); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := modeledit.CheckWidgetPropKeys(body.WidgetProps, nil); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := h.validateWidgetRef(ctx, dashID, body.WidgetType, body.RefID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := validateWidgetContent(body.WidgetType, body.Content); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if (body.WidgetType == "form" || body.WidgetType == "board" || body.WidgetType == "gantt") && body.RefID != nil {
			if err := modeledit.CheckRecordWidgetProps(ctx, h.db.For(ctx), body.WidgetType, *body.RefID, body.WidgetProps); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if body.WidgetType == "chart" || body.WidgetType == "grid" {
			gridRef := ""
			if body.RefID != nil {
				gridRef = *body.RefID
			}
			if err := modeledit.CheckWidgetProps(ctx, h.db, body.WidgetType, gridRef, body.WidgetProps); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if body.WidgetType == "forecast" || body.WidgetType == "optimisation" {
			gridRef := ""
			if body.RefID != nil {
				gridRef = *body.RefID
			}
			if err := h.checkServiceWidget(ctx, body.WidgetType, gridRef, body.WidgetProps); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		var widgetPropsForInsert *string
		if len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null" {
			s := string(body.WidgetProps)
			widgetPropsForInsert = &s
		}
		var newID string
		if err := h.db.QueryRow(ctx,
			`INSERT INTO model.dashboard_widget
			  (dashboard_id, widget_type, ref_id, content, sort_order, col_start, col_span, pos_x, pos_y, size_w, size_h, widget_props, title, show_title)
			 VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::jsonb, NULLIF(btrim($13::text),''), $14) RETURNING id::text`,
			dashID, body.WidgetType, body.RefID, body.Content,
			body.SortOrder, body.ColStart, body.ColSpan,
			body.PosX, body.PosY, body.SizeW, body.SizeH, widgetPropsForInsert,
			body.Title, body.ShowTitle != nil && *body.ShowTitle || body.ShowTitle == nil && body.Title != nil && strings.TrimSpace(*body.Title) != "").Scan(&newID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// Resolve revision for audit from the parent dashboard
		var dashRevisionID string
		_ = h.db.QueryRow(ctx,
			`SELECT COALESCE(revision_id::text,'') FROM model.dashboard_def WHERE id=$1::uuid`, dashID,
		).Scan(&dashRevisionID)
		act, _ := h.resolveActor(ctx, r)
		actorID, actorRole := "", ""
		if act != nil {
			actorID, actorRole = act.UserID, strings.Join(act.Roles, ",")
		}
		_, widgetAppID := h.dashboardScope(ctx, dashID)
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWidgetCreated,
			ActorUserID: actorID, ActorRole: actorRole, ApplicationID: widgetAppID,
			ResourceType: "dashboard_widget", ResourceID: newID, RevisionID: dashRevisionID,
			Metadata: map[string]string{"dashboard_id": dashID, "widget_type": body.WidgetType},
		})
		jsonOK(w, map[string]string{"id": newID, "status": "created"})

	case r.Method == http.MethodPatch && widgetID != "":
		var body struct {
			RefID       *string         `json:"ref_id"`
			Content     *string         `json:"content"`
			Title       *string         `json:"title"`
			ShowTitle   *bool           `json:"show_title"`
			WidgetProps json.RawMessage `json:"widget_props"`
			// Vestiges of a pre-free-canvas column layout — nothing reads
			// them today (widget order/placement come from pos_x/pos_y),
			// and the canvas editor never sends them on a layout save.
			// Pointers + COALESCE so an ordinary drag/resize/property save
			// doesn't silently reset them to 0.
			SortOrder *int `json:"sort_order"`
			ColStart  *int `json:"col_start"`
			ColSpan   *int `json:"col_span"`
			// Pointers: a PATCH that carries only widget_props (or only a
			// title) must leave geometry and content alone. Decoding absent
			// geometry as 0 and clamping it to 20 shrank the widget to
			// 20×20 and blanked its content (found live, 2026-09-11 — a
			// chart collapsed to a few pixels after a props-only update).
			PosX  *int `json:"pos_x"`
			PosY  *int `json:"pos_y"`
			SizeW *int `json:"size_w"`
			SizeH *int `json:"size_h"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		if body.SizeW != nil && *body.SizeW < 20 {
			*body.SizeW = 20
		}
		if body.SizeH != nil && *body.SizeH < 20 {
			*body.SizeH = 20
		}
		if (body.RefID != nil && *body.RefID != "") || body.Content != nil {
			var existingType string
			if err := h.db.QueryRow(ctx,
				`SELECT widget_type FROM model.dashboard_widget WHERE id=$1::uuid AND dashboard_id=$2::uuid`,
				widgetID, dashID).Scan(&existingType); err != nil {
				jsonErr(w, fmt.Errorf("widget not found on this dashboard"), http.StatusNotFound)
				return
			}
			if body.RefID != nil && *body.RefID != "" {
				if err := h.validateWidgetRef(ctx, dashID, existingType, body.RefID); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
			if err := validateWidgetContent(existingType, body.Content); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null" {
			var stored []byte
			_ = h.db.QueryRow(ctx, `SELECT COALESCE(widget_props,'null'::jsonb) FROM model.dashboard_widget WHERE id=$1::uuid AND dashboard_id=$2::uuid`,
				widgetID, dashID).Scan(&stored)
			if err := modeledit.CheckWidgetPropKeys(body.WidgetProps, stored); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		if (body.RefID != nil && *body.RefID != "") || (len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null") {
			// A records widget or board as it will be: its table's fields.
			var wType, refID string
			var props []byte
			if err := h.db.QueryRow(ctx,
				`SELECT widget_type, COALESCE(ref_id::text,''), COALESCE(widget_props,'null'::jsonb) FROM model.dashboard_widget WHERE id=$1::uuid AND dashboard_id=$2::uuid`,
				widgetID, dashID).Scan(&wType, &refID, &props); err == nil && (wType == "form" || wType == "board" || wType == "gantt") {
				if body.RefID != nil && *body.RefID != "" {
					refID = *body.RefID
				}
				if len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null" {
					props = body.WidgetProps
				}
				if err := modeledit.CheckRecordWidgetProps(ctx, h.db.For(ctx), wType, refID, props); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
		}
		if (body.RefID != nil && *body.RefID != "") || (len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null") {
			// A Forecast or Optimisation widget as it will be: its grid and
			// its settings.
			var wType, refID string
			var props []byte
			if err := h.db.QueryRow(ctx,
				`SELECT widget_type, COALESCE(ref_id::text,''), COALESCE(widget_props,'null'::jsonb) FROM model.dashboard_widget WHERE id=$1::uuid AND dashboard_id=$2::uuid`,
				widgetID, dashID).Scan(&wType, &refID, &props); err == nil && (wType == "forecast" || wType == "optimisation") {
				if body.RefID != nil && *body.RefID != "" {
					refID = *body.RefID
				}
				if len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null" {
					props = body.WidgetProps
				}
				if err := h.checkServiceWidget(ctx, wType, refID, props); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
		}
		if (body.RefID != nil && *body.RefID != "") || (len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null") {
			// The chart as it will be: the new grid or props, else the stored ones.
			var wType, refID string
			var props []byte
			if err := h.db.QueryRow(ctx,
				`SELECT widget_type, COALESCE(ref_id::text,''), COALESCE(widget_props,'null'::jsonb) FROM model.dashboard_widget WHERE id=$1::uuid AND dashboard_id=$2::uuid`,
				widgetID, dashID).Scan(&wType, &refID, &props); err == nil && (wType == "chart" || wType == "grid") {
				if body.RefID != nil && *body.RefID != "" {
					refID = *body.RefID
				}
				if len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null" {
					props = body.WidgetProps
				}
				if err := modeledit.CheckWidgetProps(ctx, h.db, wType, refID, props); err != nil {
					jsonErr(w, err, http.StatusBadRequest)
					return
				}
			}
		}
		var showTitle *bool
		if body.ShowTitle != nil {
			showTitle = body.ShowTitle
		}
		var widgetProps *string
		if len(body.WidgetProps) > 0 && string(body.WidgetProps) != "null" {
			s := string(body.WidgetProps)
			widgetProps = &s
		}
		updated, err := h.db.Exec(ctx,
			`UPDATE model.dashboard_widget
			 SET ref_id=COALESCE($2, ref_id), content=COALESCE($3, content),
			     sort_order=COALESCE($4, sort_order), col_start=COALESCE($5, col_start), col_span=COALESCE($6, col_span),
			     pos_x=COALESCE($7, pos_x), pos_y=COALESCE($8, pos_y), size_w=COALESCE($9, size_w), size_h=COALESCE($10, size_h),
			     title=COALESCE($11, title),
			     show_title=COALESCE($12, show_title),
			     widget_props=COALESCE($13::jsonb, widget_props)
			 WHERE id=$1::uuid AND dashboard_id=$14::uuid`,
			widgetID, body.RefID, body.Content, body.SortOrder, body.ColStart, body.ColSpan,
			body.PosX, body.PosY, body.SizeW, body.SizeH,
			body.Title, showTitle, widgetProps, dashID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// Zero rows means the widget isn't on this dashboard — report that
		// rather than a cheerful "ok" for a write that never happened.
		if updated.RowsAffected() == 0 {
			jsonErr(w, fmt.Errorf("widget not found on this dashboard"), http.StatusNotFound)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			revisionID, appID := h.dashboardScope(ctx, dashID)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventWidgetUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "dashboard_widget", ResourceID: widgetID, RevisionID: revisionID,
				Metadata: map[string]string{"dashboard_id": dashID},
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})

	case r.Method == http.MethodDelete && widgetID != "":
		revisionID, appID := h.dashboardScope(ctx, dashID)
		// Scoped to the dashboard in the path, which requireResourceAccess
		// above has already authorized. Keying on the widget ID alone let a
		// caller pass their OWN dashboard with someone else's widget ID and
		// mutate it straight through the guard.
		deleted, err := h.db.Exec(ctx, `DELETE FROM model.dashboard_widget WHERE id=$1::uuid AND dashboard_id=$2::uuid`, widgetID, dashID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if deleted.RowsAffected() == 0 {
			jsonErr(w, fmt.Errorf("widget not found on this dashboard"), http.StatusNotFound)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryModelChange, EventType: auditlog.EventWidgetDeleted,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ApplicationID: appID, ResourceType: "dashboard_widget", ResourceID: widgetID, RevisionID: revisionID,
				Metadata: map[string]string{"dashboard_id": dashID},
			})
		}
		jsonOK(w, map[string]string{"status": "deleted"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// ── /api/dashboards  (user read) ────────────────────────────────────

// dashboardAdminBypass reports whether a passes the dashboard-assignment
// filter (business roles' dashboard grants) for modelID's dashboards,
// whatever their own business roles: they administer that application
// (administersApp), so they administer those grants. The folder, list,
// detail and chart-data routes share it. It used to be any of these roles
// held anywhere — a developer of one workspace skipped another workspace's
// assignments where they were a user; held for another
// application, it now counts for nothing. Fails closed.
func (h *handler) dashboardAdminBypass(ctx context.Context, a *actor, modelID string) bool {
	ok, err := h.administersModel(ctx, a, modelID)
	return err == nil && ok
}

// dashboardModel is the model a dashboard belongs to; "" when unknown.
func (h *handler) dashboardModel(ctx context.Context, dashID string) string {
	var modelID string
	_ = h.db.QueryRow(ctx,
		`SELECT model_id::text FROM model.dashboard_def WHERE id=$1::uuid`, dashID,
	).Scan(&modelID)
	return modelID
}

// dashboardRoleClause is the condition, on model.dashboard_def dd, that a
// person (userParam) may open a dashboard: see businessDashboards.
func dashboardRoleClause(adminBypass bool, userParam string) string {
	if adminBypass {
		// Always-true clause that still consumes the user parameter, so
		// both query shapes keep their placeholder/argument counts.
		return ` AND (` + userParam + `::uuid IS NOT NULL)`
	}
	return `
	AND (
	    EXISTS (
	        SELECT 1 FROM identity.business_role_member brm
	        JOIN identity.business_role_dashboard brd ON brd.role_id = brm.role_id
	        WHERE brm.user_id = ` + userParam + `::uuid AND brd.dashboard_id = dd.id
	    )
	    OR NOT EXISTS (
	        SELECT 1 FROM identity.business_role_member brm2
	        JOIN identity.business_role br ON br.id = brm2.role_id
	        JOIN core.workspace w ON w.id = br.workspace_id
	        JOIN core.application app ON app.workspace_id = w.id
	                                  OR (app.workspace_id IS NULL AND app.customer_id = w.customer_id)
	        JOIN core.model m ON m.application_id = app.id
	        WHERE brm2.user_id = ` + userParam + `::uuid AND m.id = dd.model_id
	    )
	)`
}

func (h *handler) businessDashboards(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID, err := h.resolveDemoModelID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve model")
		return
	}
	// Resolve the active revision so users only see dashboards for their revision
	var activeRevisionID string
	_ = h.db.QueryRow(ctx,
		`SELECT COALESCE(active_revision_id::text,'') FROM core.model WHERE id=$1::uuid`, modelID,
	).Scan(&activeRevisionID)

	// Filter by business-role dashboard assignments. Owner-decided
	// semantics (2026-08-30): a user who is a member of NO business role
	// sees every dashboard by default; role membership is what OPTS a user
	// INTO restriction (their roles' grants become their whole world).
	// This replaces the earlier "workspace has roles → unassigned users see
	// nothing" posture, which stranded new users with blank consoles.
	//
	// Business admins (and the developer/admin roles above them) bypass the
	// role filter entirely: they administer the roles and grants themselves,
	// and a business admin with no CFO membership seeing ZERO dashboards was
	// reported live as simply broken.
	adminBypass := h.dashboardAdminBypass(ctx, a, modelID)
	roleFilter := func(userParam string) string { return dashboardRoleClause(adminBypass, userParam) }

	var rows interface {
		Next() bool
		Scan(...any) error
		Close()
	}
	var qErr error
	if activeRevisionID != "" {
		rows, qErr = h.db.Query(ctx,
			`SELECT dd.id::text, dd.name, COALESCE(dd.tags, '{}'), dd.folder_id::text FROM model.dashboard_def dd
			 WHERE dd.model_id=$1::uuid AND dd.revision_id=$2::uuid`+roleFilter("$3")+` ORDER BY dd.sort_order NULLS LAST, dd.name`,
			modelID, activeRevisionID, a.UserID)
	} else {
		rows, qErr = h.db.Query(ctx,
			`SELECT dd.id::text, dd.name, COALESCE(dd.tags, '{}'), dd.folder_id::text FROM model.dashboard_def dd
			 WHERE dd.model_id=$1::uuid`+roleFilter("$2")+` ORDER BY dd.sort_order NULLS LAST, dd.name`,
			modelID, a.UserID)
	}
	if qErr != nil {
		jsonErr(w, qErr, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type item struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Tags     []string `json:"tags"`
		FolderID *string  `json:"folder_id"`
	}
	var list []item
	for rows.Next() {
		var it item
		_ = rows.Scan(&it.ID, &it.Name, &it.Tags, &it.FolderID)
		if it.Tags == nil {
			it.Tags = []string{}
		}
		list = append(list, it)
	}
	if list == nil {
		list = []item{}
	}
	jsonOK(w, list)
}

func (h *handler) businessDashboardDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	dashID := strings.TrimPrefix(r.URL.Path, "/api/dashboards/")
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	// Tenancy gate first. The business-role check below is deliberately
	// permissive — a workspace with no business roles yet lets everyone
	// through — but that fallback is evaluated against the DASHBOARD's
	// workspace and says nothing about the caller's, so on its own it let
	// any authenticated user of any tenant read any dashboard belonging to
	// a role-less workspace (the default state of every new workspace).
	// businessDashboards never had the hole because it filters dd.model_id
	// to the caller's resolved model; this endpoint and the chart-data one
	// resolve no model at all, so they check the dashboard's model against
	// the caller's access scope explicitly.
	if !h.dashboardModelInScope(ctx, a, dashID) {
		jsonErr(w, fmt.Errorf("dashboard not found"), http.StatusNotFound)
		return
	}

	// Verify the user may access this dashboard: either a business role of
	// theirs includes it, or they are a member of no business role at all
	// (unassigned users see everything — mirrors businessDashboards). An
	// administrator passes as on the list and chart-data routes
	// (dashboardAdminBypass): this route had no bypass, so an administrator
	// was listed a dashboard whose definition then answered 404.
	allowed := h.dashboardAdminBypass(ctx, a, h.dashboardModel(ctx, dashID))
	if !allowed {
		if err := h.db.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM model.dashboard_def dd
		    WHERE dd.id = $1::uuid
		      AND (
		          EXISTS (
		              SELECT 1 FROM identity.business_role_member brm
		              JOIN identity.business_role_dashboard brd ON brd.role_id = brm.role_id
		              WHERE brm.user_id = $2::uuid AND brd.dashboard_id = dd.id
		          )
		          OR NOT EXISTS (
		              SELECT 1 FROM identity.business_role_member brm2
		              JOIN identity.business_role br ON br.id = brm2.role_id
		              JOIN core.workspace w ON w.id = br.workspace_id
		              JOIN core.application app ON app.workspace_id = w.id
		                                        OR (app.workspace_id IS NULL AND app.customer_id = w.customer_id)
		              JOIN core.model m ON m.application_id = app.id
		              WHERE brm2.user_id = $2::uuid AND m.id = dd.model_id
		          )
		      )
		)
	`, dashID, a.UserID).Scan(&allowed); err != nil {
			allowed = false
		}
	}
	if !allowed {
		jsonErr(w, fmt.Errorf("dashboard not found"), http.StatusNotFound)
		return
	}

	var name, dashRevisionID string
	var bar json.RawMessage
	if err := h.db.QueryRow(ctx, `SELECT name, selector_bar, COALESCE(revision_id::text, '') FROM model.dashboard_def WHERE id=$1::uuid`, dashID).Scan(&name, &bar, &dashRevisionID); err != nil {
		jsonErr(w, fmt.Errorf("dashboard not found"), http.StatusNotFound)
		return
	}
	// A selector following a metric opens on the member the data says.
	if dashRevisionID != "" {
		bar = modeledit.ResolveSelectorDefaults(ctx, h.db, dashRevisionID, bar)
	}

	wRows, err := h.db.Query(ctx,
		`SELECT w.id::text, w.widget_type, w.ref_id, w.content, w.title, w.show_title, w.widget_props, w.sort_order, w.col_start, w.col_span, w.pos_x, w.pos_y, w.size_w, w.size_h,
		        CASE WHEN w.widget_type = 'chart' THEN
		          (SELECT array_agg(gd.dimension_id::text ORDER BY gd.dimension_id) FROM model.grid_dimension gd WHERE gd.grid_id::text = w.ref_id)
		        END
		   FROM model.dashboard_widget w WHERE w.dashboard_id=$1::uuid ORDER BY w.pos_y, w.pos_x`, dashID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer wRows.Close()
	var widgets []dashboardWidget
	for wRows.Next() {
		var w dashboardWidget
		_ = wRows.Scan(&w.ID, &w.WidgetType, &w.RefID, &w.Content, &w.Title, &w.ShowTitle, &w.WidgetProps, &w.SortOrder, &w.ColStart, &w.ColSpan, &w.PosX, &w.PosY, &w.SizeW, &w.SizeH, &w.GridDimensionIDs)
		widgets = append(widgets, w)
	}
	if widgets == nil {
		widgets = []dashboardWidget{}
	}
	jsonOK(w, dashboardDefResponse{ID: dashID, Name: name, SelectorBar: bar, Widgets: widgets})
}

// validateMemberParent checks that a candidate parent_member_id is legal for a member
// being created/updated in dimension dimID:
//   - if dimID has no parent_dimension_id, the candidate must belong to dimID itself
//     (same-dimension hierarchy — this was previously unchecked).
//   - if dimID has a parent_dimension_id, the candidate must belong to that dimension
//     (cross-dimension hierarchy).
func (h *handler) validateMemberParent(ctx context.Context, dimID string, parentMemberID *string) error {
	if parentMemberID == nil {
		return nil
	}
	var parentDimensionID *string
	if err := h.db.QueryRow(ctx, `SELECT parent_dimension_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&parentDimensionID); err != nil {
		return fmt.Errorf("dimension not found: %w", err)
	}
	expectedDim := dimID
	if parentDimensionID != nil {
		expectedDim = *parentDimensionID
	}
	var candidateDim string
	if err := h.db.QueryRow(ctx, `SELECT dimension_id::text FROM model.dimension_member WHERE id=$1::uuid`, *parentMemberID).Scan(&candidateDim); err != nil {
		return fmt.Errorf("parent member not found: %w", err)
	}
	if candidateDim != expectedDim {
		if parentDimensionID != nil {
			return fmt.Errorf("parent member must belong to the declared parent dimension")
		}
		return fmt.Errorf("parent member must belong to the same dimension")
	}
	return nil
}

// applyInputAggregation rewrites totals for input metrics the plain SUM
// above does not answer, from the same leaf values:
//   - agg_rule average and count combine the leaves FLAT (the mean of the
//     leaves with a recorded value; the number of those whose value is not
//     0), never level by level — the rule rollup.Resolve, the scheduler's
//     totals and chart-data use, so a World row equals the grand total;
//   - on a time dimension, the non-time leaves combine by agg_rule per leaf
//     period and the periods reduce by time_summary (a closing balance is
//     its LAST period, not the sum of every period's balance) — the
//     scheduler's summarizeOverTime.
//
// The leaves are this request's own (scope/hidden-filtered) cells, or — on
// the cell-less totals-only path (fromStore) — the input-value map the
// scheduler reads, restricted to the scope's subtrees.
func (h *handler) applyInputAggregation(
	ctx context.Context, modelID, revisionID string,
	allMetrics []metricRow, metricDims map[string][]string, allDims []gridDimension,
	cells, totals map[string]float64, fromStore bool, scopeSubtrees map[string]map[string]bool, scopePinned map[string]string,
) error {
	rdims := toRollupDims(allDims)
	var store *calculation.Store
	for _, m := range allMetrics {
		if !m.IsInput {
			continue
		}
		ownDims := metricDims[m.ID]
		if len(ownDims) == 0 {
			continue // one value: its total is that value
		}
		// none (an index, a pick-list) is reduced here too: no total above
		// one leaf (combineLeaves).
		flat := m.AggRule == string(rollup.AggAverage) || m.AggRule == string(rollup.AggCount) || m.AggRule == string(rollup.AggNone)
		axis := timeAxisOf(rdims, ownDims)
		if sub, pinned := scopeSubtrees[timeAxisID(axis)]; pinned {
			// An average counts every period of the scope (combineLeaves):
			// a FY2026 pin averages over 2026's months, not every month.
			trimmed := *axis
			trimmed.Members = nil
			for _, mem := range axis.Members {
				if sub[mem.Code] {
					trimmed.Members = append(trimmed.Members, mem)
				}
			}
			axis = &trimmed
		}
		timeReduced := axis != nil && m.TimeSummary != "" && m.TimeSummary != "sum"
		// A dimension totalling as one member (first, last) or not at all
		// (none; migration 174): the total reads that member's leaves.
		memberRules := rollup.HasMemberRules(rdims, m.ID, ownDims)
		var ruled map[string]string
		if memberRules {
			rc, ok := rollup.RuleCombo(rdims, m.ID, ownDims, scopePinned)
			if !ok {
				delete(totals, m.ID)
				continue
			}
			ruled = map[string]string{}
			for _, d := range ownDims {
				if code, pinned := rc[d]; pinned && rdims[d].RuleFor(m.ID) != "" && rdims[d].RuleFor(m.ID) != rollup.TotalSum {
					ruled[d] = code
				}
			}
		}
		if !flat && !timeReduced && !memberRules {
			continue // the SUM above is the answer
		}
		rule := m.AggRule
		if !flat {
			rule = string(rollup.AggSum)
		}
		var leaves []leafValue
		if fromStore {
			if store == nil {
				store = calculation.NewStore(h.db.For(ctx))
			}
			valueMap, err := store.LoadInputValueMap(ctx, modelID, revisionID, m.ID)
			if err != nil {
				return err
			}
			for key, v := range valueMap {
				var dm map[string]string
				if json.Unmarshal([]byte(key), &dm) != nil {
					continue
				}
				inScope := true
				for dimID, sub := range scopeSubtrees {
					if code, pinned := dm[dimID]; pinned && !sub[code] {
						inScope = false
						break
					}
				}
				if inScope && atRuled(dm, ruled) {
					leaves = append(leaves, leafValue{combo: dm, value: v})
				}
			}
		} else {
			prefix := m.ID + ":"
			for key, v := range cells {
				if !strings.HasPrefix(key, prefix) {
					continue
				}
				codes := strings.Split(key[len(prefix):], ":")
				if len(codes) != len(ownDims) {
					continue
				}
				combo := make(map[string]string, len(ownDims))
				for i, dimID := range ownDims {
					combo[dimID] = codes[i]
				}
				if atRuled(combo, ruled) {
					leaves = append(leaves, leafValue{combo: combo, value: v})
				}
			}
		}
		oneLeaf := true // the scope pins every non-time dimension to one leaf
		for _, d := range ownDims {
			if dim := rdims[d]; dim == nil || dim.IsTime {
				continue
			} else if _, one := ruled[d]; one {
				continue // the total rule reads one member
			} else if sub, pinned := scopeSubtrees[d]; pinned {
				oneLeaf = oneLeaf && len(sub) == 1
			} else {
				oneLeaf = oneLeaf && len(dim.Members) == 1
			}
		}
		if total, ok := combineLeaves(leaves, axis, rule, m.TimeSummary, oneLeaf); ok {
			totals[m.ID] = total
		} else {
			delete(totals, m.ID)
		}
	}
	return nil
}

// atRuled reports whether combo is at the member each total rule chose
// (dimension id → code; nil: every combo is).
func atRuled(combo, ruled map[string]string) bool {
	for d, code := range ruled {
		if combo[d] != code {
			return false
		}
	}
	return true
}

// gridValuesTx runs one grid change that moves stored values
// (modeledit.AddGridDimension, modeledit.AttachGridMetric) in a transaction.
func (h *handler) gridValuesTx(ctx context.Context, change func(pgx.Tx) error) error {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// gridValuesErr answers a refused grid change: 409 with its code when the
// values or postings refuse it (with the dimensions and count a client asks
// the member for), 400 for a member that cannot hold values or a time rule.
func gridValuesErr(w http.ResponseWriter, err error) {
	if ge, ok := modeledit.IsGridValuesError(err); ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": ge.Message, "code": ge.Code,
			"dimension_ids": ge.DimensionIDs, "count": ge.Count})
		return
	}
	if me := (*writeguard.MemberError)(nil); errors.As(err, &me) {
		jsonCodeErr(w, http.StatusBadRequest, me.Code, me.Message)
		return
	}
	if metricformula.IsValidationError(err) {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	jsonErr(w, err, http.StatusInternalServerError)
}

// gridChangeTx applies one grid membership change and runs validate on the
// grid in the same transaction; a validation error rolls the change back.
func (h *handler) gridChangeTx(ctx context.Context, gridID string,
	validate func(ctx context.Context, q metricformula.Querier, modelID, revisionID, gridID string) error,
	sql string, args ...any) error {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return err
	}
	var modelID, revisionID string
	if err := tx.QueryRow(ctx,
		`SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`, gridID,
	).Scan(&modelID, &revisionID); err != nil {
		return err
	}
	if err := validate(ctx, tx, modelID, revisionID, gridID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// memberPeriod: see modeledit.MemberPeriod.
func (h *handler) memberPeriod(ctx context.Context, dimID, start, end string) (timedim.Period, bool, bool, error) {
	return modeledit.MemberPeriod(ctx, h.db.For(ctx), dimID, start, end)
}

// rawField is one top-level key of a JSON object body, as sent (nil when
// absent or the body is no object).
func rawField(body []byte, key string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	return m[key]
}

// fillUnsentMemberFields gives the fields a member PATCH did not send their
// stored values: code, label, parent (an explicit null moves the member to
// the top) and, for a dated period, its start and end.
func (h *handler) fillUnsentMemberFields(ctx context.Context, memberID string, sent map[string]json.RawMessage,
	code, label *string, parent **string, start, end *string) error {
	var curCode, curLabel string
	var curParent, curStart, curEnd *string
	if err := h.db.QueryRow(ctx, `
		SELECT code, label, parent_member_id::text, to_char(period_start, 'YYYY-MM-DD'), to_char(period_end, 'YYYY-MM-DD')
		FROM model.dimension_member WHERE id = $1::uuid`, memberID,
	).Scan(&curCode, &curLabel, &curParent, &curStart, &curEnd); err != nil {
		return err
	}
	if _, ok := sent["code"]; !ok {
		*code = curCode
	}
	if _, ok := sent["label"]; !ok {
		*label = curLabel
	}
	if _, ok := sent["parent_member_id"]; !ok {
		*parent = curParent
	}
	_, hasStart := sent["period_start"]
	_, hasEnd := sent["period_end"]
	if !hasStart && !hasEnd && curStart != nil && curEnd != nil {
		*start, *end = *curStart, *curEnd
	}
	return nil
}

// writeTimeMember: see modeledit.WriteTimeMember.
func (h *handler) writeTimeMember(ctx context.Context, dimID, memberID, code, label string, p timedim.Period, dated bool, parentID *string) (string, error) {
	return modeledit.WriteTimeMember(ctx, h.db, dimID, memberID, code, label, p, dated, parentID)
}

// deleteMemberReindexed: see modeledit.DeleteMember.
func (h *handler) deleteMemberReindexed(ctx context.Context, dimID, memberID string) error {
	return modeledit.DeleteMember(ctx, h.db, dimID, memberID)
}

// generateTimeMembers is POST /api/developer/dimensions/{id}/members/generate
// {start, end}: contiguous periods of the dimension's granularity, validated
// together with any existing members and indexed by the shared service.
func (h *handler) generateTimeMembers(w http.ResponseWriter, r *http.Request, dimID string) {
	ctx := r.Context()
	var body struct {
		Start string `json:"start"`
		End   string `json:"end"`
		// Optional aggregate period (H1, FY26) the generated leaves go under.
		ParentMemberID *string `json:"parent_member_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	if body.ParentMemberID != nil {
		if err := h.validateMemberParent(ctx, dimID, body.ParentMemberID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
	}
	cfg, err := timedim.LoadConfig(ctx, h.db.For(ctx), dimID)
	if err != nil {
		jsonErr(w, fmt.Errorf("dimension not found"), http.StatusNotFound)
		return
	}
	if cfg.Type != timedim.TypeTime {
		jsonErr(w, fmt.Errorf("periods can only be generated for a time dimension"), http.StatusBadRequest)
		return
	}
	start, err := timedim.ParseDate(body.Start)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	end, err := timedim.ParseDate(body.End)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	periods, err := timedim.GeneratePeriods(cfg, start, end)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if cid, _ := h.customerOfDimension(ctx, dimID); cid != "" && h.plans != nil {
		if err := h.plans.CheckMembers(ctx, h.db.For(ctx), cid, dimID, len(periods)); err != nil {
			h.jsonLimitErr(w, err)
			return
		}
	}
	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	created, err := modeledit.InsertPeriods(ctx, tx, dimID, cfg.Granularity, periods, body.ParentMemberID)
	if err != nil {
		var te *timedim.Error
		if errors.As(err, &te) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var modelID string
	_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&modelID)
	if modelID != "" && created > 0 {
		go h.recalcDimensionRevision(context.WithoutCancel(ctx), modelID, dimID) //nolint:contextcheck
		// The pass above visits revisions holding typed values; a metric
		// reading the period set in a revision without any moves here.
		h.recalcDimensionLater(context.WithoutCancel(ctx), dimID, false, "") //nolint:contextcheck
	}
	h.auditDimensionUpdated(ctx, r, dimID, "members_generated", map[string]string{"count": strconv.Itoa(created), "start": body.Start, "end": body.End})
	jsonOK(w, map[string]any{"created": created})
}

// memberHasAncestor walks the parent_member_id chain starting at startID (capped at depth
// 20, matching the frontend's recursion guard) and reports whether targetID appears in it.
// Used to reject cycles when re-parenting a member to one of its own descendants.
func (h *handler) memberHasAncestor(ctx context.Context, startID, targetID string) bool {
	cur := startID
	for i := 0; i < 20; i++ {
		if cur == targetID {
			return true
		}
		var next *string
		if err := h.db.QueryRow(ctx, `SELECT parent_member_id::text FROM model.dimension_member WHERE id=$1::uuid`, cur).Scan(&next); err != nil || next == nil {
			return false
		}
		cur = *next
	}
	return false
}

// workflowStore is a workflow store on ctx's database that logs its
// best-effort failures through the gateway's logger: a recipient query that
// fails, a recalculation it may not fail the request for. Built bare, the
// store discarded them, so a broken query notified nobody unseen.
func (h *handler) workflowStore(ctx context.Context) *workflow.Store {
	return workflow.NewStore(h.db.For(ctx)).WithLogger(h.log).WithRecordStatus(h.workflowSetsRecordStatus)
}

// recalcAfterDimChange triggers RecalcAffected for every (revision, input-metric) pair that
// was touched by a dimension-member change, ensuring calc results stay consistent.
// backgroundRecalc guards a recalculation that runs after its request has
// returned: it bounds it with calculation.RecalcTimeout, and the returned
// done — deferred directly, so its recover sees a panic — cancels that
// deadline and turns a panic into a log line. An unrecovered panic in such a
// goroutine stops the gateway for every tenant; the scheduler recovers its
// own, and this covers the gateway code around it.
func (h *handler) backgroundRecalc(ctx context.Context, what string) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(ctx, calculation.RecalcTimeout)
	return ctx, func() {
		cancel()
		if r := recover(); r != nil {
			h.log.Error().Str("recalc", what).Interface("panic", r).Str("stack", string(debug.Stack())).
				Msg("background recalculation panicked; the gateway carries on")
		}
	}
}

func (h *handler) recalcAfterDimChange(ctx context.Context, modelID string, affected []struct{ RevisionID, MetricID string }) {
	ctx, done := h.backgroundRecalc(ctx, "recalculation after a dimension change")
	defer done()
	if len(affected) == 0 {
		return
	}
	// Group metric IDs by revision so we make one RecalcAffected call per revision.
	byRev := make(map[string][]string)
	for _, a := range affected {
		byRev[a.RevisionID] = append(byRev[a.RevisionID], a.MetricID)
	}
	calcStore := calculation.NewStore(h.db.For(ctx))
	sched := calculation.NewScheduler(h.log, calcStore)
	for revID, metricIDs := range byRev {
		if err := sched.RecalcAffected(ctx, modelID, revID, metricIDs); err != nil {
			h.log.Warn().Err(err).Str("model", modelID).Str("revision", revID).
				Msg("recalc after dim change failed")
		}
	}
}

// recalcDimensionDependents recomputes the calculated metrics whose formula
// reads the dimension (a bare name, dim.property, PARENT, LOOKUP or a
// criteria range) and their dependents, after a change to its members or
// property declarations (contract C8). Callers run it in the background like
// the other dimension-change recalcs.
func (h *handler) recalcDimensionDependents(ctx context.Context, dimID string) {
	h.dimensionPassMarked(ctx, dimID, func(ctx context.Context) { h.dimensionDependentsPass(ctx, dimID) })
}

func (h *handler) dimensionDependentsPass(ctx context.Context, dimID string) {
	ctx, done := h.backgroundRecalc(ctx, "recalculation of a dimension's dependents")
	defer done()
	sched := calculation.NewScheduler(h.log, calculation.NewStore(h.db.For(ctx)))
	if err := sched.RecalcDimensionDependents(ctx, dimID); err != nil {
		h.log.Warn().Err(err).Str("dimension", dimID).Msg("recalc after dimension change failed")
	}
}

// membersAddedPass recalculates after a load created the members codes of
// dimID and changed nothing else (calculation.RecalcMembersAdded).
func (h *handler) membersAddedPass(ctx context.Context, dimID string, codes []string) {
	ctx, done := h.backgroundRecalc(ctx, "recalculation after members were added")
	defer done()
	sched := calculation.NewScheduler(h.log, calculation.NewStore(h.db.For(ctx)))
	if err := sched.RecalcMembersAdded(ctx, dimID, codes); err != nil {
		h.log.Warn().Err(err).Str("dimension", dimID).Msg("recalculation after members were added failed")
	}
}

// memberPropertiesPass recalculates after the properties of member code of
// dimID changed (calculation.RecalcMemberProperties); recalcDimensionLater
// runs it in the background.
func (h *handler) memberPropertiesPass(ctx context.Context, dimID, code string, props []string) {
	ctx, done := h.backgroundRecalc(ctx, "recalculation after a member's properties changed")
	defer done()
	var codes []string
	if code != "" {
		codes = []string{code}
	}
	sched := calculation.NewScheduler(h.log, calculation.NewStore(h.db.For(ctx)))
	if err := sched.RecalcMemberPropertiesChanged(ctx, dimID, codes, props); err != nil {
		h.log.Warn().Err(err).Str("dimension", dimID).Msg("recalculation after a member's properties changed failed")
	}
}

// dimensionPassMarked runs fn, a recalculation after a change to dimension
// dimID, with the revisions it recalculates marked as awaiting a pass
// (calculation.RequestRecalc) until it ends: a workflow condition decided
// meanwhile waits for it, and the grid shows the calculated cells as
// pending. Such passes were not marked, so a condition read the values from
// before the period set or a member changed (2026-11-09).
func (h *handler) dimensionPassMarked(ctx context.Context, dimID string, fn func(ctx context.Context)) {
	seqs := h.markDimensionRevisions(ctx, dimID, false)
	defer func() {
		for rev, seq := range seqs {
			h.recalcDone(context.WithoutCancel(ctx), rev, seq)
		}
	}()
	fn(withPendingRecalcs(ctx, seqs))
}

// recalcDimensionLater is recalcDimensionDependents (memberCode "" ) or
// recalcMemberProperties after the request has answered: the revisions are
// marked before it answers, so nothing decided after the answer misses the
// pass.
func (h *handler) recalcDimensionLater(ctx context.Context, dimID string, properties bool, memberCode string) {
	h.recalcMemberPropertiesLater(ctx, dimID, properties, memberCode, nil)
}

// recalcMemberPropertiesLater is recalcDimensionLater naming, for a member's
// properties, which changed (props, lower-case keys; nil: any): the pass
// starts only from what reads them (calculation.RecalcMemberPropertiesChanged).
func (h *handler) recalcMemberPropertiesLater(ctx context.Context, dimID string, properties bool, memberCode string, props []string) {
	seqs := h.markDimensionRevisions(ctx, dimID, properties)
	keep := context.WithoutCancel(ctx)
	go func() {
		defer func() {
			for rev, seq := range seqs {
				h.recalcDone(keep, rev, seq)
			}
		}()
		marked := withPendingRecalcs(keep, seqs)
		if properties {
			h.memberPropertiesPass(marked, dimID, memberCode, props)
		} else {
			h.dimensionDependentsPass(marked, dimID)
		}
	}()
}

// markDimensionRevisions marks the revisions a change to dimID recalculates
// — its own, or every revision of its model for a dimension of none — as
// awaiting a pass, and returns each one's request number. awaitingPlan, for a
// member's properties (a pass following the cells they reach): the request
// reaches no read until its pass publishes its plan
// (calculation.RequestRecalcAwaitingPlan); otherwise it is the whole revision
// from the moment it is asked — a member added or removed is recalculated
// whole, and a read that showed nothing pending until that pass started
// answered unchanged and then, all at once, recalculating (2026-12-15).
func (h *handler) markDimensionRevisions(ctx context.Context, dimID string, awaitingPlan bool) map[string]int64 {
	seqs := map[string]int64{}
	rows, err := h.db.For(ctx).Query(ctx, `
		SELECT r.id::text FROM model.dimension_def d
		JOIN model.revision r ON r.model_id = d.model_id AND (d.revision_id IS NULL OR r.id = d.revision_id)
		WHERE d.id = $1::uuid`, dimID)
	if err != nil {
		h.log.Warn().Err(err).Str("dimension", dimID).Msg("mark the revisions a dimension change recalculates")
		return seqs
	}
	var revs []string
	for rows.Next() {
		var rev string
		if rows.Scan(&rev) == nil {
			revs = append(revs, rev)
		}
	}
	rows.Close()
	for _, rev := range revs {
		if !awaitingPlan {
			seqs[rev] = h.requestRecalc(ctx, rev)
			continue
		}
		seq, err := calculation.RequestRecalcAwaitingPlan(ctx, h.db.For(ctx), rev)
		if err != nil {
			h.log.Warn().Err(err).Str("revision", rev).Msg("record a pending recalculation")
		}
		seqs[rev] = seq
	}
	return seqs
}

// groupedFieldChanged reports whether a record edit of form (a table keeping
// a dimension) changed a field whose property a grouping groups the
// dimension's members by, or the record's code: then the members under each
// grouping member move and every metric reading through one is recalculated.
// When it cannot tell, it says yes.
func (h *handler) groupedFieldChanged(ctx context.Context, form *crudapp.FormDef, before, after map[string]any) bool {
	if c := form.CodeField(); c != nil && fmt.Sprint(before[c.Name]) != fmt.Sprint(after[c.Name]) {
		return true
	}
	rows, err := h.db.For(ctx).Query(ctx, `SELECT lower(source_property) FROM model.dimension_def
		WHERE source_dimension_id = $1::uuid AND COALESCE(source_property, '') <> ''`, form.KeepsDimensionID)
	if err != nil {
		return true
	}
	grouped := map[string]bool{}
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			grouped[recordpost.IdentKey(p)] = true
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return true
	}
	for _, f := range form.Fields {
		if grouped[recordpost.IdentKey(f.Name)] && fmt.Sprint(before[f.Name]) != fmt.Sprint(after[f.Name]) {
			return true
		}
	}
	return false
}

// sameOptionalID reports whether two optional IDs are equal (both absent,
// or both present and equal).
func sameOptionalID(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// recalcDimensionRevision recalculates every calculated metric
// downstream of any input — the same blunt-but-correct "recalc everything"
// pattern developerMetricAction's own PATCH case already uses after a
// formula edit — in the revision dimensionID belongs to. Used for changes
// (like dimension-member deletion) that can affect an aggregate calc
// metric's value without touching model.calc_dependency at all, so there's
// no specific affected-metric list to target precisely.
//
// A dimension and its members belong to one revision: a change to them used
// to recalculate every revision of the model holding data, approved ones
// included (2026-11-09). A legacy dimension with no revision still
// recalculates every revision with data, as all of them read it
// (metricRecalcRevisions).
func (h *handler) recalcDimensionRevision(ctx context.Context, modelID, dimensionID string) {
	ctx, done := h.backgroundRecalc(ctx, "recalculation after a dimension change")
	defer done()
	var dimRevisionID string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text, '') FROM model.dimension_def WHERE id=$1::uuid`, dimensionID).Scan(&dimRevisionID); err != nil {
		h.log.Warn().Err(err).Str("dimension", dimensionID).Msg("recalc after a dimension change: dimension not found")
		return
	}
	inputRows, _ := h.db.Query(ctx,
		`SELECT id::text FROM model.metric_def WHERE model_id=$1::uuid AND is_input=true
		   AND ($2 = '' OR revision_id IS NULL OR revision_id = NULLIF($2, '')::uuid)`, modelID, dimRevisionID)
	var inputIDs []string
	for inputRows.Next() {
		var id string
		_ = inputRows.Scan(&id)
		inputIDs = append(inputIDs, id)
	}
	inputRows.Close()
	if len(inputIDs) == 0 {
		return
	}

	calcStore := calculation.NewStore(h.db.For(ctx))
	sched := calculation.NewScheduler(h.log, calcStore)
	for _, rid := range h.metricRecalcRevisions(ctx, modelID, dimRevisionID) {
		if err := sched.RecalcFromAllInputs(ctx, modelID, rid, inputIDs); err != nil {
			h.log.Warn().Err(err).Str("model", modelID).Str("revision", rid).
				Msg("recalc all inputs failed")
		}
	}
}

// metricRecalcRevisions is the revisions an edit or delete of a metric
// recalculates: the metric's own revision, data or not, since metric_def rows
// are per revision. A legacy metric with no revision recalculates every
// revision of the model that holds data, as all of them read it.
func (h *handler) metricRecalcRevisions(ctx context.Context, modelID, metricRevisionID string) []string {
	if metricRevisionID != "" {
		return []string{metricRevisionID}
	}
	revRows, err := h.db.Query(ctx,
		`SELECT DISTINCT revision_id::text FROM runtime.fact_input WHERE model_id=$1::uuid AND revision_id IS NOT NULL`, modelID)
	if err != nil {
		return nil
	}
	defer revRows.Close()
	var revIDs []string
	for revRows.Next() {
		var rid string
		if revRows.Scan(&rid) == nil {
			revIDs = append(revIDs, rid)
		}
	}
	return revIDs
}

// splitParentFactData: see modeledit.SplitParentFacts.
func (h *handler) splitParentFactData(ctx context.Context, dimID, parentMemberID, childCode, modelID string) ([]struct{ RevisionID, MetricID string }, error) {
	return modeledit.SplitParentFacts(ctx, h.db, dimID, parentMemberID, childCode, modelID)
}

// ── Business-Admin: helpers ────────────────────────────────────────────────────

// baWorkspaceModel resolves (workspaceID, modelID) for the acting business
// admin, on the business_admin-only routes (users, access rules, pickers).
func (h *handler) baWorkspaceModel(ctx context.Context, r *http.Request) (wsID, modelID string, err error) {
	return h.baWorkspaceModelFor(ctx, r, false)
}

// baOrDevWorkspaceModel is baWorkspaceModel for the business-role routes a
// developer shares (baOrDev): a developer's tenant-wide reach counts there.
func (h *handler) baOrDevWorkspaceModel(ctx context.Context, r *http.Request) (wsID, modelID string, err error) {
	return h.baWorkspaceModelFor(ctx, r, true)
}

// baWorkspaceModelFor resolves the workspace whose business roles, users and
// access rules the caller administers, and the model it has open, and
// refuses (errAccessDenied) a caller who may not administer that workspace
// (canAdministerWorkspace). Opening the application is not enough: a
// business_user role, or a business_admin role held in another workspace,
// opens nothing to administer here.
func (h *handler) baWorkspaceModelFor(ctx context.Context, r *http.Request, allowDeveloper bool) (wsID, modelID string, err error) {
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", errNotSignedIn, err)
	}
	if appID, _ := ctx.Value(appIDCtxKey).(string); appID != "" {
		// actorCanAccessApp keeps user_app_access/user_model_access
		// narrowing a business admin to some applications.
		canAccessApp, err := h.actorCanAccessApp(ctx, act, appID)
		if err != nil {
			return "", "", err
		}
		if !canAccessApp {
			return "", "", errAccessDenied
		}
		// The model is the one the admin has open: the switcher's choice
		// (X-Model-Id) when it is this application's, else the model
		// resolveDemoModelID opens — the default, the newest, name, id.
		var appWorkspaceID *string
		var customerID string
		if err := h.db.QueryRow(ctx, `
			SELECT app.workspace_id::text, app.customer_id::text, m.id::text
			FROM core.application app
			JOIN core.model m ON m.application_id = app.id
			WHERE app.id = $1::uuid
			ORDER BY (m.id = app.default_model_id) IS TRUE DESC, m.created_at DESC, m.name, m.id
			LIMIT 1
		`, appID).Scan(&appWorkspaceID, &customerID, &modelID); err != nil {
			return "", "", err
		}
		hdrModel, hErr := h.headerModelInApp(ctx, r, appID, act)
		if hErr != nil {
			return "", "", hErr
		}
		if hdrModel != "" {
			modelID = hdrModel
		}
		if appWorkspaceID != nil {
			wsID = *appWorkspaceID
		} else {
			// App has no legacy workspace_id — it was created via
			// POST /api/admin/applications, which scopes an app directly to
			// a customer (migration 030_flatten_hierarchy.sql), not a
			// workspace. Such an application belongs to every workspace of
			// its tenant (roleReachesAppSQL, workflowAdminScopeSQL), while
			// identity.business_role/role_assignment are still
			// workspace-scoped, so resolve one via the customer instead:
			// the workspace where the actor is business admin, else one
			// where they hold any role, else the customer's oldest
			// ("Default", auto-created at tenant creation) workspace.
			if err := h.db.QueryRow(ctx, `
				SELECT ws.id::text FROM core.workspace ws
				JOIN identity.role_assignment ra ON ra.workspace_id = ws.id
				WHERE ws.customer_id = $1::uuid AND ra.user_id = $2::uuid
				ORDER BY (ra.role = 'business_admin') DESC, ws.created_at, ws.id LIMIT 1
			`, customerID, act.UserID).Scan(&wsID); err != nil {
				if err := h.db.QueryRow(ctx, `
					SELECT id::text FROM core.workspace WHERE customer_id=$1::uuid ORDER BY created_at LIMIT 1
				`, customerID).Scan(&wsID); err != nil {
					return "", modelID, fmt.Errorf("no workspace for customer: %w", err)
				}
			}
		}
		ok, err := h.canAdministerWorkspace(ctx, act, wsID, allowDeveloper)
		if err != nil {
			return "", "", err
		}
		if !ok {
			return "", "", errAccessDenied
		}
		return wsID, modelID, nil
	}
	// Prefer the workspace where the actor holds business_admin, so Dana's
	// admin operations always land in Finance & Budget rather than Finance.
	err = h.db.QueryRow(ctx,
		`SELECT workspace_id::text FROM identity.role_assignment
		 WHERE user_id=$1::uuid AND workspace_id IS NOT NULL AND role='business_admin'
		 LIMIT 1`, act.UserID,
	).Scan(&wsID)
	if err != nil {
		// Fallback: any workspace with a role assignment
		err = h.db.QueryRow(ctx,
			`SELECT workspace_id::text FROM identity.role_assignment
			 WHERE user_id=$1::uuid AND workspace_id IS NOT NULL LIMIT 1`, act.UserID,
		).Scan(&wsID)
		if err != nil {
			return "", "", fmt.Errorf("no workspace for actor: %w", err)
		}
	}
	// The fallback can land on a workspace where the caller is only a
	// user — with an unscoped (inert) business_admin grant, say.
	if ok, err := h.canAdministerWorkspace(ctx, act, wsID, allowDeveloper); err != nil {
		return "", "", err
	} else if !ok {
		return "", "", errAccessDenied
	}
	err = h.db.QueryRow(ctx,
		`SELECT m.id::text FROM core.model m
		 JOIN core.application app ON app.id = m.application_id
		 WHERE app.workspace_id=$1::uuid
		 ORDER BY (m.id = app.default_model_id) IS TRUE DESC, m.created_at DESC, m.name, m.id
		 LIMIT 1`, wsID,
	).Scan(&modelID)
	if err != nil {
		return wsID, "", fmt.Errorf("no model for workspace: %w", err)
	}
	return wsID, modelID, nil
}

// canAdministerWorkspace reports whether act may administer the business
// roles, users and access rules of workspace wsID. Business roles are
// workspace-scoped (see resolveDemoModelID): a business admin administers
// the workspace it holds business_admin in, and no other — not another
// workspace of the same tenant, not one where it is only a user,
// and not through an unscoped business_admin grant (isBusinessRole: inert).
// A tenant admin administers every workspace of its tenants
// (adminCanAccessWorkspace), a platform admin or platform-level developer
// every workspace. On the routes a developer shares (allowDeveloper, the
// baOrDev roles routes), a developer — a tenant-wide builder — administers
// every workspace of a tenant it builds in: a developer role in one of its
// workspaces, or an unscoped developer grant held by an account that belongs
// to it or, with no tenant of its own, holds application or model grants in
// it (roleReachesAppSQL). A developer role held in another tenant's
// workspace does not make its holder a builder of its own tenant.
func (h *handler) canAdministerWorkspace(ctx context.Context, act *actor, wsID string, allowDeveloper bool) (bool, error) {
	if act.hasRole("platform_admin") || h.isGlobalBuilder(ctx, act) {
		return true, nil
	}
	// A tenant admin administers every workspace of its tenant here only
	// when it also holds, in that tenant, a role that opens these routes:
	// business_admin, or developer on the routes a developer shares. A
	// developer of tenant A who was tenant admin of B reached B's roles
	// through the guard A's role passed and the arm B's grant opened —
	// neither grant allowed it alone (decided 2026-11-08).
	if act.hasRole("tenant_admin") {
		var opensHere bool
		if err := h.db.QueryRow(ctx, `
			SELECT EXISTS (
			    SELECT 1 FROM identity.role_assignment ra
			    JOIN core.workspace rw ON rw.id = ra.workspace_id
			    JOIN core.workspace tw ON tw.id = $2::uuid
			    WHERE ra.user_id = $1::uuid AND rw.customer_id = tw.customer_id
			      AND (ra.role = 'business_admin' OR ($3::bool AND ra.role = 'developer'))
			) OR ($3::bool AND EXISTS (
			    SELECT 1 FROM identity."user" u
			    JOIN identity.role_assignment dra ON dra.user_id = u.id AND dra.role = 'developer' AND dra.workspace_id IS NULL
			    JOIN core.workspace tw ON tw.id = $2::uuid
			    WHERE u.id = $1::uuid AND u.customer_id = tw.customer_id))`,
			act.UserID, wsID, allowDeveloper).Scan(&opensHere); err != nil {
			return false, err
		}
		if opensHere {
			if ok, err := h.adminCanAccessWorkspace(ctx, act, wsID); err != nil || ok {
				return ok, err
			}
		}
	}
	var ok bool
	err := h.db.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM identity.role_assignment ra
		    WHERE ra.user_id = $1::uuid AND ra.role = 'business_admin' AND ra.workspace_id = $2::uuid
		) OR ($3::bool AND (
		    EXISTS (
		        SELECT 1 FROM identity.role_assignment ra
		        JOIN core.workspace rw ON rw.id = ra.workspace_id
		        JOIN core.workspace tw ON tw.id = $2::uuid
		        WHERE ra.user_id = $1::uuid AND ra.role = 'developer' AND rw.customer_id = tw.customer_id
		    ) OR EXISTS (
		        SELECT 1 FROM identity."user" u
		        JOIN identity.role_assignment dra ON dra.user_id = u.id
		             AND dra.role = 'developer' AND dra.workspace_id IS NULL
		        JOIN core.workspace tw ON tw.id = $2::uuid
		        WHERE u.id = $1::uuid AND u.customer_id = tw.customer_id
		    ) OR `+customerlessGrantTenantSQL("$1::uuid", "(SELECT customer_id FROM core.workspace WHERE id = $2::uuid)")+`
		))
	`, act.UserID, wsID, allowDeveloper).Scan(&ok)
	return ok, err
}

// ── Business-Admin: GET /api/business-admin/available ─────────────────────────

func (h *handler) baAvailable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	_, modelID, err := h.baWorkspaceModel(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}
	kind := r.URL.Query().Get("type") // dashboards | metrics | dimensions

	type item struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Group string `json:"group,omitempty"`
	}

	// The pickers below list the ACTIVE revision; the calling admin's own
	// rules resolve against it by lineage and fail closed.
	loadActiveRules := func() (dimRules, metricRules map[string]string, ok bool) {
		var activeRev string
		if err := h.db.QueryRow(ctx,
			`SELECT COALESCE(active_revision_id::text, '') FROM core.model WHERE id=$1::uuid`, modelID,
		).Scan(&activeRev); err != nil {
			jsonErr(w, fmt.Errorf("resolve active revision: %w", err), http.StatusInternalServerError)
			return nil, nil, false
		}
		dimRules, metricRules, err := loadUserAccessRules(ctx, h.db, act.UserID, activeRev)
		if err != nil {
			jsonErr(w, fmt.Errorf("load access rules: %w", err), http.StatusInternalServerError)
			return nil, nil, false
		}
		return dimRules, metricRules, true
	}

	switch kind {
	case "dimension_members":
		// Filtered by the calling admin's OWN identity.user_access_rule —
		// this picker configures OTHER users' access rules, but was itself
		// unfiltered, the same publicDimensions gap fixed earlier this
		// session, never carried over here.
		dimRules, _, ok := loadActiveRules()
		if !ok {
			return
		}
		if len(dimRules) > 0 {
			allRows, aErr := h.db.Query(ctx, `
				SELECT m.id::text, m.dimension_id::text, COALESCE(m.parent_member_id::text,'')
				FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id
				WHERE d.model_id = $1::uuid`, modelID)
			if aErr == nil {
				edges := make([]writeguard.MemberEdge, 0, 256)
				for allRows.Next() {
					var id, dimID, parentID string
					if allRows.Scan(&id, &dimID, &parentID) == nil {
						edges = append(edges, writeguard.MemberEdge{ID: id, ParentID: parentID, DimID: dimID})
					}
				}
				allRows.Close()
				writeguard.Cascade(edges, dimRules)
			}
		}

		rows, err := h.db.Query(ctx, `
			SELECT dm.id::text, dm.label, dd.name
			FROM model.dimension_member dm
			JOIN model.dimension_def dd ON dd.id = dm.dimension_id
			JOIN core.model m ON m.id = dd.model_id
			WHERE dd.model_id=$1::uuid
			  AND dd.revision_id = m.active_revision_id
			ORDER BY dd.name, dm.time_index NULLS LAST, dm.sort_order, dm.code
		`, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var out []item
		for rows.Next() {
			var it item
			_ = rows.Scan(&it.ID, &it.Name, &it.Group)
			if dimRules[it.ID] == "hidden" {
				continue
			}
			out = append(out, it)
		}
		if out == nil {
			out = []item{}
		}
		jsonOK(w, out)

	case "dashboards":
		rows, err := h.db.Query(ctx, `
			SELECT dd.id::text, dd.name, COALESCE(array_to_string(dd.tags, ', '), '')
			FROM model.dashboard_def dd
			JOIN core.model m ON m.id = dd.model_id
			WHERE dd.model_id=$1::uuid
			  AND dd.revision_id = m.active_revision_id
			ORDER BY dd.sort_order NULLS LAST, dd.name`, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var out []item
		for rows.Next() {
			var it item
			_ = rows.Scan(&it.ID, &it.Name, &it.Group)
			out = append(out, it)
		}
		if out == nil {
			out = []item{}
		}
		jsonOK(w, out)

	case "metrics":
		_, metricRules, ok := loadActiveRules()
		if !ok {
			return
		}

		rows, err := h.db.Query(ctx, `
			SELECT md.id::text, md.name
			FROM model.metric_def md
			JOIN core.model m ON m.id = md.model_id
			WHERE md.model_id=$1::uuid
			  AND md.revision_id = m.active_revision_id
			ORDER BY md.name
		`, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var out []item
		for rows.Next() {
			var it item
			_ = rows.Scan(&it.ID, &it.Name)
			if metricRules[it.ID] == "hidden" {
				continue
			}
			out = append(out, it)
		}
		if out == nil {
			out = []item{}
		}
		jsonOK(w, out)

	case "dimensions":
		rows, err := h.db.Query(ctx,
			`SELECT id::text, name FROM model.dimension_def WHERE model_id=$1::uuid ORDER BY name`, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var out []item
		for rows.Next() {
			var it item
			_ = rows.Scan(&it.ID, &it.Name)
			out = append(out, it)
		}
		if out == nil {
			out = []item{}
		}
		jsonOK(w, out)

	default:
		jsonErr(w, fmt.Errorf("type must be dashboards|metrics|dimensions|dimension_members"), http.StatusBadRequest)
	}
}

// ── Business-Admin: /api/business-admin/roles ─────────────────────────────────

type baRoleRow struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MemberCount  int      `json:"member_count"`
	DashboardIDs []string `json:"dashboard_ids"`
	// Description is the role's free text for the AI Advisor (ROL-01).
	Description string `json:"description"`
	// UsedHere is whether the open model uses the role, OtherModels the
	// other models that do (assignee.Usage): roles belong to the workspace,
	// so the Roles page shows a model its own and the ones no model uses yet.
	UsedHere    bool                `json:"used_here"`
	OtherModels []assignee.ModelUse `json:"other_models"`
}

func (h *handler) baRoles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, modelID, err := h.baOrDevWorkspaceModel(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}

	switch r.Method {
	case http.MethodGet:
		rows, err := h.db.Query(ctx, `
			SELECT br.id::text, br.name, br.description,
			       COUNT(DISTINCT brm.user_id) AS member_count,
			       -- DISTINCT: the member and dashboard joins multiply each
			       -- other, so a role with 3 members listed every dashboard 3 times.
			       COALESCE(array_agg(DISTINCT brd.dashboard_id::text) FILTER (WHERE brd.dashboard_id IS NOT NULL), '{}') AS dashboard_ids
			FROM identity.business_role br
			LEFT JOIN identity.business_role_member brm ON brm.role_id = br.id
			LEFT JOIN identity.business_role_dashboard brd ON brd.role_id = br.id
			WHERE br.workspace_id=$1::uuid
			GROUP BY br.id, br.name, br.description ORDER BY br.name
		`, wsID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var out []baRoleRow
		for rows.Next() {
			var role baRoleRow
			_ = rows.Scan(&role.ID, &role.Name, &role.Description, &role.MemberCount, &role.DashboardIDs)
			out = append(out, role)
		}
		rows.Close()
		if out == nil {
			out = []baRoleRow{}
		}
		use, err := assignee.Usage(ctx, h.db.For(ctx), wsID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for i := range out {
			out[i].OtherModels = []assignee.ModelUse{}
			for _, m := range use[out[i].ID] {
				if m.ModelID == modelID {
					out[i].UsedHere = true
				} else {
					out[i].OtherModels = append(out[i].OtherModels, m)
				}
			}
		}
		jsonOK(w, out)

	case http.MethodPost:
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
			jsonErr(w, fmt.Errorf("name required"), http.StatusBadRequest)
			return
		}
		if err := assignee.CheckBusinessRoleName(body.Name); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		var newID string
		err := h.db.QueryRow(ctx,
			`INSERT INTO identity.business_role (workspace_id, name) VALUES ($1::uuid, $2) RETURNING id::text`,
			wsID, body.Name).Scan(&newID)
		if isUniqueViolation(err) {
			jsonErr(w, roleNameTaken(body.Name), http.StatusConflict)
			return
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventRoleCreated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ResourceType: "business_role", ResourceID: newID,
				Metadata: map[string]string{"name": body.Name, "workspace_id": wsID},
			})
		}
		jsonOK(w, map[string]string{"id": newID})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// roleChangeConfirmed refuses (409, code role_used_elsewhere) a rename or
// delete of a business role that models other than the open one use, unless
// the request says ?confirm_other_models=true: roles belong to the workspace,
// so the change reaches those models' workflows, records tables, dimensions,
// dashboards and access rules too. It reports whether to go on.
func (h *handler) roleChangeConfirmed(w http.ResponseWriter, r *http.Request, wsID, roleID, modelID, verb string) bool {
	if r.URL.Query().Get("confirm_other_models") == "true" {
		return true
	}
	others, err := assignee.OtherModels(r.Context(), h.db.For(r.Context()), wsID, roleID, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return false
	}
	if len(others) == 0 {
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": fmt.Sprintf("this role is also used by %s; %s it changes them too — send confirm_other_models=true to go ahead",
			assignee.Labels(others), verb),
		"code":   "role_used_elsewhere",
		"models": others,
	})
	return false
}

// ── Business-Admin: /api/business-admin/roles/{id}[/dashboards|/members[/{userId}]] ──

func (h *handler) baRoleAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Parse path: /api/business-admin/roles/{id}[/subResource[/subID]]
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/business-admin/roles/")
	parts := strings.SplitN(trimmed, "/", 3)
	roleID := parts[0]
	subResource := ""
	subID := ""
	if len(parts) >= 2 {
		subResource = parts[1]
	}
	if len(parts) >= 3 {
		subID = parts[2]
	}

	// Scope to the caller's workspace — unlike baRoles/baUsers (which call
	// baWorkspaceModel to list only their own workspace's data), this
	// handler used to take roleID straight from the URL with no check it
	// belongs to the caller's workspace, letting a business_admin in one
	// workspace read/rewrite another workspace's business roles by
	// guessing a UUID.
	wsID, modelID, err := h.baOrDevWorkspaceModel(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}
	var roleWsID string
	if err := h.db.QueryRow(ctx,
		`SELECT workspace_id::text FROM identity.business_role WHERE id=$1::uuid`, roleID,
	).Scan(&roleWsID); err != nil {
		jsonErr(w, fmt.Errorf("business role not found"), http.StatusNotFound)
		return
	}
	if roleWsID != wsID {
		jsonErr(w, fmt.Errorf("forbidden: business role is outside your workspace"), http.StatusForbidden)
		return
	}

	switch subResource {
	case "":
		// PATCH or DELETE /api/business-admin/roles/{id}
		switch r.Method {
		case http.MethodPatch:
			var body struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
				jsonErr(w, fmt.Errorf("name required"), http.StatusBadRequest)
				return
			}
			if err := assignee.CheckBusinessRoleName(body.Name); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
			if !h.roleChangeConfirmed(w, r, wsID, roleID, modelID, "renaming") {
				return
			}
			// The rename and its references move together: workflows, runs,
			// tables of records and dimensions name roles by name, so a
			// rename that left them behind stopped reaching the members.
			tx, err := h.db.For(ctx).Begin(ctx)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			var oldName string
			if err := tx.QueryRow(ctx,
				`SELECT name FROM identity.business_role WHERE id=$1::uuid FOR UPDATE`, roleID).Scan(&oldName); err != nil {
				jsonErr(w, fmt.Errorf("business role not found"), http.StatusNotFound)
				return
			}
			if _, err := tx.Exec(ctx,
				`UPDATE identity.business_role SET name=$2 WHERE id=$1::uuid`, roleID, body.Name); isUniqueViolation(err) {
				jsonErr(w, roleNameTaken(body.Name), http.StatusConflict)
				return
			} else if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			renamed, err := assignee.RenameReferences(ctx, tx, wsID, oldName, body.Name)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if err := tx.Commit(ctx); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				meta := map[string]string{"name": body.Name, "old_name": oldName}
				if !renamed.Empty() {
					meta["renamed_in"] = renamed.Summary()
				}
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryAdmin, EventType: auditlog.EventRoleUpdated,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ResourceType: "business_role", ResourceID: roleID,
					Metadata: meta,
				})
			}
			jsonOK(w, map[string]any{"status": "ok", "renamed_in": renamed})

		case http.MethodDelete:
			if !h.roleChangeConfirmed(w, r, wsID, roleID, modelID, "deleting") {
				return
			}
			if _, err := h.db.Exec(ctx,
				`DELETE FROM identity.business_role WHERE id=$1::uuid`, roleID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryAdmin, EventType: auditlog.EventRoleDeleted,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ResourceType: "business_role", ResourceID: roleID,
				})
			}
			jsonOK(w, map[string]string{"status": "deleted"})

		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}

	case "dashboards":
		switch r.Method {
		case http.MethodGet:
			rows, err := h.db.Query(ctx,
				`SELECT dashboard_id::text FROM identity.business_role_dashboard WHERE role_id=$1::uuid`, roleID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			defer rows.Close()
			var ids []string
			for rows.Next() {
				var id string
				_ = rows.Scan(&id)
				ids = append(ids, id)
			}
			if ids == nil {
				ids = []string{}
			}
			jsonOK(w, ids)

		case http.MethodPut:
			// The list is the role's dashboards. A grant it leaves out is
			// removed only among the dashboards the picker offers — those
			// of the revision being edited: ?revision_id= (the developer's
			// working revision; it pins the model inside the authorized
			// application), else the active revision of the model the
			// admin is working in (X-Model-Id, else the application's
			// default). A role's grants on another model's or revision's
			// dashboards are left alone: with several models in one
			// application, saving the grants for one of them used to wipe
			// every other model's, and unticking a working-revision
			// dashboard must not be a no-op that survives activation.
			var body struct {
				DashboardIDs []string `json:"dashboard_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
				return
			}
			if body.DashboardIDs == nil {
				body.DashboardIDs = []string{}
			}
			revID := r.URL.Query().Get("revision_id")
			if revID != "" {
				modelID = h.pinModelForBodyRevision(ctx, r, modelID, revID)
				var inModel bool
				if err := h.db.QueryRow(ctx,
					`SELECT EXISTS (SELECT 1 FROM model.revision WHERE id::text = $1 AND model_id = $2::uuid)`,
					revID, modelID).Scan(&inModel); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
				if !inModel {
					jsonErr(w, fmt.Errorf("revision not found"), http.StatusNotFound)
					return
				}
				// A revision that is not live is a builder's: a developer, or
				// a business admin who also builds the model (decided
				// 2026-10-06). A business admin alone grants the live one.
				var live bool
				_ = h.db.QueryRow(ctx, `SELECT COALESCE(active_revision_id::text = $2, false) FROM core.model WHERE id = $1::uuid`, modelID, revID).Scan(&live)
				if !live {
					a, aErr := h.resolveActor(ctx, r)
					if aErr != nil {
						jsonErr(w, aErr, http.StatusUnauthorized)
						return
					}
					if builds, bErr := h.buildsModel(ctx, a, modelID); bErr != nil {
						jsonErr(w, bErr, http.StatusInternalServerError)
						return
					} else if !builds {
						jsonErr(w, fmt.Errorf("only someone who builds the model grants a revision that is not live"), http.StatusForbidden)
						return
					}
				}
			}
			tx, err := h.db.Begin(ctx)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			if _, err := tx.Exec(ctx, `
				DELETE FROM identity.business_role_dashboard brd
				USING model.dashboard_def d
				JOIN core.model m ON m.id = d.model_id
				WHERE brd.role_id = $1::uuid AND d.id = brd.dashboard_id
				  AND d.model_id = $2::uuid
				  AND d.revision_id IS NOT DISTINCT FROM COALESCE(NULLIF($4, '')::uuid, m.active_revision_id)
				  AND NOT (brd.dashboard_id::text = ANY($3::text[]))`,
				roleID, modelID, body.DashboardIDs, revID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			for _, did := range body.DashboardIDs {
				// Every ID must belong to a dashboard in THIS role's own
				// workspace. Without the check any existing dashboard UUID
				// was accepted, so a business admin could grant their own
				// role another customer's dashboard — and the dashboard
				// detail/chart-data endpoints honour a grant on sight.
				// The workspace join mirrors the one businessDashboards
				// uses, including the NULL-workspace_id app shape.
				var inWorkspace bool
				if err := tx.QueryRow(ctx, `
					SELECT EXISTS (
					    SELECT 1 FROM model.dashboard_def dd
					    JOIN core.model m ON m.id = dd.model_id
					    JOIN core.application app ON app.id = m.application_id
					    JOIN core.workspace w ON w.id = app.workspace_id
					                          OR (app.workspace_id IS NULL AND app.customer_id = w.customer_id)
					    WHERE dd.id = $1::uuid AND w.id = $2::uuid
					)
				`, did, wsID).Scan(&inWorkspace); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
				if !inWorkspace {
					jsonErr(w, fmt.Errorf("dashboard %s is not in this workspace", did), http.StatusForbidden)
					return
				}
				if _, err := tx.Exec(ctx,
					`INSERT INTO identity.business_role_dashboard (role_id, dashboard_id) VALUES ($1::uuid,$2::uuid) ON CONFLICT DO NOTHING`,
					roleID, did); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if err := tx.Commit(ctx); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryAdmin, EventType: auditlog.EventRoleDashboardsUpdated,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ResourceType: "business_role", ResourceID: roleID,
					Metadata: map[string]string{"dashboard_count": strconv.Itoa(len(body.DashboardIDs))},
				})
			}
			jsonOK(w, map[string]string{"status": "ok"})

		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}

	case "members":
		switch {
		case r.Method == http.MethodGet && subID == "":
			type memberRow struct {
				UserID      string `json:"user_id"`
				DisplayName string `json:"display_name"`
				Email       string `json:"email"`
			}
			rows, err := h.db.Query(ctx, `
				SELECT u.id::text, u.display_name, u.email
				FROM identity.business_role_member brm
				JOIN identity.user u ON u.id = brm.user_id
				WHERE brm.role_id=$1::uuid ORDER BY u.display_name
			`, roleID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			defer rows.Close()
			var out []memberRow
			for rows.Next() {
				var m memberRow
				_ = rows.Scan(&m.UserID, &m.DisplayName, &m.Email)
				out = append(out, m)
			}
			if out == nil {
				out = []memberRow{}
			}
			jsonOK(w, out)

		case r.Method == http.MethodPost && subID == "":
			var body struct {
				UserID string `json:"user_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UserID == "" {
				jsonErr(w, fmt.Errorf("user_id required"), http.StatusBadRequest)
				return
			}
			// The user must actually belong to this role's workspace.
			// Membership is what grants dashboard visibility, so accepting
			// any user UUID let a business admin hand another tenant's user
			// a seat in their workspace's roles. Mirrors baUsers' own
			// "who is in my workspace" query (a role_assignment there),
			// widened to any role rather than business_user only, since a
			// developer or business_admin of the same workspace is equally
			// legitimate in a business role.
			var userInWorkspace bool
			if err := h.db.QueryRow(ctx, `
				SELECT EXISTS (
				    SELECT 1 FROM identity.role_assignment ra
				    WHERE ra.user_id = $1::uuid AND ra.workspace_id = $2::uuid
				)
			`, body.UserID, wsID).Scan(&userInWorkspace); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if !userInWorkspace {
				jsonErr(w, fmt.Errorf("user is not a member of this workspace"), http.StatusForbidden)
				return
			}
			if _, err := h.db.Exec(ctx,
				`INSERT INTO identity.business_role_member (role_id, user_id) VALUES ($1::uuid,$2::uuid) ON CONFLICT DO NOTHING`,
				roleID, body.UserID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryAdmin, EventType: auditlog.EventRoleMemberAdded,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ResourceType: "business_role", ResourceID: roleID,
					Metadata: map[string]string{"user_id": body.UserID},
				})
			}
			jsonOK(w, map[string]string{"status": "ok"})

		case r.Method == http.MethodDelete && subID != "":
			if _, err := h.db.Exec(ctx,
				`DELETE FROM identity.business_role_member WHERE role_id=$1::uuid AND user_id=$2::uuid`,
				roleID, subID); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			if a, e := h.resolveActor(ctx, r); e == nil {
				auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
					Category: auditlog.CategoryAdmin, EventType: auditlog.EventRoleMemberRemoved,
					ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
					ResourceType: "business_role", ResourceID: roleID,
					Metadata: map[string]string{"user_id": subID},
				})
			}
			jsonOK(w, map[string]string{"status": "deleted"})

		default:
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		}

	default:
		jsonErr(w, fmt.Errorf("unknown sub-resource"), http.StatusNotFound)
	}
}

// ── Business-Admin: GET /api/business-admin/users ─────────────────────────────

func (h *handler) baUsers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, _, err := h.baWorkspaceModel(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}

	type userRow struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
		Role        string `json:"role"`
	}
	rows, err := h.db.Query(ctx, `
		SELECT DISTINCT ON (u.id) u.id::text, u.display_name, u.email, ra.role::text
		FROM identity.user u
		JOIN identity.role_assignment ra ON ra.user_id = u.id
		WHERE ra.workspace_id=$1::uuid AND ra.role IN ('business_user','business_admin')
		ORDER BY u.id, ra.role
	`, wsID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	var out []userRow
	for rows.Next() {
		var u userRow
		_ = rows.Scan(&u.ID, &u.DisplayName, &u.Email, &u.Role)
		out = append(out, u)
	}
	if out == nil {
		out = []userRow{}
	}
	jsonOK(w, out)
}

// ── Business-Admin: /api/business-admin/users/{id}/access-rules ───────────────

func (h *handler) baUserAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Path: /api/business-admin/users/{id}/access-rules
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/business-admin/users/")
	parts := strings.SplitN(trimmed, "/", 2)
	userID := parts[0]

	// Scope to the caller's workspace, same reasoning as baRoleAction —
	// unlike baUsers (which lists only ra.workspace_id=$1 users), this
	// handler used to take userID straight from the URL with no check the
	// target user even belongs to the caller's workspace, letting a
	// business_admin in one workspace read/overwrite another workspace's
	// user access rules by guessing a UUID.
	wsID, modelID, err := h.baWorkspaceModel(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}
	var inWorkspace bool
	if err := h.db.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM identity.role_assignment WHERE user_id=$1::uuid AND workspace_id=$2::uuid)`,
		userID, wsID,
	).Scan(&inWorkspace); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !inWorkspace {
		jsonErr(w, fmt.Errorf("forbidden: user is outside your workspace"), http.StatusForbidden)
		return
	}

	type ruleRow struct {
		RuleType string `json:"rule_type"`
		RefID    string `json:"ref_id"`
		RefName  string `json:"ref_name"`
		Access   string `json:"access"`
	}

	switch r.Method {
	case http.MethodGet:
		rows, err := h.db.Query(ctx,
			`SELECT rule_type, ref_id, '', access FROM identity.user_access_rule
			 WHERE user_id=$1::uuid ORDER BY rule_type, ref_id`, userID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var out []ruleRow
		for rows.Next() {
			var rule ruleRow
			_ = rows.Scan(&rule.RuleType, &rule.RefID, &rule.RefName, &rule.Access)
			out = append(out, rule)
		}
		if out == nil {
			out = []ruleRow{}
		}
		jsonOK(w, out)

	case http.MethodPut:
		var body struct {
			Rules []struct {
				RuleType string `json:"rule_type"`
				RefID    string `json:"ref_id"`
				Access   string `json:"access"`
			} `json:"rules"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		tx, err := h.db.Begin(ctx)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		inputs := make([]writeguard.RuleInput, 0, len(body.Rules))
		listed := make(map[[2]string]bool, len(body.Rules))
		for _, rule := range body.Rules {
			inputs = append(inputs, writeguard.RuleInput{Type: rule.RuleType, RefID: rule.RefID, Access: rule.Access})
			listed[[2]string{rule.RuleType, rule.RefID}] = true
		}
		// The list is the user's rules on the model the admin is working in
		// (X-Model-Id, else the application's default) — the members and
		// metrics its pickers offer. A rule on another model's member or
		// metric is kept as stored unless the list names it: with several
		// models in one application, saving one model's rules used to
		// delete every other model's.
		kept, err := accessRulesOnOtherModels(ctx, tx, userID, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for _, rule := range kept {
			if !listed[[2]string{rule.Type, rule.RefID}] {
				inputs = append(inputs, rule)
			}
		}
		if err := writeguard.ReplaceUserRules(ctx, tx, userID, inputs); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, writeguard.ErrRuleType) || errors.Is(err, writeguard.ErrRuleAccess) {
				status = http.StatusBadRequest
			}
			jsonErr(w, err, status)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if a, e := h.resolveActor(ctx, r); e == nil {
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserAccessRulesUpdated,
				ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
				ResourceType: "identity_user", ResourceID: userID,
			})
		}
		jsonOK(w, map[string]string{"status": "ok"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// accessRulesOnOtherModels returns userID's stored member and metric rules
// that point only at rows of models other than modelID — by the row the
// rule names or by its lineage, in any revision. A rule that resolves to
// nothing (its row deleted everywhere, or a 'button' rule) belongs to no
// other model and is not returned.
func accessRulesOnOtherModels(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, userID, modelID string) ([]writeguard.RuleInput, error) {
	return rulesOnOtherModels(ctx, q, "identity.user_access_rule", "user_id", userID, modelID)
}

// rulesOnOtherModels is accessRulesOnOtherModels for a table of rules and
// its owner column (a person's, or a business role's).
func rulesOnOtherModels(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, table, owner, ownerID, modelID string) ([]writeguard.RuleInput, error) {
	userID := ownerID
	rows, err := q.Query(ctx, `
		SELECT r.rule_type, r.ref_id, r.access
		FROM `+table+` r
		CROSS JOIN LATERAL (
		    SELECT d.model_id
		    FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id
		    WHERE r.rule_type = 'dimension_member'
		      AND (m.id = CASE WHEN r.ref_id ~* `+writeguard.UUIDPatternSQL+` THEN r.ref_id::uuid END
		           OR m.lineage_id = r.ref_lineage_id)
		    UNION
		    SELECT md.model_id
		    FROM model.metric_def md
		    WHERE r.rule_type = 'metric'
		      AND (md.id = CASE WHEN r.ref_id ~* `+writeguard.UUIDPatternSQL+` THEN r.ref_id::uuid END
		           OR md.lineage_id = r.ref_lineage_id)
		) owner
		WHERE r.`+owner+` = $1::uuid AND r.rule_type IN ('dimension_member', 'metric')
		GROUP BY r.rule_type, r.ref_id, r.access
		HAVING bool_and(owner.model_id <> $2::uuid)`, userID, modelID)
	if err != nil {
		return nil, fmt.Errorf("load other models' access rules: %w", err)
	}
	defer rows.Close()
	var out []writeguard.RuleInput
	for rows.Next() {
		var rule writeguard.RuleInput
		if err := rows.Scan(&rule.Type, &rule.RefID, &rule.Access); err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, rows.Err()
}

// ── Developer Workflows ───────────────────────────────────────────────────────

func (h *handler) developerWorkflows(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	appID := r.URL.Query().Get("application_id")
	if appID == "" {
		jsonErr(w, fmt.Errorf("application_id required"), http.StatusBadRequest)
		return
	}
	// The application comes from the query string, so it is checked here as
	// its siblings (trigger events, roles) check it. Without this a developer
	// of one tenant listed — and created — workflow definitions in another
	// tenant's application.
	if !h.requireResourceAccess(w, r, "application", appID) {
		return
	}
	revisionID, revErr := h.resolveAppRevisionID(ctx, r, appID)
	if rejectForeignRevision(w, revErr) {
		return
	} else if revErr != nil {
		jsonErr(w, revErr, http.StatusInternalServerError)
		return
	}

	ws := h.workflowStore(ctx)

	switch r.Method {
	case http.MethodGet:
		list, err := ws.ListWorkflowDefs(ctx, appID, revisionID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if list == nil {
			list = []*workflow.WorkflowDefSummary{}
		}
		jsonOK(w, list)

	case http.MethodPost:
		var body struct {
			Name         string `json:"name"`
			Description  string `json:"description"`
			TriggerEvent string `json:"trigger_event"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if body.Name == "" {
			jsonErr(w, fmt.Errorf("name required"), http.StatusBadRequest)
			return
		}
		if body.TriggerEvent == "" {
			body.TriggerEvent = "manual"
		}
		def, err := ws.CreateWorkflowDefFull(ctx, appID, revisionID, body.Name, body.Description, body.TriggerEvent, a.UserID)
		if errors.Is(err, workflow.ErrWorkflowDefNameTaken) {
			jsonErr(w, err, http.StatusConflict)
			return
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWorkflowDefCreated,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: def.ApplicationID, ResourceType: "workflow_def", ResourceID: def.ID,
			Metadata: map[string]string{"name": body.Name},
		})
		jsonOK(w, def)

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

func (h *handler) developerWorkflowAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}

	// Path: /api/developer/workflows/{id}[/action]
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/developer/workflows/"), "/")
	defID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	// Workflow definitions are application-scoped, so this resolves through
	// the app rather than a model.
	if !h.requireResourceAccess(w, r, "workflow_def", defID) {
		return
	}

	if defID == "" {
		jsonErr(w, fmt.Errorf("workflow id required"), http.StatusBadRequest)
		return
	}

	ws := h.workflowStore(ctx)

	switch action {
	case "validate":
		if r.Method != http.MethodPost {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		def, err := ws.GetWorkflowDefFull(ctx, defID)
		if err != nil {
			jsonErr(w, err, http.StatusNotFound)
			return
		}
		// An optional body carries the editor's UNSAVED draft: validate that
		// instead of the stored definition, so "Validate" never has to save
		// behind the user's back (it used to persist a steps-only PATCH first).
		if r.ContentLength != 0 {
			var draft struct {
				Name          *string         `json:"name"`
				Steps         json.RawMessage `json:"steps"`
				ContextSchema json.RawMessage `json:"context_schema"`
			}
			if err := h.decodeKnownFields(r, &draft); err != nil && err != io.EOF {
				jsonErr(w, fmt.Errorf("invalid draft: %w", err), http.StatusBadRequest)
				return
			}
			if draft.Name != nil {
				def.Name = *draft.Name
			}
			if len(draft.Steps) > 0 {
				def.Steps = draft.Steps
			}
			if len(draft.ContextSchema) > 0 {
				def.ContextSchema = draft.ContextSchema
			}
		}
		verrs := append(workflow.ValidateDef(def), ws.CheckConditionNames(ctx, def)...)
		verrs = append(verrs, h.checkWorkflowForecastSteps(ctx, def)...)
		jsonOK(w, map[string]any{"valid": len(verrs) == 0, "errors": verrs})
		return

	case "publish":
		if r.Method != http.MethodPost {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		def, err := ws.GetWorkflowDefFull(ctx, defID)
		if err != nil {
			jsonErr(w, err, http.StatusNotFound)
			return
		}
		// Publishing a published workflow changes nothing and says so; it
		// answered 500 "not found or not in publishable state" (2026-11-11).
		switch def.Status {
		case "published":
			jsonOK(w, def)
			return
		case "archived":
			jsonErr(w, fmt.Errorf("workflow %q is archived: an archived workflow is not published again — duplicate it to make a new one", def.Name), http.StatusConflict)
			return
		}
		if verrs := append(append(workflow.ValidateDef(def), ws.CheckConditionNames(ctx, def)...), h.checkWorkflowForecastSteps(ctx, def)...); len(verrs) > 0 {
			jsonErr(w, fmt.Errorf("workflow has validation errors: %s", strings.Join(verrs, "; ")), http.StatusBadRequest)
			return
		}
		published, err := ws.PublishWorkflowDef(ctx, defID, a.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusConflict)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWorkflowPublished,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: published.ApplicationID, ResourceType: "workflow_def", ResourceID: defID,
		})
		jsonOK(w, published)
		return

	case "archive":
		if r.Method != http.MethodPost {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		archived, err := ws.ArchiveWorkflowDef(ctx, defID, a.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWorkflowArchived,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: archived.ApplicationID, ResourceType: "workflow_def", ResourceID: defID,
		})
		jsonOK(w, archived)
		return

	case "restore":
		// Archive used to be a one-way door: the list offered an archived
		// workflow nothing but "Duplicate" (found live, 2026-09-10). Restore
		// puts it back into draft so it can be edited and published again.
		if r.Method != http.MethodPost {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		restored, err := ws.RestoreWorkflowDef(ctx, defID, a.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWorkflowDefUpdated,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: restored.ApplicationID, ResourceType: "workflow_def", ResourceID: defID,
			Metadata: map[string]string{"action": "restored_from_archive"},
		})
		jsonOK(w, restored)
		return

	case "duplicate":
		if r.Method != http.MethodPost {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := h.decodeKnownFields(r, &body); isUnknownField(err) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if body.Name == "" {
			body.Name = "Copy"
		}
		dup, err := ws.DuplicateWorkflowDef(ctx, defID, body.Name, a.UserID)
		if errors.Is(err, workflow.ErrWorkflowDefNameTaken) {
			jsonErr(w, err, http.StatusConflict)
			return
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWorkflowDefCreated,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: dup.ApplicationID, ResourceType: "workflow_def", ResourceID: dup.ID,
			Metadata: map[string]string{"name": body.Name, "duplicated_from": defID},
		})
		jsonOK(w, dup)
		return

	case "usage":
		if r.Method != http.MethodGet {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		usage, err := ws.GetWorkflowDefUsage(ctx, defID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if usage == nil {
			usage = []*workflow.WorkflowDefUsage{}
		}
		jsonOK(w, usage)
		return

	case "instances":
		if r.Method != http.MethodGet {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		instances, err := ws.ListWorkflowInstancesByDef(ctx, defID, 20)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if instances == nil {
			instances = []*workflow.Execution{}
		}
		jsonOK(w, instances)
		return

	case "test-run":
		if r.Method != http.MethodPost {
			jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Context map[string]string `json:"context"`
		}
		if err := h.decodeKnownFields(r, &body); isUnknownField(err) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if body.Context == nil {
			body.Context = map[string]string{}
		}
		// A real execution mode on the instance, not a context flag: this used
		// to set context["_test_mode"]="true", which nothing read, so a test
		// run sent real notifications and wrote real facts.
		instance, err := ws.StartTestRun(ctx, defID, a.UserID, body.Context)
		if errors.Is(err, workflow.ErrContextDefault) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// Report where the run actually got to, so the designer can see which
		// step it stopped on rather than just "running".
		inst, steps, ferr := ws.GetWorkflowInstance(ctx, instance.Id)
		resp := map[string]any{"instance_id": instance.Id, "status": "running", "test_run": true}
		if ferr == nil {
			resp["status"] = strings.ToLower(strings.TrimPrefix(inst.Status.String(), "WORKFLOW_STATUS_"))
			for _, st := range steps {
				if st.Status == workflowv1.StepStatus_STEP_STATUS_IN_PROGRESS {
					resp["current_step_id"] = st.StepDefId
					resp["current_step_status"] = "in_progress"
					break
				}
			}
		}
		jsonOK(w, resp)
		return
	}

	// Base resource: GET / PATCH / DELETE
	switch r.Method {
	case http.MethodGet:
		def, err := ws.GetWorkflowDefFull(ctx, defID)
		if err != nil {
			jsonErr(w, err, http.StatusNotFound)
			return
		}
		jsonOK(w, def)

	case http.MethodPatch:
		// Every field is optional: a PATCH that carries only `steps` must
		// leave name, description, trigger_event and subject_type as they
		// are. They used to be overwritten with "" (the editor's Validate
		// sent a steps-only PATCH and silently wiped the workflow's name,
		// trigger and subject — found live, 2026-09-10).
		var body struct {
			Name          *string         `json:"name"`
			Description   *string         `json:"description"`
			TriggerEvent  *string         `json:"trigger_event"`
			SubjectType   *string         `json:"subject_type"`
			SubjectConfig json.RawMessage `json:"subject_config"`
			// Per-definition dedup choice; absent = unchanged.
			SingleActiveInstance *bool `json:"single_active_instance"`
			// Whether its approver may start it; absent = unchanged.
			ApproverMayStart *bool `json:"approver_may_start"`
			// Who may start it (role names); absent = unchanged, [] = anyone.
			StartRoles *[]string `json:"start_roles"`
			// Who may reopen an approved run (role names); absent =
			// unchanged, [] = the application's administrators.
			ReopenRoles   *[]string       `json:"reopen_roles"`
			Steps         json.RawMessage `json:"steps"`
			ContextSchema json.RawMessage `json:"context_schema"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		current, err := ws.GetWorkflowDefFull(ctx, defID)
		if err != nil {
			jsonErr(w, err, http.StatusNotFound)
			return
		}
		keep := func(p *string, cur string) string {
			if p == nil {
				return cur
			}
			return *p
		}
		updated, err := ws.UpdateWorkflowDefFull(ctx, defID,
			keep(body.Name, current.Name), keep(body.Description, current.Description),
			keep(body.TriggerEvent, current.TriggerEvent), keep(body.SubjectType, current.SubjectType),
			a.UserID, body.Steps, body.ContextSchema, body.SubjectConfig)
		if err != nil {
			if errors.Is(err, workflow.ErrWorkflowDefNotEditable) || errors.Is(err, workflow.ErrWorkflowDefNameTaken) {
				jsonErr(w, err, http.StatusConflict)
				return
			}
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if body.SingleActiveInstance != nil && *body.SingleActiveInstance != updated.SingleActiveInstance {
			if err := ws.SetWorkflowDefSingleActiveInstance(ctx, defID, *body.SingleActiveInstance); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			updated.SingleActiveInstance = *body.SingleActiveInstance
		}
		if body.ApproverMayStart != nil && *body.ApproverMayStart != updated.ApproverMayStart {
			if err := ws.SetWorkflowDefApproverMayStart(ctx, defID, *body.ApproverMayStart); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			updated.ApproverMayStart = *body.ApproverMayStart
		}
		if body.StartRoles != nil {
			if err := ws.SetWorkflowDefStartRoles(ctx, defID, *body.StartRoles); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			updated.StartRoles = workflow.CleanStartRoles(*body.StartRoles)
		}
		if body.ReopenRoles != nil {
			if err := ws.SetWorkflowDefReopenRoles(ctx, defID, *body.ReopenRoles); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			updated.ReopenRoles = workflow.CleanStartRoles(*body.ReopenRoles)
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWorkflowDefUpdated,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: updated.ApplicationID, ResourceType: "workflow_def", ResourceID: defID,
			Metadata: map[string]string{"name": updated.Name},
		})
		jsonOK(w, updated)

	case http.MethodDelete:
		var deletedAppID string
		_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM workflow.workflow_def WHERE id=$1::uuid`, defID).Scan(&deletedAppID)
		if err := ws.DeleteWorkflowDef(ctx, defID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventWorkflowDefDeleted,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: deletedAppID, ResourceType: "workflow_def", ResourceID: defID,
		})
		jsonOK(w, map[string]string{"status": "deleted"})

	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// ── /api/developer/workflow-trigger-events ────────────────────────────────────

// TriggerPayloadField describes one context variable produced by a trigger event.
type TriggerPayloadField struct {
	Key      string `json:"key"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
}

// TriggerEventCatalogItem is one entry in the trigger event catalog.
type TriggerEventCatalogItem struct {
	Key           string                `json:"key"`
	Label         string                `json:"label"`
	Description   string                `json:"description"`
	Category      string                `json:"category"`
	SourceType    string                `json:"source_type"`
	SourceID      string                `json:"source_id,omitempty"`
	SourceName    string                `json:"source_name,omitempty"`
	PayloadSchema []TriggerPayloadField `json:"payload_schema"`
	Enabled       bool                  `json:"enabled"`
	CreatedFrom   string                `json:"created_from"`
}

func formFieldTypeToPayloadType(t string) string {
	switch t {
	case "number":
		return "number"
	case "boolean":
		return "boolean"
	case "date":
		return "date"
	case "dimension":
		return "dimension_member"
	case "metric":
		return "metric"
	default:
		return "text"
	}
}

// uniqueEventKeys gives every source's events keys no other source has
// (O205). Keys are made from names (toEventKey): tables named "Budget
// request" and "budget-request" made one key, and an integration named
// "integration" made the system's "any import" event — the console, finding
// a workflow's source by its key, took the first. A system event keeps its
// key; so does the first source to make a key; a later source whose keys
// meet one already taken has all its keys qualified by its id
// ("budget_request_3f2a1b9c.submitted"). A workflow saved with a key
// before still finds the source it found then.
func uniqueEventKeys(catalog []TriggerEventCatalogItem) []TriggerEventCatalogItem {
	source := func(it TriggerEventCatalogItem) string {
		if it.SourceID == "" {
			return ""
		}
		return it.SourceType + ":" + it.SourceID
	}
	owner := map[string]string{}
	for _, it := range catalog {
		if it.SourceID == "" {
			owner[it.Key] = ""
		}
	}
	clash := map[string]bool{}
	for _, it := range catalog {
		src := source(it)
		if src == "" {
			continue
		}
		if o, taken := owner[it.Key]; taken && o != src {
			clash[src] = true
			continue
		}
		owner[it.Key] = src
	}
	if len(clash) == 0 {
		return catalog
	}
	for i, it := range catalog {
		if !clash[source(it)] {
			continue
		}
		short := strings.ReplaceAll(it.SourceID, "-", "")
		if len(short) > 8 {
			short = short[:8]
		}
		if name, event, ok := strings.Cut(it.Key, "."); ok {
			catalog[i].Key = name + "_" + short + "." + event
		}
	}
	return catalog
}

func toEventKey(name string) string {
	return strings.ToLower(strings.NewReplacer(" ", "_", "-", "_").Replace(name))
}

// buildWorkflowTriggerEventCatalog assembles the trigger event catalog for an
// application by combining static system events with form- and integration-
// derived events read from the database. revisionID (when non-empty) limits
// form/integration events to that revision plus revision-global rows.
func buildWorkflowTriggerEventCatalog(ctx context.Context, pool *pgxpool.Pool, appID, revisionID string) ([]TriggerEventCatalogItem, error) {
	// The model is the revision's own: picked separately, it could name
	// another model of a multi-model application, and the form and
	// integration queries below would then match nothing. With no revision,
	// the model resolveAppRevisionID would have picked (may be absent for
	// brand-new applications). Only "no such row" means "no model": any
	// other error is returned, not read as an empty catalog.
	var modelID string
	if revisionID != "" {
		if err := pool.QueryRow(ctx, `
			SELECT rv.model_id::text FROM model.revision rv JOIN core.model m ON m.id = rv.model_id
			WHERE rv.id::text = $1 AND m.application_id = $2::uuid`, revisionID, appID).Scan(&modelID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("resolve revision model: %w", err)
		}
	}
	if modelID == "" {
		if err := pool.QueryRow(ctx, appWorkingModelQuery, appID).Scan(&modelID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("resolve application model: %w", err)
		}
	}

	catalog := []TriggerEventCatalogItem{
		{
			Key:         "manual",
			Label:       "Manual",
			Description: "Started manually by a user or via an automation rule.",
			Category:    "manual",
			SourceType:  "system",
			PayloadSchema: []TriggerPayloadField{
				{Key: "started_by_user_id", Type: "user", Required: true},
			},
			Enabled:     true,
			CreatedFrom: "system",
		},
		{
			Key:         "api.workflow.start",
			Label:       "API trigger",
			Description: "Started via a direct API call to the workflow start endpoint.",
			Category:    "api",
			SourceType:  "system",
			PayloadSchema: []TriggerPayloadField{
				{Key: "started_by_user_id", Type: "user", Required: true},
			},
			Enabled:     true,
			CreatedFrom: "system",
		},
	}

	if modelID != "" {
		// ── Form-generated events ──────────────────────────────────────────────
		catalog = append(catalog, TriggerEventCatalogItem{
			Key:         "form.submit",
			Label:       "A record submitted in any table",
			Description: "Starts when a record of any table in this application is submitted (in a table without a status field: saved).",
			Category:    "form",
			SourceType:  "system",
			PayloadSchema: []TriggerPayloadField{
				{Key: "record_id", Type: "form_record", Required: true},
				{Key: "submitted_by_user_id", Type: "user", Required: true},
				{Key: "form_id", Type: "text", Required: true},
			},
			Enabled:     true,
			CreatedFrom: "system",
		})

		formRows, err := pool.Query(ctx, `
			SELECT id::text, name, label, COALESCE(fields, '[]'::jsonb)
			FROM model.form_def
			WHERE model_id = $1::uuid
			  AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
			ORDER BY label
		`, modelID, revisionID)
		if err == nil {
			defer formRows.Close()
			for formRows.Next() {
				var fid, fname, flabel string
				var fieldsRaw []byte
				_ = formRows.Scan(&fid, &fname, &flabel, &fieldsRaw)

				var fields []struct {
					Name     string `json:"name"`
					Type     string `json:"type"`
					Required bool   `json:"required"`
				}
				_ = json.Unmarshal(fieldsRaw, &fields)

				payload := []TriggerPayloadField{
					{Key: "record_id", Type: "form_record", Required: true},
					{Key: "submitted_by_user_id", Type: "user", Required: true},
				}
				for _, f := range fields {
					payload = append(payload, TriggerPayloadField{
						Key:      f.Name,
						Type:     formFieldTypeToPayloadType(f.Type),
						Required: f.Required,
					})
				}

				eventKey := toEventKey(fname) + ".submitted"
				catalog = append(catalog, TriggerEventCatalogItem{
					Key:           eventKey,
					Label:         flabel + " submitted",
					Description:   "Starts when a " + flabel + " record is submitted (in a table without a status field: saved).",
					Category:      "form",
					SourceType:    "form",
					SourceID:      fid,
					SourceName:    flabel,
					PayloadSchema: payload,
					Enabled:       true,
					CreatedFrom:   "form",
				}, TriggerEventCatalogItem{
					Key:           toEventKey(fname) + ".approved",
					Label:         flabel + " approved",
					Description:   "Starts when a " + flabel + " record is approved.",
					Category:      "form",
					SourceType:    "form",
					SourceID:      fid,
					SourceName:    flabel,
					PayloadSchema: payload,
					Enabled:       true,
					CreatedFrom:   "form",
				}, TriggerEventCatalogItem{
					// record_updated (migration 199): the rule may narrow it to
					// a change of chosen fields.
					Key:           toEventKey(fname) + ".updated",
					Label:         flabel + " changed",
					Description:   "Starts when a " + flabel + " record changes (any field, or the fields its trigger watches); the run gets changed_fields and old_<field> / new_<field>.",
					Category:      "form",
					SourceType:    "form",
					SourceID:      fid,
					SourceName:    flabel,
					PayloadSchema: append(append([]TriggerPayloadField{}, payload...), TriggerPayloadField{Key: "changed_fields", Type: "text"}),
					Enabled:       true,
					CreatedFrom:   "form",
				})
			}
		}
		// The engine has always dispatched form_approval and grid_change
		// rules, but the catalog named neither, so a workflow could not be
		// set to start on them and the console offered only manual and
		// schedule for it (2026-11-06; the API accepted both).
		catalog = append(catalog, TriggerEventCatalogItem{
			Key:         "form.approve",
			Label:       "A record approved in any table",
			Description: "Starts when a record of any table in this application is approved.",
			Category:    "form",
			SourceType:  "system",
			PayloadSchema: []TriggerPayloadField{
				{Key: "record_id", Type: "form_record", Required: true},
				{Key: "form_id", Type: "text", Required: true},
			},
			Enabled:     true,
			CreatedFrom: "system",
		})
		catalog = append(catalog, TriggerEventCatalogItem{
			Key:         "form.update",
			Label:       "A record changed in any table",
			Description: "Starts when a record of any table in this application changes; the run gets changed_fields and old_<field> / new_<field>.",
			Category:    "form",
			SourceType:  "system",
			PayloadSchema: []TriggerPayloadField{
				{Key: "record_id", Type: "form_record", Required: true},
				{Key: "form_id", Type: "text", Required: true},
				{Key: "changed_fields", Type: "text"},
			},
			Enabled:     true,
			CreatedFrom: "system",
		})

		// ── Grid-generated events ──────────────────────────────────────────────
		gridPayload := []TriggerPayloadField{
			{Key: "grid_id", Type: "text", Required: true},
			{Key: "metric_id", Type: "metric", Required: true},
			{Key: "revision_id", Type: "text", Required: true},
		}
		catalog = append(catalog, TriggerEventCatalogItem{
			Key:           "grid.change",
			Label:         "A value changed in any grid",
			Description:   "Starts when a value is written to any grid of this application.",
			Category:      "planning",
			SourceType:    "system",
			PayloadSchema: gridPayload,
			Enabled:       true,
			CreatedFrom:   "system",
		})
		// A forecast that a rule, a schedule, a workflow step, a button or the
		// API started ended (stage 4 of docs/ADVISOR_FORECASTING_PLAN.md).
		forecastPayload := []TriggerPayloadField{
			{Key: "forecast_job", Type: "text", Required: true},
			{Key: "status", Type: "text", Required: true},
			{Key: "grid_id", Type: "text", Required: true},
			{Key: "saved_values", Type: "number"},
			{Key: "message", Type: "text"},
		}
		catalog = append(catalog, TriggerEventCatalogItem{
			Key:           "forecast.finished",
			Label:         "A forecast finished",
			Description:   "Starts when a forecast that automation started ends, from any grid, saved or failed.",
			Category:      "planning",
			SourceType:    "system",
			PayloadSchema: forecastPayload,
			Enabled:       true,
			CreatedFrom:   "system",
		})
		// An optimisation that automation started ends the same way.
		optimisationPayload := []TriggerPayloadField{
			{Key: "optimisation_job", Type: "text", Required: true},
			{Key: "status", Type: "text", Required: true},
			{Key: "grid_id", Type: "text", Required: true},
			{Key: "saved_values", Type: "number"},
			{Key: "message", Type: "text"},
		}
		catalog = append(catalog, TriggerEventCatalogItem{
			Key:           "optimisation.finished",
			Label:         "An optimisation finished",
			Description:   "Starts when an optimisation that automation started ends, on any grid, its plan saved or not.",
			Category:      "planning",
			SourceType:    "system",
			PayloadSchema: optimisationPayload,
			Enabled:       true,
			CreatedFrom:   "system",
		})
		gridRows, err := pool.Query(ctx, `
			SELECT id::text, name FROM model.grid_def
			WHERE model_id = $1::uuid
			  AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
			ORDER BY name
		`, modelID, revisionID)
		if err == nil {
			defer gridRows.Close()
			var forecasts []TriggerEventCatalogItem
			for gridRows.Next() {
				var gid, gname string
				_ = gridRows.Scan(&gid, &gname)
				catalog = append(catalog, TriggerEventCatalogItem{
					Key:           toEventKey(gname) + ".changed",
					Label:         gname + " changed",
					Description:   "Starts when a value is written to the " + gname + " grid.",
					Category:      "planning",
					SourceType:    "grid",
					SourceID:      gid,
					SourceName:    gname,
					PayloadSchema: gridPayload,
					Enabled:       true,
					CreatedFrom:   "grid",
				})
				forecasts = append(forecasts, TriggerEventCatalogItem{
					Key:           toEventKey(gname) + ".optimisation.finished",
					Label:         "Optimisation on " + gname + " finished",
					Description:   "Starts when an optimisation on the " + gname + " grid that automation started ends, its plan saved or not.",
					Category:      "planning",
					SourceType:    "grid",
					SourceID:      gid,
					SourceName:    gname,
					PayloadSchema: optimisationPayload,
					Enabled:       true,
					CreatedFrom:   "grid",
				}, TriggerEventCatalogItem{
					Key:           toEventKey(gname) + ".forecast.finished",
					Label:         "Forecast from " + gname + " finished",
					Description:   "Starts when a forecast from the " + gname + " grid that automation started ends, saved or failed.",
					Category:      "planning",
					SourceType:    "grid",
					SourceID:      gid,
					SourceName:    gname,
					PayloadSchema: forecastPayload,
					Enabled:       true,
					CreatedFrom:   "grid",
				})
			}
			catalog = append(catalog, forecasts...)
		}

		// ── Integration-generated events ───────────────────────────────────────
		catalog = append(catalog, TriggerEventCatalogItem{
			Key:         "integration.import.completed",
			Label:       "Any import completed",
			Description: "Starts when any integration import finishes successfully.",
			Category:    "integration",
			SourceType:  "system",
			PayloadSchema: []TriggerPayloadField{
				{Key: "integration_id", Type: "text", Required: true},
				{Key: "record_count", Type: "number", Required: true},
			},
			Enabled:     true,
			CreatedFrom: "system",
		})

		intRows, err := pool.Query(ctx, `
			SELECT id::text, name FROM model.integration_def
			WHERE model_id = $1::uuid
			  AND ($2 = '' OR revision_id IS NULL OR revision_id::text = $2)
			ORDER BY name
		`, modelID, revisionID)
		if err == nil {
			defer intRows.Close()
			for intRows.Next() {
				var iid, iname string
				_ = intRows.Scan(&iid, &iname)

				ikey := toEventKey(iname)
				completedPayload := []TriggerPayloadField{
					{Key: "integration_id", Type: "text", Required: true},
					{Key: "record_count", Type: "number", Required: true},
					{Key: "source_file", Type: "text", Required: false},
				}
				failedPayload := []TriggerPayloadField{
					{Key: "integration_id", Type: "text", Required: true},
					{Key: "error_message", Type: "text", Required: true},
					{Key: "source_file", Type: "text", Required: false},
				}

				catalog = append(catalog,
					TriggerEventCatalogItem{
						Key:           ikey + ".import.completed",
						Label:         iname + " import completed",
						Description:   "Starts when a " + iname + " import finishes successfully.",
						Category:      "integration",
						SourceType:    "integration",
						SourceID:      iid,
						SourceName:    iname,
						PayloadSchema: completedPayload,
						Enabled:       true,
						CreatedFrom:   "integration",
					},
					TriggerEventCatalogItem{
						Key:           ikey + ".import.failed",
						Label:         iname + " import failed",
						Description:   "Starts when a " + iname + " import fails.",
						Category:      "integration",
						SourceType:    "integration",
						SourceID:      iid,
						SourceName:    iname,
						PayloadSchema: failedPayload,
						Enabled:       true,
						CreatedFrom:   "integration",
					},
				)
			}
		}

		// Planning events (budget.submitted, forecast.submitted,
		// grid.review_requested) were listed here as static placeholders
		// for months while nothing ever dispatched them — a rule bound to
		// one never fired, silently. They return when something emits them.
	}

	return uniqueEventKeys(catalog), nil
}

func (h *handler) developerWorkflowTriggerEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()

	appID := r.URL.Query().Get("application_id")
	if appID == "" {
		var err error
		appID, err = h.resolveDemoAppID(ctx, r)
		if err != nil {
			jsonAccessErr(w, err, "resolve app")
			return
		}
	} else {
		act, err := h.resolveActor(ctx, r)
		if err != nil {
			jsonErr(w, err, http.StatusUnauthorized)
			return
		}
		canAccessApp, err := h.actorCanAccessApp(ctx, act, appID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !canAccessApp {
			jsonErr(w, fmt.Errorf("forbidden: app is outside your access scope"), http.StatusForbidden)
			return
		}
	}

	revisionID, revErr := h.resolveAppRevisionID(ctx, r, appID)
	if rejectForeignRevision(w, revErr) {
		return
	} else if revErr != nil {
		jsonErr(w, revErr, http.StatusInternalServerError)
		return
	}
	catalog, err := buildWorkflowTriggerEventCatalog(ctx, h.db.For(ctx), appID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, catalog)
}

// developerWorkflowRoles returns the business roles defined in the workspace
// that contains the given application. These are the roles selectable as
// approver/assignee in workflow step definitions.
func (h *handler) developerWorkflowRoles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()

	appID := r.URL.Query().Get("application_id")
	if appID == "" {
		jsonErr(w, fmt.Errorf("application_id required"), http.StatusBadRequest)
		return
	}
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	canAccessApp, err := h.actorCanAccessApp(ctx, act, appID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !canAccessApp {
		jsonErr(w, fmt.Errorf("forbidden: app is outside your access scope"), http.StatusForbidden)
		return
	}

	type roleItem struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}

	// The roles a step of this application can be assigned to
	// (internal/workflow/assignee): those of its workspace, or of any
	// workspace of its tenant for a tenant-level application. Listing every
	// workspace of the tenant offered roles that assign a step to no one.
	rows, err := h.db.Query(ctx, `
		SELECT br.id::text, br.name
		FROM identity.business_role br
		JOIN core.workspace ws ON ws.id = br.workspace_id
		JOIN core.application app ON (app.workspace_id = ws.id
		     OR (app.workspace_id IS NULL AND app.customer_id = ws.customer_id))
		WHERE app.id = $1::uuid
		ORDER BY br.name
	`, appID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var out []roleItem
	for rows.Next() {
		var role roleItem
		if err := rows.Scan(&role.ID, &role.Name); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		out = append(out, role)
	}
	if out == nil {
		out = []roleItem{}
	}
	jsonOK(w, out)
}

// ── /api/dashboard-widgets/{widgetId}/chart-data ─────────────────────────────

func (h *handler) dashboardWidgetAction(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/dashboard-widgets/")
	parts := strings.SplitN(tail, "/", 2)
	if len(parts) != 2 || parts[1] != "chart-data" {
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
		return
	}
	widgetID := parts[0]
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()

	// Authenticate
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}

	// Load widget
	var dashID, widgetType string
	var refID *string
	var widgetPropsRaw []byte
	if err := h.db.QueryRow(ctx, `
		SELECT w.dashboard_id::text, w.widget_type, w.ref_id, w.widget_props
		FROM model.dashboard_widget w
		WHERE w.id = $1::uuid
	`, widgetID).Scan(&dashID, &widgetType, &refID, &widgetPropsRaw); err != nil {
		jsonErr(w, fmt.Errorf("widget not found"), http.StatusNotFound)
		return
	}

	if widgetType != "chart" {
		jsonErr(w, fmt.Errorf("widget is not a chart"), http.StatusBadRequest)
		return
	}
	if refID == nil || *refID == "" {
		jsonErr(w, fmt.Errorf("chart widget has no grid source"), http.StatusBadRequest)
		return
	}

	// Tenancy gate, same reasoning as businessDashboardDetail's: the
	// role fallback below is scoped to the DASHBOARD's workspace, so
	// without this a role-less workspace's chart data (real numbers, not
	// just widget metadata) is readable by any authenticated user of any
	// tenant.
	if !h.dashboardModelInScope(ctx, a, dashID) {
		jsonErr(w, fmt.Errorf("dashboard not accessible"), http.StatusForbidden)
		return
	}

	// Verify dashboard access — same semantics as businessDashboards/
	// folders/businessDashboardDetail (owner-decided 2026-08-30): admin
	// roles see everything; a user in NO business role sees everything;
	// role membership restricts you to your roles' grants. This endpoint
	// was the fourth copy of the check and kept the OLD rule after the
	// other three changed — a business admin's dashboards then listed fine
	// while every chart widget 403'd in a retry loop ("doesn't load
	// properly", reported live with the exact console trace). The tenancy
	// gate above (dashboardModelInScope) still bounds all of it.
	adminBypass := h.dashboardAdminBypass(ctx, a, h.dashboardModel(ctx, dashID))
	if !adminBypass {
		var allowed bool
		if err := h.db.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM model.dashboard_def dd
				WHERE dd.id = $1::uuid
				  AND (
				      EXISTS (
				          SELECT 1 FROM identity.business_role_member brm
				          JOIN identity.business_role_dashboard brd ON brd.role_id = brm.role_id
				          WHERE brm.user_id = $2::uuid AND brd.dashboard_id = dd.id
				      )
				      OR NOT EXISTS (
				          SELECT 1 FROM identity.business_role_member brm2
				          JOIN identity.business_role br ON br.id = brm2.role_id
				          JOIN core.workspace w ON w.id = br.workspace_id
				          JOIN core.application app ON app.workspace_id = w.id
				                                    OR (app.workspace_id IS NULL AND app.customer_id = w.customer_id)
				          JOIN core.model m ON m.application_id = app.id
				          WHERE brm2.user_id = $2::uuid AND m.id = dd.model_id
				      )
				  )
			)
		`, dashID, a.UserID).Scan(&allowed); err != nil || !allowed {
			jsonErr(w, fmt.Errorf("dashboard not accessible"), http.StatusForbidden)
			return
		}
	}

	// Parse widget_props.chart
	if len(widgetPropsRaw) == 0 {
		jsonErr(w, fmt.Errorf("chart configuration missing"), http.StatusBadRequest)
		return
	}
	var widgetProps struct {
		Chart *query.ChartConfig `json:"chart"`
	}
	if err := json.Unmarshal(widgetPropsRaw, &widgetProps); err != nil || widgetProps.Chart == nil {
		jsonErr(w, fmt.Errorf("chart configuration malformed"), http.StatusBadRequest)
		return
	}
	cfg := widgetProps.Chart
	if err := validateChartConfig(cfg); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}

	// Decode runtime context override from request body. Shared is the
	// dashboard's selector values (dimension id -> member code): a chart
	// knows which of its dimensions they cover only from its first answer,
	// so its first request used to go out with none and drew every
	// scenario added together until the second (2026-11-08). The ones on
	// the chart's grid, not plotted and not in Context, apply.
	var req struct {
		Context map[string]string `json:"context"`
		Shared  map[string]string `json:"shared"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		req.Context = map[string]string{}
	}
	if req.Context == nil {
		req.Context = map[string]string{}
	}

	// Resolve model ID and active revision from the grid def — but only
	// after confirming the grid belongs to the same model as the dashboard
	// we just authorized. ref_id has no foreign key and predates
	// validateWidgetRef, so a row written before that check (or by any
	// future path that forgets it) could still name another tenant's grid,
	// and everything below would then resolve against THAT model.
	var modelID string
	if err := h.db.QueryRow(ctx,
		`SELECT g.model_id::text
		 FROM model.grid_def g
		 JOIN model.dashboard_def d ON d.model_id = g.model_id
		 WHERE g.id=$1::uuid AND d.id=$2::uuid`, *refID, dashID,
	).Scan(&modelID); err != nil {
		jsonErr(w, fmt.Errorf("grid source not found"), http.StatusBadRequest)
		return
	}

	// The chart is resolved in ITS grid's revision. A dashboard is designed
	// and previewed in a specific revision, not necessarily the active one;
	// resolving the viewer's active revision here and then redirecting the
	// grid to that revision's same-named grid broke every chart outside the
	// active revision with "plotted dimension not found in grid" — the
	// config's dimension/metric IDs are the designed revision's, the
	// redirected grid's are another's (found live, 2026-09-11, "Sales
	// Overview"). Only a legacy revision-global grid still falls back to the
	// dashboard's revision, then to the viewer's.
	gridDefID := *refID
	var revisionID string
	_ = h.db.QueryRow(ctx,
		`SELECT COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`, gridDefID,
	).Scan(&revisionID)
	if revisionID == "" {
		revisionID, _ = h.dashboardScope(ctx, dashID)
	}
	if revisionID == "" {
		var err error
		revisionID, _, err = h.resolveRevisionCtx(ctx, "", modelID)
		if err != nil {
			jsonErr(w, fmt.Errorf("no active revision"), http.StatusInternalServerError)
			return
		}
	}

	if !h.revisionOpen(ctx, a, modelID, revisionID) {
		jsonErr(w, fmt.Errorf("dashboard not accessible"), http.StatusForbidden)
		return
	}
	if len(req.Shared) > 0 {
		if err := applySharedChartContext(ctx, h.db.For(ctx), gridDefID, cfg.DimensionID, req.Context, req.Shared); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	// A chart polls every two seconds and was worked out again each time —
	// 0.5–1 s for each of six charts on one dashboard, as long as it stayed
	// open (2026-11-27). Like a grid read (read_etag.go), it is tagged with
	// everything its answer depends on — the model's data generation, the
	// reader, the widget's settings, the context asked — and an unchanged poll
	// is answered 304 before it waits for a turn.
	ctxJSON, _ := json.Marshal(req.Context)
	if h.answeredUnchangedWith(w, r, a, modelID, string(widgetPropsRaw)+"\x00"+revisionID+"\x00"+gridDefID+"\x00"+string(ctxJSON)) {
		return
	}
	// Working a chart out is heavy: it takes a turn of its tenant's, as a
	// grid read does (heavyTurn).
	ctx, release, err := h.heavyTurn(ctx, a)
	if err != nil {
		jsonErr(w, fmt.Errorf("the chart was cancelled while waiting its turn"), http.StatusServiceUnavailable)
		return
	}
	defer release()
	ctx = h.withReadGeneration(ctx, modelID) // calculation/readmemo.go, as a grid read
	// A rolling window on the plotted time dimension: its periods, then the
	// members the chart lists besides them (time_window.go).
	if win := widgetTimeWindow(widgetPropsRaw); win != nil && win.DimensionID == cfg.DimensionID {
		codes, werr := h.windowCodes(ctx, revisionID, *win)
		if werr != nil {
			jsonErr(w, werr, http.StatusBadRequest)
			return
		}
		if codes != nil {
			cfg.PlottedMembers = windowedMembers(codes, cfg.PlottedMembers)
		}
	}
	// Calculated values from their persisted rows unless a recalculation is
	// pending (WithStoredRows): what the grid and the KPI tiles show, without
	// working each point out again from every leaf under it.
	resolver := query.NewChartResolver(h.db.For(ctx)).WithStoredRows(!h.recalcPending(ctx, revisionID))
	result, err := resolver.Resolve(ctx, cfg, req.Context, modelID, revisionID, gridDefID, a.UserID)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "not accessible") || strings.Contains(msg, "hidden") {
			jsonErr(w, err, http.StatusForbidden)
			return
		}
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	// The periods holding actuals, read as a one-series chart of the flag
	// metric in the same context: a flag the viewer cannot read, or one not
	// on the grid, leaves the chart unmarked rather than failing it.
	if cat, ok := result.(*query.CategoryChartData); ok && cfg.ActualMetricID != "" && cfg.ChartType != query.ChartPie {
		flagCfg := *cfg
		flagCfg.ChartType, flagCfg.MetricIDs, flagCfg.ActualMetricID = query.ChartBar, []string{cfg.ActualMetricID}, ""
		if flags, ferr := resolver.Resolve(ctx, &flagCfg, cat.Context, modelID, revisionID, gridDefID, a.UserID); ferr == nil {
			if fc, ok := flags.(*query.CategoryChartData); ok && len(fc.Series) == 1 && len(fc.Categories) == len(cat.Categories) {
				cat.Actual = make([]bool, len(fc.Categories))
				for i, v := range fc.Series[0].Values {
					cat.Actual[i] = v != nil && *v != 0
				}
			}
		}
	}

	jsonOK(w, result)
}

// errApproverStarts refuses an approver starting a workflow that does not
// allow it.
var errApproverStarts = fmt.Errorf("approvers do not start approval workflows — a user submits the request, you decide it (a workflow whose approver may start it says so in its definition: approver_may_start)")

// onlyApprover: the actor's business-facing role is business_admin alone —
// no submitter or builder role beside it.
func onlyApprover(a *actor) bool {
	return a.hasRole("business_admin") && !a.hasRole("business_user") && !a.hasRole("developer") && !a.hasRole("tenant_admin") && !a.hasRole("platform_admin")
}

// ruleApproverMayStart reports whether the workflow a rule starts — by id,
// else by name in the rule's application — lets its approver start it.
func (h *handler) ruleApproverMayStart(ctx context.Context, ruleID string) bool {
	var v bool
	_ = h.db.QueryRow(ctx, `
		SELECT COALESCE(wd.approver_may_start, false)
		FROM workflow.automation_rule r
		JOIN workflow.workflow_def wd ON wd.id = r.workflow_def_id
		     OR (r.workflow_def_id IS NULL AND wd.application_id = r.application_id AND wd.name = r.workflow_name AND wd.status <> 'archived')
		WHERE r.id = $1::uuid
		ORDER BY (wd.id = r.workflow_def_id) DESC NULLS LAST
		LIMIT 1`, ruleID).Scan(&v)
	return v
}

// ruleWorkflowDefID is the workflow a rule starts — by id, else by name in
// the rule's application, as ruleApproverMayStart finds it — or "".
func (h *handler) ruleWorkflowDefID(ctx context.Context, ruleID string) string {
	var id string
	_ = h.db.QueryRow(ctx, `
		SELECT wd.id::text
		FROM workflow.automation_rule r
		JOIN workflow.workflow_def wd ON wd.id = r.workflow_def_id
		     OR (r.workflow_def_id IS NULL AND wd.application_id = r.application_id AND wd.name = r.workflow_name AND wd.status <> 'archived')
		WHERE r.id = $1::uuid
		ORDER BY (wd.id = r.workflow_def_id) DESC NULLS LAST
		LIMIT 1`, ruleID).Scan(&id)
	return id
}

// refuseNonStarter answers 403 when the workflow names who may start it by
// hand and act is none of them (workflow.Store.StartRefusal), reporting
// whether it did.
func (h *handler) refuseNonStarter(ctx context.Context, w http.ResponseWriter, act *actor, defID string) bool {
	reason, err := h.workflowStore(ctx).StartRefusal(ctx, defID, act.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return true
	}
	if reason != "" {
		jsonErr(w, errors.New(reason), http.StatusForbidden)
		return true
	}
	return false
}

// isUniqueViolation reports a unique constraint refusal (SQLSTATE 23505).
func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// roleNameTaken: business roles are the workspace's, shared by its apps, so
// a name another app's role uses is taken (it was a raw 500).
func roleNameTaken(name string) error {
	return fmt.Errorf("a business role named %q already exists in this workspace — roles are shared by its applications, so another model may hold it: give this one another name", name)
}

// isCheckViolation reports a CHECK or trigger refusal (SQLSTATE 23514), such
// as a member placed under a calculated member: the request's fault, a 400.
func isCheckViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23514"
}

// recalcGridMetrics calculates the grid's calculated metrics in the
// background after its shape changed — a metric placed on it, a dimension
// added — as the AI Developer's confirm does. A calculated metric created
// after the data it reads stayed blank until an input changed (found
// rebuilding a P&L by hand on a Scenario dimension).
func (h *handler) recalcGridMetrics(ctx context.Context, gridID string) {
	ctx = context.WithoutCancel(ctx)
	go func() { //nolint:contextcheck // outlives the request
		bg, done := h.backgroundRecalc(ctx, "recalculation after a grid change")
		defer done()
		var modelID, revisionID string
		if err := h.db.QueryRow(bg, `SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.grid_def WHERE id=$1::uuid`, gridID).
			Scan(&modelID, &revisionID); err != nil || revisionID == "" {
			return
		}
		rows, err := h.db.Query(bg, `
			SELECT m.id::text FROM model.grid_metric gm JOIN model.metric_def m ON m.id = gm.metric_id
			WHERE gm.grid_id=$1::uuid AND NOT m.is_input AND COALESCE(m.formula,'') <> ''`, gridID)
		if err != nil {
			return
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if len(ids) == 0 {
			return
		}
		sched := calculation.NewScheduler(h.log, calculation.NewStore(h.db.For(bg)))
		if err := sched.RecalcSpecific(bg, modelID, revisionID, ids); err != nil {
			h.log.Warn().Err(err).Str("grid", gridID).Msg("recalculation after a grid change failed")
		}
	}()
}

// applySharedChartContext copies into chartCtx the dashboard's selector values
// for the dimensions of grid gridDefID other than the plotted one that
// chartCtx does not name already; the rest are another widget's.
func applySharedChartContext(ctx context.Context, db dbx.DB, gridDefID, plottedDimID string, chartCtx, shared map[string]string) error {
	rows, err := db.Query(ctx, `SELECT dimension_id::text FROM model.grid_dimension WHERE grid_id = $1::uuid`, gridDefID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var dimID string
		if err := rows.Scan(&dimID); err != nil {
			return err
		}
		if code := shared[dimID]; code != "" && dimID != plottedDimID && chartCtx[dimID] == "" {
			chartCtx[dimID] = code
		}
	}
	return rows.Err()
}

// rowFilterJSON is a posting's row filter as stored: [] for none.
func rowFilterJSON(filter []crudapp.RowCondition) string {
	if len(filter) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(filter)
	return string(b)
}

// gridNameStatus is the status of a grid-name check's error: 409 for
// GRID_NAME_TAKEN, 500 for a failed query.
func gridNameStatus(err error) int {
	var invalid *metricformula.ValidationError
	if errors.As(err, &invalid) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// leanMembersAbove is the member count past which a dimension unrelated to a
// grid is sent without its members in that grid's all_dimensions.
const leanMembersAbove = 200

// leanAllDimensions is all_dimensions as a grid read sends it: every
// dimension, with the members only of those the grid can need — its own, the
// dimensions of the metrics it shows, their parent, child and grouping
// dimensions, every time dimension — and of any dimension of up to
// leanMembersAbove members. A large unrelated dimension (the records of a
// table keep thousands of members: invoices, payments, contacts) comes as its
// header and MemberCount. Every grid read used to carry every member of the
// model: 1.79 MB of a 1.9 MB answer for a 312-cell grid of a model holding
// 5,000 records, and 10–15 MB to open a dashboard (2026-11-20). The
// dashboard's model-wide read (meta_only) still carries them all.
// outlineDimensions are allDims without their members (fields=outline).
func outlineDimensions(allDims []gridDimension) []gridDimension {
	out := make([]gridDimension, len(allDims))
	for i, d := range allDims {
		out[i] = d
		out[i].Members = []gridDimMember{}
		out[i].MembersOmitted, out[i].MemberCount = false, 0
	}
	return out
}

func leanAllDimensions(allDims, gridDims []gridDimension, metrics []metricRow) []gridDimension {
	need := map[string]bool{}
	for _, d := range gridDims {
		need[d.ID] = true
	}
	for _, m := range metrics {
		for _, id := range m.DimensionIDs {
			need[id] = true
		}
	}
	byID := make(map[string]*gridDimension, len(allDims))
	for i := range allDims {
		byID[allDims[i].ID] = &allDims[i]
	}
	// Related dimensions both ways, to a fixed point: a parent or a grouping
	// of a needed dimension, and a child or a grouping of one.
	for changed := true; changed; {
		changed = false
		for _, d := range allDims {
			related := []string{}
			if d.ParentDimensionID != nil {
				related = append(related, *d.ParentDimensionID)
			}
			if d.SourceDimensionID != nil {
				related = append(related, *d.SourceDimensionID)
			}
			for _, rid := range related {
				if _, ok := byID[rid]; !ok {
					continue
				}
				if need[d.ID] && !need[rid] {
					need[rid], changed = true, true
				}
				if need[rid] && !need[d.ID] {
					need[d.ID], changed = true, true
				}
			}
		}
	}
	out := make([]gridDimension, len(allDims))
	for i, d := range allDims {
		out[i] = d
		if need[d.ID] || d.DimensionType == "time" || len(d.Members) <= leanMembersAbove {
			continue
		}
		out[i].Members = []gridDimMember{}
		out[i].MembersOmitted = true
		out[i].MemberCount = len(d.Members)
	}
	return out
}

// liveClosedRuleValues is writeguard.LiveValues: metric worked out at points
// of revisionID by the chart resolver, from what it reads (no stored row),
// a blank or an error as 0.
func liveClosedRuleValues(ctx context.Context, pool *pgxpool.Pool, revisionID, metric string, points []map[string]string) ([]float64, error) {
	var modelID string
	if err := pool.QueryRow(ctx, `SELECT model_id::text FROM model.revision WHERE id = $1::uuid`, revisionID).Scan(&modelID); err != nil {
		return nil, err
	}
	vals, err := query.NewChartResolver(pool).MetricValuesAtPoints(ctx, modelID, revisionID, metric, points)
	if err != nil {
		return nil, err
	}
	out := make([]float64, len(vals))
	for i, v := range vals {
		if n, ok := v.Number(); ok && !v.IsError() {
			out[i] = n
		}
	}
	return out, nil
}

// percentFractions reports whether modelID holds its percentages as
// fractions (0.25 is 25%; core.model percent_mode, migration 208).
// Kept while the model's definitions are unchanged (internal/readmem).
func (h *handler) percentFractions(ctx context.Context, modelID string) bool {
	pool := h.db.For(ctx)
	mode, _ := readmem.Defs(ctx, pool, modelID, "percent mode", nil, func() (string, error) {
		var mode string
		err := pool.QueryRow(ctx, `SELECT percent_mode FROM core.model WHERE id = $1::uuid`, modelID).Scan(&mode)
		return mode, err
	}, nil)
	return mode == modeledit.PercentFractions
}

// markPercentFractions flags the percentage metrics of lists as holding
// fractions (metricRow.PercentFraction) when on: the console shows and
// takes them ×100.
func markPercentFractions(on bool, lists ...[]metricRow) {
	if !on {
		return
	}
	for _, l := range lists {
		for i := range l {
			if l[i].Format == "percentage" {
				l[i].PercentFraction = true
			}
		}
	}
}

// changedFieldKeys are the property keys (recordpost.IdentKey) of form's
// fields whose value differs between before and after: the member
// properties a record edit changed. Never nil, so "nothing changed" is not
// read as "anything".
func changedFieldKeys(form *crudapp.FormDef, before, after map[string]any) []string {
	keys := []string{}
	for _, f := range form.Fields {
		if fmt.Sprint(before[f.Name]) != fmt.Sprint(after[f.Name]) {
			keys = append(keys, recordpost.IdentKey(f.Name))
		}
	}
	return keys
}
