package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Custom methods (stage 5d of docs/ADVISOR_FORECASTING_PLAN.md): a tenant's
// own forecasting code, run only in the sandbox container on a self-hosted
// server whose operator allowed it (D3). The code defines
// forecast(series, horizon, season_length, levels) and may import only
// numpy, pandas, scipy, statsmodels and the standard library's math and
// data modules (forecasting/mvx_sandbox/runner.py).

// CustomPrefix starts every custom method's id.
const CustomPrefix = "custom_"

// CustomAdapter is what an engine's library holds when it has a sandbox.
const CustomAdapter = "adapter:custom"

// CustomMethod is a registration of custom code.
type CustomMethod struct {
	ID             string `json:"id"`
	CustomerID     string `json:"-"`
	MethodID       string `json:"method_id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Code           string `json:"code"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MemoryMB       int    `json:"memory_mb"`
	MaxHorizon     int    `json:"max_horizon"`
	MinHistory     int    `json:"min_history"`
	Levels         []int  `json:"levels"`
	Backtest       bool   `json:"backtest"`
	// RunsIn is "sandbox" (this server's) or "provider" (the AI provider's
	// code interpreter, D19), chosen when it is registered.
	RunsIn        string          `json:"runs_in"`
	Version       int             `json:"version"`
	TestedVersion *int            `json:"tested_version,omitempty"`
	TestedAt      *time.Time      `json:"tested_at,omitempty"`
	TestResult    json.RawMessage `json:"test_result,omitempty"`
	TestJobID     string          `json:"test_job_id,omitempty"`
	Status        string          `json:"status"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// Usable: active, and its current version passed its test.
func (m *CustomMethod) Usable() bool {
	return m.Status == "active" && m.TestedVersion != nil && *m.TestedVersion == m.Version
}

// Digest names the code.
func (m *CustomMethod) Digest() string {
	sum := sha256.Sum256([]byte(m.Code))
	return hex.EncodeToString(sum[:])[:12]
}

// VersionText is its version as the library names it.
func (m *CustomMethod) VersionText() string {
	return fmt.Sprintf("custom:%s@v%d+code.%s", m.MethodID, m.Version, m.Digest())
}

// CustomSpec is what the engine is told of a custom method: its code
// included, which the sandbox runs.
type CustomSpec struct {
	Name           string `json:"name"`
	Version        int    `json:"version"`
	VersionText    string `json:"version_text"`
	Code           string `json:"code"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MemoryMB       int    `json:"memory_mb"`
	MaxHorizon     int    `json:"max_horizon"`
	MinHistory     int    `json:"min_history"`
	Levels         []int  `json:"levels"`
	Backtest       bool   `json:"backtest"`
	RunsIn         string `json:"runs_in,omitempty"`
}

// Spec is m's CustomSpec.
func (m *CustomMethod) Spec() CustomSpec {
	return CustomSpec{Name: m.Name, Version: m.Version, VersionText: m.VersionText(), Code: m.Code,
		TimeoutSeconds: m.TimeoutSeconds, MemoryMB: m.MemoryMB, MaxHorizon: m.MaxHorizon, MinHistory: m.MinHistory,
		Levels: m.Levels, Backtest: m.Backtest, RunsIn: m.RunsIn}
}

// ProviderAdapter is what a job needs from an engine for a method that runs
// in the AI provider's sandbox: the call through the gateway.
const ProviderAdapter = "adapter:provider"

// CatalogueEntry is m as the library lists it.
func (m *CustomMethod) CatalogueEntry() map[string]any {
	intervals := "none"
	if len(m.Levels) > 0 {
		intervals = "native"
	}
	if m.RunsIn == "provider" {
		return map[string]any{
			"id": m.MethodID, "name": m.Name, "category": "custom", "description": m.Description, "version": m.VersionText(),
			"licence": "the tenant's own code", "source": "custom code", "runtime": "provider", "owner": "tenant",
			"data_leaves": true, "provider": "OpenAI", "reproducible": false,
			"capabilities": map[string]any{"intervals": intervals, "covariates": false, "global": false, "intermittent": false,
				"min_history": fmt.Sprintf("%d periods", m.MinHistory), "interval_levels": m.Levels},
			"resources": map[string]any{"cost": "each call runs in OpenAI's code interpreter on the AI Advisor's key, and counts toward its limits"},
		}
	}
	return map[string]any{
		"id": m.MethodID, "name": m.Name, "category": "custom", "description": m.Description, "version": m.VersionText(),
		"licence": "the tenant's own code", "source": "custom code", "runtime": "sandbox", "owner": "tenant",
		"requires_engine": "sandbox",
		"capabilities": map[string]any{"intervals": intervals, "covariates": false, "global": false, "intermittent": false,
			"min_history": fmt.Sprintf("%d periods", m.MinHistory), "interval_levels": m.Levels},
		"resources": map[string]any{"cost": fmt.Sprintf("up to %d s and %d MB a call, in the sandbox", m.TimeoutSeconds, m.MemoryMB)},
	}
}

// CustomFields are what a developer sets.
type CustomFields struct {
	Name           string `json:"name"`
	Description    string `json:"description"`
	Code           string `json:"code"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MemoryMB       int    `json:"memory_mb"`
	MaxHorizon     int    `json:"max_horizon"`
	MinHistory     int    `json:"min_history"`
	Levels         []int  `json:"levels"`
	Backtest       *bool  `json:"backtest"`
	// RunsIn is chosen when it is registered: "sandbox" (the default) or
	// "provider".
	RunsIn string `json:"runs_in"`
}

// Check checks f; what the code does is checked by its test in the sandbox.
func (f *CustomFields) Check() error {
	f.Name = strings.TrimSpace(f.Name)
	if f.RunsIn == "" {
		f.RunsIn = "sandbox"
	}
	if f.RunsIn != "sandbox" && f.RunsIn != "provider" {
		return errors.New("runs_in is sandbox or provider")
	}
	if f.TimeoutSeconds == 0 {
		f.TimeoutSeconds = 30
	}
	if f.MemoryMB == 0 {
		f.MemoryMB = 512
	}
	if f.MaxHorizon == 0 {
		f.MaxHorizon = 24
	}
	if f.MinHistory == 0 {
		f.MinHistory = 12
	}
	switch {
	case f.Name == "" || len(f.Name) > 120:
		return errors.New("name is 1 to 120 characters")
	case len(f.Description) > 2000:
		return errors.New("description is at most 2,000 characters")
	case strings.TrimSpace(f.Code) == "" || len(f.Code) > 65536:
		return errors.New("code is 1 to 65,536 characters")
	case f.TimeoutSeconds < 1 || f.TimeoutSeconds > 300:
		return errors.New("timeout_seconds is from 1 to 300")
	case f.MemoryMB < 128 || f.MemoryMB > 4096:
		return errors.New("memory_mb is from 128 to 4,096")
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

const customColumns = `id::text, customer_id::text, method_id, name, description, code, timeout_seconds, memory_mb, max_horizon,
	min_history, levels, backtest, version, tested_version, tested_at, test_result, COALESCE(test_job_id::text, ''), status, updated_at, runs_in`

func scanCustom(row pgx.Row) (*CustomMethod, error) {
	var m CustomMethod
	var levels []int32
	err := row.Scan(&m.ID, &m.CustomerID, &m.MethodID, &m.Name, &m.Description, &m.Code, &m.TimeoutSeconds, &m.MemoryMB,
		&m.MaxHorizon, &m.MinHistory, &levels, &m.Backtest, &m.Version, &m.TestedVersion, &m.TestedAt, &m.TestResult,
		&m.TestJobID, &m.Status, &m.UpdatedAt, &m.RunsIn)
	if err != nil {
		return nil, err
	}
	m.Levels = make([]int, len(levels))
	for i, l := range levels {
		m.Levels[i] = int(l)
	}
	return &m, nil
}

// CustomStore keeps a tenant database's custom methods.
type CustomStore struct{ db *pgxpool.Pool }

// NewCustomStore is pool's store.
func NewCustomStore(pool *pgxpool.Pool) *CustomStore { return &CustomStore{db: pool} }

// ErrCustomNotFound: no such registration in the tenant.
var ErrCustomNotFound = errors.New("custom algorithm not found")

// List is customerID's custom methods, retired ones last.
func (s *CustomStore) List(ctx context.Context, customerID string) ([]*CustomMethod, error) {
	rows, err := s.db.Query(ctx, `SELECT `+customColumns+` FROM service.custom_method WHERE customer_id = $1::uuid
		ORDER BY status, lower(name)`, customerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*CustomMethod{}
	for rows.Next() {
		m, err := scanCustom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Get is one of customerID's, by its id or its method id.
func (s *CustomStore) Get(ctx context.Context, customerID, idOrMethod string) (*CustomMethod, error) {
	col := "id::text"
	if strings.HasPrefix(idOrMethod, CustomPrefix) {
		col = "method_id"
	}
	m, err := scanCustom(s.db.QueryRow(ctx, `SELECT `+customColumns+` FROM service.custom_method
		WHERE customer_id = $1::uuid AND `+col+` = $2`, customerID, idOrMethod))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCustomNotFound
	}
	return m, err
}

// Create registers f for customerID.
func (s *CustomStore) Create(ctx context.Context, customerID, by string, f CustomFields) (*CustomMethod, error) {
	base := CustomPrefix + strings.TrimPrefix(MethodIDFor(f.Name), RemotePrefix)
	methodID := base
	for n := 2; ; n++ {
		var taken bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service.custom_method WHERE customer_id = $1::uuid AND method_id = $2)`,
			customerID, methodID).Scan(&taken); err != nil {
			return nil, err
		}
		if !taken {
			break
		}
		methodID = fmt.Sprintf("%s_%d", base[:min(len(base), len(CustomPrefix)+48)], n)
	}
	var id string
	if err := s.db.QueryRow(ctx, `
		INSERT INTO service.custom_method (customer_id, method_id, name, description, code, timeout_seconds, memory_mb,
			max_horizon, min_history, levels, backtest, created_by, updated_by, runs_in)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULLIF($12, '')::uuid, NULLIF($12, '')::uuid, $13)
		RETURNING id::text`, customerID, methodID, f.Name, f.Description, f.Code, f.TimeoutSeconds, f.MemoryMB, f.MaxHorizon,
		f.MinHistory, f.Levels, *f.Backtest, by, f.RunsIn).Scan(&id); err != nil {
		return nil, err
	}
	return s.Get(ctx, customerID, id)
}

// Update changes m to f; any change of what runs makes a new version.
func (s *CustomStore) Update(ctx context.Context, m *CustomMethod, by string, f CustomFields) (*CustomMethod, error) {
	changed := f.Code != m.Code || f.TimeoutSeconds != m.TimeoutSeconds || f.MemoryMB != m.MemoryMB ||
		f.MaxHorizon != m.MaxHorizon || f.MinHistory != m.MinHistory || fmt.Sprint(f.Levels) != fmt.Sprint(m.Levels) ||
		*f.Backtest != m.Backtest
	bump := 0
	if changed {
		bump = 1
	}
	if _, err := s.db.Exec(ctx, `
		UPDATE service.custom_method SET name = $2, description = $3, code = $4, timeout_seconds = $5, memory_mb = $6,
			max_horizon = $7, min_history = $8, levels = $9, backtest = $10, version = version + $11,
			updated_by = NULLIF($12, '')::uuid, updated_at = now()
		WHERE id = $1::uuid`, m.ID, f.Name, f.Description, f.Code, f.TimeoutSeconds, f.MemoryMB, f.MaxHorizon, f.MinHistory,
		f.Levels, *f.Backtest, bump, by); err != nil {
		return nil, err
	}
	return s.Get(ctx, m.CustomerID, m.ID)
}

// StartTest records the job testing m's current version.
func (s *CustomStore) StartTest(ctx context.Context, id, jobID string) error {
	_, err := s.db.Exec(ctx, `UPDATE service.custom_method SET test_job_id = $2::uuid WHERE id = $1::uuid`, id, jobID)
	return err
}

// Tested records the test of version: passed or not, and what came of it.
func (s *CustomStore) Tested(ctx context.Context, id string, version int, passed bool, result json.RawMessage) error {
	_, err := s.db.Exec(ctx, `UPDATE service.custom_method SET tested_at = now(), test_result = $3::jsonb, test_job_id = NULL,
		tested_version = CASE WHEN $4 THEN $2 ELSE NULL END WHERE id = $1::uuid AND version = $2`, id, version, string(result), passed)
	return err
}

// SetStatus retires one, or makes it active again.
func (s *CustomStore) SetStatus(ctx context.Context, id, status, by string) error {
	_, err := s.db.Exec(ctx, `UPDATE service.custom_method SET status = $2, updated_by = NULLIF($3, '')::uuid, updated_at = now()
		WHERE id = $1::uuid`, id, status, by)
	return err
}
