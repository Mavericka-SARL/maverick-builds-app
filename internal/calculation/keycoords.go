package calculation

import (
	"encoding/json"
	"reflect"
	"sync"
	"unsafe"
)

// Every read of a dependency through its stored values decoded each of the
// values' keys (dimKey, JSON) back into the combination it names, once per
// metric reading it and again every pass: a cost line's change decoded the
// 32,000 keys of the monthly forecast for each of its readers, though the
// keys had not changed (2026-12-16). The decoded keys are kept here with the
// values map they decode, for as long as there is room: the entry holds the
// map, so its address names it while kept. A map made from another with the
// same keys (a change of values only) takes the other's decoded keys
// (shareKeyCoords) — the same slice, so a fact index built over it serves
// both (rollup.factIndexFor).

// keyCoordsCells bounds the decoded keys kept, all maps together.
const keyCoordsCells = 4_000_000

type keyCoordsEntry struct {
	values map[string]float64
	coords []map[string]string
	used   uint64
}

var keyCoords = struct {
	mu    sync.Mutex
	byMap map[unsafe.Pointer]*keyCoordsEntry
	cells int
	tick  uint64
}{byMap: map[unsafe.Pointer]*keyCoordsEntry{}}

func mapAddr(values map[string]float64) unsafe.Pointer {
	return reflect.ValueOf(values).UnsafePointer()
}

// keyCoordsOf is values' keys decoded, kept for the next read of values.
// The slice is shared: callers only read it.
func keyCoordsOf(values map[string]float64) ([]map[string]string, error) {
	if values == nil {
		return nil, nil
	}
	p := mapAddr(values)
	keyCoords.mu.Lock()
	if e := keyCoords.byMap[p]; e != nil && len(e.coords) == len(values) {
		keyCoords.tick++
		e.used = keyCoords.tick
		keyCoords.mu.Unlock()
		return e.coords, nil
	}
	keyCoords.mu.Unlock()
	cs := make([]map[string]string, 0, len(values))
	for key := range values {
		var c map[string]string
		if err := json.Unmarshal([]byte(key), &c); err != nil {
			return nil, err
		}
		cs = append(cs, c)
	}
	keepKeyCoords(values, cs)
	return cs, nil
}

// shareKeyCoords gives next the decoded keys of prev when they hold the
// same keys (len equal, and every key of next is prev's, which the caller
// knows or checks), so next's keys are not decoded again.
func shareKeyCoords(next, prev map[string]float64) {
	if next == nil || prev == nil || len(next) != len(prev) || len(next) == 0 {
		return
	}
	keyCoords.mu.Lock()
	e := keyCoords.byMap[mapAddr(prev)]
	keyCoords.mu.Unlock()
	if e == nil || len(e.coords) != len(prev) {
		return
	}
	keepKeyCoords(next, e.coords)
}

// shareKeyCoordsChecked is shareKeyCoords for maps whose keys the caller
// does not know to be the same: a lookup per key, far cheaper than decoding
// it.
func shareKeyCoordsChecked(next, prev map[string]float64) {
	if next == nil || prev == nil || len(next) != len(prev) || len(next) == 0 || hasKeyCoords(next) || !hasKeyCoords(prev) {
		return
	}
	for k := range next {
		if _, ok := prev[k]; !ok {
			return
		}
	}
	shareKeyCoords(next, prev)
}

// hasKeyCoords reports whether values' decoded keys are kept.
func hasKeyCoords(values map[string]float64) bool {
	keyCoords.mu.Lock()
	defer keyCoords.mu.Unlock()
	e := keyCoords.byMap[mapAddr(values)]
	return e != nil && len(e.coords) == len(values)
}

func keepKeyCoords(values map[string]float64, cs []map[string]string) {
	if len(cs) > keyCoordsCells/4 {
		return // one map would push most of the others out
	}
	keyCoords.mu.Lock()
	defer keyCoords.mu.Unlock()
	p := mapAddr(values)
	if old := keyCoords.byMap[p]; old != nil {
		keyCoords.cells -= len(old.coords)
	}
	keyCoords.tick++
	keyCoords.byMap[p] = &keyCoordsEntry{values: values, coords: cs, used: keyCoords.tick}
	keyCoords.cells += len(cs)
	for keyCoords.cells > keyCoordsCells {
		var oldest unsafe.Pointer
		var at uint64
		for q, e := range keyCoords.byMap {
			if oldest == nil || e.used < at {
				oldest, at = q, e.used
			}
		}
		keyCoords.cells -= len(keyCoords.byMap[oldest].coords)
		delete(keyCoords.byMap, oldest)
	}
}
