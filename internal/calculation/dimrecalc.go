package calculation

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
)

// RecalcDimensionDependents recomputes every calculated metric whose formula
// references the dimension or a dimension related to it (a property
// grouping, a parent/child chain) — as a bare name, dim.property, PARENT, or
// a LOOKUP / criteria-range dimension — plus every metric depending on one of
// them, in each revision the dimension is visible in (contract C8). Those
// references create no calc_dependency edges, so RecalcAffected's walk from
// changed inputs cannot find them: a member created, edited or deleted, a
// property renamed, retyped or deleted, or a member import must call this.
func (s *Scheduler) RecalcDimensionDependents(ctx context.Context, dimensionID string) (err error) {
	return s.recalcDimension(ctx, dimensionID, true)
}

// RecalcMemberProperties recalculates after properties of the members codes
// of dimensionID changed — a record of the table keeping it saved, with no
// grouping reading what changed (RecalcDimensionDependents for one that
// does). It follows the members: each metric reading the dimension starts
// at their cells where it reads them there, and what it then changes is
// followed through its readers, as a pass after written cells is
// (incremental.go) — a cost line's quantity recalculated that cost line's
// phasing and the totals above it, not all 575 cost lines and every metric
// after them (2026-11-27).
func (s *Scheduler) RecalcMemberProperties(ctx context.Context, dimensionID string, codes []string) (err error) {
	return s.RecalcMemberPropertiesChanged(ctx, dimensionID, codes, nil)
}

// RecalcMemberPropertiesChanged is RecalcMemberProperties knowing which
// properties changed (lower-case keys; nil: any): a metric reading the
// dimension only through properties that did not change is no starting
// point. A cost line's quantity changed: a SUMIFS over its project property
// is not evaluated at every project, and a grid read of another project is
// not marked recalculating (owner, 2026-12-15).
func (s *Scheduler) RecalcMemberPropertiesChanged(ctx context.Context, dimensionID string, codes, props []string) (err error) {
	defer s.recoverAsError(&err, "recalculation after a member's properties changed")
	if len(codes) == 0 {
		return s.recalcDimension(ctx, dimensionID, false)
	}
	var modelID, revisionID, name string
	if err := s.store.pool.QueryRow(ctx, `
		SELECT model_id::text, COALESCE(revision_id::text,''), name
		FROM model.dimension_def WHERE id=$1::uuid
	`, dimensionID).Scan(&modelID, &revisionID, &name); err != nil {
		return fmt.Errorf("load dimension: %w", err)
	}
	found, err := metricformula.MetricsReferencingDimension(ctx, s.store.pool, modelID, revisionID, name)
	if err != nil {
		return fmt.Errorf("find metrics reading dimension %s: %w", name, err)
	}
	revs := make([]string, 0, len(found))
	for rev := range found {
		revs = append(revs, rev)
	}
	sort.Strings(revs)
	var firstErr error
	for _, rev := range revs {
		defs, err := s.store.LoadModelMetrics(ctx, modelID, rev)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("load metrics: %w", err)
			}
			continue
		}
		var readers []string
		for _, id := range found[rev] {
			if def, ok := defs[id]; ok && !def.IsInput && readsChangedProperty(def, name, props) {
				readers = append(readers, id)
			}
		}
		if len(readers) == 0 {
			continue
		}
		seen := map[string]bool{}
		var ids []string
		for _, id := range withDependencyFree(defs, append(append([]string(nil), readers...), AffectedMetricIDs(defs, readers)...)) {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		req := passRequest{ids: ids, members: map[string][]string{dimensionID: append([]string(nil), codes...)}, readers: readers}
		if err := s.recalcRequest(ctx, modelID, rev, defs, req); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RecalcMembersRemoved recalculates revisionID of modelID after members
// were deleted with their input facts (removed: dimension ID → codes) and
// the input cells cells changed (a deleted record's postings withdrawn).
// It is one pass: each metric placed on a removed member's dimension drops
// its cells there, each formula reading the dimension's members starts at
// them (or everywhere when it reads across them), and what that changes is
// followed through its readers, as after written cells (incremental.go).
// Deleting a project had run a whole recalculation of the revision and one
// of every metric reading each dimension it touched, overlapping, for over
// a minute (2026-12-11).
func (s *Scheduler) RecalcMembersRemoved(ctx context.Context, modelID, revisionID string, removed map[string][]string, cells []ChangedCell) (err error) {
	return s.RecalcMembersRemovedHeld(ctx, modelID, revisionID, removed, nil, cells)
}

// RecalcMembersRemovedHeld is RecalcMembersRemoved knowing what the removed
// members' properties held (dimension ID → code → property → value): a
// change at them is carried through a grouping onto the groups they were in
// — a deleted activity's onto its project — instead of onto every group.
func (s *Scheduler) RecalcMembersRemovedHeld(ctx context.Context, modelID, revisionID string, removed map[string][]string,
	held map[string]map[string]map[string]string, cells []ChangedCell) (err error) {
	defer s.recoverAsError(&err, "recalculation after members were deleted")
	return s.recalcMembersChanged(ctx, modelID, revisionID, removed, held, cells, false)
}

// RecalcMembersAdded recalculates after the members codes of dimensionID
// were created — a load of a table keeping it that changed nothing else
// (the records it created post their own cells) — as RecalcMembersRemoved
// does after members went: one pass, each metric placed on the dimension
// starting at their cells (everywhere where it reads across them), each
// formula reading the dimension or a dimension related to it starting there
// or everywhere, and what that changes followed through its readers. A load
// of three cost lines into the development-programme model recalculated
// every metric on the cost-line dimension and its groupings, 20 s, before
// the load answered (O014, O185, 2026-12-14). A dimension of no revision,
// or no codes, recalculates the dimension's dependents whole.
func (s *Scheduler) RecalcMembersAdded(ctx context.Context, dimensionID string, codes []string) (err error) {
	defer s.recoverAsError(&err, "recalculation after members were added")
	var modelID, revisionID string
	if err := s.store.pool.QueryRow(ctx, `
		SELECT model_id::text, COALESCE(revision_id::text,'') FROM model.dimension_def WHERE id=$1::uuid
	`, dimensionID).Scan(&modelID, &revisionID); err != nil {
		return fmt.Errorf("load dimension: %w", err)
	}
	if revisionID == "" || len(codes) == 0 {
		return s.recalcDimension(ctx, dimensionID, true)
	}
	return s.recalcMembersChanged(ctx, modelID, revisionID, map[string][]string{dimensionID: codes}, nil, nil, true)
}

// recalcMembersChanged is the pass after the members changed (dimension ID
// → codes) were removed or added: changed holds them (passRequest.removed).
// related also starts the formulas naming a dimension related to theirs (a
// grouping of it, a parent or child dimension), everywhere.
func (s *Scheduler) recalcMembersChanged(ctx context.Context, modelID, revisionID string, removed map[string][]string,
	held map[string]map[string]map[string]string, cells []ChangedCell, related bool) error {
	if revisionID == "" {
		return fmt.Errorf("revisionID is required")
	}
	defs, err := s.store.LoadModelMetrics(ctx, modelID, revisionID)
	if err != nil {
		return fmt.Errorf("load metrics: %w", err)
	}
	metricDims, err := s.store.LoadMetricDimensionIDs(ctx, modelID, revisionID)
	if err != nil {
		return fmt.Errorf("load metric dimensions: %w", err)
	}
	seen := map[string]bool{}
	var starts []string
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			starts = append(starts, id)
		}
	}
	for id, dims := range metricDims {
		if defs[id] == nil {
			continue
		}
		for _, d := range dims {
			if len(removed[d]) > 0 {
				add(id)
				break
			}
		}
	}
	dimIDs := make([]string, 0, len(removed))
	for d := range removed {
		dimIDs = append(dimIDs, d)
	}
	sort.Strings(dimIDs)
	var readers []string
	removedReaders := map[string][]string{}
	for _, dimID := range dimIDs {
		var name string
		if err := s.store.pool.QueryRow(ctx, `SELECT name FROM model.dimension_def WHERE id=$1::uuid`, dimID).Scan(&name); err != nil {
			return fmt.Errorf("load dimension: %w", err)
		}
		found, err := metricformula.MetricsReferencingDimension(ctx, s.store.pool, modelID, revisionID, name)
		if err != nil {
			return fmt.Errorf("find metrics reading dimension %s: %w", name, err)
		}
		for _, id := range found[revisionID] {
			if def := defs[id]; def != nil && !def.IsInput {
				readers = append(readers, id)
				removedReaders[dimID] = append(removedReaders[dimID], id)
				add(id)
			}
		}
		if !related {
			continue
		}
		rel, err := s.relatedDimensions(ctx, modelID, dimID)
		if err != nil {
			return fmt.Errorf("find dimensions related to %s: %w", name, err)
		}
		for _, d := range rel {
			found, err := metricformula.MetricsReferencingDimension(ctx, s.store.pool, modelID, d.revisionID, d.name)
			if err != nil {
				return fmt.Errorf("find metrics reading dimension %s: %w", d.name, err)
			}
			for _, id := range found[revisionID] {
				if def := defs[id]; def != nil && !def.IsInput {
					readers = append(readers, id)
					removedReaders[dimID] = append(removedReaders[dimID], id)
					add(id)
				}
			}
		}
	}
	for _, c := range cells {
		add(c.MetricID)
	}
	var ids []string
	inPass := map[string]bool{}
	for _, id := range withDependencyFree(defs, append(append([]string(nil), starts...), AffectedMetricIDs(defs, starts)...)) {
		if def := defs[id]; def != nil && !def.IsInput && !inPass[id] {
			inPass[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return s.recalcRequest(ctx, modelID, revisionID, defs, passRequest{ids: ids, cells: cells, removed: removed, readers: readers, removedReaders: removedReaders, removedHeld: held})
}

func (s *Scheduler) recalcDimension(ctx context.Context, dimensionID string, wide bool) (err error) {
	defer s.recoverAsError(&err, "recalculation after a dimension change")
	var modelID, revisionID, name string
	if err := s.store.pool.QueryRow(ctx, `
		SELECT model_id::text, COALESCE(revision_id::text,''), name
		FROM model.dimension_def WHERE id=$1::uuid
	`, dimensionID).Scan(&modelID, &revisionID, &name); err != nil {
		return fmt.Errorf("load dimension: %w", err)
	}
	// A formula naming a dimension RELATED to this one (a source_property
	// grouping of it, or a structural parent/child chain through it) reads
	// this dimension's members too: SUMIFS(salary, area, "EMEA") over
	// salary[employees] regroups when an employee's area property changes.
	var related []relatedDim
	if wide {
		if related, err = s.relatedDimensions(ctx, modelID, dimensionID); err != nil {
			return fmt.Errorf("find dimensions related to %s: %w", name, err)
		}
	}
	byRev := map[string][]string{}
	// The dimension and every related one, by revision: a calculated metric
	// PLACED on a grid with one of them reads through it too, formula or
	// not — area_sal = salary on a grid by area sums the employees whose
	// area property names each area member, so an employee's area edit
	// (or a new area member) changes it.
	placedOn := map[string]map[string]bool{}
	for _, d := range append([]relatedDim{{id: dimensionID, revisionID: revisionID, name: name}}, related...) {
		found, err := metricformula.MetricsReferencingDimension(ctx, s.store.pool, modelID, d.revisionID, d.name)
		if err != nil {
			return fmt.Errorf("find metrics reading dimension %s: %w", d.name, err)
		}
		for rev, ids := range found {
			byRev[rev] = append(byRev[rev], ids...)
		}
		if wide && d.revisionID != "" {
			if placedOn[d.revisionID] == nil {
				placedOn[d.revisionID] = map[string]bool{}
			}
			placedOn[d.revisionID][d.id] = true
		}
	}
	for rev, dimIDs := range placedOn {
		metricDims, err := s.store.LoadMetricDimensionIDs(ctx, modelID, rev)
		if err != nil {
			return fmt.Errorf("load metric dimensions: %w", err)
		}
		for metricID, ids := range metricDims {
			for _, id := range ids {
				if dimIDs[id] {
					byRev[rev] = append(byRev[rev], metricID)
					break
				}
			}
		}
	}
	revs := make([]string, 0, len(byRev))
	for rev := range byRev {
		revs = append(revs, rev)
	}
	sort.Strings(revs)
	var firstErr error
	for _, rev := range revs {
		defs, err := s.store.LoadModelMetrics(ctx, modelID, rev)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("load metrics: %w", err)
			}
			continue
		}
		seen := map[string]bool{}
		var targets []string
		for _, id := range append(append([]string(nil), byRev[rev]...), AffectedMetricIDs(defs, byRev[rev])...) {
			if def, ok := defs[id]; ok && def.IsInput {
				continue // placed on a related grid, but nothing to compute
			}
			if !seen[id] {
				seen[id] = true
				targets = append(targets, id)
			}
		}
		if err := s.RecalcSpecific(ctx, modelID, rev, targets); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type relatedDim struct{ id, revisionID, name string }

// relatedDimensions returns every other dimension of the model connected to
// dimensionID through source_dimension_id (a property grouping) or
// parent_dimension_id (a structural chain), in either direction and
// transitively — the dimensions rollup.Relates can relate to it.
func (s *Scheduler) relatedDimensions(ctx context.Context, modelID, dimensionID string) ([]relatedDim, error) {
	rows, err := s.store.pool.Query(ctx, `
		SELECT id::text, COALESCE(revision_id::text,''), name,
		       COALESCE(parent_dimension_id::text,''), COALESCE(source_dimension_id::text,'')
		FROM model.dimension_def WHERE model_id=$1::uuid
	`, modelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type dim struct{ rev, name string }
	dims := map[string]dim{}
	adj := map[string][]string{}
	for rows.Next() {
		var id, rev, dname, parent, source string
		if err := rows.Scan(&id, &rev, &dname, &parent, &source); err != nil {
			return nil, err
		}
		dims[id] = dim{rev, dname}
		for _, other := range []string{parent, source} {
			if other != "" && other != id {
				adj[id] = append(adj[id], other)
				adj[other] = append(adj[other], id)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	seen := map[string]bool{dimensionID: true}
	queue := []string{dimensionID}
	var out []relatedDim
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range adj[cur] {
			if seen[next] {
				continue
			}
			seen[next] = true
			queue = append(queue, next)
			if d, ok := dims[next]; ok {
				out = append(out, relatedDim{id: next, revisionID: d.rev, name: d.name})
			}
		}
	}
	return out, nil
}

// readsChangedProperty reports whether def's formula can read what changed
// on dimension dimName's members when props changed (nil: anything): a
// property among props, or the dimension in any way but through a property
// (its members, PARENT, a range, LOOKUP along it). A formula it cannot
// analyse can.
func readsChangedProperty(def *MetricDef, dimName string, props []string) bool {
	if props == nil {
		return true
	}
	an, err := formula.Analyze(def.Formula)
	if err != nil {
		return true
	}
	changed := make(map[string]bool, len(props))
	for _, p := range props {
		changed[strings.ToLower(p)] = true
	}
	for _, ref := range an.PropertyRefs {
		if strings.EqualFold(ref.Dim, dimName) && changed[strings.ToLower(ref.Property)] {
			return true
		}
	}
	// LOOKUP along the dimension, a criteria range of its members: read
	// whatever changed. A dim.property range is a PropertyRef above.
	for _, call := range an.DimensionalCalls {
		for _, args := range [][]formula.DimensionalArg{call.Members, call.Criteria} {
			for _, a := range args {
				if strings.EqualFold(a.Dim, dimName) && a.Property == "" {
					return true
				}
			}
		}
	}
	for _, r := range an.References {
		if strings.EqualFold(r.Name, dimName) {
			return true
		}
	}
	for _, c := range an.CellDims {
		if strings.EqualFold(c.Dim, dimName) {
			prop, isProp := strings.CutPrefix(strings.ToLower(c.Text), strings.ToLower(dimName)+".")
			if !isProp || changed[strings.TrimSpace(prop)] {
				return true
			}
		}
	}
	return false
}
