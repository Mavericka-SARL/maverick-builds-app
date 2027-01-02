package gateway

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/reporting"
)

// The AI sometimes names a grid, a dimension or a metric where a read tool
// wants its id ("Demand", "market"). Each such call came back "not found": a
// wasted AI call, and an error in what the person sees it read. A name that
// matches exactly one of the grids the person can read (or one of that grid's
// dimensions or metrics), case and spacing aside, is taken as its id. Any
// other value is passed on as it came, so the tool's own answer stands.
type advisorRefs struct {
	grids   []reporting.GridSummary
	loaded  bool
	metrics map[string][]reporting.MetricInfo // by grid id
}

func isUUID(s string) bool { _, err := uuid.Parse(s); return err == nil }

func sameName(a, b string) bool {
	return strings.EqualFold(strings.Join(strings.Fields(a), " "), strings.Join(strings.Fields(b), " "))
}

func (t *advisorTurn) readableGrids(ctx context.Context) []reporting.GridSummary {
	if !t.refs.loaded {
		grids, err := t.sess.ListGrids(ctx, t.pin, "")
		if err != nil {
			return nil
		}
		t.refs.grids, t.refs.loaded = grids, true
	}
	return t.refs.grids
}

// gridRef is ref as a grid id.
func (t *advisorTurn) gridRef(ctx context.Context, ref string) string {
	if ref == "" || isUUID(ref) {
		return ref
	}
	id := ""
	for _, g := range t.readableGrids(ctx) {
		if sameName(g.Name, ref) {
			if id != "" {
				return ref // two grids of that name: not guessed
			}
			id = g.ID
		}
	}
	if id == "" {
		return ref
	}
	return id
}

// dimRef is ref as the id of a dimension of the grid.
func (t *advisorTurn) dimRef(ctx context.Context, gridID, ref string) string {
	if ref == "" || isUUID(ref) || !isUUID(gridID) {
		return ref
	}
	for _, g := range t.readableGrids(ctx) {
		if g.ID != gridID {
			continue
		}
		id := ""
		for _, d := range g.Dimensions {
			if sameName(d.Name, ref) {
				if id != "" {
					return ref
				}
				id = d.ID
			}
		}
		if id != "" {
			return id
		}
	}
	return ref
}

// metricRefs are refs as ids of metrics of the grid, by name or label.
func (t *advisorTurn) metricRefs(ctx context.Context, gridID string, refs []string) []string {
	named := false
	for _, r := range refs {
		named = named || (r != "" && !isUUID(r))
	}
	if !named || !isUUID(gridID) {
		return refs
	}
	metrics, ok := t.refs.metrics[gridID]
	if !ok {
		desc, err := t.sess.DescribeGrid(ctx, t.pin, gridID)
		if err != nil {
			return refs
		}
		metrics = desc.Metrics
		if t.refs.metrics == nil {
			t.refs.metrics = map[string][]reporting.MetricInfo{}
		}
		t.refs.metrics[gridID] = metrics
	}
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r
		if r == "" || isUUID(r) {
			continue
		}
		id := ""
		for _, m := range metrics {
			if sameName(m.Name, r) || (m.Label != "" && sameName(m.Label, r)) {
				if id != "" && id != m.ID {
					id = ""
					break
				}
				id = m.ID
			}
		}
		if id != "" {
			out[i] = id
		}
	}
	return out
}

// resolved is a read's arguments with names taken as ids where they are sure.
func (t *advisorTurn) resolved(ctx context.Context, a gridQueryArgs) gridQueryArgs {
	a.GridID = t.gridRef(ctx, a.GridID)
	a.MetricIDs = t.metricRefs(ctx, a.GridID, a.MetricIDs)
	if len(a.Filters) > 0 {
		f := make(map[string]string, len(a.Filters))
		for k, v := range a.Filters {
			f[t.dimRef(ctx, a.GridID, k)] = v
		}
		a.Filters = f
	}
	a.GroupBy = t.dimRef(ctx, a.GridID, a.GroupBy)
	if len(a.ThenBy) > 0 {
		then := make([]string, len(a.ThenBy))
		for i, d := range a.ThenBy {
			then[i] = t.dimRef(ctx, a.GridID, d)
		}
		a.ThenBy = then
	}
	return a
}
