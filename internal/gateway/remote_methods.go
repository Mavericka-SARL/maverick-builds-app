package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/integration"
	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// Remote methods (stage 5c of docs/ADVISOR_FORECASTING_PLAN.md): forecasting
// services outside this server that a developer of the tenant registers
// (owner, 2026-12-28), answering the remote protocol (mvx-forecast/1). The
// gateway alone calls them — the engine asks it, job by job — through the
// connectors' guarded client, with the credential it keeps sealed; every call
// is logged. A registration runs only while its current version passed its
// test, and only in a model where a developer turned it on.

// maxRemoteCallsPerJob bounds the calls one job makes to remote methods.
const maxRemoteCallsPerJob = 500

// maxRemotePayload bounds what one call sends.
const maxRemotePayload = 16 << 20

func sealRemote(customerID, id, secret string) (string, error) {
	if secret == "" {
		return "", nil
	}
	return integration.EncryptCredential([]byte(secret), customerID, "remote:"+id)
}

func openRemote(m *services.RemoteMethod) (string, error) {
	if m.Credential == "" {
		return "", nil
	}
	plain, err := integration.DecryptCredential(m.Credential, m.CustomerID, "remote:"+m.ID)
	return string(plain), err
}

// remoteBody is what a developer sends to register or change one.
type remoteBody struct {
	services.RemoteFields
	// Secret is the credential's value, sent as the auth_header's value;
	// empty on a change keeps the one kept, ClearSecret drops it.
	Secret      string `json:"secret"`
	ClearSecret bool   `json:"clear_secret"`
}

// remoteTenant is the tenant whose registrations a developer of modelID
// manages; "" once answered.
func (h *handler) remoteTenant(w http.ResponseWriter, r *http.Request, a *actor, modelID string) string {
	if !h.developsModel(w, r, a, modelID) {
		return ""
	}
	cid := h.customerOfModel(r.Context(), modelID)
	if cid == "" {
		jsonErr(w, errors.New("the model's tenant was not found"), http.StatusNotFound)
	}
	return cid
}

// remoteMethods is GET (?model_id=) and POST /api/forecasting/remote-methods.
func (h *handler) remoteMethods(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	store := services.NewRemoteStore(h.db.For(ctx))
	if r.Method == http.MethodGet {
		cid := h.remoteTenant(w, r, a, r.URL.Query().Get("model_id"))
		if cid == "" {
			return
		}
		list, err := store.List(ctx, cid)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, map[string]any{"remote_methods": list, "protocol": services.RemoteProtocol})
		return
	}
	var body struct {
		ModelID string `json:"model_id"`
		remoteBody
	}
	if err := decodeStrict(r, &body); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	cid := h.remoteTenant(w, r, a, body.ModelID)
	if cid == "" {
		return
	}
	if err := h.checkRemoteFields(&body.RemoteFields); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	var seal func(string) (string, error)
	if body.Secret != "" {
		secret := body.Secret
		seal = func(id string) (string, error) { return sealRemote(cid, id, secret) }
	}
	m, err := store.Create(ctx, cid, a.UserID, body.RemoteFields, seal)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	h.auditRemote(ctx, a, m, "registered")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(m)
}

// remoteMethod is PUT /api/forecasting/remote-methods/{id}?model_id= (a
// change), POST .../{id}/test, .../{id}/retire, .../{id}/restore and GET
// .../{id}/calls.
func (h *handler) remoteMethod(w http.ResponseWriter, r *http.Request) {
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
	store := services.NewRemoteStore(h.db.For(ctx))
	m, err := store.Get(ctx, cid, r.PathValue("id"))
	if err != nil {
		jsonErr(w, errors.New("remote algorithm not found"), http.StatusNotFound)
		return
	}
	action := ""
	for _, a := range []string{"test", "retire", "restore", "calls"} {
		if strings.HasSuffix(r.URL.Path, "/"+a) {
			action = a
		}
	}
	switch {
	case r.Method == http.MethodPut && action == "":
		var body remoteBody
		if err := decodeStrict(r, &body); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := h.checkRemoteFields(&body.RemoteFields); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		var seal func(string) (string, error)
		switch {
		case body.ClearSecret:
			seal = func(string) (string, error) { return "", nil }
		case body.Secret != "":
			secret := body.Secret
			seal = func(id string) (string, error) { return sealRemote(cid, id, secret) }
		}
		next, err := store.Update(ctx, m, a.UserID, body.RemoteFields, seal)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.auditRemote(ctx, a, next, "changed")
		jsonOK(w, next)
	case r.Method == http.MethodPost && action == "test":
		result, passed := h.testRemote(ctx, m)
		raw, _ := json.Marshal(result)
		if err := store.Tested(ctx, m.ID, m.Version, passed, raw); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		next, _ := store.Get(ctx, cid, m.ID)
		h.auditRemote(ctx, a, next, map[bool]string{true: "tested: passed", false: "tested: failed"}[passed])
		jsonOK(w, map[string]any{"passed": passed, "result": result, "remote_method": next})
	case r.Method == http.MethodPost && (action == "retire" || action == "restore"):
		status := map[string]string{"retire": "retired", "restore": "active"}[action]
		if err := store.SetStatus(ctx, m.ID, status, a.UserID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		next, _ := store.Get(ctx, cid, m.ID)
		h.auditRemote(ctx, a, next, status)
		jsonOK(w, next)
	case r.Method == http.MethodGet && action == "calls":
		calls, err := store.Calls(ctx, m.ID, 100)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, map[string]any{"calls": calls})
	default:
		jsonErr(w, errors.New("not found"), http.StatusNotFound)
	}
}

// checkRemoteFields checks f and its endpoint: an address the connectors'
// guarded client would call (HTTPS, a public address; plain HTTP and local
// addresses only in development).
func (h *handler) checkRemoteFields(f *services.RemoteFields) error {
	if err := f.Check(); err != nil {
		return err
	}
	if _, err := integration.ValidateURL(f.Endpoint, h.integrationAllowInsecure()); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}
	return nil
}

func (h *handler) auditRemote(ctx context.Context, a *actor, m *services.RemoteMethod, action string) {
	if m == nil {
		return
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryModelChange, EventType: auditlog.EventRemoteMethodChanged,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","), ResourceType: "remote_method", ResourceID: m.ID,
		Metadata: map[string]string{"action": action, "method_id": m.MethodID, "name": m.Name, "provider": m.Provider,
			"endpoint_host": fmt.Sprint(m.CatalogueEntry()["source"]), "version": fmt.Sprint(m.Version)},
	})
}

// callRemote sends payload to m as the protocol says, logs the call (job ""
// for a test) and answers its body.
func (h *handler) callRemote(ctx context.Context, m *services.RemoteMethod, jobID string, payload []byte, series int) ([]byte, int, error) {
	secret, err := openRemote(m)
	if err != nil {
		return nil, 0, errors.New("the remote algorithm's credential cannot be opened on this server")
	}
	client := integration.NewSafeClient(&integration.Limits{RequestTimeout: time.Duration(m.TimeoutSeconds) * time.Second,
		MaxResponseSize: maxRemotePayload, MaxRedirects: 2}, h.integrationAllowInsecure())
	// The endpoint is the one a developer registered and tested (HTTPS); the
	// guarded client refuses private, loopback and link-local addresses when
	// it dials, so it cannot reach this server's own network (D28).
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.Endpoint, bytes.NewReader(payload)) //nolint:gosec // guarded client, see above
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Forecast-Protocol", services.RemoteProtocol)
	if m.AuthHeader != "" && secret != "" {
		req.Header.Set(m.AuthHeader, secret)
	}
	started := time.Now()
	call := services.RemoteCall{JobID: jobID, Version: m.Version, BytesOut: int64(len(payload)), Series: series}
	resp, err := client.Do(req) //nolint:gosec // guarded client, see above
	var body []byte
	if err == nil {
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxRemotePayload+1))
		_ = resp.Body.Close()
		call.Status = resp.StatusCode
		if err == nil && len(body) > maxRemotePayload {
			err = fmt.Errorf("its answer is over %d MB", maxRemotePayload>>20)
		}
	}
	call.Ms = int(time.Since(started).Milliseconds())
	call.BytesIn = int64(len(body))
	if err != nil {
		call.Error = err.Error()
	} else if call.Status >= 300 {
		call.Error = fmt.Sprintf("it answered %d: %s", call.Status, strings.TrimSpace(string(body[:min(len(body), 200)])))
	}
	if lerr := services.NewRemoteStore(h.db.For(ctx)).LogCall(ctx, m.ID, call); lerr != nil {
		h.log.Warn().Err(lerr).Str("remote_method", m.MethodID).Msg("a remote call could not be logged")
	}
	if err != nil {
		return nil, call.Status, err
	}
	if call.Status >= 300 {
		return nil, call.Status, errors.New(call.Error)
	}
	return body, call.Status, nil
}

// remoteAnswer is a remote method's answer, as the protocol says.
type remoteAnswer struct {
	Series []struct {
		ID   string               `json:"id"`
		Mean []*float64           `json:"mean"`
		Lo   map[string][]float64 `json:"lo"`
		Hi   map[string][]float64 `json:"hi"`
	} `json:"series"`
}

// checkRemoteAnswer checks body against what was asked: every series
// answered, horizon values each, finite, and the levels it says it gives.
func checkRemoteAnswer(body []byte, ids []string, horizon int, levels []int) error {
	var a remoteAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return fmt.Errorf("its answer is not the protocol's JSON: %w", err)
	}
	got := map[string]bool{}
	for _, s := range a.Series {
		got[s.ID] = true
		if len(s.Mean) != horizon {
			return fmt.Errorf("series %q: %d values, want %d", s.ID, len(s.Mean), horizon)
		}
		for _, v := range s.Mean {
			if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
				return fmt.Errorf("series %q: a value is not a number", s.ID)
			}
		}
		for _, l := range levels {
			k := fmt.Sprint(l)
			if len(s.Lo[k]) != horizon || len(s.Hi[k]) != horizon {
				return fmt.Errorf("series %q: no %d%% interval, which the registration says it gives", s.ID, l)
			}
		}
	}
	for _, id := range ids {
		if !got[id] {
			return fmt.Errorf("series %q was not answered", id)
		}
	}
	return nil
}

// testRemote calls m with made-up series (no model data) and checks the
// answer: what a version must pass before it runs (LIB-03).
func (h *handler) testRemote(ctx context.Context, m *services.RemoteMethod) (map[string]any, bool) {
	horizon := min(6, m.MaxHorizon)
	n := max(m.MinHistory, 24)
	series := []map[string]any{}
	ids := []string{}
	for k := 0; k < 3; k++ {
		vals := make([]float64, n)
		for t := range vals {
			vals[t] = math.Round((100+float64(k)*50)*(1+0.2*math.Sin(2*math.Pi*float64(t)/12))*100) / 100
		}
		id := fmt.Sprintf("test-%d", k+1)
		ids = append(ids, id)
		series = append(series, map[string]any{"id": id, "values": vals})
	}
	payload, _ := json.Marshal(map[string]any{"protocol": services.RemoteProtocol, "test": true, "horizon": horizon,
		"season_length": 12, "levels": m.Levels, "series": series})
	started := time.Now()
	body, status, err := h.callRemote(ctx, m, "", payload, len(series))
	out := map[string]any{"status": status, "ms": time.Since(started).Milliseconds(), "series": len(series), "horizon": horizon,
		"version": m.Version}
	if err == nil {
		err = checkRemoteAnswer(body, ids, horizon, m.Levels)
	}
	if err != nil {
		out["error"] = err.Error()
		return out, false
	}
	return out, true
}

// withRemote is base, a library of running engines, with the tenant's
// usable remote methods among its methods — when an engine holds the
// remote adapter that calls them.
func (h *handler) withRemote(ctx context.Context, modelID string, base json.RawMessage) json.RawMessage {
	if len(base) == 0 || modelID == "" {
		return base
	}
	var cat map[string]json.RawMessage
	if json.Unmarshal(base, &cat) != nil {
		return base
	}
	var adapters []string
	_ = json.Unmarshal(cat["adapters"], &adapters)
	if !containsString(adapters, "remote") {
		return base
	}
	cid := h.customerOfModel(ctx, modelID)
	if cid == "" {
		return base
	}
	var methods []map[string]any
	_ = json.Unmarshal(cat["methods"], &methods)
	if list, err := services.NewRemoteStore(h.db.For(ctx)).List(ctx, cid); err == nil {
		for _, m := range list {
			if m.Usable() {
				methods = append(methods, m.CatalogueEntry())
			}
		}
	}
	// Custom methods, when an engine has the sandbox that runs them.
	if containsString(adapters, "custom") {
		methods = append(methods, h.customEntries(ctx, cid)...)
	}
	if raw, err := json.Marshal(methods); err == nil {
		cat["methods"] = raw
	}
	out, err := json.Marshal(cat)
	if err != nil {
		return base
	}
	return out
}

// attachRemote fills a forecast job's input with what the engine needs of
// its remote methods, from the tenant's registrations (never from the
// caller), refusing one that is retired or untested since it changed.
func (h *handler) attachRemote(ctx context.Context, n *services.NewJob) error {
	if n.Kind != "forecast" || (!bytes.Contains(n.Input, []byte(services.RemotePrefix)) && !bytes.Contains(n.Input, []byte(services.CustomPrefix))) {
		return nil
	}
	var in map[string]json.RawMessage
	if err := json.Unmarshal(n.Input, &in); err != nil {
		return nil
	}
	var methods []string
	_ = json.Unmarshal(in["methods"], &methods)
	cid := h.customerOfApplication(ctx, n.ApplicationID)
	specs, err := h.remoteSpecs(ctx, cid, methods)
	if err != nil {
		return err
	}
	custom, err := h.customSpecs(ctx, cid, methods)
	if err != nil {
		return err
	}
	delete(in, "remote_methods")
	delete(in, "custom_methods")
	if len(specs) > 0 {
		raw, _ := json.Marshal(specs)
		in["remote_methods"] = raw
	}
	if len(custom) > 0 {
		raw, _ := json.Marshal(custom)
		in["custom_methods"] = raw
	}
	out, err := json.Marshal(in)
	if err != nil {
		return err
	}
	n.Input = out
	return nil
}

// remoteSpecs are what the engine is told of methods' remote ones, refusing
// one that is not registered in tenant customerID, retired, or changed
// since its last test.
func (h *handler) remoteSpecs(ctx context.Context, customerID string, methods []string) (map[string]services.RemoteSpec, error) {
	specs := map[string]services.RemoteSpec{}
	store := services.NewRemoteStore(h.db.For(ctx))
	for _, id := range methods {
		if !strings.HasPrefix(id, services.RemotePrefix) {
			continue
		}
		m, err := store.Get(ctx, customerID, id)
		if err != nil {
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("remote algorithm %q is not registered in this tenant", id)}
		}
		switch {
		case m.Status != "active":
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("remote algorithm %q is retired", m.Name)}
		case m.TestedVersion == nil:
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("remote algorithm %q has not passed a test: test it before it runs", m.Name)}
		case !m.Usable():
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("remote algorithm %q changed since it was last tested: test it again before it runs", m.Name)}
		}
		specs[id] = m.Spec()
	}
	return specs, nil
}

// remoteRoute is the engine's POST /v1/jobs/{id}/remote/{method}: the
// gateway calls the job's remote method with the engine's payload and
// answers what it said. Only a method the job's input names, at the version
// it started with, and at most maxRemoteCallsPerJob calls a job.
func (s *Services) remoteRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	ctx := hj.ctx
	methodID := r.PathValue("method")
	var in services.ForecastInput
	if err := json.Unmarshal(hj.job.Input, &in); err != nil {
		jsonErr(w, errors.New("the job's input cannot be read"), http.StatusInternalServerError)
		return
	}
	spec, ok := in.RemoteMethods[methodID]
	if !ok || !containsString(in.Methods, methodID) {
		jsonErr(w, fmt.Errorf("the job does not use remote algorithm %q", methodID), http.StatusForbidden)
		return
	}
	store := services.NewRemoteStore(s.h.db.For(ctx))
	m, err := store.Get(ctx, s.h.customerOfApplication(ctx, hj.job.ApplicationID), methodID)
	if err != nil {
		jsonErr(w, errors.New("the remote algorithm is no longer registered"), http.StatusGone)
		return
	}
	if m.Version != spec.Version || !m.Usable() {
		jsonErr(w, fmt.Errorf("remote algorithm %q changed or was retired since the job started (version %d, now %d)", m.Name, spec.Version, m.Version), http.StatusPreconditionFailed)
		return
	}
	if n, err := store.CallCount(ctx, hj.job.ID); err == nil && n >= maxRemoteCallsPerJob {
		jsonErr(w, fmt.Errorf("the job made %d remote calls, the most one job may", n), http.StatusTooManyRequests)
		return
	}
	payload, err := io.ReadAll(io.LimitReader(r.Body, maxRemotePayload+1))
	if err != nil || len(payload) > maxRemotePayload || !json.Valid(payload) {
		jsonErr(w, fmt.Errorf("the payload is JSON of at most %d MB", maxRemotePayload>>20), http.StatusBadRequest)
		return
	}
	var shape struct {
		Series []json.RawMessage `json:"series"`
	}
	_ = json.Unmarshal(payload, &shape)
	if len(shape.Series) > m.MaxSeriesPerCall {
		jsonErr(w, fmt.Errorf("%d series in one call, at most %d", len(shape.Series), m.MaxSeriesPerCall), http.StatusBadRequest)
		return
	}
	body, status, err := s.h.callRemote(ctx, m, hj.job.ID, payload, len(shape.Series))
	if err != nil {
		jsonErr(w, fmt.Errorf("%s: %v", m.Name, err), http.StatusBadGateway)
		s.log.Warn().Str("job", hj.job.ID).Str("remote_method", m.MethodID).Int("status", status).Err(err).Msg("a remote call failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
