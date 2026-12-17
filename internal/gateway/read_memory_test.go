package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// TestReadMemorySeesEveryChange: a dashboard's reads keep the model's
// definitions and members in the gateway's memory (internal/readmem), and a
// change made anywhere — another gateway, a script, the database itself — is
// in the next read: a member renamed, a member's property edited, a metric's
// label and a dimension's label changed, a member added. The reads are full
// reads (no tag), each after the memory was filled by the one before.
func TestReadMemorySeesEveryChange(t *testing.T) {
	d := setupSalesDemo(t)
	ctx := context.Background()
	type member struct {
		Code       string          `json:"code"`
		Label      string          `json:"label"`
		Properties json.RawMessage `json:"properties"`
	}
	type grid struct {
		Dimensions []struct {
			ID      string   `json:"id"`
			Label   string   `json:"label"`
			Members []member `json:"members"`
		} `json:"dimensions"`
		Metrics []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"metrics"`
	}
	read := func() grid {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", d.srv.URL+"/api/grid?revision_id="+d.revID+"&grid_def_id="+d.gridID, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-User", d.dev)
		req.Header.Set("X-App-Id", d.appID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("grid read: %d %s", resp.StatusCode, body)
		}
		var g grid
		if err := json.Unmarshal(body, &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	memberOf := func(g grid, dimID, code string) (member, bool) {
		for _, dim := range g.Dimensions {
			if dim.ID != dimID {
				continue
			}
			for _, m := range dim.Members {
				if m.Code == code {
					return m, true
				}
			}
		}
		return member{}, false
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	read()
	read() // the memory is filled

	exec(`UPDATE model.dimension_member SET label = 'United Kingdom (renamed)' WHERE dimension_id = $1::uuid AND code = 'UK'`, d.geoDim)
	if m, ok := memberOf(read(), d.geoDim, "UK"); !ok || m.Label != "United Kingdom (renamed)" {
		t.Fatalf("a renamed member reads %+v", m)
	}

	exec(`UPDATE model.dimension_member SET properties = coalesce(properties, '{}'::jsonb) || '{"note": "edited"}' WHERE dimension_id = $1::uuid AND code = 'US'`, d.geoDim)
	if m, ok := memberOf(read(), d.geoDim, "US"); !ok || !json.Valid(m.Properties) || !containsJSON(m.Properties, "note", "edited") {
		t.Fatalf("a member's edited property reads %s", m.Properties)
	}

	exec(`UPDATE model.metric_def SET label = 'Revenue (relabelled)' WHERE id = $1::uuid`, d.metric["revenue"])
	g := read()
	found := false
	for _, m := range g.Metrics {
		if m.ID == d.metric["revenue"] {
			found = m.Label == "Revenue (relabelled)"
		}
	}
	if !found {
		t.Fatalf("a relabelled metric reads %+v", g.Metrics)
	}

	exec(`UPDATE model.dimension_def SET label = 'Market' WHERE id = $1::uuid`, d.geoDim)
	label := ""
	for _, dim := range read().Dimensions {
		if dim.ID == d.geoDim {
			label = dim.Label
		}
	}
	if label != "Market" {
		t.Fatalf("a relabelled dimension reads %q", label)
	}

	exec(`INSERT INTO model.dimension_member (dimension_id, code, label, sort_order) VALUES ($1::uuid, 'FR', 'France', 99)`, d.geoDim)
	if _, ok := memberOf(read(), d.geoDim, "FR"); !ok {
		t.Fatal("an added member is not in the next read")
	}

	// A grid with no dimensions answers a list, as before the memory.
	var bare string
	if err := d.pool.QueryRow(ctx, `INSERT INTO model.grid_def (model_id, name, revision_id) VALUES ($1::uuid, 'Notes', $2::uuid) RETURNING id::text`,
		d.modelID, d.revID).Scan(&bare); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", d.srv.URL+"/api/grid?revision_id="+d.revID+"&grid_def_id="+bare, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Dev-User", d.dev)
	req.Header.Set("X-App-Id", d.appID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["dimensions"]) != "[]" {
		t.Fatalf("a grid with no dimensions answers dimensions %s, want []", raw["dimensions"])
	}
}

// containsJSON reports whether raw is an object holding key: value.
func containsJSON(raw json.RawMessage, key, value string) bool {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	return m[key] == value
}
