package modelcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// ── Forecasts and optimisations naming what their grid no longer holds ──────
//
// A Forecast or Optimisation widget, a rule that runs a forecast and a
// workflow's "Run forecast" step name the grid they read and that grid's
// metrics and dimensions (docs/ADVISOR_FORECASTING_PLAN.md, D23). Deleting a
// metric, or taking it or a dimension off the grid, is allowed and checks
// only formulas: the setting kept the old id, and the widget then offered
// less without a word, or a run was refused. This rule says which setting
// names what, and where (owner, 2026-12-30: the widgets must be consistent
// with grids, metrics, triggers and workflows).

var ruleServiceRefs = Rule{ID: "service_refs", Title: "Forecast or optimisation naming what its grid no longer holds", Severity: SeverityWarning,
	Run: func(ctx context.Context, rc *revisionContext) ([]Finding, error) {
		grids, err := rc.gridsOfRevision(ctx)
		if err != nil {
			return nil, err
		}
		var out []Finding
		report := func(kind, id, name, where string, problems []string) {
			if len(problems) == 0 {
				return
			}
			sort.Strings(problems)
			out = append(out, Finding{Object: Object{Kind: kind, ID: id, Name: name, Dashboard: where},
				Key:     key("service_refs", kind, where, name),
				Message: fmt.Sprintf("%s names %s.", strings.TrimSpace(name+" "+where), strings.Join(problems, "; ")),
				Fix:     "Open its settings and choose again from the grid as it is now, or put the metric or dimension back on the grid."})
		}

		rows, err := rc.q.Query(ctx, `
			SELECT w.id::text, w.widget_type, COALESCE(NULLIF(w.title, ''), w.widget_type), d.name, COALESCE(w.ref_id, ''), COALESCE(w.widget_props, '{}'::jsonb)
			FROM model.dashboard_widget w JOIN model.dashboard_def d ON d.id = w.dashboard_id
			WHERE d.revision_id = $1::uuid AND w.widget_type IN ('forecast', 'optimisation') ORDER BY d.name, w.sort_order`, rc.revisionID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, wtype, title, dash, gridID string
			var raw json.RawMessage
			if err := rows.Scan(&id, &wtype, &title, &dash, &gridID, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			var props map[string]json.RawMessage
			_ = json.Unmarshal(raw, &props)
			name := fmt.Sprintf("The %s widget %q on dashboard", map[string]string{"forecast": "Forecast", "optimisation": "Optimisation"}[wtype], title)
			if wtype == "forecast" {
				report("widget", id, name, dash, rc.forecastProblems(grids, gridID, props["forecast"]))
			} else {
				report("widget", id, name, dash, rc.optimisationProblems(grids, gridID, props["optimisation"]))
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}

		// Rules that run a forecast or an optimisation, and workflows' "Run
		// forecast" and "Run optimisation" steps.
		rows, err = rc.q.Query(ctx, `
			SELECT id::text, name, action, COALESCE(CASE WHEN action = 'optimise' THEN optimisation ELSE forecast END, 'null'::jsonb)
			FROM workflow.automation_rule
			WHERE revision_id = $1::uuid AND action IN ('forecast', 'optimise') ORDER BY name`, rc.revisionID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, name, action string
			var raw json.RawMessage
			if err := rows.Scan(&id, &name, &action, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			report("automation_rule", id, fmt.Sprintf("The rule %q", name), "", rc.settingsProblems(grids, action, raw))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows, err = rc.q.Query(ctx, `
			SELECT id::text, name, COALESCE(steps, '[]'::jsonb) FROM workflow.workflow_def
			WHERE revision_id = $1::uuid AND (steps::text LIKE '%"forecast"%' OR steps::text LIKE '%"optimise"%') ORDER BY name`, rc.revisionID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id, name string
			var raw json.RawMessage
			if err := rows.Scan(&id, &name, &raw); err != nil {
				return nil, err
			}
			var steps []struct {
				Name         string          `json:"name"`
				Type         string          `json:"type"`
				Forecast     json.RawMessage `json:"forecast"`
				Optimisation json.RawMessage `json:"optimisation"`
			}
			_ = json.Unmarshal(raw, &steps)
			for _, s := range steps {
				settings, kind := s.Forecast, "forecast"
				if strings.EqualFold(s.Type, "optimise") {
					settings, kind = s.Optimisation, "optimise"
				} else if !strings.EqualFold(s.Type, "forecast") {
					continue
				}
				report("workflow", id, fmt.Sprintf("The step %q of workflow %q", s.Name, name), "", rc.settingsProblems(grids, kind, settings))
			}
		}
		return out, rows.Err()
	}}

// settingsProblems checks a rule's or a step's settings: a forecast's
// ({grid_id, forecast}) or an optimisation's ({grid_id, definition}).
func (rc *revisionContext) settingsProblems(grids map[string]*gridContents, kind string, raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var def struct {
		GridID     string          `json:"grid_id"`
		Forecast   json.RawMessage `json:"forecast"`
		Definition json.RawMessage `json:"definition"`
	}
	if json.Unmarshal(raw, &def) != nil {
		return nil
	}
	if kind == "optimise" {
		wrapped, _ := json.Marshal(map[string]json.RawMessage{"definition": def.Definition})
		return rc.optimisationProblems(grids, def.GridID, wrapped)
	}
	return rc.forecastProblems(grids, def.GridID, def.Forecast)
}

// gridContents is a grid's metrics and dimensions, by id.
type gridContents struct {
	name    string
	metrics map[string]bool
	dims    map[string]bool
}

// gridsOfRevision is every grid of the revision with its metrics and
// dimensions.
func (rc *revisionContext) gridsOfRevision(ctx context.Context) (map[string]*gridContents, error) {
	grids := map[string]*gridContents{}
	rows, err := rc.q.Query(ctx, `SELECT id::text, name FROM model.grid_def WHERE revision_id = $1::uuid`, rc.revisionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, err
		}
		grids[id] = &gridContents{name: name, metrics: map[string]bool{}, dims: map[string]bool{}}
	}
	rows.Close()
	for _, q := range []struct {
		sql  string
		into func(g *gridContents) map[string]bool
	}{
		{`SELECT gm.grid_id::text, gm.metric_id::text FROM model.grid_metric gm JOIN model.grid_def g ON g.id = gm.grid_id WHERE g.revision_id = $1::uuid`,
			func(g *gridContents) map[string]bool { return g.metrics }},
		{`SELECT gd.grid_id::text, gd.dimension_id::text FROM model.grid_dimension gd JOIN model.grid_def g ON g.id = gd.grid_id WHERE g.revision_id = $1::uuid`,
			func(g *gridContents) map[string]bool { return g.dims }},
	} {
		rows, err := rc.q.Query(ctx, q.sql, rc.revisionID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var gid, oid string
			if err := rows.Scan(&gid, &oid); err != nil {
				rows.Close()
				return nil, err
			}
			if g := grids[gid]; g != nil {
				q.into(g)[oid] = true
			}
		}
		rows.Close()
	}
	return grids, nil
}

// metricName is a metric's name in the revision, or "a deleted metric".
func (rc *revisionContext) metricName(id string) (string, bool) {
	for _, m := range rc.metrics {
		if m.ID == id {
			return m.Name, true
		}
	}
	return "", false
}

func (rc *revisionContext) dimName(id string) (string, bool) {
	if d := rc.dims[id]; d != nil {
		return d.Name, true
	}
	return "", false
}

// refChecker gathers what a setting names that its grid does not hold.
type refChecker struct {
	rc       *revisionContext
	grid     *gridContents
	problems []string
	seen     map[string]bool
}

func (c *refChecker) add(p string) {
	if !c.seen[p] {
		c.seen[p] = true
		c.problems = append(c.problems, p)
	}
}

// onGrid: a metric the setting reads, which must be on its grid.
func (c *refChecker) onGrid(id, what string) {
	if id == "" {
		return
	}
	name, ok := c.rc.metricName(id)
	switch {
	case !ok:
		c.add(fmt.Sprintf("a deleted metric as %s", what))
	case !c.grid.metrics[id]:
		c.add(fmt.Sprintf("%s as %s, which grid %s does not hold", name, what, c.grid.name))
	}
}

// exists: a metric the setting writes into, on any grid of the revision.
func (c *refChecker) exists(id, what string) {
	if id == "" {
		return
	}
	if _, ok := c.rc.metricName(id); !ok {
		c.add(fmt.Sprintf("a deleted metric as %s", what))
	}
}

func (c *refChecker) dimOnGrid(id, what string) {
	if id == "" {
		return
	}
	name, ok := c.rc.dimName(id)
	switch {
	case !ok:
		c.add(fmt.Sprintf("a deleted dimension as %s", what))
	case !c.grid.dims[id]:
		c.add(fmt.Sprintf("%s as %s, which grid %s does not have", name, what, c.grid.name))
	}
}

func (c *refChecker) dimExists(id, what string) {
	if _, ok := c.rc.dimName(id); !ok {
		c.add(fmt.Sprintf("a deleted dimension as %s", what))
	}
}

func (rc *revisionContext) checker(grids map[string]*gridContents, gridID string) (*refChecker, []string) {
	g := grids[gridID]
	if g == nil {
		return nil, []string{"a grid that is no longer in this revision"}
	}
	return &refChecker{rc: rc, grid: g, seen: map[string]bool{}}, nil
}

// forecastProblems checks a Forecast widget's settings (or a forecast
// definition's) against its grid.
func (rc *revisionContext) forecastProblems(grids map[string]*gridContents, gridID string, raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	c, gone := rc.checker(grids, gridID)
	if c == nil {
		return gone
	}
	var f struct {
		MetricIDs          []string            `json:"metric_ids"`
		TimeDimensionID    string              `json:"time_dimension_id"`
		FilterDimensionIDs []string            `json:"filter_dimension_ids"`
		DefaultFilters     map[string][]string `json:"default_filters"`
		Features           []struct {
			MetricID string `json:"metric_id"`
		} `json:"features"`
		Destinations []struct {
			SourceMetricID string            `json:"source_metric_id"`
			MetricID       string            `json:"metric_id"`
			FixedMembers   map[string]string `json:"fixed_members"`
		} `json:"destinations"`
		Accuracy []struct {
			SourceMetricID string            `json:"source_metric_id"`
			MetricID       string            `json:"metric_id"`
			FixedMembers   map[string]string `json:"fixed_members"`
		} `json:"accuracy"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	for _, id := range f.MetricIDs {
		c.onGrid(id, "the metric forecast")
	}
	for _, x := range f.Features {
		c.onGrid(x.MetricID, "the feature")
	}
	c.dimOnGrid(f.TimeDimensionID, "the time dimension")
	for _, id := range f.FilterDimensionIDs {
		c.dimOnGrid(id, "the filter dimension")
	}
	for id := range f.DefaultFilters {
		c.dimOnGrid(id, "a default filter's dimension")
	}
	for _, d := range f.Destinations {
		c.onGrid(d.SourceMetricID, "the destination's forecast metric")
		c.exists(d.MetricID, "the destination metric")
		for id := range d.FixedMembers {
			c.dimExists(id, "a destination's fixed dimension")
		}
	}
	for _, a := range f.Accuracy {
		c.exists(a.MetricID, "the accuracy metric")
		for id := range a.FixedMembers {
			c.dimExists(id, "an accuracy figure's fixed dimension")
		}
	}
	return c.problems
}

// optimisationProblems checks an Optimisation widget's settings against its
// grid: every metric its definition reads, its time dimension, its filters
// and limits' groups, and the dimensions people may narrow.
func (rc *revisionContext) optimisationProblems(grids map[string]*gridContents, gridID string, raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	c, gone := rc.checker(grids, gridID)
	if c == nil {
		return gone
	}
	var o struct {
		FilterDimensionIDs []string `json:"filter_dimension_ids"`
		Definition         struct {
			TimeDimensionID string              `json:"time_dimension_id"`
			Filters         map[string][]string `json:"filters"`
			Decision        struct {
				MetricID string `json:"metric_id"`
				Lower    *struct {
					MetricID string `json:"metric_id"`
				} `json:"lower"`
				Upper *struct {
					MetricID string `json:"metric_id"`
				} `json:"upper"`
			} `json:"decision"`
			Objective struct {
				Coefficient *struct {
					MetricID string `json:"metric_id"`
				} `json:"coefficient"`
			} `json:"objective"`
			Limits []struct {
				Label       string   `json:"label"`
				GroupBy     []string `json:"group_by"`
				Coefficient *struct {
					MetricID string `json:"metric_id"`
				} `json:"coefficient"`
				Bound *struct {
					MetricID string `json:"metric_id"`
				} `json:"bound"`
			} `json:"limits"`
		} `json:"definition"`
	}
	if json.Unmarshal(raw, &o) != nil {
		return nil
	}
	d := o.Definition
	c.onGrid(d.Decision.MetricID, "the metric decided")
	if d.Decision.Lower != nil {
		c.onGrid(d.Decision.Lower.MetricID, "the lower bound")
	}
	if d.Decision.Upper != nil {
		c.onGrid(d.Decision.Upper.MetricID, "the upper bound")
	}
	if d.Objective.Coefficient != nil {
		c.onGrid(d.Objective.Coefficient.MetricID, "the objective's metric")
	}
	c.dimOnGrid(d.TimeDimensionID, "the time dimension")
	for id := range d.Filters {
		c.dimOnGrid(id, "a filter's dimension")
	}
	for _, l := range d.Limits {
		what := fmt.Sprintf("limit %q's", l.Label)
		if l.Coefficient != nil {
			c.onGrid(l.Coefficient.MetricID, what+" metric")
		}
		if l.Bound != nil {
			c.onGrid(l.Bound.MetricID, what+" bound")
		}
		for _, g := range l.GroupBy {
			c.dimOnGrid(g, what+" group")
		}
	}
	for _, id := range o.FilterDimensionIDs {
		c.dimOnGrid(id, "the filter dimension")
	}
	return c.problems
}
