package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// StoppedAfter is how long a service goes unseen before it is reported as
// stopped. A worker asks for work at least every LongestWait, so a running
// one is seen well inside it.
const StoppedAfter = time.Minute

// LongestWait is the longest a worker's request for work is held open.
const LongestWait = 25 * time.Second

// Presence is the control database's record of the services' workers, and of
// the tenant databases holding open jobs.
type Presence struct{ control *pgxpool.Pool }

// NewPresence returns the presence kept in control.
func NewPresence(control *pgxpool.Pool) *Presence { return &Presence{control: control} }

// Seen records that a worker of service asked for work.
func (p *Presence) Seen(ctx context.Context, service, workerID, version string, info json.RawMessage) error {
	if len(info) == 0 {
		info = json.RawMessage(`{}`)
	}
	_, err := p.control.Exec(ctx, `
		INSERT INTO platform.service_worker (service, worker_id, version, info)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (service, worker_id) DO UPDATE
		SET version = EXCLUDED.version, info = EXCLUDED.info, last_seen_at = now()`,
		service, workerID, version, []byte(info))
	return err
}

// Worker is one worker of a service.
type Worker struct {
	ID         string          `json:"id"`
	Version    string          `json:"version"`
	Info       json.RawMessage `json:"info"`
	FirstSeen  time.Time       `json:"first_seen_at"`
	LastSeen   time.Time       `json:"last_seen_at"`
	SecondsAgo int             `json:"seconds_ago"`
}

// Workers lists service's workers seen within the last hour, latest first;
// running is how many were seen within StoppedAfter.
func (p *Presence) Workers(ctx context.Context, service string) (workers []Worker, running int, err error) {
	rows, err := p.control.Query(ctx, `
		SELECT worker_id, version, info, first_seen_at, last_seen_at,
		       extract(epoch FROM now() - last_seen_at)::int
		FROM platform.service_worker
		WHERE service = $1 AND last_seen_at > now() - interval '1 hour'
		ORDER BY last_seen_at DESC`, service)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var w Worker
		var info []byte
		if err := rows.Scan(&w.ID, &w.Version, &info, &w.FirstSeen, &w.LastSeen, &w.SecondsAgo); err != nil {
			return nil, 0, err
		}
		w.Info = info
		if time.Duration(w.SecondsAgo)*time.Second < StoppedAfter {
			running++
		}
		workers = append(workers, w)
	}
	return workers, running, rows.Err()
}

// KeepCatalogue stores what a worker can do, once per distinct content
// (digest: its SHA-256, hex).
func (p *Presence) KeepCatalogue(ctx context.Context, service, digest string, catalogue json.RawMessage) error {
	_, err := p.control.Exec(ctx, `
		INSERT INTO platform.service_catalogue (service, digest, catalogue) VALUES ($1, $2, $3)
		ON CONFLICT (service, digest) DO NOTHING`, service, digest, []byte(catalogue))
	return err
}

// RunningCatalogue is the catalogue of some of service's running workers.
type RunningCatalogue struct {
	Digest    string          `json:"digest"`
	Version   string          `json:"version"`
	Workers   int             `json:"workers"`
	Catalogue json.RawMessage `json:"catalogue"`
}

// Catalogues lists the catalogues of service's workers seen within
// StoppedAfter, the most widely run first.
func (p *Presence) Catalogues(ctx context.Context, service string) ([]RunningCatalogue, error) {
	rows, err := p.control.Query(ctx, `
		SELECT c.digest, max(w.version), count(*), c.catalogue
		FROM platform.service_worker w
		JOIN platform.service_catalogue c ON c.service = w.service AND c.digest = w.info->>'catalogue_digest'
		WHERE w.service = $1 AND w.last_seen_at > now() - $2::interval
		GROUP BY c.digest, c.catalogue
		ORDER BY count(*) DESC, max(w.version) DESC`, service, fmt.Sprintf("%d seconds", int(StoppedAfter.Seconds())))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunningCatalogue
	for rows.Next() {
		var c RunningCatalogue
		var raw []byte
		if err := rows.Scan(&c.Digest, &c.Version, &c.Workers, &raw); err != nil {
			return nil, err
		}
		c.Catalogue = raw
		out = append(out, c)
	}
	return out, rows.Err()
}

// LastCatalogues is the library of the service's workers seen last, however
// long ago (within the day Forget keeps them): what a job waiting for a
// stopped service is checked against.
func (p *Presence) LastCatalogues(ctx context.Context, service string) ([]RunningCatalogue, error) {
	var c RunningCatalogue
	var raw []byte
	err := p.control.QueryRow(ctx, `
		SELECT c.digest, w.version, 0, c.catalogue
		FROM platform.service_worker w
		JOIN platform.service_catalogue c ON c.service = w.service AND c.digest = w.info->>'catalogue_digest'
		WHERE w.service = $1
		ORDER BY w.last_seen_at DESC LIMIT 1`, service).Scan(&c.Digest, &c.Version, &c.Workers, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Catalogue = raw
	return []RunningCatalogue{c}, nil
}

// Forget removes workers not seen for a day.
func (p *Presence) Forget(ctx context.Context) error {
	_, err := p.control.Exec(ctx, `DELETE FROM platform.service_worker WHERE last_seen_at < now() - interval '1 day'`)
	if err == nil {
		_, err = p.control.Exec(ctx, `DELETE FROM platform.service_catalogue c
			WHERE c.first_seen_at < now() - interval '1 day' AND NOT EXISTS (
				SELECT 1 FROM platform.service_worker w WHERE w.service = c.service AND w.info->>'catalogue_digest' = c.digest)`)
	}
	return err
}

// Hint notes that customerID's database holds an open job of service. It is
// written after the job is stored.
func (p *Presence) Hint(ctx context.Context, customerID, service string) error {
	_, err := p.control.Exec(ctx, `
		INSERT INTO platform.service_job_hint (customer_id, service) VALUES ($1::uuid, $2)
		ON CONFLICT (customer_id, service) DO UPDATE SET at = now()`, customerID, service)
	return err
}

// Hinted lists the tenants whose databases may hold open jobs of service,
// the longest waiting first, and the control database's clock as it read
// them (for Unhint).
func (p *Presence) Hinted(ctx context.Context, service string) (customers []string, at time.Time, err error) {
	rows, err := p.control.Query(ctx, `
		SELECT customer_id::text, now() FROM platform.service_job_hint WHERE service = $1 ORDER BY at`, service)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var c string
		if err := rows.Scan(&c, &at); err != nil {
			return nil, time.Time{}, err
		}
		customers = append(customers, c)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, err
	}
	if at.IsZero() {
		err = p.control.QueryRow(ctx, `SELECT now()`).Scan(&at)
	}
	return customers, at, err
}

// Unhint removes a tenant's hint when its database was found without open
// jobs of service by a look that began after checkedFrom: a hint written
// since (a job stored meanwhile) stays.
func (p *Presence) Unhint(ctx context.Context, customerID, service string, checkedFrom time.Time) error {
	_, err := p.control.Exec(ctx, `
		DELETE FROM platform.service_job_hint WHERE customer_id = $1::uuid AND service = $2 AND at <= $3`,
		customerID, service, checkedFrom)
	return err
}

// Merged is the library of every running catalogue together (stage 5b): an
// engine with pretrained methods beside one without them offers both, so a
// method is in the library while any running worker holds it. The first
// catalogue's (the most workers') engine and settings are kept, and each
// group's entries are joined by id, the first one seen kept.
func Merged(cats []RunningCatalogue) json.RawMessage {
	if len(cats) == 0 {
		return nil
	}
	if len(cats) == 1 {
		return cats[0].Catalogue
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(cats[0].Catalogue, &out) != nil || out == nil {
		return cats[0].Catalogue
	}
	for _, group := range []string{"methods", "reconciliation", "optimisation", "accuracy"} {
		var all []map[string]any
		seen := map[string]bool{}
		for _, c := range cats {
			var one map[string]json.RawMessage
			if json.Unmarshal(c.Catalogue, &one) != nil {
				continue
			}
			var entries []map[string]any
			if json.Unmarshal(one[group], &entries) != nil {
				continue
			}
			for _, e := range entries {
				id, _ := e["id"].(string)
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				all = append(all, e)
			}
		}
		if all == nil {
			continue
		}
		if raw, err := json.Marshal(all); err == nil {
			out[group] = raw
		}
	}
	// The adapters any running engine holds (remote calls, the sandbox).
	var adapters []string
	for _, c := range cats {
		var one struct {
			Adapters []string `json:"adapters"`
		}
		if json.Unmarshal(c.Catalogue, &one) == nil {
			for _, a := range one.Adapters {
				if !slices.Contains(adapters, a) {
					adapters = append(adapters, a)
				}
			}
		}
	}
	if adapters != nil {
		if raw, err := json.Marshal(adapters); err == nil {
			out["adapters"] = raw
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return cats[0].Catalogue
	}
	return raw
}

// Offers is every method, reconciliation and solver id a catalogue holds:
// what its worker can run.
func Offers(catalogue json.RawMessage) []string {
	var groups map[string]json.RawMessage
	if json.Unmarshal(catalogue, &groups) != nil {
		return nil
	}
	ids := []string{}
	var adapters []string
	if json.Unmarshal(groups["adapters"], &adapters) == nil {
		for _, a := range adapters {
			ids = append(ids, "adapter:"+a)
		}
	}
	for _, g := range []string{"methods", "reconciliation", "optimisation"} {
		var entries []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(groups[g], &entries) == nil {
			for _, e := range entries {
				ids = append(ids, e.ID)
			}
		}
	}
	return ids
}

// DeviceGPU is what a worker on a GPU says in its catalogue's "device".
const DeviceGPU = "gpu"

// DeviceOf is the device a worker's catalogue names ("cpu" when it names
// none: every engine before GPU routing ran on the CPU).
func DeviceOf(catalogue json.RawMessage) string {
	var c struct {
		Device string `json:"device"`
	}
	if json.Unmarshal(catalogue, &c) != nil || c.Device == "" {
		return "cpu"
	}
	return c.Device
}

// LeaveToGPUWorkers is offers without the algorithms that run faster on a
// GPU ("accelerated": a pretrained model) and that a running GPU worker
// offers (DEP-04): a CPU worker leaves their jobs to it. With no GPU worker
// offering them running, a CPU worker takes them.
func LeaveToGPUWorkers(offers []string, running []RunningCatalogue) []string {
	gpu := map[string]bool{}
	for _, c := range running {
		if DeviceOf(c.Catalogue) != DeviceGPU {
			continue
		}
		var cat struct {
			Methods []struct {
				ID          string `json:"id"`
				Accelerated bool   `json:"accelerated"`
			} `json:"methods"`
		}
		if json.Unmarshal(c.Catalogue, &cat) != nil {
			continue
		}
		for _, m := range cat.Methods {
			if m.Accelerated {
				gpu[m.ID] = true
			}
		}
	}
	if len(gpu) == 0 || offers == nil {
		return offers
	}
	out := make([]string, 0, len(offers))
	for _, o := range offers {
		if !gpu[o] {
			out = append(out, o)
		}
	}
	return out
}
