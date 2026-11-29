package writeguard

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// countingQuerier answers every query with one member rule and counts them.
type countingQuerier struct{ queries int }

func (q *countingQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	q.queries++
	return &oneRuleRows{}, nil
}

type oneRuleRows struct{ read bool }

func (r *oneRuleRows) Close()                                       {}
func (r *oneRuleRows) Err() error                                   { return nil }
func (r *oneRuleRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *oneRuleRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *oneRuleRows) Values() ([]any, error)                       { return nil, nil }
func (r *oneRuleRows) RawValues() [][]byte                          { return nil }
func (r *oneRuleRows) Conn() *pgx.Conn                              { return nil }
func (r *oneRuleRows) Next() bool {
	if r.read {
		return false
	}
	r.read = true
	return true
}
func (r *oneRuleRows) Scan(dest ...any) error {
	*dest[0].(*string), *dest[1].(*string), *dest[2].(*string) = "dimension_member", "m1", "read"
	return nil
}

// TestRequestRulesOncePerUser: within WithRequestRules a user's rules are
// read once however often they are asked for, another user's apart, each
// caller with its own copy; without it every ask reads them.
func TestRequestRulesOncePerUser(t *testing.T) {
	q := &countingQuerier{}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, _, err := RuleMaps(ctx, q, "u1", ""); err != nil {
			t.Fatal(err)
		}
	}
	if q.queries != 3 {
		t.Fatalf("without a request's rules: %d reads for 3 asks, want 3", q.queries)
	}

	q.queries = 0
	ctx = WithRequestRules(ctx)
	first, _, err := RuleMaps(ctx, q, "u1", "")
	if err != nil {
		t.Fatal(err)
	}
	first["m1"] = "hidden" // a caller changing its copy
	for i := 0; i < 2; i++ {
		dims, _, err := RuleMaps(ctx, q, "u1", "")
		if err != nil {
			t.Fatal(err)
		}
		if dims["m1"] != "read" {
			t.Errorf("ask %d: m1 is %q, want read (another caller's change leaked)", i+2, dims["m1"])
		}
	}
	if _, _, err := RuleMaps(ctx, q, "u2", ""); err != nil {
		t.Fatal(err)
	}
	if q.queries != 2 {
		t.Errorf("within a request: %d reads for 3 asks by u1 and 1 by u2, want 2", q.queries)
	}
}

// TestReadRulesSharedAtOneGeneration: reads that change nothing
// (WithReadRules) share a user's rules in a revision while its model's data
// generation stays the same, each request reading the generation first; a
// new generation reads them again, and so does a request whose generation
// cannot be read.
func TestReadRulesSharedAtOneGeneration(t *testing.T) {
	q := &countingQuerier{}
	gen := 1
	scopeReads := 0
	known := true
	scope := func(_ context.Context, revisionID string) (string, bool) {
		scopeReads++
		return t.Name() + "|" + revisionID + "|" + string(rune('0'+gen)), known
	}
	read := func() map[string]string {
		t.Helper()
		ctx := WithReadRules(context.Background(), scope)
		dims, _, err := RuleMaps(ctx, q, "u1", "11111111-1111-1111-1111-111111111111")
		if err != nil {
			t.Fatal(err)
		}
		return dims
	}
	first := read()
	first["m1"] = "hidden" // a caller changing its copy
	if dims := read(); dims["m1"] != "read" {
		t.Errorf("second request: m1 is %q, want read (a caller's change leaked into the shared rules)", dims["m1"])
	}
	if q.queries != 1 || scopeReads != 2 {
		t.Errorf("two requests at one generation: %d rule reads, %d generation reads; want 1 and 2", q.queries, scopeReads)
	}
	gen = 2
	read()
	read()
	if q.queries != 2 {
		t.Errorf("a new generation: %d rule reads in all, want 2", q.queries)
	}
	known = false
	read()
	read()
	if q.queries != 4 {
		t.Errorf("generation unknown: %d rule reads in all, want 4 (one per request)", q.queries)
	}
	// No revision: nothing to name a generation by, so the rules are the
	// request's own.
	known = true
	for i := 0; i < 2; i++ {
		if _, _, err := RuleMaps(WithReadRules(context.Background(), scope), q, "u1", ""); err != nil {
			t.Fatal(err)
		}
	}
	if q.queries != 6 {
		t.Errorf("no revision: %d rule reads in all, want 6", q.queries)
	}
}
