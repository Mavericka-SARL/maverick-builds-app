package gateway

// GET /api/grid/export — exports a grid's raw input-metric values (the same
// facts /api/grid resolves into `cells`) as CSV or XLSX. Column headers are
// dimension and metric NAMES, one row per unique combination of the grid's
// dimension members — exactly the shape importpkg.ResolveRows expects on the
// way back in via POST /api/import/upload, so an exported file round-trips.
//
// Only is_input metrics are exported: calculated metrics have no raw
// fact_input rows of their own (see runtime.calc_result) and re-importing a
// calculated value would be meaningless. ?mode=values exports what the grid
// shows instead, every metric (gridExportValues), as does a grid with no
// input metric the caller may see — a report such as a P&L; until 2026-11-20
// that answered 400 and the grid's Export did nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/dataexport"
	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/internal/writeguard"
)

func (h *handler) gridExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	// An export reads the whole grid: a turn of the tenant's heavy work
	// (O040), the reads within it going on under it.
	turnCtx, releaseTurn, turnOK := h.heavyWork(ctx, w, r)
	if !turnOK {
		return
	}
	defer releaseTurn()
	ctx = turnCtx
	r = r.WithContext(ctx)

	gridDefID := r.URL.Query().Get("grid_def_id")
	if gridDefID == "" {
		jsonErr(w, fmt.Errorf("grid_def_id required"), http.StatusBadRequest)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "xlsx" {
		jsonErr(w, fmt.Errorf("format must be csv or xlsx"), http.StatusBadRequest)
		return
	}
	// mode: "" (re-import: input metrics, by name) or "values" (what the grid
	// shows, every metric, by label — the menu's "Export values").
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	if mode != "" && mode != "values" {
		jsonErr(w, fmt.Errorf("mode must be values or empty"), http.StatusBadRequest)
		return
	}

	var modelID, gridName string
	if err := h.db.QueryRow(ctx,
		`SELECT model_id::text, name FROM model.grid_def WHERE id=$1::uuid`, gridDefID,
	).Scan(&modelID, &gridName); err != nil {
		jsonErr(w, fmt.Errorf("grid not found"), http.StatusNotFound)
		return
	}

	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	canAccessModel, err := h.actorCanAccessModel(ctx, act, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !canAccessModel {
		jsonErr(w, fmt.Errorf("forbidden: model is outside your access scope"), http.StatusForbidden)
		return
	}

	revisionID, _, err := h.businessRevisionCtx(ctx, r, r.URL.Query().Get("revision_id"), modelID)
	if rejectForeignRevision(w, err) {
		return
	}
	if err != nil {
		jsonErr(w, fmt.Errorf("no revision: %w", err), http.StatusInternalServerError)
		return
	}

	if mode == "values" {
		h.gridExportValues(w, r, gridDefID, revisionID, gridName, format)
		return
	}

	// ── this grid's own dimensions, ordered (columns) ────────────────────────
	type dimCol struct{ ID, Name string }
	var dimCols []dimCol
	{
		rows, qErr := h.db.Query(ctx, `
			SELECT d.id::text, d.name
			FROM model.grid_dimension gd
			JOIN model.dimension_def d ON d.id = gd.dimension_id
			WHERE gd.grid_id = $1::uuid
			ORDER BY d.name`, gridDefID)
		if qErr != nil {
			jsonErr(w, qErr, http.StatusInternalServerError)
			return
		}
		for rows.Next() {
			var dc dimCol
			if sErr := rows.Scan(&dc.ID, &dc.Name); sErr != nil {
				rows.Close()
				jsonErr(w, sErr, http.StatusInternalServerError)
				return
			}
			dimCols = append(dimCols, dc)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	if len(dimCols) == 0 {
		jsonErr(w, fmt.Errorf("grid has no dimensions configured"), http.StatusBadRequest)
		return
	}

	// ── this grid's own input metrics, ordered (columns) ─────────────────────
	// Joined via metric name against the requested revision, matching /api/grid's
	// own resolution so an export always reflects the viewer's active revision.
	// Format and pick-list dimension decide how a cell is written: a text
	// metric's note, a pick-list's member code, a date as yyyy-mm-dd — what
	// the import reads back. Until 2026-10-26 a note was written as 0 and a
	// pick-list cell as its stored key, so a round trip blanked the one and
	// failed the other.
	type metricCol struct{ ID, Name, Format, PicklistDim string }
	var metricCols []metricCol
	{
		rows, qErr := h.db.Query(ctx, `
			SELECT rev.id::text, rev.name, COALESCE(rev.format, ''), COALESCE(rev.picklist_dimension_id::text, '')
			FROM model.grid_metric gm
			JOIN model.metric_def orig ON orig.id = gm.metric_id
			JOIN model.metric_def rev
			     ON rev.model_id = orig.model_id
			    AND rev.name     = orig.name
			    AND rev.revision_id = $2::uuid
			WHERE gm.grid_id = $1::uuid AND rev.is_input
			ORDER BY gm.sort_order, rev.name`, gridDefID, revisionID)
		if qErr != nil {
			jsonErr(w, qErr, http.StatusInternalServerError)
			return
		}
		for rows.Next() {
			var mc metricCol
			if sErr := rows.Scan(&mc.ID, &mc.Name, &mc.Format, &mc.PicklistDim); sErr != nil {
				rows.Close()
				jsonErr(w, sErr, http.StatusInternalServerError)
				return
			}
			metricCols = append(metricCols, mc)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	if len(metricCols) == 0 {
		h.gridExportValues(w, r, gridDefID, revisionID, gridName, format)
		return
	}

	// ── hidden-member / hidden-metric access-rule filter, mirroring /api/grid ─
	hiddenByDim, metricRules, err := h.hiddenMemberFilter(ctx, act, modelID, revisionID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if len(metricRules) > 0 {
		kept := make([]metricCol, 0, len(metricCols))
		for _, mc := range metricCols {
			if metricRules[mc.ID] != "hidden" {
				kept = append(kept, mc)
			}
		}
		metricCols = kept
	}
	if len(metricCols) == 0 {
		h.gridExportValues(w, r, gridDefID, revisionID, gridName, format)
		return
	}

	metricIDs := make([]string, len(metricCols))
	metricName := make(map[string]string, len(metricCols))
	for i, mc := range metricCols {
		metricIDs[i] = mc.ID
		metricName[mc.ID] = mc.Name
	}

	// A pick-list cell's key back to its member's code.
	picklistCode := map[string]map[float64]string{}
	for _, mc := range metricCols {
		if mc.Format != metricformula.FormatPicklist || mc.PicklistDim == "" || picklistCode[mc.PicklistDim] != nil {
			continue
		}
		codes := map[float64]string{}
		rows, qErr := h.db.Query(ctx, `SELECT code FROM model.dimension_member WHERE dimension_id = $1::uuid`, mc.PicklistDim)
		if qErr != nil {
			jsonErr(w, qErr, http.StatusInternalServerError)
			return
		}
		for rows.Next() {
			var code string
			if sErr := rows.Scan(&code); sErr != nil {
				rows.Close()
				jsonErr(w, sErr, http.StatusInternalServerError)
				return
			}
			codes[formula.PicklistKey(code)] = code
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		picklistCode[mc.PicklistDim] = codes
	}

	factRows, err := h.db.Query(ctx, `
		SELECT metric_id::text, dim_members::text, value::float8, COALESCE(text_value, '')
		FROM (
			SELECT DISTINCT ON (metric_id, dim_members) metric_id, dim_members, value, text_value
			FROM runtime.fact_input
			WHERE model_id=$1::uuid AND revision_id=$2::uuid AND source_ref IS NULL
			  AND metric_id = ANY($3::uuid[])
			  -- A metric records feed shows its records only: its typed
			  -- values are set aside (writeguard.FedMetricsCTE), and a file
			  -- holding them would be refused on its way back in.
			  AND NOT EXISTS (SELECT 1 FROM model.form_metric_mapping mm
				WHERE mm.target_metric_id = fact_input.metric_id AND mm.model_id = $1::uuid
				  AND (mm.revision_id IS NULL OR mm.revision_id = $2::uuid))
			ORDER BY metric_id, dim_members, entered_at DESC, id DESC
		) fi`, modelID, revisionID, metricIDs)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer factRows.Close()

	type rowKey = string
	rowDims := map[rowKey][]string{}
	rowValues := map[rowKey]map[string]string{}
	var keyOrder []rowKey
	colOf := make(map[string]metricCol, len(metricCols))
	for _, mc := range metricCols {
		colOf[mc.ID] = mc
	}

	for factRows.Next() {
		var metricID, dmJSON, text string
		var val float64
		if sErr := factRows.Scan(&metricID, &dmJSON, &val, &text); sErr != nil {
			jsonErr(w, sErr, http.StatusInternalServerError)
			return
		}
		var dm map[string]string
		if jErr := json.Unmarshal([]byte(dmJSON), &dm); jErr != nil {
			continue
		}
		if factRowHidden(dm, hiddenByDim) {
			continue
		}
		codes := make([]string, len(dimCols))
		ok := true
		for i, dc := range dimCols {
			code, exists := dm[dc.ID]
			if !exists {
				ok = false
				break
			}
			codes[i] = code
		}
		if !ok {
			continue // fact doesn't carry all of this grid's dims — not one of this grid's cells
		}
		key := strings.Join(codes, "\x1f")
		cell := strconv.FormatFloat(val, 'f', -1, 64)
		switch mc := colOf[metricID]; mc.Format {
		case metricformula.FormatText:
			if text == "" {
				continue
			}
			cell = text
		case metricformula.FormatPicklist:
			code, known := picklistCode[mc.PicklistDim][val]
			if !known {
				continue // a key no member has: nothing the import could read
			}
			cell = code
		case metricformula.FormatDate:
			cell = formula.SerialDate(val)
		}
		if _, seen := rowValues[key]; !seen {
			rowDims[key] = codes
			rowValues[key] = map[string]string{}
			keyOrder = append(keyOrder, key)
		}
		rowValues[key][metricID] = cell
	}
	if err := factRows.Err(); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	sort.Strings(keyOrder)

	header := make([]string, 0, len(dimCols)+len(metricCols))
	for _, dc := range dimCols {
		header = append(header, dc.Name)
	}
	for _, mc := range metricCols {
		header = append(header, mc.Name)
	}

	records := make([][]string, 0, len(keyOrder))
	for _, key := range keyOrder {
		rec := make([]string, 0, len(header))
		rec = append(rec, rowDims[key]...)
		vals := rowValues[key]
		for _, mc := range metricCols {
			rec = append(rec, vals[mc.ID])
		}
		records = append(records, rec)
	}

	if err := writeTabularResponse(w, format, slugify(gridName), header, records); err != nil {
		h.log.Warn().Err(err).Msg("grid export: write response failed")
	}
}

// hiddenMemberFilter resolves the requesting actor's user_access_rule rows
// into a dimensionID -> hidden-code-set map (cascading a hidden
// dimension_member rule down the hierarchy exactly like /api/grid does,
// via writeguard.ExpandHidden) plus a metricID -> access map for
// rule_type='metric' rows — so an export (or any other caller) can never
// surface a fact, or a metric's own column, /api/grid itself would hide.
func (h *handler) hiddenMemberFilter(ctx context.Context, act *actor, modelID, revisionID string) (hiddenByDim map[string]map[string]bool, metricRules map[string]string, err error) {
	// Rules resolve by lineage against revisionID (an older revision
	// hides what the active one does) and fail closed.
	dimRules, metricRules, err := loadUserAccessRules(ctx, h.db, act.UserID, revisionID)
	if err != nil {
		return nil, nil, err
	}
	if len(dimRules) == 0 {
		return nil, metricRules, nil
	}

	allDimRows, err := h.db.Query(ctx, `
		SELECT d.id::text, m.id::text, m.code, COALESCE(m.parent_member_id::text, '')
		FROM model.dimension_def d
		JOIN model.dimension_member m ON m.dimension_id = d.id
		WHERE d.model_id = $1::uuid AND (d.revision_id = $2::uuid OR d.revision_id IS NULL)`, modelID, revisionID)
	if err != nil {
		return nil, nil, err
	}
	defer allDimRows.Close()

	type memberRow struct{ dimID, id, code, parentID string }
	var members []memberRow
	edges := make([]writeguard.MemberEdge, 0, 256)
	for allDimRows.Next() {
		var mr memberRow
		if sErr := allDimRows.Scan(&mr.dimID, &mr.id, &mr.code, &mr.parentID); sErr != nil {
			return nil, nil, sErr
		}
		members = append(members, mr)
		edges = append(edges, writeguard.MemberEdge{ID: mr.id, ParentID: mr.parentID, DimID: mr.dimID})
	}
	if err := allDimRows.Err(); err != nil {
		return nil, nil, err
	}

	writeguard.Cascade(edges, dimRules)

	hidden := map[string]map[string]bool{}
	for _, mr := range members {
		if dimRules[mr.id] != "hidden" {
			continue
		}
		if hidden[mr.dimID] == nil {
			hidden[mr.dimID] = map[string]bool{}
		}
		hidden[mr.dimID][mr.code] = true
	}
	return hidden, metricRules, nil
}

// gridExportValues answers the export of a grid that has no input metrics
// the caller may see (a report: a P&L, a balance sheet) with the values the
// grid shows them, calculated ones included — read from their own /api/grid
// view, as a data export is (renderExport), so hidden members and metrics
// never reach the file. Nothing in it loads back, so members and metrics
// are written by label, for reading.
func (h *handler) gridExportValues(w http.ResponseWriter, r *http.Request, gridID, revisionID, gridName, format string) {
	ctx := r.Context()
	// Built during a recalculation, the file would hold the values that
	// pass is about to replace.
	if !h.waitRecalculated(ctx, revisionID, exportRecalcWait) {
		jsonErr(w, fmt.Errorf("this revision's values are being recalculated — export again in a moment"), http.StatusConflict)
		return
	}
	spec := dataexport.Spec{
		Format:        format,
		MemberDisplay: dataexport.DisplayLabel,
		MetricDisplay: dataexport.DisplayLabel,
		FileName:      slugify(gridName),
	}
	if name := strings.TrimSpace(gridName); len(name) <= 31 && !strings.ContainsAny(name, `[]:*?/\`) {
		spec.SheetName = name
	}
	t, err := h.renderExport(ctx, r, gridID, revisionID, spec)
	if err != nil {
		jsonErr(w, err, errStatus(err, http.StatusInternalServerError))
		return
	}
	var buf bytes.Buffer
	if err := dataexport.Write(&buf, t); err != nil {
		jsonErr(w, fmt.Errorf("write export: %w", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", dataexport.ContentType(t.Spec().Format))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", dataexport.FileName(spec, gridName)))
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	_, _ = w.Write(buf.Bytes())
}
