package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Remote methods (stage 5c of docs/ADVISOR_FORECASTING_PLAN.md): forecasting
// services outside this server that a developer of the tenant registers
// (owner, 2026-12-28). They answer the engine's remote protocol; the gateway
// alone calls them, with the credential it keeps sealed, and logs each call.

// RemotePrefix starts every remote method's id.
const RemotePrefix = "remote_"

// RemoteProtocol is what a remote method answers.
const RemoteProtocol = "mvx-forecast/1"

// RemoteAdapter is what an engine's library holds when it can run remote
// methods (through the gateway): a job using one requires it.
const RemoteAdapter = "adapter:remote"

var remoteIDRe = regexp.MustCompile(`^remote_[a-z0-9_]{1,52}$`)

// RemoteMethod is a registration, as the gateway keeps it. Credential is
// the sealed secret and never leaves the gateway.
type RemoteMethod struct {
	ID               string          `json:"id"`
	CustomerID       string          `json:"-"`
	MethodID         string          `json:"method_id"`
	Name             string          `json:"name"`
	Description      string          `json:"description"`
	Provider         string          `json:"provider"`
	Retention        string          `json:"retention"`
	Licence          string          `json:"licence"`
	Endpoint         string          `json:"endpoint"`
	AuthHeader       string          `json:"auth_header"`
	Credential       string          `json:"-"`
	CredentialSet    bool            `json:"credential_set"`
	TimeoutSeconds   int             `json:"timeout_seconds"`
	MaxSeriesPerCall int             `json:"max_series_per_call"`
	MaxHorizon       int             `json:"max_horizon"`
	MinHistory       int             `json:"min_history"`
	Levels           []int           `json:"levels"`
	Backtest         bool            `json:"backtest"`
	Version          int             `json:"version"`
	TestedVersion    *int            `json:"tested_version,omitempty"`
	TestedAt         *time.Time      `json:"tested_at,omitempty"`
	TestResult       json.RawMessage `json:"test_result,omitempty"`
	Status           string          `json:"status"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// Usable: active, and its current version passed its test.
func (m *RemoteMethod) Usable() bool {
	return m.Status == "active" && m.TestedVersion != nil && *m.TestedVersion == m.Version
}

// VersionText is its version as the library names it.
func (m *RemoteMethod) VersionText() string {
	return fmt.Sprintf("remote:%s@v%d+%s", m.MethodID, m.Version, RemoteProtocol)
}

// RemoteSpec is what the engine is told of a remote method in a job's input:
// never its endpoint or credential.
type RemoteSpec struct {
	Name             string `json:"name"`
	Version          int    `json:"version"`
	VersionText      string `json:"version_text"`
	Provider         string `json:"provider"`
	MaxSeriesPerCall int    `json:"max_series_per_call"`
	MaxHorizon       int    `json:"max_horizon"`
	MinHistory       int    `json:"min_history"`
	Levels           []int  `json:"levels"`
	Backtest         bool   `json:"backtest"`
}

// Spec is m's RemoteSpec.
func (m *RemoteMethod) Spec() RemoteSpec {
	return RemoteSpec{Name: m.Name, Version: m.Version, VersionText: m.VersionText(), Provider: m.Provider,
		MaxSeriesPerCall: m.MaxSeriesPerCall, MaxHorizon: m.MaxHorizon, MinHistory: m.MinHistory, Levels: m.Levels,
		Backtest: m.Backtest}
}

// CatalogueEntry is m as the library lists it beside the engine's methods:
// who processes the data and what they keep, never the credential.
func (m *RemoteMethod) CatalogueEntry() map[string]any {
	host := m.Endpoint
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	intervals := "none"
	if len(m.Levels) > 0 {
		intervals = "native"
	}
	return map[string]any{
		"id": m.MethodID, "name": m.Name, "category": "remote", "description": m.Description, "version": m.VersionText(),
		"licence": m.Licence, "source": host, "runtime": "remote", "owner": "tenant", "provider": m.Provider,
		"retention": m.Retention, "data_leaves": true, "requires_engine": "remote",
		"capabilities": map[string]any{"intervals": intervals, "covariates": false, "global": false, "intermittent": false,
			"min_history": fmt.Sprintf("%d periods", m.MinHistory), "interval_levels": m.Levels},
		"resources": map[string]any{"cost": fmt.Sprintf("up to %d series a call, %d s each", m.MaxSeriesPerCall, m.TimeoutSeconds)},
	}
}

const remoteColumns = `id::text, customer_id::text, method_id, name, description, provider, retention, licence, endpoint,
	auth_header, COALESCE(credential, ''), timeout_seconds, max_series_per_call, max_horizon, min_history, levels, backtest,
	version, tested_version, tested_at, test_result, status, updated_at`

func scanRemote(row pgx.Row) (*RemoteMethod, error) {
	var m RemoteMethod
	var levels []int32
	err := row.Scan(&m.ID, &m.CustomerID, &m.MethodID, &m.Name, &m.Description, &m.Provider, &m.Retention, &m.Licence,
		&m.Endpoint, &m.AuthHeader, &m.Credential, &m.TimeoutSeconds, &m.MaxSeriesPerCall, &m.MaxHorizon, &m.MinHistory,
		&levels, &m.Backtest, &m.Version, &m.TestedVersion, &m.TestedAt, &m.TestResult, &m.Status, &m.UpdatedAt)
	if err != nil {
		return nil, err
	}
	m.CredentialSet = m.Credential != ""
	m.Levels = make([]int, len(levels))
	for i, l := range levels {
		m.Levels[i] = int(l)
	}
	return &m, nil
}

// RemoteStore keeps a tenant database's remote methods.
type RemoteStore struct{ db *pgxpool.Pool }

// NewRemoteStore is pool's store.
func NewRemoteStore(pool *pgxpool.Pool) *RemoteStore { return &RemoteStore{db: pool} }

// ErrRemoteNotFound: no such registration in the tenant.
var ErrRemoteNotFound = errors.New("remote algorithm not found")

// List is customerID's registrations, retired ones last.
func (s *RemoteStore) List(ctx context.Context, customerID string) ([]*RemoteMethod, error) {
	rows, err := s.db.Query(ctx, `SELECT `+remoteColumns+` FROM service.remote_method WHERE customer_id = $1::uuid
		ORDER BY status, lower(name)`, customerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*RemoteMethod{}
	for rows.Next() {
		m, err := scanRemote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Get is one registration of customerID's, by its id or its method id.
func (s *RemoteStore) Get(ctx context.Context, customerID, idOrMethod string) (*RemoteMethod, error) {
	col := "id::text"
	if strings.HasPrefix(idOrMethod, RemotePrefix) {
		col = "method_id"
	}
	m, err := scanRemote(s.db.QueryRow(ctx, `SELECT `+remoteColumns+` FROM service.remote_method
		WHERE customer_id = $1::uuid AND `+col+` = $2`, customerID, idOrMethod))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRemoteNotFound
	}
	return m, err
}

// RemoteFields are what a developer sets on a registration.
type RemoteFields struct {
	Name             string `json:"name"`
	Description      string `json:"description"`
	Provider         string `json:"provider"`
	Retention        string `json:"retention"`
	Licence          string `json:"licence"`
	Endpoint         string `json:"endpoint"`
	AuthHeader       string `json:"auth_header"`
	TimeoutSeconds   int    `json:"timeout_seconds"`
	MaxSeriesPerCall int    `json:"max_series_per_call"`
	MaxHorizon       int    `json:"max_horizon"`
	MinHistory       int    `json:"min_history"`
	Levels           []int  `json:"levels"`
	Backtest         *bool  `json:"backtest"`
}

// Check checks f (the endpoint's address is checked by the gateway).
func (f *RemoteFields) Check() error {
	f.Name, f.Provider = strings.TrimSpace(f.Name), strings.TrimSpace(f.Provider)
	switch {
	case f.Name == "" || len(f.Name) > 120:
		return errors.New("name is 1 to 120 characters")
	case f.Provider == "" || len(f.Provider) > 200:
		return errors.New("provider (who processes the data) is 1 to 200 characters")
	case len(f.Description) > 2000 || len(f.Retention) > 1000 || len(f.Licence) > 1000:
		return errors.New("description is at most 2,000 characters, retention and licence 1,000")
	case !regexp.MustCompile(`^[A-Za-z0-9-]{0,64}$`).MatchString(f.AuthHeader):
		return errors.New("auth_header is a header name (letters, digits and -), or empty")
	}
	if f.TimeoutSeconds == 0 {
		f.TimeoutSeconds = 30
	}
	if f.MaxSeriesPerCall == 0 {
		f.MaxSeriesPerCall = 500
	}
	if f.MaxHorizon == 0 {
		f.MaxHorizon = 24
	}
	if f.MinHistory == 0 {
		f.MinHistory = 12
	}
	switch {
	case f.TimeoutSeconds < 1 || f.TimeoutSeconds > 120:
		return errors.New("timeout_seconds is from 1 to 120")
	case f.MaxSeriesPerCall < 1 || f.MaxSeriesPerCall > 10000:
		return errors.New("max_series_per_call is from 1 to 10,000")
	case f.MaxHorizon < 1 || f.MaxHorizon > 120:
		return errors.New("max_horizon is from 1 to 120")
	case f.MinHistory < 1 || f.MinHistory > 1000:
		return errors.New("min_history is from 1 to 1,000")
	}
	for _, l := range f.Levels {
		if l < 1 || l > 99 {
			return errors.New("levels are interval levels from 1 to 99")
		}
	}
	if f.Levels == nil {
		f.Levels = []int{}
	}
	if f.Backtest == nil {
		t := true
		f.Backtest = &t
	}
	return nil
}

// MethodIDFor is the method id a registration of name gets.
func MethodIDFor(name string) string {
	var b strings.Builder
	b.WriteString(RemotePrefix)
	under := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			under = false
		case !under && b.Len() > len(RemotePrefix):
			b.WriteByte('_')
			under = true
		}
		if b.Len() >= len(RemotePrefix)+52 {
			break
		}
	}
	id := strings.TrimRight(b.String(), "_")
	if !remoteIDRe.MatchString(id) {
		id = RemotePrefix + "method"
	}
	return id
}

// Create registers f for customerID with a sealed credential.
func (s *RemoteStore) Create(ctx context.Context, customerID, by string, f RemoteFields, seal func(id string) (string, error)) (*RemoteMethod, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	base := MethodIDFor(f.Name)
	methodID := base
	for n := 2; ; n++ {
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service.remote_method WHERE customer_id = $1::uuid AND method_id = $2)`,
			customerID, methodID).Scan(&taken); err != nil {
			return nil, err
		}
		if !taken {
			break
		}
		methodID = fmt.Sprintf("%s_%d", base[:min(len(base), len(RemotePrefix)+48)], n)
	}
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO service.remote_method (customer_id, method_id, name, description, provider, retention, licence, endpoint,
			auth_header, timeout_seconds, max_series_per_call, max_horizon, min_history, levels, backtest, created_by, updated_by)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, NULLIF($16, '')::uuid, NULLIF($16, '')::uuid)
		RETURNING id::text`, customerID, methodID, f.Name, f.Description, f.Provider, f.Retention, f.Licence, f.Endpoint,
		f.AuthHeader, f.TimeoutSeconds, f.MaxSeriesPerCall, f.MaxHorizon, f.MinHistory, f.Levels, *f.Backtest, by).Scan(&id); err != nil {
		return nil, err
	}
	if seal != nil {
		sealed, err := seal(id)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE service.remote_method SET credential = NULLIF($2, '') WHERE id = $1::uuid`, id, sealed); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, customerID, id)
}

// Update changes m to f (seal nil: the credential stays); the version goes
// up when what it is called with changed, so it must be tested again.
func (s *RemoteStore) Update(ctx context.Context, m *RemoteMethod, by string, f RemoteFields, seal func(id string) (string, error)) (*RemoteMethod, error) {
	changed := f.Endpoint != m.Endpoint || f.AuthHeader != m.AuthHeader || seal != nil || f.TimeoutSeconds != m.TimeoutSeconds ||
		f.MaxSeriesPerCall != m.MaxSeriesPerCall || f.MaxHorizon != m.MaxHorizon || f.MinHistory != m.MinHistory ||
		fmt.Sprint(f.Levels) != fmt.Sprint(m.Levels) || *f.Backtest != m.Backtest
	cred := m.Credential
	if seal != nil {
		var err error
		if cred, err = seal(m.ID); err != nil {
			return nil, err
		}
	}
	bump := 0
	if changed {
		bump = 1
	}
	if _, err := s.db.Exec(ctx, `
		UPDATE service.remote_method SET name = $2, description = $3, provider = $4, retention = $5, licence = $6, endpoint = $7,
			auth_header = $8, credential = NULLIF($9, ''), timeout_seconds = $10, max_series_per_call = $11, max_horizon = $12,
			min_history = $13, levels = $14, backtest = $15, version = version + $16, updated_by = NULLIF($17, '')::uuid,
			updated_at = now()
		WHERE id = $1::uuid`, m.ID, f.Name, f.Description, f.Provider, f.Retention, f.Licence, f.Endpoint, f.AuthHeader, cred,
		f.TimeoutSeconds, f.MaxSeriesPerCall, f.MaxHorizon, f.MinHistory, f.Levels, *f.Backtest, bump, by); err != nil {
		return nil, err
	}
	return s.Get(ctx, m.CustomerID, m.ID)
}

// Tested records a test of version: passed or not, and what came of it.
func (s *RemoteStore) Tested(ctx context.Context, id string, version int, passed bool, result json.RawMessage) error {
	_, err := s.db.Exec(ctx, `UPDATE service.remote_method SET tested_at = now(), test_result = $3::jsonb,
		tested_version = CASE WHEN $4 THEN $2 ELSE NULL END WHERE id = $1::uuid AND version = $2`, id, version, string(result), passed)
	return err
}

// SetStatus retires a registration, or makes it active again.
func (s *RemoteStore) SetStatus(ctx context.Context, id, status, by string) error {
	_, err := s.db.Exec(ctx, `UPDATE service.remote_method SET status = $2, updated_by = NULLIF($3, '')::uuid, updated_at = now()
		WHERE id = $1::uuid`, id, status, by)
	return err
}

// RemoteCall is one call the gateway made.
type RemoteCall struct {
	JobID    string    `json:"job_id,omitempty"`
	Version  int       `json:"version"`
	At       time.Time `json:"at"`
	Status   int       `json:"status"`
	Ms       int       `json:"ms"`
	BytesOut int64     `json:"bytes_out"`
	BytesIn  int64     `json:"bytes_in"`
	Series   int       `json:"series"`
	Error    string    `json:"error,omitempty"`
}

// LogCall records a call to method.
func (s *RemoteStore) LogCall(ctx context.Context, method string, c RemoteCall) error {
	_, err := s.db.Exec(ctx, `INSERT INTO service.remote_call (method, job_id, version, status, ms, bytes_out, bytes_in, series, error)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7, $8, NULLIF($9, ''))`,
		method, c.JobID, c.Version, c.Status, c.Ms, c.BytesOut, c.BytesIn, c.Series, truncate(c.Error, 500))
	return err
}

// Calls is method's latest calls, newest first.
func (s *RemoteStore) Calls(ctx context.Context, method string, limit int) ([]RemoteCall, error) {
	rows, err := s.db.Query(ctx, `SELECT COALESCE(job_id::text, ''), version, at, status, ms, bytes_out, bytes_in, series, COALESCE(error, '')
		FROM service.remote_call WHERE method = $1::uuid ORDER BY at DESC LIMIT $2`, method, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RemoteCall{}
	for rows.Next() {
		var c RemoteCall
		if err := rows.Scan(&c.JobID, &c.Version, &c.At, &c.Status, &c.Ms, &c.BytesOut, &c.BytesIn, &c.Series, &c.Error); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CallCount is how many calls job made to method.
func (s *RemoteStore) CallCount(ctx context.Context, jobID string) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM service.remote_call WHERE job_id = $1::uuid`, jobID).Scan(&n)
	return n, err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
