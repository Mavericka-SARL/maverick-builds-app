package importpkg

// Generic, name-based row resolution shared by every import entry point
// (the gateway's file, Google Sheets and connector imports). A
// caller parses a file (CSV or native .xlsx — see xlsx.go) into a plain
// header + row-of-cells shape and hands it to ResolveRows, which is the one
// place that knows how to turn column headers into metric/dimension IDs, so
// a spreadsheet author never pastes an internal UUID: a column can be named
// after a metric ("salary") or a dimension ("employees", "months"), and two
// legacy sentinel columns ("metric_id", "value") are still accepted for
// backward compatibility with existing raw-UUID imports.
//
// Every referenced dimension member is validated as a leaf (no children in
// its own dimension) — structurally, not by dimension name, so a hierarchy
// parent (e.g. a year in a months dimension) is rejected for any demo's any
// dimension with no per-dimension configuration, while a department its
// staff point at from another dimension is not a parent — and every value must be a number. Negative
// values are values (credits, losses, variances), as they are when typed into
// a cell or pulled by a connector; an import once refused them, a rule from
// the July 2026 salary demo. ResolveRows returns every row's outcome (staged or errored); the
// caller decides atomicity (see importUpload's "reject the whole workbook
// if any row is invalid" handling).

import (
	"context"
	"fmt"
	"github.com/mavericks-engine/mavericks/internal/timedim"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	importpkgv1 "github.com/mavericks-engine/mavericks/gen/go/importpkg/v1"
	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/writeguard"
)

// RawRow is one data row from a parsed CSV or XLSX file, keyed by the
// original (untrimmed-case) header text.
// Querier is what name resolution reads through: a pool, or a transaction
// (the AI Developer's proposal check resolves a file against the model as
// the plan's earlier steps leave it).
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type RawRow struct {
	RowNumber int // the row's line in the file (ShapeGrid)
	Cells     map[string]string
}

var looksLikeUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type columnKind int

const (
	colIgnoredLegacyPair columnKind = iota // "metric_id" or "value": consumed together, not a metric/dim column itself
	colMetric
	colDimension
)

type columnMeta struct {
	kind     columnKind
	id       string // metric_id or dimension_id
	original string
}

// classifyColumns resolves each header cell to a metric, a dimension, or one
// of the two legacy sentinel columns. Returns an error naming the first
// unrecognized column — a header problem is a whole-file problem, reported
// before any row is examined.
func classifyColumns(ctx context.Context, pool Querier, modelID, revisionID string, header []string) (map[string]columnMeta, bool, bool, error) {
	cols := make(map[string]columnMeta, len(header))
	hasMetricIDCol, hasValueCol := false, false
	for _, raw := range header {
		name := strings.TrimSpace(raw)
		// A column without a header — or one the shape named by its letter
		// and the column map left alone — maps to nothing, as before such
		// columns were named (nameUnheadedColumns).
		if name == "" || IsUnheadedColumnName(name) {
			continue
		}
		lower := strings.ToLower(name)
		switch lower {
		case "metric_id":
			cols[name] = columnMeta{kind: colIgnoredLegacyPair, original: name}
			hasMetricIDCol = true
			continue
		case "value":
			cols[name] = columnMeta{kind: colIgnoredLegacyPair, original: name}
			hasValueCol = true
			continue
		}

		var metricID string
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM model.metric_def WHERE model_id=$1::uuid AND lower(name)=$2 AND (revision_id=$3::uuid OR revision_id IS NULL) LIMIT 1`,
			modelID, lower, revisionID,
		).Scan(&metricID); err == nil {
			cols[name] = columnMeta{kind: colMetric, id: metricID, original: name}
			continue
		}

		var dimID string
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM model.dimension_def WHERE model_id=$1::uuid AND lower(name)=$2 AND (revision_id=$3::uuid OR revision_id IS NULL) LIMIT 1`,
			modelID, lower, revisionID,
		).Scan(&dimID); err == nil {
			cols[name] = columnMeta{kind: colDimension, id: dimID, original: name}
			continue
		}

		return nil, false, false, &unknownColumnError{name: name}
	}
	return cols, hasMetricIDCol, hasValueCol, nil
}

// unknownColumnError reports a header column matching neither a metric nor
// a dimension name — a whole-file problem, surfaced before any row is read.
type unknownColumnError struct{ name string }

func (e *unknownColumnError) Error() string {
	return "column header \"" + e.name + "\" matches no metric or dimension in this model"
}

// ResolveRows turns parsed (header, rows) into staged, write-ready rows plus
// a per-row/column error for anything that couldn't be resolved or failed
// validation: unknown metric/dimension reference, unknown member code, a
// non-leaf member (e.g. a hierarchy parent), a value that isn't a number.
// A row contributing to `errs` is never present in
// `staged` — the two slices partition the input exactly.
func ResolveRows(ctx context.Context, pool Querier, modelID, revisionID string, header []string, rows []RawRow) (staged []StagingRow, errs []*importpkgv1.ImportError, err error) {
	cols, hasMetricIDCol, hasValueCol, err := classifyColumns(ctx, pool, modelID, revisionID, header)
	if err != nil {
		return nil, nil, err
	}
	legacyPair := hasMetricIDCol && hasValueCol
	var numbers []stagedNumber

	// Cache dimension_member lookups (dimID, code) -> (memberID, isLeaf) across
	// rows — an import file typically repeats the same member codes many times.
	type memberInfo struct {
		id     string
		code   string // the member's own code — differs from the file's value when it matched by label or month
		isLeaf bool
		calc   bool // a calculated member: computed, takes no input
		ok     bool
	}
	memberCache := map[string]memberInfo{}
	lookupMember := func(dimID, value string) memberInfo {
		key := dimID + "\x00" + value
		if v, ok := memberCache[key]; ok {
			return v
		}
		var info memberInfo
		var hasChildren bool
		const pick = `SELECT m.id::text, m.code, EXISTS(SELECT 1 FROM model.dimension_member c WHERE c.parent_member_id = m.id AND c.dimension_id = m.dimension_id),
			       NULLIF(btrim(m.formula),'') IS NOT NULL
			FROM model.dimension_member m `
		// A code first; then, only when exactly one member qualifies, the
		// member's label (sheets laid out for people carry "North America",
		// not NA), and on a monthly time dimension a month name ("Jan",
		// "January") for the one leaf period starting in that month.
		// Anything ambiguous stays unknown.
		found := pool.QueryRow(ctx, pick+`WHERE m.dimension_id=$1::uuid AND m.code=$2`, dimID, value).
			Scan(&info.id, &info.code, &hasChildren, &info.calc) == nil
		if !found {
			found = pool.QueryRow(ctx, pick+`WHERE m.dimension_id=$1::uuid AND lower(m.label)=lower($2)
				AND (SELECT count(*) FROM model.dimension_member o WHERE o.dimension_id=$1::uuid AND lower(o.label)=lower($2)) = 1`,
				dimID, value).Scan(&info.id, &info.code, &hasChildren, &info.calc) == nil
		}
		if month := monthNumber(value); !found && month > 0 {
			found = pool.QueryRow(ctx, pick+`JOIN model.dimension_def d ON d.id = m.dimension_id
				WHERE m.dimension_id=$1::uuid AND d.dimension_type='time' AND d.time_granularity='month'
				  AND m.period_start IS NOT NULL AND EXTRACT(MONTH FROM m.period_start) = $2
				  AND (SELECT count(*) FROM model.dimension_member o WHERE o.dimension_id=$1::uuid
				       AND o.period_start IS NOT NULL AND EXTRACT(MONTH FROM o.period_start) = $2) = 1`,
				dimID, month).Scan(&info.id, &info.code, &hasChildren, &info.calc) == nil
		}
		// A date (a workbook's month column read as days): the leaf period
		// of a time dimension that holds it.
		if day, ok := timedim.DayOf(value); !found && ok {
			found = pool.QueryRow(ctx, pick+`JOIN model.dimension_def d ON d.id = m.dimension_id
				WHERE m.dimension_id=$1::uuid AND d.dimension_type='time'
				  AND m.period_start IS NOT NULL AND m.period_end IS NOT NULL AND $2::date BETWEEN m.period_start AND m.period_end
				  AND NOT EXISTS (SELECT 1 FROM model.dimension_member c WHERE c.parent_member_id = m.id AND c.dimension_id = m.dimension_id)
				ORDER BY m.period_end - m.period_start LIMIT 1`,
				dimID, day.Format("2006-01-02")).Scan(&info.id, &info.code, &hasChildren, &info.calc) == nil
		}
		if found {
			info.isLeaf = !hasChildren
			info.ok = true
		}
		memberCache[key] = info
		return info
	}

	// picklistOf returns the dimension a pick-list metric's cells hold
	// members of ("" for any other metric), looked up once per metric.
	// isText reports a text metric, whose cells hold the file's text as is.
	type metricKind struct {
		picklistDim  string
		allowParents bool // a pick-list that may hold a member with members under it
		text         bool
		// percentUnits: a percentage of a model holding percent units (25
		// is 25%, migration 208) — "25%" in the file is 25 there.
		percentUnits bool
	}
	kinds := map[string]metricKind{}
	kindOf := func(metricID string) metricKind {
		if k, ok := kinds[metricID]; ok {
			return k
		}
		var k metricKind
		_ = pool.QueryRow(ctx, `SELECT COALESCE(picklist_dimension_id::text,''), picklist_allow_parents, (format = 'text' AND is_input),
			(md.format = 'percentage' AND COALESCE((SELECT m.percent_mode FROM core.model m WHERE m.id = md.model_id), 'units') = 'units')
			FROM model.metric_def md WHERE id=$1::uuid`, metricID).Scan(&k.picklistDim, &k.allowParents, &k.text, &k.percentUnits)
		kinds[metricID] = k
		return k
	}
	picklistOf := func(metricID string) string { return kindOf(metricID).picklistDim }
	isText := func(metricID string) bool { return kindOf(metricID).text }
	metricNameToID := map[string]string{} // populated lazily for legacy metric_id-as-name references
	metricIDOK := map[string]bool{}       // a UUID reference, checked once (every value of a metric column is one)
	resolveMetricRef := func(ref string) (id string, ok bool) {
		if looksLikeUUID.MatchString(ref) {
			if ok, checked := metricIDOK[ref]; checked {
				return ref, ok
			}
			// A UUID-shaped legacy metric_id reference must still belong to
			// this model/revision — accepting it as-is would let a caller
			// supply any metric UUID, including one from a different
			// tenant's model, and have it written under this model_id.
			var exists bool
			if err := pool.QueryRow(ctx,
				`SELECT EXISTS(SELECT 1 FROM model.metric_def WHERE id=$1::uuid AND model_id=$2::uuid AND (revision_id=$3::uuid OR revision_id IS NULL))`,
				ref, modelID, revisionID,
			).Scan(&exists); err != nil {
				return "", false
			}
			metricIDOK[ref] = exists
			if !exists {
				return "", false
			}
			return ref, true
		}
		if id, cached := metricNameToID[strings.ToLower(ref)]; cached {
			return id, id != ""
		}
		var metricID string
		found := pool.QueryRow(ctx,
			`SELECT id::text FROM model.metric_def WHERE model_id=$1::uuid AND lower(name)=$2 AND (revision_id=$3::uuid OR revision_id IS NULL) LIMIT 1`,
			modelID, strings.ToLower(ref), revisionID,
		).Scan(&metricID) == nil
		if found {
			metricNameToID[strings.ToLower(ref)] = metricID
			return metricID, true
		}
		metricNameToID[strings.ToLower(ref)] = ""
		return "", false
	}

	type valueEvent struct {
		metricRef string // raw reference (UUID, name, or already-resolved ID)
		valueRaw  string
		column    string
	}

	for _, row := range rows {
		var events []valueEvent
		if legacyPair {
			mref := strings.TrimSpace(row.Cells["metric_id"])
			vraw := strings.TrimSpace(row.Cells["value"])
			if mref != "" || vraw != "" {
				events = append(events, valueEvent{metricRef: mref, valueRaw: vraw, column: "value"})
			}
		}
		for colName, meta := range cols {
			if meta.kind != colMetric {
				continue
			}
			vraw := strings.TrimSpace(row.Cells[colName])
			if vraw == "" {
				continue
			}
			events = append(events, valueEvent{metricRef: meta.id, valueRaw: vraw, column: colName})
		}

		if len(events) == 0 {
			continue // a blank row, or a row with dimension cells but no value in any recognized column
		}

		// Dimension members for this row, resolved once and reused by every
		// value event on the row.
		dimMembers := map[string]string{}
		rowValid := true
		for colName, meta := range cols {
			if meta.kind != colDimension {
				continue
			}
			code := strings.TrimSpace(row.Cells[colName])
			if code == "" {
				continue
			}
			info := lookupMember(meta.id, code)
			if !info.ok {
				errs = append(errs, &importpkgv1.ImportError{
					RowNumber: int32(row.RowNumber), Column: colName,
					ErrorCode: "UNKNOWN_MEMBER", RawValue: code,
					Message: "\"" + code + "\" is not a member of dimension \"" + meta.original + "\"",
				})
				rowValid = false
				continue
			}
			if info.calc {
				errs = append(errs, &importpkgv1.ImportError{
					RowNumber: int32(row.RowNumber), Column: colName,
					ErrorCode: "CALCULATED_MEMBER", RawValue: code,
					Message: "\"" + code + "\" is a calculated member of \"" + meta.original + "\": its values are computed from the other members, so it takes no input",
				})
				rowValid = false
				continue
			}
			if !info.isLeaf {
				errs = append(errs, &importpkgv1.ImportError{
					RowNumber: int32(row.RowNumber), Column: colName,
					ErrorCode: "NOT_LEAF", RawValue: code,
					Message: "\"" + code + "\" is not a leaf member of \"" + meta.original + "\" (has child members)",
				})
				rowValid = false
				continue
			}
			dimMembers[meta.id] = info.code
		}
		if !rowValid {
			continue
		}

		for _, ev := range events {
			metricID, ok := resolveMetricRef(ev.metricRef)
			if !ok {
				errs = append(errs, &importpkgv1.ImportError{
					RowNumber: int32(row.RowNumber), Column: ev.column,
					ErrorCode: "UNKNOWN_METRIC", RawValue: ev.metricRef,
					Message: "\"" + ev.metricRef + "\" does not match any metric in this model",
				})
				continue
			}
			if isText(metricID) {
				memberCopy := make(map[string]string, len(dimMembers))
				for k, v := range dimMembers {
					memberCopy[k] = v
				}
				text := ev.valueRaw
				staged = append(staged, StagingRow{MetricID: metricID, DimMembers: memberCopy, Text: &text, RowNumber: row.RowNumber})
				continue
			}
			if dimID := picklistOf(metricID); dimID != "" {
				// A pick-list cell holds a member: the file names it by code
				// or label, and its key is stored.
				info := lookupMember(dimID, ev.valueRaw)
				if !info.ok || info.calc {
					errs = append(errs, &importpkgv1.ImportError{
						RowNumber: int32(row.RowNumber), Column: ev.column,
						ErrorCode: "UNKNOWN_MEMBER", RawValue: ev.valueRaw,
						Message: "\"" + ev.valueRaw + "\" is not a member of the dimension whose members this pick-list holds",
					})
					continue
				}
				if !info.isLeaf && !kindOf(metricID).allowParents {
					errs = append(errs, &importpkgv1.ImportError{
						RowNumber: int32(row.RowNumber), Column: ev.column,
						ErrorCode: "PICKLIST_PARENT", RawValue: ev.valueRaw,
						Message: "\"" + ev.valueRaw + "\" has members under it — a pick-list cell holds one of them (or allow parents on the metric)",
					})
					continue
				}
				memberCopy := make(map[string]string, len(dimMembers))
				for k, v := range dimMembers {
					memberCopy[k] = v
				}
				staged = append(staged, StagingRow{MetricID: metricID, DimMembers: memberCopy,
					Value: formula.PicklistKey(info.code), RowNumber: row.RowNumber})
				continue
			}
			val, perr := strconv.ParseFloat(ev.valueRaw, 64)
			// A value written as a percentage ("25%", as a workbook shows a
			// percent cell) is 0.25 — as Excel holds it — except in a
			// percentage of a model holding percent units, which stores 25
			// for 25%. It was refused, or read as 0.25 into such a metric,
			// which then showed 0.25% (O059, 2026-11-12).
			if pct, ok := percentText(ev.valueRaw); perr != nil && ok {
				val, perr = pct, nil
				if kindOf(metricID).percentUnits {
					val = pct * 100
				}
			}
			if serial, ok := dateSerial(ev.valueRaw); perr != nil && ok {
				val, perr = serial, nil // a date cell into a number: its serial, as stored
			}
			if perr != nil {
				errs = append(errs, &importpkgv1.ImportError{
					RowNumber: int32(row.RowNumber), Column: ev.column,
					ErrorCode: "INVALID_NUMBER", RawValue: ev.valueRaw,
					Message: "cannot parse \"" + ev.valueRaw + "\" as a number",
				})
				continue
			}
			memberCopy := make(map[string]string, len(dimMembers))
			for k, v := range dimMembers {
				memberCopy[k] = v
			}
			numbers = append(numbers, stagedNumber{at: len(staged), column: ev.column, raw: ev.valueRaw})
			staged = append(staged, StagingRow{
				MetricID:   metricID,
				DimMembers: memberCopy,
				Value:      val,
				RowNumber:  row.RowNumber,
			})
		}
	}

	// A number its metric's input rules refuse (migration 173) is the row's
	// error, as an unparsable one is: a file is refused naming the row, a
	// connector skips it. The database refuses the value anyway.
	if len(numbers) > 0 {
		cells := make([]writeguard.ValueCell, len(numbers))
		for i, n := range numbers {
			r := staged[n.at]
			cells[i] = writeguard.ValueCell{MetricID: r.MetricID, DimCodes: r.DimMembers, Value: r.Value}
		}
		refusals, err := writeguard.InputRuleRefusals(ctx, pool, cells)
		if err != nil {
			return nil, nil, fmt.Errorf("input rules: %w", err)
		}
		if len(refusals) > 0 {
			drop := make(map[int]bool, len(refusals))
			for i, n := range numbers {
				refusal, ok := refusals[i]
				if !ok {
					continue
				}
				drop[n.at] = true
				errs = append(errs, &importpkgv1.ImportError{
					RowNumber: int32(staged[n.at].RowNumber), Column: n.column,
					ErrorCode: writeguard.CodeInputRule, RawValue: n.raw, Message: refusal,
				})
			}
			kept := staged[:0]
			for i, r := range staged {
				if !drop[i] {
					kept = append(kept, r)
				}
			}
			staged = kept
		}
	}

	return staged, errs, nil
}

// stagedNumber is a staged number: where it is in staged, and the column
// and text it came from.
type stagedNumber struct {
	at          int
	column, raw string
}

// monthNumber reads an English month name or its three-letter abbreviation
// ("Jan", "january", "Sep", "Sept") as 1-12, and anything else as 0.
func monthNumber(s string) int {
	s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
	if s == "sept" {
		return 9
	}
	for i, name := range []string{"january", "february", "march", "april", "may", "june",
		"july", "august", "september", "october", "november", "december"} {
		if s == name || (len(s) == 3 && s == name[:3]) {
			return i + 1
		}
	}
	return 0
}

// percentText reads a value written as a percentage — "25%", "12.5 %",
// "(3%)" — as the fraction it stands for (0.25); ok is false for anything
// else.
func percentText(s string) (float64, bool) {
	if !strings.HasSuffix(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), ")")), "%") {
		return 0, false
	}
	return ParseHumanNumber(s, false)
}
