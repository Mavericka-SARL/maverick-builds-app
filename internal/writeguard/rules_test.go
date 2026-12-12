package writeguard

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lineageFixture is two revisions of one model whose dimensions, members
// and metrics are linked by lineage_id the way revision duplication links
// them, plus helpers to add rows and read the resolver's answer.
type lineageFixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	f        fixture
	revA     string
	revB     string
	lineages map[string]string // key -> lineage id, minted on first use
}

func newLineageFixture(t *testing.T, pool *pgxpool.Pool) *lineageFixture {
	lf := &lineageFixture{t: t, pool: pool, f: seedFixture(t, pool), lineages: map[string]string{}}
	lf.revA = lf.f.revisionID
	lf.revB = lf.q(`INSERT INTO model.revision (model_id, name) VALUES ($1::uuid, 'Next') RETURNING id::text`, lf.f.modelID)
	return lf
}

func (lf *lineageFixture) q(sql string, args ...any) string {
	lf.t.Helper()
	var id string
	if err := lf.pool.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		lf.t.Fatalf("query %q: %v", sql, err)
	}
	return id
}

func (lf *lineageFixture) exec(sql string, args ...any) {
	lf.t.Helper()
	if _, err := lf.pool.Exec(context.Background(), sql, args...); err != nil {
		lf.t.Fatalf("exec %q: %v", sql, err)
	}
}

// lin returns the lineage for key, minting it on first use; "" is a fresh
// one every time (a new row with no copies).
func (lf *lineageFixture) lin(key string) string {
	if key == "" {
		return uuid.NewString()
	}
	if _, ok := lf.lineages[key]; !ok {
		lf.lineages[key] = uuid.NewString()
	}
	return lf.lineages[key]
}

// dim adds a dimension to rev ("" = revision-less) with the given lineage key.
func (lf *lineageFixture) dim(rev, name, key string) string {
	if rev == "" {
		return lf.q(`INSERT INTO model.dimension_def (model_id, name, lineage_id) VALUES ($1::uuid, $2, $3::uuid) RETURNING id::text`,
			lf.f.modelID, name, lf.lin(key))
	}
	return lf.q(`INSERT INTO model.dimension_def (model_id, name, revision_id, lineage_id) VALUES ($1::uuid, $2, $3::uuid, $4::uuid) RETURNING id::text`,
		lf.f.modelID, name, rev, lf.lin(key))
}

func (lf *lineageFixture) member(dimID, code, key string) string {
	return lf.q(`INSERT INTO model.dimension_member (dimension_id, code, label, lineage_id) VALUES ($1::uuid, $2, $2, $3::uuid) RETURNING id::text`,
		dimID, code, lf.lin(key))
}

func (lf *lineageFixture) metric(rev, name, key string) string {
	return lf.q(`INSERT INTO model.metric_def (model_id, name, is_input, agg_rule, revision_id, lineage_id) VALUES ($1::uuid, $2, true, 'sum', $3::uuid, $4::uuid) RETURNING id::text`,
		lf.f.modelID, name, rev, lf.lin(key))
}

// setRules replaces the user's rules the way every rule writer does.
func (lf *lineageFixture) setRules(rules ...RuleInput) {
	lf.t.Helper()
	ctx := context.Background()
	tx, err := lf.pool.Begin(ctx)
	if err != nil {
		lf.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := ReplaceUserRules(ctx, tx, lf.f.userID, rules); err != nil {
		lf.t.Fatalf("ReplaceUserRules: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		lf.t.Fatal(err)
	}
}

// check asserts RulesForRevision(rev) is exactly want (type:ref -> access).
func (lf *lineageFixture) check(label, rev string, want map[string]string) {
	lf.t.Helper()
	rules, err := RulesForRevision(context.Background(), lf.pool, lf.f.userID, rev)
	if err != nil {
		lf.t.Fatalf("%s: RulesForRevision(%s): %v", label, rev, err)
	}
	got := map[string]string{}
	for _, r := range rules {
		got[r.Type+":"+r.RefID] = r.Access
	}
	if len(got) != len(want) {
		lf.t.Errorf("%s: revision %s: got %v, want %v", label, rev, got, want)
	}
	for k, v := range want {
		if got[k] != v {
			lf.t.Errorf("%s: revision %s: %s = %q, want %q (all: %v)", label, rev, k, got[k], v, got)
		}
	}
}

// TestRulesForRevisionResolvesByLineage: a rule's stored ref_id lives in
// one revision; RulesForRevision and the single-id checks apply it to the
// row of the same LINEAGE in whichever revision is read — whatever that
// row's dimension, code or name is there — drop it where that revision has
// no row of the lineage, keep the stricter access when two rules land on
// one row, count revision-less rows in every revision, resolve a rule
// stored without a lineage through its ref_id, and pass non-revision rule
// types through.
func TestRulesForRevisionResolvesByLineage(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)

	geoA := lf.dim(lf.revA, "Geography", "geo")
	geoB := lf.dim(lf.revB, "Zone", "geo") // renamed in B: same lineage
	caA, caB := lf.member(geoA, "CA", "ca"), lf.member(geoB, "CA", "ca")
	usA, usB := lf.member(geoA, "US", "us"), lf.member(geoB, "USA", "us") // code renamed in B
	deA := lf.member(geoA, "DE", "de")
	deB := lf.member(geoB, "DE", "") // DE deleted and re-added in B: a new lineage
	chanDim := lf.dim("", "channel", "chan")
	web := lf.member(chanDim, "WEB", "web")
	revenueA, revenueB := lf.metric(lf.revA, "revenue", "rev"), lf.metric(lf.revB, "sales", "rev") // renamed in B

	lf.setRules(
		RuleInput{"dimension_member", usB, "hidden"},
		RuleInput{"dimension_member", caA, "read"},
		RuleInput{"dimension_member", caB, "write"},
		RuleInput{"dimension_member", deA, "hidden"},
		RuleInput{"dimension_member", web, "hidden"},
		RuleInput{"dimension_member", "not-a-member-id", "hidden"},
		RuleInput{"metric", revenueB, "hidden"},
	)
	var withLineage int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE ref_lineage_id IS NOT NULL)
	                              FROM identity.user_access_rule WHERE user_id = $1::uuid`, lf.f.userID).Scan(&withLineage); err != nil {
		t.Fatal(err)
	}
	if withLineage != 6 {
		t.Errorf("ReplaceUserRules stored %d rules with a lineage, want 6", withLineage)
	}
	// A rule of a type nothing enforces is refused (migration 163).
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ReplaceUserRules(ctx, tx, lf.f.userID, []RuleInput{{"button", "btn-1", "write"}}); !errors.Is(err, ErrRuleType) {
		t.Errorf("a button rule: %v, want ErrRuleType", err)
	}
	_ = tx.Rollback(ctx)

	lf.check("lineage", lf.revA, map[string]string{
		"dimension_member:" + usA: "hidden",
		"dimension_member:" + caA: "read",
		"dimension_member:" + deA: "hidden",
		"dimension_member:" + web: "hidden",
		"metric:" + revenueA:      "hidden",
	})
	lf.check("lineage", lf.revB, map[string]string{
		"dimension_member:" + usB: "hidden",
		"dimension_member:" + caB: "read", // read (from A) beats write (on B)
		"dimension_member:" + web: "hidden",
		"metric:" + revenueB:      "hidden",
		// deB is a new lineage: unrestricted.
	})
	if rules, err := RulesForRevision(ctx, pool, lf.f.userID, ""); err != nil || len(rules) != 7 {
		t.Errorf("no revision: %d rules (err %v), want the 7 stored", len(rules), err)
	}
	if _, err := RulesForRevision(ctx, pool, lf.f.userID, "not-a-revision"); err == nil {
		t.Error("a malformed revision id resolved; want an error (callers fail closed)")
	}

	// A rule stored without a lineage resolves through the row its ref_id
	// points at.
	lf.exec(`UPDATE identity.user_access_rule SET ref_lineage_id = NULL WHERE user_id = $1::uuid AND ref_id = $2`, lf.f.userID, deA)
	lf.exec(`UPDATE identity.user_access_rule SET ref_lineage_id = NULL WHERE user_id = $1::uuid AND ref_id = $2`, lf.f.userID, usB)
	lf.check("no stored lineage", lf.revA, map[string]string{
		"dimension_member:" + usA: "hidden",
		"dimension_member:" + caA: "read",
		"dimension_member:" + deA: "hidden",
		"dimension_member:" + web: "hidden",
		"metric:" + revenueA:      "hidden",
	})

	if got, err := HiddenAccess(ctx, pool, lf.f.userID, usA); err != nil || got != "hidden" {
		t.Errorf("HiddenAccess(US in A) = %q, %v; want hidden (rule is on B's USA)", got, err)
	}
	if got, err := HiddenAccess(ctx, pool, lf.f.userID, caB); err != nil || got != "read" {
		t.Errorf("HiddenAccess(CA in B) = %q, %v; want read (stricter of read and write)", got, err)
	}
	if got, err := HiddenAccess(ctx, pool, lf.f.userID, deB); err != nil || got != "" {
		t.Errorf("HiddenAccess(re-added DE in B) = %q, %v; want unrestricted (new lineage)", got, err)
	}
	if got, err := MetricAccess(ctx, pool, lf.f.userID, revenueA); err != nil || got != "hidden" {
		t.Errorf("MetricAccess(revenue in A) = %q, %v; want hidden (rule is on B's sales)", got, err)
	}
	if reason, err := CheckWrite(ctx, pool, lf.f.modelID, lf.revA, lf.f.userID, []string{usA}); err != nil || reason == "" {
		t.Errorf("CheckWrite(US in A) = %q, %v; want refused", reason, err)
	}
}

// TestRuleLineageSurvivesRenameAndDelete: renames of the dimension, the
// member code and the metric never touch lineage, so a rule keeps applying
// in every revision. Deleting the row a rule points at leaves the rule's
// lineage in place — the old revision's copy stays restricted, also after
// an admin re-saves the listed rules — while a row re-added under the same
// code or name is a new lineage and is unrestricted until a rule is set on
// it.
func TestRuleLineageSurvivesRenameAndDelete(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)

	dimA, dimB := lf.dim(lf.revA, "region", "region"), lf.dim(lf.revB, "region", "region")
	usA, usB := lf.member(dimA, "US", "us"), lf.member(dimB, "US", "us")
	revenueA, revenueB := lf.metric(lf.revA, "revenue", "rev"), lf.metric(lf.revB, "revenue", "rev")
	stored := []RuleInput{{"dimension_member", usB, "hidden"}, {"metric", revenueB, "hidden"}}
	lf.setRules(stored...)

	hidden := func(label string, rev, member, metric string) {
		t.Helper()
		dim, met, err := RuleMaps(ctx, pool, lf.f.userID, rev)
		if err != nil {
			t.Fatal(err)
		}
		if dim[member] != "hidden" || met[metric] != "hidden" {
			t.Errorf("%s: revision %s rules %v / %v, want member %s and metric %s hidden", label, rev, dim, met, member, metric)
		}
		if a, err := HiddenAccess(ctx, pool, lf.f.userID, member); err != nil || a != "hidden" {
			t.Errorf("%s: HiddenAccess(%s) = %q, %v; want hidden", label, member, a, err)
		}
		if a, err := MetricAccess(ctx, pool, lf.f.userID, metric); err != nil || a != "hidden" {
			t.Errorf("%s: MetricAccess(%s) = %q, %v; want hidden", label, metric, a, err)
		}
	}
	hidden("baseline", lf.revA, usA, revenueA)
	hidden("baseline", lf.revB, usB, revenueB)

	lf.exec(`UPDATE model.dimension_def SET name = 'Geo' WHERE id = $1::uuid`, dimB)
	lf.exec(`UPDATE model.dimension_member SET code = 'USA' WHERE id = $1::uuid`, usB)
	lf.exec(`UPDATE model.metric_def SET name = 'sales' WHERE id = $1::uuid`, revenueB)
	hidden("renamed in B", lf.revA, usA, revenueA)
	hidden("renamed in B", lf.revB, usB, revenueB)

	// Rules written afresh after the renames resolve the same way.
	lf.setRules()
	lf.setRules(stored...)
	hidden("rules written after the renames", lf.revA, usA, revenueA)

	// The rows the rules point at are deleted, then re-added.
	lf.exec(`DELETE FROM model.dimension_member WHERE id = $1::uuid`, usB)
	lf.exec(`DELETE FROM model.metric_def WHERE id = $1::uuid`, revenueB)
	hidden("deleted in B", lf.revA, usA, revenueA)
	usB2 := lf.member(dimB, "US", "")
	revenueB2 := lf.metric(lf.revB, "revenue", "")
	lf.check("re-added in B", lf.revB, map[string]string{})
	if a, err := HiddenAccess(ctx, pool, lf.f.userID, usB2); err != nil || a != "" {
		t.Errorf("HiddenAccess(re-added US) = %q, %v; want unrestricted (new lineage)", a, err)
	}
	if a, err := MetricAccess(ctx, pool, lf.f.userID, revenueB2); err != nil || a != "" {
		t.Errorf("MetricAccess(re-added revenue) = %q, %v; want unrestricted (new lineage)", a, err)
	}

	// An admin re-saving the listed rules (still pointing at the deleted
	// rows) keeps their lineage, so A stays restricted.
	lf.setRules(stored...)
	hidden("re-saved after the delete", lf.revA, usA, revenueA)

	// Setting a rule on the re-added rows restricts them too.
	lf.setRules(append(stored, RuleInput{"dimension_member", usB2, "hidden"}, RuleInput{"metric", revenueB2, "hidden"})...)
	hidden("rule on the re-added rows", lf.revB, usB2, revenueB2)
	hidden("rule on the re-added rows", lf.revA, usA, revenueA)
}

// TestReplaceUserMemberRulesInRevisionScope: the scoped replace the AI's
// set_user_access_rules uses touches only the member rules that resolve (by
// lineage) in the given revision — including a rule stored against another
// revision's copy of a row in it, and a revision-less member — and keeps
// every rule the caller cannot name there: a member gone from that revision
// (it still restricts the old revision's copy), and metric rules.
func TestReplaceUserMemberRulesInRevisionScope(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)

	dimA, dimB := lf.dim(lf.revA, "region", "region"), lf.dim(lf.revB, "region", "region")
	usA := lf.member(dimA, "US", "us") // deleted from B: no row of its lineage there
	ukA, ukB := lf.member(dimA, "UK", "uk"), lf.member(dimB, "UK", "uk")
	caB := lf.member(dimB, "CA", "ca")
	shared := lf.member(lf.dim("", "channel", "channel"), "WEB", "web")
	costB := lf.metric(lf.revB, "cost", "cost")
	lf.setRules(
		RuleInput{"dimension_member", usA, "hidden"},
		RuleInput{"dimension_member", ukA, "hidden"}, // stored against A's copy
		RuleInput{"dimension_member", shared, "read"},
		RuleInput{"metric", costB, "hidden"},
	)

	replace := func(rules ...RuleInput) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := ReplaceUserMemberRulesInRevision(ctx, tx, lf.f.userID, lf.revB, rules); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := replace(RuleInput{"metric", costB, "read"}); err == nil {
		t.Fatal("a metric rule must be refused by the member-only replace")
	}
	if err := replace(RuleInput{"dimension_member", caB, "read"}); err != nil {
		t.Fatalf("scoped replace: %v", err)
	}

	lf.check("A after the scoped replace", lf.revA, map[string]string{
		"dimension_member:" + usA: "hidden", // kept: not in B
	})
	lf.check("B after the scoped replace", lf.revB, map[string]string{
		"dimension_member:" + caB: "read",
		"metric:" + costB:         "hidden",
	})
	if a, err := HiddenAccess(ctx, pool, lf.f.userID, ukB); err != nil || a != "" {
		t.Errorf("UK (in B, not re-listed) = %q, %v; want unrestricted", a, err)
	}
}

// TestRuleMapsHidesWhatAHiddenMetricFlowsInto: a metric hidden from a
// reader hides every calculated metric that reads it, directly, through a
// chain or by a differently cased name, and nothing else (2026-10-26:
// `hidden_cost * 1` showed the hidden metric's values).
func TestRuleMapsHidesWhatAHiddenMetricFlowsInto(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	lf := newLineageFixture(t, pool)
	calc := func(name, f string) string {
		return lf.q(`INSERT INTO model.metric_def (model_id, name, is_input, agg_rule, formula, revision_id) VALUES ($1::uuid, $2, false, 'sum', $3, $4::uuid) RETURNING id::text`,
			lf.f.modelID, name, f, lf.revA)
	}
	cost := lf.metric(lf.revA, "hidden_cost", "cost")
	revenue := lf.metric(lf.revA, "revenue", "revenue")
	copyOf := calc("cost_copy", "hidden_cost * 1")
	chain := calc("margin", "revenue - COST_COPY")
	mixed := calc("ratio", "SUMIFS(Hidden_Cost, revenue, \">0\")")
	clean := calc("revenue_x2", "revenue * 2")

	_, before, err := RuleMaps(context.Background(), pool, lf.f.userID, lf.revA)
	if err != nil || len(before) != 0 {
		t.Fatalf("no rules: %v %v", before, err)
	}
	lf.setRules(RuleInput{Type: "metric", RefID: cost, Access: "hidden"}, RuleInput{Type: "metric", RefID: revenue, Access: "read"})
	_, rules, err := RuleMaps(context.Background(), pool, lf.f.userID, lf.revA)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ id, want string }{
		"the hidden metric": {cost, "hidden"}, "a read-only input": {revenue, "read"},
		"a direct reader": {copyOf, "hidden"}, "a chain": {chain, "hidden"}, "another case": {mixed, "hidden"},
		"an unrelated formula": {clean, ""},
	} {
		if got := rules[c.id]; got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// Hiding a member of a property grouping (regions grouping employees by
// their region property) hid none of the employees it groups: no parent
// link joins them, so their facts stayed visible (2026-09-28). The rules
// view now hides every source member whose property names the hidden one —
// for every check — while the rules an administrator set stay as set.
func TestHiddenGroupingMemberHidesTheMembersItGroups(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)

	staff := lf.dim(lf.revA, "Employees", "")
	ann, bob, cy := lf.member(staff, "E1", ""), lf.member(staff, "E2", ""), lf.member(staff, "E3", "")
	lf.exec(`UPDATE model.dimension_member SET properties = '{"Region":"EMEA"}' WHERE id = ANY($1::uuid[])`, []string{ann, cy})
	lf.exec(`UPDATE model.dimension_member SET properties = '{"region":"AMER"}' WHERE id = $1::uuid`, bob)
	regions := lf.q(`INSERT INTO model.dimension_def (model_id, name, revision_id, source_dimension_id, source_property)
		VALUES ($1::uuid, 'Regions', $2::uuid, $3::uuid, 'region') RETURNING id::text`, lf.f.modelID, lf.revA, staff)
	emea := lf.member(regions, "EMEA", "")
	lf.member(regions, "AMER", "")
	lf.setRules(RuleInput{"dimension_member", emea, "hidden"})

	for id, want := range map[string]string{ann: "hidden", cy: "hidden", bob: ""} {
		if got, err := HiddenAccess(ctx, pool, lf.f.userID, id); err != nil || got != want {
			t.Errorf("HiddenAccess(%s) = %q, %v; want %q", id, got, err, want)
		}
	}
	rules, err := RulesForRevision(ctx, pool, lf.f.userID, lf.revA)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rules {
		got[r.RefID] = r.Access
	}
	if got[ann] != "hidden" || got[cy] != "hidden" || got[bob] != "" {
		t.Errorf("RulesForRevision = %v, want E1 and E3 hidden through EMEA", got)
	}
	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM identity.user_access_rule WHERE user_id = $1::uuid`, lf.f.userID).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("stored rules = %d, %v; want the administrator's 1", stored, err)
	}
}

// Access by a member's property: a read-only rule on a member of a property
// grouping makes the members it groups read-only — a Regional VP who may
// read every account but change only their own region's (Territory & Quota
// build, 2026-11-16). Only "hidden" reached them before (166), and a write
// on an EMEA account went through for the VP of the Americas.
func TestReadOnlyGroupingMemberMakesItsMembersReadOnly(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)

	accounts := lf.dim(lf.revA, "Accounts", "")
	acc1, acc2 := lf.member(accounts, "ACC-1", ""), lf.member(accounts, "ACC-2", "")
	lf.exec(`UPDATE model.dimension_member SET properties = '{"region":"EMEA"}' WHERE id = $1::uuid`, acc1)
	lf.exec(`UPDATE model.dimension_member SET properties = '{"region":"Americas"}' WHERE id = $1::uuid`, acc2)
	byRegion := lf.q(`INSERT INTO model.dimension_def (model_id, name, revision_id, source_dimension_id, source_property)
		VALUES ($1::uuid, 'Account region', $2::uuid, $3::uuid, 'region') RETURNING id::text`, lf.f.modelID, lf.revA, accounts)
	emea := lf.member(byRegion, "EMEA", "")
	lf.member(byRegion, "Americas", "")
	lf.setRules(RuleInput{"dimension_member", emea, "read"})

	for id, want := range map[string]string{acc1: "read", acc2: ""} {
		if got, err := HiddenAccess(ctx, pool, lf.f.userID, id); err != nil || got != want {
			t.Errorf("HiddenAccess(%s) = %q, %v; want %q", id, got, err, want)
		}
	}
	reason, err := CheckWrite(ctx, pool, lf.f.modelID, lf.revA, lf.f.userID, []string{acc1})
	if err != nil || !strings.Contains(reason, "ACC-1 is read-only for you") {
		t.Errorf("a write on an EMEA account: %q, %v; want it refused as read-only", reason, err)
	}
	if reason, err := CheckWrite(ctx, pool, lf.f.modelID, lf.revA, lf.f.userID, []string{acc2}); err != nil || reason != "" {
		t.Errorf("a write on an Americas account: %q, %v; want it allowed", reason, err)
	}
}

// A chain of groupings: divisions group teams by their division property,
// teams group outputs by their team property. A rule on a division reached
// its teams and stopped there (CRU work-planning build, 2026-12-01): a
// division manager read-only on another division could still write its
// outputs, and a hidden division's outputs stayed readable. The rule now
// follows the chain to its end, for hidden and read-only alike, and a cycle
// of groupings still ends.
// divisionChain builds divisions grouping teams by their division property,
// and teams grouping outputs by their team property: CPP holds T1 and T2
// (outputs O1, O2), OPS holds T3 (output O3). It returns each member's id by
// code, and the outputs' and divisions' dimension ids.
func divisionChain(lf *lineageFixture) (ids map[string]string, outputs, divisions string) {
	ids = map[string]string{}
	outputs = lf.dim(lf.revA, "Outputs", "")
	for code, team := range map[string]string{"O1": "T1", "O2": "T2", "O3": "T3"} {
		ids[code] = lf.member(outputs, code, "")
		lf.exec(`UPDATE model.dimension_member SET properties = jsonb_build_object('team', $2::text) WHERE id = $1::uuid`, ids[code], team)
	}
	grouping := func(name, source, property string) string {
		return lf.q(`INSERT INTO model.dimension_def (model_id, name, revision_id, source_dimension_id, source_property)
			VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5) RETURNING id::text`, lf.f.modelID, name, lf.revA, source, property)
	}
	teams := grouping("Teams", outputs, "team")
	for code, division := range map[string]string{"T1": "CPP", "T2": "CPP", "T3": "OPS"} {
		ids[code] = lf.member(teams, code, "")
		lf.exec(`UPDATE model.dimension_member SET properties = jsonb_build_object('Division', $2::text) WHERE id = $1::uuid`, ids[code], division)
	}
	divisions = grouping("Divisions", teams, "division")
	ids["CPP"], ids["OPS"] = lf.member(divisions, "CPP", ""), lf.member(divisions, "OPS", "")
	return ids, outputs, divisions
}

func TestGroupingMemberRuleReachesThroughAChainOfGroupings(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)

	ids, outputs, divisions := divisionChain(lf)
	o1, o2, o3 := ids["O1"], ids["O2"], ids["O3"]
	t1, t2, t3 := ids["T1"], ids["T2"], ids["T3"]
	cpp, ops := ids["CPP"], ids["OPS"]

	access := func(id string) string {
		t.Helper()
		got, err := HiddenAccess(ctx, pool, lf.f.userID, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	lf.setRules(RuleInput{"dimension_member", cpp, "hidden"}, RuleInput{"dimension_member", ops, "read"})
	for id, want := range map[string]string{t1: "hidden", t2: "hidden", t3: "read", o1: "hidden", o2: "hidden", o3: "read"} {
		if got := access(id); got != want {
			t.Errorf("access to %s = %q, want %q through its division", id, got, want)
		}
	}
	rules, err := RulesForRevision(ctx, pool, lf.f.userID, lf.revA)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rules {
		got[r.RefID] = r.Access
	}
	if got[o1] != "hidden" || got[o2] != "hidden" || got[o3] != "read" {
		t.Errorf("RulesForRevision gives the outputs %q %q %q, want hidden hidden read", got[o1], got[o2], got[o3])
	}
	if reason, err := CheckWrite(ctx, pool, lf.f.modelID, lf.revA, lf.f.userID, []string{o3}); err != nil || !strings.Contains(reason, "O3 is read-only for you") {
		t.Errorf("a write on another division's output: %q, %v; want it refused as read-only", reason, err)
	}

	// Writable outside the restricted divisions, and a cycle of groupings
	// (the outputs grouping the divisions back) still ends.
	lf.setRules(RuleInput{"dimension_member", ops, "read"})
	lf.exec(`UPDATE model.dimension_member SET properties = '{"output":"O1"}' WHERE id = $1::uuid`, cpp)
	lf.exec(`UPDATE model.dimension_member SET properties = '{"output":"O3"}' WHERE id = $1::uuid`, ops)
	lf.exec(`UPDATE model.dimension_def SET source_dimension_id = $2::uuid, source_property = 'output' WHERE id = $1::uuid`, outputs, divisions)
	if reason, err := CheckWrite(ctx, pool, lf.f.modelID, lf.revA, lf.f.userID, []string{o2}); err != nil || reason != "" {
		t.Errorf("a write on an output of an unrestricted division: %q, %v; want it allowed", reason, err)
	}
	if got := access(o3); got != "read" {
		t.Errorf("with a cycle of groupings, access to O3 = %q, want read", got)
	}
}

// An allow-list on a grouping member: "this manager sees only division
// CPP". The other divisions were hidden and nothing below them — their teams
// and outputs stayed readable and writable (found checking migration 207,
// 2026-12-12). What the hidden divisions group, through every grouping, is
// hidden now; what the allowed division groups stays as it was.
func TestAllowListOnAGroupingHidesWhatTheOtherGroupsHold(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)
	ids, _, _ := divisionChain(lf)

	lf.setRules(RuleInput{"dimension_member", ids["CPP"], "only"})
	for code, want := range map[string]string{"OPS": "hidden", "T3": "hidden", "O3": "hidden", "CPP": "write", "T1": "", "T2": "", "O1": "", "O2": ""} {
		if got, err := HiddenAccess(ctx, pool, lf.f.userID, ids[code]); err != nil || got != want {
			t.Errorf("access to %s = %q, %v; want %q", code, got, err, want)
		}
	}
	if reason, err := CheckWrite(ctx, pool, lf.f.modelID, lf.revA, lf.f.userID, []string{ids["O3"]}); err != nil || reason == "" {
		t.Errorf("a write on an OPS output: %q, %v; want it refused", reason, err)
	}
	if reason, err := CheckWrite(ctx, pool, lf.f.modelID, lf.revA, lf.f.userID, []string{ids["O1"]}); err != nil || reason != "" {
		t.Errorf("a write on a CPP output: %q, %v; want it allowed", reason, err)
	}
	// Read-only on the allowed division: its outputs read-only, the others
	// still hidden.
	lf.setRules(RuleInput{"dimension_member", ids["CPP"], "only_read"})
	for code, want := range map[string]string{"O1": "read", "O3": "hidden"} {
		if got, err := HiddenAccess(ctx, pool, lf.f.userID, ids[code]); err != nil || got != want {
			t.Errorf("only_read CPP: access to %s = %q, %v; want %q", code, got, err, want)
		}
	}
}

// An allow-list: "this manager sees only these accounts". Hide rules named
// members, so every account added later was visible to them until an
// administrator hid it (2026-10-17). A member rule "only" (or "only_read")
// hides every other member of its dimension — one added later too — and
// keeps the allowed members' totals above and members below.
func TestOnlyTheseMembersHidesTheRestOfTheDimension(t *testing.T) {
	pool, cleanup := setupWriteguardDB(t)
	defer cleanup()
	ctx := context.Background()
	lf := newLineageFixture(t, pool)

	accounts := lf.dim(lf.revA, "Accounts", "")
	all := lf.member(accounts, "ALL", "")
	child := func(code, parent string) string {
		id := lf.member(accounts, code, "")
		lf.exec(`UPDATE model.dimension_member SET parent_member_id = $2::uuid WHERE id = $1::uuid`, id, parent)
		return id
	}
	acme, globex, initech := child("ACME", all), child("GLOBEX", all), child("INITECH", all)
	acmeEU := child("ACME-EU", acme)
	lf.setRules(RuleInput{"dimension_member", acme, AccessOnly}, RuleInput{"dimension_member", initech, AccessOnlyRead})
	added := child("UMBRELLA", all) // added after the rules were set

	for id, want := range map[string]string{
		all: "", acme: "write", acmeEU: "", initech: "read",
		globex: "hidden", added: "hidden",
	} {
		got, err := HiddenAccess(ctx, pool, lf.f.userID, id)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("access to %s = %q, want %q", id, got, want)
		}
	}
	// A metric rule is no allow-list.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := ReplaceUserRules(ctx, tx, lf.f.userID, []RuleInput{{"metric", lf.metric(lf.revA, "sales", ""), AccessOnly}}); !errors.Is(err, ErrRuleAccess) {
		t.Errorf("an only metric rule: %v, want ErrRuleAccess", err)
	}
}
