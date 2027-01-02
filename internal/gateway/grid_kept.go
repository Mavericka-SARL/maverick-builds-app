package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/readmem"
	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// gridDims is the dimensions a grid read shows, ordered by name, each with
// its members in order (time index, sort order, code), whether users maintain
// its members and the property holding its members' format: the
// grid's own (gridDefID, with their display levels), else every dimension
// of the model in revisionID (and the pre-revision ones). A dimension with no
// members is left out, as the join that read them left it out.
//
// One statement read every dimension with every member — 2,700 members of
// the development-programme model, the costliest statement of a KPI read
// (2026-12-16). Now the dimensions are kept in memory (internal/readmem)
// while the model's definitions are unchanged, and each one's members while
// none of them, nor their parents in another dimension, changed: a cost
// line's quantity edited reads the cost lines' members again, not the
// projects' or the countries'. Each caller gets its own copy of the members.
func (h *handler) gridDims(ctx context.Context, modelID, revisionID, gridDefID string) ([]gridDimension, error) {
	pool := h.db.For(ctx)
	defs, err := readmem.Defs(ctx, pool, modelID, "grid dimensions", []string{gridDefID, revisionID}, func() ([]gridDimension, error) {
		q, args := `
			SELECT d.id::text, d.name, COALESCE(d.label, ''), gd.display_level, d.parent_dimension_id::text,
			       d.source_dimension_id::text, d.source_property, d.dimension_type, d.time_granularity,
			       d.fiscal_year_start_month, d.business_maintained, COALESCE(d.format_property, '')
			FROM model.grid_dimension gd
			JOIN model.dimension_def d ON d.id = gd.dimension_id
			WHERE gd.grid_id = $1::uuid
			ORDER BY d.name, d.id`, []any{gridDefID}
		if gridDefID == "" {
			// Revision scoping is not optional: see the grid read.
			q, args = `
				SELECT d.id::text, d.name, COALESCE(d.label, ''), NULL::int, d.parent_dimension_id::text,
				       d.source_dimension_id::text, d.source_property, d.dimension_type, d.time_granularity,
				       d.fiscal_year_start_month, d.business_maintained, COALESCE(d.format_property, '')
				FROM model.dimension_def d
				WHERE d.model_id = $1::uuid AND (d.revision_id IS NULL OR d.revision_id::text = $2)
				ORDER BY d.name, d.id`, []any{modelID, revisionID}
		}
		rows, err := pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []gridDimension
		for rows.Next() {
			var d gridDimension
			if err := rows.Scan(&d.ID, &d.Name, &d.Label, &d.DisplayLevel, &d.ParentDimensionID, &d.SourceDimensionID,
				&d.SourceProperty, &d.DimensionType, &d.TimeGranularity, &d.FiscalYearStart, &d.BusinessMaintained,
				&d.FormatProperty); err != nil {
				return nil, err
			}
			out = append(out, d)
		}
		return out, rows.Err()
	}, slices.Clone)
	if err != nil {
		return nil, err
	}
	if len(defs) == 0 {
		return []gridDimension{}, nil // a list, never null: a grid with no dimensions answers []
	}
	ids := make([]string, len(defs))
	follow := map[string][]string{}
	for i, d := range defs {
		ids[i] = d.ID
		if d.ParentDimensionID != nil && *d.ParentDimensionID != "" && *d.ParentDimensionID != d.ID {
			follow[d.ID] = []string{*d.ParentDimensionID}
		}
	}
	members, err := readmem.MembersEach(ctx, pool, modelID, "dimension members", ids, follow, func(missing []string) (map[string][]gridDimMember, error) {
		rows, err := pool.Query(ctx, `
			SELECT m.dimension_id::text, m.id::text, m.code, m.label, m.properties,
			       COALESCE(pm.code, ''), COALESCE(pm.id::text, ''),
			       m.period_start::text, m.period_end::text, m.time_index, COALESCE(btrim(m.formula), '')
			FROM model.dimension_member m
			LEFT JOIN model.dimension_member pm ON pm.id = m.parent_member_id
			WHERE m.dimension_id = ANY($1::uuid[])
			ORDER BY m.dimension_id, m.time_index NULLS LAST, m.sort_order, m.code`, missing)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string][]gridDimMember{}
		for rows.Next() {
			var dimID string
			var m gridDimMember
			var properties json.RawMessage
			if err := rows.Scan(&dimID, &m.ID, &m.Code, &m.Label, &properties, &m.ParentCode, &m.ParentMemberID,
				&m.PeriodStart, &m.PeriodEnd, &m.TimeIndex, &m.Formula); err != nil {
				return nil, err
			}
			m.Properties = properties
			out[dimID] = append(out[dimID], m)
		}
		return out, rows.Err()
	}, slices.Clone)
	if err != nil {
		return nil, err
	}
	out := make([]gridDimension, 0, len(defs))
	for _, d := range defs {
		if ms := members[d.ID]; len(ms) > 0 {
			d.Members = ms
			out = append(out, d)
		}
	}
	return out, nil
}

// gridMetricRows is the metrics a grid read shows (gridID's, through its
// metrics' names in revisionID; "" every metric of the revision), labelled
// (labelMetricRows) and with their pick-list options: kept in memory while
// the model's definitions are unchanged, the options while their dimension's
// members are not added, deleted, renamed or moved (internal/readmem). Each
// caller gets its own rows.
func (h *handler) gridMetricRows(ctx context.Context, modelID, revisionID, gridID string) ([]metricRow, error) {
	pool := h.db.For(ctx)
	rows, err := readmem.Defs(ctx, pool, modelID, "grid metrics", []string{gridID, revisionID}, func() ([]metricRow, error) {
		var q string
		var args []any
		if gridID != "" {
			// Join via metric name so the IDs returned belong to the requested
			// revision, not the revision the grid was originally built against.
			q, args = `
				SELECT rev.id::text, rev.name, rev.is_input, rev.formula, rev.agg_rule,
				       rev.format, rev.format_decimals, rev.format_currency, rev.time_summary,
				       COALESCE(rev.picklist_dimension_id::text,''), rev.highlight_rules, rev.closed_when, rev.row_style, NULLIF(rev.input_rules, '{}'::jsonb),
				       COALESCE(rev.agg_numerator_metric_id::text,''), COALESCE(rev.agg_denominator_metric_id::text,''),
				       rev.picklist_allow_parents, rev.blank_as_zero
				FROM model.grid_metric gm
				JOIN model.metric_def orig ON orig.id = gm.metric_id
				JOIN model.metric_def rev
				     ON rev.model_id = orig.model_id
				    AND rev.name     = orig.name
				    AND rev.revision_id = $2::uuid
				WHERE gm.grid_id = $1::uuid
				ORDER BY gm.sort_order, rev.is_input DESC, rev.name`, []any{gridID, revisionID}
		} else {
			q, args = `
				SELECT id::text, name, is_input, formula, agg_rule,
				       format, format_decimals, format_currency, time_summary,
				       COALESCE(picklist_dimension_id::text,''), highlight_rules, closed_when, row_style, NULLIF(input_rules, '{}'::jsonb),
				       COALESCE(agg_numerator_metric_id::text,''), COALESCE(agg_denominator_metric_id::text,''),
				       picklist_allow_parents, blank_as_zero
				FROM model.metric_def WHERE model_id=$1::uuid AND revision_id=$2::uuid
				ORDER BY is_input DESC, name`, []any{modelID, revisionID}
		}
		r, err := pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		var out []metricRow
		for r.Next() {
			var mr metricRow
			var allowParents bool
			if err := r.Scan(&mr.ID, &mr.Name, &mr.IsInput, &mr.Formula, &mr.AggRule, &mr.Format, &mr.FormatDecimals, &mr.FormatCurrency, &mr.TimeSummary, &mr.PicklistDimensionID, &mr.HighlightRules, &mr.ClosedWhen, &mr.RowStyle, &mr.InputRules,
				&mr.AggNumeratorMetricID, &mr.AggDenominatorMetricID, &allowParents, &mr.BlankAsZero); err != nil {
				return nil, err
			}
			mr.Label = toLabel(mr.Name)
			if mr.PicklistDimensionID != "" {
				mr.PicklistAllowParents = allowParents
			}
			out = append(out, mr)
		}
		if err := r.Err(); err != nil {
			return nil, err
		}
		r.Close()
		h.labelMetricRows(ctx, out)
		return out, nil
	}, slices.Clone)
	if err != nil {
		return nil, err
	}
	options := map[string][]picklistOption{}
	for i := range rows {
		dimID := rows[i].PicklistDimensionID
		if dimID == "" {
			continue
		}
		opts, ok := options[dimID]
		if !ok {
			var err error
			if opts, err = h.keptPicklistMembers(ctx, modelID, dimID); err != nil {
				h.log.Warn().Err(err).Str("dimension_id", dimID).Msg("load pick-list members")
			}
			options[dimID] = opts
		}
		rows[i].PicklistOptions = opts
	}
	return rows, nil
}

// keptPicklistMembers is picklistMembers kept in memory while dimID's
// members are not added, deleted, renamed or moved (internal/readmem).
func (h *handler) keptPicklistMembers(ctx context.Context, modelID, dimID string) ([]picklistOption, error) {
	return readmem.Shape(ctx, h.db.For(ctx), modelID, []string{dimID}, "picklist members", []string{dimID}, func() ([]picklistOption, error) {
		return h.picklistMembers(ctx, dimID)
	}, slices.Clone)
}

// gridMetricDims is each metric of revisionID's own grids' dimension IDs,
// ordered by dimension name: kept while the model's definitions are
// unchanged. Each caller gets its own.
func (h *handler) gridMetricDims(ctx context.Context, modelID, revisionID string) (map[string][]string, error) {
	pool := h.db.For(ctx)
	return readmem.Defs(ctx, pool, modelID, "metric dimensions", []string{revisionID}, func() (map[string][]string, error) {
		rows, err := pool.Query(ctx, `
			SELECT gm.metric_id::text, gd.dimension_id::text
			FROM model.grid_metric gm
			JOIN model.grid_dimension gd ON gd.grid_id = gm.grid_id
			JOIN model.dimension_def d ON d.id = gd.dimension_id
			JOIN model.metric_def m ON m.id = gm.metric_id
			WHERE m.model_id=$1::uuid AND m.revision_id=$2::uuid
			ORDER BY gm.metric_id, d.name`, modelID, revisionID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string][]string{}
		for rows.Next() {
			var metricID, dimID string
			if err := rows.Scan(&metricID, &dimID); err != nil {
				return nil, err
			}
			out[metricID] = append(out[metricID], dimID)
		}
		return out, rows.Err()
	}, cloneStringSlices)
}

func cloneStringSlices(m map[string][]string) map[string][]string {
	if m == nil {
		return nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// keptTotalRules is calculation.LoadTotalRules for a read, kept while the
// model's definitions are unchanged. Each caller gets its own.
func (h *handler) keptTotalRules(ctx context.Context, modelID, revisionID string) (rollup.RevisionTotalRules, error) {
	pool := h.db.For(ctx)
	return readmem.Defs(ctx, pool, modelID, "total rules", []string{revisionID}, func() (rollup.RevisionTotalRules, error) {
		return calculation.LoadTotalRules(ctx, pool, modelID, revisionID)
	}, func(r rollup.RevisionTotalRules) rollup.RevisionTotalRules {
		out := rollup.RevisionTotalRules{Dimension: maps.Clone(r.Dimension), Metric: make(map[string]map[string]string, len(r.Metric))}
		for d, m := range r.Metric {
			out.Metric[d] = maps.Clone(m)
		}
		return out
	})
}

// keptDimensionSchema is Store.LoadDimensionSchema for a read, kept while the
// model's definitions are unchanged. Each caller gets its own.
func (h *handler) keptDimensionSchema(ctx context.Context, modelID, revisionID string) (*calculation.DimensionSchema, error) {
	pool := h.db.For(ctx)
	return readmem.Defs(ctx, pool, modelID, "dimension schema", []string{revisionID}, func() (*calculation.DimensionSchema, error) {
		return calculation.NewStore(pool).LoadDimensionSchema(ctx, modelID, revisionID)
	}, func(s *calculation.DimensionSchema) *calculation.DimensionSchema {
		if s == nil {
			return nil
		}
		out := &calculation.DimensionSchema{Properties: make(map[string]map[string]calculation.PropertyDecl, len(s.Properties)),
			RevisionOwned: maps.Clone(s.RevisionOwned)}
		for d, p := range s.Properties {
			out.Properties[d] = maps.Clone(p)
		}
		return out
	})
}
