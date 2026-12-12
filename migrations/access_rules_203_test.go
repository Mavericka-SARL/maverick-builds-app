package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	"github.com/mavericks-engine/mavericks/migrations"
)

// TestAccessRules203SameRows: 203 rewrites how identity.effective_access_rule
// finds the members a grouping member's rule reaches; every row must stay
// as 200 gave it. 200's view is created beside it under another name, and
// rules reaching through two groupings — by lineage and by member id (any
// case), hidden and read, a user's and a role's, a property spelled in
// another case or twice in one member, a member in a second revision, and an
// allow-list — must give the same rows, the same number of times.
func TestAccessRules203SameRows(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t, migrations.FS, ".")
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
	}
	// Foreign keys are not what this test is about.
	exec(`SET session_replication_role = replica`)

	src, err := fs.ReadFile(migrations.FS, "200_record_person_editors.sql")
	if err != nil {
		t.Fatal(err)
	}
	const head = "CREATE OR REPLACE VIEW identity.effective_access_rule AS"
	i := strings.Index(string(src), head)
	if i < 0 {
		t.Fatal("200 no longer creates the view")
	}
	exec(strings.Replace(string(src[i:]), head, "CREATE VIEW identity.effective_access_rule_200 AS", 1))
	// 203's own view under another name too: 207 replaced it and reaches
	// further on purpose (chains of groupings, allow-lists through
	// groupings), so the live view is no longer the one compared here.
	src, err = fs.ReadFile(migrations.FS, "203_access_rules_grouping_join.sql")
	if err != nil {
		t.Fatal(err)
	}
	if i = strings.Index(string(src), head); i < 0 {
		t.Fatal("203 no longer creates the view")
	}
	exec(strings.Replace(string(src[i:]), head, "CREATE VIEW identity.effective_access_rule_203 AS", 1))

	model, rev1, rev2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	dim := func(rev, name, source, property string) string {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO model.dimension_def (id, model_id, revision_id, name, dimension_type, source_dimension_id, source_property)
		      VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'standard', NULLIF($5, '')::uuid, NULLIF($6, ''))`, id, model, rev, name, source, property)
		return id
	}
	member := func(dimID, code, lineage, props string) string {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO model.dimension_member (id, dimension_id, code, label, lineage_id, properties)
		      VALUES ($1::uuid, $2::uuid, $3, $3, $4::uuid, $5::jsonb)`, id, dimID, code, lineage, props)
		return id
	}
	lin := map[string]string{}
	for _, c := range []string{"P1", "P2", "P3", "N", "S", "A1", "A2", "A3", "A4", "A5", "A6"} {
		lin[c] = uuid.NewString()
	}
	ids := map[string]string{}
	for _, rev := range []string{rev1, rev2} {
		act := dim(rev, "activity", "", "")
		proj := dim(rev, "project", act, "Project")
		region := dim(rev, "region", act, "region")
		for code, props := range map[string]string{
			"A1": `{"Project":"P1","region":"N"}`,
			"A2": `{"project":"P2","Region":"S"}`,
			"A3": `{"PROJECT":"P1","project":"P1","region":"S"}`,
			"A4": `{"Project":"P3"}`,
			"A5": `{"Project":"P2","region":"N"}`,
			"A6": `{}`,
		} {
			ids[rev+code] = member(act, code, lin[code], props)
		}
		for _, code := range []string{"P1", "P2", "P3"} {
			ids[rev+code] = member(proj, code, lin[code], `{}`)
		}
		for _, code := range []string{"N", "S"} {
			ids[rev+code] = member(region, code, lin[code], `{}`)
		}
	}
	u1, u2, u3, role := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	userRule := func(user, ref, access, lineage string) {
		t.Helper()
		exec(`INSERT INTO identity.user_access_rule (user_id, rule_type, ref_id, access, ref_lineage_id)
		      VALUES ($1::uuid, 'dimension_member', $2, $3, NULLIF($4, '')::uuid)`, user, ref, access, lineage)
	}
	userRule(u1, ids[rev1+"P1"], "read", lin["P1"])             // by lineage: both revisions
	userRule(u1, strings.ToUpper(ids[rev1+"P2"]), "hidden", "") // by member id, upper case: revision 1 only
	userRule(u1, ids[rev1+"P3"], "write", lin["P3"])            // write does not reach through
	userRule(u1, ids[rev2+"S"], "read", "")                     // the other grouping, revision 2
	userRule(u3, ids[rev1+"N"], "only", lin["N"])               // an allow-list on a grouping
	exec(`INSERT INTO identity.business_role_member (role_id, user_id) VALUES ($1::uuid, $2::uuid)`, role, u2)
	exec(`INSERT INTO identity.business_role_access_rule (role_id, rule_type, ref_id, access, ref_lineage_id)
	      VALUES ($1::uuid, 'dimension_member', $2, 'hidden', $3::uuid)`, role, ids[rev1+"P2"], lin["P2"])
	exec(`INSERT INTO identity.business_role_access_rule (role_id, rule_type, ref_id, access, ref_lineage_id)
	      VALUES ($1::uuid, 'dimension_member', $2, 'only_read', $3::uuid)`, role, ids[rev1+"S"], lin["S"])

	count := func(sql string) int {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
		return n
	}
	const cols = `user_id, rule_type, ref_id, access, ref_lineage_id, role_id`
	rows := count(`SELECT count(*) FROM identity.effective_access_rule_203`)
	if want := count(`SELECT count(*) FROM identity.effective_access_rule_200`); rows != want {
		t.Errorf("%d rows, 200 gives %d", rows, want)
	}
	if n := count(`SELECT count(*) FROM (SELECT ` + cols + ` FROM identity.effective_access_rule_203 EXCEPT ALL SELECT ` + cols + ` FROM identity.effective_access_rule_200) x`); n != 0 {
		t.Errorf("%d rows 200 does not give", n)
	}
	if n := count(`SELECT count(*) FROM (SELECT ` + cols + ` FROM identity.effective_access_rule_200 EXCEPT ALL SELECT ` + cols + ` FROM identity.effective_access_rule_203) x`); n != 0 {
		t.Errorf("%d of 200's rows missing", n)
	}
	// The groupings did reach: P1 read by lineage reaches A1 and A3 in both
	// revisions.
	if n := count(`SELECT count(*) FROM identity.effective_access_rule_203 WHERE user_id = '` + u1 + `' AND access = 'read' AND ref_lineage_id IN ('` + lin["A1"] + `', '` + lin["A3"] + `')`); n < 4 {
		t.Errorf("P1's read rule reached %d activity rows, want A1 and A3 in both revisions", n)
	}
	// 207 only adds: every rule 203 gives, the live view gives too. Here
	// (one grouping step everywhere) the only additions are the
	// allow-listed groupings': u3 allowed region N alone, region S's
	// activities (A2, A3) are hidden as region S is, in both revisions; u2,
	// through the role, region S alone, so region N's.
	if n := count(`SELECT count(*) FROM (SELECT ` + cols + ` FROM identity.effective_access_rule_203 EXCEPT SELECT ` + cols + ` FROM identity.effective_access_rule) x`); n != 0 {
		t.Errorf("the live view lost %d of 203's rules", n)
	}
	if n := count(`SELECT count(*) FROM (SELECT ` + cols + ` FROM identity.effective_access_rule EXCEPT SELECT ` + cols + ` FROM identity.effective_access_rule_203) x WHERE user_id NOT IN ('` + u2 + `', '` + u3 + `')`); n != 0 {
		t.Errorf("the live view adds %d rules for people with no chain or allow-listed grouping", n)
	}
	if n := count(`SELECT count(*) FROM identity.effective_access_rule WHERE user_id = '` + u3 + `' AND access = 'hidden' AND ref_lineage_id IN ('` + lin["A2"] + `', '` + lin["A3"] + `')`); n != 4 {
		t.Errorf("u3 (only region N, by lineage) has %d rows hiding region S's activities, want A2 and A3 in both revisions", n)
	}
}
