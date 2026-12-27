package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mavericks-engine/mavericks/internal/importpkg"
	"github.com/mavericks-engine/mavericks/internal/plan"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/license"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// Plans (internal/plan) as the gateway applies them.
//
// Two mechanisms, both keyed on the tenant a request acts on:
//
//   - planGuard, a middleware ahead of every route, refuses mutating
//     requests from a tenant that is read-only — the usage sweep found it
//     over a limit — with 402 and the reason. Platform
//     administrators are never refused: they are who fixes it.
//   - the CheckX calls in the creation handlers refuse the one creation that
//     would cross a limit, so a person is told "the Community plan allows
//     100 MB" at the moment they try, not by a sweep minutes later.
//
// The tenant of a request is the routed tenant in dedicated mode, else the
// application named by X-App-Id, else the actor's own tenant. Nothing found
// (a platform-level developer, an admin acting across tenants) means no
// plan applies.

// SignupConfig is what public sign-up needs from the deployment.
type SignupConfig struct {
	// Enabled opens POST /api/signup. Off by default: a self-hosted
	// deployment must not grow a public registration page by accident.
	Enabled bool
	// ContactURL is where "change the plan" leads — a pricing page or a
	// mailto:. Shown with every plan-limit notice.
	ContactURL string
	// BackupRetentionDays is how long backups keep a deleted workspace, the
	// window the terms and the dormancy mails promise a restore in. It is
	// the backup job's own BACKUP_RETENTION_DAYS.
	BackupRetentionDays int
	// Playground is the hosted Playground (PLAYGROUND): the one deployment
	// where workspaces nobody uses are retired. Elsewhere an edition's
	// dormant_* settings are refused and nothing is retired.
	Playground bool
	// DataCapacityMB is the disk the database server may fill with data
	// (SIGNUP_DATA_CAPACITY_MB). Self-service sign-up pauses once what its
	// databases hold, plus the room a new workspace's edition lets it fill,
	// would pass it (O164). 0 checks nothing.
	DataCapacityMB int
}

// actorCtxKey caches the actor planGuard resolved, so the handler's own
// resolveActor is a map lookup rather than a second query.
const actorCtxKey ctxKey = iota + 100

// requestCustomerID is the tenant a request acts on, or "" when none does.
func (h *handler) requestCustomerID(ctx context.Context, r *http.Request, act *actor) string {
	if id := tenantdb.TenantFrom(ctx); id != "" {
		return id
	}
	if appID, _ := ctx.Value(appIDCtxKey).(string); appID != "" {
		if id := h.customerOfApplication(ctx, appID); id != "" {
			return id
		}
	}
	if act != nil {
		return act.CustomerID
	}
	return ""
}

// The owner lookups below answer "which tenant does this object belong to"
// from a small cache: the same application or model is asked about on
// every request of a session.
const ownerCacheTTL = 5 * time.Minute

type ownerEntry struct {
	customerID string
	expires    time.Time
}

func (h *handler) cachedOwner(kind, id string, lookup func() string) string {
	if cid, ok := h.ownerFromCache(kind, id); ok {
		return cid
	}
	cid := lookup()
	h.ownerToCache(kind, id, cid)
	return cid
}

// ownerFromCache is the cached tenant of the object kind:id, while it is
// fresh.
func (h *handler) ownerFromCache(kind, id string) (string, bool) {
	h.ownerMu.Lock()
	defer h.ownerMu.Unlock()
	if e, ok := h.owners[kind+":"+id]; ok && time.Now().Before(e.expires) {
		return e.customerID, true
	}
	return "", false
}

// ownerToCache keeps customerID as the tenant of the object kind:id; an
// object found in no tenant is not kept, so it is asked about again.
func (h *handler) ownerToCache(kind, id, customerID string) {
	if customerID == "" {
		return
	}
	h.ownerMu.Lock()
	defer h.ownerMu.Unlock()
	if h.owners == nil || len(h.owners) > 20000 {
		h.owners = map[string]ownerEntry{}
	}
	h.owners[kind+":"+id] = ownerEntry{customerID: customerID, expires: time.Now().Add(ownerCacheTTL)}
}

// customerOfApplication is the tenant an application belongs to, directly
// or through its workspace.
func (h *handler) customerOfApplication(ctx context.Context, appID string) string {
	return h.cachedOwner("app", appID, func() string {
		var cid string
		_ = h.db.QueryRow(ctx, `
			SELECT COALESCE(a.customer_id::text, w.customer_id::text, '')
			FROM core.application a LEFT JOIN core.workspace w ON w.id = a.workspace_id
			WHERE a.id = $1::uuid`, appID).Scan(&cid)
		return cid
	})
}

// customerOfModel is the tenant a model belongs to.
func (h *handler) customerOfModel(ctx context.Context, modelID string) string {
	return h.cachedOwner("model", modelID, func() string {
		var cid string
		_ = h.db.QueryRow(ctx, `
			SELECT COALESCE(a.customer_id::text, w.customer_id::text, '')
			FROM core.model m JOIN core.application a ON a.id = m.application_id
			LEFT JOIN core.workspace w ON w.id = a.workspace_id
			WHERE m.id = $1::uuid`, modelID).Scan(&cid)
		return cid
	})
}

// customerOfDimension is the tenant a dimension's model belongs to, with
// the model id alongside (member checks need both).
func (h *handler) customerOfDimension(ctx context.Context, dimensionID string) (customerID, modelID string) {
	_ = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.dimension_def WHERE id = $1::uuid`, dimensionID).Scan(&modelID)
	if modelID == "" {
		return "", ""
	}
	return h.customerOfModel(ctx, modelID), modelID
}

// customerOfWorkspace is the tenant a workspace belongs to.
func (h *handler) customerOfWorkspace(ctx context.Context, workspaceID string) string {
	if workspaceID == "" {
		return ""
	}
	return h.cachedOwner("ws", workspaceID, func() string {
		var cid string
		_ = h.db.QueryRow(ctx, `SELECT customer_id::text FROM core.workspace WHERE id = $1::uuid`, workspaceID).Scan(&cid)
		return cid
	})
}

func isMutation(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// planGuard refuses mutating requests from a read-only tenant. Paths that
// have no signed-in actor (sign-up, SCIM's token auth) pass through: their
// handlers authenticate themselves, and SCIM's user creation meets the
// user limit inside the service. A person's own display preferences pass
// too: they are not tenant data, and a tenant that has run out of room
// should still be able to switch its console to dark.
func (h *handler) planGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.plans == nil || !isMutation(r.Method) || !strings.HasPrefix(r.URL.Path, "/api/") ||
			strings.HasPrefix(r.URL.Path, "/api/signup") || strings.HasPrefix(r.URL.Path, "/api/scim/") ||
			(r.Method == http.MethodPatch && r.URL.Path == "/api/me/preferences") {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		act, err := h.resolveActor(ctx, r)
		if err != nil {
			next.ServeHTTP(w, r) // the handler answers 401 with its own message
			return
		}
		r = r.WithContext(context.WithValue(ctx, actorCtxKey, act))
		if !act.hasRole("platform_admin") {
			if cid := h.requestCustomerID(ctx, r, act); cid != "" {
				st, err := h.plans.State(ctx, h.db.For(ctx), cid)
				if err != nil {
					h.log.Warn().Err(err).Str("tenant", cid).Msg("plan state unavailable — request allowed")
				} else if st.ReadOnly && (st.Code != plan.CodeOverLimit || r.Method != http.MethodDelete) {
					h.jsonReadOnly(w, st)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// jsonReadOnly answers a refused mutation on a read-only tenant.
func (h *handler) jsonReadOnly(w http.ResponseWriter, st plan.State) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": st.Reason, "code": st.Code, "plan": st.Plan.Key, "contact_url": h.signupCfg.ContactURL,
	})
}

// jsonLimitErr answers a creation the plan refused (402 with the limit),
// or any other error as 500.
func (h *handler) jsonLimitErr(w http.ResponseWriter, err error) {
	var le *plan.LimitError
	if errors.As(err, &le) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": le.Error(), "code": "plan_limit", "limit": le.Limit, "max": le.Max, "current": le.Current,
			"plan": le.Plan, "contact_url": h.signupCfg.ContactURL,
		})
		return
	}
	jsonErr(w, err, http.StatusInternalServerError)
}

// planStateFor is the state /api/me and the tenant listing report; nil when
// no tenant applies or the row cannot be read.
func (h *handler) planStateFor(ctx context.Context, customerID string) *plan.State {
	if h.plans == nil || customerID == "" {
		return nil
	}
	st, err := h.plans.State(ctx, h.db.For(ctx), customerID)
	if err != nil {
		return nil
	}
	return &st
}

// meResponse is /api/me: the actor plus, for a member of a tenant, what
// their plan means right now.
type meResponse struct {
	*actor
	Plan       *plan.State `json:"plan,omitempty"`
	ContactURL string      `json:"contact_url,omitempty"`
	// The person's own display choices (preferences.go); null when they
	// could not be read, {} when none are chosen — no omitempty, which would
	// erase that difference.
	Preferences map[string]json.RawMessage `json:"preferences"`
	// JoinNewTenant: a tenant this person creates can be their own, with
	// every tenant role (createTenantRequest.Join) — a platform
	// administrator with no tenant yet, as a self-hosted deployment's first
	// administrator is.
	JoinNewTenant bool `json:"join_new_tenant,omitempty"`
	// TemporaryPasswords: this deployment gives every new account a
	// temporary password instead of an invitation e-mail
	// (TEMPORARY_PASSWORDS), so the console offers no choice between them.
	TemporaryPasswords bool `json:"temporary_passwords,omitempty"`
	// TwoStepRequired: this person must set up two-step sign-in before
	// anything else works (two_step.go); the console sends them to do it.
	TwoStepRequired bool `json:"two_step_required,omitempty"`
	// SecurityUpdate: a platform administrator's installation lacks security
	// fixes a newer release has; the console shows it in red (update_check.go).
	SecurityUpdate *securityUpdate `json:"security_update,omitempty"`
}

// ── administration ───────────────────────────────────────────────────────────

// adminPlans serves GET /api/admin/plans: the editions a tenant of this
// deployment can be on (plan.Offered), for the platform administrator to
// edit and assign and for a tenant admin to see what an upgrade is. Outside
// the Playground that is the licence's edition and those below it: a
// deployment with no key lists the Community Edition only.
func (h *handler) adminPlans(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireRole(w, r, "platform_admin", "tenant_admin"); !ok {
		return
	}
	plans, err := plan.List(r.Context(), h.db.Control())
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	def := plan.DefaultKey(h.signupCfg.Playground, h.lic.Edition())
	offered := plan.Offered(plans, h.signupCfg.Playground, h.lic.Edition())
	out := make([]offeredPlan, len(offered))
	for i, p := range offered {
		out[i] = offeredPlan{Plan: p, Default: p.Key == def}
	}
	jsonOK(w, out)
}

// offeredPlan is one edition of GET /api/admin/plans. Default marks the one
// a new tenant starts on when none is named (plan.DefaultKey), which the
// console preselects.
type offeredPlan struct {
	plan.Plan
	Default bool `json:"default,omitempty"`
}

// errEditionNeedsKey refuses a tenant's edition change on a deployment
// without a license key (outside the Playground).
var errEditionNeedsKey = errors.New("changing a tenant's edition needs a license key: without one the deployment and every tenant run the Community Edition; install a key under Platform › License")

// tenantEdition checks that a tenant can be put on the edition key: one of
// the catalog, and one this deployment offers (plan.Allowed).
func (h *handler) tenantEdition(ctx context.Context, key string) (plan.Plan, error) {
	p, err := plan.Get(ctx, h.db.Control(), key)
	if err != nil {
		return plan.Plan{}, err
	}
	if dep := h.lic.Edition(); !plan.Allowed(key, h.signupCfg.Playground, dep) {
		return plan.Plan{}, plan.NotAllowedError(key, dep)
	}
	return p, nil
}

// adminPlanAction serves PUT /api/admin/plans/{key}: change a plan
// (platform administrator). It adds none — an unknown key is a 404; the
// catalog is Community, Commercial and Enterprise (plan.Update). Every tenant
// on the plan feels the new limits within a minute; the read-only verdict
// follows at the next sweep.
func (h *handler) adminPlanAction(w http.ResponseWriter, r *http.Request) {
	act, ok := h.requireRole(w, r, "platform_admin")
	if !ok {
		return
	}
	if r.Method != http.MethodPut {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/api/admin/plans/")
	var body plan.Plan
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	body.Key = key
	ctx := r.Context()
	if !h.signupCfg.Playground && (body.DormantWarnDays != 0 || body.DormantDeleteDays != 0) {
		jsonErr(w, fmt.Errorf("retiring unused workspaces exists only in the hosted Playground"), http.StatusBadRequest)
		return
	}
	saved, err := plan.Update(ctx, h.db.Control(), body)
	if errors.Is(err, plan.ErrUnknownPlan) {
		jsonErr(w, err, http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	h.plans.InvalidateAll()
	limits, _ := json.Marshal(saved.Limits)
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventPlanUpdated,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ResourceType: "plan", ResourceID: saved.Key,
		Metadata: map[string]string{"name": saved.Name, "self_service": fmt.Sprint(saved.SelfService), "limits": string(limits)},
	})
	jsonOK(w, saved)
}

// applyTenantPlan handles the plan half of PATCH /api/admin/tenants/{id}:
// a new plan key. Returns what changed for the audit row.
func (h *handler) applyTenantPlan(ctx, tctx context.Context, customerID string, planKey *string) (map[string]string, error) {
	cur, err := plan.LoadTenant(tctx, h.db.For(tctx), customerID)
	if err != nil {
		return nil, err
	}
	changed := map[string]string{}
	if planKey == nil || *planKey == cur.Plan {
		return changed, nil
	}
	// Outside the Playground an edition is changed only under a license key
	// (owner, 2026-11-22): without one every tenant runs the Community
	// Edition and there is nothing to change it to.
	if !h.signupCfg.Playground && h.lic.Edition() == license.EditionCommunity {
		return nil, errEditionNeedsKey
	}
	p, err := h.tenantEdition(ctx, *planKey)
	if err != nil {
		return nil, err
	}
	changed["plan"] = p.Key
	if err := plan.SetPlan(tctx, h.db.For(tctx), customerID, p.Key); err != nil {
		return nil, err
	}
	if router := h.db.Router(); router != nil {
		if t, gErr := router.Catalog().Get(ctx, customerID); gErr == nil {
			_ = router.Catalog().Rename(ctx, customerID, t.Name, p.Key)
		}
	}
	h.plans.Invalidate(customerID)
	// Judged by the new edition at once: its storage limit (and the guard
	// that refuses writes past it) applies or lifts now, not at the next
	// sweep.
	if _, err := h.plans.Sweep(tctx, h.db.For(tctx), customerID); err != nil {
		h.log.Warn().Err(err).Str("tenant", customerID).Msg("sweep after an edition change failed; the next sweep judges it")
	}
	return changed, nil
}

// flushStatsSQL makes the deleting session hand its row counts to the
// statistics at its commit rather than up to a second later, so the
// re-measure that follows (remeasureStorage) already sees the rows gone.
const flushStatsSQL = `SELECT pg_stat_force_next_flush()`

// remeasureStorage re-measures a tenant's storage straight after a delete,
// so the console shows the space given back — and a workspace read-only
// for its storage is writable again — at once rather than at the next
// sweep. The delete's transaction ran flushStatsSQL. Then, in the
// background, it gives the deleted rows' disk back (plan.CompactTenant,
// forced). A failure only logs: the next sweep measures and compacts.
func (h *handler) remeasureStorage(ctx context.Context, customerID string) {
	if h.plans == nil || customerID == "" {
		return
	}
	db := h.db.For(ctx)
	if _, err := h.plans.Sweep(ctx, db, customerID); err != nil {
		h.log.Warn().Err(err).Str("tenant", customerID).Msg("storage re-measure after a delete failed; the next sweep measures it")
	}
	go func(ctx context.Context) {
		if _, err := plan.CompactTenant(ctx, db, customerID, true); err != nil {
			h.log.Warn().Err(err).Str("tenant", customerID).Msg("compaction after a delete failed; the next sweep compacts")
		}
	}(context.WithoutCancel(ctx))
}

// afterImportCommit re-measures the workspace after a full reload, the one
// import that erases values: the space it gave back shows at once, as after
// a delete, rather than at the next usage sweep (O145). Other imports only
// add, and the storage guard counts what they add.
func (h *handler) afterImportCommit(ctx context.Context, modelID string, mode importpkg.ImportMode) {
	if mode == importpkg.ModeFullReload {
		h.remeasureStorage(ctx, h.customerOfModel(ctx, modelID))
	}
}

// errAlreadyDeleted is deleteAndRemeasure finding nothing to delete: a
// repeated click whose first request took the row while it waited.
var errAlreadyDeleted = errors.New("already deleted")

// deleteStatus is the HTTP status for a deleteAndRemeasure error.
func deleteStatus(err error) int {
	if errors.Is(err, errAlreadyDeleted) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

// deleteAndRemeasure runs one delete of a model's structure (a revision, a
// metric) with flushStatsSQL in its transaction, then remeasureStorage.
func (h *handler) deleteAndRemeasure(ctx context.Context, customerID, sql string, args ...any) error {
	// A delete that meets a recalculation of what it deletes (a revision
	// whose pass is writing its results) can lose a deadlock to it; the
	// pass's write fails and the delete, tried again, goes through. It used
	// to answer 500 (TestRecentImportsListsTheOpenRevisionsImportsOnly,
	// deleting a revision a moment after an import into it).
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if err = h.deleteAndRemeasureOnce(ctx, customerID, sql, args...); !isDeadlock(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
		}
	}
	return err
}

// isDeadlock reports a transaction Postgres ended to break a deadlock or a
// serialization conflict: one that succeeds when tried again.
func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001")
}

func (h *handler) deleteAndRemeasureOnce(ctx context.Context, customerID, sql string, args ...any) error {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a no-op after Commit
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errAlreadyDeleted
	}
	if _, err := tx.Exec(ctx, flushStatsSQL); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	h.remeasureStorage(ctx, customerID)
	return nil
}

// isStorageRefusal reports whether err is the storage guard refusing a
// write that would take the workspace past its edition's limit.
func isStorageRefusal(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == plan.StorageGuardCode
}
