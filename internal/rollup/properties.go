package rollup

import (
	"encoding/json"
	"sync"
	"sync/atomic"
)

// Every grid read and every recalculation pass decoded each member's
// properties from JSON again (the gateway's toRollupDims,
// calculation.LoadAllDimensions): a project's KPI read on the
// development-programme copy spent a third of its processor time there, and
// a pass much of its setup, though the properties had not changed
// (2026-12-16). The decoded properties are kept by their JSON text; a
// member's change gives new text, so a kept copy is never stale. The maps
// are shared: readers only read them (Member.Properties).

// memberPropsKept bounds the kept decodings; past it they start again.
const memberPropsKept = 200_000

type propsCache struct {
	m sync.Map // JSON text → map[string]string
	n atomic.Int64
}

var memberProps atomic.Pointer[propsCache]

func init() { memberProps.Store(&propsCache{}) }

// DecodedProperties is raw decoded as a member's properties are (an error
// leaves what was decoded before it, as json.Unmarshal does).
func DecodedProperties(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	c := memberProps.Load()
	if p, ok := c.m.Load(string(raw)); ok {
		return p.(map[string]string)
	}
	var props map[string]string
	_ = json.Unmarshal(raw, &props)
	if c.n.Add(1) > memberPropsKept {
		memberProps.CompareAndSwap(c, &propsCache{})
		return props
	}
	c.m.Store(string(raw), props)
	return props
}
