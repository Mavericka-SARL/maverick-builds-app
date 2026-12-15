package gateway

import (
	"encoding/json"
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// TestCollapseContext: collapse= adds a context dimension up at its selected
// member for the metrics that add up — the sum of the leaves under it (at any
// depth) per combination of the other dimensions, period by period — leaves
// out the cells under it of metrics worked out at the aggregate, and leaves
// every other metric, the time dimension, a leaf and a metric with a withheld
// cell as they were.
func TestCollapseContext(t *testing.T) {
	member := func(code, parent string) gridDimMember { return gridDimMember{Code: code, ParentCode: parent} }
	// Month (time) × Project (ALL › EU › P1, P2; ALL › P3) × Scenario (flat).
	dims := []gridDimension{
		{ID: "month", DimensionType: "time", Members: []gridDimMember{member("FY", ""), member("M1", "FY"), member("M2", "FY")}},
		{ID: "project", Members: []gridDimMember{member("ALL", ""), member("EU", "ALL"), member("P1", "EU"), member("P2", "EU"), member("P3", "ALL"), member("X", "")}},
		{ID: "scen", Members: []gridDimMember{member("BASE", ""), member("LOW", "")}},
	}
	grid := []string{"month", "project", "scen"}
	metrics := []metricRow{
		{ID: "sum", AggRule: "sum"},
		{ID: "pct", AggRule: "formula"},
		{ID: "avg", AggRule: "average"},
		{ID: "cnt", AggRule: "count"},
		{ID: "ruled", AggRule: "sum"},
		{ID: "hidden", AggRule: "sum"},
		{ID: "other", AggRule: "sum"},
	}
	metricDims := map[string][]string{"sum": grid, "pct": grid, "avg": grid, "cnt": grid, "ruled": grid, "hidden": grid,
		"other": {"project", "month", "scen"}}
	dims[1].MetricRules = map[string]string{"ruled": "last"}
	cells := map[string]float64{
		"sum:M1:P1:BASE": 1, "sum:M1:P2:BASE": 2, "sum:M1:P3:BASE": 4, "sum:M2:P1:BASE": 8, "sum:M1:P1:LOW": 16,
		"sum:M1:EU:BASE": 999, "sum:M1:ALL:BASE": 999, "sum:M2:ALL:BASE": 999, // stored rows above the leaves
		"sum:M1:X:BASE":  32, // outside ALL
		"pct:M1:P1:BASE": 0.1, "pct:M1:EU:BASE": 0.2, "pct:M1:ALL:BASE": 0.3,
		"avg:M1:P1:BASE": 5, "avg:M1:P2:BASE": 7,
		"cnt:M1:P1:BASE":   1,
		"ruled:M1:P1:BASE": 3, "ruled:M1:P3:BASE": 4,
		"hidden:M1:P1:BASE": 3,
		"other:P1:M1:BASE":  3,
	}
	posted := map[string]string{"sum:M1:P1:BASE": "Costs", "avg:M1:P1:BASE": "Costs"}
	withheld := []string{"hidden:M1:P2:BASE"}
	before := maps.Clone(cells)

	got := collapseContext("project,month", `{"project":"ALL","month":"FY","scen":"BASE"}`, cells, posted, withheld, dims, metrics, metricDims, nil)

	want := map[string]float64{
		"sum:M1:ALL:BASE": 1 + 2 + 4, "sum:M2:ALL:BASE": 8, "sum:M1:ALL:LOW": 16, "sum:M1:X:BASE": 32,
		"pct:M1:ALL:BASE": 0.3,
	}
	for k, v := range before {
		if m := k[:3]; m == "avg" || m == "cnt" || m == "rul" || m == "hid" || m == "oth" {
			want[k] = v
		}
	}
	if !maps.Equal(cells, want) {
		t.Errorf("cells after collapse:\n got %v\nwant %v", cells, want)
	}
	if len(got) != 1 || got["project"].Code != "ALL" || len(got["project"].MetricIDs) != 1 || got["project"].MetricIDs[0] != "sum" {
		t.Errorf("collapsed = %+v, want project at ALL for [sum] only (month is time)", got)
	}
	if _, ok := posted["sum:M1:P1:BASE"]; ok || posted["avg:M1:P1:BASE"] != "Costs" {
		t.Errorf("posted_from = %v: the collapsed leaf's entry goes, the average's stays", posted)
	}

	// A member with nothing under it, an unasked or unpinned dimension: as before.
	cells = maps.Clone(before)
	if got := collapseContext("project,scen", `{"project":"P1","scen":"BASE"}`, cells, nil, nil, dims, metrics, metricDims, nil); got != nil || !maps.Equal(cells, before) {
		t.Errorf("a leaf selected: collapsed %v, cells changed %v", got, !maps.Equal(cells, before))
	}
	cells = maps.Clone(before)
	if got := collapseContext("scen", `{"project":"ALL"}`, cells, nil, nil, dims, metrics, metricDims, nil); got != nil || !maps.Equal(cells, before) {
		t.Errorf("an unpinned dimension: collapsed %v", got)
	}

	// An intermediate member: only its own subtree, its siblings untouched.
	cells = maps.Clone(before)
	collapseContext("project", `{"project":"EU"}`, cells, nil, nil, dims, metrics, metricDims, nil)
	if cells["sum:M1:EU:BASE"] != 3 || cells["sum:M2:EU:BASE"] != 8 || cells["sum:M1:P3:BASE"] != 4 || cells["sum:M1:ALL:BASE"] != 999 {
		t.Errorf("collapsed at EU: %v", cells)
	}

	// Two dimensions: added up at both.
	two := []gridDimension{dims[1], {ID: "region", Members: []gridDimMember{member("W", ""), member("R1", "W"), member("R2", "W")}}}
	cells = map[string]float64{"sum:P1:R1": 1, "sum:P2:R2": 2, "sum:P3:R1": 4}
	got = collapseContext("project,region", `{"project":"ALL","region":"W"}`, cells, nil, nil, two, metrics[:1], map[string][]string{"sum": {"project", "region"}}, nil)
	if !maps.Equal(cells, map[string]float64{"sum:ALL:W": 7}) || len(got) != 2 {
		t.Errorf("two dimensions: cells %v, collapsed %v", cells, got)
	}
}

// TestGridReadCollapse: a grid read pinned to a region with collapse= sends,
// for each metric it names as added up, one cell at the region per product
// and period — the sum of the cells the same read sends for its countries
// without collapse — and leaves every other metric's cells as they were,
// apart from the cells under the region of a metric worked out at the
// aggregate. For a viewer with the Americas hidden too.
func TestGridReadCollapse(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	d.setAccessRules(d.roID, member(d.geo["AMER"], "hidden"))
	type answer struct {
		Cells     map[string]float64      `json:"cells"`
		Withheld  []string                `json:"withheld"`
		Collapsed map[string]collapsedDim `json:"collapsed"`
	}
	read := func(persona, region string, collapse bool) answer {
		t.Helper()
		scope, _ := json.Marshal(map[string]string{d.geoDim: region})
		q := "/api/grid?revision_id=" + d.revID + "&grid_def_id=" + url.QueryEscape(d.gridID) + "&fields=cells&scope=" + url.QueryEscape(string(scope))
		if collapse {
			q += "&collapse=" + url.QueryEscape(d.geoDim)
		}
		status, raw := d.req("GET", q, persona, nil)
		if status != 200 {
			t.Fatalf("grid %s: %d %s", q, status, raw)
		}
		var a answer
		if err := json.Unmarshal(raw, &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	// The position of Geography in a cell key: the grid's order.
	status, raw := d.req("GET", "/api/grid?revision_id="+d.revID+"&grid_def_id="+url.QueryEscape(d.gridID)+"&meta_only=1&fields=grid", d.dev, nil)
	if status != 200 {
		t.Fatalf("description: %d %s", status, raw)
	}
	var meta struct {
		Dimensions []struct{ ID string } `json:"dimensions"`
		Metrics    []struct {
			ID, AggRule string
		} `json:"metrics"`
	}
	_ = json.Unmarshal(raw, &meta)
	pos := -1
	for i, dim := range meta.Dimensions {
		if dim.ID == d.geoDim {
			pos = i
		}
	}
	if pos < 0 {
		t.Fatalf("Geography is not a dimension of the grid")
	}

	for _, c := range []struct {
		persona, region string
		countries       []string
	}{{d.dev, "AMER", []string{"US", "CA"}}, {d.dev, "EMEA", []string{"UK", "DE"}}, {d.ro, "EMEA", []string{"UK", "DE"}}} {
		plain, added := read(c.persona, c.region, false), read(c.persona, c.region, true)
		got := added.Collapsed[d.geoDim]
		if got.Code != c.region || len(got.MetricIDs) == 0 {
			t.Fatalf("%s at %s: collapsed %+v, want metrics added up at %s", c.persona, c.region, added.Collapsed, c.region)
		}
		summed := map[string]bool{}
		for _, id := range got.MetricIDs {
			summed[id] = true
		}
		want := map[string]float64{}
		for key, v := range plain.Cells {
			parts := strings.Split(key, ":")
			if !summed[parts[0]] {
				continue
			}
			if slices.Contains(c.countries, parts[pos+1]) {
				parts[pos+1] = c.region
				want[strings.Join(parts, ":")] += v
			} else if parts[pos+1] != c.region {
				want[key] = v
			}
		}
		for key, v := range added.Cells {
			if !summed[strings.Split(key, ":")[0]] {
				continue
			}
			if w, ok := want[key]; !ok || math.Abs(w-v) > 1e-6*math.Max(1, math.Abs(w)) {
				t.Errorf("%s at %s: %s = %v, the countries' cells add up to %v (present %v)", c.persona, c.region, key, v, w, ok)
			}
			delete(want, key)
		}
		for key, w := range want {
			t.Errorf("%s at %s: %s missing from the added-up read (the countries add up to %v)", c.persona, c.region, key, w)
		}
		// Other metrics: as before, apart from cells under the region of a
		// metric worked out at the aggregate.
		for key, v := range plain.Cells {
			id := strings.Split(key, ":")[0]
			if summed[id] {
				continue
			}
			if nv, ok := added.Cells[key]; ok && nv != v {
				t.Errorf("%s at %s: %s changed from %v to %v", c.persona, c.region, key, v, nv)
			} else if !ok && !slices.Contains(c.countries, strings.Split(key, ":")[pos+1]) {
				t.Errorf("%s at %s: %s (not under the region) left out", c.persona, c.region, key)
			}
		}
		if !slices.Equal(plain.Withheld, added.Withheld) {
			t.Errorf("%s at %s: withheld %v, was %v", c.persona, c.region, added.Withheld, plain.Withheld)
		}
	}
}

// TestGridReadCollapseAtTheRootAddsUpInSQL: collapsing Geography at its root
// (an unpinned read: nothing hidden, the root pins nothing) adds the
// calculated sums up in SQL (collapseInSQL, LoadCalcSumsAt) instead of
// reading every leaf: each is the sum of the countries' cells the plain read
// sends, at WORLD, and no cell under it is sent (O010).
func TestGridReadCollapseAtTheRootAddsUpInSQL(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	read := func(collapse bool) (map[string]float64, map[string]collapsedDim) {
		t.Helper()
		scope, _ := json.Marshal(map[string]string{d.geoDim: "WORLD"})
		q := "/api/grid?revision_id=" + d.revID + "&grid_def_id=" + url.QueryEscape(d.gridID) + "&fields=cells&scope=" + url.QueryEscape(string(scope))
		if collapse {
			q += "&collapse=" + url.QueryEscape(d.geoDim)
		}
		status, raw := d.req("GET", q, d.dev, nil)
		if status != 200 {
			t.Fatalf("grid %s: %d %s", q, status, raw)
		}
		var a struct {
			Cells     map[string]float64      `json:"cells"`
			Collapsed map[string]collapsedDim `json:"collapsed"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			t.Fatal(err)
		}
		return a.Cells, a.Collapsed
	}
	status, raw := d.req("GET", "/api/grid?revision_id="+d.revID+"&grid_def_id="+url.QueryEscape(d.gridID)+"&meta_only=1&fields=grid", d.dev, nil)
	if status != 200 {
		t.Fatalf("description: %d %s", status, raw)
	}
	var meta struct {
		Dimensions []struct{ ID string } `json:"dimensions"`
		Metrics    []struct {
			ID      string `json:"id"`
			IsInput bool   `json:"is_input"`
		} `json:"metrics"`
	}
	_ = json.Unmarshal(raw, &meta)
	pos := -1
	for i, dim := range meta.Dimensions {
		if dim.ID == d.geoDim {
			pos = i
		}
	}
	calc := map[string]bool{}
	for _, m := range meta.Metrics {
		if !m.IsInput {
			calc[m.ID] = true
		}
	}
	plain, _ := read(false)
	added, collapsed := read(true)
	got := collapsed[d.geoDim]
	summed, calcSummed := map[string]bool{}, 0
	for _, id := range got.MetricIDs {
		summed[id] = true
		if calc[id] {
			calcSummed++
		}
	}
	if got.Code != "WORLD" || calcSummed == 0 {
		t.Fatalf("collapsed %+v, want calculated metrics added up at WORLD", collapsed)
	}
	countries := []string{"US", "CA", "UK", "DE"}
	want := map[string]float64{}
	for key, v := range plain {
		parts := strings.Split(key, ":")
		if summed[parts[0]] && slices.Contains(countries, parts[pos+1]) {
			parts[pos+1] = "WORLD"
			want[strings.Join(parts, ":")] += v
		}
	}
	for key, v := range added {
		parts := strings.Split(key, ":")
		if !summed[parts[0]] {
			continue
		}
		if parts[pos+1] != "WORLD" {
			t.Errorf("%s: a cell under WORLD in the added-up read", key)
			continue
		}
		if w, ok := want[key]; !ok || math.Abs(w-v) > 1e-6*math.Max(1, math.Abs(w)) {
			t.Errorf("%s = %v, the countries' cells add up to %v (present %v)", key, v, w, ok)
		}
		delete(want, key)
	}
	for key, w := range want {
		t.Errorf("%s missing from the added-up read (the countries add up to %v)", key, w)
	}
}
