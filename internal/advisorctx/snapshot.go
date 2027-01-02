// Package advisorctx is what the AI Advisor reads of a model (stage 6 of
// docs/ADVISOR_FORECASTING_PLAN.md, CTX-01, D27): its structure in the live
// revision, read when the Advisor works (native metadata, never a copy to
// review), with its description and its roles' descriptions, which people
// write.
package advisorctx

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is the database the context is read from and kept in: a pool or a
// transaction.
type DB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Item is one thing the context names, with a key that stays the same while
// the thing does (a metric's or dimension's lineage, another's name).
type Item struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	Text string `json:"text"`
}

// Snapshot is the model as the context describes it now.
type Snapshot struct {
	ModelID    string
	ModelName  string
	RevisionID string
	Items      []Item
}

// ErrNoLiveRevision: the model has no live revision to describe.
var ErrNoLiveRevision = errors.New("the model has no live revision")

// Kinds, in the order the context writes them.
var kindOrder = []string{"description", "grid", "metric", "dimension", "dashboard", "workflow", "table", "role"}

var kindTitle = map[string]string{
	"grid": "Grids", "metric": "Metrics", "dimension": "Dimensions", "dashboard": "Dashboards",
	"workflow": "Workflows", "table": "Records tables", "role": "Business roles",
}

// Limits on what one item says, so a model of thousands of members or long
// dashboard texts gives a context of bounded size.
const (
	maxMembersListed = 20
	maxItemText      = 1500
)

// Read describes the model's live revision: its grids, metrics (units,
// formats, formulas, totals), dimensions (their top members, every member of
// a small one), dashboards (the grids they show and their text), workflows,
// records tables, the model's description and its workspace's business
// roles with theirs (an application of the whole tenant: its workspaces').
func Read(ctx context.Context, db DB, modelID string) (Snapshot, error) {
	var s Snapshot
	s.ModelID = modelID
	var description, workspaceID, customerID string
	if err := db.QueryRow(ctx, `
		SELECT m.name, COALESCE(m.active_revision_id::text, ''), m.description, COALESCE(a.workspace_id::text, ''), a.customer_id::text
		FROM core.model m JOIN core.application a ON a.id = m.application_id
		WHERE m.id = $1::uuid`, modelID).Scan(&s.ModelName, &s.RevisionID, &description, &workspaceID, &customerID); err != nil {
		return s, err
	}
	if s.RevisionID == "" {
		return s, ErrNoLiveRevision
	}
	if strings.TrimSpace(description) != "" {
		s.Items = append(s.Items, Item{Key: "model", Kind: "description", Name: s.ModelName, Text: clip(description)})
	}
	rev := s.RevisionID
	read := func(kind string, q string, args []any, row func(pgx.Rows) (Item, error)) error {
		rows, err := db.Query(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("read %s: %w", kind, err)
		}
		defer rows.Close()
		for rows.Next() {
			it, err := row(rows)
			if err != nil {
				return fmt.Errorf("read %s: %w", kind, err)
			}
			it.Kind = kind
			it.Text = clip(it.Text)
			s.Items = append(s.Items, it)
		}
		return rows.Err()
	}

	// Grids: their dimensions and metrics, by the names people see.
	if err := read("grid", `
		SELECT g.name,
		       COALESCE((SELECT string_agg(COALESCE(NULLIF(d.label, ''), d.name), ' × ' ORDER BY d.dimension_type = 'time', d.name)
		                 FROM model.grid_dimension gd JOIN model.dimension_def d ON d.id = gd.dimension_id WHERE gd.grid_id = g.id), ''),
		       COALESCE((SELECT string_agg(COALESCE(NULLIF(md.label, ''), md.name), ', ' ORDER BY gm.sort_order, md.name)
		                 FROM model.grid_metric gm JOIN model.metric_def md ON md.id = gm.metric_id WHERE gm.grid_id = g.id), '')
		FROM model.grid_def g
		WHERE g.model_id = $1::uuid AND (g.revision_id = $2::uuid OR g.revision_id IS NULL)
		ORDER BY g.name`, []any{modelID, rev}, func(r pgx.Rows) (Item, error) {
		var name, dims, metrics string
		err := r.Scan(&name, &dims, &metrics)
		text := "by " + orNone(dims)
		if metrics != "" {
			text += "; metrics: " + metrics
		}
		return Item{Key: "grid:" + name, Name: name, Text: text}, err
	}); err != nil {
		return s, err
	}

	// Metrics: input or calculated (with its formula), its format and how
	// it totals.
	if err := read("metric", `
		SELECT md.lineage_id::text, md.name, COALESCE(md.label, ''), md.is_input, COALESCE(md.formula, ''),
		       COALESCE(md.format, 'number'), COALESCE(md.format_currency, ''), COALESCE(md.agg_rule, ''),
		       COALESCE((SELECT string_agg(g.name, ', ' ORDER BY g.name) FROM model.grid_metric gm
		                 JOIN model.grid_def g ON g.id = gm.grid_id WHERE gm.metric_id = md.id), '')
		FROM model.metric_def md
		WHERE md.model_id = $1::uuid AND (md.revision_id = $2::uuid OR md.revision_id IS NULL)
		ORDER BY md.name`, []any{modelID, rev}, func(r pgx.Rows) (Item, error) {
		var lineage, name, label, formula, format, currency, agg, grids string
		var input bool
		err := r.Scan(&lineage, &name, &label, &input, &formula, &format, &currency, &agg, &grids)
		parts := []string{}
		if input {
			parts = append(parts, "entered (an input)")
		} else if formula != "" {
			parts = append(parts, "calculated: "+strings.TrimPrefix(formula, "="))
		} else {
			parts = append(parts, "calculated")
		}
		switch format {
		case "currency":
			parts = append(parts, "a currency"+map[bool]string{true: " (" + currency + ")", false: ""}[currency != ""])
		case "percentage":
			parts = append(parts, "a percentage")
		case "number", "":
		default:
			parts = append(parts, format)
		}
		if agg != "" {
			parts = append(parts, "totals by "+agg)
		}
		if grids != "" {
			parts = append(parts, "on "+grids)
		}
		shown := name
		if label != "" && label != name {
			shown = label + " (" + name + ")"
		}
		return Item{Key: "metric:" + lineage, Name: shown, Text: strings.Join(parts, "; ")}, err
	}); err != nil {
		return s, err
	}

	// Dimensions: every member of a small one, the top ones of a large one.
	if err := read("dimension", `
		SELECT d.lineage_id::text, d.name, COALESCE(d.label, ''), COALESCE(d.dimension_type, 'standard'),
		       (SELECT count(*) FROM model.dimension_member m WHERE m.dimension_id = d.id),
		       COALESCE((SELECT string_agg(x.label, ', ' ORDER BY x.sort_order, x.code) FROM (
		           SELECT m.label, m.sort_order, m.code FROM model.dimension_member m
		           WHERE m.dimension_id = d.id
		             AND ((SELECT count(*) FROM model.dimension_member c WHERE c.dimension_id = d.id) <= $3
		                  OR m.parent_member_id IS NULL
		                  -- Under a single top member ("All products"), its children too.
		                  OR m.parent_member_id = (SELECT r.id FROM model.dimension_member r WHERE r.dimension_id = d.id AND r.parent_member_id IS NULL
		                                           AND (SELECT count(*) FROM model.dimension_member r2 WHERE r2.dimension_id = d.id AND r2.parent_member_id IS NULL) = 1))
		           ORDER BY m.sort_order, m.code LIMIT $3) x), '')
		FROM model.dimension_def d
		WHERE d.model_id = $1::uuid AND (d.revision_id = $2::uuid OR d.revision_id IS NULL)
		ORDER BY d.name`, []any{modelID, rev, maxMembersListed}, func(r pgx.Rows) (Item, error) {
		var lineage, name, label, typ, members string
		var count int
		err := r.Scan(&lineage, &name, &label, &typ, &count, &members)
		text := ""
		switch {
		case typ == "time":
			text = "time periods"
			if count > 0 {
				text += " (" + firstLast(members) + ")"
			}
		case count == 0:
			text = "no members yet"
		case count <= maxMembersListed:
			text = "members: " + members
		default:
			// The members at the top of a large dimension; how many there are
			// changes with every new one, which is not a change of meaning.
			text = "many members; at the top: " + members
		}
		shown := name
		if label != "" && label != name {
			shown = label
		}
		return Item{Key: "dimension:" + lineage, Name: shown, Text: text}, err
	}); err != nil {
		return s, err
	}

	// Dashboards: the grids they show and the text written on them.
	if err := read("dashboard", `
		SELECT d.name,
		       COALESCE((SELECT string_agg(DISTINCT g.name, ', ') FROM model.dashboard_widget w
		                 JOIN model.grid_def g ON g.id::text = w.ref_id WHERE w.dashboard_id = d.id), ''),
		       COALESCE((SELECT string_agg(btrim(w.content), E'\n' ORDER BY w.sort_order) FROM model.dashboard_widget w
		                 WHERE w.dashboard_id = d.id AND w.widget_type = 'text' AND btrim(COALESCE(w.content, '')) <> ''), '')
		FROM model.dashboard_def d
		WHERE d.model_id = $1::uuid AND (d.revision_id = $2::uuid OR d.revision_id IS NULL)
		ORDER BY d.name`, []any{modelID, rev}, func(r pgx.Rows) (Item, error) {
		var name, grids, text string
		err := r.Scan(&name, &grids, &text)
		parts := []string{}
		if grids != "" {
			parts = append(parts, "shows "+grids)
		}
		if text != "" {
			parts = append(parts, "its text: "+strings.Join(strings.Fields(text), " "))
		}
		return Item{Key: "dashboard:" + name, Name: name, Text: strings.Join(parts, "; ")}, err
	}); err != nil {
		return s, err
	}

	// Workflows of the model's application: what starts them and their steps.
	if err := read("workflow", `
		SELECT wd.name, wd.trigger_event,
		       COALESCE((SELECT string_agg(COALESCE(NULLIF(st->>'name', ''), st->>'type', ''), ' → ' ORDER BY o)
		                 FROM jsonb_array_elements(wd.steps) WITH ORDINALITY AS e(st, o)), '')
		FROM workflow.workflow_def wd JOIN core.model m ON m.application_id = wd.application_id
		WHERE m.id = $1::uuid AND (wd.revision_id = $2::uuid OR wd.revision_id IS NULL)
		ORDER BY wd.name`, []any{modelID, rev}, func(r pgx.Rows) (Item, error) {
		var name, trigger, steps string
		err := r.Scan(&name, &trigger, &steps)
		text := "starts on " + orNone(trigger)
		if steps != "" {
			text += "; steps: " + steps
		}
		return Item{Key: "workflow:" + name, Name: name, Text: text}, err
	}); err != nil {
		return s, err
	}

	// Records tables: their fields.
	if err := read("table", `
		SELECT f.name, f.label,
		       COALESCE((SELECT string_agg(COALESCE(NULLIF(fl->>'label', ''), fl->>'name', '') || ' (' || COALESCE(fl->>'type', 'text') || ')', ', ' ORDER BY o)
		                 FROM jsonb_array_elements(f.fields) WITH ORDINALITY AS e(fl, o)), '')
		FROM model.form_def f
		WHERE f.model_id = $1::uuid AND (f.revision_id = $2::uuid OR f.revision_id IS NULL)
		ORDER BY f.name`, []any{modelID, rev}, func(r pgx.Rows) (Item, error) {
		var name, label, fields string
		err := r.Scan(&name, &label, &fields)
		shown := name
		if label != "" {
			shown = label
		}
		return Item{Key: "table:" + name, Name: shown, Text: "fields: " + orNone(fields)}, err
	}); err != nil {
		return s, err
	}

	// The workspace's business roles and what their business admins wrote of
	// them (ROL-01); a description guides the Advisor and grants nothing.
	if err := read("role", `
		SELECT br.id::text, br.name, br.description FROM identity.business_role br
		WHERE br.workspace_id = NULLIF($1, '')::uuid
		   OR ($1 = '' AND br.workspace_id IN (SELECT id FROM core.workspace WHERE customer_id = $2::uuid))
		ORDER BY br.name`, []any{workspaceID, customerID}, func(r pgx.Rows) (Item, error) {
		var id, name, desc string
		err := r.Scan(&id, &name, &desc)
		return Item{Key: "role:" + id, Name: name, Text: orText(desc, "no description yet")}, err
	}); err != nil {
		return s, err
	}
	sortItems(s.Items)
	return s, nil
}

// Write is the context as the Advisor reads it, written from the items.
func Write(modelName string, items []Item) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Model: %s\n", modelName)
	byKind := map[string][]Item{}
	for _, it := range items {
		byKind[it.Kind] = append(byKind[it.Kind], it)
	}
	for _, d := range byKind["description"] {
		b.WriteString("\n" + strings.TrimSpace(d.Text) + "\n")
	}
	for _, k := range kindOrder[1:] {
		list := byKind[k]
		if len(list) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s\n", kindTitle[k])
		for _, it := range list {
			if it.Text == "" {
				fmt.Fprintf(&b, "- %s\n", it.Name)
				continue
			}
			fmt.Fprintf(&b, "- %s: %s\n", it.Name, it.Text)
		}
	}
	return b.String()
}

func sortItems(items []Item) {
	rank := map[string]int{}
	for i, k := range kindOrder {
		rank[k] = i
	}
	sort.SliceStable(items, func(i, j int) bool {
		if rank[items[i].Kind] != rank[items[j].Kind] {
			return rank[items[i].Kind] < rank[items[j].Kind]
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
}

func clip(t string) string {
	t = strings.TrimSpace(t)
	if utf8.RuneCountInString(t) <= maxItemText {
		return t
	}
	r := []rune(t)
	return string(r[:maxItemText]) + "…"
}

func orNone(t string) string { return orText(t, "none") }

func orText(t, none string) string {
	if strings.TrimSpace(t) == "" {
		return none
	}
	return strings.TrimSpace(t)
}

// firstLast is "2023-01 to 2027-12" from a list of a time dimension's top members.
func firstLast(list string) string {
	parts := strings.Split(list, ", ")
	if len(parts) <= 2 {
		return list
	}
	return parts[0] + " to " + parts[len(parts)-1]
}
