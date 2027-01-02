// Package services keeps the work the gateway gives its optional services,
// the Forecasting Engine and the AI Advisor (docs/ADVISOR_FORECASTING_PLAN.md,
// "Live data, no copy"), and what it knows of their workers.
//
// Neither service has a database. A worker asks the gateway for the next job,
// reads the job's data through the gateway as the person the job runs for,
// and gives the result back. This package is the storage under that:
//
//   - Store: one database's jobs (service.job, migration 227). A tenant's
//     jobs are in its own database.
//   - Presence: the control database's record of the workers that asked for
//     work lately (platform.service_worker), and of the tenant databases that
//     hold open jobs (platform.service_job_hint).
//   - Grant: the signed note naming what one run may do, as whom.
package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The services the gateway gives work to.
const (
	Forecasting = "forecasting"
	Advisor     = "advisor"
)

// Known reports whether name is one of the services.
func Known(name string) bool { return name == Forecasting || name == Advisor }

// Job statuses.
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Final reports whether status is one a job ends in.
func Final(status string) bool {
	return status == StatusSucceeded || status == StatusFailed || status == StatusCancelled
}

// Error codes a job can end with, besides the worker's own.
const (
	// ErrCodeWorkerLost: the workers holding the job stopped max_attempts
	// times before finishing it.
	ErrCodeWorkerLost = "worker_lost"
)

// Job is one piece of work for a service.
type Job struct {
	ID              string          `json:"id"`
	Service         string          `json:"service"`
	Kind            string          `json:"kind"`
	ApplicationID   string          `json:"application_id"`
	ModelID         string          `json:"model_id"`
	RevisionID      string          `json:"revision_id,omitempty"`
	RequestedBy     string          `json:"requested_by"`
	Subject         string          `json:"-"`
	Actions         []string        `json:"actions"`
	TriggerType     string          `json:"trigger_type"`
	Input           json.RawMessage `json:"input"`
	Status          string          `json:"status"`
	CancelRequested bool            `json:"cancel_requested"`
	ClaimedBy       string          `json:"claimed_by,omitempty"`
	LeaseUntil      *time.Time      `json:"lease_until,omitempty"`
	AttemptCount    int             `json:"attempt_count"`
	MaxAttempts     int             `json:"max_attempts"`
	Progress        json.RawMessage `json:"progress,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	ErrorCode       string          `json:"error_code,omitempty"`
	Error           string          `json:"error,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	StartedAt       *time.Time      `json:"started_at,omitempty"`
	FinishedAt      *time.Time      `json:"finished_at,omitempty"`
	IdempotencyKey  string          `json:"idempotency_key,omitempty"`
	SourceWidgetID  string          `json:"source_widget_id,omitempty"`
	// Requires: the methods it needs; only a worker holding all of them
	// claims it.
	Requires []string `json:"requires,omitempty"`
	// Applications: where its result was saved, oldest first.
	Applications json.RawMessage `json:"applications,omitempty"`
	// FollowUp: what the gateway does once the job ends (an automation's
	// job); FollowUpState '' (none), pending, running, done or failed, and
	// FollowUpNote what came of it.
	FollowUp      json.RawMessage `json:"follow_up,omitempty"`
	FollowUpState string          `json:"follow_up_state,omitempty"`
	FollowUpNote  string          `json:"follow_up_note,omitempty"`
	// DataReadAt: when its worker last read the model's values (NoteRead);
	// the data its result learnt from is as of then. RevisionName names
	// RevisionID.
	DataReadAt   *time.Time `json:"data_read_at,omitempty"`
	RevisionName string     `json:"revision_name,omitempty"`
	// ReadSpec, ReadTag and ReadDigest: what that read asked, its tag and a
	// digest of its values, so a save can check whether they changed.
	ReadSpec   json.RawMessage `json:"-"`
	ReadTag    string          `json:"-"`
	ReadDigest string          `json:"-"`
	// Reused: Create found this job under the same idempotency key.
	Reused bool `json:"-"`
}

// NewJob is what Create stores.
type NewJob struct {
	Service, Kind                      string
	ApplicationID, ModelID, RevisionID string
	RequestedBy, Subject               string
	Actions                            []string
	TriggerType                        string
	Input                              json.RawMessage
	MaxAttempts                        int
	// IdempotencyKey: the same person creating a job of the same service
	// with the same key gets the first one back.
	IdempotencyKey string
	// SourceWidgetID: the dashboard widget it was started from.
	SourceWidgetID string
	// Requires: the methods it needs (Enqueue fills it from the input).
	Requires []string
	// FollowUp: what the gateway does once the job ends.
	FollowUp json.RawMessage
}

// Store keeps one database's jobs.
type Store struct{ db *pgxpool.Pool }

// NewStore returns the store of pool's jobs.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{db: pool} }

// Pool is the database the store keeps its jobs in.
func (s *Store) Pool() *pgxpool.Pool { return s.db }

const jobColumns = `id::text, service, kind, application_id::text, model_id::text, COALESCE(revision_id::text, ''),
	requested_by::text, subject, actions, trigger_type, input, status, cancel_requested, COALESCE(claimed_by, ''),
	lease_until, attempt_count, max_attempts, progress, result, COALESCE(error_code, ''), COALESCE(error, ''),
	created_at, started_at, finished_at, COALESCE(idempotency_key, ''), COALESCE(source_widget_id::text, ''), requires, applications,
	follow_up, follow_up_state, COALESCE(follow_up_note, ''), data_read_at, read_spec, COALESCE(read_tag, ''), COALESCE(read_digest, ''),
	COALESCE((SELECT rv.name FROM model.revision rv WHERE rv.id = job.revision_id), '')`

// jobListColumns are jobColumns without the result, which a forecast's can
// make megabytes: a list says how each job went, Get gives its result.
var jobListColumns = strings.Replace(jobColumns, "progress, result,", "progress, NULL::jsonb,", 1)

func scanJob(row pgx.Row) (*Job, error) {
	var j Job
	var progress, result, apps, follow []byte
	err := row.Scan(&j.ID, &j.Service, &j.Kind, &j.ApplicationID, &j.ModelID, &j.RevisionID,
		&j.RequestedBy, &j.Subject, &j.Actions, &j.TriggerType, &j.Input, &j.Status, &j.CancelRequested, &j.ClaimedBy,
		&j.LeaseUntil, &j.AttemptCount, &j.MaxAttempts, &progress, &result, &j.ErrorCode, &j.Error,
		&j.CreatedAt, &j.StartedAt, &j.FinishedAt, &j.IdempotencyKey, &j.SourceWidgetID, &j.Requires, &apps,
		&follow, &j.FollowUpState, &j.FollowUpNote, &j.DataReadAt, &j.ReadSpec, &j.ReadTag, &j.ReadDigest, &j.RevisionName)
	if err != nil {
		return nil, err
	}
	if len(progress) > 0 {
		j.Progress = progress
	}
	if len(apps) > 0 && string(apps) != "[]" {
		j.Applications = apps
	}
	if len(result) > 0 {
		j.Result = result
	}
	if len(follow) > 0 {
		j.FollowUp = follow
	}
	return &j, nil
}

// ErrNotFound: no such job in this database.
var ErrNotFound = errors.New("no such job")

// Create stores a queued job and returns it.
func (s *Store) Create(ctx context.Context, n NewJob) (*Job, error) {
	if !Known(n.Service) {
		return nil, fmt.Errorf("unknown service %q", n.Service)
	}
	if len(n.Actions) == 0 {
		n.Actions = []string{"read"}
	}
	if n.TriggerType == "" {
		n.TriggerType = "api"
	}
	if len(n.Input) == 0 {
		n.Input = json.RawMessage(`{}`)
	}
	if n.MaxAttempts <= 0 {
		n.MaxAttempts = 3
	}
	j, err := scanJob(s.db.QueryRow(ctx, `
		INSERT INTO service.job (service, kind, application_id, model_id, revision_id, requested_by, subject,
		                         actions, trigger_type, input, max_attempts, idempotency_key, source_widget_id,
		                         follow_up, follow_up_state, requires)
		VALUES ($1, $2, $3::uuid, $4::uuid, NULLIF($5, '')::uuid, $6::uuid, $7, $8, $9, $10, $11, NULLIF($12, ''), NULLIF($13, '')::uuid,
		        $14::jsonb, CASE WHEN $14::jsonb IS NULL THEN '' ELSE 'pending' END,
		        COALESCE($15::text[], '{}'))
		ON CONFLICT (requested_by, service, idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		RETURNING `+jobColumns,
		n.Service, n.Kind, n.ApplicationID, n.ModelID, n.RevisionID, n.RequestedBy, n.Subject,
		n.Actions, n.TriggerType, n.Input, n.MaxAttempts, n.IdempotencyKey, n.SourceWidgetID, nullJSON(n.FollowUp), n.Requires))
	if !errors.Is(err, pgx.ErrNoRows) || n.IdempotencyKey == "" {
		return j, err
	}
	return s.ByKey(ctx, n)
}

// ByKey returns the job n's person created before with n's idempotency key
// (Reused set), ErrNotFound when there is none, or ErrKeyReused when that
// job was another request: never a job the caller did not ask for.
func (s *Store) ByKey(ctx context.Context, n NewJob) (*Job, error) {
	if len(n.Input) == 0 {
		n.Input = json.RawMessage(`{}`)
	}
	j, err := scanJob(s.db.QueryRow(ctx, `SELECT `+jobColumns+` FROM service.job
		WHERE requested_by = $1::uuid AND service = $2 AND idempotency_key = $3`, n.RequestedBy, n.Service, n.IdempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var same bool
	if err := s.db.QueryRow(ctx, `SELECT kind = $2 AND model_id = $3::uuid AND revision_id IS NOT DISTINCT FROM NULLIF($4, '')::uuid
		AND input = $5::jsonb FROM service.job WHERE id = $1::uuid`, j.ID, n.Kind, n.ModelID, n.RevisionID, n.Input).Scan(&same); err != nil {
		return nil, err
	}
	if !same {
		return nil, ErrKeyReused
	}
	j.Reused = true
	return j, nil
}

// ErrKeyReused: an idempotency key the person used for another request.
var ErrKeyReused = errors.New("this idempotency key was used for another request")

// OpenCount counts the open jobs of service: requestedBy's, and those of
// everyone in tenant customerID.
func (s *Store) OpenCount(ctx context.Context, service, requestedBy, customerID string) (mine, all int, err error) {
	// Only customerID's jobs: with one database for every tenant, the
	// others' are there too.
	err = s.db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE j.requested_by = $2::uuid), count(*)
		FROM service.job j
		JOIN core.application a ON a.id = j.application_id
		LEFT JOIN core.workspace w ON w.id = a.workspace_id
		WHERE j.service = $1 AND j.status IN ('queued', 'running')
		  AND COALESCE(a.customer_id, w.customer_id) = $3::uuid`, service, requestedBy, customerID).Scan(&mine, &all)
	return mine, all, err
}

// Limits are a tenant's own limits on its open jobs of a service; nil is the
// installation's.
type Limits struct {
	PerUser   *int `json:"max_open_per_user"`
	PerTenant *int `json:"max_open_per_tenant"`
}

// LimitsOf returns customerID's own limits on service's open jobs.
func (s *Store) LimitsOf(ctx context.Context, customerID, service string) (Limits, error) {
	var l Limits
	err := s.db.QueryRow(ctx, `SELECT max_open_per_user, max_open_per_tenant FROM service.job_limit
		WHERE customer_id = $1::uuid AND service = $2`, customerID, service).Scan(&l.PerUser, &l.PerTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return Limits{}, nil
	}
	return l, err
}

// SetLimits keeps customerID's own limits on service's open jobs; with
// neither set, the tenant goes back to the installation's.
func (s *Store) SetLimits(ctx context.Context, customerID, service, by string, l Limits) error {
	if l.PerUser == nil && l.PerTenant == nil {
		_, err := s.db.Exec(ctx, `DELETE FROM service.job_limit WHERE customer_id = $1::uuid AND service = $2`, customerID, service)
		return err
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO service.job_limit (customer_id, service, max_open_per_user, max_open_per_tenant, updated_by)
		VALUES ($1::uuid, $2, $3, $4, NULLIF($5, '')::uuid)
		ON CONFLICT (customer_id, service) DO UPDATE SET max_open_per_user = EXCLUDED.max_open_per_user,
			max_open_per_tenant = EXCLUDED.max_open_per_tenant, updated_at = now(), updated_by = EXCLUDED.updated_by`,
		customerID, service, l.PerUser, l.PerTenant, by)
	return err
}

// Get returns one job.
func (s *Store) Get(ctx context.Context, id string) (*Job, error) {
	j, err := scanJob(s.db.QueryRow(ctx, `SELECT `+jobColumns+` FROM service.job WHERE id = $1::uuid`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

// List returns a model's latest jobs, newest first.
func (s *Store) List(ctx context.Context, modelID string, limit int) ([]*Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(ctx, `SELECT `+jobListColumns+` FROM service.job
		WHERE model_id = $1::uuid ORDER BY created_at DESC LIMIT $2`, modelID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListStartedBy returns requestedBy's latest jobs of service and kind in a
// model started from dashboard widgets, newest first, without results: from
// any widget when widgetID is empty (a Forecast widget's: a widget's id
// changes with each revision, a person's history does not), else from that
// widget only (an Optimisation widget's: each widget is its own
// optimisation).
func (s *Store) ListStartedBy(ctx context.Context, service, kind, modelID, requestedBy, widgetID string, limit int) ([]*Job, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.Query(ctx, `SELECT `+jobListColumns+` FROM service.job
		WHERE service = $1 AND kind = $5 AND model_id = $2::uuid AND requested_by = $3::uuid AND source_widget_id IS NOT NULL
		  AND ($6 = '' OR source_widget_id = NULLIF($6, '')::uuid)
		ORDER BY created_at DESC LIMIT $4`, service, modelID, requestedBy, limit, kind, widgetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// NoteRead keeps a job's worker's last read of the model's values: now,
// what it asked, the read's tag and the digest of its values.
func (s *Store) NoteRead(ctx context.Context, id string, spec json.RawMessage, tag, digest string) error {
	_, err := s.db.Exec(ctx, `UPDATE service.job SET data_read_at = now(), read_spec = $2::jsonb, read_tag = NULLIF($3, ''),
		read_digest = NULLIF($4, '') WHERE id = $1::uuid`, id, nullJSON(spec), tag, digest)
	return err
}

// AddApplication records that a finished job's result was saved somewhere.
func (s *Store) AddApplication(ctx context.Context, id string, application json.RawMessage) error {
	_, err := s.db.Exec(ctx, `UPDATE service.job SET applications = applications || jsonb_build_array($2::jsonb)
		WHERE id = $1::uuid`, id, []byte(application))
	return err
}

func interval(d time.Duration) string { return fmt.Sprintf("%d milliseconds", d.Milliseconds()) }

// Claim gives workerID the oldest job of service that is waiting, or whose
// holder's lease ran out, for leaseFor. nil: there is none. A job whose
// holders stopped max_attempts times is failed instead of given out again,
// and one cancelled while its holder was gone is cancelled.
// offers is what the worker's library holds: it claims only jobs requiring
// nothing else. nil (a worker that did not say) claims any job.
func (s *Store) Claim(ctx context.Context, service, workerID string, leaseFor time.Duration, offers []string) (*Job, error) {
	for {
		j, retry, err := s.claimOne(ctx, service, workerID, leaseFor, offers)
		if err != nil || !retry {
			return j, err
		}
	}
}

func (s *Store) claimOne(ctx context.Context, service, workerID string, leaseFor time.Duration, offers []string) (*Job, bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id, status string
	var cancel bool
	var attempts, maxAttempts int
	// Tenants take turns: each tenant's oldest waiting job is a candidate,
	// the tenant served longest ago (or never) first, then the older job. In
	// one shared database this keeps one tenant's queue from holding up
	// another's; in a tenant's own database it is the oldest job first.
	err = tx.QueryRow(ctx, `
		WITH firsts AS (
			SELECT DISTINCT ON (a.customer_id) j.id, j.created_at, a.customer_id
			FROM service.job j LEFT JOIN core.application a ON a.id = j.application_id
			WHERE j.service = $1
			  AND (j.status = 'queued' OR (j.status = 'running' AND j.lease_until < now()))
			  AND ($2::text[] IS NULL OR j.requires <@ $2::text[])
			ORDER BY a.customer_id, j.created_at
		), turns AS (
			SELECT f.id, row_number() OVER (ORDER BY t.last_claimed_at NULLS FIRST, f.created_at) AS turn
			FROM firsts f LEFT JOIN service.job_turn t ON t.service = $1 AND t.customer_id = f.customer_id
		)
		SELECT j.id::text, j.status, j.cancel_requested, j.attempt_count, j.max_attempts
		FROM service.job j JOIN turns USING (id)
		WHERE j.status = 'queued' OR (j.status = 'running' AND j.lease_until < now())
		ORDER BY turns.turn
		FOR UPDATE OF j SKIP LOCKED
		LIMIT 1`, service, offers).Scan(&id, &status, &cancel, &attempts, &maxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	switch {
	case cancel:
		if _, err := tx.Exec(ctx, `UPDATE service.job SET status = 'cancelled', finished_at = now(), lease_until = NULL
			WHERE id = $1::uuid`, id); err != nil {
			return nil, false, err
		}
		return nil, true, tx.Commit(ctx)
	case status == StatusRunning && attempts >= maxAttempts:
		if _, err := tx.Exec(ctx, `UPDATE service.job SET status = 'failed', finished_at = now(), lease_until = NULL,
			error_code = $2, error = $3 WHERE id = $1::uuid`, id, ErrCodeWorkerLost,
			fmt.Sprintf("the service stopped %d times while running this job", attempts)); err != nil {
			return nil, false, err
		}
		return nil, true, tx.Commit(ctx)
	}
	j, err := scanJob(tx.QueryRow(ctx, `
		UPDATE service.job
		SET status = 'running', claimed_by = $2, lease_until = now() + $3::interval,
		    attempt_count = attempt_count + 1, started_at = COALESCE(started_at, now()), progress = NULL
		WHERE id = $1::uuid
		RETURNING `+jobColumns, id, workerID, interval(leaseFor)))
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO service.job_turn (service, customer_id, last_claimed_at)
		SELECT $1, a.customer_id, clock_timestamp() FROM core.application a WHERE a.id = $2::uuid
		ON CONFLICT (service, customer_id) DO UPDATE SET last_claimed_at = EXCLUDED.last_claimed_at`, service, j.ApplicationID); err != nil {
		return nil, false, err
	}
	return j, false, tx.Commit(ctx)
}

// Release hands a claimed job back unstarted (the worker it was meant for
// went away before it was given), without counting the attempt.
func (s *Store) Release(ctx context.Context, id, workerID string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE service.job SET status = 'queued', claimed_by = NULL, lease_until = NULL,
		       attempt_count = greatest(attempt_count - 1, 0)
		WHERE id = $1::uuid AND claimed_by = $2 AND status = 'running'`, id, workerID)
	return err
}

// ErrNotHeld: the job is not held by this worker any more (its lease ran out
// and another took it, it was finished, or it never was).
var ErrNotHeld = errors.New("this worker does not hold the job")

// Renew extends workerID's lease of a job it holds and records its progress
// (nil keeps the last). It answers whether the job was asked to stop.
func (s *Store) Renew(ctx context.Context, id, workerID string, leaseFor time.Duration, progress json.RawMessage) (cancel bool, err error) {
	err = s.db.QueryRow(ctx, `
		UPDATE service.job SET lease_until = now() + $3::interval, progress = COALESCE($4, progress)
		WHERE id = $1::uuid AND claimed_by = $2 AND status = 'running'
		RETURNING cancel_requested`, id, workerID, interval(leaseFor), nullJSON(progress)).Scan(&cancel)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotHeld
	}
	return cancel, err
}

// Holds reports whether workerID holds the running job id.
func (s *Store) Holds(ctx context.Context, id, workerID string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service.job
		WHERE id = $1::uuid AND claimed_by = $2 AND status = 'running')`, id, workerID).Scan(&ok)
	return ok, err
}

// Outcome is how a worker ends a job.
type Outcome struct {
	Status    string // succeeded | failed | cancelled
	Result    json.RawMessage
	ErrorCode string
	Error     string
}

// ErrAlreadyFinished: the job ended already, with another outcome.
var ErrAlreadyFinished = errors.New("the job has finished already")

// Finish ends a job workerID holds, once. Sending the same outcome again (an
// answer lost on the way back) is accepted and changes nothing; a worker that
// lost the job — its lease ran out and another holds it — is refused
// (ErrNotHeld), so a job has one result.
func (s *Store) Finish(ctx context.Context, id, workerID string, o Outcome) (*Job, error) {
	if !Final(o.Status) {
		return nil, fmt.Errorf("a job ends succeeded, failed or cancelled, not %q", o.Status)
	}
	if len(o.Error) > 2000 {
		o.Error = o.Error[:2000]
	}
	j, err := scanJob(s.db.QueryRow(ctx, `
		UPDATE service.job SET status = $3, result = $4, error_code = NULLIF($5, ''), error = NULLIF($6, ''),
		       finished_at = now(), lease_until = NULL
		WHERE id = $1::uuid AND claimed_by = $2 AND status = 'running'
		RETURNING `+jobColumns, id, workerID, o.Status, nullJSON(o.Result), o.ErrorCode, o.Error))
	if err == nil {
		return j, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	cur, gerr := s.Get(ctx, id)
	if gerr != nil {
		return nil, gerr
	}
	if cur.ClaimedBy == workerID && cur.Status == o.Status && Final(cur.Status) {
		return cur, nil // the same answer again
	}
	if Final(cur.Status) && cur.ClaimedBy == workerID {
		return cur, ErrAlreadyFinished
	}
	return cur, ErrNotHeld
}

// Cancel asks a job to stop: a waiting one is cancelled at once, a running
// one when its worker next renews its lease, or when it is next claimed if
// its worker is gone.
func (s *Store) Cancel(ctx context.Context, id string) (*Job, error) {
	j, err := scanJob(s.db.QueryRow(ctx, `
		UPDATE service.job
		SET cancel_requested = true,
		    status = CASE WHEN status = 'queued' THEN 'cancelled' ELSE status END,
		    finished_at = CASE WHEN status = 'queued' THEN now() ELSE finished_at END
		WHERE id = $1::uuid
		RETURNING `+jobColumns, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

// HasOpen reports whether service has a job here that is waiting or running.
func (s *Store) HasOpen(ctx context.Context, service string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service.job
		WHERE service = $1 AND status IN ('queued', 'running'))`, service).Scan(&ok)
	return ok, err
}

// OpenServices lists the services with a job here that is waiting or running.
func (s *Store) OpenServices(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT service FROM service.job WHERE status IN ('queued', 'running')`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Waiting counts a service's jobs here that wait for a worker.
func (s *Store) Waiting(ctx context.Context, service string) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM service.job WHERE service = $1 AND status = 'queued'`, service).Scan(&n)
	return n, err
}

func nullJSON(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return []byte(b)
}

// ── follow-ups ──────────────────────────────────────────────────────────────

// followUpStale is how long a follow-up stays taken: one whose gateway
// stopped while doing it is done again after this.
const followUpStale = 10 * time.Minute

// EndedWithFollowUp lists the jobs here that ended and whose follow-up waits
// (or was taken longer ago than followUpStale), oldest first.
func (s *Store) EndedWithFollowUp(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text FROM service.job
		WHERE status IN ('succeeded', 'failed', 'cancelled')
		  AND (follow_up_state = 'pending' OR (follow_up_state = 'running' AND follow_up_at < now() - $1::interval))
		ORDER BY created_at LIMIT $2`, interval(followUpStale), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// NextFollowUpAt is when this database next has a follow-up to do: now when
// one waits, when a taken one goes stale, the zero time when there is none.
// A quiet tenant's loops are woken for it then.
func (s *Store) NextFollowUpAt(ctx context.Context) (time.Time, error) {
	var next *time.Time
	err := s.db.QueryRow(ctx, `
		SELECT min(CASE WHEN follow_up_state = 'pending' THEN now() ELSE follow_up_at + $1::interval END)
		FROM service.job
		WHERE status IN ('succeeded', 'failed', 'cancelled') AND follow_up_state IN ('pending', 'running')`, interval(followUpStale)).Scan(&next)
	if err != nil || next == nil {
		return time.Time{}, err
	}
	return *next, nil
}

// TakeFollowUp takes an ended job's follow-up for this gateway: false when
// another took it, or it is done.
func (s *Store) TakeFollowUp(ctx context.Context, id string) (*Job, bool, error) {
	j, err := scanJob(s.db.QueryRow(ctx, `
		UPDATE service.job SET follow_up_state = 'running', follow_up_at = now()
		WHERE id = $1::uuid AND status IN ('succeeded', 'failed', 'cancelled')
		  AND (follow_up_state = 'pending' OR (follow_up_state = 'running' AND follow_up_at < now() - $2::interval))
		RETURNING `+jobColumns, id, interval(followUpStale)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	return j, err == nil, err
}

// EndFollowUp records what came of a job's follow-up: done or failed, and why.
func (s *Store) EndFollowUp(ctx context.Context, id string, ok bool, note string) error {
	state := "done"
	if !ok {
		state = "failed"
	}
	if len(note) > 2000 {
		note = note[:2000]
	}
	_, err := s.db.Exec(ctx, `UPDATE service.job SET follow_up_state = $2, follow_up_at = now(), follow_up_note = NULLIF($3, '')
		WHERE id = $1::uuid`, id, state, note)
	return err
}

// ── accuracy ────────────────────────────────────────────────────────────────

// Accuracy is the latest measurement of a saved forecast against actuals.
type Accuracy struct {
	JobID       string          `json:"job_id"`
	MeasuredAt  time.Time       `json:"measured_at"`
	ReadETag    string          `json:"-"`
	Measurement json.RawMessage `json:"measurement"`
}

// AccuracyOf returns the measurements of jobs, by job id.
func (s *Store) AccuracyOf(ctx context.Context, jobIDs []string) (map[string]Accuracy, error) {
	rows, err := s.db.Query(ctx, `SELECT job_id::text, measured_at, COALESCE(read_etag, ''), measurement
		FROM service.forecast_accuracy WHERE job_id = ANY($1::uuid[])`, jobIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Accuracy{}
	for rows.Next() {
		var a Accuracy
		if err := rows.Scan(&a.JobID, &a.MeasuredAt, &a.ReadETag, &a.Measurement); err != nil {
			return nil, err
		}
		out[a.JobID] = a
	}
	return out, rows.Err()
}

// SetAccuracy keeps a job's latest measurement, and says when it was made.
func (s *Store) SetAccuracy(ctx context.Context, jobID, modelID, etag string, measurement json.RawMessage) (time.Time, error) {
	var at time.Time
	err := s.db.QueryRow(ctx, `
		INSERT INTO service.forecast_accuracy (job_id, model_id, read_etag, measurement)
		VALUES ($1::uuid, $2::uuid, NULLIF($3, ''), $4)
		ON CONFLICT (job_id) DO UPDATE SET measured_at = now(), read_etag = EXCLUDED.read_etag, measurement = EXCLUDED.measurement
		RETURNING measured_at`,
		jobID, modelID, etag, []byte(measurement)).Scan(&at)
	return at, err
}

// Saved lists a model's forecasting jobs whose result was saved, newest
// first, without results.
func (s *Store) Saved(ctx context.Context, modelID string, limit int) ([]*Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(ctx, `SELECT `+jobListColumns+` FROM service.job
		WHERE model_id = $1::uuid AND service = 'forecasting' AND status = 'succeeded' AND applications <> '[]'::jsonb
		ORDER BY created_at DESC LIMIT $2`, modelID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
