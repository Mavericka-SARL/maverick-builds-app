package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
)

// TestRecordsDeletedTogether: POST /api/records/delete checks its records
// as one delete. A record named only by records of the same request, or by
// records their cascades take, is not refused for it and goes after them;
// one named by a record left behind is still refused, and so are records
// naming each other round under "block" rules. Checked one by one, ticking
// every activity of a list was refused because activities name each other
// as predecessors (2026-12-12).
func TestRecordsDeletedTogether(t *testing.T) {
	d := setupSalesDemo(t)
	dim := func(name string) string {
		return idOf(d.call("POST", "/api/developer/dimensions", d.dev, map[string]any{"name": name, "revision_id": d.revID}))
	}
	prjDim, tskDim := dim("dt_project"), dim("dt_task")
	table := func(body map[string]any) string {
		body["edit_access"] = "everyone"
		return idOf(d.call("POST", "/api/forms", d.dev, body))
	}
	projects := table(map[string]any{"name": "dt_projects", "label": "Projects", "keeps_dimension_id": prjDim, "member_label_field": "name",
		"fields": []map[string]any{
			{"name": "code", "label": "Code", "type": "text", "code": true, "core": true},
			{"name": "name", "label": "Name", "type": "text", "required": true},
		}})
	tasks := table(map[string]any{"name": "dt_tasks", "label": "Tasks", "keeps_dimension_id": tskDim, "member_label_field": "name",
		"fields": []map[string]any{
			{"name": "code", "label": "Code", "type": "text", "code": true, "core": true},
			{"name": "name", "label": "Name", "type": "text", "required": true},
			{"name": "project", "label": "Project", "type": "dimension", "dimension_id": prjDim, "on_delete": "cascade"},
			{"name": "predecessor", "label": "Predecessor", "type": "dimension", "dimension_id": tskDim},
			{"name": "follows", "label": "Follows", "type": "dimension", "dimension_id": tskDim, "on_delete": "clear"},
		}})
	notes := table(map[string]any{"name": "dt_notes", "label": "Notes",
		"fields": []map[string]any{
			{"name": "text", "label": "Text", "type": "text", "required": true},
			{"name": "task", "label": "Task", "type": "dimension", "dimension_id": tskDim},
		}})
	id := map[string]string{}
	add := func(formID, key string, data map[string]any) {
		t.Helper()
		id[key] = idOf(d.call("POST", "/api/forms/"+formID+"/records", d.dev, map[string]any{"data": data}))
	}
	add(projects, "P1", map[string]any{"code": "P1", "name": "Project one"})
	add(projects, "P2", map[string]any{"code": "P2", "name": "Project two"})
	task := func(code, project, pred, follows string) {
		data := map[string]any{"code": code, "name": "Task " + code, "project": project}
		if pred != "" {
			data["predecessor"] = pred
		}
		if follows != "" {
			data["follows"] = follows
		}
		add(tasks, code, data)
	}
	task("T1", "P1", "", "")
	task("T2", "P1", "T1", "")
	task("T3", "P1", "T2", "")
	task("T4", "P2", "T1", "") // T1 is also named from the other project
	add(notes, "N1", map[string]any{"text": "about T3", "task": "T3"})
	add(notes, "N2", map[string]any{"text": "about T4", "task": "T4"})

	bulk := func(dry bool, keys ...string) (int, map[string]any) {
		t.Helper()
		ids := make([]string, len(keys))
		for i, k := range keys {
			ids[i] = id[k]
		}
		st, raw := d.req("POST", "/api/records/delete", d.dev, map[string]any{"ids": ids, "dry_run": dry})
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return st, out
	}
	exists := func(formID, key string) bool {
		t.Helper()
		var n int
		if err := d.pool.QueryRow(t.Context(), `SELECT count(*) FROM runtime.form_record WHERE id=$1::uuid`, id[key]).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	refusedFor := func(out map[string]any) map[string]string {
		got := map[string]string{}
		list, _ := out["refusals"].([]any)
		for _, r := range list {
			m, _ := r.(map[string]any)
			for k, v := range id {
				if v == m["id"] {
					got[k], _ = m["error"].(string)
				}
			}
		}
		return got
	}

	// A record named by a record left behind is refused, and nothing goes.
	st, out := bulk(true, "T1", "T2", "T3")
	if st != http.StatusConflict {
		t.Fatalf("T1-T3 with T4 and N1 left: %d %v", st, out)
	}
	if r := refusedFor(out); len(r) != 2 || !strings.Contains(r["T1"], "1 record of Tasks") || !strings.Contains(r["T3"], "1 record of Notes") {
		t.Fatalf("T1 (named by T4) and T3 (named by N1) refused, T2 not: %v", r)
	}

	// Named only within the request: given out of order, deleted in order.
	if st, out := bulk(true, "T2", "T3", "N1"); st != http.StatusOK || out["deleted"] != float64(3) {
		t.Fatalf("dry run T2, T3, N1: %d %v", st, out)
	}
	if st, out := bulk(false, "T2", "T3", "N1"); st != http.StatusOK || out["deleted"] != float64(3) {
		t.Fatalf("T2, T3, N1: %d %v", st, out)
	}
	for _, k := range []string{"T2", "T3", "N1"} {
		if exists(tasks, k) {
			t.Fatalf("%s is still there", k)
		}
	}
	if !exists(tasks, "T1") {
		t.Fatal("T1 was not asked for and is gone")
	}

	// T1 is named by T4, which P2's cascade takes; P2's cascade is blocked
	// by N2, also in the request: N2, then P2 (with T4), then T1.
	if st, out := bulk(true, "T1", "P2", "N2"); st != http.StatusOK || out["deleted"] != float64(4) {
		t.Fatalf("dry run T1, P2, N2 (T4 with P2): %d %v", st, out)
	}
	if st, out := bulk(false, "T1", "P2", "N2"); st != http.StatusOK || out["deleted"] != float64(4) {
		t.Fatalf("T1, P2, N2: %d %v", st, out)
	}
	for _, k := range []string{"T1", "P2", "T4", "N2"} {
		if exists(tasks, k) {
			t.Fatalf("%s is still there", k)
		}
	}

	// Naming each other round under "block" rules: no order deletes them.
	task("T5", "P1", "", "")
	task("T6", "P1", "T5", "")
	d.call("PUT", "/api/records/"+id["T5"], d.dev, map[string]any{"data": map[string]any{"code": "T5", "name": "Task T5", "project": "P1", "predecessor": "T6"}})
	st, out = bulk(true, "T5", "T6")
	if st != http.StatusConflict {
		t.Fatalf("T5 and T6 naming each other: %d %v", st, out)
	}
	if r := refusedFor(out); len(r) != 2 || !strings.Contains(r["T5"], "name it in turn") {
		t.Fatalf("both refused as a ring: %v", r)
	}

	// Round under "clear" rules only: one goes first and empties the other.
	task("T7", "P1", "", "")
	task("T8", "P1", "", "T7")
	d.call("PUT", "/api/records/"+id["T7"], d.dev, map[string]any{"data": map[string]any{"code": "T7", "name": "Task T7", "project": "P1", "follows": "T8"}})
	if st, out := bulk(false, "T7", "T8"); st != http.StatusOK || out["deleted"] != float64(2) {
		t.Fatalf("T7 and T8 following each other: %d %v", st, out)
	}

	// One by one, as before: a named record is refused.
	if st, raw := d.req("DELETE", "/api/records/"+id["T5"], d.dev, nil); st != http.StatusConflict {
		t.Fatalf("T5 alone, named by T6: %d %s", st, raw)
	}

	// All or nothing: a delete that fails after the checks — the database
	// refusing N4, a stand-in for a record changed meanwhile or a lost
	// connection — leaves N3, deleted before it in the same request, where
	// it was. Each record used to be deleted on its own (2026-12-13).
	add(notes, "N3", map[string]any{"text": "kept with N4"})
	add(notes, "N4", map[string]any{"text": "refused by the database"})
	if _, err := d.pool.Exec(t.Context(), `
		CREATE FUNCTION refuse_n4() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF OLD.id = '`+id["N4"]+`'::uuid THEN RAISE EXCEPTION 'refused'; END IF; RETURN OLD; END $$;
		CREATE TRIGGER refuse_n4 BEFORE DELETE ON runtime.form_record FOR EACH ROW EXECUTE FUNCTION refuse_n4();`); err != nil {
		t.Fatal(err)
	}
	if st, out := bulk(false, "N3", "N4"); st == http.StatusOK {
		t.Fatalf("N3 and N4 with N4 refused by the database: %d %v", st, out)
	}
	if !exists(notes, "N3") || !exists(notes, "N4") {
		t.Fatalf("a failed request deleted N3 (%v) or N4 (%v); want both kept", !exists(notes, "N3"), !exists(notes, "N4"))
	}
	var audited int
	if err := d.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit.audit_event WHERE resource_id = $1 AND event_type = 'form_record.deleted'`, id["N3"]).Scan(&audited); err == nil && audited != 0 {
		t.Errorf("N3's delete was audited %d time(s), though nothing was deleted", audited)
	}
}

// TestOrderDeletes: each record after the records naming it under a
// "block" rule, after those it would empty where it can, and a ring of
// "block" rules left over.
func TestOrderDeletes(t *testing.T) {
	item := func(id string) deleteItem { return deleteItem{rec: &crudapp.FormRecord{ID: id}} }
	ids := func(items []deleteItem) string {
		var s []string
		for _, it := range items {
			s = append(s, it.rec.ID)
		}
		return strings.Join(s, ",")
	}
	items := []deleteItem{item("a"), item("b"), item("c"), item("d")}
	order, ring := orderDeletes(items, map[string][]string{"a": {"b"}, "b": {"c"}}, map[string][]string{"d": {"a"}})
	if ids(order) != "c,b,a,d" || len(ring) != 0 {
		t.Fatalf("chain: %s, ring %s", ids(order), ids(ring))
	}
	order, ring = orderDeletes(items[:2], nil, map[string][]string{"a": {"b"}, "b": {"a"}})
	if len(order) != 2 || len(ring) != 0 {
		t.Fatalf("clear ring: %s, ring %s", ids(order), ids(ring))
	}
	order, ring = orderDeletes(items, map[string][]string{"a": {"b"}, "b": {"a"}}, nil)
	if ids(order) != "c,d" || ids(ring) != "a,b" {
		t.Fatalf("block ring: %s, ring %s", ids(order), ids(ring))
	}
}
