package gateway

// The AI Developer's file import and export preview: the gateway side of
// aiassistant's preview_file_import, import_file_data and preview_export.
// A spreadsheet attached to the chat goes through the Import Wizard's own
// server pipeline — importpkg's parser and column map, ResolveRows,
// CommitImport (write guard), the plan's fact and storage limits,
// recalculation and audit — into the session's working revision; a
// dimension import through importDimensionMembersCSV, as a saved
// integration run does.

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/aiassistant"
	"github.com/mavericks-engine/mavericks/internal/dataexport"
	"github.com/mavericks-engine/mavericks/internal/importpkg"
	"github.com/mavericks-engine/mavericks/internal/reconcile"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
	"github.com/mavericks-engine/mavericks/internal/writeguard"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// maxAIImportBytes is the largest attachment kept for import — the limit
// POST /api/import/upload sets on a file.
const maxAIImportBytes = 16 << 20

// attachedFile is an attachment parsed, reshaped and column-mapped for import.
type attachedFile struct {
	docID    string
	filename string
	sheet    string
	sheets   []string
	grid     [][]string // the sheet as read, header row included
	reshaped bool
	header   []string // after the reshape (the file's own when there is none)
	mapped   []string // after the column map
	rows     []importpkg.RawRow
	shape    importpkg.ShapeStats // what the reshape left out
}

// loadAttachedFile reads req's file. A converted file's name (prepare_
// converted_file: "<workbook> (converted)") stands for its source read
// with the conversion's sheet, reshape and column map — whatever req does
// not give itself — and req is completed with them: the manual says to ask
// the assistant to import a converted file, and the import refused its name
// ("no file named … (converted) is attached", 2026-11-12), so the AI typed
// the sheet instead.
func (h *handler) loadAttachedFile(ctx context.Context, sessionID string, reqp *aiassistant.FileImportRequest) (*attachedFile, error) {
	store := aiassistant.NewDocumentStore(h.db.For(ctx))
	doc, raw, err := store.GetRaw(ctx, sessionID, strings.TrimSpace(reqp.File))
	if err != nil {
		if c, ok := h.convertedFileNamed(ctx, sessionID, reqp.File); ok {
			if d, r, cErr := store.GetRaw(ctx, sessionID, c.DocumentID); cErr == nil {
				doc, raw, err = d, r, nil
				reqp.File = d.Filename
				if reqp.Sheet == "" {
					reqp.Sheet = c.Sheet
				}
				if reqp.Reshape.IsZero() {
					reqp.Reshape = c.Reshape
				}
				if len(reqp.ColumnMap) == 0 {
					reqp.ColumnMap = c.ColumnMap
				}
			}
		}
	}
	req := *reqp
	if err != nil {
		var names []string
		if docs, lErr := store.ListDocuments(ctx, sessionID); lErr == nil {
			for _, d := range docs {
				if d.Importable {
					names = append(names, d.Filename)
				}
			}
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("no spreadsheet named %q is attached to this chat — ask the developer to attach the .xlsx or .csv file", req.File)
		}
		return nil, fmt.Errorf("no file named %q is attached to this chat — attached spreadsheets: %s", req.File, strings.Join(names, ", "))
	}
	if !doc.Importable || raw == nil {
		return nil, fmt.Errorf("%s cannot be imported: only .xlsx, .xlsm and .csv files up to 16 MB attached since file import was added are kept whole — ask the developer to attach it again", doc.Filename)
	}
	f := &attachedFile{docID: doc.ID, filename: doc.Filename, sheet: req.Sheet}
	if strings.HasSuffix(strings.ToLower(doc.Filename), ".xlsx") || strings.HasSuffix(strings.ToLower(doc.Filename), ".xlsm") {
		if f.sheets, err = importpkg.XLSXSheetNames(raw); err != nil {
			return nil, err
		}
		if f.sheet == "" && len(f.sheets) > 0 {
			f.sheet = f.sheets[0]
		}
	}
	if err := req.Reshape.Validate(); err != nil {
		return nil, err
	}
	delim, err := req.Reshape.Comma()
	if err != nil {
		return nil, err
	}
	if f.grid, err = importpkg.ReadGrid(doc.Filename, raw, req.Sheet, delim); err != nil {
		return nil, err
	}
	f.reshaped = !req.Reshape.IsZero()
	header, rows, shape, err := importpkg.ShapeGridStats(f.grid, req.Reshape)
	if err != nil {
		return nil, err
	}
	f.shape = shape
	f.header = append([]string(nil), header...)
	if missing := importpkg.UnmatchedColumnMapKeys(header, req.ColumnMap); len(missing) > 0 {
		sort.Strings(missing)
		after := ""
		if f.reshaped {
			after = " after the reshape"
		}
		return nil, fmt.Errorf("column_map names column(s) %s that %s does not have%s — its columns are: %s",
			strings.Join(missing, ", "), f.describe(), after, strings.Join(header, ", "))
	}
	if req.TargetType == "form" {
		// A column mapped to no field of the table is refused, not read
		// past; a table this plan creates is checked when it is saved.
		var exists bool
		_ = h.db.For(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM model.form_def WHERE id::text = $1)`, req.TargetID).Scan(&exists)
		if exists {
			if err := recordpost.CheckColumnMapFields(ctx, h.db.For(ctx), req.TargetID, req.ColumnMap); err != nil {
				return nil, err
			}
		}
	}
	if f.mapped, err = importpkg.ApplyColumnMapTo(header, rows, req.ColumnMap, req.TargetType); err != nil {
		return nil, err
	}
	f.rows = rows
	return f, nil
}

// sampleLines renders up to n rows for the assistant, each cell clipped, so
// it can see a sheet's layout (where the header is, what runs across).
func sampleLines(rows [][]string, n int) string {
	var sb strings.Builder
	for i, r := range rows {
		if i == n {
			fmt.Fprintf(&sb, "  … %d more row(s)\n", len(rows)-n)
			break
		}
		cells := r
		if len(cells) > 14 {
			cells = append(append([]string(nil), cells[:14]...), fmt.Sprintf("… %d more", len(r)-14))
		}
		clipped := make([]string, len(cells))
		for j, c := range cells {
			c = strings.TrimSpace(c)
			if len([]rune(c)) > 32 {
				c = string([]rune(c)[:31]) + "…"
			}
			clipped[j] = fmt.Sprintf("%q", c)
		}
		fmt.Fprintf(&sb, "  %d: %s\n", i+1, strings.Join(clipped, ", "))
	}
	return sb.String()
}

// mappedSample is the first n rows as an import reads them.
func (f *attachedFile) mappedSample(n int) [][]string {
	out := make([][]string, 0, n)
	for i, r := range f.rows {
		if i == n {
			break
		}
		line := make([]string, len(f.mapped))
		for j, c := range f.mapped {
			line[j] = r.Cells[c]
		}
		out = append(out, line)
	}
	return out
}

func (f *attachedFile) describe() string {
	name := f.filename
	if f.sheet != "" {
		name = fmt.Sprintf("%s (sheet %q)", f.filename, f.sheet)
	}
	if note := f.shape.Note(); note != "" {
		name += " — " + note
	}
	return name
}

func (h *handler) modelOfRevision(ctx context.Context, revisionID string) (string, error) {
	var modelID string
	if err := h.db.QueryRow(ctx, `SELECT model_id::text FROM model.revision WHERE id=$1::uuid`, revisionID).Scan(&modelID); err != nil {
		return "", fmt.Errorf("working revision not found")
	}
	return modelID, nil
}

// modelNamesHint lists the names a grid import's columns may carry.
func (h *handler) modelNamesHint(ctx context.Context, q dbQuerier, modelID, revisionID string) string {
	var metrics, dims []string
	if rows, err := q.Query(ctx, `SELECT name FROM model.metric_def WHERE model_id=$1::uuid AND revision_id=$2::uuid AND is_input ORDER BY name`, modelID, revisionID); err == nil {
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				metrics = append(metrics, n)
			}
		}
		rows.Close()
	}
	if rows, err := q.Query(ctx, `SELECT name FROM model.dimension_def WHERE model_id=$1::uuid AND revision_id=$2::uuid ORDER BY name`, modelID, revisionID); err == nil {
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				dims = append(dims, n)
			}
		}
		rows.Close()
	}
	return fmt.Sprintf("input metrics: %s; dimensions: %s", strings.Join(metrics, ", "), strings.Join(dims, ", "))
}

// importErrorLines formats up to max row errors for the assistant.
func importErrorLines(errs []map[string]any, limit int) string {
	var sb strings.Builder
	for i, e := range errs {
		if i == limit {
			fmt.Fprintf(&sb, "  … and %d more\n", len(errs)-limit)
			break
		}
		fmt.Fprintf(&sb, "  row %v, column %v: %v\n", e["row"], e["column"], e["message"])
	}
	return sb.String()
}

// resolveAttachedGrid runs ResolveRows: staged rows, or the problems.
func (h *handler) resolveAttachedGrid(ctx context.Context, q dbQuerier, modelID, revisionID, gridID string, f *attachedFile) ([]importpkg.StagingRow, []map[string]any, error) {
	if err := importpkg.CheckGridColumns(ctx, q, gridID, f.mapped); err != nil {
		return nil, nil, err
	}
	staged, importErrs, err := importpkg.ResolveRows(ctx, q, modelID, revisionID, f.mapped, f.rows)
	if err != nil {
		return nil, nil, fmt.Errorf("%w. Map each column to a model name or \"ignore\" in column_map, or add \"*\": \"ignore\" to drop every column it does not name — %s", err, h.modelNamesHint(ctx, q, modelID, revisionID))
	}
	errRows := make([]map[string]any, 0, len(importErrs))
	for _, e := range importErrs {
		errRows = append(errRows, map[string]any{"row": e.RowNumber, "column": e.Column, "message": e.Message})
	}
	return staged, errRows, nil
}

// dimensionCSV is the mapped file as the dimension importer reads it, with
// every column checked to be a dimension field — an attachment import is
// all-or-nothing, so a stray column is refused rather than ignored.
func dimensionCSV(f *attachedFile) (*csv.Reader, map[string]int, error) {
	cr, colIdx, err := rowsCSV(f.mapped, f.rows)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := colIdx["label"]; !ok {
		if _, ok := colIdx["code"]; !ok {
			return nil, nil, fmt.Errorf("a dimension import needs a \"label\" or \"code\" column — map one in column_map (columns: %s)", strings.Join(f.header, ", "))
		}
	}
	for col := range colIdx {
		switch {
		case col == "code", col == "label", col == "parent_code", col == "period_start", col == "period_end", strings.HasPrefix(col, "property:"):
		default:
			return nil, nil, fmt.Errorf("column %q is not a dimension field — map it to code, label, parent_code, property:<name> (or period_start/period_end) or \"ignore\"", col)
		}
	}
	return cr, colIdx, nil
}

// newMemberCount is how many of a dimension file's rows would add a member
// (a code not in the dimension yet, or no code — one is generated).
func (h *handler) newMemberCount(ctx context.Context, q dbQuerier, dimensionID string, f *attachedFile) (added, updated int) {
	existing := map[string]bool{}
	if rows, err := q.Query(ctx, `SELECT code FROM model.dimension_member WHERE dimension_id=$1::uuid`, dimensionID); err == nil {
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				existing[c] = true
			}
		}
		rows.Close()
	}
	seen := map[string]bool{}
	for _, r := range f.rows {
		code := strings.TrimSpace(r.Cells["code"])
		switch {
		case code == "":
			added++
		case existing[code]:
			updated++
		case !seen[code]:
			added++
		}
		seen[code] = true
	}
	return added, updated
}

// dbQuerier is what the import preview and checks read with: the pool, or
// the plan check's transaction, where earlier steps of a plan exist.
type dbQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (h *handler) aiPreviewFileImport(ctx context.Context, sessionID, userID string, req aiassistant.FileImportRequest) (string, error) {
	return h.aiPreviewFileImportOn(ctx, h.db.For(ctx), sessionID, userID, req)
}

// aiPreviewFileImportOn previews as userID, the person in the chat (a
// table's records are created as them).
func (h *handler) aiPreviewFileImportOn(ctx context.Context, q dbQuerier, sessionID, userID string, req aiassistant.FileImportRequest) (string, error) {
	f, err := h.loadAttachedFile(ctx, sessionID, &req)
	if err != nil {
		return "", err
	}
	modelID, err := h.modelOfRevision(ctx, req.RevisionID)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(f.layout(req))

	if req.TargetType == "form" {
		n, problems, table, err := h.aiTableImport(ctx, userID, f, req.TargetID, h.aiReplaceBy(ctx, req), h.aiMatchBy(ctx, req), true)
		switch {
		case err != nil:
			sb.WriteString("Cannot import: " + err.Error() + "\n")
		case problems != "":
			sb.WriteString(problems)
		default:
			fmt.Fprintf(&sb, "No errors. Would add %d record(s) to table '%s', each posted through the table's mappings.\n", n, table)
		}
		return sb.String(), nil
	}

	if req.TargetType == "dimension" {
		if _, _, err := dimensionCSV(f); err != nil {
			return sb.String() + "Cannot import: " + err.Error(), nil
		}
		added, updated := h.newMemberCount(ctx, q, req.TargetID, f)
		fmt.Fprintf(&sb, "Would add %d member(s) and update %d existing one(s). Rows with neither code nor label are skipped.\n", added, updated)
		return sb.String(), nil
	}

	staged, errRows, err := h.resolveAttachedGrid(ctx, q, modelID, req.RevisionID, req.TargetID, f)
	if err != nil {
		return sb.String() + "Cannot import: " + err.Error() + "\n" + h.suggestColumnMap(ctx, q, req, f), nil
	}
	if len(errRows) > 0 {
		fmt.Fprintf(&sb, "%d value(s) fail validation — an import is all-or-nothing, so nothing would be imported until they are fixed:\n%s",
			len(errRows), importErrorLines(errRows, 15))
		return sb.String(), nil
	}
	if len(staged) == 0 {
		sb.WriteString("No values to import: no column holds a metric's values (map value columns to metric names, or a metric-name column to \"metric\" and the amounts to \"value\").\n")
		return sb.String(), nil
	}
	perMetric := map[string]int{}
	for _, s := range staged {
		perMetric[s.MetricID]++
	}
	var parts []string
	for id, n := range perMetric {
		var name string
		_ = q.QueryRow(ctx, `SELECT name FROM model.metric_def WHERE id=$1::uuid`, id).Scan(&name)
		parts = append(parts, fmt.Sprintf("%s (%d)", name, n))
	}
	sort.Strings(parts)
	if req.PercentFractions {
		h.scalePercentFractions(ctx, q, staged)
	}
	fmt.Fprintf(&sb, "No errors. Would import %d value(s): %s.\n", len(staged), strings.Join(parts, ", "))
	sb.WriteString(h.percentFractionWarning(ctx, q, staged))
	return sb.String(), nil
}

// layout describes the file as read and as the import will read it: the
// sheet's first rows, then — after the reshape and column map — its columns
// and first rows. It is what lets the assistant see a layout to reshape.
func (f *attachedFile) layout(req aiassistant.FileImportRequest) string {
	var sb strings.Builder
	if len(f.sheets) > 1 {
		fmt.Fprintf(&sb, "Workbook sheets: %s (pass \"sheet\" to choose another)\n", strings.Join(f.sheets, ", "))
	}
	fmt.Fprintf(&sb, "%s as read, first rows:\n%s", f.describe(), sampleLines(f.grid, 8))
	if f.reshaped {
		fmt.Fprintf(&sb, "After the reshape: %d row(s); columns: %s\n", len(f.rows), strings.Join(f.header, ", "))
	} else {
		fmt.Fprintf(&sb, "%d data row(s) under the header (row 1); columns: %s\n", len(f.rows), strings.Join(f.header, ", "))
		if s := importpkg.SuggestReshape(f.grid); s != nil {
			js, _ := json.Marshal(s)
			fmt.Fprintf(&sb, "This sheet is laid out for people. Suggested \"reshape\": %s — then map the columns it leaves "+
				"(the dimension columns to their dimensions, \"Period\" to the time dimension, \"Value\" to the metric or "+
				"\"value\" beside a \"metric\" constant, totals and notes to \"ignore\") and preview again.\n", js)
		}
	}
	if len(req.ColumnMap) > 0 {
		fmt.Fprintf(&sb, "Columns after column_map: %s\n", strings.Join(f.mapped, ", "))
	}
	if f.reshaped || len(req.ColumnMap) > 0 {
		fmt.Fprintf(&sb, "First rows as the import reads them:\n%s", sampleLines(f.mappedSample(5), 5))
	}
	return sb.String()
}

func (h *handler) aiImportFile(ctx context.Context, act *actor, sessionID string, req aiassistant.FileImportRequest) (string, error) {
	q := h.db.For(ctx)
	started := time.Now()
	f, err := h.loadAttachedFile(ctx, sessionID, &req)
	if err != nil {
		return "", err
	}
	modelID, err := h.modelOfRevision(ctx, req.RevisionID)
	if err != nil {
		return "", err
	}
	var appID string
	_ = h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
	audit := func(imported int) {
		meta := map[string]string{"source": "ai_assistant", "session_id": sessionID, "filename": f.filename,
			"rows_imported": fmt.Sprintf("%d", imported), "target_type": req.TargetType, "target_id": req.TargetID}
		if f.sheet != "" {
			meta["sheet"] = f.sheet
		}
		resType, resID := req.TargetType, req.TargetID
		if req.IntegrationID != "" {
			meta["integration_id"] = req.IntegrationID
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryDataChange, EventType: auditlog.EventImportUploaded,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ApplicationID: appID, ResourceType: resType, ResourceID: resID, RevisionID: req.RevisionID,
			Metadata: meta,
		})
	}
	fail := func(err error) (string, error) {
		if req.IntegrationID != "" {
			h.recordIntegrationRun(ctx, req.IntegrationID, act.UserID, 0, 0, "error", err.Error())
		}
		return "", err
	}

	if req.TargetType == "form" {
		n, problems, table, err := h.aiTableImport(ctx, act.UserID, f, req.TargetID, h.aiReplaceBy(ctx, req), h.aiMatchBy(ctx, req), false)
		if err == nil && problems != "" {
			err = fmt.Errorf("%s", strings.TrimSpace(problems))
		}
		if err != nil {
			return fail(err)
		}
		if req.IntegrationID != "" {
			h.recordIntegrationRun(ctx, req.IntegrationID, act.UserID, n, 0, "success", "AI import of "+f.describe())
		}
		h.recordImportJob(ctx, h.tableImportJob(ctx, req.TargetID, "ai_attachment", act.UserID, f.filename, started, n, nil, nil))
		audit(n)
		return fmt.Sprintf("Imported %d record(s) from %s into table '%s'", n, f.describe(), table), nil
	}

	if req.TargetType == "dimension" {
		cr, colIdx, err := dimensionCSV(f)
		if err != nil {
			return fail(err)
		}
		if cid := h.customerOfModel(ctx, modelID); cid != "" && h.plans != nil {
			added, _ := h.newMemberCount(ctx, q, req.TargetID, f)
			if err := h.plans.CheckMembers(ctx, h.db.For(ctx), cid, req.TargetID, added); err != nil {
				return fail(err)
			}
		}
		imported, errs, notices, err := h.importDimensionMembersCSV(ctx, req.TargetID, cr, colIdx)
		if err != nil {
			return fail(err)
		}
		if req.IntegrationID != "" {
			h.recordIntegrationRun(ctx, req.IntegrationID, act.UserID, imported, errs, "success", "AI import of "+f.describe())
		}
		h.recordImportJob(ctx, h.dimensionImportJob(ctx, req.TargetID, "ai_attachment", act.UserID, f.filename, started, imported, errs, nil))
		audit(imported)
		var dimName string
		_ = h.db.QueryRow(ctx, `SELECT name FROM model.dimension_def WHERE id=$1::uuid`, req.TargetID).Scan(&dimName)
		// A dimension file imports whole or not at all: errs is 0 here.
		msg := fmt.Sprintf("Imported %d member(s) from %s into dimension '%s'", imported, f.describe(), dimName)
		for _, n := range notices {
			msg += ". NOTE: " + aiPreexistingValuesOffer(n)
		}
		return msg, nil
	}

	// Grid: the same checks and commit as POST /api/import/upload, into
	// the working revision.
	systemManaged, err := writeguard.SystemManaged(ctx, h.db.For(ctx), req.RevisionID)
	if err != nil {
		return fail(fmt.Errorf("check system-managed: %w", err))
	}
	if systemManaged {
		return fail(fmt.Errorf("this revision is system-managed and read-only"))
	}
	staged, errRows, err := h.resolveAttachedGrid(ctx, q, modelID, req.RevisionID, req.TargetID, f)
	if err != nil {
		return fail(err)
	}
	if len(errRows) > 0 {
		return fail(fmt.Errorf("import rejected: %d value(s) in %s failed validation, nothing was imported:\n%s",
			len(errRows), f.describe(), importErrorLines(errRows, 10)))
	}
	if len(staged) == 0 {
		return fail(fmt.Errorf("%s holds no values for any metric", f.describe()))
	}
	if req.PercentFractions {
		h.scalePercentFractions(ctx, q, staged)
	}
	mode := importpkg.ImportMode(cmp.Or(req.ImportMode, string(importpkg.ModeReplace)))
	metricIDs, err := h.commitGridRows(ctx, act, modelID, req.RevisionID, staged, mode, "ai_attachment",
		h.gridJobDetails(ctx, req.RevisionID, req.TargetID, mode, f.filename, started), "")
	if err != nil {
		return fail(err)
	}
	if req.IntegrationID != "" {
		h.recordIntegrationRun(ctx, req.IntegrationID, act.UserID, len(staged), 0, "success", "AI import of "+f.describe())
	}
	h.recordLoadedRows(ctx, modelID, req.RevisionID, f, req)
	audit(len(staged))
	return fmt.Sprintf("Imported %d value(s) from %s into %d metric(s) (mode %s)", len(staged), f.describe(), len(metricIDs), mode) +
		h.percentFractionWarning(ctx, q, staged), nil
}

// aiPreviewExport renders an export spec for the assistant, as text.
func (h *handler) aiPreviewExport(r *http.Request, gridID, name string, spec dataexport.Spec) (string, error) {
	ctx := r.Context()
	g, _, gridRev, err := dataexport.LoadGrid(ctx, h.db.For(ctx), gridID)
	if err != nil {
		return "", err
	}
	if problems := dataexport.Validate(spec, g); len(problems) > 0 {
		return "The spec has problems — fix all of them:\n- " + strings.Join(problems, "\n- "), nil
	}
	t, err := h.renderExport(ctx, r, gridID, gridRev, spec)
	if err != nil {
		return "", err
	}
	if name == "" {
		name = g.Name
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "File %s (%s): %d row(s)\n", dataexport.FileName(spec, name), dataexport.Describe(spec), len(t.Rows))
	fmt.Fprintf(&sb, "Columns: %s\n", strings.Join(t.Header, " | "))
	for _, w := range t.Warnings {
		fmt.Fprintf(&sb, "Warning: %s\n", w)
	}
	rows := t.TextRows(10)
	if len(rows) == 0 {
		sb.WriteString("No rows: the grid has no values matching this spec yet.\n")
	} else {
		sb.WriteString("First rows:\n")
		for _, row := range rows {
			sb.WriteString("  " + strings.Join(row, " | ") + "\n")
		}
	}
	return sb.String(), nil
}

// aiReadHooks binds the read tools' gateway operations to this chat request.
func (h *handler) aiReadHooks(r *http.Request, sessionID, modelID, userID string) aiassistant.ReadHooks {
	return aiassistant.ReadHooks{
		AdvisorSetup: h.aiAdvisorSetup,
		HeavyTurn: func(ctx context.Context) (context.Context, func(), error) {
			act, _ := h.resolveActor(ctx, r)
			return h.heavyTurn(ctx, act)
		},
		PreviewFileImport: func(ctx context.Context, req aiassistant.FileImportRequest) (string, error) {
			if len(req.AfterSteps) > 0 {
				return h.aiPreviewAfterSteps(ctx, sessionID, modelID, userID, req)
			}
			return h.aiPreviewFileImport(ctx, sessionID, userID, req)
		},
		Reconcile: func(ctx context.Context, revisionID string) (*reconcile.Report, error) {
			saved, err := reconcile.Load(ctx, h.db.For(ctx), revisionID)
			if err != nil || saved == nil || saved.WorkbookSize == 0 || len(saved.Map.Rules) == 0 {
				return nil, err
			}
			return h.runReconciliation(ctx, modelID, revisionID, saved)
		},
		PreviewExport: func(ctx context.Context, revisionID, gridID, name string, spec dataexport.Spec) (string, error) {
			return h.aiPreviewExport(r.WithContext(ctx), gridID, name, spec)
		},
		PrepareConversion: func(ctx context.Context, req aiassistant.FileImportRequest) (string, error) {
			return h.aiPrepareConversion(ctx, sessionID, req)
		},
		ReadAttachedSheet: func(ctx context.Context, file, sheet string, fromRow, toRow int) (string, error) {
			return h.aiReadAttachedSheet(ctx, sessionID, file, sheet, fromRow, toRow)
		},
		AnalyseWorkbook: func(ctx context.Context, file string, sheets []string) (string, error) {
			return h.aiAnalyseWorkbook(ctx, sessionID, file, sheets)
		},
		LoadSheet: func(ctx context.Context, file, sheet, grid string, headerRow int) (string, error) {
			return h.aiLoadSheet(ctx, sessionID, userID, file, sheet, grid, headerRow)
		},
		PlanSheet: func(ctx context.Context, sheet string, rows map[int]string) (string, error) {
			return h.aiPlanSheet(ctx, sessionID, sheet, rows)
		},
		AttachedFile: func(ctx context.Context, file string) (string, []byte, error) {
			doc, raw, err := aiassistant.NewDocumentStore(h.db.For(ctx)).GetRaw(ctx, sessionID, strings.TrimSpace(file))
			if err != nil || raw == nil {
				return "", nil, fmt.Errorf("no file named %q is attached to this chat, kept whole", file)
			}
			return doc.Filename, raw, nil
		},
		TestIntegration: func(ctx context.Context, integrationID string) (string, error) {
			return h.aiTestIntegration(ctx, r, modelID, integrationID)
		},
		AttachGoogleSheet: func(ctx context.Context, sheetURL string) (string, error) {
			return h.aiAttachGoogleSheet(ctx, r, sessionID, userID, sheetURL)
		},
		AttachCSV: func(ctx context.Context, filename string, data []byte) (string, error) {
			return h.aiAttachCSV(ctx, sessionID, userID, filename, data, "ai_written")
		},
		QueryRecords: func(ctx context.Context, tableID string, query json.RawMessage) (string, error) {
			status, body := h.callAsCaller(ctx, r, http.MethodPost, "/api/forms/"+url.PathEscape(tableID)+"/records/query", nil, query)
			if status != http.StatusOK {
				return "", routeError(status, body)
			}
			return clippedJSON(body), nil
		},
		ModelLinkSources: func(ctx context.Context, sourceModelID, grid string) (string, error) {
			q := url.Values{}
			if sourceModelID != "" {
				q.Set("model_id", sourceModelID)
			}
			if grid != "" {
				q.Set("grid", grid)
			}
			status, body := h.callAsCaller(ctx, r, http.MethodGet, "/api/developer/model-link-sources", q, nil)
			if status != http.StatusOK {
				return "", routeError(status, body)
			}
			if strings.TrimSpace(string(body)) == "[]" {
				return "No other model of this tenant can be linked: the developer must be a developer of the model a link reads.", nil
			}
			return clippedJSON(body), nil
		},
	}
}

// aiReadAttachedSheet renders rows of one sheet of a workbook, or lines of
// a CSV file, attached to the chat (read_attached_sheet).
func (h *handler) aiReadAttachedSheet(ctx context.Context, sessionID, file, sheet string, fromRow, toRow int) (string, error) {
	doc, raw, err := aiassistant.NewDocumentStore(h.db.For(ctx)).GetRaw(ctx, sessionID, strings.TrimSpace(file))
	if err != nil {
		return "", fmt.Errorf("no file named %q is attached to this chat", file)
	}
	name := strings.ToLower(doc.Filename)
	if raw != nil && strings.HasSuffix(name, ".csv") {
		return aiassistant.ExtractCSVLines(raw, fromRow, toRow)
	}
	if raw == nil || (!strings.HasSuffix(name, ".xlsx") && !strings.HasSuffix(name, ".xlsm")) {
		return "", fmt.Errorf("%s is not a workbook or CSV file kept whole (attached since file import was added) — its text is under Attached documents", doc.Filename)
	}
	if strings.TrimSpace(sheet) == "" {
		return "", fmt.Errorf("sheet is required for a workbook — the worksheet's name")
	}
	out, err := aiassistant.ExtractXLSXSheet(raw, sheet, fromRow, toRow)
	if err != nil {
		return "", err
	}
	// Each formula also in the model's names, where the workbook map knows
	// the rows it reads (aiassistant.AnnotateFormulas).
	var modelID, revID string
	if sess, sErr := h.aiChatStore(ctx).GetSession(ctx, sessionID); sErr == nil {
		modelID, revID = sess.ModelID, sess.DraftRevisionID
	}
	if modelID != "" {
		if rows, lErr := aiassistant.LoadWorkbookMap(ctx, h.db.For(ctx), modelID, revID, []string{doc.Filename}); lErr == nil {
			out = aiassistant.AnnotateFormulas(out, sheet, rows)
		}
	}
	return out, nil
}

// percentFractionWarning names the Percentage metrics whose every staged
// value lies between -1 and 1. A Percentage metric stores percent units
// (5.6 shows as 5.6%, and formulas divide by 100); a spreadsheet stores the
// fraction 0.056, which would show as 0.06% and be read as 0.056%.
func (h *handler) percentFractionWarning(ctx context.Context, q dbQuerier, staged []importpkg.StagingRow) string {
	maxAbs := map[string]float64{}
	for _, s := range staged {
		v := s.Value
		if v < 0 {
			v = -v
		}
		if v > maxAbs[s.MetricID] {
			maxAbs[s.MetricID] = v
		}
	}
	// A model holding percent units takes 5.6 for 5.6%: values of at most 1
	// are likely fractions. One holding fractions takes 0.056 (migration
	// 208): values over 1 are likely percent units.
	var units, fractions []string
	for id, m := range maxAbs {
		if m == 0 {
			continue
		}
		var name, format, mode string
		if q.QueryRow(ctx, `SELECT md.name, md.format, COALESCE(cm.percent_mode, 'units') FROM model.metric_def md
			JOIN core.model cm ON cm.id = md.model_id WHERE md.id=$1::uuid`, id).Scan(&name, &format, &mode) != nil || format != "percentage" {
			continue
		}
		switch {
		case mode == "fractions" && m > 1:
			fractions = append(fractions, name)
		case mode != "fractions" && m <= 1:
			units = append(units, name)
		}
	}
	sort.Strings(units)
	sort.Strings(fractions)
	switch {
	case len(units) > 0:
		return fmt.Sprintf("\nWARNING: every value for %s is a fraction (at most 1). A Percentage metric of this model stores percent units (5.6 = 5.6%%) "+
			"and formulas divide it by 100 — add \"scale\": {\"<the value column>\": 100} to the reshape unless these really are values under 1%%.\n",
			strings.Join(units, ", "))
	case len(fractions) > 0:
		return fmt.Sprintf("\nWARNING: every value for %s is over 1. This model holds percentages as fractions (0.056 = 5.6%%), as Excel does "+
			"— add \"scale\": {\"<the value column>\": 0.01} to the reshape unless these really are values over 100%%.\n",
			strings.Join(fractions, ", "))
	}
	return ""
}

// suggestColumnMap proposes a column_map for a grid import whose columns do
// not all name the model: a column named like one of the grid's dimensions
// maps to it, the "Period" column of a suggested unpivot to the grid's time
// dimension, a metric name stays, and anything else is ignored — except the
// amounts, which only the assistant can attribute to a metric. Each failed
// preview costs the assistant an LLM call; the live run spent its session's
// budget mapping "FY", "Source / Note" and "P&L Line" one at a time.
func (h *handler) suggestColumnMap(ctx context.Context, q dbQuerier, req aiassistant.FileImportRequest, f *attachedFile) string {
	if req.TargetType != "grid" || req.TargetID == "" {
		return ""
	}
	dims := map[string]string{} // lower name -> name
	timeDim := ""
	rows, err := q.Query(ctx, `SELECT d.name, d.dimension_type = 'time' FROM model.grid_dimension gd
		JOIN model.dimension_def d ON d.id = gd.dimension_id WHERE gd.grid_id = $1::uuid`, req.TargetID)
	if err != nil {
		return ""
	}
	for rows.Next() {
		var name string
		var isTime bool
		if rows.Scan(&name, &isTime) == nil {
			dims[strings.ToLower(name)] = name
			if isTime {
				timeDim = name
			}
		}
	}
	rows.Close()
	metrics := map[string]bool{}
	mrows, err := q.Query(ctx, `SELECT lower(m.name) FROM model.grid_metric gm JOIN model.metric_def m ON m.id = gm.metric_id WHERE gm.grid_id = $1::uuid`, req.TargetID)
	if err == nil {
		for mrows.Next() {
			var n string
			if mrows.Scan(&n) == nil {
				metrics[n] = true
			}
		}
		mrows.Close()
	}
	// Worked out from the grid, not echoed from the map the assistant sent:
	// its own mapping is kept only where it names something on the grid.
	onGrid := func(target string) bool {
		l := strings.ToLower(target)
		return dims[l] != "" || metrics[l] || l == "metric" || l == "value"
	}
	suggested := map[string]string{}
	var amounts []string
	for _, col := range f.header {
		key := strings.ToLower(strings.TrimSpace(col))
		sent := req.ColumnMap[col]
		switch {
		case dims[key] != "":
			suggested[col] = dims[key]
		case (key == "period" || key == "month") && timeDim != "":
			suggested[col] = timeDim
		case sent != "" && sent != "ignore" && onGrid(sent):
			suggested[col] = sent
		case metrics[key]:
		case key == "metric" || key == "value":
			amounts = append(amounts, col)
		default:
			suggested[col] = "ignore"
		}
	}
	js, _ := json.Marshal(suggested)
	msg := fmt.Sprintf("Suggested \"column_map\" for this grid: %s", js)
	if len(amounts) > 0 {
		msg += fmt.Sprintf(" — and map %s to the metric these amounts are (or keep \"value\" with a \"metric\" constant in the reshape)", strings.Join(amounts, ", "))
	}
	return msg + ".\n"
}

// recallCleanPreview finds this session's latest preview_file_import of the
// file's sheet whose result reported no errors, and returns its target,
// reshape and column map as the assistant wrote them (names resolve again
// on import).
func (h *handler) recallCleanPreview(ctx context.Context, sessionID, file, sheet string) (aiassistant.FileImportRequest, bool) {
	msgs, err := aiassistant.NewChatStore(h.db.For(ctx)).ListMessages(ctx, sessionID)
	if err != nil {
		return aiassistant.FileImportRequest{}, false
	}
	results := map[string]string{}
	for _, m := range msgs {
		if m.Role == "tool" {
			results[m.ToolCallID] = m.Content
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		for _, tc := range msgs[i].ToolCalls {
			if tc.Name != "preview_file_import" || !strings.Contains(results[tc.ID], "No errors.") {
				continue
			}
			var p struct {
				File       string             `json:"file"`
				Sheet      string             `json:"sheet"`
				TargetType string             `json:"target_type"`
				TargetID   string             `json:"target_id"`
				Reshape    *importpkg.Reshape `json:"reshape"`
				ColumnMap  map[string]string  `json:"column_map"`
			}
			if json.Unmarshal(tc.Arguments, &p) != nil || !strings.EqualFold(p.File, file) || !strings.EqualFold(p.Sheet, sheet) {
				continue
			}
			return aiassistant.FileImportRequest{TargetType: p.TargetType, TargetID: p.TargetID, Reshape: p.Reshape, ColumnMap: p.ColumnMap}, true
		}
	}
	return aiassistant.FileImportRequest{}, false
}

// aiPreviewAfterSteps previews an import into what a plan's earlier steps
// create: the steps run as the plan check runs them, in a transaction that
// is rolled back, and the preview reads that transaction. Without it a file
// could not be previewed into a grid or dimension the same proposal makes,
// so loading data took a proposal of its own.
func (h *handler) aiPreviewAfterSteps(ctx context.Context, sessionID, modelID, userID string, req aiassistant.FileImportRequest) (string, error) {
	tx, err := h.db.For(ctx).Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	check, created, err := h.runStepsOn(ctx, tx, sessionID, modelID, req.RevisionID, userID, req.AfterSteps)
	if err != nil {
		return "", err
	}
	if len(check.problems) > 0 {
		return "Nothing previewed: the after_steps would fail as they are —\n- " + strings.Join(check.problems, "\n- "), nil
	}
	target := req.TargetID
	if m := afterStepRef.FindStringSubmatch(target); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n < 1 || n > len(created) || created[n-1] == "" {
			return "", fmt.Errorf("target_id %q names no step of after_steps that creates something", target)
		}
		target = created[n-1]
	}
	table := "model.grid_def"
	if req.TargetType == "dimension" {
		table = "model.dimension_def"
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM `+table+` WHERE revision_id=$1::uuid AND (id::text=$2 OR lower(name)=lower($2)) LIMIT 1`,
		req.RevisionID, strings.TrimSpace(target)).Scan(&id); err != nil {
		return "", fmt.Errorf("%s %q is neither in the working revision nor created by after_steps", req.TargetType, target)
	}
	req.TargetID = id
	out, err := h.aiPreviewFileImportOn(ctx, tx, sessionID, userID, req)
	if err != nil {
		return "", err
	}
	note := fmt.Sprintf("(Previewed after the %d step(s) of after_steps, in a dry run: nothing was kept. Propose those steps and the import together.)\n", len(req.AfterSteps))
	if len(check.unchecked) > 0 {
		note += fmt.Sprintf("(Step(s) %v could not run in a dry run; the preview does not include them.)\n", check.unchecked)
	}
	return note + out, nil
}

var afterStepRef = regexp.MustCompile(`^\s*<created in step (\d+)>\s*$`)

// aiTableImport checks (dryRun) or imports an attached file into a records
// table as userID, the person in the chat: the Import Wizard's table import
// (importFormRows) — fields typed and required, the statuses they may
// create, each record posted through the table's mappings, nothing created
// when any row fails. problems lists the failing rows; the table's name
// comes back for the message.
func (h *handler) aiTableImport(ctx context.Context, userID string, f *attachedFile, tableID, replaceBy, matchBy string, dryRun bool) (n int, problems, table string, err error) {
	act, err := h.actorByUserID(ctx, userID)
	if err != nil {
		return 0, "", "", err
	}
	scope, err := h.resolveFormRecordScope(ctx, act, tableID)
	if err != nil {
		return 0, "", "", err
	}
	if scope.form == nil {
		return 0, "", "", fmt.Errorf("table %s not found", tableID)
	}
	table = scope.form.Name
	if !scope.reach {
		return 0, "", table, fmt.Errorf("you cannot add records to table '%s'", table)
	}
	res, err := h.importFormRows(ctx, act, scope, scope.form, f.mapped, f.rows, tableLoad{dryRun: dryRun, replaceBy: replaceBy, matchBy: matchBy})
	n, rowErrs := res.Written(), res.Errors
	if err != nil {
		return 0, "", table, err
	}
	if len(rowErrs) > 0 {
		lines := make([]map[string]any, 0, len(rowErrs))
		for _, e := range rowErrs {
			lines = append(lines, map[string]any{"row": e.Row, "column": e.Column, "message": e.Message})
		}
		return 0, fmt.Sprintf("%d row(s) fail validation — a table import is all-or-nothing, so nothing would be imported until they are fixed "+
			"(map each column to a field name or label of the table, or \"ignore\"):\n%s", len(rowErrs), importErrorLines(lines, 15)), table, nil
	}
	if n == 0 && res.Unchanged == 0 {
		return 0, "", table, fmt.Errorf("%s holds no rows for table '%s'", f.describe(), table)
	}
	if note := loadNote(res); note != "" {
		if dryRun {
			note = "would have " + note
		}
		table += " (" + note + ")"
	}
	return n, "", table, nil
}

// aiReplaceBy is the field an AI import into a table replaces by: the one
// it names, or the one its integration's loader names.
func (h *handler) aiReplaceBy(ctx context.Context, req aiassistant.FileImportRequest) string {
	if req.ReplaceBy != "" || req.IntegrationID == "" {
		return req.ReplaceBy
	}
	var v string
	_ = h.db.For(ctx).QueryRow(ctx, `SELECT COALESCE(config->>'replace_by', '') FROM model.integration_def WHERE id = $1::uuid`, req.IntegrationID).Scan(&v)
	return v
}

// aiMatchBy is the field an AI import into a table matches records by: the
// one it names, or the one its integration's loader names.
func (h *handler) aiMatchBy(ctx context.Context, req aiassistant.FileImportRequest) string {
	if req.MatchBy != "" || req.IntegrationID == "" {
		return req.MatchBy
	}
	var v string
	_ = h.db.For(ctx).QueryRow(ctx, `SELECT COALESCE(config->>'match_by', '') FROM model.integration_def WHERE id = $1::uuid`, req.IntegrationID).Scan(&v)
	return v
}

// aiPreexistingValuesOffer follows a metricformula.PreexistingValuesNote in
// the AI Developer's result: values are never cleared unless asked, so the
// assistant offers it and clears them only on the developer's yes.
func aiPreexistingValuesOffer(note string) string {
	return note + ` — ask the developer whether they are stale; on a yes, clear them with update_dimension_property {"dimension_id", "property", "clear_values": true}`
}

// convertedFileNamed finds the session's converted file called name (with
// or without an extension, case aside) that came from an attached sheet —
// not one the assistant typed (no sheet, reshape or column map).
func (h *handler) convertedFileNamed(ctx context.Context, sessionID, name string) (aiassistant.Conversion, bool) {
	want := strings.ToLower(strings.TrimSpace(name))
	if want == "" {
		return aiassistant.Conversion{}, false
	}
	list, err := aiassistant.NewConversionStore(h.db.For(ctx)).List(ctx, sessionID)
	if err != nil {
		return aiassistant.Conversion{}, false
	}
	for i := len(list) - 1; i >= 0; i-- {
		c := list[i]
		if c.Sheet == "" && c.Reshape.IsZero() && len(c.ColumnMap) == 0 {
			continue
		}
		fn := strings.ToLower(strings.TrimSpace(c.Filename))
		if fn == want || fn+".csv" == want || fn+".xlsx" == want {
			return c, true
		}
	}
	return aiassistant.Conversion{}, false
}

// scalePercentFractions multiplies by 100 the staged values of Percentage
// metrics of a model holding percent units — a sheet's 23% is the fraction
// 0.23, the metric stores 23 — and leaves every other metric's values as
// they are (percent_fractions). A model holding fractions stores 0.23 as the
// sheet does (migration 208): nothing is scaled there.
func (h *handler) scalePercentFractions(ctx context.Context, q dbQuerier, staged []importpkg.StagingRow) {
	scaled := map[string]bool{}
	for i := range staged {
		id := staged[i].MetricID
		s, ok := scaled[id]
		if !ok {
			_ = q.QueryRow(ctx, `SELECT md.format = 'percentage' AND COALESCE(m.percent_mode, 'units') = 'units'
				FROM model.metric_def md JOIN core.model m ON m.id = md.model_id WHERE md.id=$1::uuid`, id).Scan(&s)
			scaled[id] = s
		}
		if s {
			staged[i].Value *= 100
		}
	}
}
