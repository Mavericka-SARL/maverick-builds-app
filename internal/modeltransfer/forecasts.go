package modeltransfer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Forecasts that automation runs (docs/ADVISOR_FORECASTING_PLAN.md, stage
// 4) name a revision's objects: an automation rule's forecast
// (workflow.automation_rule.forecast) and a "Run forecast" step's settings
// (the step's "forecast" in workflow_def.steps) hold the grid they read
// (grid_id) and, in the shape of a Forecast widget's settings, its metrics
// and dimensions. A new revision's copy and an imported model point them at
// their own objects, as they do a Forecast widget's.

// RemapForecastDef points a forecast definition's grid, metrics and
// dimensions at those of the maps (old id → new id); changed is false when
// nothing moved.
func RemapForecastDef(raw json.RawMessage, gridMap, metricMap, dimMap map[string]string) (json.RawMessage, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return raw, false
	}
	out, changed := RemapWidgetPropsIDs(raw, metricMap, dimMap)
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	var root map[string]any
	if dec.Decode(&root) != nil || root == nil {
		return out, changed
	}
	if g, _ := root["grid_id"].(string); g != "" {
		if n, ok := gridMap[g]; ok && n != g {
			root["grid_id"] = n
			b, err := json.Marshal(root)
			if err == nil {
				return b, true
			}
		}
	}
	return out, changed
}

// stepSettingsKeys: the step types that run a job by themselves, and the
// key holding their settings.
var stepSettingsKeys = map[string]string{"forecast": "forecast", "optimise": "optimisation"}

// MapStepForecasts rewrites with fn the settings of each "Run forecast" and
// "Run optimisation" step of a workflow's steps (kind: the step's type,
// "forecast" or "optimise"); other steps are left exactly as they are.
// changed is false when no step's settings moved.
func MapStepForecasts(steps json.RawMessage, fn func(kind string, raw json.RawMessage) (json.RawMessage, bool)) (json.RawMessage, bool) {
	if !bytes.Contains(steps, []byte(`"forecast"`)) && !bytes.Contains(steps, []byte(`"optimise"`)) {
		return steps, false
	}
	var arr []map[string]json.RawMessage
	if json.Unmarshal(steps, &arr) != nil {
		return steps, false
	}
	changed := false
	for _, s := range arr {
		var t string
		_ = json.Unmarshal(s["type"], &t)
		kind := strings.ToLower(t)
		key, ok := stepSettingsKeys[kind]
		if !ok || len(s[key]) == 0 || string(s[key]) == "null" {
			continue
		}
		if out, ok := fn(kind, s[key]); ok {
			s[key] = out
			changed = true
		}
	}
	if !changed {
		return steps, false
	}
	out, err := json.Marshal(arr)
	if err != nil {
		return steps, false
	}
	return out, true
}

// RemapRevisionForecasts points the forecasts of revisionID's rules and
// workflows, copied from srcRevisionID, at revisionID's own grids, metrics
// and dimensions (matched by name, as the copy matches them).
func RemapRevisionForecasts(ctx context.Context, tx pgx.Tx, modelID, revisionID, srcRevisionID string) error {
	maps := map[string]map[string]string{}
	for _, table := range []string{"grid_def", "metric_def", "dimension_def"} {
		rows, err := tx.Query(ctx, `
			SELECT o.id::text, n.id::text FROM model.`+table+` o
			JOIN model.`+table+` n ON n.model_id = o.model_id AND n.name = o.name AND n.revision_id = $2::uuid
			WHERE o.model_id = $1::uuid AND o.revision_id = $3::uuid`, modelID, revisionID, srcRevisionID)
		if err != nil {
			return fmt.Errorf("%s map: %w", table, err)
		}
		m := map[string]string{}
		for rows.Next() {
			var o, n string
			if err := rows.Scan(&o, &n); err != nil {
				rows.Close()
				return err
			}
			m[o] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		maps[table] = m
	}
	remap := func(raw json.RawMessage) (json.RawMessage, bool) {
		return RemapForecastDef(raw, maps["grid_def"], maps["metric_def"], maps["dimension_def"])
	}
	// An optimisation's settings: its grid, and its definition's metrics,
	// time dimension, filters and limits' groups.
	remapOpt := func(raw json.RawMessage) (json.RawMessage, bool) {
		return RemapOptimisationDef(raw, maps["grid_def"], maps["metric_def"], maps["dimension_def"])
	}
	byKind := func(kind string, raw json.RawMessage) (json.RawMessage, bool) {
		if kind == "optimise" {
			return remapOpt(raw)
		}
		return remap(raw)
	}
	type row struct {
		id  string
		raw []byte
	}
	load := func(sql string) ([]row, error) {
		rows, err := tx.Query(ctx, sql, modelID, revisionID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.raw); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	}
	rules, err := load(`SELECT r.id::text, r.forecast FROM workflow.automation_rule r
		WHERE r.application_id = (SELECT application_id FROM core.model WHERE id = $1::uuid)
		  AND r.revision_id = $2::uuid AND r.forecast IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("rule forecasts: %w", err)
	}
	for _, r := range rules {
		if out, changed := remap(r.raw); changed {
			if _, err := tx.Exec(ctx, `UPDATE workflow.automation_rule SET forecast = $2::jsonb WHERE id = $1::uuid`, r.id, string(out)); err != nil {
				return fmt.Errorf("rule forecast: %w", err)
			}
		}
	}
	optRules, err := load(`SELECT r.id::text, r.optimisation FROM workflow.automation_rule r
		WHERE r.application_id = (SELECT application_id FROM core.model WHERE id = $1::uuid)
		  AND r.revision_id = $2::uuid AND r.optimisation IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("rule optimisations: %w", err)
	}
	for _, r := range optRules {
		if out, changed := remapOpt(r.raw); changed {
			if _, err := tx.Exec(ctx, `UPDATE workflow.automation_rule SET optimisation = $2::jsonb WHERE id = $1::uuid`, r.id, string(out)); err != nil {
				return fmt.Errorf("rule optimisation: %w", err)
			}
		}
	}
	defs, err := load(`SELECT d.id::text, d.steps FROM workflow.workflow_def d
		WHERE d.application_id = (SELECT application_id FROM core.model WHERE id = $1::uuid)
		  AND d.revision_id = $2::uuid AND (d.steps::text LIKE '%"forecast"%' OR d.steps::text LIKE '%"optimise"%')`)
	if err != nil {
		return fmt.Errorf("workflow forecasts: %w", err)
	}
	for _, d := range defs {
		if out, changed := MapStepForecasts(d.raw, byKind); changed {
			if _, err := tx.Exec(ctx, `UPDATE workflow.workflow_def SET steps = $2::jsonb WHERE id = $1::uuid`, d.id, string(out)); err != nil {
				return fmt.Errorf("workflow forecast step: %w", err)
			}
		}
	}
	// A rule's trigger settings (migration 227): a KPI threshold's metric
	// and slice, a workflow event's workflow.
	wfMap := map[string]string{}
	wrows, err := tx.Query(ctx, `
		SELECT o.id::text, n.id::text FROM workflow.workflow_def o
		JOIN workflow.workflow_def n ON n.application_id = o.application_id AND n.name = o.name AND n.revision_id = $2::uuid
		WHERE o.application_id = (SELECT application_id FROM core.model WHERE id = $1::uuid) AND o.revision_id = $3::uuid`,
		modelID, revisionID, srcRevisionID)
	if err != nil {
		return fmt.Errorf("workflow map: %w", err)
	}
	for wrows.Next() {
		var o, n string
		if err := wrows.Scan(&o, &n); err != nil {
			wrows.Close()
			return err
		}
		wfMap[o] = n
	}
	wrows.Close()
	triggers, err := load(`SELECT r.id::text, r.trigger_config FROM workflow.automation_rule r
		WHERE r.application_id = (SELECT application_id FROM core.model WHERE id = $1::uuid)
		  AND r.revision_id = $2::uuid AND r.trigger_config <> '{}'::jsonb`)
	if err != nil {
		return fmt.Errorf("rule triggers: %w", err)
	}
	for _, r := range triggers {
		if out, changed := RemapTriggerConfig(r.raw, maps["metric_def"], maps["dimension_def"], wfMap); changed {
			if _, err := tx.Exec(ctx, `UPDATE workflow.automation_rule SET trigger_config = $2::jsonb WHERE id = $1::uuid`, r.id, string(out)); err != nil {
				return fmt.Errorf("rule trigger: %w", err)
			}
		}
	}
	return nil
}

// RemapTriggerConfigWorkflows points an imported trigger's workflow at the
// imported workflow (the other ids are resolved as every document's are).
func RemapTriggerConfigWorkflows(raw json.RawMessage, wfMap map[string]string) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	out, _ := RemapTriggerConfig(raw, nil, nil, wfMap)
	return out
}

// RemapTriggerConfig points a rule's trigger settings at the maps' objects:
// metric_id, every dimension_id and workflow_def_id, wherever they are.
func RemapTriggerConfig(raw json.RawMessage, metricMap, dimMap, wfMap map[string]string) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if dec.Decode(&root) != nil {
		return raw, false
	}
	maps := map[string]map[string]string{"metric_id": metricMap, "dimension_id": dimMap, "workflow_def_id": wfMap}
	changed := false
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				if m, ok := maps[k]; ok {
					if id, ok := x.(string); ok {
						if n, ok := m[id]; ok && n != id {
							t[k] = n
							changed = true
						}
					}
					continue
				}
				walk(x)
			}
		case []any:
			for _, x := range t {
				walk(x)
			}
		}
	}
	walk(root)
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return raw, false
	}
	return out, true
}

// RemapOptimisationDef points an optimisation's definition (an
// Optimisation widget's, D23) at the maps' objects: its grid, every metric_id,
// the time dimension, the filters' dimensions (keys) and each limit's
// group_by dimensions. changed is false when nothing moved.
func RemapOptimisationDef(raw json.RawMessage, gridMap, metricMap, dimMap map[string]string) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if dec.Decode(&root) != nil {
		return raw, false
	}
	changed := false
	swap := func(m map[string]string, v any) any {
		if s, ok := v.(string); ok {
			if n, ok := m[s]; ok && n != s {
				changed = true
				return n
			}
		}
		return v
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				switch k {
				case "grid_id":
					t[k] = swap(gridMap, x)
				case "metric_id":
					t[k] = swap(metricMap, x)
				case "time_dimension_id":
					t[k] = swap(dimMap, x)
				case "group_by":
					if arr, ok := x.([]any); ok {
						for i := range arr {
							arr[i] = swap(dimMap, arr[i])
						}
					}
				case "filters":
					if obj, ok := x.(map[string]any); ok {
						next := make(map[string]any, len(obj))
						for d, codes := range obj {
							if n, ok := dimMap[d]; ok && n != d {
								changed = true
								d = n
							}
							next[d] = codes
						}
						t[k] = next
					}
				default:
					t[k] = walk(x)
				}
			}
			return t
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
			return t
		}
		return v
	}
	root = walk(root)
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return raw, false
	}
	return out, true
}
