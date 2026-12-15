package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// TestRecordsPollFollowsItsTable: a records widget's read carries a tag; its
// poll is answered 304 while its table is as it was — a record saved in
// another table, or a member added to a dimension its fields do not name,
// changes nothing it shows — with the tag of the database's snapshot then; a record saved in
// its table answers it in full, the record in it.
func TestRecordsPollFollowsItsTable(t *testing.T) {
	d := setupSalesDemo(t)
	ctx := context.Background()

	fields := []map[string]any{
		{"name": "region", "label": "Region", "type": "dimension", "required": true, "dimension_id": d.geoDim},
		{"name": "amount", "label": "Amount", "type": "number", "required": true},
	}
	deals := idOf(d.call("POST", "/api/forms", d.dev, map[string]any{"name": "deal", "label": "Deal", "fields": fields}))
	notes := idOf(d.call("POST", "/api/forms", d.dev, map[string]any{"name": "note", "label": "Note",
		"fields": []map[string]any{{"name": "text", "label": "Text", "type": "text"}}}))
	d.call("POST", "/api/forms/"+deals+"/records", d.dev, map[string]any{"data": map[string]any{"region": "US", "amount": 100}})

	query, _ := json.Marshal(map[string]any{"limit": 50})
	type answer struct {
		status int
		tag    string
		total  int
	}
	read := func(tag string) answer {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "POST", d.srv.URL+"/api/forms/"+deals+"/records/query", bytes.NewReader(query))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-User", d.dev)
		req.Header.Set("X-App-Id", d.appID)
		req.Header.Set("Content-Type", "application/json")
		if tag != "" {
			req.Header.Set("If-None-Match", tag)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotModified {
			t.Fatalf("records query: %d %s", resp.StatusCode, body)
		}
		var page struct {
			Total int `json:"total"`
		}
		if resp.StatusCode == http.StatusOK {
			_ = json.Unmarshal(body, &page)
		}
		return answer{resp.StatusCode, resp.Header.Get("ETag"), page.Total}
	}

	first := read("")
	if first.status != http.StatusOK || first.tag == "" || first.total != 1 {
		t.Fatalf("first read: %+v, want one deal and a tag", first)
	}
	again := read(first.tag)
	if again.status != http.StatusNotModified || again.tag == "" {
		t.Fatalf("an unchanged poll: %+v, want 304 with a tag", again)
	}

	// A record of another table, and a member of a dimension the table does
	// not name: nothing it shows changed.
	d.call("POST", "/api/forms/"+notes+"/records", d.dev, map[string]any{"data": map[string]any{"text": "hello"}})
	d.call("POST", "/api/developer/dimensions/"+d.prodDim+"/members", d.dev, map[string]any{"code": "TABLET", "label": "Tablet"})
	if a := read(again.tag); a.status != http.StatusNotModified {
		t.Fatalf("after a note and a product: %d, want 304", a.status)
	} else {
		again = a
	}

	// A deal saved: the poll is answered in full, with it.
	d.call("POST", "/api/forms/"+deals+"/records", d.dev, map[string]any{"data": map[string]any{"region": "UK", "amount": 250}})
	if a := read(again.tag); a.status != http.StatusOK || a.total != 2 {
		t.Fatalf("after a deal: %+v, want the answer with two deals", a)
	}
}
