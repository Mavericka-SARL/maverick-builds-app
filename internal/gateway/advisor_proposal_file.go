package gateway

import (
	"bytes"
	"errors"
	"net/http"
	"sort"

	"github.com/mavericks-engine/mavericks/internal/dataexport"
)

// advisorProposalCells is a values proposal's cells as a file, CSV or Excel
// (owner, 2027-01-01: "this must be provided in csv or excel format"; a
// saved forecast is 150 cells, and the card shows the first 50): the
// metric, a column per dimension with each member's name and its code, the
// value now, the proposed one and the change. Only the person whose
// proposal it is downloads it.
//
//	GET /api/advisor/proposals/{id}/cells?format=csv|xlsx
func (h *handler) advisorProposalCells(w http.ResponseWriter, r *http.Request) {
	_, p, ok := h.advisorProposalOf(w, r)
	if !ok {
		return
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "xlsx" {
		jsonErr(w, errors.New("format is csv or xlsx"), http.StatusBadRequest)
		return
	}
	if p.Kind != "values" {
		jsonErr(w, errors.New("only a proposal of values has cells"), http.StatusConflict)
		return
	}
	ctx := r.Context()
	// the names of the metrics, dimensions and members the cells name
	dimSet, metricSet := map[string]bool{}, map[string]bool{}
	var dims, codes []string
	for _, c := range p.Cells {
		metricSet[c.MetricID] = true
		for d, code := range c.Members {
			dimSet[d] = true
			dims, codes = append(dims, d), append(codes, code)
		}
	}
	names := map[string]string{}
	lookup := func(q string, args ...any) error {
		rows, err := h.db.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				return err
			}
			names[k] = v
		}
		return rows.Err()
	}
	keys := func(m map[string]bool) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	if err := lookup(`SELECT id::text, COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = ANY($1::uuid[])`, keys(metricSet)); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if err := lookup(`SELECT id::text, COALESCE(NULLIF(label, ''), name) FROM model.dimension_def WHERE id = ANY($1::uuid[])`, keys(dimSet)); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if err := lookup(`SELECT m.dimension_id::text || '=' || m.code, COALESCE(NULLIF(m.label, ''), m.code)
		FROM model.dimension_member m JOIN unnest($1::uuid[], $2::text[]) AS x(dim, code) ON m.dimension_id = x.dim AND m.code = x.code`, dims, codes); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	order := keys(dimSet)
	sort.Slice(order, func(i, j int) bool {
		a, b := firstNonEmpty(names[order[i]], order[i]), firstNonEmpty(names[order[j]], order[j])
		if a != b {
			return a < b
		}
		return order[i] < order[j]
	})
	header := []string{"Metric"}
	for _, d := range order {
		header = append(header, firstNonEmpty(names[d], "Dimension"))
	}
	for _, d := range order {
		header = append(header, firstNonEmpty(names[d], "Dimension")+" code")
	}
	header = append(header, "Now", "Proposed", "Change")
	text := func(s string) dataexport.Value { return dataexport.Value{Text: s} }
	num := func(v float64) dataexport.Value { return dataexport.Value{Num: v, IsNum: true} }
	rows := make([][]dataexport.Value, 0, len(p.Cells))
	for _, c := range p.Cells {
		row := []dataexport.Value{text(firstNonEmpty(names[c.MetricID], c.MetricID))}
		for _, d := range order {
			row = append(row, text(firstNonEmpty(names[d+"="+c.Members[d]], c.Members[d])))
		}
		for _, d := range order {
			row = append(row, text(c.Members[d]))
		}
		now, next := text(""), text("")
		if c.Before != nil {
			now = num(*c.Before)
		}
		if !c.Clear {
			next = num(c.After)
		}
		change := text("")
		if c.Before != nil && !c.Clear {
			change = num(c.After - *c.Before)
		}
		rows = append(rows, append(row, now, next, change))
	}
	t := dataexport.NewTable(header, rows, format)
	var buf bytes.Buffer
	if err := dataexport.Write(&buf, t); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", dataexport.ContentType(format))
	w.Header().Set("Content-Disposition", `attachment; filename="`+dataexport.FileName(t.Spec(), firstNonEmpty(p.Title, "proposal"))+`"`)
	_, _ = w.Write(buf.Bytes())
}
