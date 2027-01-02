package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MethodSetting is a model's setting of one of a service's methods (LIB-02).
// A method without one is on and unpinned.
type MethodSetting struct {
	MethodID      string    `json:"method_id"`
	Enabled       bool      `json:"enabled"`
	PinnedVersion string    `json:"pinned_version,omitempty"`
	UpdatedBy     string    `json:"updated_by,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// MethodSettings returns a model's settings of service's methods, by method.
func MethodSettings(ctx context.Context, db *pgxpool.Pool, modelID, service string) (map[string]MethodSetting, error) {
	rows, err := db.Query(ctx, `
		SELECT method_id, enabled, COALESCE(pinned_version, ''), COALESCE(updated_by::text, ''), updated_at
		FROM service.method_setting WHERE model_id = $1::uuid AND service = $2`, modelID, service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]MethodSetting{}
	for rows.Next() {
		var m MethodSetting
		if err := rows.Scan(&m.MethodID, &m.Enabled, &m.PinnedVersion, &m.UpdatedBy, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out[m.MethodID] = m
	}
	return out, rows.Err()
}

// SetMethod stores a model's setting of a method.
func SetMethod(ctx context.Context, db *pgxpool.Pool, modelID, service, methodID string, enabled bool, pinnedVersion, by string) error {
	_, err := db.Exec(ctx, `
		INSERT INTO service.method_setting (model_id, service, method_id, enabled, pinned_version, updated_by, updated_at)
		VALUES ($1::uuid, $2, $3, $4, NULLIF($5, ''), NULLIF($6, '')::uuid, now())
		ON CONFLICT (model_id, service, method_id) DO UPDATE
		SET enabled = EXCLUDED.enabled, pinned_version = EXCLUDED.pinned_version,
		    updated_by = EXCLUDED.updated_by, updated_at = now()`,
		modelID, service, methodID, enabled, pinnedVersion, by)
	return err
}

// CheckMethodSettings refuses a method a model turned off, or pinned to a
// version the running engine does not offer.
func CheckMethodSettings(methods []string, reconcile string, settings map[string]MethodSetting, cat *RunningCatalogueSet) error {
	check := func(id string) error {
		st, ok := settings[id]
		if !ok {
			if strings.HasPrefix(id, RemotePrefix) {
				// A remote method sends the model's data out: off until a
				// developer of the model turns it on.
				return fmt.Errorf("algorithm %q is a remote algorithm, off in this model until a developer of the model turns it on", id)
			}
			if strings.HasPrefix(id, CustomPrefix) {
				return fmt.Errorf("algorithm %q is a custom algorithm, off in this model until a developer of the model turns it on", id)
			}
			return nil
		}
		if !st.Enabled {
			return fmt.Errorf("algorithm %q is turned off for this model", id)
		}
		if st.PinnedVersion != "" && cat != nil && cat.Has(id) {
			if v := cat.Version(id); v != st.PinnedVersion {
				return fmt.Errorf("algorithm %q is pinned to %s, and this server now offers %s: nothing was started", id, st.PinnedVersion, v)
			}
		}
		return nil
	}
	for _, id := range methods {
		if err := check(id); err != nil {
			return err
		}
	}
	if reconcile != "" {
		return check(reconcile)
	}
	return nil
}

// RunningCatalogueSet is what the gateway reads of a running catalogue:
// each method's and reconciliation's version.
type RunningCatalogueSet struct {
	versions map[string]string
	solvers  map[string]SolverInfo
	accuracy map[string]bool
}

// SolverInfo is what the library says of an optimisation solver: its name
// and what a definition needs to run on it.
type SolverInfo struct {
	Name            string
	NeedsUpperBound bool
}

// NewRunningCatalogueSet reads the versions of raw, a catalogue.
func NewRunningCatalogueSet(raw json.RawMessage) *RunningCatalogueSet {
	var c struct {
		Methods []struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		} `json:"methods"`
		Reconciliation []struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		} `json:"reconciliation"`
		Optimisation []struct {
			ID              string `json:"id"`
			Version         string `json:"version"`
			Name            string `json:"name"`
			NeedsUpperBound bool   `json:"needs_upper_bound"`
		} `json:"optimisation"`
		Accuracy []struct {
			ID string `json:"id"`
		} `json:"accuracy"`
	}
	set := &RunningCatalogueSet{versions: map[string]string{}, solvers: map[string]SolverInfo{}, accuracy: map[string]bool{}}
	if json.Unmarshal(raw, &c) == nil {
		for _, m := range c.Methods {
			set.versions[m.ID] = m.Version
		}
		for _, m := range c.Reconciliation {
			set.versions[m.ID] = m.Version
		}
		for _, m := range c.Optimisation {
			set.versions[m.ID] = m.Version
			name := m.Name
			if name == "" {
				name = m.ID
			}
			set.solvers[m.ID] = SolverInfo{Name: name, NeedsUpperBound: m.NeedsUpperBound}
		}
		for _, a := range c.Accuracy {
			set.accuracy[a.ID] = true
		}
	}
	return set
}

// Solver is an optimisation solver of the catalogue.
func (s *RunningCatalogueSet) Solver(id string) (SolverInfo, bool) {
	v, ok := s.solvers[id]
	return v, ok
}

// HasAccuracy tells whether the engine's backtest scores a figure kpi.
func (s *RunningCatalogueSet) HasAccuracy(kpi string) bool { return s.accuracy[kpi] }

// AccuracyIDs are the figures the engine's backtest scores, sorted.
func (s *RunningCatalogueSet) AccuracyIDs() []string {
	out := make([]string, 0, len(s.accuracy))
	for id := range s.accuracy {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Version is a method's version in the catalogue ("" when absent).
func (s *RunningCatalogueSet) Version(id string) string { return s.versions[id] }

// Has tells whether the catalogue offers a method or reconciliation.
func (s *RunningCatalogueSet) Has(id string) bool {
	_, ok := s.versions[id]
	return ok
}

// Preset is a person's saved settings of a Forecast widget.
type Preset struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Settings  json.RawMessage `json:"settings"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// ErrPresetNotFound: no such preset of this person in this model.
var ErrPresetNotFound = errors.New("no such saved setting")

// Presets lists a person's saved settings in a model, by name.
func Presets(ctx context.Context, db *pgxpool.Pool, modelID, userID string) ([]Preset, error) {
	rows, err := db.Query(ctx, `SELECT id::text, name, settings, created_at, updated_at FROM service.forecast_preset
		WHERE model_id = $1::uuid AND user_id = $2::uuid ORDER BY lower(name)`, modelID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Preset{}
	for rows.Next() {
		var p Preset
		var raw []byte
		if err := rows.Scan(&p.ID, &p.Name, &raw, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.Settings = raw
		out = append(out, p)
	}
	return out, rows.Err()
}

// SavePreset stores a person's settings under name, replacing those of the
// same name.
func SavePreset(ctx context.Context, db *pgxpool.Pool, modelID, userID, name string, settings json.RawMessage) (Preset, error) {
	var p Preset
	var raw []byte
	err := db.QueryRow(ctx, `
		INSERT INTO service.forecast_preset (model_id, user_id, name, settings) VALUES ($1::uuid, $2::uuid, $3, $4)
		ON CONFLICT (model_id, user_id, name) DO UPDATE SET settings = EXCLUDED.settings, updated_at = now()
		RETURNING id::text, name, settings, created_at, updated_at`, modelID, userID, name, []byte(settings)).
		Scan(&p.ID, &p.Name, &raw, &p.CreatedAt, &p.UpdatedAt)
	p.Settings = raw
	return p, err
}

// DeletePreset removes one of a person's saved settings.
func DeletePreset(ctx context.Context, db *pgxpool.Pool, modelID, userID, id string) error {
	tag, err := db.Exec(ctx, `DELETE FROM service.forecast_preset WHERE id = $1::uuid AND model_id = $2::uuid AND user_id = $3::uuid`,
		id, modelID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrPresetNotFound
	}
	return nil
}
