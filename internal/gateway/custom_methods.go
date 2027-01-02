package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// Custom methods (stage 5d of docs/ADVISOR_FORECASTING_PLAN.md): a tenant's
// own forecasting code, written by its developers and run only in the
// sandbox container (forecasting/Dockerfile.sandbox) that an engine reaches
// on a Unix socket. Only on a self-hosted server whose operator set
// CUSTOM_CODE=on: never on the Playground, and not with public sign-up,
// where tenants do not trust one another (D3). A version runs once its test
// in the sandbox passed, and only in a model where a developer turned it on.

// customCodeOff says why custom code is off on this server ("": it is on).
func (h *handler) customCodeOff() string {
	switch {
	case h.signupCfg.Playground:
		return "custom code never runs on the Playground"
	case h.signupCfg.Enabled:
		return "custom code does not run on a server with public sign-up, where tenants do not trust one another"
	case h.services == nil || !h.services.cfg.CustomCode:
		return "custom code is off on this server: whoever runs it can turn it on (CUSTOM_CODE=on, with the sandbox container)"
	}
	return ""
}

// providerCodeOff says why algorithms running in the AI provider's sandbox
// (D19) are off on this server ("": on). Their code runs at the provider,
// not here, so the reasons that keep the sandbox off (D3) do not apply; the
// operator still turns them on, as they send tenants' figures to the provider.
func (h *handler) providerCodeOff() string {
	if h.services == nil || !h.services.cfg.ProviderCode {
		return "algorithms that run in the AI provider's sandbox are off on this server: whoever runs it can turn them on (PROVIDER_CODE=on)"
	}
	return ""
}

// runsInOff is why a custom algorithm that runs in runsIn cannot run here.
func (h *handler) runsInOff(runsIn string) string {
	if runsIn == "provider" {
		return h.providerCodeOff()
	}
	return h.customCodeOff()
}

// customMethods is GET (?model_id=) and POST /api/forecasting/custom-methods.
func (h *handler) customMethods(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	off, providerOff := h.customCodeOff(), h.providerCodeOff()
	if r.Method == http.MethodGet {
		cid := h.remoteTenant(w, r, a, r.URL.Query().Get("model_id"))
		if cid == "" {
			return
		}
		out := map[string]any{"allowed": off == "" || providerOff == "", "reason": off, "custom_methods": []any{},
			"sandbox_allowed": off == "", "provider_allowed": providerOff == "", "provider_reason": providerOff}
		if off == "" || providerOff == "" {
			list, err := services.NewCustomStore(h.db.For(ctx)).List(ctx, cid)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			for _, m := range list {
				h.settleCustomTest(ctx, m)
			}
			out["custom_methods"] = list
		}
		jsonOK(w, out)
		return
	}
	var body struct {
		ModelID string `json:"model_id"`
		services.CustomFields
	}
	if err := decodeStrict(r, &body); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	cid := h.remoteTenant(w, r, a, body.ModelID)
	if cid == "" {
		return
	}
	if err := body.Check(); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if off := h.runsInOff(body.RunsIn); off != "" {
		jsonErr(w, errors.New(off), http.StatusForbidden)
		return
	}
	m, err := services.NewCustomStore(h.db.For(ctx)).Create(ctx, cid, a.UserID, body.CustomFields)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	h.auditCustom(ctx, a, m, "registered")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(m)
}

// customMethod is PUT /api/forecasting/custom-methods/{id}?model_id=, and
// POST .../{id}/test, .../{id}/retire and .../{id}/restore.
func (h *handler) customMethod(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	cid := h.remoteTenant(w, r, a, r.URL.Query().Get("model_id"))
	if cid == "" {
		return
	}
	store := services.NewCustomStore(h.db.For(ctx))
	m, err := store.Get(ctx, cid, r.PathValue("id"))
	if err != nil {
		jsonErr(w, errors.New("custom algorithm not found"), http.StatusNotFound)
		return
	}
	if off := h.runsInOff(m.RunsIn); off != "" {
		jsonErr(w, errors.New(off), http.StatusForbidden)
		return
	}
	action := ""
	for _, x := range []string{"test", "retire", "restore"} {
		if strings.HasSuffix(r.URL.Path, "/"+x) {
			action = x
		}
	}
	switch {
	case r.Method == http.MethodPut && action == "":
		var body services.CustomFields
		if err := decodeStrict(r, &body); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := body.Check(); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		next, err := store.Update(ctx, m, a.UserID, body)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.auditCustom(ctx, a, next, "changed")
		jsonOK(w, next)
	case action == "test":
		job, err := h.startCustomTest(ctx, a, r.URL.Query().Get("model_id"), m)
		if err != nil {
			h.answerEnqueued(w, r, nil, err)
			return
		}
		if err := store.StartTest(ctx, m.ID, job.ID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.auditCustom(ctx, a, m, "test started")
		next, _ := store.Get(ctx, cid, m.ID)
		jsonOK(w, map[string]any{"job_id": job.ID, "custom_method": next})
	case action == "retire" || action == "restore":
		status := map[string]string{"retire": "retired", "restore": "active"}[action]
		if err := store.SetStatus(ctx, m.ID, status, a.UserID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		next, _ := store.Get(ctx, cid, m.ID)
		h.auditCustom(ctx, a, next, status)
		jsonOK(w, next)
	default:
		jsonErr(w, errors.New("not found"), http.StatusNotFound)
	}
}

// startCustomTest queues m's test: its code run in the sandbox on made-up
// series, by an engine that has the sandbox.
func (h *handler) startCustomTest(ctx context.Context, a *actor, modelID string, m *services.CustomMethod) (*services.Job, error) {
	if h.services == nil || !h.services.Installed(services.Forecasting) {
		return nil, &statusError{status: http.StatusServiceUnavailable, msg: serviceNames[services.Forecasting] + " is not installed on this platform."}
	}
	if st := h.services.Status(ctx, services.Forecasting); st.State != "running" {
		return nil, errServiceUnavailable{st: st}
	}
	var appID string
	if err := h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id = $1::uuid`, modelID).Scan(&appID); err != nil {
		return nil, err
	}
	spec := m.Spec()
	raw, err := json.Marshal(map[string]any{"custom": map[string]any{"code": spec.Code, "version": spec.Version, "levels": spec.Levels,
		"min_history": spec.MinHistory, "timeout_seconds": spec.TimeoutSeconds, "memory_mb": spec.MemoryMB, "runs_in": spec.RunsIn,
		"method_id": m.MethodID}, "horizon": min(6, spec.MaxHorizon)})
	if err != nil {
		return nil, err
	}
	need := services.CustomAdapter
	if m.RunsIn == "provider" {
		need = services.ProviderAdapter
	}
	return h.services.Enqueue(ctx, a, services.NewJob{Service: services.Forecasting, Kind: "custom_test", ApplicationID: appID,
		ModelID: modelID, TriggerType: "developer", Input: raw, Requires: []string{need}}, false)
}

// settleCustomTest takes m's finished test job's result, once.
func (h *handler) settleCustomTest(ctx context.Context, m *services.CustomMethod) {
	if m.TestJobID == "" {
		return
	}
	job, err := services.NewStore(h.db.For(ctx)).Get(ctx, m.TestJobID)
	if err != nil {
		return
	}
	var res struct {
		Passed  bool `json:"passed"`
		Version int  `json:"version"`
	}
	switch job.Status {
	case services.StatusSucceeded:
		_ = json.Unmarshal(job.Result, &res)
	case services.StatusFailed, services.StatusCancelled:
		res.Version = m.Version
		job.Result, _ = json.Marshal(map[string]any{"passed": false, "error": job.Error, "error_kind": job.ErrorCode})
	default:
		return
	}
	if res.Version == 0 {
		res.Version = m.Version
	}
	store := services.NewCustomStore(h.db.For(ctx))
	if err := store.Tested(ctx, m.ID, res.Version, res.Passed && res.Version == m.Version, job.Result); err == nil {
		if next, err := store.Get(ctx, m.CustomerID, m.ID); err == nil {
			*m = *next
		}
	}
}

func (h *handler) auditCustom(ctx context.Context, a *actor, m *services.CustomMethod, action string) {
	if m == nil {
		return
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventCustomMethodChanged,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","), ResourceType: "custom_method", ResourceID: m.ID,
		Metadata: map[string]string{"action": action, "method_id": m.MethodID, "name": m.Name, "version": fmt.Sprint(m.Version),
			"code_digest": m.Digest()},
	})
}

// customSpecs are what the engine is told of methods' custom ones, refusing
// all of them while custom code is off, and one not registered, retired or
// untested since it changed.
func (h *handler) customSpecs(ctx context.Context, customerID string, methods []string) (map[string]services.CustomSpec, error) {
	specs := map[string]services.CustomSpec{}
	var store *services.CustomStore
	for _, id := range methods {
		if !strings.HasPrefix(id, services.CustomPrefix) {
			continue
		}
		if store == nil {
			store = services.NewCustomStore(h.db.For(ctx))
		}
		m, err := store.Get(ctx, customerID, id)
		if err != nil {
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("custom algorithm %q is not registered in this tenant", id)}
		}
		if off := h.runsInOff(m.RunsIn); off != "" {
			return nil, &statusError{status: http.StatusBadRequest, msg: off}
		}
		h.settleCustomTest(ctx, m)
		switch {
		case m.Status != "active":
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("custom algorithm %q is retired", m.Name)}
		case m.TestedVersion == nil:
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("custom algorithm %q has not passed a test in the sandbox: test it before it runs", m.Name)}
		case !m.Usable():
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("custom algorithm %q changed since it was last tested: test it again before it runs", m.Name)}
		}
		specs[id] = m.Spec()
	}
	return specs, nil
}

// checkTenantMethods refuses methods' remote or custom ones that cannot run.
func (h *handler) checkTenantMethods(ctx context.Context, customerID string, methods []string) error {
	if _, err := h.remoteSpecs(ctx, customerID, methods); err != nil {
		return err
	}
	_, err := h.customSpecs(ctx, customerID, methods)
	return err
}

// customEntries are the tenant's usable custom methods, as library entries.
func (h *handler) customEntries(ctx context.Context, customerID string) []map[string]any {
	if h.customCodeOff() != "" && h.providerCodeOff() != "" {
		return nil
	}
	list, err := services.NewCustomStore(h.db.For(ctx)).List(ctx, customerID)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, m := range list {
		h.settleCustomTest(ctx, m)
		if m.Usable() && h.runsInOff(m.RunsIn) == "" {
			out = append(out, m.CatalogueEntry())
		}
	}
	return out
}
