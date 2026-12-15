package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// recordDeleteRefusal is a delete refused before anything was deleted:
// status is what DELETE /api/records/{id} answers with, and plan, for a
// record a kept dimension's "block" rule holds, what holds it (409).
type recordDeleteRefusal struct {
	status int
	msg    string
	plan   *recordpost.DeletePlan
}

func (e *recordDeleteRefusal) Error() string { return e.msg }

// recordDeleted is what deleting one record did, or would do.
type recordDeleted struct {
	// deleted counts the records that went, the record's own included (a
	// kept record's cascade adds the records deleted with it); cleared the
	// records whose field naming it was emptied.
	deleted, cleared int
	// kept: the record was a kept dimension's member.
	kept bool
	// before and beforeClear: records of the same request that name it, or
	// a record its cascade takes, under a "block" and a "clear" rule
	// (recordpost.DeletePlan.Before), when checked with batch.among.
	before, beforeClear []string
	// plan is a kept record's delete, as checked (deleteChecked runs it).
	plan *recordpost.DeletePlan
}

// deleteRecord deletes rec — reached by act through reachRecord, with its
// scope and act's access to it — as DELETE /api/records/{id} does, and as
// the AI Developer's delete_records step does for the developer: refused
// under a decided parent, without delete access, while a "block" rule's
// records name a kept record, or when its creator may no longer write where
// it posted; what it posted comes back out of the metrics, a kept record's
// cascade goes with it, and each deletion is audited. checkOnly runs every
// check and deletes nothing. The route used to hold all of this, so the AI
// had no way to delete a record (2026-11-17).
//
// batch, when not nil, gathers what the delete leaves to recalculate for
// the caller to flush once after several deletes (POST
// /api/records/delete); nil recalculates after this one. A check with
// batch.among set checks the record as one of those (checkTogether).
func (h *handler) deleteRecord(ctx context.Context, act *actor, store *crudapp.Store, rec *crudapp.FormRecord, scope formRecordScope, access crudapp.RecordAccess, checkOnly bool, batch *deleteBatch) (recordDeleted, error) {
	var out recordDeleted
	if access.ParentDecided && !access.Admin {
		msg, _, err := h.parentRefusal(ctx, &scope, rec.Data)
		if err != nil {
			return out, err
		}
		return out, &recordDeleteRefusal{status: http.StatusForbidden, msg: msg}
	}
	if !access.CanDelete(rec.Status) {
		return out, &recordDeleteRefusal{status: http.StatusForbidden, msg: "forbidden: you may not delete this record"}
	}
	// A record that is a kept dimension's member goes by the delete rules
	// of the fields naming it.
	var plan *recordpost.DeletePlan
	if scope.form.KeepsDimension() {
		out.kept = true
		var err error
		var going map[string]bool
		if batch != nil && batch.among != nil {
			going = batch.among.going
		}
		if plan, err = h.records().PlanDeleteAmong(ctx, scope.form, rec, going); err != nil {
			return out, err
		}
		var reach *recordReacher
		if batch != nil {
			reach = batch.reach
		}
		if err := h.restrictDeletePlan(ctx, act, plan, reach); err != nil {
			return out, err
		}
		if !plan.CanDelete() {
			return out, &recordDeleteRefusal{status: http.StatusConflict, msg: plan.Refusal(scope.form.MemberLabel(rec.Data)), plan: plan}
		}
		out.deleted, out.cleared = len(plan.DeletedRecords()), len(plan.ClearedRecords())
		out.before, out.beforeClear = plan.Before()
		out.plan = plan
	} else {
		out.deleted = 1
	}
	// A creator deleting their record withdraws what it posted: only from
	// cells they may write. An administrator removing someone's record
	// needs no write access there (a record posts within its creator's
	// access).
	if rec.CreatedBy != nil && *rec.CreatedBy == act.UserID {
		refusal := h.postingRefusal
		if batch != nil && batch.checks != nil {
			refusal = func(ctx context.Context, creatorID string, forYou bool, form *crudapp.FormDef, recordID string, to *recordState) (int, string, error) {
				return batch.checks.Refusal(ctx, creatorID, forYou, form, recordID, to)
			}
		}
		if code, msg, err := refusal(ctx, act.UserID, true, scope.form, rec.ID, nil); err != nil {
			return out, err
		} else if code != 0 {
			return out, &recordDeleteRefusal{status: code, msg: msg}
		}
	}
	if checkOnly {
		return out, nil
	}
	if batch == nil {
		batch = &deleteBatch{}
		defer h.flushDeleteBatch(ctx, batch)
	}
	if plan != nil {
		return out, h.deleteKeptRecord(ctx, act, scope, rec, plan, batch)
	}
	// What the record posted into metrics, taken back out once it is gone
	// (retractPostings).
	postings, err := h.recordPostings(ctx, rec.ID)
	if err != nil {
		return out, err
	}
	if err := store.DeleteRecordFrom(ctx, rec.ID, rec.Status); errors.Is(err, crudapp.ErrRecordChanged) {
		return out, &recordDeleteRefusal{status: http.StatusConflict, msg: "the record changed since it was read; reload it and try again"}
	} else if err != nil {
		return out, err
	}
	batch.add(act.UserID, scope, postings, nil, nil)
	if access.ParentDecided {
		h.reopenParents(ctx, &scope, act, rec.Data)
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventRecordDeleted,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ApplicationID: scope.appID, ResourceType: "form_record", ResourceID: rec.ID,
		Metadata: map[string]string{"form_id": rec.FormID, "status": rec.Status},
	})
	return out, nil
}

// deleteKeptRecord deletes rec, a record of a table keeping a dimension, by
// plan (checked by deleteRecord): it, the records deleted with it and the
// member it was go in one transaction, and the fields cleared are emptied.
func (h *handler) deleteKeptRecord(ctx context.Context, act *actor, scope formRecordScope, rec *crudapp.FormRecord, plan *recordpost.DeletePlan, batch *deleteBatch) error {
	ps := h.records()
	postings, err := h.recordPostings(ctx, plan.DeletedRecords()...)
	if err != nil {
		return err
	}
	if err := ps.ExecuteDelete(ctx, plan, rec.Status, act.UserID); errors.Is(err, crudapp.ErrRecordChanged) {
		return &recordDeleteRefusal{status: http.StatusConflict, msg: "the record changed since it was read; reload it and try again"}
	} else if err != nil {
		return err
	}
	bgCtx, userID := context.WithoutCancel(ctx), act.UserID
	// A cleared record posts what it holds now.
	store := crudapp.NewStore(h.db.For(ctx))
	for _, c := range plan.ClearedRecords() {
		if cur, err := store.GetRecord(ctx, c.RecordID); err == nil {
			formID, status, data := cur.FormID, cur.Status, cur.Data
			go func() { _ = h.applyFormMappings(bgCtx, c.RecordID, formID, status, data, userID) }()
		}
	}
	removed := map[string][]string{}
	for _, m := range plan.DroppedMembers() {
		removed[m.DimID] = append(removed[m.DimID], m.Code)
	}
	batch.add(userID, scope, postings, removed, plan.DroppedProperties())
	deleted := plan.DeletedRecords()
	for i, id := range deleted {
		meta := map[string]string{"form_id": rec.FormID, "status": rec.Status}
		if i == 0 {
			meta["deleted_with_it"] = strconv.Itoa(len(deleted) - 1)
			meta["cleared"] = strconv.Itoa(len(plan.ClearedRecords()))
		} else {
			meta = map[string]string{"deleted_with": rec.ID}
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryDataChange, EventType: auditlog.EventRecordDeleted,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ApplicationID: scope.appID, ResourceType: "form_record", ResourceID: id,
			Metadata: meta,
		})
	}
	return nil
}

// recalcMembersRemoved recalculates modelID after the members removed
// (dimension ID → codes) were deleted with their records, whose postings
// were withdrawn (w): one pass per revision the members were in, following
// the input cells the withdrawal changed there as well, which it takes out
// of w (recalcWithdrawn recalculates the rest).
func (h *handler) recalcMembersRemoved(ctx context.Context, modelID string, removed map[string][]string,
	gone map[string]map[string]map[string]string, w map[string]*withdrawn) {
	byRev := map[string]map[string][]string{}
	if len(removed) > 0 {
		dimIDs := make([]string, 0, len(removed))
		for d := range removed {
			dimIDs = append(dimIDs, d)
		}
		rows, err := h.db.Query(ctx, `SELECT id::text, COALESCE(revision_id::text,'') FROM model.dimension_def WHERE id = ANY($1::uuid[])`, dimIDs)
		if err != nil {
			h.log.Warn().Err(err).Msg("read the revisions of deleted members")
		} else {
			for rows.Next() {
				var id, rev string
				if rows.Scan(&id, &rev) == nil && rev != "" {
					if byRev[rev] == nil {
						byRev[rev] = map[string][]string{}
					}
					byRev[rev][id] = removed[id]
				}
			}
			rows.Close()
		}
	}
	m := w[modelID]
	sched := calculation.NewScheduler(h.log, calculation.NewStore(h.db.For(ctx)))
	for rev, dims := range byRev {
		var cells []calculation.ChangedCell
		if m != nil {
			cells = m.cells[rev]
			delete(m.cells, rev)
		}
		if err := sched.RecalcMembersRemovedHeld(ctx, modelID, rev, dims, gone, cells); err != nil {
			h.log.Warn().Err(err).Str("revision", rev).Msg("recalc after a kept member was removed")
		}
	}
}

// jsonRecordDeleteErr answers DELETE /api/records/{id} that deleteRecord
// refused or failed: a "block" rule's refusal with its plan (409), another
// refusal with its status, anything else a server error.
func jsonRecordDeleteErr(w http.ResponseWriter, err error) {
	var ref *recordDeleteRefusal
	switch {
	case errors.As(err, &ref) && ref.plan != nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": ref.msg, "plan": ref.plan})
	case errors.As(err, &ref):
		jsonErr(w, errors.New(ref.msg), ref.status)
	default:
		jsonErr(w, err, http.StatusInternalServerError)
	}
}
