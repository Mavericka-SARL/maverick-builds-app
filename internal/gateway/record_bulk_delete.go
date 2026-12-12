package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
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
	var ids []string
	var refusals []bulkDeleteRefusal
	seen := map[string]bool{}
	would := 0
	for _, id := range req.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		rec, scope, access, err := h.reachRecord(ctx, act, store, id)
		if errors.Is(err, errRecordNotReached) {
			refusals = append(refusals, bulkDeleteRefusal{ID: id, Error: "record not found"})
			continue
		} else if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		res, err := h.deleteRecord(ctx, act, store, rec, scope, access, true, nil)
		if err != nil {
			var ref *recordDeleteRefusal
			if !errors.As(err, &ref) {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			refusals = append(refusals, bulkDeleteRefusal{ID: id, Error: ref.msg})
			continue
		}
		would += res.deleted
		ids = append(ids, id)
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
		jsonOK(w, map[string]any{"status": "ok", "deleted": would})
		return
	}
	batch := &deleteBatch{}
	defer h.flushDeleteBatch(ctx, batch)
	deleted, cleared := 0, 0
	for _, id := range ids {
		// Read again: an earlier delete of this request may have taken it
		// with its cascade, or emptied a field of it.
		rec, scope, access, err := h.reachRecord(ctx, act, store, id)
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
