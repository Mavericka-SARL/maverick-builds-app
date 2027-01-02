package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mavericks-engine/mavericks/pkg/logger"
)

// Business context (stage 6, ROL-01, G6, G10, D27): a model's description,
// written by its business admins and developers, each save kept; a business
// role's description on its card; nobody else writes either; the
// administrator's text is what the Advisor reads, never overwritten.
// Requirements: CTX-02, ROL-01, ROL-02
func TestBusinessContext(t *testing.T) {
	d := setupSalesDemo(t)
	base := "/api/business-admin/models/" + d.modelID
	for i, persona := range []string{d.admin, d.dev} {
		desc := []string{"Plans unit sales by region and product.", "Plans unit sales by region and product.\n\nPrices are list prices."}[i]
		if status, raw := d.req("PUT", base+"/description", persona, map[string]any{"description": desc}); status != http.StatusOK {
			t.Fatalf("description as %s: %d %s", persona, status, raw)
		}
	}
	if status, _ := d.req("PUT", base+"/description", d.westRep, map[string]any{"description": "x"}); status != http.StatusForbidden {
		t.Errorf("a business user writes the model's description: %d, want 403", status)
	}
	if status, _ := d.req("PUT", base+"/description", d.admin, map[string]any{"description": strings.Repeat("x", 20001)}); status != http.StatusBadRequest {
		t.Errorf("a description too long: %d, want 400", status)
	}
	var history map[string]any
	_, raw := d.req("GET", base+"/description", d.admin, nil)
	_ = json.Unmarshal(raw, &history)
	if h := asList(history["history"]); len(h) != 2 || h[0].(map[string]any)["changed_by"] == "" ||
		history["description"] != "Plans unit sales by region and product.\n\nPrices are list prices." {
		t.Errorf("the description and its history: %v", history)
	}
	role := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "Demand Planner"})["id"].(string)
	if status, raw := d.req("PUT", "/api/business-admin/roles/"+role+"/description", d.admin,
		map[string]any{"description": "Keeps the forecast of their products realistic."}); status != http.StatusOK {
		t.Fatalf("role description: %d %s", status, raw)
	}
	if status, _ := d.req("PUT", "/api/business-admin/roles/"+role+"/description", d.westRep, map[string]any{"description": "x"}); status != http.StatusForbidden {
		t.Errorf("a business user writes a role's description: %d, want 403", status)
	}
	roles := d.call("GET", "/api/business-admin/roles", d.admin, nil)
	_ = roles
	var listed string
	_ = d.pool.QueryRow(context.Background(), `SELECT description FROM identity.business_role WHERE id = $1::uuid`, role).Scan(&listed)
	if listed != "Keeps the forecast of their products realistic." {
		t.Errorf("the role's description: %q", listed)
	}
}

// upload sends a document (multipart) as persona to path.
func (d *salesDemo) upload(path, persona, filename, content string, fields map[string]string) (int, map[string]any) {
	d.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", filename)
	_, _ = fw.Write([]byte(content))
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	_ = mw.Close()
	req, _ := http.NewRequestWithContext(context.Background(), "POST", d.srv.URL+path, &buf)
	req.Header.Set("X-Dev-User", persona)
	req.Header.Set("X-App-Id", d.appID)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// Internal documents (CTX-02, D26, D27) and what the Advisor reads for one
// person (CTX-01, ROL-01 to ROL-03): the model's structure read live, without
// what their access rules hide or the dashboards they cannot open; their own
// roles' descriptions; the documents of the model they may read (everyone,
// or the roles and people a document names), at the version in effect.
// Requirements: CTX-01, CTX-02, CTX-04
func TestAdvisorKnowledge(t *testing.T) {
	d := setupSalesDemo(t)
	ctx := context.Background()
	svc := NewServices(ServicesConfig{})
	_ = NewHandlerWithDeps(logger.New("test"), d.pool, nil, Deps{Services: svc})
	h := svc.h
	docs := "/api/business-admin/documents?model_id=" + d.modelID
	role := d.call("POST", "/api/business-admin/roles", d.admin, map[string]any{"name": "West planners"})["id"].(string)
	d.call("POST", "/api/business-admin/roles/"+role+"/members", d.admin, map[string]any{"user_id": d.westRepID})
	d.call("PUT", "/api/business-admin/roles/"+role+"/description", d.admin, map[string]any{"description": "Plan the West region's quota."})

	// Documents: one for everyone, one for West planners, one for East's rep alone.
	status, out := d.upload("/api/business-admin/documents", d.admin, "pricing.md", "# Pricing policy\nList prices change on 1 April.",
		map[string]string{"title": "Pricing policy", "model_ids": d.modelID, "model_id": d.modelID})
	if status != http.StatusOK || len(asList(out["documents"])) != 1 {
		t.Fatalf("upload: %d %v", status, out)
	}
	_, _ = d.upload("/api/business-admin/documents", d.admin, "west.txt", "West quota method: last year plus 5 percent.",
		map[string]string{"title": "West handbook", "model_ids": d.modelID, "role_ids": role, "model_id": d.modelID})
	_, out = d.upload("/api/business-admin/documents", d.admin, "east.txt", "East quota method: the territory plan.",
		map[string]string{"title": "East memo", "user_ids": d.eastRepID})
	others := asList(out["others"])
	if len(asList(out["documents"])) != 2 || len(others) != 0 {
		// Uploaded without model_id: the whole workspace's list.
		if len(asList(out["documents"])) != 3 {
			t.Fatalf("after three uploads: %v", out)
		}
	}
	listed := d.call("GET", docs, d.admin, nil)
	if len(asList(listed["documents"])) != 2 || len(asList(listed["others"])) != 1 {
		t.Fatalf("the model's documents and the others: %v", listed)
	}
	east := asList(listed["others"])[0].(map[string]any)["id"].(string)
	// A document of the workspace linked to this model, without a second copy.
	d.call("PATCH", "/api/business-admin/documents/"+east+"?model_id="+d.modelID, d.admin, map[string]any{"model_ids": []string{d.modelID}})
	var westDoc string
	for _, x := range asList(d.call("GET", docs, d.admin, nil)["documents"]) {
		if x.(map[string]any)["title"] == "West handbook" {
			westDoc = x.(map[string]any)["id"].(string)
		}
	}
	if status, _ := d.upload("/api/business-admin/documents", d.westRep, "x.txt", "x", map[string]string{"model_ids": d.modelID}); status != http.StatusForbidden {
		t.Errorf("a business user uploads: %d, want 403", status)
	}
	if status, _ := d.upload("/api/business-admin/documents", d.admin, "x.exe", "x", nil); status != http.StatusBadRequest {
		t.Errorf("an unreadable file: %d, want 400", status)
	}
	for field, bad := range map[string]string{"model_ids": "00000000-0000-0000-0000-000000000001", "user_ids": "00000000-0000-0000-0000-000000000002"} {
		if status, _ := d.upload("/api/business-admin/documents", d.admin, "x.txt", "x", map[string]string{field: bad}); status != http.StatusBadRequest {
			t.Errorf("%s of another workspace: %d, want 400", field, status)
		}
	}
	// A new version in effect next year: the one in effect stays the first.
	if status, out := d.upload("/api/business-admin/documents/"+westDoc+"/versions", d.admin, "west2.txt", "West quota method: last year plus 8 percent.",
		map[string]string{"effective_from": time.Now().AddDate(1, 0, 0).Format("2006-01-02")}); status != http.StatusOK {
		t.Fatalf("new version: %d %v", status, out)
	}

	// West's rep may not see the Americas, nor the target metric.
	d.setAccessRules(d.westRepID, member(d.geo["AMER"], "hidden"),
		map[string]string{"rule_type": "metric", "ref_id": d.metric["target"], "access": "hidden"})
	var usLabel, targetName string
	_ = d.pool.QueryRow(ctx, `SELECT label FROM model.dimension_member WHERE id = $1::uuid`, d.geo["US"]).Scan(&usLabel)
	_ = d.pool.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = $1::uuid`, d.metric["target"]).Scan(&targetName)
	read := func(userID string) advisorKnowledge {
		t.Helper()
		k, err := h.advisorKnowledgeFor(ctx, &actor{UserID: userID}, d.modelID)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	titles := func(k advisorKnowledge) string {
		var out []string
		for _, doc := range k.Documents {
			out = append(out, fmt.Sprintf("%s v%d", doc.Title, doc.Version))
		}
		return strings.Join(out, "; ")
	}
	k := read(d.westRepID)
	t.Logf("West's rep reads:\n%s", k.Context)
	if !strings.Contains(k.Context, "Metrics") || strings.Contains(k.Context, ", "+usLabel) || strings.Contains(k.Context, usLabel+",") {
		t.Errorf("West's rep's context (no %q):\n%s", usLabel, k.Context)
	}
	if strings.Contains(k.Context, targetName) {
		t.Errorf("West's rep reads a hidden metric %q", targetName)
	}
	if !strings.Contains(k.Context, "West planners: Plan the West region's quota.") {
		t.Errorf("West's rep's role description is missing")
	}
	if got := titles(k); got != "Pricing policy v1; West handbook v1" {
		t.Errorf("West's rep's documents: %s", got)
	}
	k = read(d.eastRepID)
	if strings.Contains(k.Context, "West planners") || !strings.Contains(k.Context, targetName) {
		t.Errorf("East's rep's context:\n%s", k.Context)
	}
	if got := titles(k); got != "East memo v1; Pricing policy v1" {
		t.Errorf("East's rep's documents: %s", got)
	}
	// The structure is read live: a metric added now is read at once.
	d.call("POST", "/api/developer/metrics", d.dev, map[string]any{"name": "returns", "is_input": true, "formula": "",
		"revision_id": d.revID, "agg_rule": "sum", "format": "number"})
	if k = read(d.eastRepID); !strings.Contains(k.Context, "returns") {
		t.Errorf("a new metric is not read live")
	}

	// A search finds what the person may read, in the version in effect.
	west, _ := h.searchAdvisorDocuments(ctx, &actor{UserID: d.westRepID}, d.modelID, "quota method", 5)
	if len(west) != 1 || west[0].Title != "West handbook" || !strings.Contains(west[0].Passage, "5 percent") {
		t.Errorf("West's rep searches: %+v", west)
	}
	eastHits, _ := h.searchAdvisorDocuments(ctx, &actor{UserID: d.eastRepID}, d.modelID, "quota method", 5)
	if len(eastHits) != 1 || eastHits[0].Title != "East memo" {
		t.Errorf("East's rep searches: %+v", eastHits)
	}
	// Many words, which no passage holds together, as the AI often asks: any
	// word finds a passage, and more of the words come first.
	many, _ := h.searchAdvisorDocuments(ctx, &actor{UserID: d.westRepID}, d.modelID, "West quota method prices April budget uplift", 5)
	if len(many) != 2 || many[0].Title != "West handbook" || many[1].Title != "Pricing policy" {
		t.Errorf("West's rep searches with many words: %+v", many)
	}
	if none, _ := h.searchAdvisorDocuments(ctx, &actor{UserID: d.westRepID}, d.modelID, "budget uplift", 5); len(none) != 0 {
		t.Errorf("words no document holds: %+v", none)
	}
	// The developer reads the documents' list; only a business admin changes it.
	if status, _ := d.req("GET", docs, d.dev, nil); status != http.StatusOK {
		t.Errorf("the developer lists documents: %d", status)
	}
	if status, _ := d.req("PATCH", "/api/business-admin/documents/"+east, d.dev, map[string]any{"title": "x"}); status != http.StatusForbidden {
		t.Errorf("the developer edits a document: %d, want 403", status)
	}
}
