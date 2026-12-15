package recordpost

// Deleting a record of a table that keeps a dimension: the records of other
// tables naming its member go by their dimension field's delete rule —
// "block" (it cannot be deleted while one names it), "cascade" (they are
// deleted with it, and so on down) or "clear" (the field is emptied). The
// plan is worked out first, so the person confirming sees what goes; then
// it is carried out in one transaction, or not at all.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
)

// DeleteRef is how many records of a table a delete touches through one of
// its fields.
type DeleteRef struct {
	TableID    string `json:"table_id"`
	TableLabel string `json:"table_label"`
	Field      string `json:"field"`
	FieldLabel string `json:"field_label"`
	Count      int    `json:"count"`

	// ids are the records counted, for Restrict.
	ids []string
}

// DeletePlan is what deleting a record does.
type DeletePlan struct {
	// Blocked lists what stops the delete: records naming the member under
	// a "block" rule, and Reasons the model's own uses of it (a formula).
	Blocked []DeleteRef `json:"blocked"`
	Reasons []string    `json:"reasons,omitempty"`
	// Cascade lists the records deleted with it, Clear the records whose
	// field is emptied.
	Cascade []DeleteRef `json:"cascade"`
	Clear   []DeleteRef `json:"clear"`

	deletes []plannedDelete
	clears  []plannedClear
	hidden  bool
	// droppedProps: what the members deleted held (DroppedProperties).
	droppedProps map[string]map[string]map[string]string

	// before and beforeClear are records the same request deletes
	// (PlanDeleteAmong) that name a record this plan deletes, under a
	// "block" and a "clear" rule: deleted first, they leave nothing to
	// refuse or to empty.
	before, beforeClear []string
}

// Restrict recounts the plan's linked records as one person sees them:
// seen answers how many of a table's records ids that person sees. Each
// count becomes the seen ones, a table with none seen leaves the lists, and
// Hidden reports whether any linked record was not seen. The counts told a
// deleter how many records they could not see a delete would take
// (2026-10-17); a plan with hidden records is refused (HiddenRefusal).
func (p *DeletePlan) Restrict(seen func(tableID string, ids []string) (int, error)) error {
	for _, list := range []*[]DeleteRef{&p.Blocked, &p.Cascade, &p.Clear} {
		kept := (*list)[:0]
		for _, r := range *list {
			n, err := seen(r.TableID, r.ids)
			if err != nil {
				return err
			}
			if n < r.Count {
				p.hidden = true
			}
			r.Count = n
			if n > 0 {
				kept = append(kept, r)
			}
		}
		*list = kept
	}
	return nil
}

// Hidden reports whether Restrict found linked records the person does not
// see.
func (p *DeletePlan) Hidden() bool { return p.hidden }

// HiddenRefusal is the refusal of a plan that would delete, empty or be
// blocked by records the deleter does not see (owner's decision,
// 2026-11-08): it names no count of them.
const HiddenRefusal = "records you cannot see are linked to it, so you cannot delete it; someone who sees them can"

// CanDelete reports whether nothing blocks the plan.
func (p *DeletePlan) CanDelete() bool {
	return !p.hidden && len(p.Blocked) == 0 && len(p.Reasons) == 0
}

// Refusal is the sentence a blocked plan answers with ("" when it is not).
func (p *DeletePlan) Refusal(label string) string {
	if p.CanDelete() {
		return ""
	}
	if p.hidden {
		return label + ": " + HiddenRefusal
	}
	msg := fmt.Sprintf("%s cannot be deleted", label)
	if len(p.Blocked) > 0 {
		parts := make([]string, len(p.Blocked))
		for i, b := range p.Blocked {
			parts[i] = fmt.Sprintf("%d %s of %s (by its %s)", b.Count, plural(b.Count, "record"), b.TableLabel, b.FieldLabel)
		}
		msg += ": " + joinAnd(parts) + " name it — remove or reassign them first"
	}
	for _, r := range p.Reasons {
		msg += "; " + r
	}
	return msg
}

// DroppedMembers are the dimensions and codes of the members the plan
// deletes with their records.
func (p *DeletePlan) DroppedMembers() []DroppedMember {
	var out []DroppedMember
	for _, d := range p.deletes {
		if d.code != "" {
			out = append(out, DroppedMember{DimID: d.form.KeepsDimensionID, Code: d.code, RecordID: d.recordID})
		}
	}
	return out
}

// DroppedMember is a kept member a delete drops: its dimension, code and
// the record it was.
type DroppedMember struct {
	DimID, Code, RecordID string
}

// DeletedRecords are the ids of every record the plan deletes, the
// record itself first.
func (p *DeletePlan) DeletedRecords() []string {
	out := make([]string, len(p.deletes))
	for i, d := range p.deletes {
		out[i] = d.recordID
	}
	return out
}

// ClearedRecords are the records whose field the plan empties, by table.
func (p *DeletePlan) ClearedRecords() []ClearedRecord {
	var out []ClearedRecord
	for _, c := range p.clears {
		for _, id := range c.recordIDs {
			out = append(out, ClearedRecord{Form: c.form, RecordID: id, Field: c.field})
		}
	}
	return out
}

// ClearedRecord is one record a delete empties a field of.
type ClearedRecord struct {
	Form     *crudapp.FormDef
	RecordID string
	Field    string
}

type plannedDelete struct {
	form     *crudapp.FormDef
	recordID string
	code     string // the member it is, in a table keeping a dimension
}

type plannedClear struct {
	form      *crudapp.FormDef
	field     string
	recordIDs []string
	// A field holding several members loses only code from its list.
	code     string
	multiple bool
}

// Referrer is a dimension field of a table naming a kept dimension.
type Referrer struct {
	Form  *crudapp.FormDef
	Field crudapp.FormField
}

// Before answers the records of the same request (PlanDeleteAmong) that
// name a record this plan deletes: under a "block" rule (named), which
// must be deleted before it, and under a "clear" rule (cleared), better
// deleted before it than emptied by it.
func (p *DeletePlan) Before() (named, cleared []string) { return p.before, p.beforeClear }

// PlanDelete works out what deleting rec, a record of form, does.
func (ps *Poster) PlanDelete(ctx context.Context, form *crudapp.FormDef, rec *crudapp.FormRecord) (*DeletePlan, error) {
	return ps.PlanDeleteAmong(ctx, form, rec, nil)
}

// PlanDeleteAmong is PlanDelete for a record deleted together with others
// in one request: going holds every record the request deletes, its
// records' cascades included. A record of going naming one this plan
// deletes neither blocks it nor is emptied by it; Before lists it, to be
// deleted first. Ticking every activity of a list was refused while
// activities named each other as predecessors (2026-12-12).
func (ps *Poster) PlanDeleteAmong(ctx context.Context, form *crudapp.FormDef, rec *crudapp.FormRecord, going map[string]bool) (*DeletePlan, error) {
	plan := &DeletePlan{Blocked: []DeleteRef{}, Cascade: []DeleteRef{}, Clear: []DeleteRef{}}
	type item struct {
		form *crudapp.FormDef
		id   string
		data map[string]any
	}
	queue := []item{{form, rec.ID, rec.Data}}
	deleting := map[string]bool{rec.ID: true}
	type hit struct {
		ref  Referrer
		ids  []string
		rule string
		code string // the member named
	}
	var hits []hit
	referrers := map[string][]Referrer{} // kept dimension id → its referring fields
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		code := it.form.MemberCode(it.data)
		plan.deletes = append(plan.deletes, plannedDelete{form: it.form, recordID: it.id, code: code})
		if code == "" {
			continue
		}
		dimID := it.form.KeepsDimensionID
		if err := ps.memberInModelUse(ctx, dimID, code, plan); err != nil {
			return nil, err
		}
		refs, ok := referrers[dimID]
		if !ok {
			var err error
			if refs, err = ps.Referrers(ctx, it.form); err != nil {
				return nil, err
			}
			referrers[dimID] = refs
		}
		for _, ref := range refs {
			ids, datas, err := recordsNaming(ctx, ps, ref, code)
			if err != nil {
				return nil, err
			}
			if len(ids) == 0 {
				continue
			}
			rule := ref.Field.DeleteRule()
			hits = append(hits, hit{ref: ref, ids: ids, rule: rule, code: code})
			if rule != crudapp.OnDeleteCascade {
				continue
			}
			for i, id := range ids {
				if !deleting[id] {
					deleting[id] = true
					queue = append(queue, item{ref.Form, id, datas[i]})
				}
			}
		}
	}
	// A record being deleted anyway neither blocks nor is cleared.
	add := func(list []DeleteRef, ref Referrer, ids []string) []DeleteRef {
		for i := range list {
			if list[i].TableID == ref.Form.ID && list[i].Field == ref.Field.Name {
				list[i].Count += len(ids)
				list[i].ids = append(list[i].ids, ids...)
				return list
			}
		}
		return append(list, DeleteRef{TableID: ref.Form.ID, TableLabel: firstNonEmpty(ref.Form.Label, ref.Form.Name),
			Field: ref.Field.Name, FieldLabel: firstNonEmpty(ref.Field.Label, ref.Field.Name), Count: len(ids),
			ids: append([]string(nil), ids...)})
	}
	named, cleared := map[string]bool{}, map[string]bool{}
	for _, h := range hits {
		var left []string
		for _, id := range h.ids {
			switch {
			case h.rule == crudapp.OnDeleteCascade:
				left = append(left, id)
			case deleting[id]:
			case going[id]:
				// Deleted by the same request: it goes first.
				if h.rule == crudapp.OnDeleteClear {
					if !cleared[id] {
						cleared[id] = true
						plan.beforeClear = append(plan.beforeClear, id)
					}
				} else if !named[id] {
					named[id] = true
					plan.before = append(plan.before, id)
				}
			default:
				left = append(left, id)
			}
		}
		if len(left) == 0 {
			continue
		}
		switch h.rule {
		case crudapp.OnDeleteCascade:
			plan.Cascade = add(plan.Cascade, h.ref, left)
		case crudapp.OnDeleteClear:
			plan.Clear = add(plan.Clear, h.ref, left)
			plan.clears = append(plan.clears, plannedClear{form: h.ref.Form, field: h.ref.Field.Name, recordIDs: left, code: h.code, multiple: h.ref.Field.Multiple})
		default:
			plan.Blocked = add(plan.Blocked, h.ref, left)
		}
	}
	return plan, nil
}

// memberInModelUse adds to plan's reasons a use of the member that is not
// a record: a formula or pick-list naming it.
func (ps *Poster) memberInModelUse(ctx context.Context, dimID, code string, plan *DeletePlan) error {
	var memberID string
	err := ps.db(ctx).QueryRow(ctx, `SELECT id::text FROM model.dimension_member WHERE dimension_id=$1::uuid AND code=$2`, dimID, code).Scan(&memberID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := metricformula.CheckMemberNotInUse(ctx, ps.db(ctx), dimID, memberID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		if metricformula.IsValidationError(err) {
			plan.Reasons = append(plan.Reasons, err.Error())
			return nil
		}
		return err
	}
	return nil
}

// referrersOf lists the dimension fields, of any table of form's model,
// naming the dimension form keeps.
func (ps *Poster) Referrers(ctx context.Context, form *crudapp.FormDef) ([]Referrer, error) {
	forms, err := crudapp.NewStore(ps.db(ctx)).ListForms(ctx, form.ModelID, "")
	if err != nil {
		return nil, err
	}
	var out []Referrer
	for _, f := range forms {
		for _, fd := range f.Fields {
			if fd.Type == "dimension" && fd.DimensionID == form.KeepsDimensionID {
				out = append(out, Referrer{Form: f, Field: fd})
			}
		}
	}
	return out, nil
}

// recordsNaming lists the records of ref's table whose field names code.
func recordsNaming(ctx context.Context, ps *Poster, ref Referrer, code string) ([]string, []map[string]any, error) {
	rows, err := ps.db(ctx).Query(ctx, `
		SELECT id::text, data FROM runtime.form_record
		WHERE form_id = $1::uuid AND (data->>$2::text = $3 OR jsonb_typeof(data->$2::text) = 'array' AND data->$2::text ? $3)
		ORDER BY created_at, id`, ref.Form.ID, ref.Field.Name, code)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids []string
	var datas []map[string]any
	for rows.Next() {
		var id string
		var d map[string]any
		if err := rows.Scan(&id, &d); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		datas = append(datas, d)
	}
	return ids, datas, rows.Err()
}

// ExecuteDelete carries out plan in one transaction: it empties the fields
// it clears, deletes every record it deletes and the members those were.
// The record itself is deleted only while it is in rootStatus
// (crudapp.ErrRecordChanged otherwise, and nothing is done). A blocked plan
// is refused.
func (ps *Poster) ExecuteDelete(ctx context.Context, plan *DeletePlan, rootStatus string, userID string) error {
	tx, err := ps.db(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if _, _, err := ExecuteDeleteTx(ctx, tx, plan, rootStatus, userID, nil); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ExecuteDeleteTx is ExecuteDelete on tx, as one of several deletes of a
// request run together (POST /api/records/delete, the AI Developer's
// delete_records): gone holds the records an earlier delete of tx took,
// which this one neither deletes nor clears again, and gains those it
// deletes (nil: none yet, nothing kept). It returns the records it deleted
// and how many it cleared a field of.
func ExecuteDeleteTx(ctx context.Context, tx pgx.Tx, plan *DeletePlan, rootStatus string, userID string, gone map[string]bool) (deleted []string, cleared int, err error) {
	if !plan.CanDelete() {
		return nil, 0, errors.New("the delete is blocked")
	}
	if gone == nil {
		gone = map[string]bool{}
	}
	for _, c := range plan.clears {
		for _, id := range c.recordIDs {
			if gone[id] {
				continue
			}
			var before map[string]any
			if err := tx.QueryRow(ctx, `SELECT data FROM runtime.form_record WHERE id = $1::uuid FOR UPDATE`, id).Scan(&before); err != nil {
				return nil, 0, fmt.Errorf("clear %s: %w", c.field, err)
			}
			after := map[string]any{}
			for k, v := range before {
				if k != c.field {
					after[k] = v
				}
			}
			sql, args := `UPDATE runtime.form_record SET data = data - $2::text, updated_at = now() WHERE id = $1::uuid`, []any{id, c.field}
			if c.multiple {
				// The member comes off the list; the others stay.
				kept := []any{}
				for _, x := range crudapp.FieldValues(crudapp.FormField{Multiple: true}, before[c.field]) {
					if x != c.code {
						kept = append(kept, x)
					}
				}
				if len(kept) > 0 {
					after[c.field] = kept
					sql = `UPDATE runtime.form_record SET data = jsonb_set(data, ARRAY[$2::text], $3::jsonb), updated_at = now() WHERE id = $1::uuid`
					args = append(args, kept)
				}
			}
			if _, err := tx.Exec(ctx, sql, args...); err != nil {
				return nil, 0, fmt.Errorf("clear %s: %w", c.field, err)
			}
			cleared++
			if slices.Contains(c.form.HistoryFields(), c.field) {
				if err := crudapp.LogFieldChanges(ctx, tx, c.form, id, before, after, userID); err != nil {
					return nil, 0, err
				}
			}
		}
	}
	var dropped []plannedDelete
	for i, d := range plan.deletes {
		if gone[d.recordID] {
			continue
		}
		if i == 0 {
			ct, err := tx.Exec(ctx,
				`DELETE FROM runtime.form_record WHERE id = $1::uuid AND status IS NOT DISTINCT FROM NULLIF($2,'')::runtime.record_status`,
				d.recordID, rootStatus)
			if err != nil {
				return nil, 0, err
			}
			if ct.RowsAffected() == 0 {
				return nil, 0, crudapp.ErrRecordChanged
			}
		} else if _, err := tx.Exec(ctx, `DELETE FROM runtime.form_record WHERE id = $1::uuid`, d.recordID); err != nil {
			return nil, 0, err
		}
		gone[d.recordID] = true
		deleted = append(deleted, d.recordID)
		dropped = append(dropped, d)
	}
	// The members last, once nothing deleted here names them. What they
	// held first (DroppedProperties).
	if err := plan.captureProperties(ctx, tx, dropped); err != nil {
		return nil, 0, err
	}
	for _, d := range dropped {
		if err := DropKeptMember(ctx, tx, d.form, d.code); err != nil {
			return nil, 0, err
		}
	}
	return deleted, cleared, nil
}

// captureProperties keeps, before they are deleted, what the dropped
// members' properties held (DroppedProperties).
func (p *DeletePlan) captureProperties(ctx context.Context, tx pgx.Tx, dropped []plannedDelete) error {
	var dims, codes []string
	for _, d := range dropped {
		if d.code != "" && d.form.KeepsDimensionID != "" {
			dims, codes = append(dims, d.form.KeepsDimensionID), append(codes, d.code)
		}
	}
	if len(dims) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT m.dimension_id::text, m.code, m.properties
		FROM model.dimension_member m
		JOIN unnest($1::text[], $2::text[]) AS g(dim, code) ON m.dimension_id::text = g.dim AND m.code = g.code`, dims, codes)
	if err != nil {
		return fmt.Errorf("read the properties of the members deleted: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var dim, code string
		var props map[string]any
		if err := rows.Scan(&dim, &code, &props); err != nil {
			return err
		}
		if p.droppedProps == nil {
			p.droppedProps = map[string]map[string]map[string]string{}
		}
		if p.droppedProps[dim] == nil {
			p.droppedProps[dim] = map[string]map[string]string{}
		}
		held := map[string]string{}
		for k, v := range props {
			if s, ok := v.(string); ok {
				held[k] = s
			}
		}
		p.droppedProps[dim][code] = held
	}
	return rows.Err()
}

// DroppedProperties are the text properties the members the plan deleted
// held (dimension ID → code → property → value), read just before they
// went: a recalculation after the delete maps a change through a grouping
// by them, a deleted activity to the project it was in (O002).
func (p *DeletePlan) DroppedProperties() map[string]map[string]map[string]string {
	return p.droppedProps
}

func plural(n int, noun string) string {
	if n == 1 {
		return noun
	}
	return noun + "s"
}

func joinAnd(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	out := ""
	for i, p := range parts {
		switch {
		case i == 0:
		case i == len(parts)-1:
			out += " and "
		default:
			out += ", "
		}
		out += p
	}
	return out
}
