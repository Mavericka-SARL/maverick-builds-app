package calculation

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A pass taking at least slowPassAt is logged with where its time went:
// waiting for the revision's pass lock, reading what it needs before its
// first metric, calculating its metrics, and committing (CALC_SLOW_PASS_LOG,
// a duration; 0 logs every pass).
var slowPassAt = func() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("CALC_SLOW_PASS_LOG")); err == nil && d >= 0 {
		return d
	}
	return 5 * time.Second
}()

type passTiming struct {
	mu                              sync.Mutex
	started                         time.Time
	lock, setup, components, commit time.Duration
	writes                          time.Duration  // in passWrites.write, waiting for the transaction included
	reads                           int            // statements of the pass's store while its transaction was open
	readTime                        time.Duration  // their time, waiting for the writes behind included
	readKinds                       map[string]int // their statements' first words, counted
	metrics                         int
	slowest                         []componentTime          // the slowest components, longest first
	cells                           map[string]*atomic.Int64 // cells evaluated, by metric name
}

// cellCounter counts the cells evaluated of a metric (nil outside a pass).
func (t *passTiming) cellCounter(name string) *atomic.Int64 {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cells == nil {
		t.cells = map[string]*atomic.Int64{}
	}
	if t.cells[name] == nil {
		t.cells[name] = &atomic.Int64{}
	}
	return t.cells[name]
}

type componentTime struct {
	name string
	took time.Duration
}

// slowestKept is how many components a pass's log names.
const slowestKept = 6

// took records a component's time (name: its first metric's).
func (t *passTiming) took(name string, d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	i := sort.Search(len(t.slowest), func(i int) bool { return t.slowest[i].took < d })
	if i >= slowestKept {
		return
	}
	t.slowest = slices.Insert(t.slowest, i, componentTime{name, d})
	if len(t.slowest) > slowestKept {
		t.slowest = t.slowest[:slowestKept]
	}
}

type passTimingKey struct{}

func withPassTiming(ctx context.Context) context.Context {
	return context.WithValue(ctx, passTimingKey{}, &passTiming{started: time.Now()})
}

// passTimingFrom is ctx's pass timing; nil (recording nothing) outside one.
func passTimingFrom(ctx context.Context) *passTiming {
	t, _ := ctx.Value(passTimingKey{}).(*passTiming)
	return t
}

// passPhase names a phase passTiming adds up.
type passPhase int

const (
	phaseLock passPhase = iota
	phaseSetup
	phaseComponents
	phaseCommit
	phaseWrites
	phaseReads
)

// add adds d to phase's time.
func (t *passTiming) add(phase passPhase, d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch phase {
	case phaseLock:
		t.lock += d
	case phaseSetup:
		t.setup += d
	case phaseComponents:
		t.components += d
	case phaseCommit:
		t.commit += d
	case phaseWrites:
		t.writes += d
	case phaseReads:
		t.reads++
		t.readTime += d
	}
}

// readKind counts a statement read through the pass's transaction.
func (t *passTiming) readKind(sql string) {
	if t == nil {
		return
	}
	k := strings.Join(strings.Fields(sql), " ")
	if len(k) > 70 {
		k = k[:70]
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.readKinds == nil {
		t.readKinds = map[string]int{}
	}
	if len(t.readKinds) < 20 {
		t.readKinds[k]++
	}
}

// since is the time since the pass started (0 outside one).
func (t *passTiming) since() time.Duration {
	if t == nil {
		return 0
	}
	return time.Since(t.started)
}

func (t *passTiming) count(components int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.metrics += components
	t.mu.Unlock()
}

func (t *passTiming) log(s *Scheduler, modelID, revisionID string) {
	if t == nil {
		return
	}
	total := time.Since(t.started)
	if total < slowPassAt {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	slow := make([]string, len(t.slowest))
	for i, c := range t.slowest {
		n := int64(0)
		if t.cells[c.name] != nil {
			n = t.cells[c.name].Load()
		}
		slow[i] = fmt.Sprintf("%s %.1f ms %d cells", c.name, ms(c.took), n)
	}
	kinds := make([]string, 0, len(t.readKinds))
	for k, n := range t.readKinds {
		kinds = append(kinds, fmt.Sprintf("%d× %s", n, k))
	}
	sort.Strings(kinds)
	s.log.Info().Str("slowest", strings.Join(slow, ", ")).Strs("tx_read_kinds", kinds).Str("model_id", modelID).Str("revision_id", revisionID).Int("components", t.metrics).
		Float64("total_ms", ms(total)).Float64("lock_ms", ms(t.lock)).Float64("setup_ms", ms(t.setup-t.lock)).
		Float64("components_ms", ms(t.components)).Float64("commit_ms", ms(t.commit)).Float64("writes_ms", ms(t.writes)).Int("tx_reads", t.reads).Float64("tx_reads_ms", ms(t.readTime)).
		Msg("recalculation pass")
}
