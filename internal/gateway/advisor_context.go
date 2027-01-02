package gateway

// Business context (stage 6 of docs/ADVISOR_FORECASTING_PLAN.md: CTX-02,
// ROL-01, ROL-02, D6, D13, D27): what people write for the AI Advisor - a
// model's description, by its developers and business admins as well as its
// tenant's administrators (G10), and each business role's description on its
// role card (G6). The model's structure is not here: the Advisor reads it
// live (advisor_knowledge.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// maxRoleDescription is as long as a model's: free text, no fields (ROL-01).
const maxRoleDescription = 20000

// logDescription keeps a description as saved (service.description_log), so
// what an administrator wrote is never lost to a later save (CTX-03).
func (h *handler) logDescription(ctx context.Context, kind, objectID, text string, a *actor) {
	var by, name string
	if a != nil {
		by, name = a.UserID, firstNonEmpty(a.Name, a.Email)
	}
	if _, err := h.db.Exec(ctx, `INSERT INTO service.description_log (kind, object_id, description, changed_by, changed_by_name)
		VALUES ($1, $2::uuid, $3, NULLIF($4, '')::uuid, $5)`, kind, objectID, text, by, name); err != nil {
		h.log.Warn().Err(err).Str("kind", kind).Str("id", objectID).Msg("a description's history could not be kept")
	}
}

// describedModel checks that the caller may describe or review modelID: a
// business admin (or, with developers, a developer) of the open
// application's workspace, who may open that model (user_model_access), and
// the model is the open application's. It answers the caller and the
// workspace, or writes the refusal.
func (h *handler) describedModel(w http.ResponseWriter, r *http.Request, modelID string, allowDeveloper bool) (*actor, string, bool) {
	ctx := r.Context()
	wsID, _, err := h.baWorkspaceModelFor(ctx, r, allowDeveloper)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return nil, "", false
	}
	appID, _ := ctx.Value(appIDCtxKey).(string)
	if appID == "" {
		jsonErr(w, errors.New("open an application first (X-App-Id)"), http.StatusBadRequest)
		return nil, "", false
	}
	var inApp bool
	if err := h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.model WHERE id = $1::uuid AND application_id = $2::uuid)`,
		modelID, appID).Scan(&inApp); err != nil || !inApp {
		jsonErr(w, errors.New("model not found in this application"), http.StatusNotFound)
		return nil, "", false
	}
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve actor")
		return nil, "", false
	}
	if ok, err := h.actorCanAccessModel(ctx, act, modelID); err != nil || !ok {
		jsonErr(w, errors.New("forbidden: you may not open this model"), http.StatusForbidden)
		return nil, "", false
	}
	return act, wsID, true
}

type descriptionLogEntry struct {
	Description string `json:"description"`
	ChangedBy   string `json:"changed_by"`
	ChangedAt   string `json:"changed_at"`
}

func (h *handler) descriptionLog(ctx context.Context, kind, objectID string) ([]descriptionLogEntry, error) {
	rows, err := h.db.Query(ctx, `SELECT description, changed_by_name, to_char(changed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM service.description_log WHERE kind = $1 AND object_id = $2::uuid ORDER BY changed_at DESC, id DESC LIMIT 50`, kind, objectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []descriptionLogEntry{}
	for rows.Next() {
		var e descriptionLogEntry
		if err := rows.Scan(&e.Description, &e.ChangedBy, &e.ChangedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// modelDescription: GET (the text and its history) or PUT
// /api/business-admin/models/{id}/description, for the model's developers
// and business admins (G10, D13); its tenant's administrators keep PATCH
// /api/admin/models/{id}.
func (h *handler) modelDescription(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID := r.PathValue("id")
	act, _, ok := h.describedModel(w, r, modelID, true)
	if !ok {
		return
	}
	if r.Method == http.MethodPut {
		var body struct {
			Description string `json:"description"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
			return
		}
		desc := strings.TrimSpace(body.Description)
		if utf8.RuneCountInString(desc) > maxModelDescription {
			jsonErr(w, fmt.Errorf("the description can be at most %d characters", maxModelDescription), http.StatusBadRequest)
			return
		}
		var before, appID string
		if err := h.db.QueryRow(ctx, `SELECT description, application_id::text FROM core.model WHERE id = $1::uuid`, modelID).Scan(&before, &appID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if desc != before {
			if _, err := h.db.Exec(ctx, `UPDATE core.model SET description = $2, updated_at = now() WHERE id = $1::uuid`, modelID, desc); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			h.logDescription(ctx, "model", modelID, desc, act)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventDescriptionChanged,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ApplicationID: appID, ResourceType: "model", ResourceID: modelID,
				Metadata: map[string]string{"length_before": strconv.Itoa(utf8.RuneCountInString(before)), "length_after": strconv.Itoa(utf8.RuneCountInString(desc))},
			})
		}
	}
	var desc string
	if err := h.db.QueryRow(ctx, `SELECT description FROM core.model WHERE id = $1::uuid`, modelID).Scan(&desc); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	history, err := h.descriptionLog(ctx, "model", modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"description": desc, "max_length": maxModelDescription, "history": history})
}

// roleDescription: GET (the text and its history) or PUT
// /api/business-admin/roles/{id}/description: a business role's free-text
// description on its role card (ROL-01), by a business admin or a developer
// of its workspace. It guides the Advisor's reasoning and grants nothing
// (ROL-02): access stays with the role's access rules.
func (h *handler) roleDescription(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, _, err := h.baOrDevWorkspaceModel(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}
	roleID := r.PathValue("id")
	var roleWS, before, name string
	if err := h.db.QueryRow(ctx, `SELECT workspace_id::text, description, name FROM identity.business_role WHERE id = $1::uuid`, roleID).Scan(&roleWS, &before, &name); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			jsonErr(w, errors.New("business role not found"), http.StatusNotFound)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if roleWS != wsID {
		jsonErr(w, errors.New("forbidden: business role is outside your workspace"), http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPut {
		var body struct {
			Description string `json:"description"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
			return
		}
		desc := strings.TrimSpace(body.Description)
		if utf8.RuneCountInString(desc) > maxRoleDescription {
			jsonErr(w, fmt.Errorf("the description can be at most %d characters", maxRoleDescription), http.StatusBadRequest)
			return
		}
		if desc != before {
			act, err := h.resolveActor(ctx, r)
			if err != nil {
				jsonAccessErr(w, err, "resolve actor")
				return
			}
			if _, err := h.db.Exec(ctx, `UPDATE identity.business_role SET description = $2 WHERE id = $1::uuid`, roleID, desc); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			h.logDescription(ctx, "role", roleID, desc, act)
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryAdmin, EventType: auditlog.EventDescriptionChanged,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ResourceType: "business_role", ResourceID: roleID,
				Metadata: map[string]string{"role": name, "length_before": strconv.Itoa(utf8.RuneCountInString(before)), "length_after": strconv.Itoa(utf8.RuneCountInString(desc))},
			})
			before = desc
		}
	}
	history, err := h.descriptionLog(ctx, "role", roleID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"description": before, "max_length": maxRoleDescription, "history": history})
}

// modelDescriptionSuggest answers POST /api/business-admin/models/{id}/
// description/suggest: the AI Advisor drafts the model's description (CTX-03,
// stage 7e) from the model as the caller may read it, a suggestion they may
// take into the description or leave; GET .../suggest/{job} gives the draft.
func (h *handler) modelDescriptionSuggest(w http.ResponseWriter, r *http.Request) {
	modelID := r.PathValue("id")
	act, _, ok := h.describedModel(w, r, modelID, true)
	if !ok {
		return
	}
	ctx := r.Context()
	appID, _ := ctx.Value(appIDCtxKey).(string)
	if r.Method == http.MethodGet {
		jobID := r.PathValue("job")
		if _, err := uuid.Parse(jobID); err != nil {
			jsonErr(w, errors.New("suggestion not found"), http.StatusNotFound)
			return
		}
		job, err := services.NewStore(h.db.For(ctx)).Get(ctx, jobID)
		if err != nil || job.Kind != advisorDescribeKind || job.ModelID != modelID || job.RequestedBy != act.UserID {
			jsonErr(w, errors.New("suggestion not found"), http.StatusNotFound)
			return
		}
		out := map[string]any{"status": job.Status}
		if job.Progress != nil {
			out["progress"] = job.Progress
		}
		switch job.Status {
		case services.StatusSucceeded:
			var res struct {
				Answer string `json:"answer"`
				Draft  string `json:"draft"`
			}
			_ = json.Unmarshal(job.Result, &res)
			out["draft"] = res.Draft
			if res.Answer == "held_back" {
				out["note"] = "The draft gave figures none of what the AI Advisor read supports, so it was held back. Ask again."
			}
		case services.StatusFailed, services.StatusCancelled:
			out["note"] = firstNonEmpty(job.Error, "The AI Advisor stopped before it finished. Ask again.")
		}
		jsonOK(w, out)
		return
	}
	if h.services == nil {
		writeStatusErr(w, &statusError{status: http.StatusServiceUnavailable, msg: "The AI Advisor is not installed on this server."})
		return
	}
	if key, err := h.chooseAdvisorKey(ctx, h.customerOfApplication(ctx, appID), appID); err != nil {
		writeStatusErr(w, &statusError{status: aiErrStatus(err, http.StatusServiceUnavailable), msg: err.Error()})
		return
	} else if key.Source == "none" {
		writeStatusErr(w, &statusError{status: http.StatusServiceUnavailable, msg: "No AI key is set for the AI Advisor. A developer sets one in Developer › AI Advisor."})
		return
	}
	job, err := h.services.Enqueue(ctx, act, services.NewJob{Service: services.Advisor, Kind: advisorDescribeKind,
		ApplicationID: appID, ModelID: modelID, TriggerType: "describe", Input: json.RawMessage(`{}`), MaxAttempts: 1}, false)
	var unavailable errServiceUnavailable
	if errors.As(err, &unavailable) {
		writeStatusErr(w, &statusError{status: http.StatusServiceUnavailable, msg: "The AI Advisor is not running on this server."})
		return
	}
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"job_id": job.ID, "status": job.Status})
}
