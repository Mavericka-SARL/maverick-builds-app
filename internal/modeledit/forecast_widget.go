package modeledit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// ForecastWidget is widget_props.forecast of a "forecast" dashboard widget
// (MAN-01): what the developer offers the people who open it. The widget's
// ref_id is the grid forecast from; the gateway checks the IDs against it
// when the widget is saved (gateway/forecast_widget.go). Member codes stay
// as they are across revisions; metric and dimension IDs are remapped with
// the rest of widget_props (modeltransfer.RemapWidgetPropsIDs).
type ForecastWidget struct {
	// MetricIDs are the metrics a person may forecast.
	MetricIDs []string `json:"metric_ids"`
	// TimeDimensionID: empty, the grid's one time dimension.
	TimeDimensionID string `json:"time_dimension_id,omitempty"`
	// FilterDimensionIDs are the dimensions a person may narrow the
	// forecast by; their access rules narrow it in any case.
	FilterDimensionIDs []string `json:"filter_dimension_ids,omitempty"`
	// DefaultFilters: dimension id → member codes, the filters set when the
	// widget opens.
	DefaultFilters map[string][]string `json:"default_filters,omitempty"`
	// HistoryFrom is the earliest period code a forecast learns from.
	HistoryFrom string `json:"history_from,omitempty"`
	// Horizon is the periods forecast by default; MaxHorizon the most.
	Horizon    int `json:"horizon"`
	MaxHorizon int `json:"max_horizon"`
	// MethodIDs are the methods offered (empty: every method of the
	// library that is on for the model).
	MethodIDs []string `json:"method_ids,omitempty"`
	// AutoSelection lets a person leave the choice to the backtest.
	AutoSelection bool `json:"auto_selection"`
	// Levels are the prediction intervals shown, in percent.
	Levels []int `json:"levels,omitempty"`
	// ValidationWindows: backtest windows (empty: the engine's 3).
	ValidationWindows *int `json:"validation_windows,omitempty"`
	// Features are metrics a person may add as covariates.
	Features []ForecastWidgetFeature `json:"features,omitempty"`
	// Reconcile is the reconciliation offered (empty: none).
	Reconcile string `json:"reconcile,omitempty"`
	// Destinations are where a result may be saved.
	Destinations []ForecastDestination `json:"destinations"`
	// HistoryTo: "" learns up to the last period holding a value;
	// "previous_period" up to the period before the one the run is made in,
	// worked out from the periods' start dates (D21).
	HistoryTo string `json:"history_to,omitempty"`
	// AllowAdjust lets a person drag forecast points on the chart before
	// saving; on a total, the change is spread to its series in proportion
	// (D22).
	AllowAdjust bool `json:"allow_adjust,omitempty"`
	// Accuracy are where a save also writes the backtest's accuracy figures,
	// each into an existing input metric (D20).
	Accuracy []ForecastAccuracyDest `json:"accuracy,omitempty"`
}

// ForecastAccuracyDest is where one accuracy figure (KPI: mape, wape, mae,
// rmse or bias) of the forecasts of SourceMetricID is saved: the input metric
// MetricID, at each series' members and FixedMembers (and at the data
// cutoff's period when the metric runs along the time dimension).
type ForecastAccuracyDest struct {
	KPI            string            `json:"kpi"`
	SourceMetricID string            `json:"source_metric_id"`
	MetricID       string            `json:"metric_id"`
	FixedMembers   map[string]string `json:"fixed_members,omitempty"`
}

// accuracyKPIRe is the shape of a figure's id; which figures there are is
// the engine's library's to say ("accuracy" in its catalogue), checked by the
// gateway against it.
var accuracyKPIRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,40}$`)

// ForecastWidgetFeature is a covariate a widget offers.
type ForecastWidgetFeature struct {
	MetricID string `json:"metric_id"`
	// Blank: refuse (default) or zero, as services.ForecastFeature.
	Blank string `json:"blank,omitempty"`
}

// ForecastDestination is where a forecast of SourceMetricID may be saved
// (D7: a metric and its members, never a new concept): the input metric
// MetricID, at the forecast's own members of the dimensions both share and
// FixedMembers for the others (dimension id → member code, such as Scenario
// "Forecast"), so generated forecasts stay apart from approved plans.
type ForecastDestination struct {
	Label          string            `json:"label"`
	SourceMetricID string            `json:"source_metric_id"`
	MetricID       string            `json:"metric_id"`
	FixedMembers   map[string]string `json:"fixed_members,omitempty"`
}

// Limits of a Forecast widget.
const (
	MaxForecastWidgetMetrics      = 20
	MaxForecastWidgetDestinations = 20
)

// ParseForecastWidget reads widget_props.forecast strictly and checks what
// can be checked without the model.
func ParseForecastWidget(props json.RawMessage) (*ForecastWidget, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(props, &root); err != nil {
		return nil, fmt.Errorf("widget_props is not a JSON object: %w", err)
	}
	raw, ok := root["forecast"]
	if !ok || string(raw) == "null" {
		return nil, errors.New("a Forecast widget needs widget_props.forecast: the metrics offered and where results are saved")
	}
	var fw ForecastWidget
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fw); err != nil {
		return nil, fmt.Errorf("widget_props.forecast: %w", err)
	}
	return &fw, fw.Check()
}

// Check refuses settings no model could run.
func (fw *ForecastWidget) Check() error {
	if len(fw.MetricIDs) == 0 {
		return errors.New("a Forecast widget offers at least one metric")
	}
	if len(fw.MetricIDs) > MaxForecastWidgetMetrics {
		return fmt.Errorf("a Forecast widget offers at most %d metrics", MaxForecastWidgetMetrics)
	}
	if dup := firstDuplicate(fw.MetricIDs); dup != "" {
		return fmt.Errorf("metric %s is offered twice", dup)
	}
	if fw.MaxHorizon < 1 || fw.MaxHorizon > 400 {
		return errors.New("max_horizon is 1 to 400 periods")
	}
	if fw.Horizon < 1 || fw.Horizon > fw.MaxHorizon {
		return errors.New("horizon is 1 period up to max_horizon")
	}
	if !fw.AutoSelection && len(fw.MethodIDs) == 0 {
		return errors.New("a Forecast widget offers algorithms, automatic selection, or both")
	}
	if dup := firstDuplicate(fw.MethodIDs); dup != "" {
		return fmt.Errorf("algorithm %q is offered twice", dup)
	}
	seen := map[int]bool{}
	for _, l := range fw.Levels {
		if l < 1 || l > 99 || seen[l] {
			return errors.New("levels are distinct percentages from 1 to 99")
		}
		seen[l] = true
	}
	if len(fw.Levels) > 4 {
		return errors.New("at most 4 interval levels")
	}
	if w := fw.ValidationWindows; w != nil && (*w < 0 || *w > 12) {
		return errors.New("validation_windows is 0 to 12")
	}
	for _, f := range fw.Features {
		if f.MetricID == "" || (f.Blank != "" && f.Blank != "refuse" && f.Blank != "zero") {
			return errors.New("a feature names its metric_id, and its blank is refuse or zero")
		}
	}
	for d := range fw.DefaultFilters {
		if !contains(fw.FilterDimensionIDs, d) {
			return fmt.Errorf("default_filters names dimension %s, which is not among filter_dimension_ids", d)
		}
	}
	if len(fw.Destinations) == 0 {
		return errors.New("a Forecast widget has at least one destination: where results are saved")
	}
	if len(fw.Destinations) > MaxForecastWidgetDestinations {
		return fmt.Errorf("at most %d destinations", MaxForecastWidgetDestinations)
	}
	for i, d := range fw.Destinations {
		if d.Label == "" || d.MetricID == "" || d.SourceMetricID == "" {
			return fmt.Errorf("destination %d names its label, source_metric_id and metric_id", i+1)
		}
		if !contains(fw.MetricIDs, d.SourceMetricID) {
			return fmt.Errorf("destination %q takes a metric the widget does not offer", d.Label)
		}
	}
	if fw.HistoryTo != "" && fw.HistoryTo != "previous_period" {
		return errors.New(`history_to is "" (the last period with a value) or previous_period`)
	}
	if len(fw.Accuracy) > MaxForecastWidgetDestinations {
		return fmt.Errorf("at most %d accuracy destinations", MaxForecastWidgetDestinations)
	}
	for i, a := range fw.Accuracy {
		if !accuracyKPIRe.MatchString(a.KPI) {
			return fmt.Errorf("accuracy %d: kpi is an accuracy figure the backtest scores, such as wape", i+1)
		}
		if a.MetricID == "" || a.SourceMetricID == "" {
			return fmt.Errorf("accuracy %d names its source_metric_id and metric_id", i+1)
		}
		if !contains(fw.MetricIDs, a.SourceMetricID) {
			return fmt.Errorf("accuracy %d takes a metric the widget does not offer", i+1)
		}
	}
	return nil
}

func firstDuplicate(list []string) string {
	seen := map[string]bool{}
	for _, s := range list {
		if seen[s] {
			return s
		}
		seen[s] = true
	}
	return ""
}
