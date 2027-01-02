package services

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// ForecastInput is a forecast job's request (FCT-02), as the gateway checks
// it before the job is stored. The Forecasting Engine checks it again with
// the data: history, gaps, outliers, units, aggregation, leakage and the
// features' future values.
type ForecastInput struct {
	// Target is what is forecast: one metric of a grid along its time
	// dimension, narrowed by filters (a parent member stands for its leaves).
	Target ForecastTarget `json:"target"`
	// History bounds the periods learned from; To is the data cutoff (empty:
	// the last period holding a value of the target).
	History *ForecastHistory `json:"history,omitempty"`
	// Horizon is how many periods after the cutoff are forecast.
	Horizon int `json:"horizon"`
	// SeasonLength: periods per season (empty: from the time grain).
	SeasonLength int `json:"season_length,omitempty"`
	// Methods are the candidates, by catalogue id (empty: the engine's
	// default candidates). The baseline is always among them.
	Methods []string `json:"methods,omitempty"`
	// Selection: per_series (default) picks each series' best method by its
	// backtest, best_overall one method for all, fixed the only method named.
	Selection string `json:"selection,omitempty"`
	// SelectionMetric: wape (default; mae where WAPE is undefined), mae, rmse.
	SelectionMetric string `json:"selection_metric,omitempty"`
	// Validation: the chronological backtest.
	Validation *ForecastValidation `json:"validation,omitempty"`
	// Levels are the prediction intervals asked for, in percent.
	Levels []int `json:"levels,omitempty"`
	// Features are other metrics of the grid used by methods that take
	// covariates; each needs values for every forecast period.
	Features []ForecastFeature `json:"features,omitempty"`
	// Data says how the checks treat what they find.
	Data *ForecastData `json:"data,omitempty"`
	// Reconcile makes the forecasts add up along the dimensions' hierarchies.
	Reconcile *ForecastReconcile `json:"reconcile,omitempty"`
	// RemoteMethods describe the remote methods of Methods (stage 5c): set by
	// the gateway from the tenant's registrations when the job is made, never
	// taken from a caller. No endpoint or credential is in them.
	RemoteMethods map[string]RemoteSpec `json:"remote_methods,omitempty"`
	// CustomMethods are the custom methods of Methods (stage 5d), code
	// included, set by the gateway the same way.
	CustomMethods map[string]CustomSpec `json:"custom_methods,omitempty"`
	// ValidateOnly runs the data checks and forecasts nothing.
	ValidateOnly bool `json:"validate_only,omitempty"`
}

// ForecastTarget names the series forecast.
type ForecastTarget struct {
	GridID          string              `json:"grid_id"`
	MetricID        string              `json:"metric_id"`
	TimeDimensionID string              `json:"time_dimension_id,omitempty"`
	Filters         map[string][]string `json:"filters,omitempty"`
}

// ForecastHistory bounds the history by period codes.
type ForecastHistory struct {
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// ForecastValidation is the rolling-origin backtest.
type ForecastValidation struct {
	// Windows: backtest windows (0: none; default 3).
	Windows *int `json:"windows,omitempty"`
	// Step: periods between windows (default 1).
	Step int `json:"step,omitempty"`
}

// ForecastFeature is a covariate.
type ForecastFeature struct {
	MetricID string `json:"metric_id"`
	// Blank: refuse (default) or zero, for a feature whose blank cells mean
	// nothing happened (a promotion flag).
	Blank string `json:"blank,omitempty"`
}

// ForecastData says how the checks treat what they find.
type ForecastData struct {
	// Gaps: refuse (default) leaves out a series with blank periods inside
	// its history and reports it; zero counts them as 0, and says so.
	Gaps string `json:"gaps,omitempty"`
	// Outliers: report (default), or cap them at the robust limit, and say so.
	Outliers string `json:"outliers,omitempty"`
	// MinHistory: the fewest periods a series needs (default two seasons).
	MinHistory int `json:"min_history,omitempty"`
}

// ForecastReconcile makes forecasts coherent along hierarchies.
type ForecastReconcile struct {
	// Method is a reconciliation method of the catalogue.
	Method string `json:"method"`
	// DimensionIDs are the dimensions reconciled along (empty: every
	// dimension the series are keyed by).
	DimensionIDs []string `json:"dimension_ids,omitempty"`
}

// Limits of a forecast request.
const (
	MaxForecastHorizon  = 400
	MaxForecastMethods  = 12
	MaxForecastFeatures = 20
	MaxForecastWindows  = 12
	MaxForecastLevels   = 4
)

// ParseForecastInput reads raw strictly (an unknown field is refused, so a
// misspelt setting is never silently ignored) and checks what can be checked
// without the data.
func ParseForecastInput(raw json.RawMessage) (*ForecastInput, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var in ForecastInput
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("the forecast's input: %w", err)
	}
	if dec.More() {
		return nil, errors.New("the forecast's input is one JSON object")
	}
	return &in, in.Check()
}

// Check refuses a request that cannot be run whatever the data.
func (in *ForecastInput) Check() error {
	t := in.Target
	if t.GridID == "" || t.MetricID == "" {
		return errors.New("target names grid_id and metric_id")
	}
	if in.Horizon < 1 || in.Horizon > MaxForecastHorizon {
		return fmt.Errorf("horizon is 1 to %d periods", MaxForecastHorizon)
	}
	if in.SeasonLength < 0 || in.SeasonLength > 400 {
		return errors.New("season_length is 1 to 400 periods, or left out")
	}
	if len(in.Methods) > MaxForecastMethods {
		return fmt.Errorf("at most %d algorithms", MaxForecastMethods)
	}
	if dup := duplicate(in.Methods); dup != "" {
		return fmt.Errorf("algorithm %q is named twice", dup)
	}
	switch in.Selection {
	case "", "per_series", "best_overall":
	case "fixed":
		if len(in.Methods) != 1 {
			return errors.New(`selection "fixed" names exactly one method`)
		}
	default:
		return errors.New("selection is per_series, best_overall or fixed")
	}
	switch in.SelectionMetric {
	case "", "wape", "mae", "rmse":
	default:
		return errors.New("selection_metric is wape, mae or rmse")
	}
	if v := in.Validation; v != nil {
		if v.Windows != nil && (*v.Windows < 0 || *v.Windows > MaxForecastWindows) {
			return fmt.Errorf("validation.windows is 0 to %d", MaxForecastWindows)
		}
		if v.Step < 0 || v.Step > MaxForecastHorizon {
			return fmt.Errorf("validation.step is 1 to %d periods", MaxForecastHorizon)
		}
	}
	if len(in.Levels) > MaxForecastLevels {
		return fmt.Errorf("at most %d interval levels", MaxForecastLevels)
	}
	seen := map[int]bool{}
	for _, l := range in.Levels {
		if l < 1 || l > 99 || seen[l] {
			return errors.New("levels are distinct percentages from 1 to 99")
		}
		seen[l] = true
	}
	if len(in.Features) > MaxForecastFeatures {
		return fmt.Errorf("at most %d features", MaxForecastFeatures)
	}
	ids := make([]string, 0, len(in.Features))
	for _, f := range in.Features {
		if f.MetricID == "" {
			return errors.New("a feature names its metric_id")
		}
		if f.MetricID == t.MetricID {
			return errors.New("the target cannot be its own feature: it is not known for the periods forecast")
		}
		switch f.Blank {
		case "", "refuse", "zero":
		default:
			return errors.New("a feature's blank is refuse or zero")
		}
		ids = append(ids, f.MetricID)
	}
	if dup := duplicate(ids); dup != "" {
		return fmt.Errorf("feature %s is named twice", dup)
	}
	if d := in.Data; d != nil {
		switch d.Gaps {
		case "", "refuse", "zero":
		default:
			return errors.New("data.gaps is refuse or zero")
		}
		switch d.Outliers {
		case "", "report", "cap":
		default:
			return errors.New("data.outliers is report or cap")
		}
		if d.MinHistory < 0 || d.MinHistory > 10_000 {
			return errors.New("data.min_history is 1 to 10,000 periods, or left out")
		}
	}
	if r := in.Reconcile; r != nil {
		if r.Method == "" {
			return errors.New("reconcile names its algorithm")
		}
		if dup := duplicate(r.DimensionIDs); dup != "" {
			return fmt.Errorf("reconcile names dimension %s twice", dup)
		}
	}
	return nil
}

// MetricIDs are the metrics a forecast reads: its target, then its features.
func (in *ForecastInput) MetricIDs() []string {
	out := []string{in.Target.MetricID}
	for _, f := range in.Features {
		out = append(out, f.MetricID)
	}
	return out
}

// CheckMethods refuses a method or reconciliation the catalogue does not
// offer. An empty catalogue (no engine has said what it offers yet) checks
// nothing: the engine refuses what it does not know.
func (in *ForecastInput) CheckMethods(cat Catalogue) error {
	if len(cat.Methods) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, m := range cat.Methods {
		known[m.ID] = true
	}
	for _, id := range in.Methods {
		if !known[id] {
			return fmt.Errorf("algorithm %q is not offered on this server; it offers %s", id, cat.MethodList())
		}
	}
	if in.Reconcile != nil {
		ok := false
		var names []string
		for _, r := range cat.Reconciliation {
			ok = ok || r.ID == in.Reconcile.Method
			names = append(names, r.ID)
		}
		if !ok {
			return fmt.Errorf("reconciliation %q is not offered on this server; it offers %v", in.Reconcile.Method, names)
		}
	}
	return nil
}

// Catalogue is the part of an engine's catalogue the gateway reads.
type Catalogue struct {
	Methods        []CatalogueEntry `json:"methods"`
	Reconciliation []CatalogueEntry `json:"reconciliation"`
	Optimisation   []CatalogueEntry `json:"optimisation"`
}

// CatalogueEntry is one method of a catalogue.
type CatalogueEntry struct {
	ID       string `json:"id"`
	Category string `json:"category"`
}

// MethodList is the catalogue's method ids, sorted and joined.
func (c Catalogue) MethodList() string {
	ids := make([]string, len(c.Methods))
	for i, m := range c.Methods {
		ids[i] = m.ID
	}
	sort.Strings(ids)
	b, _ := json.Marshal(ids)
	return string(b)
}

func duplicate(list []string) string {
	seen := map[string]bool{}
	for _, s := range list {
		if seen[s] {
			return s
		}
		seen[s] = true
	}
	return ""
}
