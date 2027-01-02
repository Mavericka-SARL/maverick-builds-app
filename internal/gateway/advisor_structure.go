package gateway

import (
	"context"
	"fmt"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/reporting"
)

// The ids the AI Advisor's tools take, given with the turn (owner,
// 2027-01-01: cut the AI's tokens). Told the model only in words, a turn
// spent most of its calls finding ids and member codes with list_grids,
// describe_grid and list_members, and every later call sent those results
// again. They are read here once, as the person, with the same session the
// tools use: hidden grids, metrics and members are not in it.
const (
	// structureMembers: a dimension with at most this many members the
	// person sees is listed whole; a larger one by its top members.
	structureMembers = 150
	// structureChars bounds the whole text (a model of many grids).
	structureChars = 12000
)

// advisorStructure is the text of the grids, metrics, dimensions and
// members the person can read, with their ids and codes.
func (t *advisorTurn) advisorStructure(ctx context.Context) string {
	grids, err := t.sess.ListGrids(ctx, t.pin, "")
	if err != nil || len(grids) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Ids for the tools, as this person may see them (use them directly; call describe_grid or list_members only for what is not here):\n")
	type dimSeen struct{ grid, name, typ, grain string }
	dims := map[string]dimSeen{}
	var order []string
	for _, g := range grids {
		d, err := t.sess.DescribeGrid(ctx, t.pin, g.ID)
		if err != nil {
			continue
		}
		var ds, ms []string
		for _, dim := range d.Dimensions {
			ds = append(ds, fmt.Sprintf("%s %s", dim.Name, dim.ID))
			if _, ok := dims[dim.ID]; !ok {
				dims[dim.ID] = dimSeen{grid: g.ID, name: dim.Name, typ: dim.Type, grain: dim.TimeGranularity}
				order = append(order, dim.ID)
			}
		}
		for _, m := range d.Metrics {
			ms = append(ms, fmt.Sprintf("%s %s", firstNonEmpty(m.Label, m.Name), m.ID))
		}
		fmt.Fprintf(&b, "- Grid %s %s: dimensions %s; metrics %s\n", g.Name, g.ID, strings.Join(ds, ", "), strings.Join(ms, ", "))
	}
	b.WriteString("Members (code = name):\n")
	for _, id := range order {
		d := dims[id]
		page, err := t.sess.ListMembers(ctx, t.pin, reporting.MemberQuery{GridID: d.grid, DimensionID: id, Limit: structureMembers})
		if err != nil || len(page.Members) == 0 {
			continue
		}
		if d.typ == "time" || d.grain != "" {
			// A time dimension by its span: its codes follow one pattern.
			var leaves, totals []string
			for _, m := range page.Members {
				if m.Leaf {
					leaves = append(leaves, m.Code)
				} else {
					totals = append(totals, m.Code)
				}
			}
			if len(leaves) == 0 {
				continue
			}
			line := fmt.Sprintf("- %s: %s from %s to %s", d.name, firstNonEmpty(d.grain, "periods"), leaves[0], leaves[len(leaves)-1])
			if len(totals) > 0 {
				line += "; totals " + strings.Join(totals, ", ")
			}
			if !page.Complete {
				line += "; more after them: list_members"
			}
			b.WriteString(line + "\n")
			continue
		}
		// Each member under its parent: "BEV = Bev: BEV-001 = Cola Classic 1.5 l, …".
		name := func(m reporting.MemberInfo) string {
			if m.Label == "" || m.Label == m.Code {
				return m.Code
			}
			return m.Code + " = " + m.Label
		}
		in := map[string]bool{}
		for _, m := range page.Members {
			in[m.Code] = true
		}
		children := map[string][]reporting.MemberInfo{}
		var roots []reporting.MemberInfo
		for _, m := range page.Members {
			if m.ParentCode != "" && in[m.ParentCode] {
				children[m.ParentCode] = append(children[m.ParentCode], m)
			} else {
				roots = append(roots, m)
			}
		}
		var write func(m reporting.MemberInfo) string
		write = func(m reporting.MemberInfo) string {
			out := name(m)
			if kids := children[m.Code]; len(kids) > 0 {
				parts := make([]string, 0, len(kids))
				for _, k := range kids {
					parts = append(parts, write(k))
				}
				out += " [" + strings.Join(parts, ", ") + "]"
			}
			return out
		}
		parts := make([]string, 0, len(roots))
		for _, m := range roots {
			parts = append(parts, write(m))
		}
		more := ""
		if !page.Complete {
			more = " … and more: list_members (search, parent_code) for the rest"
		}
		fmt.Fprintf(&b, "- %s: %s%s\n", d.name, strings.Join(parts, "; "), more)
	}
	s := b.String()
	if r := []rune(s); len(r) > structureChars {
		s = string(r[:structureChars]) + "\n… (cut here: read more with describe_grid and list_members)"
	}
	return s
}
