package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
)

// deleteBatch gathers what deleting records leaves to do after them: the
// postings they held, to withdraw where they were, and the kept members
// that went with them, whose cells are dropped and whose readers follow.
// flushDeleteBatch does it once for every delete gathered: deleting a
// programme's projects one by one had queued one withdrawal and one
// recalculation per project, overlapping (2026-12-11).
type deleteBatch struct {
	userID    string
	postings  []recordPosting
	removed   map[string]map[string][]string // model ID → dimension ID → codes
	revisions map[string]bool                // the revisions shown as pending meanwhile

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
func (b *deleteBatch) add(userID string, scope formRecordScope, postings []recordPosting, removed map[string][]string) {
	if len(postings) == 0 && len(removed) == 0 {
		return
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
	postings, removed, userID := b.postings, b.removed, b.userID
	go func() {
		bg, done := h.backgroundRecalc(keep, "recalculation after records were deleted")
		defer done()
		defer func() {
			for rev, seq := range seqs {
				h.recalcDone(keep, rev, seq)
			}
		}()
		w := h.withdrawPostings(bg, postings, userID)
		for modelID, dims := range removed {
			h.recalcMembersRemoved(bg, modelID, dims, w)
		}
		h.recalcWithdrawn(bg, w)
	}()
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
	reach = h.newRecordReacher(act, store, true)
	batch := &deleteBatch{checks: h.records().NewPostingChecks(true), reach: reach}
	defer h.flushDeleteBatch(ctx, batch)
	deleted, cleared := 0, 0
	// In checkTogether's order: each after the records of the request
	// naming it, so each delete is checked again on its own and passes.
	for _, it := range checked.order {
		id := it.rec.ID
		// Read again: an earlier delete of this request may have taken it
		// with its cascade, or emptied a field of it.
		rec, scope, access, err := reach.reach(ctx, id)
		if errors.Is(err, errRecordNotReached) {
			continue
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		res, err := h.deleteRecord(ctx, act, store, rec, scope, access, false, batch)
		if err != nil {
			status := http.StatusInternalServerError
			var ref *recordDeleteRefusal
			if errors.As(err, &ref) {
				status = ref.status
			}
			// Each record is deleted on its own: what went before this
			// one stays deleted, and the answer says so.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":   fmt.Sprintf("%d records deleted, then record %s could not be and the rest were not deleted: %s", deleted, id, err.Error()),
				"deleted": deleted,
			})
			return
		}
		deleted += res.deleted
		cleared += res.cleared
	}
	jsonOK(w, map[string]any{"status": "deleted", "deleted": deleted, "cleared": cleared})
}
