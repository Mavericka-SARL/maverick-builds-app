package gateway

// The optional services' connection to the gateway: the Forecasting Engine
// and the AI Advisor (docs/ADVISOR_FORECASTING_PLAN.md, "Live data, no copy").
//
// Neither service has a database or a sealing key. A worker holds one address
// and one token, and talks to the gateway on a listener of its own
// (SERVICE_PORT), never through the public proxy:
//
//	POST /v1/claim                the next job of the token's service, held
//	                              open up to 25 s while there is none
//	POST /v1/jobs/{id}/lease      keep holding it; says whether to stop
//	POST /v1/jobs/{id}/read       the series the job needs, in one read (G1)
//	POST /v1/jobs/{id}/changes    whether anything that read answers for has
//	                              changed since, waiting up to 25 s for it
//	POST /v1/jobs/{id}/finish     the outcome, kept once
//
// The rules, in one place:
//
//   - The token says which service is asking. Without a token configured,
//     the service is not installed and its jobs are refused at once.
//   - A claim answers a job with a run grant (internal/services.Grant),
//     signed with a key only gateways hold, naming the tenant, job, model,
//     revision, person and actions. Every other request carries it, and is
//     refused unless the job is still held by the worker the grant names.
//   - Every read is made as the person the job runs for, through the
//     console's own chain and routes (mcpReader), so their access rules apply
//     at each read as they are then, and only the job's model is read.
//   - The gateway keeps every job and result in the tenant's database. A
//     worker that stops loses its job when its lease runs out; another takes
//     it, and only the holder's result is kept.
//   - A worker's presence is recorded in the control database: a service none
//     of whose workers asked for work within a minute is reported as
//     stopped, and an interactive request for it is refused, not queued in
//     silence.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/reporting"
	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// ServicesConfig configures the services' connection.
type ServicesConfig struct {
	// ForecastingToken and AdvisorToken are the tokens each service's
	// workers present. Empty: that service is not installed.
	ForecastingToken string
	AdvisorToken     string
	// SharedSecret is SECRETS_ENCRYPTION_KEY, which run grants are signed
	// under (services.NewSigner).
	SharedSecret string
	// MaxOpenPerUser and MaxOpenPerTenant bound the jobs of one service
	// waiting or running at once, per person and per tenant (0: 5 and 50).
	// SERVICE_MAX_OPEN_JOBS_PER_USER, SERVICE_MAX_OPEN_JOBS_PER_TENANT. A
	// tenant admin may set their tenant's own (service.job_limit): the
	// tenant's at most MaxOpenPerTenant, one person's at most the tenant's.
	MaxOpenPerUser   int
	MaxOpenPerTenant int
	// CustomCode is CUSTOM_CODE=on: the operator lets tenants run their own
	// forecasting code in the sandbox container (stage 5d, D3). Never in
	// effect on the Playground or with public sign-up (customCodeOff).
	CustomCode bool
	// ProviderCode is PROVIDER_CODE=on: custom algorithms may run in the AI
	// provider's sandbox (D19), and ProviderBaseURL (PROVIDER_CODE_BASE_URL,
	// for an operator's proxy or a test) where its API is.
	ProviderCode    bool
	ProviderBaseURL string
}

// Services connects the optional services to the gateway. The handler fills
// it in (Deps.Services); cmd/gateway serves Handler on SERVICE_PORT.
type Services struct {
	cfg      ServicesConfig
	signer   *services.Signer
	h        *handler
	reader   mcpReader
	presence *services.Presence
	log      zerolog.Logger

	// seen throttles presence writes: service|worker → last written.
	seen sync.Map
	// catalogues: service|digest → when this gateway last stored it.
	catalogues sync.Map
	// queued is closed and replaced whenever this gateway stores a job, so
	// a worker's claim held open here looks again at once.
	mu     sync.Mutex
	queued chan struct{}
}

// catalogue is the library of service's most widely run worker version, as
// the gateway checks requests against it; false when no running worker has
// said what it offers.
func (s *Services) catalogue(ctx context.Context, service, modelID string) (services.Catalogue, bool) {
	var cat services.Catalogue
	if s == nil || s.presence == nil {
		return cat, false
	}
	cats, err := s.presence.Catalogues(ctx, service)
	if err != nil || len(cats) == 0 {
		return cat, false
	}
	if err := json.Unmarshal(s.h.withRemote(ctx, modelID, services.Merged(cats)), &cat); err != nil {
		return cat, false
	}
	return cat, true
}

// Default quotas of open (waiting or running) jobs per service.
const (
	defaultMaxOpenPerUser   = 5
	defaultMaxOpenPerTenant = 50
)

func (c ServicesConfig) maxOpenPerUser() int {
	if c.MaxOpenPerUser > 0 {
		return c.MaxOpenPerUser
	}
	return defaultMaxOpenPerUser
}

func (c ServicesConfig) maxOpenPerTenant() int {
	if c.MaxOpenPerTenant > 0 {
		return c.MaxOpenPerTenant
	}
	return defaultMaxOpenPerTenant
}

// limitsFor is how many open jobs of service one person and the whole of
// tenant customerID may have: the tenant's own limits (its tenant admin's),
// else the installation's. The tenant's is at most the installation's, and
// one person's at most the tenant's.
func (s *Services) limitsFor(ctx context.Context, store *services.Store, customerID, service string) (perUser, perTenant int, err error) {
	perUser, perTenant = s.cfg.maxOpenPerUser(), s.cfg.maxOpenPerTenant()
	if customerID == "" {
		return min(perUser, perTenant), perTenant, nil
	}
	own, err := store.LimitsOf(ctx, customerID, service)
	if err != nil {
		return 0, 0, err
	}
	if own.PerTenant != nil {
		perTenant = min(*own.PerTenant, perTenant)
	}
	if own.PerUser != nil {
		perUser = *own.PerUser
	}
	return min(perUser, perTenant), perTenant, nil
}

// NewServices returns the connection for Deps.Services.
func NewServices(cfg ServicesConfig) *Services {
	return &Services{cfg: cfg, signer: services.NewSigner(cfg.SharedSecret), queued: make(chan struct{})}
}

const (
	// serviceLease is how long a worker holds a job without renewing it.
	serviceLease = time.Minute
	// serviceGrantSlack keeps a grant valid a little past its lease, so the
	// renewal that extends both is not refused for arriving late; the job's
	// holder is checked in the database on every request regardless.
	serviceGrantSlack = 30 * time.Second
	// serviceClaimPoll is how often a claim held open looks again for work
	// stored by another gateway.
	serviceClaimPoll = time.Second
	// serviceSeenEvery throttles a worker's presence writes.
	serviceSeenEvery = 10 * time.Second
	// serviceReadTimeout bounds one read of a job's data.
	serviceReadTimeout = 5 * time.Minute
	// serviceRecalcWait is how long a read waits for a recalculation that
	// reaches it to land before answering with the values before it.
	serviceRecalcWait = 10 * time.Second
	// serviceMaxBody caps what a worker sends (a result).
	serviceMaxBody = 32 << 20
)

// attach connects s to the handler: the services read as the job's person
// through the console's chain (api), with a read's memory of its lookups as
// a console read has it (rulesOncePerRead).
func (s *Services) attach(h *handler, api http.Handler, log zerolog.Logger) {
	s.h = h
	s.reader = mcpReader{api: h.rulesOncePerRead(api), timeout: serviceReadTimeout}
	s.presence = services.NewPresence(h.db.Control())
	s.log = log.With().Str("part", "services").Logger()
	// Rules and workflow steps that run a forecast start it here
	// (forecast_auto.go).
	workflow.SetForecastStarter(h.startAutomatedForecast)
	workflow.SetAdvisorStarter(h.startInvestigations)
}

// Installed reports whether service's token is configured.
func (s *Services) Installed(service string) bool {
	if s == nil {
		return false
	}
	switch service {
	case services.Forecasting:
		return s.cfg.ForecastingToken != ""
	case services.Advisor:
		return s.cfg.AdvisorToken != ""
	}
	return false
}

// serviceOf is the service a bearer token belongs to; "" none.
func (s *Services) serviceOf(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return ""
	}
	for name, want := range map[string]string{services.Forecasting: s.cfg.ForecastingToken, services.Advisor: s.cfg.AdvisorToken} {
		if want != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(want)) == 1 {
			return name
		}
	}
	return ""
}

// ── status ──────────────────────────────────────────────────────────────────

// ServiceStatus is what the console and the jobs say about a service.
type ServiceStatus struct {
	Service   string `json:"service"`
	Installed bool   `json:"installed"`
	// State: not_installed | running | stopped.
	State   string `json:"state"`
	Workers int    `json:"workers"`
	// LastSeenSecondsAgo: since a worker last asked for work (-1: never, or
	// not within the hour).
	LastSeenSecondsAgo int    `json:"last_seen_seconds_ago"`
	Message            string `json:"message"`
}

// serviceNames are the services as people read them (owner, 2026-12-30:
// "Forecasting Engine" was a new term, used nowhere else; plain words).
var serviceNames = map[string]string{services.Forecasting: "Forecasting", services.Advisor: "The AI Advisor"}

// serviceJobs is what a service's jobs are, in a sentence ("5 forecasts and optimisations").
// serviceJobs names one service's jobs, one and several.
var serviceJobs = map[string][2]string{
	services.Forecasting: {"forecast or optimisation", "forecasts and optimisations"},
	services.Advisor:     {"AI Advisor job", "AI Advisor jobs"},
}

// openJobs says how many of a service's jobs are open, and when the next
// may start: "1 forecast or optimisation … when it ends", "3 forecasts and
// optimisations … when one of them ends".
func openJobs(service string, n int) (count, when string) {
	names := serviceJobs[service]
	if n == 1 {
		return "1 " + names[0], "when it ends"
	}
	return fmt.Sprintf("%d %s", n, names[1]), "when one of them ends"
}

// Status reports service's state.
func (s *Services) Status(ctx context.Context, service string) ServiceStatus {
	st := ServiceStatus{Service: service, State: "not_installed", LastSeenSecondsAgo: -1}
	name := serviceNames[service]
	if !s.Installed(service) {
		st.Message = name + " is not installed on this platform."
		return st
	}
	st.Installed = true
	workers, running, err := s.presence.Workers(ctx, service)
	if err != nil {
		st.State = "stopped"
		st.Message = name + "'s state could not be read: " + err.Error()
		return st
	}
	st.Workers = running
	if len(workers) > 0 {
		st.LastSeenSecondsAgo = workers[0].SecondsAgo
	}
	if running > 0 {
		st.State = "running"
		st.Message = name + " is running."
		return st
	}
	st.State = "stopped"
	if st.LastSeenSecondsAgo < 0 {
		st.Message = name + " is installed but has not been seen running in the last hour."
	} else {
		st.Message = fmt.Sprintf("%s is not running: it was last seen %s ago.", name, (time.Duration(st.LastSeenSecondsAgo) * time.Second).String())
	}
	return st
}

// ── the workers' listener ───────────────────────────────────────────────────

// Handler serves the workers' API (SERVICE_PORT).
func (s *Services) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, map[string]any{"ok": true, "api": "v1"})
	})
	mux.HandleFunc("POST /v1/claim", s.authed(s.claimRoute))
	mux.HandleFunc("POST /v1/jobs/{id}/lease", s.authed(s.held(s.leaseRoute)))
	mux.HandleFunc("POST /v1/jobs/{id}/read", s.authed(s.held(s.readRoute)))
	mux.HandleFunc("POST /v1/jobs/{id}/changes", s.authed(s.held(s.changesRoute)))
	mux.HandleFunc("POST /v1/jobs/{id}/finish", s.authed(s.held(s.finishRoute)))
	mux.HandleFunc("POST /v1/jobs/{id}/remote/{method}", s.authed(s.held(s.remoteRoute)))
	// A batch forecast by a custom algorithm that runs in the AI provider's
	// sandbox (D19), with the AI Advisor's key.
	mux.HandleFunc("POST /v1/jobs/{id}/provider/{method}", s.authed(s.held(s.providerRoute)))
	// The AI Advisor's turn (stage 7): its context, each AI call taken from
	// the limits, each tool run as the person, and the answer checked.
	mux.HandleFunc("POST /v1/jobs/{id}/advisor/context", s.authed(s.held(s.advisorContextRoute)))
	mux.HandleFunc("POST /v1/jobs/{id}/advisor/call", s.authed(s.held(s.advisorCallRoute)))
	mux.HandleFunc("POST /v1/jobs/{id}/advisor/tool", s.authed(s.held(s.advisorToolRoute)))
	mux.HandleFunc("POST /v1/jobs/{id}/advisor/answer", s.authed(s.held(s.advisorAnswerRoute)))
	return http.MaxBytesHandler(mux, serviceMaxBody)
}

type serviceKey struct{}

// authed refuses a request without a service's token.
func (s *Services) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.h == nil {
			jsonErr(w, errors.New("the gateway is starting"), http.StatusServiceUnavailable)
			return
		}
		service := s.serviceOf(r)
		if service == "" {
			jsonErr(w, errors.New("unauthorized: no valid service token"), http.StatusUnauthorized)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), serviceKey{}, service)))
	}
}

// heldJob is the job a request's grant names, with the context routed to
// its database.
type heldJob struct {
	grant services.Grant
	job   *services.Job
	store *services.Store
	ctx   context.Context
}

type heldHandler func(w http.ResponseWriter, r *http.Request, hj heldJob)

// held checks a request's run grant: signed by a gateway, not expired, for
// the job in the path and the token's service, and the job still held by the
// worker it names.
func (s *Services) held(next heldHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.signer == nil {
			jsonErr(w, errors.New("run grants need SECRETS_ENCRYPTION_KEY on the gateway"), http.StatusServiceUnavailable)
			return
		}
		g, err := s.signer.Verify(r.Header.Get("X-Run-Grant"), time.Now())
		if err != nil {
			jsonErr(w, err, http.StatusUnauthorized)
			return
		}
		service, _ := r.Context().Value(serviceKey{}).(string)
		if g.JobID != r.PathValue("id") || g.Service != service {
			jsonErr(w, services.ErrGrantInvalid, http.StatusUnauthorized)
			return
		}
		ctx, pool, err := s.jobDatabase(r.Context(), g.CustomerID)
		if err != nil {
			jsonErr(w, err, http.StatusServiceUnavailable)
			return
		}
		store := services.NewStore(pool)
		job, err := store.Get(ctx, g.JobID)
		if errors.Is(err, services.ErrNotFound) {
			jsonErr(w, err, http.StatusNotFound)
			return
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if job.Status != services.StatusRunning || job.ClaimedBy != g.WorkerID {
			jsonErr(w, fmt.Errorf("%w (it is %s)", services.ErrNotHeld, job.Status), http.StatusConflict)
			return
		}
		next(w, r, heldJob{grant: g, job: job, store: store, ctx: ctx})
	}
}

// jobDatabase routes ctx to customerID's database ("" the shared one).
func (s *Services) jobDatabase(ctx context.Context, customerID string) (context.Context, *pgxpool.Pool, error) {
	router := s.h.db.Router()
	if router == nil || customerID == "" {
		return ctx, s.h.db.Control(), nil
	}
	pool, err := router.Pool(ctx, customerID)
	if err != nil {
		return ctx, nil, fmt.Errorf("the workspace's database is not reachable: %w", err)
	}
	return tenantdb.WithScope(ctx, tenantdb.Scope{CustomerID: customerID, Pool: pool}), pool, nil
}

type claimReq struct {
	WorkerID    string          `json:"worker_id"`
	Version     string          `json:"version"`
	Info        json.RawMessage `json:"info"`
	WaitSeconds int             `json:"wait_seconds"`
	// Catalogue is what the worker can do (the Forecasting Engine's method
	// library), sent with every claim and stored only when new.
	Catalogue json.RawMessage `json:"catalogue,omitempty"`
}

// maxCatalogue bounds a worker's catalogue.
const maxCatalogue = 512 << 10

// keepCatalogue stores a worker's catalogue when this gateway has not lately,
// and returns info naming its digest.
func (s *Services) keepCatalogue(ctx context.Context, service string, info, catalogue json.RawMessage) json.RawMessage {
	if len(catalogue) == 0 || len(catalogue) > maxCatalogue || !json.Valid(catalogue) {
		return info
	}
	sum := sha256.Sum256(catalogue)
	digest := hex.EncodeToString(sum[:])
	key := service + "|" + digest
	if last, ok := s.catalogues.Load(key); !ok || time.Since(last.(time.Time)) > time.Hour {
		if err := s.presence.KeepCatalogue(ctx, service, digest, catalogue); err != nil {
			s.log.Warn().Err(err).Str("service", service).Msg("storing a service worker's catalogue failed")
			return info
		}
		s.catalogues.Store(key, time.Now())
	}
	m := map[string]any{}
	if len(info) > 0 {
		_ = json.Unmarshal(info, &m)
	}
	m["catalogue_digest"] = digest
	if b, err := json.Marshal(m); err == nil {
		return b
	}
	return info
}

// claimAnswer is a claimed job as the worker sees it.
type claimAnswer struct {
	Job          *services.Job `json:"job"`
	Grant        string        `json:"grant"`
	LeaseSeconds int           `json:"lease_seconds"`
	// AI is the key an AI Advisor job runs with, for this run only.
	AI *advisorRunAI `json:"ai,omitempty"`
}

func (s *Services) claimRoute(w http.ResponseWriter, r *http.Request) {
	service, _ := r.Context().Value(serviceKey{}).(string)
	var req claimReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	if !validWorkerID(req.WorkerID) {
		jsonErr(w, errors.New("worker_id is 1 to 120 letters, digits and . _ : -"), http.StatusBadRequest)
		return
	}
	if len(req.Version) > 80 {
		req.Version = req.Version[:80]
	}
	if len(req.Info) > 4096 {
		req.Info = nil
	}
	req.Info = s.keepCatalogue(r.Context(), service, req.Info, req.Catalogue)
	// What this worker can run: it claims only jobs needing nothing else.
	offers := services.Offers(req.Catalogue)
	if s.presence != nil && services.DeviceOf(req.Catalogue) != services.DeviceGPU {
		if running, err := s.presence.Catalogues(r.Context(), service); err == nil {
			offers = services.LeaveToGPUWorkers(offers, running)
		}
	}
	s.markSeen(r.Context(), service, req.WorkerID, req.Version, req.Info)
	wait := time.Duration(req.WaitSeconds) * time.Second
	wait = min(max(wait, 0), services.LongestWait)
	deadline := time.Now().Add(wait)
	for {
		ans, err := s.claimOnce(r.Context(), service, req.WorkerID, offers)
		if err != nil {
			s.log.Warn().Err(err).Str("service", service).Msg("claim for a service worker failed")
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if ans != nil {
			jsonOK(w, ans)
			return
		}
		left := time.Until(deadline)
		if left <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.mu.Lock()
		queued := s.queued
		s.mu.Unlock()
		t := time.NewTimer(min(left, serviceClaimPoll))
		select {
		case <-r.Context().Done():
			// The worker left, or this gateway is stopping: no work here.
			t.Stop()
			w.WriteHeader(http.StatusNoContent)
			return
		case <-queued:
		case <-t.C:
		}
		t.Stop()
		s.markSeen(r.Context(), service, req.WorkerID, req.Version, req.Info)
	}
}

func validWorkerID(id string) bool {
	if id == "" || len(id) > 120 {
		return false
	}
	for _, c := range id {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._:-", c)
		if !ok {
			return false
		}
	}
	return true
}

// markSeen records a worker's presence, at most every serviceSeenEvery.
func (s *Services) markSeen(ctx context.Context, service, workerID, version string, info json.RawMessage) {
	key := service + "|" + workerID
	if last, ok := s.seen.Load(key); ok && time.Since(last.(time.Time)) < serviceSeenEvery {
		return
	}
	if err := s.presence.Seen(ctx, service, workerID, version, info); err != nil {
		s.log.Warn().Err(err).Str("service", service).Msg("recording a service worker's presence failed")
		return
	}
	s.seen.Store(key, time.Now())
}

// claimOnce claims the next job of service for workerID from the databases
// that may hold one: the shared database, or the tenants' databases whose
// hint says so, the longest waiting first. nil: there is none now.
func (s *Services) claimOnce(ctx context.Context, service, workerID string, offers []string) (*claimAnswer, error) {
	router := s.h.db.Router()
	if router == nil {
		return s.claimIn(ctx, s.h.db.Control(), "", service, workerID, offers)
	}
	customers, checkedFrom, err := s.presence.Hinted(ctx, service)
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		tctx, pool, err := s.jobDatabase(ctx, c)
		if err != nil {
			s.log.Warn().Err(err).Str("tenant", c).Msg("a tenant with service jobs is not reachable")
			continue
		}
		ans, err := s.claimIn(tctx, pool, c, service, workerID, offers)
		if err != nil {
			s.log.Warn().Err(err).Str("tenant", c).Msg("claiming a tenant's service job failed")
			continue
		}
		if ans != nil {
			// Its hint goes to the back, so the next claim serves another
			// tenant first.
			_ = s.presence.Hint(ctx, c, service)
			return ans, nil
		}
		if open, err := services.NewStore(pool).HasOpen(tctx, service); err == nil && !open {
			_ = s.presence.Unhint(ctx, c, service, checkedFrom)
		}
	}
	return nil, nil
}

func (s *Services) claimIn(ctx context.Context, pool *pgxpool.Pool, customerID, service, workerID string, offers []string) (*claimAnswer, error) {
	store := services.NewStore(pool)
	job, err := store.Claim(ctx, service, workerID, serviceLease, offers)
	if err != nil || job == nil {
		return nil, err
	}
	grant, err := s.grantFor(job, customerID, workerID)
	if err != nil {
		_ = store.Release(ctx, job.ID, workerID)
		return nil, err
	}
	ans := &claimAnswer{Job: job, Grant: grant, LeaseSeconds: int(serviceLease.Seconds())}
	if service == services.Advisor {
		ai, err := s.advisorAIFor(ctx, job)
		if err != nil {
			// No key to run with: the turn ends here, saying why.
			_, _ = store.Finish(ctx, job.ID, workerID, services.Outcome{Status: services.StatusFailed, ErrorCode: "no_ai_key", Error: err.Error()})
			return nil, nil
		}
		ans.AI = ai
	}
	s.log.Info().Str("service", service).Str("job", job.ID).Str("kind", job.Kind).Str("worker", workerID).
		Int("attempt", job.AttemptCount).Msg("service job claimed")
	return ans, nil
}

func (s *Services) grantFor(job *services.Job, customerID, workerID string) (string, error) {
	if s.signer == nil {
		return "", errors.New("run grants need SECRETS_ENCRYPTION_KEY on the gateway")
	}
	return s.signer.Sign(services.Grant{CustomerID: customerID, JobID: job.ID, Service: job.Service,
		AppID: job.ApplicationID, ModelID: job.ModelID, RevisionID: job.RevisionID, UserID: job.RequestedBy,
		Actions: job.Actions, WorkerID: workerID}, serviceLease+serviceGrantSlack, time.Now())
}

type leaseReq struct {
	Progress json.RawMessage `json:"progress"`
}

func (s *Services) leaseRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	var req leaseReq
	_ = json.NewDecoder(r.Body).Decode(&req)
	if len(req.Progress) > 4096 {
		req.Progress = nil
	}
	cancel, err := hj.store.Renew(hj.ctx, hj.job.ID, hj.grant.WorkerID, serviceLease, req.Progress)
	if errors.Is(err, services.ErrNotHeld) {
		jsonErr(w, err, http.StatusConflict)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	grant, err := s.grantFor(hj.job, hj.grant.CustomerID, hj.grant.WorkerID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"grant": grant, "lease_seconds": int(serviceLease.Seconds()), "cancel": cancel})
}

type finishReq struct {
	Status    string          `json:"status"`
	Result    json.RawMessage `json:"result"`
	ErrorCode string          `json:"error_code"`
	Error     string          `json:"error"`
}

func (s *Services) finishRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	var req finishReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	job, err := hj.store.Finish(hj.ctx, hj.job.ID, hj.grant.WorkerID, services.Outcome{
		Status: req.Status, Result: req.Result, ErrorCode: req.ErrorCode, Error: req.Error})
	switch {
	case errors.Is(err, services.ErrNotHeld), errors.Is(err, services.ErrAlreadyFinished):
		jsonErr(w, err, http.StatusConflict)
		return
	case err != nil:
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	s.log.Info().Str("service", job.Service).Str("job", job.ID).Str("status", job.Status).Msg("service job finished")
	s.followUpSoon(hj.ctx, hj.store.Pool(), job)
	if job.Service == services.Advisor && job.Kind == advisorInvestigationKind && job.Status != services.StatusSucceeded {
		s.h.settleCheckpoint(hj.ctx, job, false)
	}
	jsonOK(w, map[string]any{"status": job.Status})
}

// ── reads as the job's person ───────────────────────────────────────────────

// readAs makes one read of the job's model as the person the job runs for.
func (s *Services) readAs(hj heldJob, query url.Values, ifNoneMatch string) (reporting.Response, error) {
	if hj.grant.RevisionID != "" {
		query.Set("revision_id", hj.grant.RevisionID)
	}
	return s.reader.Read(hj.ctx, hj.job.Subject, reporting.Request{
		Method: http.MethodGet, Path: "/api/grid", Query: query,
		AppID: hj.grant.AppID, ModelID: hj.grant.ModelID, IfNoneMatch: ifNoneMatch,
	})
}

// gridOfJob refuses a grid outside the job's model.
func (s *Services) gridOfJob(hj heldJob, gridID string) error {
	var modelID string
	err := s.h.db.QueryRow(hj.ctx, `SELECT model_id::text FROM model.grid_def WHERE id = $1::uuid`, gridID).Scan(&modelID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && modelID != hj.grant.ModelID) {
		return errGridNotFound
	}
	return err
}

// readStatusErr turns a refused read into the route's answer.
func readStatusErr(resp reporting.Response) error {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(resp.Body, &e)
	if e.Error == "" {
		e.Error = http.StatusText(resp.Status)
	}
	return &statusError{status: resp.Status, msg: e.Error}
}

// seriesQuery is the grid read a spec makes, narrowed to its metrics and to
// the members its filters stand for.
func seriesQuery(spec services.SeriesSpec, plan services.ReadPlan) url.Values {
	q := url.Values{"grid_def_id": {spec.GridID}, "fields": {"cells"}}
	ids := make([]string, len(plan.Metrics))
	for i, m := range plan.Metrics {
		ids[i] = m.ID
	}
	q.Set("metric_ids", strings.Join(ids, ","))
	if len(plan.Leaves) > 0 {
		narrowed := map[string][]string{}
		for dimID, codes := range plan.Leaves {
			if len(codes) <= maxReadMembers {
				narrowed[dimID] = codes
			}
		}
		if b, err := json.Marshal(narrowed); err == nil && len(narrowed) > 0 {
			q.Set("members", string(b))
		}
	}
	return q
}

// planSeries reads the grid's description as the job's person and checks
// spec against it.
func (s *Services) planSeries(hj heldJob, spec services.SeriesSpec) (services.GridDesc, services.ReadPlan, error) {
	var desc services.GridDesc
	if err := s.gridOfJob(hj, spec.GridID); err != nil {
		return desc, services.ReadPlan{}, err
	}
	resp, err := s.readAs(hj, url.Values{"grid_def_id": {spec.GridID}, "meta_only": {"1"}, "fields": {"grid"}}, "")
	if err != nil {
		return desc, services.ReadPlan{}, err
	}
	if resp.Status != http.StatusOK {
		return desc, services.ReadPlan{}, readStatusErr(resp)
	}
	if err := json.Unmarshal(resp.Body, &desc); err != nil {
		return desc, services.ReadPlan{}, fmt.Errorf("read the grid's description: %w", err)
	}
	plan, err := services.Plan(spec, desc)
	if err != nil {
		return desc, plan, &statusError{status: http.StatusBadRequest, msg: err.Error()}
	}
	return desc, plan, nil
}

func (s *Services) readRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	var spec services.SeriesSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	started := time.Now()
	out, _, err := s.readSeries(hj, spec, "")
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	// When it read, and what: its result learnt from the data as of then,
	// and a save checks whether those values changed (forecastDataChanged).
	if raw, err := json.Marshal(spec); err == nil {
		if err := hj.store.NoteRead(hj.ctx, hj.job.ID, raw, out.ETag, out.Digest()); err != nil {
			s.log.Warn().Err(err).Str("job", hj.job.ID).Msg("a job's read could not be noted")
		}
	}
	s.log.Info().Str("job", hj.job.ID).Int("series", out.Counts.Series).Int("values", out.Counts.Values).
		Dur("took", time.Since(started)).Msg("service job read its series")
	w.Header().Set("X-Read-Ms", fmt.Sprint(time.Since(started).Milliseconds()))
	jsonOK(w, out)
}

// readSeries reads spec's series as hj's person, waiting a little for a
// recalculation that reaches the read to land. notModified: nothing it
// answers for changed since the read named ifNoneMatch (out is nil then).
// Its errors are statusErrors where the read refused.
func (s *Services) readSeries(hj heldJob, spec services.SeriesSpec, ifNoneMatch string) (out *services.SeriesRead, notModified bool, err error) {
	desc, plan, err := s.planSeries(hj, spec)
	if err != nil {
		return nil, false, err
	}
	q := seriesQuery(spec, plan)
	var cells services.GridCells
	var etag string
	for waitUntil := time.Now().Add(serviceRecalcWait); ; {
		resp, err := s.readAs(hj, q, ifNoneMatch)
		if err != nil {
			return nil, false, &statusError{status: http.StatusGatewayTimeout, msg: err.Error()}
		}
		if resp.Status == http.StatusNotModified {
			return nil, true, nil
		}
		if resp.Status != http.StatusOK {
			return nil, false, readStatusErr(resp)
		}
		cells = services.GridCells{}
		if err := json.Unmarshal(resp.Body, &cells); err != nil {
			return nil, false, fmt.Errorf("read the grid's values: %w", err)
		}
		etag = resp.Header.Get("ETag")
		// A write's recalculation that reaches the read has not landed: the
		// read waits for it a little rather than answer the values before it.
		if !cells.RecalcPending || time.Now().After(waitUntil) {
			break
		}
		select {
		case <-hj.ctx.Done():
			return nil, false, hj.ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	shaped, err := services.Shape(plan, desc, cells)
	if err != nil {
		return nil, false, &statusError{status: http.StatusBadRequest, msg: err.Error()}
	}
	shaped.ETag = etag
	if err := s.identify(hj, &shaped); err != nil {
		return nil, false, err
	}
	return &shaped, false, nil
}

// identify adds what a result needs to name things across revisions: the
// lineage of the read's dimensions, members and metrics. Each metric also
// gets the read's other metrics its formula reads, directly or through
// metrics outside the read, so a forecast can tell a feature computed from
// its target (leakage). Nothing here is a value: the members and metrics
// are those the read already answered.
func (s *Services) identify(hj heldJob, out *services.SeriesRead) error {
	ctx := hj.ctx
	dimIDs := []string{out.Time.DimensionID}
	for _, d := range out.Dimensions {
		dimIDs = append(dimIDs, d.ID)
	}
	dimLineage := map[string]string{}
	memberLineage := map[string]map[string]string{} // dimension → code → lineage
	rows, err := s.h.db.Query(ctx, `
		SELECT d.id::text, d.lineage_id::text, m.code, m.lineage_id::text
		FROM model.dimension_def d LEFT JOIN model.dimension_member m ON m.dimension_id = d.id
		WHERE d.id = ANY($1::uuid[])`, dimIDs)
	if err != nil {
		return fmt.Errorf("read the lineage of the dimensions: %w", err)
	}
	for rows.Next() {
		var dimID, dimLin string
		var code, memLin *string
		if err := rows.Scan(&dimID, &dimLin, &code, &memLin); err != nil {
			rows.Close()
			return err
		}
		dimLineage[dimID] = dimLin
		if code != nil && memLin != nil {
			if memberLineage[dimID] == nil {
				memberLineage[dimID] = map[string]string{}
			}
			memberLineage[dimID][*code] = *memLin
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out.Time.LineageID = dimLineage[out.Time.DimensionID]
	for i := range out.Time.Periods {
		out.Time.Periods[i].LineageID = memberLineage[out.Time.DimensionID][out.Time.Periods[i].Code]
	}
	for i := range out.Dimensions {
		d := &out.Dimensions[i]
		d.LineageID = dimLineage[d.ID]
		for j := range d.Members {
			d.Members[j].LineageID = memberLineage[d.ID][d.Members[j].Code]
		}
	}

	type metricRow struct {
		id, lineage string
		formula     *string
	}
	byName := map[string]metricRow{}
	byID := map[string]metricRow{}
	mrows, err := s.h.db.Query(ctx, `
		SELECT id::text, lower(name), lineage_id::text, NULLIF(formula, '')
		FROM model.metric_def WHERE revision_id = $1::uuid`, out.RevisionID)
	if err != nil {
		return fmt.Errorf("read the metrics' formulas: %w", err)
	}
	for mrows.Next() {
		var m metricRow
		var name string
		if err := mrows.Scan(&m.id, &name, &m.lineage, &m.formula); err != nil {
			mrows.Close()
			return err
		}
		byName[name] = m
		byID[m.id] = m
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return err
	}
	inRead := map[string]bool{}
	for _, m := range out.Metrics {
		inRead[m.ID] = true
	}
	refsOf := func(id string) []string {
		m, ok := byID[id]
		if !ok || m.formula == nil {
			return nil
		}
		names, err := formula.ExtractRefs(*m.formula)
		if err != nil {
			return nil
		}
		var ids []string
		for _, n := range names {
			if dep, ok := byName[strings.ToLower(n)]; ok && dep.id != id {
				ids = append(ids, dep.id)
			}
		}
		return ids
	}
	for i := range out.Metrics {
		m := &out.Metrics[i]
		m.LineageID = byID[m.ID].lineage
		seen := map[string]bool{m.ID: true}
		queue := refsOf(m.ID)
		var deps []string
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			if seen[id] {
				continue
			}
			seen[id] = true
			if inRead[id] {
				deps = append(deps, id)
			}
			queue = append(queue, refsOf(id)...)
		}
		sort.Strings(deps)
		m.DependsOn = deps
	}
	return nil
}

type changesReq struct {
	Spec        services.SeriesSpec `json:"spec"`
	ETag        string              `json:"etag"`
	WaitSeconds int                 `json:"wait_seconds"`
}

// changesRoute tells whether anything a read answers for changed since it
// was made: the check a dashboard's poll gets (read_etag.go,
// grid_change_scope.go), answered "not modified" from what the read kept, so
// waiting costs no read of the values. It looks again every half second for
// up to wait_seconds.
func (s *Services) changesRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	var req changesReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	if req.ETag == "" {
		jsonErr(w, errors.New("etag is required: the one the read answered"), http.StatusBadRequest)
		return
	}
	_, plan, err := s.planSeries(hj, req.Spec)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	q := seriesQuery(req.Spec, plan)
	wait := min(max(time.Duration(req.WaitSeconds)*time.Second, 0), services.LongestWait)
	deadline := time.Now().Add(wait)
	for {
		resp, err := s.readAs(hj, url.Values(cloneValues(q)), req.ETag)
		if err != nil {
			jsonErr(w, err, http.StatusGatewayTimeout)
			return
		}
		switch resp.Status {
		case http.StatusNotModified:
		case http.StatusOK:
			jsonOK(w, map[string]any{"changed": true, "etag": resp.Header.Get("ETag")})
			return
		default:
			writeStatusErr(w, readStatusErr(resp))
			return
		}
		if time.Now().After(deadline) {
			jsonOK(w, map[string]any{"changed": false, "etag": req.ETag})
			return
		}
		select {
		case <-hj.ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func cloneValues(v url.Values) map[string][]string {
	out := make(map[string][]string, len(v))
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

// writeStatusErr answers a *statusError with its status, anything else 500.
func writeStatusErr(w http.ResponseWriter, err error) {
	var se *statusError
	if errors.As(err, &se) {
		jsonErr(w, errors.New(se.msg), se.status)
		return
	}
	if errors.Is(err, errGridNotFound) {
		jsonErr(w, err, http.StatusNotFound)
		return
	}
	jsonErr(w, err, http.StatusInternalServerError)
}

// ── jobs stored by the gateway ──────────────────────────────────────────────

// errServiceUnavailable refuses a job its service cannot take now.
type errServiceUnavailable struct{ st ServiceStatus }

func (e errServiceUnavailable) Error() string { return e.st.Message + " Nothing was started." }

// Enqueue stores a job for the person a, in ctx's database, and tells the
// workers. A service that is not installed, or not running, refuses it
// (errServiceUnavailable) unless queueWhenStopped: a schedule's job waits
// for the service to return, and says so.
func (s *Services) Enqueue(ctx context.Context, a *actor, n services.NewJob, queueWhenStopped bool) (*services.Job, error) {
	st := s.Status(ctx, n.Service)
	if st.State == "not_installed" || (st.State != "running" && !queueWhenStopped) {
		return nil, errServiceUnavailable{st: st}
	}
	var sub string
	err := s.h.db.QueryRow(ctx, `SELECT COALESCE(keycloak_sub, '') FROM identity.user WHERE id = $1::uuid AND NOT stand_in`, a.UserID).Scan(&sub)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && sub == "") {
		return nil, &statusError{status: http.StatusForbidden, msg: "a job runs as a person of this workspace: your account is not one here"}
	}
	if err != nil {
		return nil, err
	}
	n.RequestedBy, n.Subject = a.UserID, sub
	if err := s.h.attachRemote(ctx, &n); err != nil {
		return nil, err
	}
	if n.Requires == nil {
		n.Requires = services.RequiredMethods(n.Kind, n.Input)
	}
	store := services.NewStore(s.h.db.For(ctx))
	if n.IdempotencyKey != "" {
		// Asked again: the same job, before any quota (a retry at the limit
		// gets its job back).
		job, err := store.ByKey(ctx, n)
		if err == nil {
			return job, nil
		}
		if errors.Is(err, services.ErrKeyReused) {
			return nil, &statusError{status: http.StatusConflict, msg: err.Error()}
		}
		if !errors.Is(err, services.ErrNotFound) {
			return nil, err
		}
	}
	customerID := s.h.customerOfApplication(ctx, n.ApplicationID)
	mine, all, err := store.OpenCount(ctx, n.Service, a.UserID, customerID)
	if err != nil {
		return nil, err
	}
	perUser, perTenant, err := s.limitsFor(ctx, store, customerID, n.Service)
	if err != nil {
		return nil, err
	}
	if limit := perUser; mine >= limit && !automatedCallers[n.TriggerType] {
		count, when := openJobs(n.Service, mine)
		return nil, &statusError{status: http.StatusTooManyRequests, msg: fmt.Sprintf(
			"you have %s waiting or running, the most one person may have; start this one %s", count, when)}
	}
	if limit := perTenant; all >= limit {
		count, when := openJobs(n.Service, all)
		return nil, &statusError{status: http.StatusTooManyRequests, msg: fmt.Sprintf(
			"this workspace has %s waiting or running, the most it may have; start this one %s", count, when)}
	}
	job, err := store.Create(ctx, n)
	if errors.Is(err, services.ErrKeyReused) {
		return nil, &statusError{status: http.StatusConflict, msg: err.Error()}
	}
	if err != nil {
		return nil, err
	}
	if job.Reused {
		return job, nil
	}
	if cid := tenantdb.TenantFrom(ctx); cid != "" && s.h.db.Router() != nil {
		if err := s.presence.Hint(ctx, cid, n.Service); err != nil {
			s.log.Error().Err(err).Str("job", job.ID).Msg("a stored job's hint could not be written: it waits for the gateway's next start")
		}
	}
	s.mu.Lock()
	close(s.queued)
	s.queued = make(chan struct{})
	s.mu.Unlock()
	return job, nil
}

// RehintAll writes the hint of every service with an open job in pool's
// database: at start, so a job whose hint was lost (the gateway stopped
// between storing it and writing the hint) is found.
func (s *Services) RehintAll(ctx context.Context, pool *pgxpool.Pool, customerID string) {
	if s == nil || s.presence == nil || customerID == "" {
		return
	}
	open, err := services.NewStore(pool).OpenServices(ctx)
	if err != nil {
		return
	}
	for _, svc := range open {
		_ = s.presence.Hint(ctx, customerID, svc)
	}
}
