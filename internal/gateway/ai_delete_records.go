package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/aiassistant"
	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/recordpost"
)

// aiDeleteRecords deletes (or, dryRun, checks) a delete_records step's
// records as userID, the developer in the chat, each as DELETE
// /api/records/{id} deletes it (deleteRecord): a record they do not see is
// one the table does not have, a value two records hold names neither, and
// every record is checked before any is deleted — one refused refuses the
// step. The assistant could not delete a record and asked the developer to
// do it by hand (2026-11-17).
func (h *handler) aiDeleteRecords(ctx context.Context, userID string, req aiassistant.RecordsDelete, dryRun bool) (string, error) {
	act, err := h.actorByUserID(ctx, userID)
	if err != nil {
		return "", err
	}
	scope, err := h.resolveFormRecordScope(ctx, act, req.TableID)
	if err != nil {
		return "", err
	}
	if scope.form == nil {
		return "", fmt.Errorf("table %s not found", req.TableID)
	}
	form := scope.form
	if !scope.reach {
		return "", fmt.Errorf("you cannot reach the records of table '%s'", form.Name)
	}
	// The field each value names a record by: match_by, else the table's
	// code; a record id names its record in any table.
	field := form.CodeField()
	if req.MatchBy != "" {
		if field, err = recordpost.MatchField(form, req.MatchBy); err != nil {
			return "", err
		}
	}
	fieldLabel := "id"
	ids := map[string][]string{}
	if field != nil {
		fieldLabel = firstNonEmpty(field.Label, field.Name)
		if ids, err = recordpost.RecordIDsMatching(ctx, h.db.For(ctx), form, field, req.Values); err != nil {
			return "", err
		}
	}
	store := crudapp.NewStore(h.db.For(ctx))
	type target struct {
		value  string
		rec    *crudapp.FormRecord
		scope  formRecordScope
		access crudapp.RecordAccess
	}
	var targets []target
	var refusals []string
	refuse := func(value, msg string) {
		refusals = append(refusals, fmt.Sprintf("- %q: %s", value, msg))
	}
	taken := map[string]bool{} // a record named twice (by code and by id) is deleted once
	reach := h.newRecordReacher(act, store, false)
	for _, v := range req.Values {
		found := ids[v]
		if len(found) == 0 {
			if _, perr := uuid.Parse(v); perr == nil {
				found = []string{v}
			}
		}
		var reached []target
		for _, id := range found {
			rec, rs, access, rerr := reach.reach(ctx, id)
			if errors.Is(rerr, errRecordNotReached) {
				continue // a record they do not see is not there for them
			} else if rerr != nil {
				return "", rerr
			}
			if rec.FormID != form.ID {
				continue
			}
			reached = append(reached, target{value: v, rec: rec, scope: rs, access: access})
		}
		switch {
		case len(reached) == 0:
			refuse(v, fmt.Sprintf("no record of %s you can see has %s %q", form.Label, fieldLabel, v))
			continue
		case len(reached) > 1:
			refuse(v, fmt.Sprintf("%d records of %s hold %s %q: name each by its code instead", len(reached), form.Label, fieldLabel, v))
			continue
		}
		t := reached[0]
		if taken[t.rec.ID] {
			continue
		}
		taken[t.rec.ID] = true
		targets = append(targets, t)
	}
	// Checked together: a record named only by records of the step is
	// deleted after them, not refused (checkTogether).
	items := make([]deleteItem, len(targets))
	for i, t := range targets {
		items[i] = deleteItem{rec: t.rec, scope: t.scope, access: t.access}
	}
	checked, err := h.checkTogether(ctx, act, store, items)
	if err != nil {
		return "", err
	}
	for _, t := range targets {
		if ref := checked.refused[t.rec.ID]; ref != nil {
			refuse(t.value, strings.TrimPrefix(ref.msg, "forbidden: "))
		}
	}
	if len(refusals) > 0 {
		shown := refusals
		if len(shown) > 15 {
			shown = append(shown[:15:15], fmt.Sprintf("- … and %d more", len(refusals)-15))
		}
		return "", fmt.Errorf("%d of the %d record(s) cannot be deleted, so none was — the step is all or nothing:\n%s",
			len(refusals), len(req.Values), strings.Join(shown, "\n"))
	}
	deleted, withThem, cleared := 0, 0, 0
	if dryRun {
		for _, t := range targets {
			res := checked.checked[t.rec.ID]
			deleted++
			cleared += res.cleared
		}
		// The cascades counted once, though two records of the step share one.
		withThem = checked.going - deleted
	}
	if !dryRun {
		// Every record in one transaction (deleteChecked): one that fails
		// deletes none, and the step is all or nothing as checked.
		res, derr := h.deleteChecked(ctx, act, checked)
		if derr != nil {
			var ref *recordDeleteRefusal
			if errors.As(derr, &ref) {
				return "", fmt.Errorf("no record of %s was deleted: %s", form.Label, ref.msg)
			}
			return "", derr
		}
		deleted, withThem, cleared = res.requested, res.all-res.requested, res.cleared
	}
	verb := map[bool]string{false: "deleted", true: "would be deleted"}[dryRun]
	out := fmt.Sprintf("Table '%s': %d record(s) %s", form.Name, deleted, verb)
	if withThem > 0 {
		out += fmt.Sprintf(", with %d linked record(s) their fields' delete rules take with them", withThem)
	}
	if cleared > 0 {
		out += fmt.Sprintf("; %d linked record(s) have the field naming them emptied", cleared)
	}
	return out, nil
}
