package gateway

// Who may read, create, change and delete a form record. The rule itself
// ("submitter + admins") is crudapp.RecordAccess.Permissions; this file
// decides, for one caller and one form, the facts it takes: whether the
// caller reaches the form's application and whether they administer it.
// Every record route — list, read, create, update, delete, export, import —
// resolves a formRecordScope, and every record the API returns carries the
// permissions the same scope computes, so what the interface offers is what
// the server accepts.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
	"github.com/mavericks-engine/mavericks/internal/workflow/assignee"
)

// errRecordNotReached answers a record or form the caller does not reach
// the same way as one that does not exist: 404, confirming nothing.
var errRecordNotReached = errors.New("not found")

// formRecordScope is what one caller is to one form's records.
type formRecordScope struct {
	formID, modelID, appID, revisionID string
	userID                             string
	// form is the table, once it is known to exist.
	form *crudapp.FormDef
	// reach: the caller opens the form's model the way the business console
	// does (actorCanAccessModel on a business route).
	reach bool
	// admin: the caller administers the application's records — a
	// business_admin of its workspace, or its builder and administrator
	// scope (a developer or tenant admin within their scope, a platform
	// admin: actorCanAccessModel on a builder route).
	admin bool
	// view is the caller's access view of the table's revision, read for a
	// table everyone edits (a record naming a member read-only for them is
	// theirs to see only); nil otherwise.
	view *accessView
	// noAdd: the table names who may add records and the caller, no
	// administrator, holds none of those roles.
	noAdd bool
	// notEditor: the table keeps a dimension whose editor roles the caller
	// holds none of; notEditorReason says who may change it.
	notEditor       bool
	notEditorReason string
	// parents: the table's belonging fields and the parents read so far
	// (record_parent_status.go); nil until something reads them.
	parents *parentCache
	// heldRoles: which of the roles the table's transitions name the caller
	// holds; deleteRole: the caller holds one of its delete roles. Read only
	// for a table using them, never for an administrator (tableScope).
	heldRoles  map[string]bool
	deleteRole bool
}

// resolveFormRecordScope decides reach and admin for act on formID. A form
// that does not exist, or a malformed id, resolves to a scope that reaches
// nothing.
func (h *handler) resolveFormRecordScope(ctx context.Context, act *actor, formID string) (formRecordScope, error) {
	s := formRecordScope{formID: formID, userID: act.UserID}
	if _, err := uuid.Parse(formID); err != nil {
		return s, nil
	}
	err := h.db.QueryRow(ctx, `
		SELECT fd.model_id::text, m.application_id::text, COALESCE(fd.revision_id::text, '')
		FROM model.form_def fd
		JOIN core.model m ON m.id = fd.model_id
		WHERE fd.id = $1::uuid`, formID).Scan(&s.modelID, &s.appID, &s.revisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("resolve form: %w", err)
	}
	if s.form, err = crudapp.NewStore(h.db.For(ctx)).GetForm(ctx, formID); err != nil {
		return s, err
	}

	// Records are the business surface: whatever route the request came
	// through, reaching them is the business console's reach.
	reach, err := h.actorCanAccessModel(context.WithValue(ctx, builderRouteKey{}, false), act, s.modelID)
	if err != nil || !reach {
		return s, err
	}
	// A form of a revision being built is its builders' (revision_access.go).
	if !h.revisionOpen(ctx, act, s.modelID, s.revisionID) {
		return s, nil
	}
	s.reach = true

	admin, err := h.administersApp(ctx, act, s.modelID, s.appID)
	if err != nil {
		return s, err
	}
	s.admin = admin
	return h.tableScope(ctx, s)
}

// tableScope sets what of s depends on its table rather than its model:
// whether the caller may add records (create_roles) and, in a table everyone
// edits, the access view that marks members read-only. A list of one model's
// tables resolves the model once and this per table: reusing the first
// table's gave every New button its create_roles (2026-11-07).
func (h *handler) tableScope(ctx context.Context, s formRecordScope) (formRecordScope, error) {
	s.noAdd, s.view = false, nil
	if !s.reach || s.form == nil {
		return s, nil
	}
	holdsAny := func(names []string) (bool, error) {
		roles, _ := json.Marshal(names)
		var holds bool
		err := h.db.QueryRow(ctx, `SELECT `+assignee.SQL("$1::uuid", "$2::jsonb", "$3::uuid"), s.appID, string(roles), s.userID).Scan(&holds)
		return holds, err
	}
	if len(s.form.CreateRoles) > 0 && !s.admin {
		holds, err := holdsAny(s.form.CreateRoles)
		if err != nil {
			return s, fmt.Errorf("resolve who may add records: %w", err)
		}
		s.noAdd = !holds
	}
	// The table's opt-in rules (crudapp/field_rules.go, delete_access): the
	// roles they name, read only when it uses them.
	s.heldRoles, s.deleteRole = nil, false
	if !s.admin {
		for _, r := range s.form.TransitionRoles() {
			holds, err := holdsAny([]string{r})
			if err != nil {
				return s, fmt.Errorf("resolve who makes a table's moves: %w", err)
			}
			if s.heldRoles == nil {
				s.heldRoles = map[string]bool{}
			}
			s.heldRoles[r] = holds
		}
		if s.form.DeleteAccess == crudapp.DeleteAdmins && len(s.form.DeleteRoles) > 0 {
			holds, err := holdsAny(s.form.DeleteRoles)
			if err != nil {
				return s, fmt.Errorf("resolve who may delete records: %w", err)
			}
			s.deleteRole = holds
		}
	}
	if (s.form.EveryoneEdits() || s.form.IsOpen()) && !s.admin {
		var err error
		if s.view, err = h.accessViewFor(ctx, s.userID, s.form); err != nil {
			return s, err
		}
	}
	// A table keeping a dimension with editor roles: its records are the
	// dimension's members, changed by those roles only (dimension_editors.go).
	s.notEditor = false
	if s.form.KeepsDimension() && !s.admin {
		reason, err := h.dimensionEditorRefusal(ctx, &actor{UserID: s.userID}, s.form.KeepsDimensionID)
		if err != nil {
			return s, err
		}
		if reason != "" {
			s.notEditor, s.notEditorReason = true, reason
			s.noAdd = true
		}
	}
	return s, nil
}

// administersApp reports whether act administers the business surface of
// appID, whose model modelID is: builder and administrator reach over the
// model (a developer or tenant admin within their scope, a platform admin:
// actorCanAccessModel on a builder route), or business_admin of the
// application's workspace — of any workspace of its tenant for a
// tenant-level application, which belongs to all of them
// (roleReachesAppSQL's business arms, and workflowAdminScopeSQL's
// business_admin arm). A role held for another workspace or tenant counts
// for nothing here. Per-user app and model restrictions are the caller's
// reach check, made before this one.
func (h *handler) administersApp(ctx context.Context, act *actor, modelID, appID string) (bool, error) {
	admin, err := h.actorCanAccessModel(withBuilderRoute(ctx), act, modelID)
	if err != nil || admin {
		return admin, err
	}
	err = h.db.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1
		    FROM core.application app
		    JOIN identity.role_assignment ra ON ra.user_id = $2::uuid AND ra.role = 'business_admin'
		    JOIN core.workspace rws ON rws.id = ra.workspace_id
		    WHERE app.id = $1::uuid
		      AND (rws.id = app.workspace_id
		           OR (app.workspace_id IS NULL AND rws.customer_id = app.customer_id))
		)`, appID, act.UserID).Scan(&admin)
	if err != nil {
		return false, fmt.Errorf("resolve application admin: %w", err)
	}
	return admin, nil
}

// administersModel is administersApp for the application modelID belongs to.
func (h *handler) administersModel(ctx context.Context, act *actor, modelID string) (bool, error) {
	var appID string
	if err := h.db.QueryRow(ctx,
		`SELECT application_id::text FROM core.model WHERE id = $1::uuid`, modelID,
	).Scan(&appID); err != nil {
		return false, fmt.Errorf("resolve model application: %w", err)
	}
	return h.administersApp(ctx, act, modelID, appID)
}

// changesEveryRecord reports whether the caller may change every record of
// the table: its administrator, or anyone who reaches a table everyone
// edits, sees every record of it and has no member of its fields read-only
// or hidden — the Controllers who load the ledger into it. They may sync
// it: a sync re-posts each record under its own creator's access
// (recordpost.post), so it changes nothing they could not change by saving
// the records again.
func (s formRecordScope) changesEveryRecord() bool {
	if !s.reach || s.form == nil {
		return false
	}
	if s.admin {
		return true
	}
	return s.everyoneEdits() && !s.form.OwnRecordsOnly && !s.view.NarrowsForm(s.form)
}

// access is who the scope's caller is to rec.
func (s formRecordScope) access(rec *crudapp.FormRecord) crudapp.RecordAccess {
	a := crudapp.RecordAccess{
		Reach:     s.reach,
		Admin:     s.admin,
		Creator:   rec != nil && rec.CreatedBy != nil && *rec.CreatedBy == s.userID,
		Statuses:  s.hasStatus(),
		Everyone:  s.everyoneEdits(),
		NotEditor: s.notEditor,
	}
	if (a.Everyone || s.form != nil && s.form.IsOpen()) && rec != nil {
		a.ReadOnly = s.readOnlyMember(rec.Data) != ""
	}
	if rec != nil {
		a.ParentDecided = s.parentDecidedCached(rec.Data)
		a.Locked = s.form != nil && s.form.LockingField(rec.Data) != nil
	}
	a.DeleteAdminsOnly = s.form != nil && s.form.DeleteAccess == crudapp.DeleteAdmins
	a.DeleteRole = s.deleteRole
	return a
}

// holds reports whether the scope's caller holds one of roles: always for
// none, and for an administrator.
func (s formRecordScope) holds(roles []string) bool {
	if len(roles) == 0 || s.admin {
		return true
	}
	for _, r := range roles {
		if s.heldRoles[r] {
			return true
		}
	}
	return false
}

// createAccess is who the scope's caller is to a record they are creating.
func (s formRecordScope) createAccess() crudapp.RecordAccess {
	return crudapp.RecordAccess{Reach: s.reach, Admin: s.admin, Creator: true, Statuses: s.hasStatus(), Everyone: s.everyoneEdits(), NoAdd: s.noAdd}
}

// everyoneEdits reports whether the scope's table lets everyone who sees a
// record change it.
func (s formRecordScope) everyoneEdits() bool { return s.form != nil && s.form.EveryoneEdits() }

// readOnlyMember is the label of a field whose member in data is read-only
// for the scope's caller, in a table everyone edits ("" when none is, and
// always for an administrator).
func (s formRecordScope) readOnlyMember(data map[string]any) string {
	if s.view == nil || s.admin || !s.everyoneEdits() && !s.form.IsOpen() {
		return ""
	}
	return s.view.ReadOnlyMember(s.form, data)
}

// noAddReason says who may add the table's records, for a caller who may not.
func (s formRecordScope) noAddReason() string {
	if s.notEditor {
		return s.notEditorReason
	}
	label := "this table"
	if s.form != nil && s.form.Label != "" {
		label = s.form.Label
	}
	roles := ""
	if s.form != nil {
		roles = strings.Join(s.form.CreateRoles, ", ")
	}
	return fmt.Sprintf("only %s and the application's administrators add records to %s", roles, label)
}

// hasStatus reports whether the scope's table has a status field.
func (s formRecordScope) hasStatus() bool { return s.form != nil && s.form.HasStatus() }

// newRecordStatus is the status a new record of the scope's table starts
// in when its creator names none: a draft, or none in a table without a
// status field.
func (s formRecordScope) newRecordStatus() string {
	if s.hasStatus() {
		return crudapp.StatusDraft
	}
	return ""
}

// permit sets rec.Permissions for the scope's caller — the record permissions
// every record the API returns carries — and returns the access they were
// computed from, for the mutation check.
func (s formRecordScope) permit(rec *crudapp.FormRecord) crudapp.RecordAccess {
	a := s.access(rec)
	p := a.Permissions(rec.Status)
	if s.form != nil {
		if lock := s.form.LockingField(rec.Data); lock != nil && p.Edit {
			p.LockedBy = lock.Name
		}
		for _, f := range s.form.Fields {
			from := crudapp.ValueText(rec.Data[f.Name])
			if !f.HasTransitions() || from == "" {
				continue
			}
			if p.Moves == nil {
				p.Moves = map[string][]string{}
			}
			moves := []string{}
			if p.Edit {
				moves = append(moves, f.MovesFrom(from, s.holds)...)
			}
			p.Moves[f.Name] = moves
		}
	}
	rec.Permissions = &p
	return a
}

// reachRecord loads recordID for act, with its form's scope and the access
// act has to it. errRecordNotReached when the record does not exist, its
// form is outside act's reach, or act may not see it (recordVisibility, as
// the record list decides).
func (h *handler) reachRecord(ctx context.Context, act *actor, store *crudapp.Store, recordID string) (*crudapp.FormRecord, formRecordScope, crudapp.RecordAccess, error) {
	if _, err := uuid.Parse(recordID); err != nil {
		return nil, formRecordScope{}, crudapp.RecordAccess{}, errRecordNotReached
	}
	rec, err := store.GetRecord(ctx, recordID)
	if errors.Is(err, crudapp.ErrRecordNotFound) {
		return nil, formRecordScope{}, crudapp.RecordAccess{}, errRecordNotReached
	}
	if err != nil {
		return nil, formRecordScope{}, crudapp.RecordAccess{}, err
	}
	scope, err := h.resolveFormRecordScope(ctx, act, rec.FormID)
	if err != nil {
		return nil, scope, crudapp.RecordAccess{}, err
	}
	if !scope.reach {
		return nil, scope, crudapp.RecordAccess{}, errRecordNotReached
	}
	vis, err := h.recordVisibility(ctx, scope)
	if err != nil {
		return nil, scope, crudapp.RecordAccess{}, err
	}
	rec, err = store.VisibleRecord(ctx, scope.form, vis, recordID)
	if errors.Is(err, crudapp.ErrRecordNotFound) {
		return nil, scope, crudapp.RecordAccess{}, errRecordNotReached
	}
	if err != nil {
		return nil, scope, crudapp.RecordAccess{}, err
	}
	if err := h.prefetchParents(ctx, &scope, []*crudapp.FormRecord{rec}); err != nil {
		return nil, scope, crudapp.RecordAccess{}, err
	}
	return rec, scope, scope.permit(rec), nil
}

// recordReacher reaches the records of one request as reachRecord does,
// with each table's scope and the caller's visibility in it worked out once
// per table: they depend on the caller and the table only. A delete of 108
// progress reports worked them out 108 times, some 40 queries a record
// (2026-12-12). freshParents reads a record's parents again for each record
// — a delete before it may have changed one; without it the parents read
// serve the request's other records too.
type recordReacher struct {
	h            *handler
	act          *actor
	store        *crudapp.Store
	freshParents bool
	tables       map[string]*reachedTable
}

// reachedTable is what reaching a table's records once has worked out.
type reachedTable struct {
	scope formRecordScope
	vis   crudapp.Visibility
}

func (h *handler) newRecordReacher(act *actor, store *crudapp.Store, freshParents bool) *recordReacher {
	return &recordReacher{h: h, act: act, store: store, freshParents: freshParents, tables: map[string]*reachedTable{}}
}

// table is formID's scope for the caller, and their visibility in it when
// they reach it.
func (r *recordReacher) table(ctx context.Context, formID string) (*reachedTable, error) {
	if t := r.tables[formID]; t != nil {
		return t, nil
	}
	scope, err := r.h.resolveFormRecordScope(ctx, r.act, formID)
	if err != nil {
		return nil, err
	}
	t := &reachedTable{scope: scope}
	if scope.reach {
		if t.vis, err = r.h.recordVisibility(ctx, scope); err != nil {
			return nil, err
		}
	}
	r.tables[formID] = t
	return t, nil
}

// reach is reachRecord for a record of the request.
func (r *recordReacher) reach(ctx context.Context, recordID string) (*crudapp.FormRecord, formRecordScope, crudapp.RecordAccess, error) {
	if _, err := uuid.Parse(recordID); err != nil {
		return nil, formRecordScope{}, crudapp.RecordAccess{}, errRecordNotReached
	}
	rec, err := r.store.GetRecord(ctx, recordID)
	if errors.Is(err, crudapp.ErrRecordNotFound) {
		return nil, formRecordScope{}, crudapp.RecordAccess{}, errRecordNotReached
	}
	if err != nil {
		return nil, formRecordScope{}, crudapp.RecordAccess{}, err
	}
	t, err := r.table(ctx, rec.FormID)
	if err != nil {
		return nil, formRecordScope{}, crudapp.RecordAccess{}, err
	}
	if !t.scope.reach {
		return nil, t.scope, crudapp.RecordAccess{}, errRecordNotReached
	}
	if r.freshParents && t.scope.parents != nil {
		// A fresh cache, links kept: the scope handed out before keeps its own.
		t.scope.parents = &parentCache{links: t.scope.parents.links, byCode: map[string]parentRecord{}}
	}
	rec, err = r.store.VisibleRecord(ctx, t.scope.form, t.vis, recordID)
	if errors.Is(err, crudapp.ErrRecordNotFound) {
		return nil, t.scope, crudapp.RecordAccess{}, errRecordNotReached
	}
	if err != nil {
		return nil, t.scope, crudapp.RecordAccess{}, err
	}
	if err := r.h.prefetchParents(ctx, &t.scope, []*crudapp.FormRecord{rec}); err != nil {
		return nil, t.scope, crudapp.RecordAccess{}, err
	}
	return rec, t.scope, t.scope.permit(rec), nil
}

// recordPosting is one metric contribution a form record holds through a
// form-to-metric mapping, at the members (JSON) it posts to.
type recordPosting struct {
	mappingID, targetMetricID, modelID, revisionID, members string
	recordID                                                string
}

// recordPostings lists the postings the records hold, read before they are
// deleted so withdrawPostings can take them back out of the metrics.
func (h *handler) recordPostings(ctx context.Context, recordIDs ...string) ([]recordPosting, error) {
	if len(recordIDs) == 0 {
		return nil, nil
	}
	rows, err := h.db.Query(ctx, `
		SELECT p.mapping_id::text, m.target_metric_id::text,
		       m.model_id::text, COALESCE(p.revision_id::text, ''), p.dim_members::text, p.form_record_id::text
		FROM runtime.form_record_posting p
		JOIN model.form_metric_mapping m ON m.id = p.mapping_id
		WHERE p.form_record_id = ANY($1::uuid[])`, recordIDs)
	if err != nil {
		return nil, fmt.Errorf("read record postings: %w", err)
	}
	defer rows.Close()
	var out []recordPosting
	for rows.Next() {
		var p recordPosting
		if err := rows.Scan(&p.mappingID, &p.targetMetricID, &p.modelID, &p.revisionID, &p.members, &p.recordID); err != nil {
			return nil, fmt.Errorf("read record postings: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// withdrawn is what withdrawPostings changed in one model: the input cells
// whose totals changed, by revision, and the metrics whose mapping was
// recomputed whole (a copied fact row was in the way, or recomputing at
// the cells failed).
type withdrawn struct {
	cells map[string][]calculation.ChangedCell
	whole []struct{ RevisionID, MetricID string }
}

// withdrawPostings re-aggregates the totals deleted records posted to, once
// per mapping and only where they posted (recordpost.RecomputeFactInputAt).
// The posting rows cascade away with the records; the totals in
// runtime.fact_input do not, so without this a deleted record's value
// stayed in the metric until some other posting recomputed it. Deleting a
// project had recomputed the whole of each mapping once per posting: 187
// times for one project, five minutes of database work (2026-12-11).
func (h *handler) withdrawPostings(ctx context.Context, ps []recordPosting, userID string) map[string]*withdrawn {
	type key struct{ mappingID, revisionID string }
	type group struct {
		modelID, metricID string
		buckets           map[recordpost.Bucket]bool
	}
	groups := map[key]*group{}
	var order []key
	for _, p := range ps {
		k := key{p.mappingID, p.revisionID}
		g := groups[k]
		if g == nil {
			g = &group{modelID: p.modelID, metricID: p.targetMetricID, buckets: map[recordpost.Bucket]bool{}}
			groups[k] = g
			order = append(order, k)
		}
		g.buckets[recordpost.Bucket{Revision: p.revisionID, Members: p.members}] = true
	}
	out := map[string]*withdrawn{}
	poster := h.records()
	for _, k := range order {
		g := groups[k]
		w := out[g.modelID]
		if w == nil {
			w = &withdrawn{cells: map[string][]calculation.ChangedCell{}}
			out[g.modelID] = w
		}
		buckets := make([]recordpost.Bucket, 0, len(g.buckets))
		for b := range g.buckets {
			buckets = append(buckets, b)
		}
		changed, whole, err := poster.RecomputeFactInputAt(ctx, k.mappingID, k.revisionID, userID, buckets)
		if err != nil {
			h.log.Error().Err(err).Str("mapping_id", k.mappingID).Msg("withdrawing a deleted record's postings failed — this metric's form-posted total is now stale")
			whole = true
		}
		if whole {
			w.whole = append(w.whole, struct{ RevisionID, MetricID string }{k.revisionID, g.metricID})
			continue
		}
		for _, b := range changed {
			w.cells[b.Revision] = append(w.cells[b.Revision], recordpost.BucketCell(g.metricID, b))
		}
	}
	return out
}

// recalcWithdrawn recalculates what withdrawPostings changed: the cells
// followed through their readers, a mapping recomputed whole as before.
func (h *handler) recalcWithdrawn(ctx context.Context, w map[string]*withdrawn) {
	sched := calculation.NewScheduler(h.log, calculation.NewStore(h.db.For(ctx)))
	for modelID, m := range w {
		for revID, cells := range m.cells {
			if err := sched.RecalcAffectedCells(ctx, modelID, revID, cells); err != nil {
				h.log.Warn().Err(err).Str("model", modelID).Str("revision", revID).Msg("recalc after a record was deleted")
			}
		}
		if len(m.whole) > 0 {
			h.recalcAfterDimChange(ctx, modelID, m.whole)
		}
	}
}

// jsonRecordErr answers a record route's error: 404 for a record or form
// the caller does not reach, 500 otherwise.
func jsonRecordErr(w http.ResponseWriter, err error, what string) {
	if errors.Is(err, errRecordNotReached) {
		jsonErr(w, fmt.Errorf("%s not found", what), http.StatusNotFound)
		return
	}
	jsonErr(w, err, http.StatusInternalServerError)
}

// nextCursorHeader carries the continuation of a paged record list: present
// when more records the caller may see can follow, absent on the last page.
const nextCursorHeader = "X-Next-Cursor"

// Record pages: limit records per page by default, at most maxRecordPage.
const (
	defaultRecordPage = 100
	maxRecordPage     = 1000
)

// recordPageParams reads ?limit and ?cursor of a record list.
func recordPageParams(r *http.Request) (limit int, after *crudapp.RecordPosition, err error) {
	limit = defaultRecordPage
	if v := r.URL.Query().Get("limit"); v != "" {
		n, convErr := strconv.Atoi(v)
		if convErr != nil || n < 1 || n > maxRecordPage {
			return 0, nil, fmt.Errorf("limit must be between 1 and %d", maxRecordPage)
		}
		limit = n
	}
	if c := r.URL.Query().Get("cursor"); c != "" {
		if after, err = decodeRecordCursor(c); err != nil {
			return 0, nil, err
		}
	}
	return limit, after, nil
}

// visibleRecordPage is up to limit records of the scope's table its caller
// may see, newest first, after `after`. What they may not see is left out
// by the query itself (recordVisibility), so it neither fills the page nor
// ends the list early — a list of the newest 100 rows, filtered, did both.
// next continues after the last record served, never after a withheld one,
// whose place would otherwise be disclosed; "" when no more can follow.
func (h *handler) visibleRecordPage(ctx context.Context, scope formRecordScope, store *crudapp.Store, after *crudapp.RecordPosition, limit int) (records []*crudapp.FormRecord, next string, err error) {
	vis, err := h.recordVisibility(ctx, scope)
	if err != nil {
		return nil, "", err
	}
	// One more than the page shows whether another page follows.
	records, err = store.VisibleRecordsPage(ctx, scope.form, vis, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	if len(records) > limit {
		records = records[:limit]
		return records, encodeRecordCursor(records[limit-1]), nil
	}
	return records, "", nil
}

// A record cursor is the position of the last record served, opaque to the
// caller. It grants nothing: every page is read and filtered for whoever
// presents it.
func encodeRecordCursor(rec *crudapp.FormRecord) string {
	return base64.RawURLEncoding.EncodeToString([]byte(rec.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + rec.ID))
}

func decodeRecordCursor(c string) (*crudapp.RecordPosition, error) {
	bad := fmt.Errorf("invalid cursor")
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return nil, bad
	}
	at, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return nil, bad
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, bad
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, bad
	}
	return &crudapp.RecordPosition{CreatedAt: t, ID: id}, nil
}
