package modeledit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// OptimisationWidget is widget_props.optimisation of an "optimisation"
// dashboard widget (D23 of docs/ADVISOR_FORECASTING_PLAN.md): the developer
// sets the optimisation in the widget, over the widget's grid (ref_id), and
// a person runs it there as themselves, previews the plan and saves it, as
// a Forecast widget is set up and run.
type OptimisationWidget struct {
	// Definition is the optimisation (services.OptimiseInput), without its
	// grid: the widget's. Its filters are the slice the widget opens with.
	Definition json.RawMessage `json:"definition"`
	// FilterDimensionIDs are the dimensions a person may narrow the slice
	// by; their access rules narrow it in any case.
	FilterDimensionIDs []string `json:"filter_dimension_ids,omitempty"`
	// AllowLimitValues lets a person change, for one run, the number of a
	// limit whose bound is a number (a capacity, a budget).
	AllowLimitValues bool `json:"allow_limit_values,omitempty"`
}

// ParseOptimisationWidget reads widget_props.optimisation strictly. The
// definition itself is the gateway's to check (services.ParseOptimiseInput).
func ParseOptimisationWidget(props json.RawMessage) (*OptimisationWidget, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(props, &root); err != nil {
		return nil, fmt.Errorf("widget_props is not a JSON object: %w", err)
	}
	raw, ok := root["optimisation"]
	if !ok || string(raw) == "null" {
		return nil, errors.New("an Optimisation widget needs widget_props.optimisation: what it decides and what it maximises or minimises")
	}
	var ow OptimisationWidget
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ow); err != nil {
		return nil, fmt.Errorf("widget_props.optimisation: %w", err)
	}
	if len(ow.Definition) == 0 || string(ow.Definition) == "null" {
		return nil, errors.New("widget_props.optimisation.definition is required")
	}
	if d := firstDuplicate(ow.FilterDimensionIDs); d != "" {
		return nil, fmt.Errorf("filter dimension %s is named twice", d)
	}
	return &ow, nil
}
