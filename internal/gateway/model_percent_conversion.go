package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// ── POST /api/developer/models/{id}/percent-conversion ─────────────────────
// developerPercentConversion moves a model holding percent units (25 is
// 25%) to fractions (0.25 is 25%; migration 208, owner decision 2026-12-13):
// {"dry_run": true} answers what it would do — the percentage inputs' typed
// values divided by 100, the formulas it rewrites and proves, the rule
// thresholds, and what it leaves for review — and changes nothing; without
// it the conversion runs in one transaction, every revision of the model is
// recalculated, and the answer is the same list. Developer only, in a model
// the caller may build in; audited as model.updated.
func (h *handler) developerPercentConversion(w http.ResponseWriter, r *http.Request) {
	ctx := withBuilderRoute(r.Context())
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	modelID := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		DryRun bool `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: {\"dry_run\": true|false}"), http.StatusBadRequest)
		return
	}
	allowed, err := h.actorCanAccessModel(ctx, act, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !allowed {
		jsonErr(w, fmt.Errorf("model not found"), http.StatusNotFound)
		return
	}
	answer := func(plan *modeledit.PercentConversion, err error) bool {
		switch {
		case errors.Is(err, modeledit.ErrAlreadyFractions):
			jsonErr(w, err, http.StatusConflict)
			return false
		case err != nil:
			jsonErr(w, err, http.StatusInternalServerError)
			return false
		}
		return true
	}
	if body.DryRun {
		plan, err := modeledit.PlanPercentConversion(ctx, h.db.For(ctx), modelID)
		if answer(plan, err) {
			jsonOK(w, map[string]any{"status": "valid", "conversion": plan})
		}
		return
	}
	tx, err := h.db.For(ctx).Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	plan, err := modeledit.ConvertPercentsToFractions(ctx, tx, modelID)
	if !answer(plan, err) {
		return
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var appID string
	_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id = $1::uuid`, modelID).Scan(&appID)
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventModelUpdated,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ApplicationID: appID, ResourceType: "model", ResourceID: modelID,
		Metadata: map[string]string{"percent_mode": modeledit.PercentFractions,
			"formulas": strconv.Itoa(len(plan.Formulas)), "review": strconv.Itoa(len(plan.Review))},
	})
	// Every revision's calculations read the converted values afresh.
	rows, err := h.db.For(ctx).Query(ctx, `SELECT id::text FROM model.revision WHERE model_id = $1::uuid`, modelID)
	if err == nil {
		var revs []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				revs = append(revs, id)
			}
		}
		rows.Close()
		for _, rev := range revs {
			h.recalcInBackground(ctx, rev, "recalculation after percentages became fractions", func(bg context.Context) {
				if err := h.recalcRevisionFromInputs(bg, modelID, rev); err != nil {
					h.log.Warn().Err(err).Str("revision", rev).Msg("recalc after percentages became fractions")
				}
			})
		}
	}
	jsonOK(w, map[string]any{"status": "converted", "conversion": plan})
}
