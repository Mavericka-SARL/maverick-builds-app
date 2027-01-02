package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/integration"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/dbx"
)

// REST API connector endpoints (spec §6). The gateway VALIDATES and
// PERSISTS; it never executes external requests — /test and /run enqueue a
// job (202 + run id) that cmd/integration's worker claims and executes (a
// model link's, the gateway's own runner: model_links.go).
// Legacy csv_import / google_sheets handlers are untouched; requests for
// type "rest_api" are delegated here from the shared routes.

func (h *handler) intStore(ctx context.Context) *integration.Store {
	return integration.NewStore(h.db.For(ctx))
}

// integrationAllowInsecure loosens URL rules for local fixtures in dev mode
// only — production never sets devMode.
func (h *handler) integrationAllowInsecure() bool { return h.devMode }

// resolveIntegrationApp returns (modelID, applicationID) for an integration
// and enforces caller access, the both-at-save-and-execution ownership rule.
func (h *handler) resolveIntegrationApp(w http.ResponseWriter, r *http.Request, integrationID string) (modelID, appID string, ok bool) {
	ctx := r.Context()
	if err := h.db.QueryRow(ctx, `
		SELECT i.model_id::text, m.application_id::text
		FROM model.integration_def i JOIN core.model m ON m.id = i.model_id
		WHERE i.id=$1::uuid
	`, integrationID).Scan(&modelID, &appID); err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return "", "", false
	}
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return "", "", false
	}
	if can, cerr := h.actorCanAccessApp(ctx, act, appID); cerr != nil || !can {
		jsonErr(w, fmt.Errorf("forbidden: integration is outside your access scope"), http.StatusForbidden)
		return "", "", false
	}
	return modelID, appID, true
}

// checkRestAPITargets validates that the config's target and connection
// belong to the integration's own model/application. Every path that
// stores or uses a config runs it: create (any status), validate, and each
// enqueue (/test, dry-run, run); PATCH, the legacy config PATCH and
// duplicate run it through checkIntegrationSave. The worker runs the same
// integration.CheckOwnership again immediately before it reads or writes.
// A nil config or an empty target or connection is a draft still being
// filled in, and passes.
func (h *handler) checkRestAPITargets(r *http.Request, modelID, revisionID string, cfg *integration.Config, connectionID string) error {
	var targetType, targetID string
	if cfg != nil {
		targetType, targetID = string(cfg.TargetType), cfg.TargetID
	}
	if err := integration.CheckOwnership(r.Context(), h.db, modelID, revisionID, targetType, targetID, connectionID); err != nil {
		return err
	}
	if cfg != nil && cfg.ReplaceBy != "" && cfg.TargetType == integration.TargetForm {
		return h.checkReplaceBy(r.Context(), cfg.TargetID, cfg.ReplaceBy)
	}
	return nil
}

// checkIntegrationTarget is the same check for a legacy csv_import /
// google_sheets row, whose target lives in the target_type/target_id
// columns rather than in a typed config.
func (h *handler) checkIntegrationTarget(ctx context.Context, modelID, revisionID, targetType, targetID string) error {
	return integration.CheckOwnership(ctx, h.db, modelID, revisionID, targetType, targetID, "")
}

// integrationRefs are the ids an integration row stores: its target and
// its connection.
type integrationRefs struct{ TargetType, TargetID, ConnectionID string }

// refsOf reads the refs out of a typed definition's config and connection.
func refsOf(cfg *integration.Config, connectionID string) integrationRefs {
	refs := integrationRefs{ConnectionID: connectionID}
	if cfg != nil {
		refs.TargetType, refs.TargetID = string(cfg.TargetType), cfg.TargetID
	}
	return refs
}

// checkIntegrationSave is the ownership rule for a save of an existing row
// (an update or a copy). A target or connection the save sets or changes
// must be a row of the model (the connection, of its application), exactly
// as at create. One it keeps as stored is refused only when it is another
// model's or application's: nothing clears a target when its grid, form or
// dimension is deleted, and that must not block a rename, a tag, a
// connection change or a copy. Every use re-checks and fails on it anyway.
// Activation is strict for both: an active integration must be runnable.
func (h *handler) checkIntegrationSave(ctx context.Context, q integration.RowQuerier, modelID, revisionID string, stored, next integrationRefs, activating bool) error {
	kept := func(changed bool, err error) error {
		if err == nil || changed || activating || integration.IsForeign(err) {
			return err
		}
		return nil
	}
	targetChanged := stored.TargetType != next.TargetType || stored.TargetID != next.TargetID
	if err := kept(targetChanged, integration.CheckOwnership(ctx, q, modelID, revisionID, next.TargetType, next.TargetID, "")); err != nil {
		return err
	}
	return kept(stored.ConnectionID != next.ConnectionID, integration.CheckOwnership(ctx, q, modelID, revisionID, "", "", next.ConnectionID))
}

// restAPIDetail is the typed GET/PATCH response: definition + schedule.
type restAPIDetail struct {
	*integration.Definition
	Schedule *integration.Schedule `json:"schedule,omitempty"`
	Tested   bool                  `json:"tested"`
}

func (h *handler) restAPIRespond(w http.ResponseWriter, r *http.Request, modelID, id string) {
	def, err := h.intStore(r.Context()).GetDefinition(r.Context(), modelID, id)
	if err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	sched, _ := h.intStore(r.Context()).GetSchedule(r.Context(), id)
	jsonOK(w, restAPIDetail{Definition: def, Schedule: sched, Tested: def.Tested()})
}

// restAPICreateBody is the atomic create/update payload.
type restAPICreateBody struct {
	Name         string                `json:"name"`
	Description  *string               `json:"description,omitempty"`
	Tags         []string              `json:"tags,omitempty"`
	Status       string                `json:"status,omitempty"`
	Enabled      *bool                 `json:"enabled,omitempty"`
	ConnectionID *string               `json:"connection_id,omitempty"`
	Config       *integration.Config   `json:"config,omitempty"`
	Schedule     *integration.Schedule `json:"schedule,omitempty"`
}

// errIntegrationNotFound answers 404 from restAPISave.
var errIntegrationNotFound = errors.New("integration not found")

// restAPISave is the one save path of a REST API connector — an HTTPS API,
// an SFTP file or a model link: the wizard's create and PATCH, the legacy
// config PATCH, and the AI Developer's create_api_integration and
// update_api_integration — run as a, on db (a request's tenant pool, or a
// proposal check's transaction, which leaves nothing behind). id "" creates
// in revisionID; a create is a draft unless body asks for active. It
// returns the connector's id; errIntegrationNotFound for an unknown id,
// any other error a refusal (400).
//
// An update checks the state it leaves behind whenever it sends a config or
// connection, or activates (checkIntegrationSave): a changed target or
// connection must be the model's own, a kept one must not be another
// model's, and activation re-checks a stored config that may predate this
// check. A model link is checked again whenever the save creates it, changes
// its config or activates it: each of these is for a developer of both models
// only, and makes a its owner — whom every run reads the source as. A rename,
// a tag, its schedule or its own side's switch is any developer's of its
// model.
func (h *handler) restAPISave(ctx context.Context, db dbx.DB, a *actor, modelID, revisionID, id string, body *restAPICreateBody) (string, error) {
	st := integration.NewStoreOn(db)
	var appID string
	_ = db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
	schedulingOn := body.Schedule != nil && body.Schedule.Enabled

	if id == "" {
		if body.Name == "" || body.Config == nil {
			return "", fmt.Errorf("name and config are required")
		}
		connID := ""
		if body.ConnectionID != nil {
			connID = *body.ConnectionID
		}
		status := body.Status
		if status == "" {
			status = "draft"
		}
		// A draft is refused a foreign target too: a draft can be tested and
		// dry-run, and it can be activated later.
		if err := integration.CheckOwnership(ctx, db, modelID, revisionID, string(body.Config.TargetType), body.Config.TargetID, connID); err != nil {
			return "", err
		}
		if err := h.checkModelLink(ctx, a, modelID, body.Config, connID, status == "active"); err != nil {
			return "", err
		}
		desc := ""
		if body.Description != nil {
			desc = *body.Description
		}
		def, err := st.CreateDefinition(ctx, modelID, revisionID, body.Name, desc, body.Tags, status, connID, body.Config, h.integrationAllowInsecure())
		if err != nil {
			return "", err
		}
		if body.Config.Protocol == integration.ProtocolModel {
			if err := st.SetLinkOwner(ctx, def.ID, a.UserID); err != nil {
				return "", err
			}
		}
		if body.Schedule != nil {
			body.Schedule.IntegrationID = def.ID
			if schedulingOn {
				body.Schedule.EnabledBy = a.UserID
			}
			if err := st.UpsertSchedule(ctx, body.Schedule); err != nil {
				return "", fmt.Errorf("schedule: %w", err)
			}
		}
		auditlog.Log(ctx, db, h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventIntegrationCreated,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: appID, ResourceType: "integration", ResourceID: def.ID, RevisionID: revisionID,
			Metadata: map[string]string{"name": def.Name, "type": "rest_api", "host": def.Config.DisplayHost()},
		})
		return def.ID, nil
	}

	ownLink := false // the save makes a the link's owner
	if body.Config != nil || body.ConnectionID != nil || body.Status == "active" {
		cur, err := st.GetDefinition(ctx, modelID, id)
		if err != nil {
			return "", errIntegrationNotFound
		}
		cfg, connID := cur.Config, cur.ConnectionID
		if body.Config != nil {
			cfg = body.Config
		}
		if body.ConnectionID != nil {
			connID = *body.ConnectionID
		}
		if err := h.checkIntegrationSave(ctx, db, modelID, cur.RevisionID, refsOf(cur.Config, cur.ConnectionID), refsOf(cfg, connID), body.Status == "active"); err != nil {
			return "", err
		}
		if err := h.checkModelLink(ctx, a, modelID, cfg, connID, body.Status == "active"); err != nil {
			return "", err
		}
		ownLink = cfg != nil && cfg.Protocol == integration.ProtocolModel && (body.Config != nil || body.Status == "active")
	}
	var namePtr, statusPtr *string
	if body.Name != "" {
		namePtr = &body.Name
	}
	if body.Status != "" {
		statusPtr = &body.Status
	}
	if body.Enabled != nil {
		if _, err := db.Exec(ctx, `UPDATE model.integration_def SET enabled=$2 WHERE id=$1::uuid AND model_id=$3::uuid`, id, *body.Enabled, modelID); err != nil {
			return "", err
		}
	}
	if _, err := st.UpdateDefinition(ctx, modelID, id, namePtr, body.Description, body.Tags, statusPtr, body.ConnectionID, body.Config, h.integrationAllowInsecure()); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errIntegrationNotFound
		}
		return "", err
	}
	if ownLink {
		if err := st.SetLinkOwner(ctx, id, a.UserID); err != nil {
			return "", err
		}
	}
	if body.Schedule != nil {
		body.Schedule.IntegrationID = id
		if schedulingOn {
			body.Schedule.EnabledBy = a.UserID
		}
		if err := st.UpsertSchedule(ctx, body.Schedule); err != nil {
			return "", fmt.Errorf("schedule: %w", err)
		}
	}
	auditlog.Log(ctx, db, h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventIntegrationUpdated,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ApplicationID: appID, ResourceType: "integration", ResourceID: id, Metadata: map[string]string{"type": "rest_api"},
	})
	return id, nil
}

// writeSaveErr answers a restAPISave error.
func writeSaveErr(w http.ResponseWriter, err error) {
	if errors.Is(err, errIntegrationNotFound) {
		jsonErr(w, err, http.StatusNotFound)
		return
	}
	if integration.IsNameTaken(err) {
		jsonErr(w, err, http.StatusConflict)
		return
	}
	jsonErr(w, err, http.StatusBadRequest)
}

// writeIntegrationErr answers a failed connector INSERT or UPDATE of a path
// that writes the row itself: 409 when its revision already has the name.
func writeIntegrationErr(w http.ResponseWriter, err error, name string) {
	if err = integration.NameTaken(err, name); integration.IsNameTaken(err) {
		jsonErr(w, err, http.StatusConflict)
		return
	}
	jsonErr(w, err, http.StatusInternalServerError)
}

// restAPICreate handles POST /api/developer/integrations with type=rest_api —
// metadata + typed config + schedule in one atomic call.
func (h *handler) restAPICreate(w http.ResponseWriter, r *http.Request, modelID, revisionID string, raw []byte) {
	ctx := r.Context()
	var body restAPICreateBody
	if err := json.Unmarshal(raw, &body); err != nil || body.Name == "" || body.Config == nil {
		jsonErr(w, fmt.Errorf("name and config are required"), http.StatusBadRequest)
		return
	}
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	id, err := h.restAPISave(ctx, h.db.For(ctx), a, modelID, revisionID, "", &body)
	if err != nil {
		writeSaveErr(w, err)
		return
	}
	h.restAPIRespond(w, r, modelID, id)
}

// restAPIUpdate handles PATCH for a rest_api integration: atomic metadata +
// config + schedule.
func (h *handler) restAPIUpdate(w http.ResponseWriter, r *http.Request, modelID, id string) {
	var body restAPICreateBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	if h.restAPIApplyUpdate(w, r, modelID, id, &body) {
		h.restAPIRespond(w, r, modelID, id)
	}
}

// restAPIConfigPatch is PATCH /api/developer/integrations/{id}/config for a
// rest_api integration. It used to fall through to the legacy handler,
// which wrote the body verbatim, so no target check ran and the typed
// columns went stale. It now takes the typed path and keeps the legacy
// response shape.
func (h *handler) restAPIConfigPatch(w http.ResponseWriter, r *http.Request, modelID, id string) {
	var body struct {
		Config *integration.Config `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Config == nil {
		jsonErr(w, fmt.Errorf("config required"), http.StatusBadRequest)
		return
	}
	if h.restAPIApplyUpdate(w, r, modelID, id, &restAPICreateBody{Config: body.Config}) {
		jsonOK(w, map[string]string{"status": "ok"})
	}
}

// restAPIApplyUpdate applies a typed PATCH (restAPISave). It writes the
// error response and returns false on failure.
func (h *handler) restAPIApplyUpdate(w http.ResponseWriter, r *http.Request, modelID, id string, body *restAPICreateBody) bool {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return false
	}
	if _, err := h.restAPISave(ctx, h.db.For(ctx), a, modelID, "", id, body); err != nil {
		writeSaveErr(w, err)
		return false
	}
	return true
}

func (h *handler) auditIntegrationEvent(r *http.Request, appID, id string, event auditlog.EventType, meta map[string]string) {
	ctx := r.Context()
	if a, e := h.resolveActor(ctx, r); e == nil {
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: event,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
			ApplicationID: appID, ResourceType: "integration", ResourceID: id, Metadata: meta,
		})
	}
}

// restAPIDuplicate copies the definition (name " (copy)", test state cleared,
// schedule copied DISABLED) — never run history.
func (h *handler) restAPIDuplicate(w http.ResponseWriter, r *http.Request, modelID, id string) {
	ctx := r.Context()
	st := h.intStore(ctx)
	src, err := st.GetDefinition(ctx, modelID, id)
	if err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	// The copy stores the source's target and connection again: another
	// model's is refused (a stored row may predate the check), a deleted
	// one is kept for the copy to be retargeted.
	refs := refsOf(src.Config, src.ConnectionID)
	if terr := h.checkIntegrationSave(ctx, h.db, modelID, src.RevisionID, refs, refs, false); terr != nil {
		jsonErr(w, terr, http.StatusBadRequest)
		return
	}
	// A copy of a model link is a new link: for a developer of both models.
	if lerr := h.checkModelLinkRequest(r, modelID, src.Config, src.ConnectionID, false); lerr != nil {
		jsonErr(w, lerr, http.StatusBadRequest)
		return
	}
	// Names are unique in a revision: a second copy is "X (copy 2)".
	dupName, err := st.FreeName(ctx, modelID, src.RevisionID, src.Name+" (copy)")
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	dup, err := st.CreateDefinition(ctx, modelID, src.RevisionID, dupName, src.Description, src.Tags, "draft", src.ConnectionID, src.Config, h.integrationAllowInsecure())
	if err != nil {
		writeSaveErr(w, err)
		return
	}
	if src.Config != nil && src.Config.Protocol == integration.ProtocolModel {
		// The copy is a new link, owned by whoever made it (a developer of
		// both models, checked above).
		if a, aerr := h.resolveActor(ctx, r); aerr == nil {
			_ = st.SetLinkOwner(ctx, dup.ID, a.UserID)
		}
	}
	if sched, serr := st.GetSchedule(ctx, id); serr == nil && sched.Kind != "manual" {
		sched.IntegrationID = dup.ID
		sched.Enabled = false
		sched.EnabledBy = ""
		_ = st.UpsertSchedule(ctx, sched)
	}
	h.restAPIRespond(w, r, modelID, dup.ID)
}

// restAPIValidate runs config validation + ownership checks without saving.
func (h *handler) restAPIValidate(w http.ResponseWriter, r *http.Request, modelID, id string) {
	ctx := r.Context()
	def, err := h.intStore(ctx).GetDefinition(ctx, modelID, id)
	if err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	if def.Config == nil {
		jsonOK(w, map[string]any{"valid": false, "errors": []string{"no configuration saved"}})
		return
	}
	var errs []string
	if verr := def.Config.Validate(h.integrationAllowInsecure()); verr != nil {
		errs = append(errs, verr.Error())
	}
	if terr := h.checkRestAPITargets(r, modelID, def.RevisionID, def.Config, def.ConnectionID); terr != nil {
		errs = append(errs, terr.Error())
	}
	if lerr := h.checkModelLinkRequest(r, modelID, def.Config, def.ConnectionID, true); lerr != nil {
		errs = append(errs, lerr.Error())
	}
	if len(errs) == 0 {
		jsonOK(w, map[string]any{"valid": true, "config_hash": integration.ConfigHash(def.Config), "errors": []string{}})
		return
	}
	jsonOK(w, map[string]any{"valid": false, "errors": errs})
}

// restAPIEnqueue is shared by /test, /run and dry-run: 202 + run id.
func (h *handler) restAPIEnqueue(w http.ResponseWriter, r *http.Request, modelID, id, trigger string, dryRun bool) {
	ctx := r.Context()
	def, err := h.intStore(ctx).GetDefinition(ctx, modelID, id)
	if err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	if def.Config == nil {
		jsonErr(w, fmt.Errorf("no configuration saved"), http.StatusBadRequest)
		return
	}
	if verr := def.Config.Validate(h.integrationAllowInsecure()); verr != nil {
		jsonErr(w, verr, http.StatusBadRequest)
		return
	}
	// /test, dry-run and run all read or write the target: a stored config
	// may predate the save-time check, so it is re-checked before queueing
	// (and the worker checks once more before it reads or writes).
	if terr := h.checkRestAPITargets(r, modelID, def.RevisionID, def.Config, def.ConnectionID); terr != nil {
		jsonErr(w, terr, http.StatusBadRequest)
		return
	}
	act, _ := h.resolveActor(ctx, r)
	runBy := ""
	if act != nil {
		runBy = act.UserID
	}
	if def.Config.Protocol == integration.ProtocolModel {
		if trigger != "manual" || dryRun {
			// A test or a dry run is setting the link up: a developer of
			// both models only.
			if lerr := h.checkModelLinkRequest(r, modelID, def.Config, def.ConnectionID, true); lerr != nil {
				jsonErr(w, lerr, http.StatusBadRequest)
				return
			}
		} else if _, lerr := h.linkReader(ctx, def, integration.LinkReadsAs(def, runBy)); lerr != nil {
			// Run now, or a dashboard button: whoever may run the
			// integration runs it, read as its owner — refused at once,
			// for everyone, when the owner has lost either model.
			jsonErr(w, lerr, http.StatusBadRequest)
			return
		}
		if !def.SourceEnabled {
			jsonErr(w, fmt.Errorf("the link is switched off on the source model's side"), http.StatusBadRequest)
			return
		}
	}
	// Mutation-method tests require the explicit acknowledgement (spec §4).
	if trigger == "test" && def.Config.Protocol == integration.ProtocolHTTPS && def.Config.Request.Method != "GET" {
		if r.URL.Query().Get("acknowledge_side_effects") != "1" {
			jsonErr(w, fmt.Errorf("testing a %s request may change external data — retry with acknowledge_side_effects=1", def.Config.Request.Method), http.StatusBadRequest)
			return
		}
	}
	if trigger == "manual" && !dryRun {
		if def.Status != "active" {
			jsonErr(w, fmt.Errorf("integration is a draft — activate it first"), http.StatusBadRequest)
			return
		}
		if !def.Enabled {
			jsonErr(w, fmt.Errorf("integration is disabled"), http.StatusBadRequest)
			return
		}
		if ok, terr := h.intStore(ctx).TestedOrRemappedCopy(ctx, def); terr != nil {
			jsonErr(w, terr, http.StatusInternalServerError)
			return
		} else if !ok {
			jsonErr(w, integration.ErrUntested, http.StatusBadRequest)
			return
		}
	}
	runID, err := h.intStore(ctx).Enqueue(ctx, id, trigger, runBy, dryRun, nil)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"run_id": runID, "status": "queued"})
}

// ── Route handlers ───────────────────────────────────────────────────────────

// restAPIIntegrationSubAction handles POST /api/developer/integrations/{id}/
// {duplicate|validate|test}.
func (h *handler) restAPIIntegrationSubAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/developer/integrations/"), "/")
	if len(parts) != 2 {
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
		return
	}
	id, action := parts[0], parts[1]
	modelID, _, ok := h.resolveIntegrationApp(w, r, id)
	if !ok {
		return
	}
	switch action {
	case "duplicate":
		h.restAPIDuplicate(w, r, modelID, id)
	case "validate":
		h.restAPIValidate(w, r, modelID, id)
	case "test":
		dry := r.URL.Query().Get("dry_run") == "1"
		trigger := "test"
		if dry {
			trigger = "dry_run"
		}
		h.restAPIEnqueue(w, r, modelID, id, trigger, dry)
	default:
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
	}
}

// integrationRunDetail handles GET /api/developer/integration-runs/{runId}
// and POST .../cancel.
func (h *handler) integrationRunDetail(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/api/developer/integration-runs/")
	runID := strings.TrimSuffix(tail, "/cancel")
	run, err := h.intStore(r.Context()).GetRun(r.Context(), runID)
	if err != nil {
		jsonErr(w, fmt.Errorf("run not found"), http.StatusNotFound)
		return
	}
	if _, _, ok := h.resolveIntegrationApp(w, r, run.IntegrationID); !ok {
		return
	}
	if strings.HasSuffix(tail, "/cancel") && r.Method == http.MethodPost {
		status, cerr := h.intStore(r.Context()).Cancel(r.Context(), runID)
		if cerr != nil {
			jsonErr(w, fmt.Errorf("run is not cancellable"), http.StatusConflict)
			return
		}
		jsonOK(w, map[string]string{"status": status})
		return
	}
	jsonOK(w, run)
}

// integrationConnections handles GET (list) / POST (create).
func (h *handler) integrationConnections(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	appID, err := h.resolveDemoAppID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve application")
		return
	}
	st := h.intStore(ctx)
	if r.Method == http.MethodPost {
		var body struct {
			Name     string          `json:"name"`
			AuthType string          `json:"auth_type"`
			Meta     json.RawMessage `json:"meta"`
			// Secret is write-only: absent → no credential yet.
			Secret *json.RawMessage `json:"secret,omitempty"`
		}
		if err := h.decodeKnownFields(r, &body); err != nil {
			jsonErr(w, unknownFieldOr(err, fmt.Errorf("invalid body")), http.StatusBadRequest)
			return
		}
		var secret []byte
		if body.Secret != nil {
			secret = []byte(*body.Secret)
		}
		act, _ := h.resolveActor(ctx, r)
		createdBy := ""
		if act != nil {
			createdBy = act.UserID
		}
		conn, cerr := st.CreateConnection(ctx, appID, body.Name, body.AuthType, body.Meta, secret, createdBy)
		if cerr != nil {
			jsonErr(w, cerr, http.StatusBadRequest)
			return
		}
		h.auditIntegrationEvent(r, appID, conn.ID, auditlog.EventIntegrationCreated, map[string]string{"kind": "connection", "auth_type": conn.AuthType})
		jsonOK(w, conn)
		return
	}
	list, err := st.ListConnections(ctx, appID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, list)
}

// integrationConnectionAction handles PATCH/DELETE /{id} and POST /{id}/test.
func (h *handler) integrationConnectionAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	appID, err := h.resolveDemoAppID(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve application")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/developer/integration-connections/"), "/")
	id := parts[0]
	st := h.intStore(ctx)

	if len(parts) == 3 && parts[1] == "oauth" && r.Method == http.MethodPost {
		h.integrationConnectionOAuth(w, r, appID, id, parts[2])
		return
	}
	if len(parts) == 2 && parts[1] == "test" && r.Method == http.MethodPost {
		// A connection test verifies the credential is present, decryptable
		// and shaped for its auth type. It deliberately makes NO network
		// call — the gateway never executes external requests; a full
		// round-trip test happens through an integration's own /test run.
		authType, _, secret, oerr := st.OpenCredential(ctx, appID, id)
		if oerr != nil {
			jsonOK(w, map[string]any{"ok": false, "error": "credential cannot be opened (missing key or corrupt payload)"})
			return
		}
		if authType != "none" && len(secret) == 0 {
			jsonOK(w, map[string]any{"ok": false, "error": "no credential stored"})
			return
		}
		var doc map[string]any
		if len(secret) > 0 && json.Unmarshal(secret, &doc) != nil {
			jsonOK(w, map[string]any{"ok": false, "error": "credential payload is not a JSON object"})
			return
		}
		need := map[string][]string{
			"api_key": {"value"}, "bearer": {"token"}, "basic": {"username", "password"},
			"oauth2_client_credentials": {"client_id", "client_secret", "token_url"},
			// The client secret is set by the developer; the tokens arrive
			// through the consent round trip (Connect).
			integration.AuthTypeOAuthCode: {"client_secret", "access_token"},
			integration.AuthTypeSSHKey:    {"username", "private_key"},
		}
		for _, k := range need[authType] {
			if k == "token_url" {
				continue // lives in public meta
			}
			if v, ok := doc[k].(string); !ok || v == "" {
				if k == "access_token" {
					jsonOK(w, map[string]any{"ok": false, "error": integration.ErrOAuthNotConnected.Error()})
					return
				}
				jsonOK(w, map[string]any{"ok": false, "error": fmt.Sprintf("credential is missing %q", k)})
				return
			}
		}
		if authType == integration.AuthTypeSSHKey {
			pass, _ := doc["passphrase"].(string)
			key, _ := doc["private_key"].(string)
			if _, kerr := integration.ParseSSHPrivateKey(key, pass); kerr != nil {
				jsonOK(w, map[string]any{"ok": false, "error": kerr.Error()})
				return
			}
		}
		jsonOK(w, map[string]any{"ok": true})
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Name     string          `json:"name"`
			AuthType string          `json:"auth_type"`
			Meta     json.RawMessage `json:"meta"`
			// Secret: absent=Keep, null=Remove, object=Replace.
			Secret *json.RawMessage `json:"secret,omitempty"`
		}
		raw, _ := readAll(r)
		if err := json.Unmarshal(raw, &body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		var secret []byte // nil = keep
		if hasKey(raw, "secret") {
			if body.Secret == nil || string(*body.Secret) == "null" {
				secret = []byte{} // remove
			} else {
				secret = []byte(*body.Secret)
			}
		}
		conn, uerr := st.UpdateConnection(ctx, appID, id, body.Name, body.AuthType, body.Meta, secret)
		if uerr != nil {
			code := http.StatusBadRequest
			if errors.Is(uerr, pgx.ErrNoRows) {
				code = http.StatusNotFound
			}
			jsonErr(w, uerr, code)
			return
		}
		h.auditIntegrationEvent(r, appID, id, auditlog.EventIntegrationUpdated, map[string]string{"kind": "connection"})
		jsonOK(w, conn)
	case http.MethodDelete:
		if derr := st.DeleteConnection(ctx, appID, id); derr != nil {
			code := http.StatusBadRequest
			if errors.Is(derr, pgx.ErrNoRows) {
				code = http.StatusNotFound
			}
			jsonErr(w, derr, code)
			return
		}
		h.auditIntegrationEvent(r, appID, id, auditlog.EventIntegrationDeleted, map[string]string{"kind": "connection"})
		jsonOK(w, map[string]string{"status": "deleted"})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

func readAll(r *http.Request) ([]byte, error) {
	defer r.Body.Close() //nolint:errcheck
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for {
		n, err := r.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			if len(buf) > 1<<20 {
				return nil, fmt.Errorf("body too large")
			}
			return buf, nil
		}
		if len(buf) > 1<<20 {
			return nil, fmt.Errorf("body too large")
		}
	}
}

func hasKey(raw []byte, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

// restAPIListRuns serves GET {id}/runs for rest_api integrations with the
// full extended run shape.
func (h *handler) restAPIListRuns(w http.ResponseWriter, r *http.Request, id string) {
	runs, err := h.intStore(r.Context()).ListRuns(r.Context(), id, 50)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, runs)
}

// restAPIRunEnqueue is the rest_api branch of POST /api/integrations/{id}/run:
// 202 + queued run instead of synchronous execution. Business users reach it
// only through a role-granted dashboard integration_button; the shared access
// check in integrationRun already ran.
func (h *handler) restAPIRunEnqueue(w http.ResponseWriter, r *http.Request, id string) {
	var modelID string
	if err := h.db.QueryRow(r.Context(), `SELECT model_id::text FROM model.integration_def WHERE id=$1::uuid`, id).Scan(&modelID); err != nil {
		jsonErr(w, fmt.Errorf("integration not found"), http.StatusNotFound)
		return
	}
	h.restAPIEnqueue(w, r, modelID, id, "manual", false)
}

// ── OAuth 2.0 authorization code ──────────────────────────────────────────────
//
// POST /api/developer/integration-connections/{id}/oauth/start answers the
// provider URL the console opens; the provider sends the browser back to
// GET /api/integrations/oauth/callback (public: the person arrives with
// nothing but the state), which exchanges the code and returns them to the
// console. POST …/oauth/disconnect forgets the tokens.

// oauthRedirectURI is the gateway's public callback, from the deployment's
// own origin (CONSOLE_URL), else the request's — a dev stack.
func (h *handler) oauthRedirectURI(r *http.Request) string {
	base := strings.TrimSuffix(h.publicURL, "/")
	if base == "" {
		scheme := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	return base + "/api/integrations/oauth/callback"
}

func (h *handler) integrationConnectionOAuth(w http.ResponseWriter, r *http.Request, appID, id, action string) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	st := h.intStore(ctx)
	switch action {
	case "start":
		var body struct {
			ReturnTo string `json:"return_to"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// return_to is a console path, never a foreign URL: browsers read
		// "/\host" as "//host".
		if !strings.HasPrefix(body.ReturnTo, "/") || strings.HasPrefix(body.ReturnTo, "//") || strings.ContainsAny(body.ReturnTo, "\\\r\n") {
			body.ReturnTo = "/"
		}
		authURL, err := st.StartOAuth(ctx, appID, id, act.UserID, h.oauthRedirectURI(r), body.ReturnTo, h.integrationAllowInsecure())
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		jsonOK(w, map[string]string{"authorization_url": authURL, "redirect_uri": h.oauthRedirectURI(r)})
	case "disconnect":
		if err := st.DisconnectOAuth(ctx, appID, id); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		h.auditIntegrationEvent(r, appID, id, auditlog.EventIntegrationUpdated, map[string]string{"kind": "connection", "oauth": "disconnected"})
		conn, err := st.GetConnection(ctx, appID, id)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, conn)
	default:
		jsonErr(w, fmt.Errorf("not found"), http.StatusNotFound)
	}
}

// integrationOAuthCallback is where the provider sends the browser. It
// finishes the exchange and returns the person to the console with the
// outcome in the query, never with the tokens.
func (h *handler) integrationOAuthCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	console := strings.TrimSuffix(h.publicURL, "/")
	back := func(returnTo, status, msg string) {
		u := console + returnTo
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "oauth=" + url.QueryEscape(status)
		if msg != "" {
			u += "&oauth_error=" + url.QueryEscape(msg)
		}
		http.Redirect(w, r, u, http.StatusFound)
	}
	if state == "" {
		back("/", "error", "missing state")
		return
	}
	if e := q.Get("error"); e != "" {
		// The provider refused (or the person did). The state is still
		// consumed so it cannot be replayed.
		res, _ := h.intStore(ctx).CompleteOAuth(ctx, nil, state, "", "", "", h.integrationAllowInsecure())
		back(orRoot(res.ReturnTo), "error", strings.TrimSpace(e+" "+q.Get("error_description")))
		return
	}
	connectedBy := ""
	if a, err := h.resolveActor(ctx, r); err == nil {
		connectedBy = a.Email
	}
	// The exchange leaves the process through the same pinned-dial client
	// as connector traffic: the token endpoint is a destination like any.
	client := integration.NewSafeClient(&integration.Limits{}, h.integrationAllowInsecure())
	res, err := h.intStore(ctx).CompleteOAuth(ctx, client, state, code, h.oauthRedirectURI(r), connectedBy, h.integrationAllowInsecure())
	if err != nil {
		back(orRoot(res.ReturnTo), "error", err.Error())
		return
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventIntegrationUpdated,
		ActorRole:     "oauth_callback",
		ApplicationID: res.ApplicationID, ResourceType: "integration_connection", ResourceID: res.ConnectionID,
		Metadata: map[string]string{"kind": "connection", "oauth": "connected", "connected_by": connectedBy},
	})
	back(orRoot(res.ReturnTo), "connected", "")
}

func orRoot(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// myIntegrationRun serves GET /api/integration-runs/{runId}: the outcome of
// a run the caller started — a dashboard Integration button's REST API or
// model-link run, which the worker runs after the click (O109). Whoever
// started it reads its status, the values written and skipped, and the
// error; the full run, with its requests, stays the developer's
// (/api/developer/integration-runs/{runId}).
func (h *handler) myIntegrationRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	run, err := h.intStore(ctx).GetRun(ctx, r.PathValue("runId"))
	if err != nil || run.RunBy == "" || run.RunBy != act.UserID {
		jsonErr(w, fmt.Errorf("run not found"), http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]any{
		"id": run.ID, "status": run.Status, "finished": run.Status != "queued" && run.Status != "running",
		"records_written": run.RecordsWritten, "records_skipped": run.RecordsSkipped,
		"message": run.Message, "error_code": run.ErrorCode,
	})
}
