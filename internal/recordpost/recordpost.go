// Package recordpost is what a person's access rules mean for the records
// of a table, and how records post into metrics — one implementation for
// the gateway (records saved through the console, the API, an import, a
// model-link run, a workflow's decision) and the integration worker (a
// scheduled REST API connector's rows).
//
// One AccessView per person and table decides three things the same way:
//
//   - which records they see (AccessView.Visibility → crudapp.Visibility,
//     which the records query applies in SQL);
//   - which values a record they save may hold (RecordValueProblems: a
//     member they cannot see is not a member, a metric they cannot see is
//     not a metric);
//   - whether a save may change what the record posts into metrics
//     (PostingRefusal). A record posts within its creator's access — the
//     owner's decision of 2026-10-06; an approver needs no write access
//     where it posts — so a save that would give the record a posting in a
//     cell its creator may not write, in any status it could post in, is
//     refused with a message saying which.
//     A change of its values is also the caller's act, so it must be
//     within the caller's access too (the gateway's checkRecordSave).
package recordpost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/readmem"
	"github.com/mavericks-engine/mavericks/internal/timedim"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/formula"
	"github.com/mavericks-engine/mavericks/internal/workflow"
	"github.com/mavericks-engine/mavericks/internal/writeguard"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// Poster checks and posts the records of one database's tables. Pool is
// the database a context's statements run on: the gateway's tenant router,
// or the worker's one pool.
type Poster struct {
	Pool func(context.Context) *pgxpool.Pool
	Log  zerolog.Logger
	// MembersChanged, when set, is told a table keeping a dimension added
	// or changed members (a load that created or updated records that are
	// members): added names the members the load created when that is all
	// it changed, nil when it changed others too (an update can regroup a
	// member: everything reading the dimension is recalculated).
	MembersChanged func(ctx context.Context, form *crudapp.FormDef, added []string)
	// RecalcDone, when set, is told a revision's posting recalculation
	// finished: workflow conditions held for it are decided then.
	RecalcDone func(ctx context.Context, revisionID string)
}

// OnPool is a Poster on one pool.
func OnPool(pool *pgxpool.Pool, log zerolog.Logger) *Poster {
	return &Poster{Pool: func(context.Context) *pgxpool.Pool { return pool }, Log: log}
}

func (ps *Poster) db(ctx context.Context) *pgxpool.Pool { return ps.Pool(ctx) }

// workflowStore is the workflow store a record's events dispatch through,
// with the hook that lets a run set the status of the record it is about.
func (ps *Poster) workflowStore(ctx context.Context) *workflow.Store {
	return workflow.NewStore(ps.db(ctx)).WithLogger(ps.Log).WithRecordStatus(ps.WorkflowRecordStatus)
}

// appOfForm is the application formID's model belongs to.
func (ps *Poster) appOfForm(ctx context.Context, formID string) (string, error) {
	var appID string
	err := ps.db(ctx).QueryRow(ctx, `
		SELECT m.application_id::text FROM model.form_def fd
		JOIN core.model m ON m.id = fd.model_id
		WHERE fd.id = $1::uuid`, formID).Scan(&appID)
	return appID, err
}

// recalc recalculates, per revision, the metrics a posting changed and
// what depends on them. It runs after its request has returned: bounded by
// calculation.RecalcTimeout, and a panic is a log line, not a crash.
func (ps *Poster) recalc(ctx context.Context, modelID string, affected []struct{ RevisionID, MetricID string }) {
	ctx, cancel := context.WithTimeout(ctx, calculation.RecalcTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			ps.Log.Error().Interface("panic", r).Str("stack", string(debug.Stack())).
				Msg("recalculation after a record posting panicked; carrying on")
		}
	}()
	if len(affected) == 0 {
		return
	}
	byRev := make(map[string][]string)
	for _, a := range affected {
		byRev[a.RevisionID] = append(byRev[a.RevisionID], a.MetricID)
	}
	sched := calculation.NewScheduler(ps.Log, calculation.NewStore(ps.db(ctx)))
	for revID, metricIDs := range byRev {
		if err := sched.RecalcAffected(ctx, modelID, revID, metricIDs); err != nil {
			ps.Log.Warn().Err(err).Str("model", modelID).Str("revision", revID).Msg("recalc after a record posting failed")
		}
	}
}

// recalcCells recalculates, per revision, from the input cells a posting
// changed: only the cells they reach (calculation.RecalcAffectedCells),
// not the whole of every metric reading the posted metric.
func (ps *Poster) recalcCells(ctx context.Context, modelID string, cells map[string][]calculation.ChangedCell) {
	if len(cells) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, calculation.RecalcTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			ps.Log.Error().Interface("panic", r).Str("stack", string(debug.Stack())).
				Msg("recalculation after a record posting panicked; carrying on")
		}
	}()
	sched := calculation.NewScheduler(ps.Log, calculation.NewStore(ps.db(ctx)))
	for revID, cs := range cells {
		if err := sched.RecalcAffectedCells(ctx, modelID, revID, cs); err != nil {
			ps.Log.Warn().Err(err).Str("model", modelID).Str("revision", revID).Msg("recalc after a record posting failed")
		}
	}
}

// pending marks the revisions formID's live mappings post into as
// awaiting a recalculation (calculation.RequestRecalc) and returns the func
// that marks them finished. A posting runs after its request answered,
// then recalculates what it posted into: the P&L of a model kept its old
// totals for half a minute after a ledger import, with nothing saying they
// were about to change (2026-10-20). The marks ride the returned context:
// once the posting knows the cells it changed (totals), it names them
// (narrowPending), so a grid read reports the recalculation only where it
// can reach what it shows.
func (ps *Poster) pending(ctx context.Context, formID string) (context.Context, func()) {
	mappings, err := ps.liveFormMappings(ctx, formID)
	if err != nil || len(mappings) == 0 {
		return ctx, func() {}
	}
	seqs := map[string]int64{}
	for _, m := range mappings {
		rev := ps.postingRevision(ctx, m)
		if _, done := seqs[rev]; rev == "" || done {
			continue
		}
		seq, err := calculation.RequestRecalcAwaitingPlan(ctx, ps.db(ctx), rev)
		if err != nil {
			ps.Log.Warn().Err(err).Str("revision", rev).Msg("record a pending recalculation")
			continue
		}
		seqs[rev] = seq
	}
	marked := context.WithValue(ctx, pendingKey{}, seqs)
	for rev, seq := range seqs {
		marked = calculation.WithPendingRecalc(marked, rev, seq)
	}
	return marked, func() {
		for rev, seq := range seqs {
			if err := calculation.RecalcFinished(context.WithoutCancel(ctx), ps.db(ctx), rev, seq); err != nil {
				ps.Log.Warn().Err(err).Str("revision", rev).Msg("record a finished recalculation")
			}
			if ps.RecalcDone != nil {
				ps.RecalcDone(context.WithoutCancel(ctx), rev)
			}
		}
	}
}

// pendingKey carries pending's marks (revision ID -> request) in a context.
type pendingKey struct{}

// narrowPending names, on ctx's pending marks, what the posting will
// recalculate: per revision its changed cells and the metrics it
// recalculates whole; nothing for a revision it changed nothing in.
func (ps *Poster) narrowPending(ctx context.Context, cells map[string][]calculation.ChangedCell, whole map[string][]string) {
	seqs, _ := ctx.Value(pendingKey{}).(map[string]int64)
	for rev, seq := range seqs {
		if err := calculation.NarrowRecalc(ctx, ps.db(ctx), rev, seq, calculation.CellsScope(cells[rev], whole[rev])); err != nil {
			ps.Log.Warn().Err(err).Str("revision", rev).Msg("name a pending recalculation's cells")
		}
	}
}

func isForeignKeyViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23503"
}

// MemberCache holds the members of the dimensions a file's records name,
// read once per dimension for the whole file.
type MemberCache struct {
	dims map[string]*dimMembers
	// choosable: the people each person field may name; inactiveCodes:
	// the members each dimension's keeping table marks inactive
	// (field_rules.go). Read on first use only.
	choosable     map[string][]Person
	inactiveCodes map[string]map[string]bool
}

type dimMembers struct {
	leaf    map[string]bool     // code → has no children
	byLabel map[string][]string // label → the codes of the members with it
	label   map[string]string   // code → label
	// periods: a time dimension's leaf periods, narrowest first, for a
	// field given a date (timedim.DayOf).
	periods []leafPeriod
}

// leafPeriod is a leaf member of a time dimension and the days it covers.
type leafPeriod struct {
	code       string
	start, end time.Time
}

// NewMemberCache is an empty MemberCache.
func NewMemberCache() *MemberCache { return &MemberCache{dims: map[string]*dimMembers{}} }

func (c *MemberCache) load(ctx context.Context, ps *Poster, dimID string) (*dimMembers, error) {
	if m, ok := c.dims[dimID]; ok {
		return m, nil
	}
	rows, err := ps.db(ctx).Query(ctx, `
		SELECT m.code, COALESCE(m.label, ''), NOT EXISTS (SELECT 1 FROM model.dimension_member c
		                           WHERE c.parent_member_id = m.id AND c.dimension_id = m.dimension_id)
		FROM model.dimension_member m
		WHERE m.dimension_id = $1::uuid AND NULLIF(btrim(m.formula),'') IS NULL`, dimID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := &dimMembers{leaf: map[string]bool{}, byLabel: map[string][]string{}, label: map[string]string{}}
	for rows.Next() {
		var code, label string
		var leaf bool
		if err := rows.Scan(&code, &label, &leaf); err != nil {
			return nil, err
		}
		m.leaf[code] = leaf
		if label != "" {
			m.byLabel[label] = append(m.byLabel[label], code)
			m.label[code] = label
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	prows, err := ps.db(ctx).Query(ctx, `
		SELECT m.code, m.period_start, m.period_end
		FROM model.dimension_member m
		WHERE m.dimension_id = $1::uuid AND m.period_start IS NOT NULL AND m.period_end IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM model.dimension_member c WHERE c.parent_member_id = m.id AND c.dimension_id = m.dimension_id)
		ORDER BY m.period_end - m.period_start, m.period_start`, dimID)
	if err != nil {
		return nil, err
	}
	defer prows.Close()
	for prows.Next() {
		var lp leafPeriod
		if err := prows.Scan(&lp.code, &lp.start, &lp.end); err != nil {
			return nil, err
		}
		m.periods = append(m.periods, lp)
	}
	if err := prows.Err(); err != nil {
		return nil, err
	}
	c.dims[dimID] = m
	return m, nil
}

// codeFor is the member code raw names in dimID: raw itself when a member
// has it as its code, else the code of the one member whose label it is
// exactly, else raw (no member: the caller says so).
func (c *MemberCache) codeFor(ctx context.Context, ps *Poster, dimID, raw string) (string, error) {
	m, err := c.load(ctx, ps, dimID)
	if err != nil {
		return "", err
	}
	if _, ok := m.leaf[raw]; ok {
		return raw, nil
	}
	if codes := m.byLabel[raw]; len(codes) == 1 {
		return codes[0], nil
	}
	// A date names the leaf period that holds it.
	if day, ok := timedim.DayOf(raw); ok {
		for _, p := range m.periods {
			if !day.Before(p.start) && !day.After(p.end) {
				return p.code, nil
			}
		}
	}
	return raw, nil
}

// AccessView is one person's access rules over one table's revision,
// resolved to the member codes and metric names records hold.
type AccessView struct {
	// hiddenCodes: dimension id → member code → hidden from the person,
	// by a rule of its own or of an ancestor.
	hiddenCodes map[string]map[string]bool
	// readCodes: dimension id → member code → read-only for the person (a
	// rule of the member's own; "read" does not cascade).
	readCodes map[string]map[string]bool
	// metricAccess: metric id → "hidden" or "read".
	metricAccess map[string]string
	// hiddenMetricNames: the names and labels of the metrics of the table's
	// revision hidden from the person.
	hiddenMetricNames []string
	// admin: the person administers the table's application (SetAdmin);
	// heldRoles: which of the roles the table's transitions name they hold
	// (field_rules.go). Both only matter to a table with transitions.
	admin     bool
	heldRoles map[string]bool
}

// NarrowsForm reports whether the view keeps any member of form's
// dimension fields from the person — read-only or hidden: some record of
// the table is then not theirs to change.
func (v *AccessView) NarrowsForm(form *crudapp.FormDef) bool {
	if v == nil {
		return false
	}
	for _, f := range form.Fields {
		if f.DimensionID == "" {
			continue
		}
		if len(v.readCodes[f.DimensionID]) > 0 || len(v.hiddenCodes[f.DimensionID]) > 0 {
			return true
		}
	}
	return false
}

// AccessViewFor resolves userID's access rules against form's revision.
// It fails closed: an unreadable rule set is an error, not "no rules".
func (ps *Poster) AccessViewFor(ctx context.Context, userID string, form *crudapp.FormDef) (*AccessView, error) {
	v := &AccessView{hiddenCodes: map[string]map[string]bool{}, readCodes: map[string]map[string]bool{}, metricAccess: map[string]string{}}
	var formRevision string
	if err := ps.db(ctx).QueryRow(ctx,
		`SELECT COALESCE(revision_id::text, '') FROM model.form_def WHERE id=$1::uuid`, form.ID,
	).Scan(&formRevision); err != nil {
		return nil, fmt.Errorf("resolve table revision: %w", err)
	}
	dimRules, metricRules, err := writeguard.RuleMaps(ctx, ps.db(ctx), userID, formRevision)
	if err != nil {
		return nil, err
	}
	maps.Copy(v.metricAccess, metricRules)
	if len(dimRules) > 0 {
		rows, err := ps.db(ctx).Query(ctx, `
			SELECT m.id::text, m.dimension_id::text, m.code, COALESCE(m.parent_member_id::text,'')
			FROM model.dimension_member m JOIN model.dimension_def d ON d.id = m.dimension_id
			WHERE d.model_id = $1::uuid`, form.ModelID)
		if err != nil {
			return nil, err
		}
		type memberRow struct{ id, dimID, code, parentID string }
		var members []memberRow
		edges := make([]writeguard.MemberEdge, 0, 256)
		for rows.Next() {
			var mr memberRow
			if err := rows.Scan(&mr.id, &mr.dimID, &mr.code, &mr.parentID); err != nil {
				rows.Close()
				return nil, err
			}
			members = append(members, mr)
			edges = append(edges, writeguard.MemberEdge{ID: mr.id, ParentID: mr.parentID, DimID: mr.dimID})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		// A rule on a member reaches every member under it, a child
		// dimension's included (a territory under a read-only region).
		writeguard.Cascade(edges, dimRules)
		mark := func(m map[string]map[string]bool, dimID, code string) {
			if m[dimID] == nil {
				m[dimID] = map[string]bool{}
			}
			m[dimID][code] = true
		}
		for _, mr := range members {
			switch dimRules[mr.id] {
			case "hidden":
				mark(v.hiddenCodes, mr.dimID, mr.code)
			case "read":
				mark(v.readCodes, mr.dimID, mr.code)
			}
		}
	}
	var hiddenMetrics []string
	for id, access := range metricRules {
		if access == "hidden" {
			hiddenMetrics = append(hiddenMetrics, id)
		}
	}
	if len(hiddenMetrics) > 0 {
		rows, err := ps.db(ctx).Query(ctx, `SELECT name, COALESCE(label, '') FROM model.metric_def WHERE id::text = ANY($1)`, hiddenMetrics)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name, label string
			if err := rows.Scan(&name, &label); err != nil {
				rows.Close()
				return nil, err
			}
			v.hiddenMetricNames = append(v.hiddenMetricNames, name)
			if label != "" && label != name {
				v.hiddenMetricNames = append(v.hiddenMetricNames, label)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if err := ps.resolveTransitionRoles(ctx, v, userID, form); err != nil {
		return nil, err
	}
	return v, nil
}

// Visibility is which of form's records userID sees: none outside their
// reach; only their own in a table showing each person their own, unless
// they administer it (admin); and never one naming a member or metric hidden
// from them. Coarser than redacting one field: the whole record is
// withheld, as the grid withholds a hidden row.
func (v *AccessView) Visibility(form *crudapp.FormDef, reach, admin bool, userID string) crudapp.Visibility {
	vis := crudapp.Visibility{Nothing: !reach}
	if form.OwnRecordsOnly && !admin {
		vis.OwnerID = userID
		if vis.OwnerID == "" {
			vis.Nothing = true
		}
	}
	// An open table (record_scope "open", migration 193): members' access
	// rules do not narrow its records; a metric field hidden from the
	// person stays withheld.
	open := form.IsOpen()
	// A table keeping a dimension: a record is the member its code names,
	// hidden with it.
	if form.KeepsDimension() && !open {
		if codes := v.hiddenCodes[form.KeepsDimensionID]; len(codes) > 0 {
			vis.HiddenCodes = map[string][]string{form.CodeField().Name: slices.Sorted(maps.Keys(codes))}
		}
	}
	for _, f := range form.Fields {
		switch {
		case f.Type == "dimension" && f.DimensionID != "":
			if codes := v.hiddenCodes[f.DimensionID]; len(codes) > 0 && !open {
				if vis.HiddenCodes == nil {
					vis.HiddenCodes = map[string][]string{}
				}
				vis.HiddenCodes[f.Name] = slices.Sorted(maps.Keys(codes))
			}
		case f.Type == "metric" && f.MetricID != "":
			if v.metricAccess[f.MetricID] == "hidden" {
				vis.WithheldFields = append(vis.WithheldFields, f.Name)
			}
		case f.Type == "metric":
			if len(v.hiddenMetricNames) > 0 {
				if vis.HiddenNames == nil {
					vis.HiddenNames = map[string][]string{}
				}
				vis.HiddenNames[f.Name] = v.hiddenMetricNames
			}
		}
	}
	return vis
}

// maxLinkDepth bounds how far VisibilityFor follows tables naming the
// members other tables keep (a task names a deal, which names an account).
const maxLinkDepth = 4

// VisibilityFor is which of form's records userID sees (AccessView.Visibility),
// and beyond it: a record that belongs to a record userID does not see is
// withheld too — a manager kept from an account sees neither its deals nor
// those deals' tasks. A record belongs to the record a dimension field of it
// names, of a dimension a table keeps, when that field's delete rule is block
// or cascade; a field emptied when its record is deleted (clear) is a mere
// reference — a deal stays visible when its primary contact has moved to an
// account hidden from the person. view is userID's access view of form's
// revision.
func (ps *Poster) VisibilityFor(ctx context.Context, view *AccessView, form *crudapp.FormDef, reach, admin bool, userID string) (crudapp.Visibility, error) {
	return ps.linkedVisibility(ctx, view, form, reach, admin, userID, map[string]bool{form.ID: true})
}

func (ps *Poster) linkedVisibility(ctx context.Context, view *AccessView, form *crudapp.FormDef, reach, admin bool, userID string, seen map[string]bool) (crudapp.Visibility, error) {
	vis := view.Visibility(form, reach, admin, userID)
	if vis.Nothing || len(seen) > maxLinkDepth || form.IsOpen() {
		return vis, nil
	}
	keepers, err := ps.KeepersOf(ctx, form)
	if err != nil || len(keepers) == 0 {
		return vis, err
	}
	store := crudapp.NewStore(ps.db(ctx))
	for _, f := range form.Fields {
		keeper := keepers[f.DimensionID]
		// A field naming several members refers to them; the record is no
		// member's own (a deal is not its contacts').
		if f.Type != "dimension" || keeper == nil || seen[keeper.ID] || f.DeleteRule() == crudapp.OnDeleteClear || f.Multiple {
			continue
		}
		next := maps.Clone(seen)
		next[keeper.ID] = true
		kvis, err := ps.linkedVisibility(ctx, view, keeper, reach, admin, userID, next)
		if err != nil {
			return vis, err
		}
		withheld, err := store.WithheldCodes(ctx, keeper, kvis)
		if err != nil {
			return vis, err
		}
		if len(withheld) == 0 {
			continue
		}
		if vis.HiddenCodes == nil {
			vis.HiddenCodes = map[string][]string{}
		}
		merged := append(slices.Clone(vis.HiddenCodes[f.Name]), withheld...)
		slices.Sort(merged)
		vis.HiddenCodes[f.Name] = slices.Compact(merged)
	}
	return vis, nil
}

// KeepersOf maps each dimension form's dimension fields name to the table
// keeping its members, for the dimensions a table keeps (none for most).
func (ps *Poster) KeepersOf(ctx context.Context, form *crudapp.FormDef) (map[string]*crudapp.FormDef, error) {
	if !form.ModelKeeps && !form.KeepsDimension() {
		return nil, nil
	}
	var dims []string
	for _, f := range form.Fields {
		if f.Type == "dimension" && f.DimensionID != "" {
			dims = append(dims, f.DimensionID)
		}
	}
	if len(dims) == 0 {
		return nil, nil
	}
	// Kept in memory for reads (internal/readmem): a records read asked 15
	// times.
	db := ps.db(ctx)
	ids, err := readmem.Defs(ctx, db, form.ModelID, "keepers of", dims, func() ([]string, error) {
		rows, err := db.Query(ctx,
			`SELECT id::text FROM model.form_def WHERE keeps_dimension_id = ANY($1::uuid[])`, dims)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}, slices.Clone)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	store := crudapp.NewStore(ps.db(ctx))
	out := map[string]*crudapp.FormDef{}
	for _, id := range ids {
		k, err := store.GetForm(ctx, id)
		if err != nil {
			return nil, err
		}
		if k.KeepsDimension() {
			out[k.KeepsDimensionID] = k
		}
	}
	return out, nil
}

// ReadOnlyCode reports whether member code of dimension dimID is read-only
// for the view's person.
func (v *AccessView) ReadOnlyCode(dimID, code string) bool { return v.readCodes[dimID][code] }

// HiddenCode reports whether member code of dimension dimID is hidden from
// the view's person.
func (v *AccessView) HiddenCode(dimID, code string) bool { return v.hiddenCodes[dimID][code] }

// ReadOnlyMember is the label of a field of form whose value in data is a
// member read-only for the view's person ("" when none is): in a table
// everyone edits, such a record is theirs to see, not to change.
func (v *AccessView) ReadOnlyMember(form *crudapp.FormDef, data map[string]any) string {
	// In an open table a record naming a member hidden from the person is
	// theirs to see, not to change, as one naming a read-only member is: its
	// save would post where they may not write.
	open := form.IsOpen()
	if len(v.readCodes) == 0 && (!open || len(v.hiddenCodes) == 0) {
		return ""
	}
	not := func(dimID, code string) bool {
		return v.readCodes[dimID][code] || open && v.hiddenCodes[dimID][code]
	}
	if form.KeepsDimension() {
		if code := form.MemberCode(data); code != "" && not(form.KeepsDimensionID, code) {
			return firstNonEmpty(form.CodeField().Label, form.CodeField().Name)
		}
	}
	for _, f := range form.Fields {
		if f.Type != "dimension" || f.DimensionID == "" {
			continue
		}
		for _, s := range crudapp.FieldValues(f, data[f.Name]) {
			if not(f.DimensionID, s) {
				return firstNonEmpty(f.Label, f.Name)
			}
		}
	}
	return ""
}

// FieldProblem is a value a record may not hold.
type FieldProblem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// RecordValueProblems checks the values a record of form saved by the
// view's person will hold, and puts each in its stored form (a number
// typed as text becomes a number). current is the record's data before the
// save (nil for a new record): a value the save leaves as it was is not
// checked again, so a record holding a value its table no longer allows
// can still have its other fields or its status changed. required checks
// that every required field has a value. leaves caches each dimension's
// members across a file import (NewMemberCache).
func (ps *Poster) RecordValueProblems(ctx context.Context, view *AccessView, form *crudapp.FormDef, current, data map[string]any, required bool, leaves *MemberCache) ([]FieldProblem, error) {
	var problems []FieldProblem
	bad := func(f crudapp.FormField, format string, args ...any) {
		problems = append(problems, FieldProblem{Field: f.Name, Message: fmt.Sprintf(format, args...)})
	}
	var metricNames map[string]bool // the table's revision's input metrics, by name and label
	for _, f := range form.Fields {
		if f.Type == crudapp.FieldAutoCode || f.Type == crudapp.FieldStatus {
			continue
		}
		label := firstNonEmpty(f.Label, f.Name)
		v, has := data[f.Name]
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			delete(data, f.Name)
			v, has = nil, false
		}
		if f.Code {
			if saved, _ := current[f.Name].(string); saved != "" {
				continue // a saved code stays (crudapp.KeepServerValues)
			}
			if p, err := ps.typedCodeProblem(ctx, form, f, v); err != nil {
				return nil, err
			} else if p != "" {
				bad(f, "%s", p)
				continue
			}
			data[f.Name] = strings.TrimSpace(fmt.Sprint(v))
			continue
		}
		if f.Multiple && f.Type == "dimension" && f.DimensionID != "" {
			codes, msgs, err := ps.multipleValue(ctx, view, form, f, current, v, leaves)
			if err != nil {
				return nil, err
			}
			for _, m := range msgs {
				bad(f, "%s", m)
			}
			if len(codes) == 0 {
				delete(data, f.Name)
				if required && f.Required && len(msgs) == 0 {
					bad(f, "%s is required: name at least one", label)
				}
				continue
			}
			list := make([]any, len(codes))
			for i, c := range codes {
				list[i] = c
			}
			data[f.Name] = list
			continue
		}
		if v == nil {
			if has {
				delete(data, f.Name)
			}
			if required && f.Required {
				bad(f, "%s is required", label)
			}
			continue
		}
		if old, ok := current[f.Name]; ok && current != nil && sameValue(old, v) {
			continue
		}
		switch {
		case f.Type == "number", f.Type == "metric" && f.MetricID != "":
			n, ok := numberOf(v)
			if !ok {
				bad(f, "%s is a number, not %v", label, v)
				continue
			}
			data[f.Name] = n
			if f.Type == "metric" && view.metricAccess[f.MetricID] == "hidden" {
				bad(f, "%s is not a field you can fill in", label)
			}
			if msg := crudapp.NumberRefusal(f, n); msg != "" {
				bad(f, "%s", msg)
			}
		case f.Type == "boolean":
			switch t := v.(type) {
			case bool:
			case string:
				b, err := strconv.ParseBool(strings.TrimSpace(t))
				if err != nil {
					bad(f, "%s is true or false, not %q", label, t)
					continue
				}
				data[f.Name] = b
			default:
				bad(f, "%s is true or false", label)
			}
		case f.Type == "date":
			s, _ := v.(string)
			day, ok := parseRecordDate(s)
			if !ok {
				bad(f, "%s is a date (YYYY-MM-DD), not %v", label, v)
				continue
			}
			data[f.Name] = day
		case f.Type == "select":
			s := fmt.Sprintf("%v", v)
			if len(f.Options) > 0 && !slices.Contains(f.Options, s) {
				bad(f, "%q is not one of the choices of %s", s, label)
			}
		case f.Type == crudapp.FieldURL:
			u, ok := crudapp.NormalizeURL(fmt.Sprintf("%v", v))
			if !ok {
				bad(f, "%s is a link (https://…), not %v", label, v)
				continue
			}
			data[f.Name] = u
		case f.Type == crudapp.FieldPerson:
			id, msg, err := ps.personValue(ctx, form, f, v, leaves)
			if err != nil {
				return nil, err
			}
			if msg != "" {
				bad(f, "%s", msg)
				continue
			}
			data[f.Name] = id
		case f.Type == "dimension" && f.DimensionID != "":
			raw := fmt.Sprintf("%v", v)
			// A member is named by its code, or by its label when no code
			// is the text and exactly one member's label is: a business
			// user's file names members as people read them ("EdTech
			// revenue"), and every loader needed a label → code map kept in
			// step with the dimension (2026-10-20).
			code, err := leaves.codeFor(ctx, ps, f.DimensionID, raw)
			if err != nil {
				return nil, err
			}
			// A member hidden from the person is no member to them: the
			// message is the one an unknown code gets, confirming nothing.
			if view.hiddenCodes[f.DimensionID][code] {
				bad(f, "%q is not a member of %s (no member has this code or label)", raw, label)
				continue
			}
			msg, err := ps.FormMemberProblem(ctx, f, code, leaves)
			if err != nil {
				return nil, err
			}
			if msg != "" {
				bad(f, "%s", msg)
			} else if off, err := leaves.inactive(ctx, ps, form, f.DimensionID, code); err != nil {
				return nil, err
			} else if off {
				bad(f, "%q is inactive: it stays on the records that name it and is not chosen for others", raw)
			}
			data[f.Name] = code
		case f.Type == "metric":
			name := fmt.Sprintf("%v", v)
			if metricNames == nil {
				var err error
				if metricNames, err = ps.tableInputMetrics(ctx, form); err != nil {
					return nil, err
				}
			}
			if !metricNames[name] || slices.Contains(view.hiddenMetricNames, name) {
				bad(f, "%q is not an input metric this table's %s can name", name, label)
			}
		}
	}
	// Fields filled in together: either holding a value asks for both.
	if required {
		for _, f := range form.Fields {
			if f.RequiredWith == "" {
				continue
			}
			other := form.Field(f.RequiredWith)
			if other == nil {
				continue
			}
			if hasValue(data[f.Name]) != hasValue(data[other.Name]) {
				missing, filled := f, *other
				if hasValue(data[f.Name]) {
					missing, filled = *other, f
				}
				bad(missing, "%s is required when %s is filled in", firstNonEmpty(missing.Label, missing.Name), firstNonEmpty(filled.Label, filled.Name))
			}
		}
		for _, p := range crudapp.RequiredWhenMissing(form, data, leaves.valueLabel(ctx, ps)) {
			problems = append(problems, FieldProblem{Field: p.Field, Message: p.Message})
		}
	}
	// The table's field rules (crudapp/field_rules.go): moves, locks and
	// stamped dates. A table without them is left as it was.
	if form.HasFieldRules() {
		for _, p := range crudapp.RuleProblems(form, current, data, view.Holds, leaves.valueLabel(ctx, ps)) {
			problems = append(problems, FieldProblem{Field: p.Field, Message: p.Message})
		}
		crudapp.ApplyStamps(form, current, data, time.Now().UTC().Format("2006-01-02"))
	}
	return problems, nil
}

func hasValue(v any) bool {
	if v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	if list, ok := v.([]any); ok {
		return len(list) > 0
	}
	return true
}

// multipleItems are the members a value for a field holding several names:
// a list (the console, the API), or text a file's cell holds, its members
// apart by ";" or a new line ("Chloe Andersen; Omar Okonkwo") — a comma
// stays inside a label ("Smith, John").
func multipleItems(v any) []string {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		var out []string
		for _, part := range strings.FieldsFunc(t, func(r rune) bool { return r == ';' || r == '\n' || r == '\r' }) {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return crudapp.FieldValues(crudapp.FormField{Multiple: true}, v)
}

// multipleValue checks a value of f, a dimension field holding several
// members, as a single one is checked member by member, and gives the codes
// it stores (in the order named, each once). A member the record held
// before the save is not checked again: a member made inactive since stays
// on the records naming it.
func (ps *Poster) multipleValue(ctx context.Context, view *AccessView, form *crudapp.FormDef, f crudapp.FormField, current map[string]any, v any, leaves *MemberCache) ([]string, []string, error) {
	label := firstNonEmpty(f.Label, f.Name)
	held := map[string]bool{}
	if current != nil {
		for _, c := range crudapp.FieldValues(f, current[f.Name]) {
			held[c] = true
		}
	}
	var codes, msgs []string
	seen := map[string]bool{}
	for _, raw := range multipleItems(v) {
		code := raw
		if !held[raw] {
			c, err := leaves.codeFor(ctx, ps, f.DimensionID, raw)
			if err != nil {
				return nil, nil, err
			}
			code = c
		}
		if seen[code] {
			continue
		}
		seen[code] = true
		if held[code] {
			codes = append(codes, code)
			continue
		}
		// A member hidden from the person is no member to them: the message
		// is the one an unknown code gets, confirming nothing.
		if view.hiddenCodes[f.DimensionID][code] {
			msgs = append(msgs, fmt.Sprintf("%q is not a member of %s (no member has this code or label)", raw, label))
			continue
		}
		msg, err := ps.FormMemberProblem(ctx, f, code, leaves)
		if err != nil {
			return nil, nil, err
		}
		if msg != "" {
			msgs = append(msgs, msg)
			continue
		}
		if off, err := leaves.inactive(ctx, ps, form, f.DimensionID, code); err != nil {
			return nil, nil, err
		} else if off {
			msgs = append(msgs, fmt.Sprintf("%q is inactive: it stays on the records that name it and is not chosen for others", raw))
			continue
		}
		codes = append(codes, code)
	}
	return codes, msgs, nil
}

// tableInputMetrics are the names and labels of the input metrics of
// form's revision: what a metric field chosen by name may hold.
func (ps *Poster) tableInputMetrics(ctx context.Context, form *crudapp.FormDef) (map[string]bool, error) {
	rows, err := ps.db(ctx).Query(ctx, `
		SELECT md.name, COALESCE(md.label, '') FROM model.metric_def md
		JOIN model.form_def fd ON fd.model_id = md.model_id
		WHERE fd.id = $1::uuid AND md.is_input
		  AND (fd.revision_id IS NULL OR md.revision_id IS NULL OR md.revision_id = fd.revision_id)`, form.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name, label string
		if err := rows.Scan(&name, &label); err != nil {
			return nil, err
		}
		out[name] = true
		if label != "" {
			out[label] = true
		}
	}
	return out, rows.Err()
}

// recordDateLayouts are the ways a date is written that a record's date
// field takes — the date picker's, and what a spreadsheet shows — stored as
// YYYY-MM-DD. A date with slashes reads month first, one with dots day
// first, as the spreadsheets that show them do.
var recordDateLayouts = []string{
	"2006-01-02", time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006/01/02",
	"1/2/2006", "1/2/06", "2.1.2006", "02.01.2006", "2 Jan 2006", "Jan 2, 2006", "2-Jan-2006", "2-Jan-06",
}

// parseRecordDate is s as a record's date (YYYY-MM-DD).
func parseRecordDate(s string) (string, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range recordDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02"), true
		}
	}
	return "", false
}

func numberOf(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case json.Number:
		n, err := t.Float64()
		return n, err == nil
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return n, err == nil
	}
	return 0, false
}

func sameValue(a, b any) bool {
	an, aok := numberOf(a)
	bn, bok := numberOf(b)
	if aok && bok {
		return an == bn
	}
	return fmt.Sprintf("%v", a) == fmt.Sprintf("%v", b)
}

// formMapping is a live mapping of a table's records into a metric.
type formMapping struct {
	id, sourceField, targetMetricID string
	aggregation                     string                 // "count" counts records, whatever the field holds
	rowFilter                       []crudapp.RowCondition // a record failing it posts nothing (migration 161)
	postingStatuses                 []string
	dimMappings                     map[string]string // dimension id → field name
	modelID, revisionID             string            // revisionID "" for a revision-global mapping
	// textTarget: the metric is a text metric, which takes the field's text
	// (migration 194) unless the mapping counts records.
	textTarget bool
	// picklistTarget: the metric is a pick-list, which takes the member the
	// field names, stored as its key (formula.PicklistKey).
	picklistTarget bool
}

// setTarget records what the target metric's format makes the mapping
// post.
func (m *formMapping) setTarget(format string) {
	m.textTarget = format == "text"
	m.picklistTarget = format == "picklist"
}

// liveFormMappings lists formID's live mappings.
func (ps *Poster) liveFormMappings(ctx context.Context, formID string) ([]formMapping, error) {
	rows, err := ps.db(ctx).Query(ctx, `
		SELECT m.id::text, m.source_field, m.target_metric_id::text, COALESCE(m.aggregation,''), m.row_filter, m.posting_statuses, m.dimension_mappings,
		       m.model_id::text, COALESCE(m.revision_id::text,''),
		       COALESCE((SELECT md.format FROM model.metric_def md WHERE md.id = m.target_metric_id), '')
		FROM model.form_metric_mapping m
		WHERE m.form_id=$1::uuid AND m.live_posting = TRUE
		  -- Only a mapping of the table's own model into one of its metrics:
		  -- one naming another model's table or metric posts nothing.
		  AND m.model_id = (SELECT fd.model_id FROM model.form_def fd WHERE fd.id = m.form_id)
		  AND EXISTS (SELECT 1 FROM model.metric_def md WHERE md.id = m.target_metric_id AND md.model_id = m.model_id)
		ORDER BY m.created_at, m.id`, formID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []formMapping
	for rows.Next() {
		var m formMapping
		var dimRaw, filterRaw []byte
		var format string
		if err := rows.Scan(&m.id, &m.sourceField, &m.targetMetricID, &m.aggregation, &filterRaw, &m.postingStatuses, &dimRaw, &m.modelID, &m.revisionID, &format); err != nil {
			return nil, err
		}
		m.setTarget(format)
		_ = json.Unmarshal(dimRaw, &m.dimMappings)
		_ = json.Unmarshal(filterRaw, &m.rowFilter)
		out = append(out, m)
	}
	return out, rows.Err()
}

// postsAt reports whether a record in status posts through m, in a table
// whose records have a status (hasStatus): a record without one — every
// record of a table without a status field — always does.
func (m formMapping) postsAt(hasStatus bool, status string) bool {
	return !hasStatus || status == "" || slices.Contains(m.postingStatuses, status)
}

// value is the amount data holds in m's source field. A count posts every
// record whose field holds anything — a period, an account code, a name —
// as 1 (2026-11-07: an AI-built check counted the GL, sales, operations and
// balance-sheet records of each month by their period field, a month code,
// and every record was skipped as "not a number", so each import read
// MISSING though all were loaded).
func (m formMapping) value(data map[string]any) (float64, bool) {
	// A record its row filter leaves out posts nothing, like one with no
	// value: a change that takes it out of the filter retracts its posting.
	if !crudapp.RowFilterMatches(m.rowFilter, data) {
		return 0, false
	}
	if m.aggregation == "count" {
		// A count naming no field counts every record (2026-12-12: it
		// counted none, and Sync said nothing was skipped).
		if m.sourceField == "" {
			return 1, true
		}
		v, ok := data[m.sourceField]
		return 1, ok && v != nil && strings.TrimSpace(fmt.Sprint(v)) != ""
	}
	switch v := data[m.sourceField].(type) {
	case float64:
		return v, true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	case int:
		return float64(v), true
	case string:
		// A date posts as the serial a date-format cell stores (DATE()'s):
		// a restaurant's opening date travels from its record into the
		// grid instead of being typed there again (2026-10-31).
		if iso, ok := parseRecordDate(v); ok {
			return formula.DateSerial(iso)
		}
	}
	return 0, false
}

// members is the {dimension id: member code} coordinate data names for m.
// A date (YYYY-MM-DD) mapped to a time dimension names the period holding
// it (period, when not nil): a deal's close date posts into its month.
func (m formMapping) members(data map[string]any, period periodOf) map[string]string {
	out := map[string]string{}
	for dimID, fieldName := range m.dimMappings {
		if fv, ok := data[fieldName]; ok && fv != nil {
			code := fmt.Sprintf("%v", fv)
			if period != nil {
				if p, ok := period(dimID, code); ok {
					code = p
				}
			}
			out[dimID] = code
		}
	}
	return out
}

// emptyDims are the dimensions m maps whose field data leaves empty
// (absent, null or blank), sorted: a record holding a value has no full
// coordinate without them.
func (m formMapping) emptyDims(data map[string]any) []string {
	var out []string
	for dimID, fieldName := range m.dimMappings {
		if !hasValue(data[fieldName]) {
			out = append(out, dimID)
		}
	}
	slices.Sort(out)
	return out
}

// periodOf names the period of time dimension dimID that holds a date
// value, false when value is not a date or the dimension has no period
// holding it (a dimension that is not a time dimension has none).
type periodOf func(dimID, value string) (string, bool)

// datedMember is a time dimension's period: its code and first and last
// days.
type datedMember struct {
	code       string
	start, end time.Time
}

// periodResolver is a periodOf reading each dimension's periods once, and
// only when a value is a date: a coordinate that is already a member code
// (2026-11) costs nothing.
func (ps *Poster) periodResolver(ctx context.Context) periodOf {
	return periodResolverOn(ctx, ps.db(ctx))
}

// periodResolverOn is periodResolver reading through db: a pool, or the
// transaction an AI Developer proposal is checked in.
func periodResolverOn(ctx context.Context, db writeguard.ReadDB) periodOf {
	periods := map[string][]datedMember{}
	loaded := map[string]bool{}
	return func(dimID, value string) (string, bool) {
		if len(value) != 10 {
			return "", false
		}
		day, err := time.Parse("2006-01-02", value)
		if err != nil {
			return "", false
		}
		if !loaded[dimID] {
			loaded[dimID] = true
			rows, err := db.Query(ctx, `
				SELECT code, period_start, period_end FROM model.dimension_member
				WHERE dimension_id = $1::uuid AND period_start IS NOT NULL
				ORDER BY period_end - period_start, time_index`, dimID)
			if err != nil {
				return "", false
			}
			for rows.Next() {
				var dm datedMember
				if rows.Scan(&dm.code, &dm.start, &dm.end) == nil {
					periods[dimID] = append(periods[dimID], dm)
				}
			}
			rows.Close()
		}
		// The shortest period holding the day: a daily dimension's day, a
		// monthly one's month.
		for _, p := range periods[dimID] {
			if !day.Before(p.start) && !day.After(p.end) {
				return p.code, true
			}
		}
		return "", false
	}
}

// postingRevision is the revision m posts into: its own, or for a
// revision-global (legacy) mapping the model's active revision, else its
// most recent one.
func (ps *Poster) postingRevision(ctx context.Context, m formMapping) string {
	if m.revisionID != "" {
		return m.revisionID
	}
	var rev string
	_ = ps.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(
			m.active_revision_id::text,
			(SELECT s.id::text FROM model.revision s WHERE s.model_id=m.id ORDER BY s.created_at DESC LIMIT 1)
		) FROM core.model m WHERE m.id=$1::uuid`, m.modelID,
	).Scan(&rev)
	return rev
}

// plannedPosting is what a record posts through one mapping.
type plannedPosting struct {
	value   float64
	text    string // into a text metric: the field's text (value 0)
	members map[string]string
}

// planned is what a record (status, data) posts through m; nil when it
// posts nothing. anyStatus asks what it posts in whichever status m posts
// in: what it will post once approved, for a draft.
func (m formMapping) planned(hasStatus bool, status string, data map[string]any, anyStatus bool, period periodOf) *plannedPosting {
	if data == nil {
		return nil
	}
	if anyStatus {
		if hasStatus && len(m.postingStatuses) == 0 {
			return nil
		}
	} else if !m.postsAt(hasStatus, status) {
		return nil
	}
	v, text, ok := m.posting(data)
	if !ok {
		return nil
	}
	return &plannedPosting{value: v, text: text, members: m.members(data, period)}
}

func samePosting(a, b *plannedPosting) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.value == b.value && a.text == b.text && maps.Equal(a.members, b.members)
}

// posting is what data posts through m: a number, or into a text metric the
// field's text — a reason, an owner, a status word — with value 0, as a
// text cell is stored (migration 111). ok is false when it posts nothing.
// Before 2026-11-21 a text field posted nothing at all, and a mapping of
// one saved without a word (value).
//
// Into a pick-list metric a record posts the member its dimension field
// names, as the key a pick-list cell stores (2026-12-12: it posted nothing,
// so a record's status could not reach a formula). A record its row filter
// leaves out posts nothing into either: a text posting used to ignore the
// filter.
func (m formMapping) posting(data map[string]any) (float64, string, bool) {
	if (m.textTarget || m.picklistTarget) && m.aggregation != "count" {
		if !crudapp.RowFilterMatches(m.rowFilter, data) {
			return 0, "", false
		}
		t := postedText(data[m.sourceField])
		if m.picklistTarget {
			return formula.PicklistKey(t), "", t != ""
		}
		return 0, t, t != ""
	}
	v, ok := m.value(data)
	return v, "", ok
}

// postedText is a field value as the text a text metric holds.
func postedText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	return string(b)
}

// RecordState is a record's status and data after a change.
type RecordState struct {
	Status string
	Data   map[string]any
}

// PostingRefusal says why a change to record recordID of form ("" for a
// record being created) that leaves it as `to` (nil for a record being
// deleted) may not go ahead: every posting the record will hold must be in a
// cell creatorID — its creator — may write. For a record that stays, that is
// what it posts in any status its mappings post in, so a draft that could
// never post is refused when it is saved rather than dropped when it is
// approved; for a deleted one, the postings it withdraws. What the record
// posts now is read from its posting rows, and a posting the change leaves
// as it is is not checked again. forYou says the creator is the caller,
// which the message says. It answers the status code and message of the
// first refusal, or 0 and "" when the change may go ahead.
func (ps *Poster) PostingRefusal(ctx context.Context, creatorID string, forYou bool, form *crudapp.FormDef, recordID string, to *RecordState) (int, string, error) {
	tp, err := ps.newTablePosting(ctx, form)
	if err != nil {
		return 0, "", err
	}
	return ps.postingRefusal(ctx, tp, creatorID, forYou, recordID, to)
}

// PostingChecks checks the postings of the records of one request (POST
// /api/records/delete, the AI Developer's delete_records) as an import
// checks its rows: with one tablePosting per table, so what a check reads
// serves the records after it. Checked one by one, a delete of 108 progress
// reports spent 3.7 s, 35 ms a record, in setting up and reading again
// what the record before had (2026-12-12). Not safe for concurrent use.
type PostingChecks struct {
	ps     *Poster
	tables map[string]*tablePosting
	// fresh checks each record's cells again: the request deletes between
	// its checks, and a delete may change what a cell's check finds.
	fresh   bool
	preload map[string]bool // table id + user whose rules are read
}

// NewPostingChecks starts the posting checks of one request. fresh is for
// checks between deletes: a cell checked for one record is checked again
// for the next; what the definitions and access rules say is read once.
func (ps *Poster) NewPostingChecks(fresh bool) *PostingChecks {
	return &PostingChecks{ps: ps, tables: map[string]*tablePosting{}, fresh: fresh, preload: map[string]bool{}}
}

// Refusal is PostingRefusal for a record of the request.
func (c *PostingChecks) Refusal(ctx context.Context, creatorID string, forYou bool, form *crudapp.FormDef, recordID string, to *RecordState) (int, string, error) {
	tp := c.tables[form.ID]
	if tp == nil {
		var err error
		if tp, err = c.ps.newTablePosting(ctx, form); err != nil {
			return 0, "", err
		}
		c.tables[form.ID] = tp
	}
	// The creator's access rules at once, as a cell batch reads them —
	// when the table posts into one revision only: a memo's rules are
	// one revision's.
	if key := form.ID + "\x1f" + creatorID; !c.preload[key] {
		c.preload[key] = true
		if rev := tp.singleRevision(); rev != "" {
			if err := tp.memo.PreloadRules(ctx, c.ps.db(ctx), creatorID, rev); err != nil {
				return 0, "", err
			}
		}
	}
	if c.fresh {
		clear(tp.refusals)
	}
	return c.ps.postingRefusal(ctx, tp, creatorID, forYou, recordID, to)
}

// singleRevision is the revision every mapping of tp posts into, "" when
// they post into several or there is none.
func (tp *tablePosting) singleRevision() string {
	rev := ""
	for i, r := range tp.revisions {
		if r == "" || (i > 0 && r != rev) {
			return ""
		}
		rev = r
	}
	return rev
}

// postingRefusal is PostingRefusal with what tp has read and checked
// already: an import checks each of its rows with one tablePosting.
func (ps *Poster) postingRefusal(ctx context.Context, tp *tablePosting, creatorID string, forYou bool, recordID string, to *RecordState) (int, string, error) {
	if len(tp.mappings) == 0 {
		return 0, "", nil
	}
	posted := map[string]*plannedPosting{}
	if recordID != "" {
		rows, err := ps.db(ctx).Query(ctx, `
			SELECT mapping_id::text, dim_members, COALESCE(posted_value, 0)::float8, COALESCE(posted_text, '')
			FROM runtime.form_record_posting WHERE form_record_id = $1::uuid`, recordID)
		if err != nil {
			return 0, "", err
		}
		for rows.Next() {
			var id string
			var raw []byte
			p := &plannedPosting{}
			if err := rows.Scan(&id, &raw, &p.value, &p.text); err != nil {
				rows.Close()
				return 0, "", err
			}
			_ = json.Unmarshal(raw, &p.members)
			posted[id] = p
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, "", err
		}
	}
	if to != nil {
		// Checked before what the record posts already: a record that
		// posted at a partial coordinate before the rule is not saved again
		// as it is.
		if field, msg := tp.emptyMappedField(recordID, to); field != "" {
			return http.StatusBadRequest, msg, nil
		}
	}
	hasStatus := tp.form.HasStatus()
	for i, m := range tp.mappings {
		before := posted[m.id]
		var after *plannedPosting
		if to != nil {
			after = m.planned(hasStatus, to.Status, to.Data, true, tp.period)
			// A change that takes the record's value out of the cell it
			// posts in now — another period, another member, or a status
			// it does not post in — leaves that cell, which a workflow may
			// lock (locked.go). Only the new cell was checked: a record
			// moved from a released September to October withdrew its
			// value from September (2026-11-13).
			if before != nil {
				if now := m.planned(hasStatus, to.Status, to.Data, false, tp.period); now == nil || !maps.Equal(now.members, before.members) {
					if code, msg, err := ps.leavingRefusal(ctx, tp, i, before); err != nil || code != 0 {
						return code, msg, err
					}
				}
			}
		}
		if samePosting(before, after) {
			continue
		}
		p := after
		if to == nil {
			p = before
		}
		if p == nil {
			continue
		}
		if recordID == "" && to != nil {
			p = tp.withoutOwnMember(p, to.Data)
		}
		code, msg, err := ps.postingCellRefusal(ctx, tp, i, creatorID, forYou, p)
		if err != nil || code != 0 {
			return code, msg, err
		}
	}
	return 0, "", nil
}

// emptyMappedField is the first field, in the table's order, that a mapping
// posting the record's value takes a member from and that `to` leaves
// empty, with the refusal saying so; "" when there is none. Such a record
// has no full coordinate: it used to post at the dimensions it named,
// counted in the metric's grid total and in no cell or calculation
// (2026-10-17). It is checked in whichever status its mappings post in, as
// PostingRefusal checks a draft. A new record of a table that keeps the
// dimension, mapped by its code field, has no code before the save gives
// it one (withoutOwnMember).
func (tp *tablePosting) emptyMappedField(recordID string, to *RecordState) (field, msg string) {
	hasStatus := tp.form.HasStatus()
	needs := map[string]formMapping{} // field name → a mapping that needs it
	for _, m := range tp.mappings {
		if m.planned(hasStatus, to.Status, to.Data, true, nil) == nil {
			continue
		}
		for _, dimID := range m.emptyDims(to.Data) {
			name := m.dimMappings[dimID]
			if recordID == "" && tp.form.KeepsDimension() && dimID == tp.form.KeepsDimensionID && name == tp.form.CodeField().Name {
				continue
			}
			if _, seen := needs[name]; !seen {
				needs[name] = m
			}
		}
	}
	if len(needs) == 0 {
		return "", ""
	}
	names := slices.Sorted(maps.Keys(needs))
	field = names[0]
	for _, f := range tp.form.Fields {
		if _, ok := needs[f.Name]; ok {
			field = f.Name
			break
		}
	}
	label := field
	if f := tp.form.Field(field); f != nil {
		label = firstNonEmpty(f.Label, f.Name)
	}
	m := needs[field]
	if m.aggregation == "count" {
		return field, fmt.Sprintf("%s is empty: this record is counted by it, so it needs one", label)
	}
	source := m.sourceField
	if f := tp.form.Field(source); f != nil {
		source = firstNonEmpty(f.Label, f.Name)
	}
	return field, fmt.Sprintf("%s is empty: this record posts its %s by it, so it needs one", label, source)
}

// withoutOwnMember is p without the member of a new record of a table that
// keeps a dimension: saving the record makes that member, so it cannot be
// looked up yet. A record with a typed code knows its member before the save
// and was refused for a member it was about to create; an auto-code record
// has no code here and plans no posting.
func (tp *tablePosting) withoutOwnMember(p *plannedPosting, data map[string]any) *plannedPosting {
	code := tp.form.MemberCode(data)
	if code == "" || p.members[tp.form.KeepsDimensionID] != code {
		return p
	}
	members := maps.Clone(p.members)
	delete(members, tp.form.KeepsDimensionID)
	return &plannedPosting{value: p.value, members: members}
}

// postingCellRefusal says why userID — the record's creator — may not
// write the cell posting p of tp's mapping i is in, once per cell: the
// metric, each member, then the write guard's own checks (a system-managed
// revision, a calculated member, a workflow lock). forYou says the creator
// is the caller.
func (ps *Poster) postingCellRefusal(ctx context.Context, tp *tablePosting, i int, userID string, forYou bool, p *plannedPosting) (int, string, error) {
	key := strconv.FormatBool(forYou) + "|" + cellKey(i, userID, p.members)
	if r, ok := tp.refusals[key]; ok {
		return r.code, r.msg, nil
	}
	code, msg, err := ps.cellRefusal(writeguard.WithMemo(ctx, tp.memo), userID, forYou, tp.mappings[i], tp.revisions[i], p)
	if err == nil {
		tp.refusals[key] = cellRefusal{code: code, msg: msg}
	}
	return code, msg, err
}

// cellRefusal is postingCellRefusal's check of a cell of mapping m, which
// posts into revisionID.
func (ps *Poster) cellRefusal(ctx context.Context, userID string, forYou bool, m formMapping, revisionID string, p *plannedPosting) (int, string, error) {
	pool := ps.db(ctx)
	whose, readOnly := "your", "read-only for you, and this record posts into it"
	if !forYou {
		whose, readOnly = "its creator's", "read-only for the record's creator, so the record cannot post into it"
	}
	access, err := writeguard.MetricAccess(ctx, pool, userID, m.targetMetricID)
	if err != nil {
		return 0, "", err
	}
	switch access {
	case "hidden":
		// A metric hidden from the person is not named to them.
		return http.StatusForbidden, fmt.Sprintf("this record posts into a metric outside %s access", whose), nil
	case "read":
		var label string
		_ = ps.db(ctx).QueryRow(ctx, `SELECT COALESCE(NULLIF(label,''), name) FROM model.metric_def WHERE id=$1::uuid`, m.targetMetricID).Scan(&label)
		return http.StatusForbidden, fmt.Sprintf("%s is %s", label, readOnly), nil
	}
	memberIDs, err := writeguard.ResolveWriteMembers(ctx, pool, m.modelID, revisionID, p.members)
	if writeguard.IsMemberError(err) {
		// Named by what it posts into — the metric, and the grid showing it
		// (a mapping's grid_id may be empty: a metric is on one grid) — not
		// by the table the record is in (2026-11-07). The metric is one
		// the person sees: a hidden one was refused above.
		var metric, grid string
		if qErr := pool.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(md.label,''), md.name), COALESCE(g.name, '')
			FROM model.metric_def md
			LEFT JOIN model.grid_metric gm ON gm.metric_id = md.id
			LEFT JOIN model.grid_def g ON g.id = gm.grid_id
			WHERE md.id = $1::uuid LIMIT 1`, m.targetMetricID).Scan(&metric, &grid); qErr != nil {
			return 0, "", qErr
		}
		into := metric
		if grid != "" {
			into = fmt.Sprintf("%s on the grid %s", metric, grid)
		}
		return http.StatusBadRequest, fmt.Sprintf("this record posts into %s, which cannot hold it: %v", into, err), nil
	}
	if err != nil {
		return 0, "", err
	}
	for _, id := range memberIDs {
		a, err := writeguard.HiddenAccess(ctx, pool, userID, id)
		if err != nil {
			return 0, "", err
		}
		if a == "read" {
			var dim, member string
			_ = ps.db(ctx).QueryRow(ctx, `
				SELECT d.name, COALESCE(NULLIF(dm.label,''), dm.code) FROM model.dimension_member dm
				JOIN model.dimension_def d ON d.id = dm.dimension_id WHERE dm.id=$1::uuid`, id).Scan(&dim, &member)
			return http.StatusForbidden, fmt.Sprintf("%s %s is %s", dim, member, readOnly), nil
		}
	}
	reason, err := writeguard.CheckWriteMetrics(ctx, pool, m.modelID, revisionID, userID, memberIDs, []string{m.targetMetricID})
	if err != nil {
		return 0, "", err
	}
	if reason == "" {
		// A cell the metric's closed rules close takes no input, typed or
		// posted: a closed month took a record's value until 2026-10-26.
		if reason, err = writeguard.ClosedReason(ctx, pool, revisionID, []writeguard.Cell{{MetricID: m.targetMetricID, DimCodes: p.members}}); err != nil {
			return 0, "", err
		}
	}
	if reason != "" {
		if forYou {
			return http.StatusForbidden, "this record posts into a cell you cannot change: " + reason, nil
		}
		return http.StatusForbidden, "this record posts into a cell its creator cannot change: " + reason, nil
	}
	return 0, "", nil
}

// PostingFields are, for each field of form a live mapping takes a member
// from, the statuses in which a record posts ("" for a record without a
// status): where a member the person may only read cannot be picked.
func (ps *Poster) PostingFields(ctx context.Context, form *crudapp.FormDef) (map[string][]string, error) {
	fields, _, err := ps.PostingOf(ctx, form)
	return fields, err
}

// PostingOf is PostingFields, and whether the table posts into a grid at
// all: it has a live mapping (one may take no member from a field).
func (ps *Poster) PostingOf(ctx context.Context, form *crudapp.FormDef) (map[string][]string, bool, error) {
	mappings, err := ps.liveFormMappings(ctx, form.ID)
	if err != nil {
		return nil, false, err
	}
	out := map[string][]string{}
	statuses := []string{""}
	hasStatus := form.HasStatus()
	if hasStatus {
		statuses = append(statuses, crudapp.RecordStatuses...)
	}
	for _, m := range mappings {
		for _, field := range m.dimMappings {
			for _, st := range statuses {
				if m.postsAt(hasStatus, st) && !slices.Contains(out[field], st) {
					out[field] = append(out[field], st)
				}
			}
		}
	}
	return out, len(mappings) > 0, nil
}

// Apply evaluates all live form-metric mappings for a given record
// and posts (or retracts) values to runtime.fact_input based on status rules.
// RetryTransient runs op up to attempts times, pausing between tries.
//
// Apply and recomputeFactInput run in a goroutine detached from
// the request (`go func()` per record status-transition), so there is no
// caller to return an error to and nothing schedules a second attempt. Every
// failure path in them therefore used to `continue` or `return` — which left
// the mapping's aggregate PERMANENTLY wrong, not merely late: a posting that
// failed to insert is never re-posted, and a recompute that failed leaves
// whatever the previous one wrote. One transient error under load (a pool
// acquire timeout, a lock wait) silently under-counts a metric with nothing
// surfaced to any user.
//
// That is what CI caught in TestFormMappingConcurrentPostingsConverge: eight
// concurrent approvals settled at 300 instead of 360 and STAYED there for the
// full 10s the test polls — a stable wrong value, with rowCount=1 ruling out
// the duplicate-snapshot race the test was originally written for.
//
// Retrying is safe because every operation wrapped here is idempotent: the
// access checks are pure reads, the posting insert is ON CONFLICT DO UPDATE,
// and the recompute derives the aggregate from all posting rows rather than
// adjusting it incrementally.
func RetryTransient(ctx context.Context, attempts int, op func() error) error {
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(i) * 100 * time.Millisecond):
			}
		}
		if err = op(); err == nil {
			return nil
		}
	}
	return err
}

// Apply posts one record through each of its table's live mappings and
// rebuilds the totals they post into.
func (ps *Poster) Apply(ctx context.Context, recordID, formID, status string, data map[string]any, userID string) error {
	ctx, done := ps.pending(ctx, formID)
	defer done()
	// Every caller fires this from its own `go func()` per record
	// status-transition, so two calls for the SAME record (e.g. its
	// creation-as-draft call and a subsequent approve call) race with no
	// ordering guarantee — a stale call captured at spawn time can run
	// AFTER a chronologically later one and wrongly retract its posting.
	// Re-reading the record's current status/data here (rather than
	// trusting the possibly-stale status/data parameters) makes every
	// invocation reconcile against ground truth: a late-arriving stale
	// call sees the record's real current state and becomes a no-op or a
	// harmless re-post of the same value, instead of undoing a newer
	// call's work.
	rec := postingRecord{id: recordID}
	var rawData []byte
	if err := ps.db(ctx).QueryRow(ctx,
		`SELECT COALESCE(status::text, ''), data, COALESCE(created_by::text, ''), updated_at FROM runtime.form_record WHERE id=$1::uuid`, recordID,
	).Scan(&rec.status, &rawData, &rec.creator, &rec.updatedAt); err != nil {
		ps.Log.Warn().Err(err).Str("record_id", recordID).Msg("Apply: re-read current record state failed")
		return err
	}
	rec.data = map[string]any{}
	_ = json.Unmarshal(rawData, &rec.data)
	form, err := crudapp.NewStore(ps.db(ctx)).GetForm(ctx, formID)
	if err != nil {
		return err
	}
	tp, err := ps.newTablePosting(ctx, form)
	if err != nil {
		ps.Log.Warn().Err(err).Str("form_id", formID).Msg("Apply: read mappings")
		return err
	}
	ps.totals(ctx, tp, ps.post(ctx, tp, []postingRecord{rec}, userID), userID)
	return nil
}

// RebuildPostings gives every record of a revision's tables its postings
// through their live mappings: what a revision made wholesale needs —
// imported from a package, or copied from another revision. It arrives
// with its records and the totals they posted, but not the postings a
// total is rebuilt from, so the first record saved there rebuilt each of
// its table's totals from that one record, and every other record's value
// left the grid. Each record posts as Apply posts it (its status, its
// value, leaf members, within its creator's access); the totals stay as
// they arrived until the next save rebuilds them from every record, as in
// the revision they came from. The approvals that came with the revision
// do not refuse those postings (writeguard.WithRebuiltPostings). It
// returns how many records it went through.
func (ps *Poster) RebuildPostings(ctx context.Context, modelID, revisionID, userID string) (int, error) {
	ctx = writeguard.WithRebuiltPostings(ctx)
	ids := func(sql string, args ...any) ([]string, error) {
		rows, err := ps.db(ctx).Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, rows.Err()
	}
	forms, err := ids(`
		SELECT DISTINCT form_id::text FROM model.form_metric_mapping
		WHERE model_id=$1::uuid AND revision_id=$2::uuid AND live_posting`, modelID, revisionID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, formID := range forms {
		form, err := crudapp.NewStore(ps.db(ctx)).GetForm(ctx, formID)
		if err != nil {
			return n, err
		}
		tp, err := ps.newTablePosting(ctx, form)
		if err != nil {
			return n, err
		}
		records, err := ps.recordsToPost(ctx, formID)
		if err != nil {
			return n, err
		}
		ps.post(ctx, tp, records, userID)
		n += len(records)
	}
	return n, nil
}

// recomputeFactInput aggregates all active postings for a mapping/metric
// and upserts a single fact_input row tagged with source_ref=mapping_id.
//
// Runs inside a transaction holding a Postgres advisory lock keyed on
// mappingID for its duration: Apply is invoked from an
// unguarded `go func()` per record status-transition (see recordAction/the
// /api/forms/{id}/records POST handler), so e.g. approving several records
// against the same mapping in quick succession schedules multiple
// concurrent calls here. Without serialization, two overlapping
// delete-then-insert passes can interleave (both DELETE, then both INSERT)
// and leave more than one stale snapshot behind — and since the grid read
// path sums every source_ref-tagged fact_input row for a cell (form
// postings are additive by design, unlike direct-entry rows which are
// latest-wins), a leftover stale snapshot silently gets counted again on
// top of the correct one. Found via cmd/qa-engine-test: 3 records posting
// 10/20/30 into a sum-aggregation mapping intermittently produced 2-3
// distinct fact_input rows for the one mapping (e.g. 30 AND 60, timestamps
// microseconds apart) instead of one settled 60, inflating the metric's
// total by the stale rows' values.
// recomputeFactInput rebuilds the mapping's aggregate from every posting row.
//
// Retried because a failed recompute is not a delayed one: nothing else
// recalculates this mapping until the next posting happens to arrive, so a
// single transient failure leaves the metric showing whatever the previous
// recompute wrote — silently stale, indistinguishable from a correct total.
// The whole operation is idempotent (it derives the value from ground truth
// inside one transaction), so re-running it is always safe.
//
// It takes the mapping's target, aggregation and model from the mapping row
// itself, not from its caller: a re-apply runs in the background, and a
// retarget or a delete can land between the moment its caller read the
// mapping and this write. revisionID is only the fallback for legacy
// postings that carry none.
func (ps *Poster) RecomputeFactInput(ctx context.Context, mappingID, revisionID, userID string) {
	if _, _, err := ps.RecomputeFactInputAt(ctx, mappingID, revisionID, userID, nil); err != nil {
		ps.Log.Error().Err(err).Str("mapping_id", mappingID).Msg("recomputeFactInput kept failing — this metric's form-posted total is now stale")
	}
}

// Bucket is one total a mapping posts into: the revision its postings carry
// ("" for a legacy posting without one) and the members, as JSON.
type Bucket struct {
	Revision string
	Members  string
}

// RecomputeFactInputAt is RecomputeFactInput for the totals at buckets only
// — what a record's save or delete touched — or, with buckets nil, for every
// total of the mapping. Either way only a total whose value or text differs
// from the one held is written: one record's save used to delete and insert
// every total of its mapping, each delete archived in fact_input_history,
// and a delete did so once per posting — a project with 187 postings wrote
// 1.1M history rows and kept the database busy for five minutes
// (2026-12-11). It returns the buckets whose total changed (as the fact
// rows carry them: revisionID stands in for a posting without one), and
// whole when a total outside them may have changed too.
func (ps *Poster) RecomputeFactInputAt(ctx context.Context, mappingID, revisionID, userID string, buckets []Bucket) (changed []Bucket, whole bool, err error) {
	if buckets != nil && len(buckets) == 0 {
		return nil, false, nil
	}
	err = RetryTransient(ctx, 3, func() error {
		var e error
		changed, whole, e = ps.recomputeFactInputOnce(ctx, mappingID, revisionID, userID, buckets)
		return e
	})
	return changed, whole, err
}

// heldFact is one fact row a mapping's total holds.
type heldFact struct {
	id    string
	value float64
	text  *string
}

func (ps *Poster) recomputeFactInputOnce(ctx context.Context, mappingID, revisionID, userID string, buckets []Bucket) ([]Bucket, bool, error) {
	tx, err := ps.db(ctx).Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, mappingID); err != nil {
		return nil, false, fmt.Errorf("advisory lock: %w", err)
	}

	var targetMetricID, aggregation, modelID, format string
	err = tx.QueryRow(ctx, `
		SELECT target_metric_id::text, COALESCE(aggregation, ''), model_id::text,
		       COALESCE((SELECT md.format FROM model.metric_def md WHERE md.id = m.target_metric_id), '')
		FROM model.form_metric_mapping m WHERE id=$1::uuid FOR SHARE OF m`, mappingID,
	).Scan(&targetMetricID, &aggregation, &modelID, &format)
	textTarget := format == "text"
	// A pick-list's postings are member keys, which add up to nothing: the
	// cell takes the latest, whatever a mapping saved before 2026-12-12 says
	// (counts aside).
	if format == "picklist" && aggregation != "count" {
		aggregation = "last"
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read mapping: %w", err)
	}

	// The postings at the buckets (every posting with buckets nil), and the
	// fact rows they total into: a posting without a revision totals into
	// revisionID.
	factRev := func(rev string) string {
		if rev == "" {
			return revisionID
		}
		return rev
	}
	var postRevs, postDims, factRevs, factDims []string
	for _, b := range buckets {
		postRevs, postDims = append(postRevs, b.Revision), append(postDims, b.Members)
		factRevs, factDims = append(factRevs, factRev(b.Revision)), append(factDims, b.Members)
	}
	postFilter, postArgs := "", []any{mappingID}
	factFilter, factArgs := "", []any{mappingID, targetMetricID}
	if buckets != nil {
		postFilter = ` AND (COALESCE(revision_id::text, ''), dim_members) IN (SELECT r, d::jsonb FROM unnest($2::text[], $3::text[]) u(r, d))`
		postArgs = append(postArgs, postRevs, postDims)
		factFilter = ` AND (COALESCE(revision_id::text, ''), dim_members) IN (SELECT r, d::jsonb FROM unnest($3::text[], $4::text[]) u(r, d))`
		factArgs = append(factArgs, factRevs, factDims)
	}

	rows, err := tx.Query(ctx, `
		SELECT COALESCE(revision_id::text, ''), dim_members::text, SUM(posted_value), AVG(posted_value),
		       MIN(posted_value), MAX(posted_value), COUNT(*),
		       -- The cell's latest posting (the greatest of postings made
		       -- together). It was the mapping's latest: a cell whose latest
		       -- record came before another cell's took the SUM of its
		       -- postings instead (2026-12-12).
		       (ARRAY_AGG(posted_value ORDER BY posted_at DESC, posted_value DESC) FILTER (WHERE posted_value IS NOT NULL))[1],
		       (ARRAY_AGG(posted_text ORDER BY posted_at DESC, posted_text DESC) FILTER (WHERE posted_text IS NOT NULL))[1]
		FROM runtime.form_record_posting
		WHERE mapping_id=$1::uuid`+postFilter+`
		GROUP BY revision_id, dim_members`, postArgs...)
	if err != nil {
		return nil, false, fmt.Errorf("query postings: %w", err)
	}

	// want is each total the postings make, by fact revision and members.
	type wantFact struct {
		rev, dims string
		value     float64
		text      *string
	}
	want := map[string]wantFact{}
	key := func(rev, dims string) string { return rev + "\x00" + dims }
	for rows.Next() {
		var rev, dims string
		var sumVal, avgVal, minVal, maxVal, lastVal *float64
		var cnt int64
		var lastText *string
		if err := rows.Scan(&rev, &dims, &sumVal, &avgVal, &minVal, &maxVal, &cnt, &lastVal, &lastText); err != nil {
			rows.Close()
			return nil, false, fmt.Errorf("read postings: %w", err)
		}
		w := wantFact{rev: factRev(rev), dims: dims}
		if textTarget && aggregation != "count" {
			// A text metric holds the latest record's text, as a text cell
			// is stored: value 0 beside it. No text, no row.
			if lastText == nil {
				continue
			}
			w.text = lastText
		} else {
			switch aggregation {
			case "sum", "":
				if sumVal != nil {
					w.value = *sumVal
				}
			case "average":
				if avgVal != nil {
					w.value = *avgVal
				}
			case "min":
				if minVal != nil {
					w.value = *minVal
				}
			case "max":
				if maxVal != nil {
					w.value = *maxVal
				}
			case "count":
				w.value = float64(cnt)
			case "last", "replace":
				if lastVal != nil {
					w.value = *lastVal
				} else if sumVal != nil {
					w.value = *sumVal
				}
			}
		}
		want[key(w.rev, w.dims)] = w
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate postings: %w", err)
	}

	// What the totals hold now.
	held := map[string][]heldFact{}
	hrows, err := tx.Query(ctx, `
		SELECT id::text, COALESCE(revision_id::text, ''), dim_members::text, value, text_value
		FROM runtime.fact_input
		WHERE source_ref=$1::uuid AND metric_id=$2::uuid`+factFilter, factArgs...)
	if err != nil {
		return nil, false, fmt.Errorf("read totals: %w", err)
	}
	for hrows.Next() {
		var f heldFact
		var rev, dims string
		var value *float64
		if err := hrows.Scan(&f.id, &rev, &dims, &value, &f.text); err != nil {
			hrows.Close()
			return nil, false, fmt.Errorf("read totals: %w", err)
		}
		if value != nil {
			f.value = *value
		}
		held[key(rev, dims)] = append(held[key(rev, dims)], f)
	}
	hrows.Close()
	if err := hrows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate totals: %w", err)
	}

	// The difference: a total that holds what it should is left alone.
	var gone []string
	var insRevs, insDims []string
	var insVals []float64
	var insTexts []*string
	var changed []Bucket
	for k, w := range want {
		have := held[k]
		if len(have) == 1 && have[0].value == w.value && sameText(have[0].text, w.text) {
			continue
		}
		for _, f := range have {
			gone = append(gone, f.id)
		}
		insRevs, insDims, insVals, insTexts = append(insRevs, w.rev), append(insDims, w.dims), append(insVals, w.value), append(insTexts, w.text)
		changed = append(changed, Bucket{Revision: w.rev, Members: w.dims})
	}
	for k, have := range held {
		if _, ok := want[k]; ok {
			continue
		}
		for _, f := range have {
			gone = append(gone, f.id)
		}
		rev, dims, _ := strings.Cut(k, "\x00")
		changed = append(changed, Bucket{Revision: rev, Members: dims})
	}

	// The reason travels with the transaction: the archive trigger on
	// runtime.fact_input records it against every row it keeps.
	_, _ = tx.Exec(ctx, `SET LOCAL mvx.delete_reason = 'form_reposted'`)
	if len(gone) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM runtime.fact_input WHERE id = ANY($1::uuid[])`, gone); err != nil {
			return nil, false, fmt.Errorf("delete changed totals: %w", err)
		}
	}
	// And this mapping's totals copied in from another revision but still
	// tagged with that revision's mapping (an AI draft copied them so until
	// 2026-10-31): the rows this rebuild replaces, which the delete above
	// cannot see. Left, each copied revision counted every posting twice
	// after its first re-post, and nothing in the app took the copies out.
	tag, err := tx.Exec(ctx, `
		DELETE FROM runtime.fact_input fi
		USING model.form_metric_mapping cur, model.form_def cf,
		      model.form_metric_mapping o, model.form_def of
		WHERE cur.id = $1::uuid AND cf.id = cur.form_id
		  AND fi.metric_id = $2::uuid AND fi.revision_id = cur.revision_id
		  AND o.id = fi.source_ref AND o.id <> cur.id
		  AND o.model_id = cur.model_id AND o.revision_id IS DISTINCT FROM cur.revision_id
		  AND o.name = cur.name AND o.source_field = cur.source_field
		  AND of.id = o.form_id AND of.name = cf.name`,
		mappingID, targetMetricID)
	if err != nil {
		return nil, false, fmt.Errorf("delete copied fact rows: %w", err)
	}
	whole := tag.RowsAffected() > 0
	if len(insDims) > 0 {
		// Resolve user ID for entered_by FK — use passed userID if valid, else any real user.
		systemUserID := userID
		if systemUserID == "" {
			_ = tx.QueryRow(ctx, `SELECT id::text FROM identity.user LIMIT 1`).Scan(&systemUserID)
		}
		// Values go as numeric: a float8 cast keeps 15 digits.
		if _, err := tx.Exec(ctx, `
			INSERT INTO runtime.fact_input
			  (model_id, revision_id, metric_id, dim_members, value, text_value, entered_by, source_ref)
			SELECT $1::uuid, NULLIF(u.r, '')::uuid, $2::uuid, u.d::jsonb, u.v, u.t, $3::uuid, $4::uuid
			FROM unnest($5::text[], $6::text[], $7::numeric[], $8::text[]) u(r, d, v, t)`,
			modelID, targetMetricID, systemUserID, mappingID, insRevs, insDims, insVals, insTexts); err != nil {
			return nil, false, fmt.Errorf("insert totals: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit: %w", err)
	}
	return changed, whole, nil
}

// sameText reports whether two optional texts are equal.
func sameText(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// Backfill posts every record of mappingID's table through the table's
// live mappings: what a new mapping needs for the records already there.
// It returns how many records it went through, and the postings a guard
// kept out by why (a released period's lock among them).
func (ps *Poster) Backfill(ctx context.Context, mappingID, userID string) (int, map[string]int, error) {
	var formID string
	var ownModel bool
	if err := ps.db(ctx).QueryRow(ctx, `
		SELECT m.form_id::text,
		       EXISTS (SELECT 1 FROM model.form_def fd WHERE fd.id = m.form_id AND fd.model_id = m.model_id)
		FROM model.form_metric_mapping m WHERE m.id=$1::uuid`, mappingID,
	).Scan(&formID, &ownModel); err != nil {
		return 0, nil, fmt.Errorf("mapping not found: %w", err)
	}
	if !ownModel {
		return 0, nil, nil // a mapping naming another model's table posts nothing
	}
	n, skipped, err := ps.repost(ctx, formID, userID)
	if err != nil {
		return n, skipped, err
	}
	// A metric a mapping feeds sets its typed values aside
	// (writeguard.FedMetricsCTE): made, changed or synced, the mapping can
	// change which of its values count anywhere, not only where its
	// records post, so what reads the metric is recalculated whole. The
	// first posting's whole rebuild used to do this by the way; a posting
	// now rebuilds only the totals it changed (RecomputeFactInputAt).
	ps.recalcTarget(ctx, formID, mappingID)
	return n, skipped, nil
}

// recalcTarget recalculates, whole, what reads the metric mappingID (a
// mapping of formID's) posts into.
func (ps *Poster) recalcTarget(ctx context.Context, formID, mappingID string) {
	form, err := crudapp.NewStore(ps.db(ctx)).GetForm(ctx, formID)
	if err != nil {
		return
	}
	tp, err := ps.newTablePosting(ctx, form)
	if err != nil {
		return
	}
	for i, m := range tp.mappings {
		if m.id == mappingID {
			ps.recalc(ctx, m.modelID, []struct{ RevisionID, MetricID string }{{tp.revisions[i], m.targetMetricID}})
		}
	}
}

// lockRepost holds a table's re-posts to one at a time, across gateways,
// until the returned release. A re-post reads the table's postings when it
// starts; a posting changed twice in quick succession re-applies twice in
// the background, and the first re-post's records could land after the
// second withdrew them — a record a new row filter left out came back
// (2026-11-14, TestValuesPostedIntoALockedPeriodStay under load). Held
// here, whichever runs second reads the postings as they are now. The key
// space (two ints) is not the one-int key RecomputeFactInput takes per
// mapping, so the two never wait on each other.
func (ps *Poster) lockRepost(ctx context.Context, formID string) (func(), error) {
	conn, err := ps.db(ctx).Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("repost lock: %w", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext('table repost'), hashtext($1))`, formID); err != nil {
		conn.Release()
		return nil, fmt.Errorf("repost lock: %w", err)
	}
	return func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtext('table repost'), hashtext($1))`, formID)
		conn.Release()
	}, nil
}

// repost posts every record of formID through its live mappings again,
// rebuilds each total they changed once and recalculates once. Each record
// used to post on its own — its totals rebuilt and a recalculation after
// every one, and a sync went through the table once per mapping. It
// returns how many records it went through.
func (ps *Poster) repost(ctx context.Context, formID, userID string) (int, map[string]int, error) {
	release, err := ps.lockRepost(ctx, formID)
	if err != nil {
		return 0, nil, err
	}
	defer release()
	// Resolve a valid entered_by user — prefer the passed userID, fall back to first user in DB.
	if userID == "" {
		_ = ps.db(ctx).QueryRow(ctx, `SELECT id::text FROM identity.user LIMIT 1`).Scan(&userID)
	}
	form, err := crudapp.NewStore(ps.db(ctx)).GetForm(ctx, formID)
	if err != nil {
		return 0, nil, err
	}
	tp, err := ps.newTablePosting(ctx, form)
	if err != nil {
		return 0, nil, err
	}
	records, err := ps.recordsToPost(ctx, formID)
	if err != nil || len(records) == 0 {
		return 0, nil, err
	}
	ctx, done := ps.pending(ctx, formID)
	defer done()
	ps.totals(ctx, tp, ps.post(ctx, tp, records, userID), userID)
	return len(records), tp.skipped, nil
}

// DispatchRecordCreated fires, in the background, the form_submit automation
// rules for a new record (DispatchEventRules fires them for a submitted
// record only), and form_approval for one created approved — for a record
// created through the API and one a form import creates alike, except the
// rules switched off for imported records (fires_on_import) when imported.
func (ps *Poster) DispatchRecordCreated(ctx context.Context, appID, revisionID, formID, recordID, status, userID string, imported bool) {
	bgCtx := context.WithoutCancel(ctx)
	go func() {
		payload := map[string]string{"form_id": formID, "record_id": recordID, "status": status}
		if imported {
			payload["record_source"] = "import"
		}
		ps.workflowStore(ctx).DispatchEventRules(bgCtx, appID, revisionID, "form_submit", formID, userID, payload)
		if status == crudapp.StatusApproved {
			ps.workflowStore(ctx).DispatchEventRules(bgCtx, appID, revisionID, "form_approval", formID, userID, payload)
		}
	}()
}

// WorkflowRecordStatus is the workflow engine's workflow.RecordStatusFunc:
// a run whose subject is a table of records moves the status of the record
// it is about. The record is re-posted through its table's mappings as
// byUserID, as a status set by hand is. No automation rule fires for it: a
// rule started the run, and a status the run set starting another run
// could loop.
func (ps *Poster) WorkflowRecordStatus(ctx context.Context, recordID, status, byUserID string) {
	var formID, previous string
	if err := ps.db(ctx).QueryRow(ctx, `
		WITH before AS (SELECT COALESCE(status::text, '') AS status FROM runtime.form_record WHERE id = $1::uuid)
		UPDATE runtime.form_record SET status = $2::runtime.record_status, updated_at = now()
		WHERE id = $1::uuid
		RETURNING form_id::text, (SELECT status FROM before)`, recordID, status).Scan(&formID, &previous); err != nil {
		ps.Log.Warn().Err(err).Str("record_id", recordID).Str("status", status).Msg("workflow could not set the record's status")
		return
	}
	bgCtx := context.WithoutCancel(ctx)
	if writeguard.DecidingRun(ctx) != "" {
		// The run deciding the record keeps what it approved right after
		// (approvalsnap.Take): its own re-posting is part of that, so it is
		// made first. In the background it landed after the snapshot, and
		// the run's own decision read as "changed since approval" (a
		// deferral's open request date, withdrawn once approved; 2026-11-20).
		_ = ps.Apply(bgCtx, recordID, formID, status, nil, byUserID)
	} else {
		go func() { _ = ps.Apply(bgCtx, recordID, formID, status, nil, byUserID) }()
	}
	appID, _ := ps.appOfForm(ctx, formID)
	auditlog.Log(ctx, ps.db(ctx), ps.Log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventRecordUpdated,
		ActorUserID: byUserID, ApplicationID: appID, ResourceType: "form_record", ResourceID: recordID,
		Metadata: map[string]string{"form_id": formID, "status": status, "previous_status": previous, "set_by": "workflow"},
	})
}

// typedCodeProblem is what is wrong with v as the typed code of a new
// record of form (crudapp.FormField.Code), "" when nothing is: a code is
// given, holds no ":" (it may become a member code, and cell keys join
// codes with it) and no other record of the table has it.
func (ps *Poster) typedCodeProblem(ctx context.Context, form *crudapp.FormDef, f crudapp.FormField, v any) (string, error) {
	label := firstNonEmpty(f.Label, f.Name)
	code := ""
	if v != nil {
		code = strings.TrimSpace(fmt.Sprint(v))
	}
	switch {
	case code == "":
		return fmt.Sprintf("%s is required: it is the record's code", label), nil
	case strings.Contains(code, ":"):
		return fmt.Sprintf("%s %q holds a \":\", which a code cannot", label, code), nil
	case len([]rune(code)) > 64:
		return fmt.Sprintf("%s is longer than 64 characters", label), nil
	}
	var taken bool
	if err := ps.db(ctx).QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM runtime.form_record WHERE form_id = $1::uuid AND data->>$2 = $3)`,
		form.ID, f.Name, code).Scan(&taken); err != nil {
		return "", err
	}
	if taken {
		return fmt.Sprintf("%s %q is taken: another record of %s has it", label, code, form.Label), nil
	}
	return "", nil
}

// FormMemberProblem says why raw is no member a dimension field of a record
// can hold — a code its dimension does not have, a parent member, one the
// field's allowed members leave out — or "" when it is one. The form's own
// member picker offers leaves only; a record naming another code was
// created but its posting went where no grid reads. leaves caches each
// dimension's codes (true for a leaf) across the file.
func (ps *Poster) FormMemberProblem(ctx context.Context, field crudapp.FormField, raw string, leaves *MemberCache) (string, error) {
	m, err := leaves.load(ctx, ps, field.DimensionID)
	if err != nil {
		return "", fmt.Errorf("read members of %s: %w", field.Label, err)
	}
	leaf, known := m.leaf[raw]
	switch {
	case !known:
		return fmt.Sprintf("%q is not a member of %s (no member has this code or label)", raw, field.Label), nil
	case !leaf:
		return fmt.Sprintf("%q is not a leaf member of %s (has child members)", raw, field.Label), nil
	case len(field.AllowedMembers) > 0 && !slices.Contains(field.AllowedMembers, raw):
		return fmt.Sprintf("%q is not one of the members %s allows", raw, field.Label), nil
	}
	return "", nil
}

// RepostTable posts every record of formID through each of its live
// mappings again, as userID — what a sync does, and what a table that
// gained or lost its status field needs, since which records count
// changed. It returns how many mappings and record postings it went
// through.
func (ps *Poster) RepostTable(ctx context.Context, formID, userID string) RepostResult {
	ms, err := ps.liveFormMappings(ctx, formID)
	if err != nil {
		ps.Log.Warn().Err(err).Str("form_id", formID).Msg("repost table: read mappings")
		return RepostResult{}
	}
	if len(ms) == 0 {
		return RepostResult{}
	}
	n, skipped, err := ps.repost(ctx, formID, userID)
	if err != nil {
		ps.Log.Warn().Err(err).Str("form_id", formID).Msg("repost table failed")
		return RepostResult{Mappings: len(ms)}
	}
	res := RepostResult{Mappings: len(ms), Processed: n * len(ms)}
	res.Skipped, res.SkippedReasons = SkippedList(skipped)
	return res
}

// SkippedList is skipped (why → postings) as a total and a list, the most
// frequent reason first.
func SkippedList(skipped map[string]int) (int, []SkippedReason) {
	total, out := 0, []SkippedReason{}
	for reason, k := range skipped {
		total += k
		out = append(out, SkippedReason{Reason: reason, Postings: k})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Postings > out[j].Postings || out[i].Postings == out[j].Postings && out[i].Reason < out[j].Reason
	})
	return total, out
}

// RepostResult is what re-posting a table did: the live mappings, the
// postings made (records × mappings), and those a guard kept out — a
// workflow lock, a closed period, the creator's access — by why. A Sync
// answered "ok" while a released period's lock kept every one of its
// postings out (2026-11-13).
type RepostResult struct {
	Mappings, Processed, Skipped int
	SkippedReasons               []SkippedReason
}

// SkippedReason is one reason postings were kept out, and how many.
type SkippedReason struct {
	Reason   string `json:"reason"`
	Postings int    `json:"postings"`
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
