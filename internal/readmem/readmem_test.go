package readmem

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// pool is a pool that never connects: what is kept depends on the querier
// being one.
func pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// read is one read of model "m" stamped at gen, after the member changes
// changed (moved: other than in properties alone) since the last stamp.
func read(gen int64, changed, moved []string) context.Context {
	ctx := WithRequest(context.Background())
	since := Since(ctx, "m")
	Stamp(ctx, "m", gen, "100:100:", since, changed, moved)
	return ctx
}

type counter struct{ n int }

func (c *counter) load(v string) func() (string, error) {
	return func() (string, error) { c.n++; return v, nil }
}

func TestDefinitionsKeptWhileTheOtherGenerationIsUnchanged(t *testing.T) {
	forget()
	p := pool(t)
	var c counter
	get := func(ctx context.Context) string {
		v, _ := Defs(ctx, p, "m", "metrics", []string{"r1"}, c.load("defs"), nil)
		return v
	}
	get(read(5, nil, nil))
	get(read(5, nil, nil))
	get(read(5, []string{"cost_line"}, []string{"cost_line"})) // members are not definitions
	if c.n != 1 {
		t.Fatalf("definitions read %d times at one generation; want 1", c.n)
	}
	get(read(6, nil, nil))
	if c.n != 2 {
		t.Fatalf("definitions read %d times after the generation moved; want 2", c.n)
	}
}

func TestShapeFollowsMembersMovedNotTheirProperties(t *testing.T) {
	forget()
	p := pool(t)
	var c counter
	get := func(ctx context.Context) {
		_, _ = Shape(ctx, p, "m", []string{"project"}, "labels", nil, c.load("x"), nil)
	}
	get(read(1, nil, nil))
	get(read(1, []string{"project"}, nil)) // a project's property edited
	if c.n != 1 {
		t.Fatalf("read %d times across a property edit; want 1", c.n)
	}
	get(read(1, []string{"country"}, []string{"country"})) // another dimension's member renamed
	if c.n != 1 {
		t.Fatalf("read %d times across another dimension's rename; want 1", c.n)
	}
	get(read(1, []string{"project"}, []string{"project"})) // a project renamed
	if c.n != 2 {
		t.Fatalf("read %d times after its dimension's member was renamed; want 2", c.n)
	}
	// Any dimension (none named): every move counts, a property edit not.
	var any counter
	getAny := func(ctx context.Context) {
		_, _ = Shape(ctx, p, "m", nil, "locks", nil, any.load("x"), nil)
	}
	getAny(read(1, nil, nil))
	getAny(read(1, []string{"cost_line"}, nil))
	getAny(read(1, []string{"country"}, []string{"country"}))
	if any.n != 2 {
		t.Fatalf("any-dimension answer read %d times; want 2 (first, then after the move)", any.n)
	}
}

func TestMembersFollowEveryChangeOfTheirDimensions(t *testing.T) {
	forget()
	p := pool(t)
	var c counter
	get := func(ctx context.Context) {
		_, _ = Members(ctx, p, "m", []string{"cost_line"}, "members", nil, c.load("x"), nil)
	}
	get(read(1, nil, nil))
	get(read(1, []string{"project"}, nil))
	if c.n != 1 {
		t.Fatalf("read %d times across another dimension's edit; want 1", c.n)
	}
	get(read(1, []string{"cost_line"}, nil))
	if c.n != 2 {
		t.Fatalf("read %d times after a property edit of its own dimension; want 2", c.n)
	}
}

func TestMembersEachReadsOnlyTheDimensionsChanged(t *testing.T) {
	forget()
	p := pool(t)
	var asked [][]string
	get := func(ctx context.Context) map[string][]string {
		out, err := MembersEach(ctx, p, "m", "dimension members", []string{"activity", "cost_line", "project"},
			map[string][]string{"cost_line": {"activity"}},
			func(missing []string) (map[string][]string, error) {
				asked = append(asked, missing)
				got := map[string][]string{}
				for _, d := range missing {
					got[d] = []string{d + "-1", d + "-2"}
				}
				return got, nil
			}, CloneSlice)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := get(read(1, nil, nil))
	first["project"][0] = "changed by a caller"
	again := get(read(1, nil, nil))
	if again["project"][0] != "project-1" {
		t.Fatalf("a caller's change reached the kept answer: %v", again["project"])
	}
	get(read(1, []string{"cost_line"}, nil))
	get(read(1, []string{"activity"}, nil)) // cost lines follow their parents' dimension
	want := [][]string{{"activity", "cost_line", "project"}, {"cost_line"}, {"activity", "cost_line"}}
	if len(asked) != len(want) {
		t.Fatalf("loads %v; want %v", asked, want)
	}
	for i := range want {
		if len(asked[i]) != len(want[i]) {
			t.Fatalf("load %d asked %v; want %v", i, asked[i], want[i])
		}
		for j := range want[i] {
			if asked[i][j] != want[i][j] {
				t.Fatalf("load %d asked %v; want %v", i, asked[i], want[i])
			}
		}
	}
}

func TestMemberAnswersReadAgainWhenChangesAreNotKnown(t *testing.T) {
	forget()
	p := pool(t)
	var defs, members counter
	ctx := read(1, nil, nil)
	_, _ = Defs(ctx, p, "m", "d", nil, defs.load("x"), nil)
	_, _ = Members(ctx, p, "m", []string{"a"}, "m", nil, members.load("x"), nil)
	// A stamp that read no changes because none were known since (the
	// first, or after maxAge): member answers are read again, definitions
	// follow their generation only.
	ctx = WithRequest(context.Background())
	Stamp(ctx, "m", 1, "200:200:", "", nil, nil)
	_, _ = Defs(ctx, p, "m", "d", nil, defs.load("x"), nil)
	_, _ = Members(ctx, p, "m", []string{"a"}, "m", nil, members.load("x"), nil)
	if defs.n != 1 || members.n != 2 {
		t.Fatalf("definitions read %d times (want 1), members %d (want 2)", defs.n, members.n)
	}
}

func TestNothingKeptOutsideAPoolOrAStampedRead(t *testing.T) {
	forget()
	p := pool(t)
	var c counter
	ctx := read(1, nil, nil)
	notAPool := struct{}{}
	_, _ = Defs(ctx, notAPool, "m", "d", nil, c.load("x"), nil)
	_, _ = Defs(ctx, notAPool, "m", "d", nil, c.load("x"), nil)
	if c.n != 2 {
		t.Fatalf("read through a transaction %d times; want 2 (never kept)", c.n)
	}
	c.n = 0
	// Another model, not stamped: once per read, not across reads.
	for i := 0; i < 2; i++ {
		ctx := read(1, nil, nil)
		_, _ = Defs(ctx, p, "other", "d", nil, c.load("x"), nil)
		_, _ = Defs(ctx, p, "other", "d", nil, c.load("x"), nil)
	}
	if c.n != 2 {
		t.Fatalf("an unstamped model's lookup read %d times over two reads; want 2", c.n)
	}
	c.n = 0
	// No request memory: read every time.
	for i := 0; i < 2; i++ {
		_, _ = Once(context.Background(), "k", c.load("x"), nil)
	}
	if c.n != 2 {
		t.Fatalf("read %d times without a request memory; want 2", c.n)
	}
}

func TestFailuresAreNotKept(t *testing.T) {
	forget()
	p := pool(t)
	n := 0
	fail := func() (string, error) { n++; return "", errors.New("down") }
	for i := 0; i < 2; i++ {
		ctx := read(1, nil, nil)
		_, _ = Defs(ctx, p, "m", "d", nil, fail, nil)
		_, _ = Once(ctx, "o", fail, nil)
	}
	if n != 4 {
		t.Fatalf("a failing lookup ran %d times; want 4", n)
	}
}

func TestDefsFoundKeptOnlyUnderTheModelItBelongsTo(t *testing.T) {
	forget()
	p := pool(t)
	var mine, theirs int
	for i := 0; i < 3; i++ {
		ctx := read(1, nil, nil)
		_, _ = DefsFound(ctx, p, "form", []string{"f1"}, func() (string, string, error) { mine++; return "x", "m", nil }, nil)
		_, _ = DefsFound(ctx, p, "form", []string{"f2"}, func() (string, string, error) { theirs++; return "y", "other", nil }, nil)
		_, _ = DefsFound(ctx, p, "form", []string{"f2"}, func() (string, string, error) { theirs++; return "y", "other", nil }, nil)
	}
	if mine != 1 {
		t.Fatalf("the stamped model's table read %d times over three reads; want 1", mine)
	}
	if theirs != 3 {
		t.Fatalf("another model's table read %d times over three reads; want 3 (once per read)", theirs)
	}
	ctx := read(2, nil, nil)
	_, _ = DefsFound(ctx, p, "form", []string{"f1"}, func() (string, string, error) { mine++; return "x", "m", nil }, nil)
	if mine != 2 {
		t.Fatalf("read %d times after the generation moved; want 2", mine)
	}
}

// An answer loaded before the read stamped its model is not kept under the
// stamp: a change committing in between would be kept as if it were not.
func TestDefsFoundLoadedBeforeTheStampIsNotKept(t *testing.T) {
	forget()
	p := pool(t)
	n := 0
	load := func() (string, string, error) { n++; return "x", "m", nil }
	for i := 0; i < 2; i++ {
		ctx := WithRequest(context.Background())
		_, _ = DefsFound(ctx, p, "form", []string{"f1"}, load, nil) // before the stamp
		Stamp(ctx, "m", 1, "100:100:", Since(ctx, "m"), nil, nil)
		_, _ = DefsFound(ctx, p, "form", []string{"f1"}, load, nil) // after: this read's own answer
	}
	if n != 2 {
		t.Fatalf("loaded %d times over two reads; want 2 (once each, the pre-stamp answer never kept)", n)
	}
	ctx := read(1, nil, nil)
	_, _ = DefsFound(ctx, p, "form", []string{"f1"}, load, nil)
	if n != 3 {
		t.Fatalf("a read stamped first loaded %d times in all; want 3 (nothing was kept to serve it)", n)
	}
}
