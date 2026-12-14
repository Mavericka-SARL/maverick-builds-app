package gateway

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// addGettingStarted serves POST /api/admin/tenants/{id}/getting-started: the
// Getting started application (the tour and a guide for each role), added to
// a tenant that has none — one a platform administrator made without it, or
// one made before sign-up installed it (O141, O193). Before, such a tenant
// could never get it. A platform administrator, or the tenant's own tenant
// administrator; refused where the tenant already holds it. From then on
// starter sync keeps it up to date, as for any tenant.
func (h *handler) addGettingStarted(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	if !act.hasRole("platform_admin") {
		tiers, err := h.loadAdminTiers(ctx, act)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !tiers.tenantAdminOf(id) {
			jsonErr(w, fmt.Errorf("forbidden: only this tenant's administrator or a platform administrator adds it"), http.StatusForbidden)
			return
		}
	}
	tctx := h.tenantCtx(ctx, id)
	var wsID string
	if err := h.db.QueryRow(tctx, `SELECT id::text FROM core.workspace WHERE customer_id = $1::uuid ORDER BY created_at LIMIT 1`, id).Scan(&wsID); err != nil {
		jsonErr(w, fmt.Errorf("tenant not found"), http.StatusNotFound)
		return
	}
	var held bool
	if err := h.db.QueryRow(tctx, `SELECT EXISTS (SELECT 1 FROM core.starter_model WHERE customer_id = $1::uuid AND model_id IS NOT NULL)`, id).Scan(&held); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if held {
		jsonErr(w, fmt.Errorf("this tenant already has the Getting started application"), http.StatusConflict)
		return
	}
	// The starters name their importer through foreign keys to
	// identity.user: a platform administrator, whose account is not in the
	// tenant's database, gets a stand-in there.
	var present bool
	_ = h.db.QueryRow(tctx, `SELECT EXISTS (SELECT 1 FROM identity."user" WHERE id = $1::uuid)`, act.UserID).Scan(&present)
	if !present {
		if err := h.ensureStandIn(tctx, act); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	var gs gettingStarted
	if err := pgx.BeginFunc(tctx, h.db.For(tctx), func(tx pgx.Tx) error {
		var ierr error
		gs, ierr = installGettingStarted(tctx, tx, id, wsID, act.UserID)
		return ierr
	}); err != nil {
		jsonErr(w, fmt.Errorf("getting started application: %w", err), http.StatusInternalServerError)
		return
	}
	h.noteApplication(tctx, gs.appID)
	auditlog.Log(tctx, h.db.For(tctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventGettingStartedAdded,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ResourceType: "tenant", ResourceID: id,
		Metadata: map[string]string{"application_id": gs.appID, "model_id": gs.landingModelID(), "guide_model_ids": strings.Join(gs.guideModelIDs(), ",")},
	})
	jsonOK(w, map[string]string{"application_id": gs.appID, "model_id": gs.landingModelID()})
}
