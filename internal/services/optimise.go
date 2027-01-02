package services

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// An optimisation (stage 5a of docs/ADVISOR_FORECASTING_PLAN.md, PLN-01 and
// PLN-02): the definition a developer keeps in a revision, which is also the
// engine's input (forecasting/mvx_forecasting/optimise.py). The gateway
// checks it against the grid on every save and run; the engine checks it
// again against the values it reads.

// OptimiseInput is an optimisation's definition.
type OptimiseInput struct {
	Kind            string              `json:"kind,omitempty"`
	GridID          string              `json:"grid_id"`
	TimeDimensionID string              `json:"time_dimension_id,omitempty"`
	Filters         map[string][]string `json:"filters,omitempty"`
	Decision        OptimiseDecision    `json:"decision"`
	Objective       OptimiseObjective   `json:"objective"`
	Limits          []OptimiseLimit     `json:"limits,omitempty"`
	Solver          string              `json:"solver"`
	TimeLimit       float64             `json:"time_limit_seconds"`
	// Blank: "refuse" (a blank coefficient or bound stops the run, naming
	// it) or "zero" (counted as 0).
	Blank string `json:"blank,omitempty"`
}

// OptimiseDecision is the cells decided: one input metric's, in the slice.
type OptimiseDecision struct {
	MetricID string         `json:"metric_id"`
	Integer  bool           `json:"integer,omitempty"`
	Lower    *OptimiseValue `json:"lower"`
	Upper    *OptimiseValue `json:"upper,omitempty"`
}

// OptimiseObjective is what is maximised or minimised: each decision times
// its coefficient, summed.
type OptimiseObjective struct {
	Sense       string         `json:"sense"`
	Coefficient *OptimiseValue `json:"coefficient,omitempty"`
}

// OptimiseLimit is, per group of decisions, their sum (each times the
// coefficient) against a bound.
type OptimiseLimit struct {
	Label       string         `json:"label"`
	GroupBy     []string       `json:"group_by,omitempty"`
	Coefficient *OptimiseValue `json:"coefficient,omitempty"`
	Op          string         `json:"op"`
	Bound       *OptimiseValue `json:"bound"`
}

// OptimiseValue is a number, or a metric: its value at the decision's cell
// (a coefficient or a decision's bound), or its total over a limit's group.
type OptimiseValue struct {
	Value    *float64 `json:"value,omitempty"`
	MetricID string   `json:"metric_id,omitempty"`
}

// Limits on a definition, the engine's own.
const (
	MaxOptimiseLimits    = 50
	MaxOptimiseTimeLimit = 600
)

// ParseOptimiseInput reads a definition strictly: unknown fields are refused.
func ParseOptimiseInput(raw []byte) (*OptimiseInput, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var in OptimiseInput
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("invalid optimisation: %w", err)
	}
	if in.Kind != "" && in.Kind != "optimise" {
		return nil, errors.New("kind is optimise")
	}
	in.Kind = ""
	if in.TimeLimit == 0 {
		in.TimeLimit = 30
	}
	if in.Blank == "" {
		in.Blank = "refuse"
	}
	if in.Objective.Sense == "" {
		in.Objective.Sense = "maximise"
	}
	return &in, in.validate()
}

func (v *OptimiseValue) check(what string) error {
	if v == nil {
		return nil
	}
	if (v.Value == nil) == (v.MetricID == "") {
		return fmt.Errorf("%s: give either value or metric_id", what)
	}
	if v.Value != nil && (math.IsNaN(*v.Value) || math.IsInf(*v.Value, 0)) {
		return fmt.Errorf("%s: value is a number", what)
	}
	return nil
}

func (in *OptimiseInput) validate() error {
	if in.GridID == "" || in.Decision.MetricID == "" {
		return errors.New("grid_id and decision.metric_id are required")
	}
	if in.Decision.Lower == nil {
		return errors.New("the decisions need a lower bound (0, for quantities)")
	}
	if err := in.Decision.Lower.check("the decisions' lower bound"); err != nil {
		return err
	}
	if err := in.Decision.Upper.check("the decisions' upper bound"); err != nil {
		return err
	}
	if in.Objective.Sense != "maximise" && in.Objective.Sense != "minimise" {
		return errors.New("objective.sense is maximise or minimise")
	}
	if err := in.Objective.Coefficient.check("the objective's coefficient"); err != nil {
		return err
	}
	if in.TimeLimit < 1 || in.TimeLimit > MaxOptimiseTimeLimit {
		return fmt.Errorf("time_limit_seconds is from 1 to %d", MaxOptimiseTimeLimit)
	}
	if in.Blank != "refuse" && in.Blank != "zero" {
		return errors.New("blank is refuse or zero")
	}
	if in.Solver == "" {
		return errors.New("solver is required: one of the solvers this server offers")
	}
	if len(in.Limits) > MaxOptimiseLimits {
		return fmt.Errorf("at most %d limits", MaxOptimiseLimits)
	}
	for i, l := range in.Limits {
		what := fmt.Sprintf("limit %d", i+1)
		if l.Label != "" {
			what = fmt.Sprintf("limit %q", l.Label)
		}
		if l.Op != "<=" && l.Op != ">=" && l.Op != "=" {
			return fmt.Errorf("%s: op is <=, >= or =", what)
		}
		if l.Bound == nil {
			return fmt.Errorf("%s: a bound is required", what)
		}
		if err := l.Bound.check(what + "'s bound"); err != nil {
			return err
		}
		if err := l.Coefficient.check(what + "'s coefficient"); err != nil {
			return err
		}
	}
	return nil
}

// MetricIDs are the metrics the definition reads: the decisions' first.
func (in *OptimiseInput) MetricIDs() []string {
	ids := []string{in.Decision.MetricID}
	add := func(v *OptimiseValue) {
		if v != nil && v.MetricID != "" && !slices.Contains(ids, v.MetricID) {
			ids = append(ids, v.MetricID)
		}
	}
	add(in.Decision.Lower)
	add(in.Decision.Upper)
	add(in.Objective.Coefficient)
	for _, l := range in.Limits {
		add(l.Coefficient)
		add(l.Bound)
	}
	return ids
}

// Check checks the definition against the grid as the person sees it: its
// metrics are on the grid and run along its time dimension, the decisions'
// metric is an input, filters and groups name the grid's dimensions (a
// group, the decisions' own), and the filters' members exist.
func (in *OptimiseInput) Check(desc GridDesc) error {
	if _, err := Plan(in.Spec(), desc); err != nil {
		return err
	}
	var dec DescMetric
	for _, m := range desc.Metrics {
		if m.ID == in.Decision.MetricID {
			dec = m
		}
	}
	if !dec.IsInput {
		return fmt.Errorf("%s is calculated: the decisions are the cells of an input metric", metricShown(dec))
	}
	own := dec.DimensionIDs
	if len(own) == 0 {
		for _, d := range desc.Dimensions {
			own = append(own, d.ID)
		}
	}
	for _, l := range in.Limits {
		for _, d := range l.GroupBy {
			if !slices.Contains(own, d) {
				return fmt.Errorf("limit %q groups by a dimension %s does not have", l.Label, metricShown(dec))
			}
		}
	}
	return nil
}

// Spec is the read the engine makes for the definition.
func (in *OptimiseInput) Spec() SeriesSpec {
	return SeriesSpec{GridID: in.GridID, MetricIDs: in.MetricIDs(), TimeDimensionID: in.TimeDimensionID,
		Filters: in.Filters, EmptyFor: []string{in.Decision.MetricID}}
}

// EngineInput is the job's input: the definition, as the engine takes it.
func (in *OptimiseInput) EngineInput() (json.RawMessage, error) {
	c := *in
	c.Kind = "optimise"
	return json.Marshal(c)
}

// Describe is the definition in a line, for lists and audit.
func (in *OptimiseInput) Describe() string {
	return strings.Join([]string{in.Objective.Sense, in.Solver, fmt.Sprintf("%d limits", len(in.Limits))}, ", ")
}

// RequiredMethods are the methods, reconciliation and solver a job of kind
// with input names: a worker claims it only if its library holds them all
// (stage 5b). A forecast that names no method runs the engine's defaults,
// which every engine holds.
func RequiredMethods(kind string, input json.RawMessage) []string {
	switch kind {
	case "forecast":
		var in struct {
			Methods   []string `json:"methods"`
			Reconcile *struct {
				Method string `json:"method"`
			} `json:"reconcile"`
			Custom map[string]struct {
				RunsIn string `json:"runs_in"`
			} `json:"custom_methods"`
		}
		if json.Unmarshal(input, &in) != nil {
			return nil
		}
		var out []string
		for _, m := range in.Methods {
			if strings.HasPrefix(m, RemotePrefix) {
				// Called through the gateway: what the engine needs is its
				// remote adapter.
				if !slices.Contains(out, RemoteAdapter) {
					out = append(out, RemoteAdapter)
				}
				continue
			}
			if strings.HasPrefix(m, CustomPrefix) {
				// Run in the sandbox: an engine that has one; or in the AI
				// provider's, through the gateway (D19).
				need := CustomAdapter
				if in.Custom[m].RunsIn == "provider" {
					need = ProviderAdapter
				}
				if !slices.Contains(out, need) {
					out = append(out, need)
				}
				continue
			}
			out = append(out, m)
		}
		if in.Reconcile != nil && in.Reconcile.Method != "" {
			out = append(out, in.Reconcile.Method)
		}
		return out
	case "optimise":
		var in struct {
			Solver string `json:"solver"`
		}
		if json.Unmarshal(input, &in) != nil || in.Solver == "" {
			return nil
		}
		return []string{in.Solver}
	}
	return nil
}
