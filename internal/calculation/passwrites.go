package calculation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/pkg/dbx"
)

// A pass wrote each metric in a transaction of its own, and marked its
// partition calculating before and clean after in two more: one cost line's
// change on the development-programme copy took 685 statements, about 250
// of them transactions, each a round trip of 0.5-0.7 ms on the Playground and
// a commit to wait for (2026-12-16). A pass on a pool now writes in one
// transaction (passWrites): its metrics' writes go into it as they finish,
// and their partitions' states are written once, as the pass commits. While
// the transaction is open, every statement of the pass's store goes through
// it (Store.q), so the pass reads what it wrote; the pass's readers in other
// requests see all of it at once, when it commits.
//
// The transaction takes no savepoint per write: more than 64 in one
// transaction overflow every backend's cache of subtransactions, and the
// database's other sessions then read pg_subtrans to check each row. A write
// is therefore never undone on its own. The one that undid itself (a write by
// the difference finding other rows than it read) leaves its rows to the
// whole write that follows it (increment.replaceWhole); any other failure
// fails the transaction, and the pass runs again as it ran before, writing
// each metric in a transaction of its own (Scheduler.passWithOneWrite).

// passWritesCommitRows: a transaction that changed this many rows commits
// before the pass's next write, so a pass recalculating a revision whole does
// not hold a million rows' locks, and the WAL they wrote, until it ends.
var passWritesCommitRows int64 = 200_000

type passWrites struct {
	pool *pgxpool.Pool
	// mu guards the transaction and err, and is held while a statement
	// runs in it; stateMu guards marks, written and writtenTexts, so the
	// pass records them without waiting for a statement (a write behind the
	// pass held mu while each metric marked its partition and kept what it
	// wrote, and every metric waited for the writes queued before it).
	mu      sync.Mutex
	stateMu sync.Mutex
	// isOpen and failedNow mirror tx != nil and err != nil, read without mu.
	isOpen, failedNow atomic.Bool
	// passCtx is the pass's own context: a statement in the transaction ends
	// with it only (bound), never with the caller's — a cancelled statement
	// closes its connection, and the transaction with it. The first pass
	// after a restart lost its transaction so: its reads ahead of the
	// metrics (prefetchHeld) were cancelled as the metrics finished.
	passCtx context.Context
	tx      pgx.Tx // open since the pass's first write after its last commit
	rows    int64  // rows the open transaction changed
	// err is the failure that ended the transaction: every later write is
	// refused with it, and the pass runs again without passWrites.
	err error
	// marks are the pass's partitions' states, written as it commits.
	marks map[string]*partitionMark
	// written are the values the pass's metrics hold once it commits, kept
	// across passes then (keepWritten): before, the snapshot that kept them
	// would not see the write.
	written      map[string]map[string]float64
	writtenTexts map[string]map[string]string
	// touched are the metrics whose rows the pass's open transaction
	// wrote: read through it, they may hold what is not committed.
	touched map[string]bool
	touchMu sync.Mutex // guards touched
	// The writes behind the pass (writeBehind): queued, and run in order on
	// the transaction by one goroutine (writer: it runs) while the pass
	// calculates on.
	qmu     sync.Mutex
	qcond   *sync.Cond
	queue   []queuedWrite
	writer  bool
	modelID string
	revID   string
}

type partitionMark struct {
	modelID, metricID, revisionID, timePartition string
	status, err                                  string
}

type passWritesKey struct{}

type queuedWrite struct {
	ctx   context.Context
	fn    func(tx pgx.Tx) error
	cells *cellWrites // instead of fn: cell writes, flushed together
}

// cellWrites are writes of cells queued behind the pass, the metrics'
// together (writeCells): flushed as one UPDATE, one DELETE, one INSERT and
// one count of the metrics' rows, where each metric's write was two to four
// statements of its own, a round trip each — 63 a cost line's change, about
// 110 ms of its pass's end (2026-12-16).
type cellWrites struct {
	metrics map[string]bool
	updM    []string
	updK    []string
	updV    []float64
	updT    []*string
	delM    []string
	delK    []string
	insM    []string
	insK    []string
	insV    []float64
	insT    []*string
	// wantM's rows number wantN once written, or the table held other rows
	// than the pass read.
	wantM []string
	wantN []int64
	// logs are what the update logs in runtime.value_change, by metric
	// (valueLog): the update logs its cells itself (migration 217).
	logs map[string]*valueLog
}

// valueLog is the scope an update of a metric's results logs in
// runtime.value_change, as note_statement_change groups it (migrations 211,
// 216): its cells per set of dimensions, each dimension's codes; past
// valueLogWhole cells, none — the metric whole. The trigger grouped each
// row's members in SQL, about 15 µs a row, half of an update's time, and a
// cost line's save updates some 4,400 results (2026-12-16).
type valueLog struct {
	n      int
	groups map[string]*valueGroup // by the set's dimension IDs, sorted and joined
}

type valueGroup struct {
	keys  []string
	codes map[string]map[string]bool
}

// valueLogWhole is the trigger's bound: a statement writing more cells of a
// metric logs it whole.
const valueLogWhole = 5000

func (l *valueLog) add(members map[string]string) {
	l.n++
	if l.n > valueLogWhole {
		l.groups = nil
		return
	}
	keys := make([]string, 0, len(members))
	for d := range members {
		keys = append(keys, d)
	}
	sort.Strings(keys)
	id := strings.Join(keys, "\x00")
	g := l.groups[id]
	if g == nil {
		if l.groups == nil {
			l.groups = map[string]*valueGroup{}
		}
		g = &valueGroup{keys: keys, codes: make(map[string]map[string]bool, len(keys))}
		for _, d := range keys {
			g.codes[d] = map[string]bool{}
		}
		l.groups[id] = g
	}
	for d, c := range members {
		g.codes[d][c] = true
	}
}

// scope is the log's runtime.value_change scope: nil past valueLogWhole.
func (l *valueLog) scope() *string {
	if l.n > valueLogWhole {
		return nil
	}
	type group struct {
		K []string            `json:"k"`
		C map[string][]string `json:"c"`
	}
	ids := make([]string, 0, len(l.groups))
	for id := range l.groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]group, 0, len(ids))
	for _, id := range ids {
		g := l.groups[id]
		c := make(map[string][]string, len(g.codes))
		for d, set := range g.codes {
			list := make([]string, 0, len(set))
			for code := range set {
				list = append(list, code)
			}
			sort.Strings(list)
			c[d] = list
		}
		out = append(out, group{K: g.keys, C: c})
	}
	b, _ := json.Marshal(out) // strings and lists only: cannot fail
	str := string(b)
	return &str
}

// membersOf is a row's members; from its key when it carries only that.
func membersOf(r CalcResultRow) map[string]string {
	if r.DimMembers != nil {
		return r.DimMembers
	}
	m, err := parseDimKey(rowKey(r))
	if err != nil {
		return map[string]string{}
	}
	return m
}

// writeCells queues metricID's write behind the pass: upd are rows
// changed in place (each key holding one row), del keys whose rows go, ins
// rows added; want ≥ 0 is the number of rows the metric then holds. A key
// both deleted and inserted is changed in place. It joins the cell writes
// queued last, unless they already write the metric.
func (pw *passWrites) writeCells(ctx context.Context, metricID string, upd []CalcResultRow, del []string, ins []CalcResultRow, want int) {
	if len(del) > 0 && len(ins) > 0 {
		gone := make(map[string]bool, len(del))
		for _, k := range del {
			gone[k] = true
		}
		var add []CalcResultRow
		for _, r := range ins {
			if k := rowKey(r); gone[k] {
				upd = append(upd, r)
				delete(gone, k)
			} else {
				add = append(add, r)
			}
		}
		rest := make([]string, 0, len(gone))
		for _, k := range del {
			if gone[k] {
				rest = append(rest, k)
			}
		}
		del, ins = rest, add
	}
	var log *valueLog
	if len(upd) > 0 {
		log = &valueLog{}
		for _, r := range upd {
			log.add(membersOf(r))
		}
	}
	pw.qmu.Lock()
	defer pw.qmu.Unlock()
	var cw *cellWrites
	if n := len(pw.queue); n > 0 && pw.queue[n-1].cells != nil && !pw.queue[n-1].cells.metrics[metricID] {
		cw = pw.queue[n-1].cells
	} else {
		cw = &cellWrites{metrics: map[string]bool{}}
		pw.queue = append(pw.queue, queuedWrite{ctx: ctx, cells: cw})
	}
	cw.metrics[metricID] = true
	if log != nil {
		if cw.logs == nil {
			cw.logs = map[string]*valueLog{}
		}
		cw.logs[metricID] = log
	}
	for _, r := range upd {
		cw.updM, cw.updK, cw.updV, cw.updT = append(cw.updM, metricID), append(cw.updK, rowKey(r)), append(cw.updV, r.Value), append(cw.updT, r.Text)
	}
	for _, k := range del {
		cw.delM, cw.delK = append(cw.delM, metricID), append(cw.delK, k)
	}
	for _, r := range ins {
		cw.insM, cw.insK, cw.insV, cw.insT = append(cw.insM, metricID), append(cw.insK, rowKey(r)), append(cw.insV, r.Value), append(cw.insT, r.Text)
	}
	// A write that only changes values in place is not counted, as a write
	// by the difference is not (writeByDifference): the update finds every
	// key's row or undoes the pass, and the count of a large metric's rows
	// was up to 40 ms of a pass's end (pm_fc_cum, 32,000 rows; 2026-12-16).
	// One adding or removing rows is.
	if want >= 0 && (len(del) > 0 || len(ins) > 0) {
		cw.wantM, cw.wantN = append(cw.wantM, metricID), append(cw.wantN, int64(want))
	}
	if !pw.writer {
		pw.writer = true
		go pw.runWrites()
	}
}

// flush writes cw in the transaction; pw.mu is held.
func (pw *passWrites) flush(ctx context.Context, cw *cellWrites) error {
	return pw.runLocked(ctx, func(tx pgx.Tx) error {
		for m := range cw.metrics {
			pw.touch(m)
		}
		if len(cw.updK) > 0 {
			// Another number of rows than keys undoes the pass, its
			// transaction with it: the update need not be all or nothing
			// itself, as updateResultRowsTx's is (a count of the rows first
			// was a sixth of its time). It logs its cells (cw.logs) and sets
			// mavericks.values_logged, so its trigger logs them no more
			// (migration 217).
			logM := make([]string, 0, len(cw.logs))
			for m := range cw.logs {
				logM = append(logM, m)
			}
			sort.Strings(logM)
			logS := make([]*string, len(logM))
			for i, m := range logM {
				logS[i] = cw.logs[m].scope()
			}
			tag, err := tx.Exec(ctx, `
				WITH f AS MATERIALIZED (SELECT set_config('mavericks.values_logged', 'on', true) AS flag),
				     logged AS (
				         INSERT INTO runtime.value_change (model_id, revision_id, metric_id, scope)
				         SELECT $1::uuid, $2::uuid, l.m, l.s::jsonb FROM unnest($7::uuid[], $8::text[]) AS l(m, s)
				         WHERE EXISTS (SELECT 1 FROM core.model mo WHERE mo.id = $1::uuid))
				UPDATE runtime.calc_result c SET value = n.v, text_value = n.t
				FROM unnest($3::uuid[], $4::text[], $5::numeric[], $6::text[]) AS n(m, d, v, t), f
				WHERE c.model_id = $1::uuid AND c.revision_id = $2::uuid AND c.metric_id = n.m
				  AND c.dim_members = n.d::jsonb
			`, pgx.QueryExecModeCacheDescribe, pw.modelID, pw.revID, cw.updM, cw.updK, cw.updV, cw.updT, logM, logS)
			if err != nil {
				return fmt.Errorf("write results: %w", err)
			}
			if tag.RowsAffected() != int64(len(cw.updK)) {
				return errResultsDiffered
			}
		}
		if len(cw.delK) > 0 {
			if _, err := tx.Exec(ctx, `
				DELETE FROM runtime.calc_result c USING unnest($3::uuid[], $4::text[]) AS u(m, k)
				WHERE c.model_id = $1::uuid AND c.revision_id = $2::uuid AND c.metric_id = u.m AND c.dim_members = u.k::jsonb
			`, pgx.QueryExecModeCacheDescribe, pw.modelID, pw.revID, cw.delM, cw.delK); err != nil {
				return fmt.Errorf("write results: %w", err)
			}
		}
		if len(cw.insK) > 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO runtime.calc_result (model_id, revision_id, dim_members, metric_id, value, text_value)
				SELECT $1::uuid, $2::uuid, d::jsonb, m, v, t
				FROM unnest($3::uuid[], $4::text[], $5::numeric[], $6::text[]) AS n(m, d, v, t)
			`, pgx.QueryExecModeCacheDescribe, pw.modelID, pw.revID, cw.insM, cw.insK, cw.insV, cw.insT); err != nil {
				return fmt.Errorf("write results: %w", err)
			}
		}
		if len(cw.wantM) > 0 {
			var off int
			if err := tx.QueryRow(ctx, `
				SELECT count(*) FROM unnest($3::uuid[], $4::bigint[]) AS u(m, n)
				WHERE (SELECT count(*) FROM runtime.calc_result c
				       WHERE c.model_id = $1::uuid AND c.revision_id = $2::uuid AND c.metric_id = u.m) <> u.n
			`, pgx.QueryExecModeCacheDescribe, pw.modelID, pw.revID, cw.wantM, cw.wantN).Scan(&off); err != nil {
				return fmt.Errorf("write results: %w", err)
			}
			if off > 0 {
				return errResultsDiffered
			}
		}
		return nil
	})
}

func newPassWrites(pool *pgxpool.Pool, modelID, revisionID string) *passWrites {
	pw := &passWrites{pool: pool, marks: map[string]*partitionMark{}, written: map[string]map[string]float64{},
		writtenTexts: map[string]map[string]string{},
		touched:      map[string]bool{}, modelID: modelID, revID: revisionID}
	pw.qcond = sync.NewCond(&pw.qmu)
	return pw
}

// writesBehindOn switches writeBehind on (a test compares the two).
var writesBehindOn atomic.Bool

func init() { writesBehindOn.Store(true) }

// errResultsDiffered: a write behind the pass found the table holding
// other rows than the pass read. Nothing can be redone behind the pass: the
// pass is undone and runs again as before, which writes such a metric whole.
var errResultsDiffered = errors.New("results differed from what the pass read")

// writeBehind queues fn to run in the pass's transaction after the writes
// queued before it, and returns at once: the pass's metrics are calculated
// from what it holds in memory, not from the table, so none waits for
// another's write. The pass waited for each — about 350 ms of a cost
// line's half-second pass on the copy (2026-12-16). A failure, however
// small, fails the transaction (fn cannot tell the caller); a statement of
// the pass that is no write behind waits for the queue first (drain).
func (pw *passWrites) writeBehind(ctx context.Context, fn func(tx pgx.Tx) error) error {
	if !writesBehindOn.Load() {
		return pw.write(ctx, fn)
	}
	pw.qmu.Lock()
	defer pw.qmu.Unlock()
	pw.queue = append(pw.queue, queuedWrite{ctx: ctx, fn: fn})
	if !pw.writer {
		pw.writer = true
		go pw.runWrites()
	}
	return nil
}

// runWrites runs the queued writes until none is left.
func (pw *passWrites) runWrites() {
	for {
		pw.qmu.Lock()
		if len(pw.queue) == 0 {
			pw.writer = false
			pw.qcond.Broadcast()
			pw.qmu.Unlock()
			return
		}
		w := pw.queue[0]
		pw.queue = pw.queue[1:]
		pw.qmu.Unlock()
		pw.mu.Lock()
		run := func() error { return pw.runLocked(w.ctx, w.fn) }
		if w.cells != nil {
			run = func() error { return pw.flush(w.ctx, w.cells) }
		}
		if err := run(); err != nil && pw.err == nil {
			pw.fail(fmt.Errorf("%w: %w", errPassWrites, err)) // a soft failure too: nothing can be redone here
		}
		pw.mu.Unlock()
	}
}

// drain waits until every write queued behind the pass has run.
func (pw *passWrites) drain() {
	pw.qmu.Lock()
	defer pw.qmu.Unlock()
	for pw.writer {
		pw.qcond.Wait()
	}
}

func withPassWrites(ctx context.Context, pw *passWrites) context.Context {
	return context.WithValue(ctx, passWritesKey{}, pw)
}

// passWritesOf is ctx's pass writes when they are on pool.
func passWritesOf(ctx context.Context, pool *pgxpool.Pool) *passWrites {
	pw, _ := ctx.Value(passWritesKey{}).(*passWrites)
	if pw == nil || pool == nil || pw.pool != pool {
		return nil
	}
	return pw
}

// errPassWrites marks a pass whose one transaction failed.
var errPassWrites = errors.New("the pass's writes failed")

// bound is ctx's values with pw's pass's cancellation only; done releases it.
func (pw *passWrites) bound(ctx context.Context) (context.Context, func()) {
	if pw.passCtx == nil {
		return ctx, func() {}
	}
	c, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(pw.passCtx, cancel)
	return c, func() { stop(); cancel() }
}

// fail records err as what ended the transaction (the first kept); pw.mu
// is held.
func (pw *passWrites) fail(err error) {
	if pw.err == nil {
		pw.err = err
		pw.failedNow.Store(true)
	}
}

// setTx sets the open transaction (nil: none); pw.mu is held.
func (pw *passWrites) setTx(tx pgx.Tx) {
	pw.tx = tx
	pw.isOpen.Store(tx != nil)
}

// write runs fn in the pass's transaction, opening it if none is open.
func (pw *passWrites) write(ctx context.Context, fn func(tx pgx.Tx) error) error {
	defer func(at time.Time) { passTimingFrom(ctx).add(phaseWrites, time.Since(at)) }(time.Now())
	pw.drain()
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return pw.runLocked(ctx, fn)
}

// runLocked runs fn in the transaction, opening it if none is open; pw.mu
// is held.
func (pw *passWrites) runLocked(ctx context.Context, fn func(tx pgx.Tx) error) error {
	if pw.err != nil {
		return pw.err
	}
	if pw.tx == nil {
		tx, err := pw.pool.Begin(ctx)
		if err != nil {
			pw.fail(fmt.Errorf("%w: %w", errPassWrites, err))
			return pw.err
		}
		pw.setTx(tx)
		pw.rows = 0
	}
	ct := &countingTx{Tx: pw.tx}
	err := fn(ct)
	pw.rows += ct.rows
	if err != nil {
		if errors.Is(err, errByDifferenceMismatch) {
			return err // nothing failed in the database: the caller writes the metric whole
		}
		pw.fail(fmt.Errorf("%w: %w", errPassWrites, err))
		return pw.err
	}
	if pw.rows >= passWritesCommitRows {
		if err := pw.commitLocked(ctx); err != nil {
			return err
		}
	}
	return nil
}

// unsettled reports whether metricID, read now, may hold what the pass
// wrote and has not committed: its open transaction wrote the metric's
// rows, or failed (nil pw: no).
func (pw *passWrites) unsettled(metricID string) bool {
	if pw == nil {
		return false
	}
	open, failed := pw.isOpen.Load(), pw.failedNow.Load()
	pw.touchMu.Lock()
	defer pw.touchMu.Unlock()
	return failed || (open && pw.touched[metricID])
}

// touch records that the open transaction writes metricID's rows (the
// store's writes call it).
func (pw *passWrites) touch(metricID string) {
	pw.touchMu.Lock()
	defer pw.touchMu.Unlock()
	pw.touched[metricID] = true
}

// failed reports whether pw's transaction failed.
func (pw *passWrites) failed() bool {
	pw.drain()
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return pw.err != nil
}

// mark records partition key's state, written as the pass commits.
func (pw *passWrites) mark(key string, m *partitionMark) {
	pw.stateMu.Lock()
	defer pw.stateMu.Unlock()
	pw.marks[key] = m
}

// setStatus sets the state mark recorded; false when the pass recorded none
// for key (no MarkCalculating before it).
func (pw *passWrites) setStatus(key, status, errMsg string) bool {
	pw.stateMu.Lock()
	defer pw.stateMu.Unlock()
	m := pw.marks[key]
	if m == nil {
		return false
	}
	m.status, m.err = status, errMsg
	return true
}

// keep records values as what metricID holds once the pass commits; nil
// values: what it holds is not known here.
func (pw *passWrites) keep(metricID string, values map[string]float64) {
	pw.stateMu.Lock()
	defer pw.stateMu.Unlock()
	if values == nil {
		delete(pw.written, metricID)
		return
	}
	pw.written[metricID] = values
}

// keepTexts is keep for metricID's texts.
func (pw *passWrites) keepTexts(metricID string, texts map[string]string) {
	pw.stateMu.Lock()
	defer pw.stateMu.Unlock()
	if texts == nil {
		delete(pw.writtenTexts, metricID)
		return
	}
	pw.writtenTexts[metricID] = texts
}

// commit writes the partitions' states and commits; afterwards the pass
// has nothing open.
func (pw *passWrites) commit(ctx context.Context) error {
	pw.drain()
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return pw.commitLocked(ctx)
}

func (pw *passWrites) commitLocked(ctx context.Context) error {
	if pw.err != nil {
		pw.rollbackLocked(ctx)
		return pw.err
	}
	// The states as they are now (values: a metric may set its own while a
	// write behind commits).
	pw.stateMu.Lock()
	marks := make(map[string]*partitionMark, len(pw.marks))
	for k, m := range pw.marks {
		c := *m
		marks[k] = &c
	}
	pw.stateMu.Unlock()
	if pw.tx == nil && len(marks) == 0 {
		return nil
	}
	if pw.tx == nil {
		tx, err := pw.pool.Begin(ctx)
		if err != nil {
			pw.fail(fmt.Errorf("%w: %w", errPassWrites, err))
			return pw.err
		}
		pw.setTx(tx)
	}
	if err := writeMarks(ctx, pw.tx, marks); err != nil {
		pw.fail(fmt.Errorf("%w: partition states: %w", errPassWrites, err))
		pw.rollbackLocked(ctx)
		return pw.err
	}
	if err := pw.tx.Commit(ctx); err != nil {
		pw.fail(fmt.Errorf("%w: commit: %w", errPassWrites, err))
		pw.setTx(nil)
		return pw.err
	}
	pw.setTx(nil)
	pw.rows = 0
	pw.touchMu.Lock()
	clear(pw.touched)
	pw.touchMu.Unlock()
	// A partition still calculating, or set since, is written again by the
	// next commit.
	pw.stateMu.Lock()
	for k, m := range marks {
		if cur := pw.marks[k]; cur != nil && m.status != "calculating" && cur.status == m.status && cur.err == m.err {
			delete(pw.marks, k)
		}
	}
	pw.stateMu.Unlock()
	return nil
}

// rollback ends the open transaction, undone.
func (pw *passWrites) rollback(ctx context.Context) {
	pw.drain()
	pw.mu.Lock()
	defer pw.mu.Unlock()
	pw.rollbackLocked(ctx)
}

func (pw *passWrites) rollbackLocked(ctx context.Context) {
	if pw.tx != nil {
		_ = pw.tx.Rollback(context.WithoutCancel(ctx))
		pw.setTx(nil)
	}
}

// writeMarks writes marks in one statement, in key order (as every pass
// takes their rows' locks).
func writeMarks(ctx context.Context, tx pgx.Tx, marks map[string]*partitionMark) error {
	if len(marks) == 0 {
		return nil
	}
	keys := make([]string, 0, len(marks))
	for k := range marks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	n := len(keys)
	models, metrics, revs, parts := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	statuses, errs := make([]string, n), make([]string, n)
	for i, k := range keys {
		m := marks[k]
		models[i], metrics[i], revs[i], parts[i], statuses[i], errs[i] = m.modelID, m.metricID, m.revisionID, m.timePartition, m.status, m.err
	}
	// The states MarkCalculating, MarkClean and MarkError write, each
	// partition's last.
	_, err := tx.Exec(ctx, `
		INSERT INTO runtime.metric_partition_state AS p
		    (partition_key, model_id, metric_id, revision_id, time_partition, status, error, last_calc_at)
		SELECT k, m::uuid, me::uuid, NULLIF(r, '')::uuid, tp, st::runtime.partition_status,
		       CASE WHEN st = 'error' THEN er END, CASE WHEN st = 'clean' THEN now() END
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[]) AS u(k, m, me, r, tp, st, er)
		ON CONFLICT (partition_key) DO UPDATE SET
		    status = EXCLUDED.status,
		    error = CASE EXCLUDED.status WHEN 'error' THEN EXCLUDED.error WHEN 'clean' THEN NULL ELSE p.error END,
		    last_calc_at = CASE WHEN EXCLUDED.status = 'clean' THEN now() ELSE p.last_calc_at END,
		    updated_at = now()
	`, pgx.QueryExecModeCacheDescribe, keys, models, metrics, revs, parts, statuses, errs)
	return err
}

// countingTx is a pgx.Tx that counts the rows its statements changed.
type countingTx struct {
	pgx.Tx
	rows int64
}

func (t *countingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := t.Tx.Exec(ctx, sql, args...)
	if err == nil {
		t.rows += tag.RowsAffected()
	}
	return tag, err
}

func (t *countingTx) CopyFrom(ctx context.Context, table pgx.Identifier, cols []string, src pgx.CopyFromSource) (int64, error) {
	n, err := t.Tx.CopyFrom(ctx, table, cols, src)
	t.rows += n
	return n, err
}

// reader is the pass's open transaction as a dbx.DB, each statement taking
// the pass's lock for as long as it runs (until its rows are closed or
// scanned); fallback serves a statement when the transaction has committed
// meanwhile.
type passReader struct {
	pw       *passWrites
	fallback dbx.DB
}

// open reports whether the pass has a transaction open, holding pw.mu when
// it has.
func (r passReader) open() bool {
	r.pw.drain() // the pass reads what it wrote, behind it too
	r.pw.mu.Lock()
	if r.pw.tx == nil || r.pw.err != nil {
		r.pw.mu.Unlock()
		return false
	}
	return true
}

func (r passReader) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if !r.open() {
		return r.fallback.Exec(ctx, sql, args...)
	}
	defer r.pw.mu.Unlock()
	ctx, done := r.pw.bound(ctx)
	defer done()
	tag, err := r.pw.tx.Exec(ctx, sql, args...)
	if err != nil {
		r.pw.fail(fmt.Errorf("%w: %w", errPassWrites, err))
	} else {
		r.pw.rows += tag.RowsAffected()
	}
	return tag, err
}

func (r passReader) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	defer func(at time.Time) { passTimingFrom(ctx).add(phaseReads, time.Since(at)) }(time.Now())
	if !r.open() {
		return r.fallback.Query(ctx, sql, args...)
	}
	passTimingFrom(ctx).readKind(sql)
	ctx, done := r.pw.bound(ctx)
	rows, err := r.pw.tx.Query(ctx, sql, args...)
	if err != nil {
		done()
		r.pw.fail(fmt.Errorf("%w: %w", errPassWrites, err))
		r.pw.mu.Unlock()
		return nil, err
	}
	return &passRows{Rows: rows, pw: r.pw, release: done}, nil
}

func (r passReader) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if !r.open() {
		return r.fallback.QueryRow(ctx, sql, args...)
	}
	ctx, done := r.pw.bound(ctx)
	return &passRow{row: r.pw.tx.QueryRow(ctx, sql, args...), pw: r.pw, release: done}
}

// Begin is the fallback's: the pass's writes go through Store.InTx, which
// writes into the pass's transaction itself.
func (r passReader) Begin(ctx context.Context) (pgx.Tx, error) { return r.fallback.Begin(ctx) }

// passRows releases the pass's lock once its rows are done.
type passRows struct {
	pgx.Rows
	pw      *passWrites
	once    sync.Once
	release func() // the statement's context (bound)
}

func (r *passRows) done() {
	r.once.Do(func() {
		if err := r.Err(); err != nil {
			r.pw.fail(fmt.Errorf("%w: %w", errPassWrites, err))
		}
		r.release()
		r.pw.mu.Unlock()
	})
}

func (r *passRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.done()
	return false
}

func (r *passRows) Close() {
	r.Rows.Close()
	r.done()
}

type passRow struct {
	row     pgx.Row
	pw      *passWrites
	release func()
}

func (r *passRow) Scan(dest ...any) error {
	err := r.row.Scan(dest...)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		r.pw.fail(fmt.Errorf("%w: %w", errPassWrites, err))
	}
	r.release()
	r.pw.mu.Unlock()
	return err
}
