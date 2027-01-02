package modeltransfer

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

// RemapWidgetPropsIDs rewrites every metric and dimension ID embedded in a
// dashboard widget's widget_props JSON through the supplied old→new maps and
// reports whether anything changed.
//
// model.dashboard_widget references other entities in two places, not one:
// the ref_id column (which every copy path already remaps) and this JSON
// blob, which carries IDs of its own:
//
//	chart.dimension_id        plotted dimension
//	chart.metric_ids[]        series metrics (bar/line/pie/histogram)
//	chart.x_metric_id         scatter X metric
//	chart.y_metric_id         scatter Y metric
//	kpi_scope.dimension_id    dimension a metric_kpi widget is scoped to
//	kpi_compare.dimension_id  dimension of the member a KPI is compared with
//	chart.actual_metric_id    the flag metric marking a chart's actual periods
//
// plus chart.context_defaults, whose KEYS are dimension IDs (its values are
// member codes, which copy verbatim and need no remap), chart.series_names,
// whose KEYS are metric IDs (its values are legend names), and a grid
// widget's saved layout:
//
//	default_view.rows[]       ordered axis entries: "__metrics__" or a dimension ID
//	default_view.cols[]       same
//	default_view.context[]    same
//	default_view.filter_sel   KEYS are dimension IDs, values are member codes
//	metric_ids[]              the metrics a grid widget shows, in order
//	show_members              KEYS are dimension IDs, values the member codes
//	                          a grid widget's axis shows, in order
//	row_sort.metric_id        the metric a grid widget's rows are sorted by
//
// A stale default_view is the quiet failure of the lot: the planning grid
// filters its saved axes down to IDs it recognises, so the widget still
// renders, but with every dimension gone from its rows, columns and context
// and every saved filter ignored.
//
// Metrics and dimensions are revision-scoped, so every copy — a revision
// duplicate, a package import, a deployment build — gives them new UUIDs.
// Leaving the blob alone strands the chart on the source's IDs: the chart
// endpoint then rejects it outright ("plotted dimension not found in grid"),
// while a stale kpi_scope fails silently, falling back to the metric's
// unscoped grand total and displaying a number for the whole model where the
// widget promised one member.
//
// Unknown keys are preserved untouched (font_size, button_color,
// sync_context, the automation_button static context …), as are IDs absent
// from the maps — matching the "skip what doesn't resolve" tolerance the rest
// of this package applies to references it cannot map.
func RemapWidgetPropsIDs(props []byte, metricMap, dimMap map[string]string) ([]byte, bool) {
	if len(props) == 0 || len(metricMap)+len(dimMap) == 0 {
		return props, false
	}
	// UseNumber so untouched numeric props (font_size, bin_count, pos …)
	// round-trip through the re-marshal exactly as written rather than
	// through float64.
	dec := json.NewDecoder(bytes.NewReader(props))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil || root == nil {
		return props, false
	}

	changed := false
	remapStr := func(m map[string]string, container map[string]any, key string) {
		old, ok := container[key].(string)
		if !ok || old == "" {
			return
		}
		if next, ok := m[old]; ok && next != old {
			container[key] = next
			changed = true
		}
	}

	// remapKeys rewrites the KEYS of an object keyed by dimension ID
	// (chart.context_defaults, default_view.filter_sel) or metric ID
	// (chart.series_names); the values are data and copy verbatim. It rebuilds the object rather than mutating in
	// place so a remapped key can't collide with one not yet visited.
	remapKeys := func(m map[string]string, container map[string]any, key string) {
		byID, ok := container[key].(map[string]any)
		if !ok || len(byID) == 0 {
			return
		}
		rebuilt := make(map[string]any, len(byID))
		for id, v := range byID {
			if next, ok := m[id]; ok && next != id {
				id = next
				changed = true
			}
			rebuilt[id] = v
		}
		container[key] = rebuilt
	}

	if chart, ok := root["chart"].(map[string]any); ok {
		remapStr(dimMap, chart, "dimension_id")
		remapStr(metricMap, chart, "x_metric_id")
		remapStr(metricMap, chart, "y_metric_id")
		remapStr(metricMap, chart, "actual_metric_id")

		if ids, ok := chart["metric_ids"].([]any); ok {
			for i, raw := range ids {
				old, ok := raw.(string)
				if !ok {
					continue
				}
				if next, ok := metricMap[old]; ok && next != old {
					ids[i] = next
					changed = true
				}
			}
		}

		remapKeys(dimMap, chart, "context_defaults")
		remapKeys(metricMap, chart, "series_names")
	}

	if ids, ok := root["metric_ids"].([]any); ok {
		for i, raw := range ids {
			old, ok := raw.(string)
			if !ok {
				continue
			}
			if next, ok := metricMap[old]; ok && next != old {
				ids[i] = next
				changed = true
			}
		}
	}

	if scope, ok := root["kpi_scope"].(map[string]any); ok {
		remapStr(dimMap, scope, "dimension_id")
	}
	if cmp, ok := root["kpi_compare"].(map[string]any); ok {
		remapStr(dimMap, cmp, "dimension_id")
	}

	if view, ok := root["default_view"].(map[string]any); ok {
		// rows/cols/context hold dimension IDs plus the "__metrics__"
		// sentinel, which is in no map and so is left where it is — order
		// is the layout, so the lists are rewritten in place, never rebuilt.
		for _, axis := range []string{"rows", "cols", "context"} {
			ids, ok := view[axis].([]any)
			if !ok {
				continue
			}
			for i, raw := range ids {
				old, ok := raw.(string)
				if !ok {
					continue
				}
				if next, ok := dimMap[old]; ok && next != old {
					ids[i] = next
					changed = true
				}
			}
		}
		remapKeys(dimMap, view, "filter_sel")
	}

	remapKeys(dimMap, root, "show_members")
	if rs, ok := root["row_sort"].(map[string]any); ok {
		remapStr(metricMap, rs, "metric_id")
	}
	// A rolling window (grid and chart): the time dimension and the date metric
	// it starts at (2026-11-20).
	if win, ok := root["time_window"].(map[string]any); ok {
		remapStr(dimMap, win, "dimension_id")
		remapStr(metricMap, win, "from_metric_id")
	}
	// A Forecast widget (modeledit.ForecastWidget): its metrics, dimensions,
	// features and destinations. Method ids and member codes are no IDs.
	if fc, ok := root["forecast"].(map[string]any); ok {
		remapList(metricMap, fc, "metric_ids", &changed)
		remapStr(dimMap, fc, "time_dimension_id")
		remapList(dimMap, fc, "filter_dimension_ids", &changed)
		remapKeys(dimMap, fc, "default_filters")
		if feats, ok := fc["features"].([]any); ok {
			for _, f := range feats {
				if fm, ok := f.(map[string]any); ok {
					remapStr(metricMap, fm, "metric_id")
				}
			}
		}
		for _, list := range []string{"destinations", "accuracy"} {
			dests, _ := fc[list].([]any)
			for _, d := range dests {
				if dm, ok := d.(map[string]any); ok {
					remapStr(metricMap, dm, "source_metric_id")
					remapStr(metricMap, dm, "metric_id")
					remapKeys(dimMap, dm, "fixed_members")
				}
			}
		}
	}

	// An Optimisation widget (modeledit.OptimisationWidget): the dimensions
	// a person may narrow, and its definition's metrics and dimensions. Its
	// grid is the widget's ref_id, not in the definition.
	if op, ok := root["optimisation"].(map[string]any); ok {
		remapList(dimMap, op, "filter_dimension_ids", &changed)
		if def, ok := op["definition"]; ok {
			if raw, err := json.Marshal(def); err == nil {
				if out, moved := RemapOptimisationDef(raw, nil, metricMap, dimMap); moved {
					var v any
					if json.Unmarshal(out, &v) == nil {
						op["definition"] = v
						changed = true
					}
				}
			}
		}
	}

	if !changed {
		return props, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return props, false
	}
	return out, true
}

// WidgetPropsIDs lists the metric and dimension IDs a widget's widget_props
// carries, in the fields RemapWidgetPropsIDs rewrites — so a writer that
// takes IDs from a caller (the AI Developer) resolves every one of them, not
// the chart's alone (O208). The "__metrics__" axis entry is no ID.
func WidgetPropsIDs(props []byte) (metricIDs, dimIDs []string) {
	var root map[string]any
	if json.Unmarshal(props, &root) != nil || root == nil {
		return nil, nil
	}
	str := func(c map[string]any, key string) string {
		v, _ := c[key].(string)
		return v
	}
	add := func(list *[]string, id string) {
		if id != "" && id != "__metrics__" {
			*list = append(*list, id)
		}
	}
	keys := func(list *[]string, c map[string]any, key string) {
		if byID, ok := c[key].(map[string]any); ok {
			for id := range byID {
				add(list, id)
			}
		}
	}
	each := func(list *[]string, c map[string]any, key string) {
		if ids, ok := c[key].([]any); ok {
			for _, v := range ids {
				if id, ok := v.(string); ok {
					add(list, id)
				}
			}
		}
	}
	if chart, ok := root["chart"].(map[string]any); ok {
		add(&dimIDs, str(chart, "dimension_id"))
		for _, k := range []string{"x_metric_id", "y_metric_id", "actual_metric_id"} {
			add(&metricIDs, str(chart, k))
		}
		each(&metricIDs, chart, "metric_ids")
		keys(&dimIDs, chart, "context_defaults")
		keys(&metricIDs, chart, "series_names")
	}
	each(&metricIDs, root, "metric_ids")
	for _, k := range []string{"kpi_scope", "kpi_compare"} {
		if c, ok := root[k].(map[string]any); ok {
			add(&dimIDs, str(c, "dimension_id"))
		}
	}
	if view, ok := root["default_view"].(map[string]any); ok {
		for _, axis := range []string{"rows", "cols", "context"} {
			each(&dimIDs, view, axis)
		}
		keys(&dimIDs, view, "filter_sel")
	}
	keys(&dimIDs, root, "show_members")
	if rs, ok := root["row_sort"].(map[string]any); ok {
		add(&metricIDs, str(rs, "metric_id"))
	}
	if win, ok := root["time_window"].(map[string]any); ok {
		add(&dimIDs, str(win, "dimension_id"))
		add(&metricIDs, str(win, "from_metric_id"))
	}
	if fc, ok := root["forecast"].(map[string]any); ok {
		each(&metricIDs, fc, "metric_ids")
		add(&dimIDs, str(fc, "time_dimension_id"))
		each(&dimIDs, fc, "filter_dimension_ids")
		keys(&dimIDs, fc, "default_filters")
		for _, list := range []string{"features", "destinations", "accuracy"} {
			if items, ok := fc[list].([]any); ok {
				for _, it := range items {
					if m, ok := it.(map[string]any); ok {
						add(&metricIDs, str(m, "metric_id"))
						add(&metricIDs, str(m, "source_metric_id"))
						keys(&dimIDs, m, "fixed_members")
					}
				}
			}
		}
	}
	if op, ok := root["optimisation"].(map[string]any); ok {
		each(&dimIDs, op, "filter_dimension_ids")
		var walk func(v any)
		walk = func(v any) {
			switch t := v.(type) {
			case map[string]any:
				for k, x := range t {
					switch k {
					case "metric_id":
						if s, ok := x.(string); ok {
							add(&metricIDs, s)
						}
					case "time_dimension_id":
						if s, ok := x.(string); ok {
							add(&dimIDs, s)
						}
					case "group_by":
						each(&dimIDs, t, "group_by")
					case "filters":
						keys(&dimIDs, t, "filters")
					default:
						walk(x)
					}
				}
			case []any:
				for _, x := range t {
					walk(x)
				}
			}
		}
		walk(op["definition"])
	}
	return metricIDs, dimIDs
}

// remapList rewrites the IDs of the array container[key] in place.
func remapList(m map[string]string, container map[string]any, key string, changed *bool) {
	ids, ok := container[key].([]any)
	if !ok {
		return
	}
	for i, raw := range ids {
		if old, ok := raw.(string); ok {
			if next, ok := m[old]; ok && next != old {
				ids[i] = next
				*changed = true
			}
		}
	}
}

// RemapSelectorBarIDs rewrites the dimension ids of a dashboard's selector
// bar (model.dashboard_def.selector_bar, [{"dimension_id", "default"}])
// through dimMap and reports whether anything changed. Same reasoning as
// RemapWidgetPropsIDs: dimensions are revision-scoped, so a copied dashboard
// whose bar kept the source's ids would show no selector at all. The member
// code in "default" copies verbatim. An id absent from the map is kept.
// default_metric_id, the metric a default follows, goes through metricMap.
func RemapSelectorBarIDs(bar []byte, dimMap, metricMap map[string]string) ([]byte, bool) {
	if len(bar) == 0 || len(dimMap)+len(metricMap) == 0 {
		return bar, false
	}
	var entries []map[string]any
	if json.Unmarshal(bar, &entries) != nil {
		return bar, false
	}
	changed := false
	for _, e := range entries {
		if id, ok := e["dimension_id"].(string); ok {
			if to, ok := dimMap[id]; ok && to != id {
				e["dimension_id"] = to
				changed = true
			}
		}
		if id, ok := e["default_metric_id"].(string); ok {
			if to, ok := metricMap[id]; ok && to != id {
				e["default_metric_id"] = to
				changed = true
			}
		}
	}
	if !changed {
		return bar, false
	}
	out, err := json.Marshal(entries)
	if err != nil {
		return bar, false
	}
	return out, true
}

// RemapRevisionSelectorBars rewrites the dimension ids of the selector bars of
// revisionID's dashboards through dimMap (old → new), after a copy into that
// revision (a revision duplicate, the AI Developer's new revision).
func RemapRevisionSelectorBars(ctx context.Context, tx pgx.Tx, modelID, revisionID string, dimMap, metricMap map[string]string) error {
	rows, err := tx.Query(ctx, `
		SELECT id::text, selector_bar FROM model.dashboard_def
		WHERE model_id = $1::uuid AND revision_id = $2::uuid AND selector_bar <> '[]'::jsonb`, modelID, revisionID)
	if err != nil {
		return err
	}
	type bar struct {
		id  string
		raw []byte
	}
	var bars []bar
	for rows.Next() {
		var b bar
		if err := rows.Scan(&b.id, &b.raw); err != nil {
			rows.Close()
			return err
		}
		bars = append(bars, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, b := range bars {
		if remapped, changed := RemapSelectorBarIDs(b.raw, dimMap, metricMap); changed {
			if _, err := tx.Exec(ctx, `UPDATE model.dashboard_def SET selector_bar = $2::jsonb WHERE id = $1::uuid`, b.id, string(remapped)); err != nil {
				return err
			}
		}
	}
	return nil
}

// CopyDashboardGrantsSQL gives the dashboards of revision $2 (a copy of $3,
// model $1) their business-role grants: a dashboard the model's live revision
// has, by name, takes the live one's grants; any other takes its source's.
// Taken from the source alone, a grant or revocation a business admin made on
// the live revision after the working copy was made came undone when a copy
// of it went live (decided 2026-10-06). Both revision copies — the developer
// console's and the AI Developer's — run it.
const CopyDashboardGrantsSQL = `
	INSERT INTO identity.business_role_dashboard (role_id, dashboard_id)
	SELECT brd.role_id, nd.id
	FROM model.dashboard_def nd
	JOIN core.model m ON m.id = nd.model_id
	CROSS JOIN LATERAL (
	    SELECT COALESCE(
	        (SELECT ld.id FROM model.dashboard_def ld
	         WHERE ld.model_id = nd.model_id AND ld.revision_id = m.active_revision_id AND ld.name = nd.name
	         ORDER BY ld.created_at LIMIT 1),
	        (SELECT od.id FROM model.dashboard_def od
	         WHERE od.model_id = nd.model_id AND od.revision_id = $3::uuid AND od.name = nd.name
	         ORDER BY od.created_at LIMIT 1)) AS from_id
	) g
	JOIN identity.business_role_dashboard brd ON brd.dashboard_id = g.from_id
	WHERE nd.model_id = $1::uuid AND nd.revision_id = $2::uuid
	ON CONFLICT DO NOTHING`

// RemapRevisionTables carries the settings of srcRevisionID's tables beyond
// their fields onto their copies in revisionID, matched by name: who may edit
// their records, and the dimension a table keeps (its copy in revisionID, by
// name) with the field labelling its members. Run after a copy into that
// revision, once its dimensions and tables exist.
func RemapRevisionTables(ctx context.Context, tx pgx.Tx, modelID, revisionID, srcRevisionID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE model.form_def nf
		SET edit_access = of.edit_access,
		    keeps_dimension_id = nd.id,
		    member_label_field = CASE WHEN nd.id IS NULL THEN NULL ELSE of.member_label_field END,
		    member_root_label = CASE WHEN nd.id IS NULL THEN NULL ELSE of.member_root_label END
		FROM model.form_def of
		LEFT JOIN model.dimension_def od ON od.id = of.keeps_dimension_id
		LEFT JOIN model.dimension_def nd ON nd.model_id = od.model_id AND nd.name = od.name AND nd.revision_id = $2::uuid
		WHERE of.model_id = $1::uuid AND of.revision_id = $3::uuid
		  AND nf.model_id = $1::uuid AND nf.revision_id = $2::uuid AND nf.name = of.name
		  AND (of.edit_access <> 'creator' OR of.keeps_dimension_id IS NOT NULL)`,
		modelID, revisionID, srcRevisionID)
	return err
}
