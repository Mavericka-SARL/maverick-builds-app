package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// The console's routes for the optional services (services.go).

// servicesStatus is GET /api/services/status: whether each optional service
// is installed and running. Anyone signed in may ask: a widget says so when
// its service is stopped, instead of waiting in silence.
func (h *handler) servicesStatus(w http.ResponseWriter, r *http.Request) {
	if _, err := h.resolveActor(r.Context(), r); err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	out := map[string]ServiceStatus{}
	for _, svc := range []string{services.Forecasting, services.Advisor} {
		out[svc] = h.services.statusOrNone(r, svc)
	}
	jsonOK(w, out)
}

// forecastKinds are the jobs a developer may start here.
var forecastKinds = map[string]bool{
	// probe reads the series a spec names and answers what it found: the
	// connection's check, and the Forecasting Engine's first job.
	"probe": true,
	// forecast is services.ForecastInput (FCT-02).
	"forecast": true,
}

// idempotencyKey is the Idempotency-Key header's value, checked.
var idempotencyKeyRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)

type forecastJobReq struct {
	ModelID    string          `json:"model_id"`
	RevisionID string          `json:"revision_id"`
	Kind       string          `json:"kind"`
	Input      json.RawMessage `json:"input"`
}

// forecastJobAnswer is a job with its service's state, so a job that waits
// says why.
type forecastJobAnswer struct {
	*services.Job
	Service ServiceStatus `json:"service_status"`
}

// forecastJobs is GET (?model_id=) and POST /api/forecasting/jobs: a model's
// latest forecasting jobs, and a new one, for the model's developers.
func (h *handler) forecastJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		modelID := r.URL.Query().Get("model_id")
		if !h.developsModel(w, r, a, modelID) {
			return
		}
		jobs, err := services.NewStore(h.db.For(ctx)).List(ctx, modelID, 50)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if jobs == nil {
			jobs = []*services.Job{}
		}
		jsonOK(w, map[string]any{"jobs": jobs})
		return
	}
	var req forecastJobReq
	if err := h.decodeKnownFields(r, &req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	if !forecastKinds[req.Kind] {
		jsonErr(w, fmt.Errorf("kind is one of: forecast, probe"), http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !idempotencyKeyRe.MatchString(key) {
		jsonErr(w, errors.New("Idempotency-Key is 1 to 200 letters, digits and . _ : -"), http.StatusBadRequest)
		return
	}
	if !h.developsModel(w, r, a, req.ModelID) {
		return
	}
	if req.RevisionID != "" {
		var ok bool
		if err := h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.revision WHERE id = $1::uuid AND model_id = $2::uuid)`,
			req.RevisionID, req.ModelID).Scan(&ok); err != nil || !ok {
			jsonErr(w, errors.New("the revision is not one of this model's"), http.StatusBadRequest)
			return
		}
	}
	if len(req.Input) > 256<<10 {
		jsonErr(w, errors.New("input is at most 256 KB"), http.StatusRequestEntityTooLarge)
		return
	}
	if req.Kind == "forecast" {
		in, err := h.checkForecastInput(r.Context(), req.ModelID, req.Input)
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		// What is stored is what was checked, in its own spelling.
		if req.Input, err = json.Marshal(in); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	appID, err := h.appIDFromModelID(ctx, req.ModelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if h.services == nil {
		jsonErr(w, errors.New(serviceNames[services.Forecasting]+" is not installed on this platform. Nothing was started."), http.StatusServiceUnavailable)
		return
	}
	job, err := h.services.Enqueue(ctx, a, services.NewJob{Service: services.Forecasting, Kind: req.Kind,
		ApplicationID: appID, ModelID: req.ModelID, RevisionID: req.RevisionID, TriggerType: "api", Input: req.Input,
		IdempotencyKey: key}, false)
	var unavailable errServiceUnavailable
	switch {
	case errors.As(err, &unavailable):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": unavailable.Error(), "code": "service_" + unavailable.st.State,
			"service_status": unavailable.st})
		return
	case err != nil:
		writeStatusErr(w, err)
		return
	}
	status := http.StatusCreated
	if job.Reused {
		status = http.StatusOK // asked before with the same key: the same job
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(forecastJobAnswer{Job: job, Service: h.services.Status(ctx, services.Forecasting)})
}

// checkForecastInput checks a forecast's input against the model: the grid
// is the model's, the target and the features are metrics of that grid, and
// the methods are in the running engine's library. The values themselves
// are the engine's to check, as the person, when it reads them.
func (h *handler) checkForecastInput(ctx context.Context, modelID string, raw json.RawMessage) (*services.ForecastInput, error) {
	in, err := services.ParseForecastInput(raw)
	if err != nil {
		return nil, &statusError{status: http.StatusBadRequest, msg: err.Error()}
	}
	ids := append([]string{in.Target.GridID}, in.MetricIDs()...)
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil {
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("%q is not an id", id)}
		}
	}
	var gridModel string
	err = h.db.QueryRow(ctx, `SELECT model_id::text FROM model.grid_def WHERE id = $1::uuid`, in.Target.GridID).Scan(&gridModel)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && gridModel != modelID) {
		return nil, &statusError{status: http.StatusBadRequest, msg: "target.grid_id is not a grid of this model"}
	}
	if err != nil {
		return nil, err
	}
	var missing []string
	if err := h.db.QueryRow(ctx, `
		SELECT COALESCE(array_agg(m), '{}') FROM unnest($2::uuid[]) m
		WHERE NOT EXISTS (SELECT 1 FROM model.grid_metric gm WHERE gm.grid_id = $1::uuid AND gm.metric_id = m)`,
		in.Target.GridID, in.MetricIDs()).Scan(&missing); err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("not a metric of the target's grid: %s", strings.Join(missing, ", "))}
	}
	if h.services != nil {
		if err := h.checkTenantMethods(ctx, h.customerOfModel(ctx, modelID), in.Methods); err != nil {
			return nil, err
		}
		if cat, ok := h.services.catalogue(ctx, services.Forecasting, modelID); ok {
			if err := in.CheckMethods(cat); err != nil {
				return nil, &statusError{status: http.StatusBadRequest, msg: err.Error()}
			}
		}
	}
	if err := h.checkForecastMethodSettings(ctx, modelID, in); err != nil {
		return nil, err
	}
	if err := h.applyMetricBlankRules(ctx, modelID, in); err != nil {
		return nil, err
	}
	return in, nil
}

// forecastLibrary is GET /api/forecasting/library?model_id=: the running
// engine's methods and reconciliations, each with the model's setting of
// it (LIB-02), for the model's developers.
func (h *handler) forecastLibrary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	modelID := r.URL.Query().Get("model_id")
	if !h.developsModel(w, r, a, modelID) {
		return
	}
	settings, err := services.MethodSettings(ctx, h.db.For(ctx), modelID, services.Forecasting)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	changes, err := h.methodSettingChanges(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	st := h.services.statusOrNone(r, services.Forecasting)
	out := map[string]any{"service_status": st, "methods": []any{}, "reconciliation": []any{}, "optimisation": []any{}, "accuracy": []any{},
		"settings": settings, "changes": changes}
	if h.services != nil {
		cats, err := h.services.presence.Catalogues(ctx, services.Forecasting)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if len(cats) > 0 {
			var cat struct {
				Engine         json.RawMessage  `json:"engine"`
				Methods        []map[string]any `json:"methods"`
				Reconciliation []map[string]any `json:"reconciliation"`
				Optimisation   []map[string]any `json:"optimisation"`
				Accuracy       []map[string]any `json:"accuracy"`
			}
			lib := h.withRemote(ctx, modelID, services.Merged(cats))
			if err := json.Unmarshal(lib, &cat); err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			with := func(entries []map[string]any) []map[string]any {
				for _, e := range entries {
					id, _ := e["id"].(string)
					// A remote method is off until a developer of the model turns it on.
					setting := services.MethodSetting{MethodID: id, Enabled: !strings.HasPrefix(id, services.RemotePrefix)}
					if s, ok := settings[id]; ok {
						setting = s
					}
					e["setting"] = setting
					e["usable"] = services.CheckMethodSettings([]string{id}, "", settings, services.NewRunningCatalogueSet(lib)) == nil
				}
				return entries
			}
			out["engine"] = cat.Engine
			out["methods"] = with(cat.Methods)
			out["reconciliation"] = with(cat.Reconciliation)
			out["optimisation"] = with(cat.Optimisation)
			// The accuracy figures the backtest scores, as the engine names them.
			if cat.Accuracy != nil {
				out["accuracy"] = cat.Accuracy
			}
			out["engine_versions"] = len(cats)
		}
	}
	jsonOK(w, out)
}

var methodIDRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,60}$`)

// forecastLibrarySet is PUT /api/forecasting/library/{methodId}?model_id=:
// turn a method on or off for the model, or pin it to a version.
func (h *handler) forecastLibrarySet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	modelID := r.URL.Query().Get("model_id")
	if !h.developsModel(w, r, a, modelID) {
		return
	}
	methodID := r.PathValue("methodId")
	if !methodIDRe.MatchString(methodID) {
		jsonErr(w, errors.New("not an algorithm id"), http.StatusBadRequest)
		return
	}
	var body struct {
		Enabled       *bool  `json:"enabled"`
		PinnedVersion string `json:"pinned_version"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Enabled == nil {
		jsonErr(w, errors.New("the body is {enabled, pinned_version}"), http.StatusBadRequest)
		return
	}
	now, err := h.setForecastMethod(ctx, a, modelID, methodID, *body.Enabled, body.PinnedVersion, false)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	jsonOK(w, now)
}

// setForecastMethod turns an algorithm on or off in a model, or pins its
// version, as the Library page does: kept with the model, whichever
// revision is live (owner, 2026-12-23), and its change logged with by whom
// and the revision live then. With checkOnly it only checks it (an AI
// Developer plan's check).
func (h *handler) setForecastMethod(ctx context.Context, a *actor, modelID, methodID string, enabled bool, pinned string, checkOnly bool) (services.MethodSetting, error) {
	bad := func(err error) error { return &statusError{status: http.StatusBadRequest, msg: err.Error()} }
	if !methodIDRe.MatchString(methodID) {
		return services.MethodSetting{}, bad(errors.New("not an algorithm id"))
	}
	if len(pinned) > 200 {
		return services.MethodSetting{}, bad(errors.New("pinned_version is at most 200 characters"))
	}
	if h.services != nil {
		if cats, err := h.services.presence.Catalogues(ctx, services.Forecasting); err == nil && len(cats) > 0 {
			if !services.NewRunningCatalogueSet(h.withRemote(ctx, modelID, services.Merged(cats))).Has(methodID) {
				return services.MethodSetting{}, bad(fmt.Errorf("%q is not offered on this server now", methodID))
			}
		}
	}
	if checkOnly {
		return services.MethodSetting{MethodID: methodID, Enabled: enabled, PinnedVersion: pinned}, nil
	}
	before, err := services.MethodSettings(ctx, h.db.For(ctx), modelID, services.Forecasting)
	if err != nil {
		return services.MethodSetting{}, err
	}
	if err := services.SetMethod(ctx, h.db.For(ctx), modelID, services.Forecasting, methodID, enabled, pinned, a.UserID); err != nil {
		return services.MethodSetting{}, err
	}
	settings, err := services.MethodSettings(ctx, h.db.For(ctx), modelID, services.Forecasting)
	if err != nil {
		return services.MethodSetting{}, err
	}
	was, ok := before[methodID]
	if !ok {
		was = services.MethodSetting{MethodID: methodID, Enabled: true}
	}
	now := settings[methodID]
	if was.Enabled != now.Enabled || was.PinnedVersion != now.PinnedVersion {
		var appID, live string
		_ = h.db.QueryRow(ctx, `SELECT application_id::text, COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`, modelID).Scan(&appID, &live)
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventForecastMethodChanged,
			ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","), ApplicationID: appID,
			ResourceType: "model", ResourceID: modelID, RevisionID: live,
			Metadata: map[string]string{"method": methodID,
				"enabled_before": strconv.FormatBool(was.Enabled), "enabled": strconv.FormatBool(now.Enabled),
				"pinned_before": was.PinnedVersion, "pinned": now.PinnedVersion},
		})
	}
	return now, nil
}

// forecastMethods is GET /api/forecasting/methods: the library of the
// Forecasting Engine's running workers (LIB-01). Workers of different
// versions (an upgrade under way) each give theirs.
func (h *handler) forecastMethods(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.resolveActor(ctx, r); err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	st := h.services.statusOrNone(r, services.Forecasting)
	out := map[string]any{"service_status": st, "catalogues": []services.RunningCatalogue{}}
	if h.services != nil && st.State == "running" {
		cats, err := h.services.presence.Catalogues(ctx, services.Forecasting)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if cats != nil {
			out["catalogues"] = cats
		}
	}
	jsonOK(w, out)
}

// developsModel answers 404 unless a builds modelID.
func (h *handler) developsModel(w http.ResponseWriter, r *http.Request, a *actor, modelID string) bool {
	if _, err := uuid.Parse(modelID); err != nil {
		jsonErr(w, errors.New("model_id is required"), http.StatusBadRequest)
		return false
	}
	ok, err := h.buildsModel(r.Context(), a, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return false
	}
	if !ok {
		jsonErr(w, errors.New("model not found"), http.StatusNotFound)
		return false
	}
	return true
}

// heldForecastJob loads the job in the path for one of its model's
// developers; nil once answered.
func (h *handler) heldForecastJob(w http.ResponseWriter, r *http.Request) *services.Job {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return nil
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, services.ErrNotFound, http.StatusNotFound)
		return nil
	}
	job, err := services.NewStore(h.db.For(ctx)).Get(ctx, id)
	if errors.Is(err, services.ErrNotFound) || (err == nil && job.Service != services.Forecasting) {
		jsonErr(w, services.ErrNotFound, http.StatusNotFound)
		return nil
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil
	}
	if ok, err := h.buildsModel(ctx, a, job.ModelID); err != nil || !ok {
		jsonErr(w, services.ErrNotFound, http.StatusNotFound)
		return nil
	}
	return job
}

// forecastJob is GET /api/forecasting/jobs/{id}.
func (h *handler) forecastJob(w http.ResponseWriter, r *http.Request) {
	job := h.heldForecastJob(w, r)
	if job == nil {
		return
	}
	jsonOK(w, forecastJobAnswer{Job: job, Service: h.services.statusOrNone(r, services.Forecasting)})
}

// forecastJobCancel is POST /api/forecasting/jobs/{id}/cancel: a waiting job
// stops at once, a running one when its worker next checks in.
func (h *handler) forecastJobCancel(w http.ResponseWriter, r *http.Request) {
	job := h.heldForecastJob(w, r)
	if job == nil {
		return
	}
	if services.Final(job.Status) {
		jsonErr(w, fmt.Errorf("the job has finished already (%s)", strings.ReplaceAll(job.Status, "_", " ")), http.StatusConflict)
		return
	}
	job, err := services.NewStore(h.db.For(r.Context())).Cancel(r.Context(), job.ID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if h.services != nil {
		h.services.followUpSoon(r.Context(), h.db.For(r.Context()), job) // a waiting job ends at once
	}
	jsonOK(w, forecastJobAnswer{Job: job, Service: h.services.statusOrNone(r, services.Forecasting)})
}

func (s *Services) statusOrNone(r *http.Request, service string) ServiceStatus {
	if s == nil {
		return ServiceStatus{Service: service, State: "not_installed", LastSeenSecondsAgo: -1,
			Message: serviceNames[service] + " is not installed on this platform."}
	}
	return s.Status(r.Context(), service)
}

// methodSettingChange is one change of a model's method settings, from the
// audit log.
type methodSettingChange struct {
	At           time.Time         `json:"at"`
	By           string            `json:"by"`
	RevisionID   string            `json:"revision_id,omitempty"`
	RevisionName string            `json:"revision_name,omitempty"`
	Change       map[string]string `json:"change"`
}

// methodSettingChanges are the latest changes of a model's method settings,
// newest first.
func (h *handler) methodSettingChanges(ctx context.Context, modelID string) ([]methodSettingChange, error) {
	rows, err := h.db.Query(ctx, `
		SELECT ae.occurred_at, COALESCE(u.display_name, u.email, 'someone'), COALESCE(ae.revision_id::text, ''),
		       COALESCE(rv.name, ''), ae.metadata
		FROM audit.audit_event ae
		LEFT JOIN identity.user u ON u.id = ae.actor_user_id
		LEFT JOIN model.revision rv ON rv.id = ae.revision_id
		WHERE ae.event_type = $1 AND ae.resource_type = 'model' AND ae.resource_id = $2
		ORDER BY ae.occurred_at DESC LIMIT 50`, string(auditlog.EventForecastMethodChanged), modelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []methodSettingChange{}
	for rows.Next() {
		var c methodSettingChange
		var meta []byte
		if err := rows.Scan(&c.At, &c.By, &c.RevisionID, &c.RevisionName, &meta); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(meta, &c.Change)
		out = append(out, c)
	}
	return out, rows.Err()
}
