package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/modeledit"
	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
	"github.com/mavericks-engine/mavericks/pkg/wake"
)

// Forecasts that run by themselves (docs/ADVISOR_FORECASTING_PLAN.md, stage
// 4; AUT-01, AUT-03). An automation rule that runs a forecast (G3), a
// workflow's "Run forecast" step (G4), a schedule, a dashboard button bound
// to such a rule and the developers' API all start the same job from the
// same settings, a forecast definition: the grid it reads, settings in the
// shape of a Forecast widget's (one metric, its filters, methods, horizon)
// and, optionally, the destination it saves into. A Forecast widget's own
// runs are the fifth caller.
//
// A forecast runs as a person, whose access rules apply to every read and
// to the save: the person whose action started it (pressing the button,
// importing, starting the workflow), or, when no person did (a schedule),
// the developer who saved the rule or workflow last.
//
// What happens once the job ends is its follow-up, kept on the job: save
// the result, move the workflow on, end the rule's run, start the rules
// waiting for a finished forecast. It is done at once when the job ends,
// and by a sweep for what a gateway that stopped left undone.

// forecastDef is a forecast an automation runs.
type forecastDef struct {
	GridID   string           `json:"grid_id"`
	Forecast json.RawMessage  `json:"forecast"`
	Save     *forecastDefSave `json:"save,omitempty"`

	cfg *modeledit.ForecastWidget
}

// forecastDefSave is where a definition's result is saved: one of its
// destinations, with each series' selected method's values or the
// reconciled ones.
type forecastDefSave struct {
	Destination int    `json:"destination"`
	Values      string `json:"values,omitempty"`
}

// parseForecastDef reads a definition and checks its shape.
func parseForecastDef(raw json.RawMessage) (*forecastDef, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("the forecast is not set up: choose the grid and what it forecasts")
	}
	var d forecastDef
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("the forecast's settings: %w", err)
	}
	if _, err := uuid.Parse(d.GridID); err != nil {
		return nil, errors.New("the forecast names the grid it reads (grid_id)")
	}
	cfg, err := modeledit.ParseForecastWidget(raw)
	if err != nil {
		return nil, err
	}
	d.cfg = cfg
	if len(cfg.MetricIDs) != 1 {
		return nil, errors.New("a forecast that runs by itself forecasts one metric")
	}
	if !cfg.AutoSelection && len(cfg.MethodIDs) != 1 {
		return nil, errors.New("choose one algorithm, or let the backtest choose for each series")
	}
	if d.Save != nil {
		if d.Save.Values == "" {
			d.Save.Values = "selected"
		}
		if d.Save.Values != "selected" && d.Save.Values != "reconciled" {
			return nil, errors.New("save the selected values or the reconciled ones")
		}
		if d.Save.Values == "reconciled" && cfg.Reconcile == "" {
			return nil, errors.New("only a reconciled forecast saves reconciled values")
		}
		if d.Save.Destination < 0 || d.Save.Destination >= len(cfg.Destinations) {
			return nil, errors.New("save into one of the forecast's destinations")
		}
	}
	return &d, nil
}

// runReq is what the definition runs: its defaults, as a person would
// choose them in a Forecast widget.
func (d *forecastDef) runReq() forecastRunReq {
	cfg := d.cfg
	req := forecastRunReq{MetricID: cfg.MetricIDs[0], Filters: cfg.DefaultFilters, HistoryFrom: cfg.HistoryFrom,
		Horizon: cfg.Horizon, Methods: cfg.MethodIDs, Selection: "fixed", Reconcile: cfg.Reconcile != ""}
	if cfg.AutoSelection {
		req.Selection = "auto"
	}
	for _, f := range cfg.Features {
		req.Features = append(req.Features, f.MetricID)
	}
	return req
}

// checkForecastDef checks a definition against the model, for a rule or a
// workflow of appID and revisionID ("" a revision-global one): the grid is
// the application's and the revision's, and the settings fit the grid as a
// Forecast widget's must. It returns the grid's model and revision.
func (h *handler) checkForecastDef(ctx context.Context, appID, revisionID string, raw json.RawMessage) (*forecastDef, *forecastWidget, error) {
	bad := func(err error) error { return &statusError{status: http.StatusBadRequest, msg: err.Error()} }
	d, err := parseForecastDef(raw)
	if err != nil {
		return nil, nil, bad(err)
	}
	fw := &forecastWidget{GridID: d.GridID, Config: d.cfg}
	err = h.db.QueryRow(ctx, `
		SELECT g.model_id::text, COALESCE(g.revision_id::text, ''), m.application_id::text
		FROM model.grid_def g JOIN core.model m ON m.id = g.model_id WHERE g.id = $1::uuid`, d.GridID).
		Scan(&fw.ModelID, &fw.RevisionID, &fw.AppID)
	if err != nil || fw.AppID != appID {
		return nil, nil, bad(errors.New("the forecast's grid is not one of this application's"))
	}
	if revisionID != "" && fw.RevisionID != revisionID {
		return nil, nil, bad(errors.New("the forecast's grid is another revision's"))
	}
	if err := h.checkForecastWidget(ctx, d.GridID, raw); err != nil {
		return nil, nil, bad(err)
	}
	return d, fw, nil
}

// forecastRuleRefusal says why a rule fired by trigger cannot run a
// forecast: one fired by a finished forecast would feed itself (it starts
// a workflow instead, a review say).
func forecastRuleRefusal(trigger string) string {
	switch trigger {
	case "forecast_finished":
		return "a rule fired by a finished forecast starts a workflow, not another forecast or an optimisation"
	case "optimisation_finished":
		return "a rule fired by a finished optimisation starts a workflow, not another optimisation or a forecast"
	}
	return ""
}

// checkWorkflowForecastSteps checks the settings of a workflow's "Run
// forecast" steps against the model, for its Validate and Publish.
func (h *handler) checkWorkflowForecastSteps(ctx context.Context, def *workflow.WorkflowDefFull) []string {
	var steps []struct {
		Name         string          `json:"name"`
		Type         string          `json:"type"`
		Forecast     json.RawMessage `json:"forecast"`
		Optimisation json.RawMessage `json:"optimisation"`
	}
	if json.Unmarshal(def.Steps, &steps) != nil {
		return nil
	}
	var errs []string
	var revisionID string
	_ = h.db.QueryRow(ctx, `SELECT COALESCE(revision_id::text, '') FROM workflow.workflow_def WHERE id = $1::uuid`, def.ID).Scan(&revisionID)
	for _, s := range steps {
		if s.Type == "optimise" && len(s.Optimisation) > 0 && string(s.Optimisation) != "null" && string(s.Optimisation) != "{}" {
			if revisionID == "" {
				errs = append(errs, fmt.Sprintf("Optimisation step %q: a workflow of no revision cannot optimise; make it in a model's revision", s.Name))
			} else if _, _, err := h.checkOptimisationDef(ctx, def.ApplicationID, revisionID, s.Optimisation); err != nil {
				errs = append(errs, fmt.Sprintf("Optimisation step %q: %s", s.Name, err.Error()))
			}
			continue
		}
		if s.Type != "forecast" || len(s.Forecast) == 0 || string(s.Forecast) == "null" || string(s.Forecast) == "{}" {
			continue
		}
		if revisionID == "" {
			errs = append(errs, fmt.Sprintf("Forecast step %q: a workflow of no revision cannot forecast; make it in a model's revision", s.Name))
			continue
		}
		if _, _, err := h.checkForecastDef(ctx, def.ApplicationID, revisionID, s.Forecast); err != nil {
			errs = append(errs, fmt.Sprintf("Forecast step %q: %s", s.Name, err.Error()))
		}
	}
	return errs
}

// ── starting ────────────────────────────────────────────────────────────────

// forecastFollowUp is what the gateway does once an automation's forecast
// ends, kept on its job.
type forecastFollowUp struct {
	// Caller: schedule, event, manual (a button, Run now), workflow or api.
	Caller string `json:"caller"`
	GridID string `json:"grid_id"`
	// SavePlan: an optimisation's; its plan is saved into the decisions'
	// cells when it ends with one (optimal, or feasible at the time limit).
	SavePlan bool `json:"save_plan,omitempty"`
	// Save: where the result goes; none, it is only kept on the run.
	Save       *forecastFollowUpSave `json:"save,omitempty"`
	RuleID     string                `json:"rule_id,omitempty"`
	RuleName   string                `json:"rule_name,omitempty"`
	InstanceID string                `json:"instance_id,omitempty"`
	StepDefID  string                `json:"step_def_id,omitempty"`
	StepName   string                `json:"step_name,omitempty"`
	TestRun    bool                  `json:"test_run,omitempty"`
	// FromForecast: its end starts no forecast_finished rules.
	FromForecast bool `json:"from_forecast,omitempty"`
	// RunAs: the person it runs as; RunAsReason "started" (their action
	// started it) or "saved" (no person did: the developer who saved it).
	RunAs       string `json:"run_as"`
	RunAsReason string `json:"run_as_reason"`
}

type forecastFollowUpSave struct {
	Destination modeledit.ForecastDestination `json:"destination"`
	Values      string                        `json:"values"`
	// Accuracy are the figures saved with it (D20).
	Accuracy []modeledit.ForecastAccuracyDest `json:"accuracy,omitempty"`
}

// automatedCallers are the callers whose jobs wait for a stopped engine
// and do not count against one person's limit of open jobs: no one waits
// at a screen for them, and a schedule's many rules run as one developer.
var automatedCallers = map[string]bool{"schedule": true, "event": true, "workflow": true, "investigation": true}

// scopeFor routes ctx to pool's database: a background caller (the
// scheduler, an import's events) has the pool, not the request's scope.
func (h *handler) scopeFor(ctx context.Context, pool *pgxpool.Pool) context.Context {
	if s, ok := tenantdb.ScopeFrom(ctx); ok && s.Pool == pool {
		return ctx
	}
	if pool == nil || pool == h.db.Control() {
		return ctx
	}
	var customerID string
	_ = pool.QueryRow(ctx, `SELECT id::text FROM core.customer LIMIT 1`).Scan(&customerID)
	return tenantdb.WithScope(ctx, tenantdb.Scope{CustomerID: customerID, Pool: pool})
}

// automationPerson is whom an automation's forecast runs as: startedBy when
// a person of this workspace, otherwise savedBy, the developer who saved the
// rule or workflow last.
func (h *handler) automationPerson(ctx context.Context, startedBy, savedBy string) (*actor, string, error) {
	person := func(id string) *actor {
		if _, err := uuid.Parse(id); err != nil {
			return nil
		}
		var sub string
		if h.db.QueryRow(ctx, `SELECT COALESCE(keycloak_sub, '') FROM identity.user
			WHERE id = $1::uuid AND NOT stand_in AND disabled_at IS NULL`, id).Scan(&sub) != nil || sub == "" || sub == "system-scheduler" {
			return nil
		}
		a, err := h.actorByKeycloakSub(ctx, sub)
		if err != nil {
			return nil
		}
		return a
	}
	if a := person(startedBy); a != nil {
		return a, "started", nil
	}
	if a := person(savedBy); a != nil {
		return a, "saved", nil
	}
	return nil, "", errors.New("no person to run the forecast as: no one started it, and the developer who saved it last is not an active person of this workspace now; save it again")
}

// startAutomatedForecast is the workflow package's ForecastStarter: a rule's
// or a workflow step's forecast, in pool's database.
func (h *handler) startAutomatedForecast(ctx context.Context, pool *pgxpool.Pool, req workflow.ForecastStart) (string, error) {
	ctx = h.scopeFor(ctx, pool)
	if req.Kind == "optimise" {
		return h.startAutomatedOptimisation(ctx, req)
	}
	d, fw, err := h.checkForecastDef(ctx, req.ApplicationID, req.RevisionID, req.Forecast)
	if err != nil {
		return "", err
	}
	a, why, err := h.automationPerson(ctx, req.CausedBy, req.SavedBy)
	if err != nil {
		return "", err
	}
	fu := forecastFollowUp{Caller: req.Caller, RuleID: req.RuleID, RuleName: req.RuleName, InstanceID: req.InstanceID,
		StepDefID: req.StepDefID, StepName: req.StepName, TestRun: req.TestRun, FromForecast: req.FromForecast,
		RunAs: a.UserID, RunAsReason: why}
	job, err := h.startForecastDef(ctx, a, fw, d, fu, req.IdempotencyKey)
	if err != nil {
		return "", err
	}
	return job.ID, nil
}

// lastKnownLibraryKey marks a context whose forecast may wait for a stopped
// engine: its methods are checked against the library seen last.
type lastKnownLibraryKey struct{}

func lastKnownLibrary(ctx context.Context) bool {
	v, _ := ctx.Value(lastKnownLibraryKey{}).(bool)
	return v
}

// startForecastDef stores the job of a definition as a, with its follow-up.
// A person waiting for it is told at once when the engine is stopped; an
// automation's forecast waits for it.
func (h *handler) startForecastDef(ctx context.Context, a *actor, fw *forecastWidget, d *forecastDef, fu forecastFollowUp, key string) (*services.Job, error) {
	if h.services == nil || !h.services.Installed(services.Forecasting) {
		return nil, &statusError{status: http.StatusServiceUnavailable, msg: serviceNames[services.Forecasting] + " is not installed on this platform. Nothing was started."}
	}
	queue := automatedCallers[fu.Caller]
	if st := h.services.Status(ctx, services.Forecasting); st.State != "running" {
		if !queue {
			return nil, errServiceUnavailable{st: st}
		}
		ctx = context.WithValue(ctx, lastKnownLibraryKey{}, true)
	}
	in, err := h.forecastInputFor(ctx, a, fw, d.runReq())
	if err != nil {
		return nil, err
	}
	if err := h.checkForecastMethodSettings(ctx, fw.ModelID, in); err != nil {
		return nil, err
	}
	if err := h.applyMetricBlankRules(ctx, fw.ModelID, in); err != nil {
		return nil, err
	}
	fu.GridID = d.GridID
	if d.Save != nil {
		fu.Save = &forecastFollowUpSave{Destination: d.cfg.Destinations[d.Save.Destination], Values: d.Save.Values, Accuracy: d.cfg.Accuracy}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	follow, err := json.Marshal(fu)
	if err != nil {
		return nil, err
	}
	return h.services.Enqueue(ctx, a, services.NewJob{Service: services.Forecasting, Kind: "forecast",
		ApplicationID: fw.AppID, ModelID: fw.ModelID, RevisionID: fw.RevisionID, TriggerType: fu.Caller, Input: raw,
		IdempotencyKey: key, FollowUp: follow}, queue)
}

// ── the developers' API ─────────────────────────────────────────────────────

// forecastRuns is POST /api/forecasting/runs: a forecast definition run now
// as the developer, saved when it ends if it says where. The same
// definition gives the same job as a rule, a schedule, a workflow step or a
// dashboard button would.
func (h *handler) forecastRuns(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, fmt.Errorf("unauthorized"), http.StatusUnauthorized)
		return
	}
	raw, err := readLimited(r, 256<<10)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	d, err := parseForecastDef(raw)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	var modelID, appID string
	if err := h.db.QueryRow(ctx, `SELECT g.model_id::text, m.application_id::text FROM model.grid_def g
		JOIN core.model m ON m.id = g.model_id WHERE g.id = $1::uuid`, d.GridID).Scan(&modelID, &appID); err != nil {
		jsonErr(w, errors.New("grid not found"), http.StatusNotFound)
		return
	}
	if !h.developsModel(w, r, a, modelID) {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !idempotencyKeyRe.MatchString(key) {
		jsonErr(w, errors.New("Idempotency-Key is 1 to 200 letters, digits and . _ : -"), http.StatusBadRequest)
		return
	}
	d, fw, err := h.checkForecastDef(ctx, appID, "", raw)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	job, err := h.startForecastDef(ctx, a, fw, d, forecastFollowUp{Caller: "api", RunAs: a.UserID, RunAsReason: "started"}, key)
	h.answerEnqueued(w, r, job, err)
}

// readLimited reads a request body of at most limit bytes.
func readLimited(r *http.Request, limit int64) (json.RawMessage, error) {
	var buf bytes.Buffer
	n, err := buf.ReadFrom(http.MaxBytesReader(nil, r.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("the body is at most %d KB", limit>>10)
	}
	if n == 0 {
		return nil, errors.New("the body is the forecast's settings")
	}
	return buf.Bytes(), nil
}

// ── follow-ups ──────────────────────────────────────────────────────────────

// followUpInterval is how often each database's follow-ups are swept.
const followUpInterval = 15 * time.Second

// RunFollowUps sweeps pool's database every followUpInterval: the
// follow-ups of jobs that ended without one being done (the gateway stopped,
// or the job ended on a path that does not do it at once), and the "Run
// forecast" steps whose forecast has not started (reached inside a
// transaction). customerID is the database's tenant ("" the shared one).
func (s *Services) RunFollowUps(ctx context.Context, pool *pgxpool.Pool, customerID string, log zerolog.Logger, gate wake.Gate) {
	if s == nil {
		return
	}
	wake.Loop(ctx, wake.OrTimer(gate), followUpInterval, func(ctx context.Context) bool {
		if s.h == nil {
			return false
		}
		ctx = s.h.scopeFor(ctx, pool)
		n := s.followUpsIn(ctx, pool)
		n += workflow.NewStore(pool).WithLogger(log).StartWaitingForecastSteps(ctx)
		return n > 0
	})
}

// followUpsIn does the follow-ups waiting in pool's database.
func (s *Services) followUpsIn(ctx context.Context, pool *pgxpool.Pool) int {
	ids, err := services.NewStore(pool).EndedWithFollowUp(ctx, 50)
	if err != nil {
		return 0
	}
	for _, id := range ids {
		s.h.runFollowUp(ctx, pool, id)
	}
	return len(ids)
}

// followUpSoon does a job's follow-up now, in the background, when it has
// one: a job that just ended.
func (s *Services) followUpSoon(ctx context.Context, pool *pgxpool.Pool, job *services.Job) {
	if job == nil || job.FollowUpState != "pending" || s.h == nil {
		return
	}
	go s.h.runFollowUp(context.WithoutCancel(ctx), pool, job.ID)
}

// runFollowUp does an ended job's follow-up, once: whoever takes it does it.
func (h *handler) runFollowUp(ctx context.Context, pool *pgxpool.Pool, jobID string) {
	ctx = h.scopeFor(ctx, pool)
	store := services.NewStore(pool)
	job, ok, err := store.TakeFollowUp(ctx, jobID)
	if err != nil || !ok {
		return
	}
	var fu forecastFollowUp
	if err := json.Unmarshal(job.FollowUp, &fu); err != nil {
		_ = store.EndFollowUp(ctx, job.ID, false, "the follow-up could not be read")
		return
	}
	optimise := job.Kind == "optimise"
	what := map[bool]string{false: "forecast", true: "optimisation"}[optimise]
	var done bool
	var note string
	var saved int
	if optimise {
		done, note, saved = h.optimisationOutcome(ctx, job, fu)
	} else {
		done, note, saved = h.forecastOutcome(ctx, job, fu)
	}
	ws := workflow.NewStore(pool).WithLogger(h.log)
	if fu.InstanceID != "" {
		if err := ws.FinishForecastStep(ctx, fu.InstanceID, fu.StepDefID, job.ID, done, note); err != nil {
			h.log.Error().Err(err).Str("job", job.ID).Msg("a forecast step could not go on")
		}
	}
	why := ""
	if !done {
		why = note
	}
	if err := ws.FinishForecastExecution(ctx, job.ID, done, why); err != nil {
		h.log.Error().Err(err).Str("job", job.ID).Msg("a forecast rule's run could not end")
	}
	if !fu.FromForecast && job.Status != services.StatusCancelled {
		payload := map[string]string{what + "_job": job.ID, "status": job.Status, "grid_id": fu.GridID,
			"caller": fu.Caller, "saved_values": strconv.Itoa(saved), "message": note}
		ws.DispatchEventRules(ctx, job.ApplicationID, job.RevisionID, what+"_finished", fu.GridID, job.RequestedBy, payload)
	}
	if !done && fu.InstanceID == "" && fu.Caller != "api" {
		// A rule's forecast that failed tells the person it ran as (the
		// one who pressed its button, or the developer a schedule's runs
		// as); a workflow's tells its starter (FinishForecastStep).
		subject := "The " + what
		if fu.RuleName != "" {
			subject = fmt.Sprintf("The %s of %q", what, fu.RuleName)
		}
		vars := map[string]string{"subject": fmt.Sprintf("A%s %s was not saved", map[bool]string{false: "", true: "n"}[optimise], what), "message": subject + ": " + note}
		if _, err := notification.NewStoreOn(pool).Notify(ctx, job.RequestedBy, "workflow_step_notification", vars, "automation_rule", fu.RuleID); err != nil {
			h.log.Warn().Err(err).Str("job", job.ID).Str("kind", job.Kind).Msg("a failed automation job's person could not be told")
		}
	}
	if err := store.EndFollowUp(ctx, job.ID, done, note); err != nil {
		h.log.Error().Err(err).Str("job", job.ID).Msg("a forecast's follow-up could not be recorded")
	}
	h.log.Info().Str("job", job.ID).Str("kind", job.Kind).Str("caller", fu.Caller).Bool("ok", done).Str("note", note).Msg("automation follow-up done")
}

// forecastOutcome is what came of an automation's forecast: saved where its
// definition says, as the person it ran for, as it is: a change to the data
// it learnt from since its read is checked and told in the note and the
// save's record, never a reason to run it again (forecastRun records when it
// read its data and in what revision).
func (h *handler) forecastOutcome(ctx context.Context, job *services.Job, fu forecastFollowUp) (done bool, note string, saved int) {
	switch job.Status {
	case services.StatusCancelled:
		return false, "The forecast was cancelled.", 0
	case services.StatusFailed:
		msg := job.Error
		if msg == "" {
			msg = job.ErrorCode
		}
		return false, "The forecast failed: " + msg, 0
	}
	if fu.Save == nil {
		return true, "The forecast finished; nothing was to be saved.", 0
	}
	if fu.TestRun {
		return true, "Test run: the forecast finished; nothing was saved.", 0
	}
	if prior := savedByFollowUp(job); prior > 0 {
		return true, fmt.Sprintf("Saved %d values into %s.", prior, fu.Save.Destination.Label), prior
	}
	a, _, err := h.automationPerson(ctx, job.RequestedBy, "")
	if err != nil {
		return false, "Nothing was saved: " + err.Error(), 0
	}
	fs, err := buildForecastSave(job, fu.Save.Destination, fu.Save.Values)
	if err != nil {
		return false, "Nothing was saved: " + err.Error(), 0
	}
	if err := h.addAccuracyCells(ctx, fs, fu.Save.Accuracy); err != nil {
		return false, "Nothing was saved: " + err.Error(), 0
	}
	fw := &forecastWidget{ModelID: job.ModelID, RevisionID: job.RevisionID, AppID: job.ApplicationID, GridID: fu.GridID}
	fs.fw = fw
	if fs.hold, err = h.personHold(ctx, a, fw); err != nil {
		return false, "Nothing was saved: " + err.Error(), 0
	}
	if len(fs.cells) == 0 {
		return false, "Nothing was saved: the forecast has no values for " + fu.Save.Destination.Label + ".", 0
	}
	changed, checkErr := h.forecastDataChanged(fs)
	warning := dataChangedWarning(fs, changed, checkErr)
	audit := map[string]string{"caller": fu.Caller, "run_as_reason": fu.RunAsReason, "data_changed_since_read": checkedWord(changed, checkErr)}
	record := map[string]any{"automation": true, "caller": fu.Caller, "data_changed_since_read": checkedWord(changed, checkErr)}
	if fu.RuleName != "" {
		audit["rule"], record["rule"] = fu.RuleName, fu.RuleName
	}
	if fu.StepName != "" {
		audit["workflow_step"], record["workflow_step"] = fu.StepName, fu.StepName
		audit["workflow_instance"] = fu.InstanceID
	}
	res, err := h.writeForecastSave(ctx, a, fs, audit, record)
	if err != nil {
		var refused *errCellSetRefused
		if errors.As(err, &refused) {
			return false, fmt.Sprintf("Nothing was saved: %d values cannot be written to %s (a lock or an access rule).", len(refused.Refused), fu.Save.Destination.Label), 0
		}
		return false, "Nothing was saved: " + err.Error(), 0
	}
	note = fmt.Sprintf("Saved %d values into %s.", res.Cells-fs.accuracy, fu.Save.Destination.Label)
	if fs.accuracy > 0 {
		note = fmt.Sprintf("Saved %d values into %s, with %d accuracy figures.", res.Cells-fs.accuracy, fu.Save.Destination.Label, fs.accuracy)
	}
	if warning != "" {
		note += " " + warning
	}
	return true, note, res.Cells
}

// savedByFollowUp is how many values an earlier pass of this job's
// follow-up saved (one that stopped before recording it): a save is never
// made twice.
func savedByFollowUp(job *services.Job) int {
	var apps []struct {
		Automation bool `json:"automation"`
		Cells      int  `json:"cells"`
	}
	if json.Unmarshal(job.Applications, &apps) != nil {
		return 0
	}
	for _, a := range apps {
		if a.Automation {
			return a.Cells
		}
	}
	return 0
}
