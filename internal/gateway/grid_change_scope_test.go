package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/calculation"
)

// TestGridPollFollowsTheMembersItReads: the owner's fifty product managers
// (2026-12-15). Three dashboards read the same grid: one pinned to the UK,
// one to the US, one unpinned. A planner's typed cell in the UK answers the
// UK and unpinned polls in full and the US poll 304, since nothing it reads
// changed; a cell in the US then answers the US poll in full. A pending
// recalculation asked for by a UK cell is reported to the UK and unpinned
// reads, not the US one; one asked for the whole revision is reported to
// all three; and none once it lands.
func TestGridPollFollowsTheMembersItReads(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	d.awaitCalc("margin", map[string]string{}, 760_000)

	path := func(geo string) string {
		p := "/api/grid?revision_id=" + d.revID + "&grid_def_id=" + d.gridID
		if geo != "" {
			scope, _ := json.Marshal(map[string]string{d.geoDim: geo, d.prodDim: "LAPTOP", d.periodDim: "Q1"})
			p += "&scope=" + url.QueryEscape(string(scope))
		}
		return p
	}
	type answer struct {
		status  int
		tag     string
		pending bool
	}
	get := func(p, tag string) answer {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), "GET", d.srv.URL+p, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-User", d.dev)
		req.Header.Set("X-App-Id", d.appID)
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
			t.Fatalf("GET %s: %d %s", p, resp.StatusCode, body)
		}
		var g struct {
			RecalcPending bool `json:"recalc_pending"`
		}
		if resp.StatusCode == http.StatusOK {
			_ = json.Unmarshal(body, &g)
		}
		return answer{resp.StatusCode, resp.Header.Get("ETag"), g.RecalcPending}
	}
	uk, us, all := get(path("UK"), ""), get(path("US"), ""), get(path(""), "")
	for name, a := range map[string]answer{"UK": uk, "US": us, "all": all} {
		if a.status != http.StatusOK || a.tag == "" {
			t.Fatalf("%s: first read %d, tag %q", name, a.status, a.tag)
		}
		if again := get(path(map[string]string{"UK": "UK", "US": "US", "all": ""}[name]), a.tag); again.status != http.StatusNotModified {
			t.Fatalf("%s: an unchanged poll answered %d, want 304", name, again.status)
		}
	}

	// A typed cell in the UK (recalculated before the write answers).
	if st, raw := d.writeCell(d.dev, "revenue", "UK", "LAPTOP", "Q1", 950_000); st != http.StatusOK {
		t.Fatalf("write: %d %s", st, raw)
	}
	if a := get(path("US"), us.tag); a.status != http.StatusNotModified {
		t.Fatalf("the US poll after a UK cell answered %d, want 304: nothing it reads changed", a.status)
	} else if a.tag == "" || a.tag == us.tag {
		t.Fatalf("the US poll's 304 named tag %q after %q, want a newer one", a.tag, us.tag)
	} else {
		us = a
	}
	if a := get(path("UK"), uk.tag); a.status != http.StatusOK {
		t.Fatalf("the UK poll after a UK cell answered %d, want the answer", a.status)
	} else {
		uk = a
	}
	if a := get(path(""), all.tag); a.status != http.StatusOK {
		t.Fatalf("the unpinned poll after a UK cell answered %d, want the answer", a.status)
	} else {
		all = a
	}

	// A typed cell in the US reaches the US poll.
	if st, raw := d.writeCell(d.dev, "revenue", "US", "LAPTOP", "Q1", 120_000); st != http.StatusOK {
		t.Fatalf("write: %d %s", st, raw)
	}
	if a := get(path("US"), us.tag); a.status != http.StatusOK {
		t.Fatalf("the US poll after a US cell answered %d, want the answer", a.status)
	}

	// Pending recalculations.
	ctx := context.Background()
	ukCell := pendingScopeOf([]preparedCell{{metricID: d.metric["revenue"],
		dimMembers: `{"` + d.geoDim + `":"UK","` + d.prodDim + `":"LAPTOP","` + d.periodDim + `":"Q1"}`}})
	seq, err := calculation.RequestRecalcScoped(ctx, d.pool, d.revID, ukCell)
	if err != nil {
		t.Fatal(err)
	}
	if !get(path("UK"), "").pending || !get(path(""), "").pending {
		t.Fatal("a pending pass asked for by a UK cell is not reported to the UK and unpinned reads")
	}
	if a := get(path("US"), ""); a.pending {
		t.Fatal("a pending pass asked for by a UK cell is reported to the US read")
	} else if a.tag == "" {
		t.Fatal("the US read, not recalculating, took no tag")
	}
	// A recalculating answer takes the recalculating tag: a poll sending it
	// back is answered 304 while still recalculating and unchanged.
	recalculating := get(path("UK"), "")
	if !strings.HasSuffix(recalculating.tag, `~p"`) {
		t.Fatalf("a recalculating answer took tag %q, want the recalculating tag", recalculating.tag)
	}
	if a := get(path("UK"), recalculating.tag); a.status != http.StatusNotModified || !strings.HasSuffix(a.tag, `~p"`) {
		t.Fatalf("a poll still recalculating, nothing written, answered %d with tag %q, want 304 with the recalculating tag", a.status, a.tag)
	}
	whole, err := calculation.RequestRecalcScoped(ctx, d.pool, d.revID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !get(path("US"), "").pending {
		t.Fatal("a pending pass of the whole revision is not reported to the US read")
	}
	if err := calculation.RecalcFinished(ctx, d.pool, d.revID, max(seq, whole)); err != nil {
		t.Fatal(err)
	}
	if a := get(path("UK"), recalculating.tag); a.status != http.StatusOK || a.pending {
		t.Fatalf("the recalculating poll after the pass landed answered %d (recalculating %v), want the answer, landed", a.status, a.pending)
	}
	for _, geo := range []string{"UK", "US", ""} {
		if get(path(geo), "").pending {
			t.Fatalf("read %q still recalculating after the passes landed", geo)
		}
	}
	var left int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM runtime.recalc_request WHERE revision_id = $1::uuid`, d.revID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("pending requests left after they landed: %d (%v)", left, err)
	}

	// A pass's published plan: the UK margin. A poll of the UK read, its
	// values unchanged, is answered in full to show it recalculating; the US
	// one stays 304.
	uk, us = get(path("UK"), ""), get(path("US"), "")
	seq, err = calculation.RequestRecalcScoped(ctx, d.pool, d.revID, ukCell)
	if err != nil {
		t.Fatal(err)
	}
	plan := `[{"m":"` + d.metric["margin"] + `","b":{"` + d.geoDim + `":["UK"],"` + d.prodDim + `":["LAPTOP"]}}]`
	if err := calculation.NarrowRecalcPlanned(ctx, d.pool, d.revID, seq, []byte(plan)); err != nil {
		t.Fatal(err)
	}
	if a := get(path("US"), us.tag); a.status != http.StatusNotModified {
		t.Fatalf("the US poll with a pass planned in the UK answered %d, want 304", a.status)
	}
	planned := get(path("UK"), uk.tag)
	if planned.status != http.StatusOK || !planned.pending {
		t.Fatalf("the UK poll with a pass planned in the UK answered %d (recalculating %v), want the answer, recalculating", planned.status, planned.pending)
	}
	// While the pass writes nothing the UK read shows, its polls are 304.
	if a := get(path("UK"), planned.tag); a.status != http.StatusNotModified {
		t.Fatalf("the UK poll recalculating, nothing written, answered %d, want 304", a.status)
	}
	// A value the UK read shows, written meanwhile: answered in full.
	if st, raw := d.writeCell(d.dev, "revenue", "UK", "LAPTOP", "Q1", 77_000); st != http.StatusOK {
		t.Fatalf("write: %d %s", st, raw)
	}
	if a := get(path("UK"), planned.tag); a.status != http.StatusOK {
		t.Fatalf("the UK poll recalculating after a UK cell was written answered %d, want the answer", a.status)
	}
	if err := calculation.RecalcFinished(ctx, d.pool, d.revID, seq); err != nil {
		t.Fatal(err)
	}
}

// TestModelDescriptionPollFollowsItsDimension: the model's description read
// in parts (fields=outline and fields=members). A member added to product
// answers the product members' poll in full, and the outline's and the
// region members' 304; a typed cell answers every part 304 — a description
// carries no value.
func TestModelDescriptionPollFollowsItsDimension(t *testing.T) {
	d := setupSalesDemo(t)
	d.seedFacts()
	d.awaitCalc("margin", map[string]string{}, 760_000)
	get := func(path, tag string) (int, string, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), "GET", d.srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-User", d.dev)
		req.Header.Set("X-App-Id", d.appID)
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
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, body)
		}
		return resp.StatusCode, resp.Header.Get("ETag"), body
	}
	base := "/api/grid?revision_id=" + d.revID + "&meta_only=1"
	outline, geo, prod := base+"&fields=outline", base+"&fields=members&dimension_id="+d.geoDim, base+"&fields=members&dimension_id="+d.prodDim
	tags := map[string]string{}
	for _, p := range []string{outline, geo, prod} {
		st, tag, body := get(p, "")
		if st != http.StatusOK || tag == "" {
			t.Fatalf("%s: %d, tag %q", p, st, tag)
		}
		var g struct {
			AllDimensions []struct {
				ID      string            `json:"id"`
				Members []json.RawMessage `json:"members"`
			} `json:"all_dimensions"`
		}
		if err := json.Unmarshal(body, &g); err != nil {
			t.Fatal(err)
		}
		switch p {
		case outline:
			for _, dim := range g.AllDimensions {
				if len(dim.Members) != 0 {
					t.Fatalf("the outline carries members of %s", dim.ID)
				}
			}
		default:
			if len(g.AllDimensions) != 1 || len(g.AllDimensions[0].Members) == 0 {
				t.Fatalf("%s: %d dimensions, want one with its members", p, len(g.AllDimensions))
			}
		}
		tags[p] = tag
	}
	poll := func(label string, want map[string]int) {
		t.Helper()
		for p, code := range want {
			st, tag, _ := get(p, tags[p])
			if st != code {
				t.Fatalf("%s: %s answered %d, want %d", label, p, st, code)
			}
			tags[p] = tag
		}
	}
	if st, raw := d.writeCell(d.dev, "revenue", "UK", "LAPTOP", "Q1", 950_000); st != http.StatusOK {
		t.Fatalf("write: %d %s", st, raw)
	}
	poll("a typed cell", map[string]int{outline: http.StatusNotModified, geo: http.StatusNotModified, prod: http.StatusNotModified})
	d.call("POST", "/api/developer/dimensions/"+d.prodDim+"/members", d.dev, map[string]any{"code": "TABLET", "label": "Tablet"})
	poll("a product added", map[string]int{outline: http.StatusNotModified, geo: http.StatusNotModified, prod: http.StatusOK})
}
