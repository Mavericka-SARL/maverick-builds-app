package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// deleteBatch gathers what deleting records leaves to do after them: the
// postings they held, to withdraw where they were, and the kept members
// that went with them, whose cells are dropped and whose readers follow.
// flushDeleteBatch does it once for every delete gathered: deleting a
// programme's projects one by one had queued one withdrawal and one
// recalculation per project, overlapping (2026-12-11).
type deleteBatch struct {
	userID   string
	postings []recordPosting
	removed  map[string]map[string][]string // model ID → dimension ID → codes
	// gone: what those members' properties held (model ID → dimension ID →
	// code → property → value; recordpost.DeletePlan.DroppedProperties).
	gone      map[string]map[string]map[string]map[string]string
	revisions map[string]bool // the revisions shown as pending meanwhile

	// among, in a check, is what the request deletes together
	// (checkTogether); checks, when set, checks what the records posted
	// with what the request's checks before have read (fresh between
	// deletes: recordpost.NewPostingChecks).
	among  *deleteSelection
	checks *recordpost.PostingChecks
	// reach, when set, is the request's tables as its caller reaches them
	// (restrictDeletePlan).
	reach *recordReacher
}

// deleteItem is a record one request deletes, as reachRecord reached it.
type deleteItem struct {
	rec    *crudapp.FormRecord
	scope  formRecordScope
	access crudapp.RecordAccess
}

// deleteSelection is what the records of one request take when deleted
// together: going holds every record that goes, the request's own and
// those their delete rules take with them, and by the record of the
// request deleting each.
type deleteSelection struct {
	going map[string]bool
	by    map[string]string
}

// deletesChecked is checkTogether's answer: refused holds each record that
// may not go (none: all may), checked what each would do, order the records
// in the order to delete them one by one, and going how many records go in
// all, the cascades included and counted once.
type deletesChecked struct {
	refused map[string]*recordDeleteRefusal
	checked map[string]recordDeleted
	order   []deleteItem
	going   int
}

// checkTogether runs deleteRecord's checks on the records of one request as
// one delete (POST /api/records/delete, the AI Developer's delete_records):
// a record named only by records the request deletes, or takes with them,
// is not refused for it, and it is deleted after them. Checked one by one,
// ticking every activity of a list was refused because activities name
// each other as predecessors (2026-12-12).
func (h *handler) checkTogether(ctx context.Context, act *actor, store *crudapp.Store, items []deleteItem) (deletesChecked, error) {
	out := deletesChecked{refused: map[string]*recordDeleteRefusal{}, checked: map[string]recordDeleted{}}
	sel := &deleteSelection{going: map[string]bool{}, by: map[string]string{}}
	for _, it := range items {
		sel.by[it.rec.ID] = it.rec.ID
	}
	// What a kept record's delete rules take with it goes too, by it.
	for _, it := range items {
		if !it.scope.form.KeepsDimension() {
			continue
		}
		plan, err := h.records().PlanDelete(ctx, it.scope.form, it.rec)
		if err != nil {
			return out, err
		}
		for _, id := range plan.DeletedRecords() {
			if _, ok := sel.by[id]; !ok {
				sel.by[id] = it.rec.ID
			}
		}
	}
	for id := range sel.by {
		sel.going[id] = true
	}
	check := &deleteBatch{among: sel, checks: h.records().NewPostingChecks(false), reach: h.newRecordReacher(act, store, false)}
	named, cleared := map[string][]string{}, map[string][]string{}
	for _, it := range items {
		res, err := h.deleteRecord(ctx, act, store, it.rec, it.scope, it.access, true, check)
		if err != nil {
			var ref *recordDeleteRefusal
			if !errors.As(err, &ref) {
				return out, err
			}
			out.refused[it.rec.ID] = ref
			continue
		}
		out.checked[it.rec.ID] = res
		by := func(ids []string) []string {
			var first []string
			for _, id := range ids {
				if o := sel.by[id]; o != "" && o != it.rec.ID {
					first = append(first, o)
				}
			}
			return first
		}
		named[it.rec.ID], cleared[it.rec.ID] = by(res.before), by(res.beforeClear)
	}
	if len(out.refused) > 0 {
		return out, nil
	}
	order, ring := orderDeletes(items, named, cleared)
	for _, it := range ring {
		out.refused[it.rec.ID] = &recordDeleteRefusal{status: http.StatusConflict,
			msg: it.scope.form.MemberLabel(it.rec.Data) + " cannot be deleted with the records it names, which name it in turn: empty one of those fields first"}
	}
	out.order, out.going = order, len(sel.by)
	return out, nil
}

// orderDeletes orders the records of one request to delete them one by
// one: each after the records of the request that name it under a "block"
// rule (named), and where it can be, after those it would empty a field of
// (cleared). ring is what is left when records name each other round under
// "block" rules: no order deletes them.
func orderDeletes(items []deleteItem, named, cleared map[string][]string) (order, ring []deleteItem) {
	done := map[string]bool{}
	ready := func(id string, clears bool) bool {
		for _, o := range named[id] {
			if !done[o] {
				return false
			}
		}
		if clears {
			for _, o := range cleared[id] {
				if !done[o] {
					return false
				}
			}
		}
		return true
	}
	left := items
	for len(left) > 0 {
		var next []deleteItem
		for _, it := range left {
			if ready(it.rec.ID, true) {
				order = append(order, it)
				done[it.rec.ID] = true
			} else {
				next = append(next, it)
			}
		}
		if len(next) == len(left) {
			// Only "clear" rules hold them back round: the first no "block"
			// rule holds goes, emptying the fields naming it.
			i := slices.IndexFunc(next, func(it deleteItem) bool { return ready(it.rec.ID, false) })
			if i < 0 {
				return order, next
			}
			order = append(order, next[i])
			done[next[i].rec.ID] = true
			next = slices.Delete(next, i, i+1)
		}
		left = next
	}
	return order, nil
}

// add records what deleting a record of scope, by userID, leaves: the
// postings it and the records deleted with it held, and the members that
// went (dimension ID → codes).
func (b *deleteBatch) add(userID string, scope formRecordScope, postings []recordPosting, removed map[string][]string,
	gone map[string]map[string]map[string]string) {
	if len(postings) == 0 && len(removed) == 0 {
		return
	}
	for d, byCode := range gone {
		if b.gone == nil {
			b.gone = map[string]map[string]map[string]map[string]string{}
		}
		if b.gone[scope.modelID] == nil {
			b.gone[scope.modelID] = map[string]map[string]map[string]string{}
		}
		if b.gone[scope.modelID][d] == nil {
			b.gone[scope.modelID][d] = map[string]map[string]string{}
		}
		for code, props := range byCode {
			b.gone[scope.modelID][d][code] = props
		}
	}
	b.userID = userID
	b.postings = append(b.postings, postings...)
	if len(removed) > 0 {
		if b.removed == nil {
			b.removed = map[string]map[string][]string{}
		}
		dims := b.removed[scope.modelID]
		if dims == nil {
			dims = map[string][]string{}
			b.removed[scope.modelID] = dims
		}
		for d, codes := range removed {
			dims[d] = append(dims[d], codes...)
		}
	}
	if scope.revisionID != "" {
		if b.revisions == nil {
			b.revisions = map[string]bool{}
		}
		b.revisions[scope.revisionID] = true
	}
}

// flushDeleteBatch withdraws b's postings and recalculates once, after the
// request has answered; the revisions show their calculated cells as
// pending until it ends.
func (h *handler) flushDeleteBatch(ctx context.Context, b *deleteBatch) {
	if b == nil || (len(b.postings) == 0 && len(b.removed) == 0) {
		return
	}
	seqs := make(map[string]int64, len(b.revisions))
	for rev := range b.revisions {
		seqs[rev] = h.requestRecalc(ctx, rev)
	}
	keep := context.WithoutCancel(ctx)
	postings, removed, gone, userID := b.postings, b.removed, b.gone, b.userID
	go func() {
		bg, done := h.backgroundRecalc(keep, "recalculation after records were deleted")
		defer done()
		bg = withPendingRecalcs(bg, seqs)
		defer func() {
			for rev, seq := range seqs {
				h.recalcDone(keep, rev, seq)
			}
		}()
		w := h.withdrawPostings(bg, postings, userID)
		for modelID, dims := range removed {
			h.recalcMembersRemoved(bg, modelID, dims, gone[modelID], w)
		}
		h.recalcWithdrawn(bg, w)
	}()
}

// deletedTogether is what deleteChecked did: the records of the request it
// deleted (one taken by an earlier record's cascade is not counted again),
// every record deleted, cascades included, and the records a field of was
// emptied.
type deletedTogether struct {
	requested, all, cleared int
}

// deleteChecked deletes the records checkTogether checked, in its order and
// in one transaction: a record changed since it was checked (its status)
// refuses the whole request, and nothing is deleted. What they posted is
// withdrawn, their deletes audited and what reads them recalculated after
// the transaction commits. Each record used to be deleted in a
// transaction of its own, so a failure part-way left the records before it
// deleted (2026-12-13).
func (h *handler) deleteChecked(ctx context.Context, act *actor, checked deletesChecked) (deletedTogether, error) {
	var out deletedTogether
	// What every record going posted, read before anything goes.
	var ids []string
	for _, it := range checked.order {
		if p := checked.checked[it.rec.ID].plan; p != nil {
			ids = append(ids, p.DeletedRecords()...)
		} else {
			ids = append(ids, it.rec.ID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	all, err := h.recordPostings(ctx, ids...)
	if err != nil {
		return out, err
	}
	postingsOf := map[string][]recordPosting{}
	for _, p := range all {
		postingsOf[p.recordID] = append(postingsOf[p.recordID], p)
	}

	type ran struct {
		it      deleteItem
		plan    *recordpost.DeletePlan
		deleted []string
	}
	var done []ran
	gone := map[string]bool{}
	tx, err := h.db.For(ctx).Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	changed := func(it deleteItem) error {
		return &recordDeleteRefusal{status: http.StatusConflict,
			msg: it.scope.form.MemberLabel(it.rec.Data) + " changed since it was checked, so no record was deleted: reload and try again"}
	}
	for _, it := range checked.order {
		if gone[it.rec.ID] {
			continue // taken by the cascade of a record before it
		}
		r := ran{it: it, plan: checked.checked[it.rec.ID].plan}
		if r.plan != nil {
			deleted, cleared, err := recordpost.ExecuteDeleteTx(ctx, tx, r.plan, it.rec.Status, act.UserID, gone)
			if errors.Is(err, crudapp.ErrRecordChanged) {
				return out, changed(it)
			} else if err != nil {
				return out, err
			}
			r.deleted = deleted
			out.cleared += cleared
		} else {
			if err := crudapp.NewStoreOn(tx).DeleteRecordFrom(ctx, it.rec.ID, it.rec.Status); errors.Is(err, crudapp.ErrRecordChanged) {
				return out, changed(it)
			} else if err != nil {
				return out, err
			}
			gone[it.rec.ID] = true
			r.deleted = []string{it.rec.ID}
		}
		done = append(done, r)
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}

	batch := &deleteBatch{}
	defer h.flushDeleteBatch(ctx, batch)
	bgCtx := context.WithoutCancel(ctx)
	store := crudapp.NewStore(h.db.For(ctx))
	for _, r := range done {
		out.requested++
		out.all += len(r.deleted)
		var postings []recordPosting
		for _, id := range r.deleted {
			postings = append(postings, postingsOf[id]...)
		}
		var removed map[string][]string
		if r.plan != nil {
			removed = map[string][]string{}
			mine := map[string]bool{}
			for _, id := range r.deleted {
				mine[id] = true
			}
			for _, m := range r.plan.DroppedMembers() {
				if mine[m.RecordID] {
					removed[m.DimID] = append(removed[m.DimID], m.Code)
				}
			}
			// A cleared record posts what it holds now.
			for _, c := range r.plan.ClearedRecords() {
				if cur, err := store.GetRecord(ctx, c.RecordID); err == nil {
					recordID, formID, status, data := c.RecordID, cur.FormID, cur.Status, cur.Data
					go func() { _ = h.applyFormMappings(bgCtx, recordID, formID, status, data, act.UserID) }()
				}
			}
		} else if r.it.access.ParentDecided {
			h.reopenParents(ctx, &r.it.scope, act, r.it.rec.Data)
		}
		var gone map[string]map[string]map[string]string
		if r.plan != nil {
			gone = r.plan.DroppedProperties()
		}
		batch.add(act.UserID, r.it.scope, postings, removed, gone)
		for i, id := range r.deleted {
			meta := map[string]string{"form_id": r.it.rec.FormID, "status": r.it.rec.Status}
			if r.plan != nil {
				if i == 0 {
					meta["deleted_with_it"] = strconv.Itoa(len(r.deleted) - 1)
					meta["cleared"] = strconv.Itoa(len(r.plan.ClearedRecords()))
				} else {
					meta = map[string]string{"deleted_with": r.it.rec.ID}
				}
			}
			auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
				Category: auditlog.CategoryDataChange, EventType: auditlog.EventRecordDeleted,
				ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
				ApplicationID: r.it.scope.appID, ResourceType: "form_record", ResourceID: id,
				Metadata: meta,
			})
		}
	}
	return out, nil
}

// maxBulkDelete is the most records one POST /api/records/delete names.
const maxBulkDelete = 5000

// bulkDeleteRefusal is one record a bulk delete cannot delete, and why.
type bulkDeleteRefusal struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// recordsBulkDelete is POST /api/records/delete {"ids": [...], "dry_run"}:
// it deletes the records named, each as DELETE /api/records/{id} deletes
// it (deleteRecord) — by whoever may delete it, with its delete rules'
// cascade — and every record is checked before any is deleted: one that
// cannot be deleted refuses them all (409, refusals says which and why).
// The records are checked together (checkTogether): one named only by
// records of the request, or by records their cascades take, is not refused
// for it, and is deleted after them.
// What they posted is withdrawn, and what reads it recalculated, once for
// all of them. A record a kept record's cascade took with it earlier in the
// request counts as deleted. dry_run checks and deletes nothing.
func (h *handler) recordsBulkDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, err, http.StatusUnauthorized)
		return
	}
	var req struct {
		IDs    []string `json:"ids"`
		DryRun bool     `json:"dry_run"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	switch {
	case len(req.IDs) == 0:
		jsonErr(w, errors.New("ids: name at least one record"), http.StatusBadRequest)
		return
	case len(req.IDs) > maxBulkDelete:
		jsonErr(w, fmt.Errorf("ids: at most %d records at a time", maxBulkDelete), http.StatusBadRequest)
		return
	}
	store := crudapp.NewStore(h.db.For(ctx))
	var items []deleteItem
	var refusals []bulkDeleteRefusal
	seen := map[string]bool{}
	reach := h.newRecordReacher(act, store, false)
	for _, id := range req.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		rec, scope, access, err := reach.reach(ctx, id)
		if errors.Is(err, errRecordNotReached) {
			refusals = append(refusals, bulkDeleteRefusal{ID: id, Error: "record not found"})
			continue
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		items = append(items, deleteItem{rec: rec, scope: scope, access: access})
	}
	checked, err := h.checkTogether(ctx, act, store, items)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	for _, it := range items {
		if ref := checked.refused[it.rec.ID]; ref != nil {
			refusals = append(refusals, bulkDeleteRefusal{ID: it.rec.ID, Error: ref.msg})
		}
	}
	if len(refusals) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":    fmt.Sprintf("%d of the %d records cannot be deleted, so none was", len(refusals), len(seen)),
			"refusals": refusals,
		})
		return
	}
	if req.DryRun {
		jsonOK(w, map[string]any{"status": "ok", "deleted": checked.going})
		return
	}
	// Every record in one transaction (deleteChecked): one that fails
	// deletes none.
	res, err := h.deleteChecked(ctx, act, checked)
	if err != nil {
		var ref *recordDeleteRefusal
		if errors.As(err, &ref) {
			jsonErr(w, errors.New(ref.msg), ref.status)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	deleted, cleared := res.all, res.cleared
	jsonOK(w, map[string]any{"status": "deleted", "deleted": deleted, "cleared": cleared})
}
