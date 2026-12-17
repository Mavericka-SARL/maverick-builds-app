package calculation

import (
	"context"
	"fmt"
	"sync"

	"github.com/mavericks-engine/mavericks/internal/rollup"
)

// Every pass read the revision's definitions and every dimension's members
// afresh: about 25–35 ms of a cost line's pass on the copy, most of it the
// 2,700 members, though only the cost line's own member had changed
// (2026-12-16). What a pass reads of them is kept here, by revision, and
// served while the model's other generation is unchanged (definitions,
// total rules); of the dimensions only those whose members changed since
// (runtime.member_change, which checkHeld reads with the kept copies) are
// read again. A dimension unchanged keeps its object, so what is built on
// it stays valid. The maps are shared: passes only read them.

type keptDefs struct {
	gen        int64
	snap       string // the dimensions are as of this snapshot
	defs       map[string]*MetricDef
	names      map[string]string
	dims       map[string]*rollup.Dimension
	metricDims map[string][]string
	schema     *DimensionSchema
	rules      rollup.RevisionTotalRules
}

var keptDefinitions sync.Map // Scheduler.heldPrefix(revisionID) → *keptDefs

// definitions is the revision's metrics, dimension names, dimensions,
// metrics' dimensions and property declarations for a pass: kept from an
// earlier pass when they are still so, else read. defs is nil when the
// metrics could not be read (the caller keeps its own), names empty and
// schema nil when they could not, as recalcPass read them before.
func (s *Scheduler) definitions(ctx context.Context, modelID, revisionID string) (*keptDefs, error) {
	c := passCacheFrom(ctx)
	key := s.heldPrefix(revisionID)
	// Kept as of the pass's snapshot; served when the pass also read which
	// dimensions changed since the kept ones' (checkHeld).
	var snapped, checked bool
	var gen int64
	var snap string
	var changed []string
	if c != nil && s.keepsAcrossPasses() {
		c.mu.Lock()
		snapped, checked, gen, snap, changed = c.snapped, c.dimsChecked, c.gen, c.snap, c.dimsChanged
		c.mu.Unlock()
	}
	if v, ok := keptDefinitions.Load(key); ok && snapped && checked && v.(*keptDefs).gen == gen {
		kd := v.(*keptDefs)
		next := *kd
		next.snap = snap
		if len(changed) > 0 {
			fresh, err := s.store.loadDimensions(ctx, modelID, revisionID, changed)
			if err != nil {
				return nil, fmt.Errorf("load dimensions: %w", err)
			}
			kd.rules.Apply(fresh)
			next.dims = make(map[string]*rollup.Dimension, len(kd.dims))
			for id, d := range kd.dims {
				next.dims[id] = d
			}
			for _, id := range changed {
				delete(next.dims, id)
			}
			for id, d := range fresh {
				next.dims[id] = d
			}
		}
		keptDefinitions.Store(key, &next)
		return &next, nil
	}
	kd := &keptDefs{gen: gen, snap: snap}
	keep := snapped
	if fresh, err := s.store.LoadModelMetrics(ctx, modelID, revisionID); err == nil {
		kd.defs = fresh
	} else {
		keep = false
	}
	names, err := s.store.LoadDimIDToName(ctx, modelID, revisionID)
	if err != nil {
		s.log.Warn().Err(err).Msg("load dim names")
		names, keep = map[string]string{}, false
	}
	kd.names = names
	dims, err := s.store.loadDimensions(ctx, modelID, revisionID, nil)
	if err != nil {
		return nil, fmt.Errorf("load dimensions: %w", err)
	}
	if kd.rules, err = LoadTotalRules(ctx, s.store.q(ctx), modelID, revisionID); err != nil {
		return nil, fmt.Errorf("load dimensions: %w", err)
	}
	kd.rules.Apply(dims)
	kd.dims = dims
	if kd.metricDims, err = s.store.LoadMetricDimensionIDs(ctx, modelID, revisionID); err != nil {
		return nil, fmt.Errorf("load metric dimension ids: %w", err)
	}
	if kd.schema, err = s.store.LoadDimensionSchema(ctx, modelID, revisionID); err != nil {
		s.log.Warn().Err(err).Msg("load dimension property declarations")
		kd.schema, keep = nil, false
	}
	if keep {
		keptDefinitions.Store(key, kd)
	} else {
		keptDefinitions.Delete(key)
	}
	return kd, nil
}
