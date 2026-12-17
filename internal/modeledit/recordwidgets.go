package modeledit

// The settings of the dashboard widgets that show a table's records: the
// records widget ("form") and the board ("board"). Both may keep fixed
// filters, which the viewer cannot remove ("record_filters", the records
// query's filters, relative dates included: "overdue tasks" is
// [{"field":"due","op":"before_today"},{"field":"state","op":"ne","value":"Done"}]).
// A records widget may also choose its columns and order ("record_columns",
// "record_sort"). A board lays the records out as cards in columns
// ("board"): the columns are the members of a dimension field — any
// dimension — or the choices of a select field, in their order.
//
// Widgets on one dashboard follow one another through the dashboard's
// selection, one member per dimension (the selector bar's, a synced grid's):
// a records widget over a table that keeps a dimension may select its
// clicked record's member ("record_selects"), and a records widget or board
// may show only the records whose dimension fields hold the selected members
// ("record_follows": field names) — a journal clicked above, its lines below.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/crudapp"
)

// BoardSettings are a board widget's "board" props.
type BoardSettings struct {
	// ColumnField is the dimension or select field whose members or choices
	// are the board's columns; moving a card sets it.
	ColumnField string `json:"column_field"`
	// TitleField titles each card (the table's first text field when "").
	TitleField string `json:"title_field,omitempty"`
	// CardFields are the fields each card shows under its title.
	CardFields []string `json:"card_fields,omitempty"`
	// SumField is a number field totalled per column ("" counts only).
	SumField string `json:"sum_field,omitempty"`
	// ColorProperty is the column dimension's member property naming each
	// column's colour (a CSS colour: #2f80ed, teal).
	ColorProperty string `json:"color_property,omitempty"`
	// HideEmpty leaves out the columns no card is in.
	HideEmpty bool `json:"hide_empty,omitempty"`
	// CardColor is each card's background (a CSS colour); "" keeps the
	// theme's. The card's text takes a colour readable on it.
	CardColor string `json:"card_color,omitempty"`
	// ColumnBackground is each column's background (a CSS colour); "" keeps
	// the theme's.
	ColumnBackground string `json:"column_background,omitempty"`
	// ColumnWidth is every column's width in pixels, so of its cards
	// (BoardColumnWidthMin to BoardColumnWidthMax); 0 lets the columns share
	// the widget's width, 170 to 360 px each.
	ColumnWidth int `json:"column_width,omitempty"`
}

// The widths a board's columns may be set to (BoardSettings.ColumnWidth).
const (
	BoardColumnWidthMin = 160
	BoardColumnWidthMax = 640
)

// cssColorRE is a colour a board takes: #rgb, #rrggbb or #rrggbbaa, an
// rgb()/rgba()/hsl()/hsla() of numbers, or a colour name — nothing else
// reaches a style.
var cssColorRE = regexp.MustCompile(`^(#[0-9a-fA-F]{3}|#[0-9a-fA-F]{6}|#[0-9a-fA-F]{8}|(rgb|rgba|hsl|hsla)\(\s*[0-9.%]+(\s*,\s*|\s+)[0-9.%]+(\s*,\s*|\s+)[0-9.%]+((\s*[,/]\s*)[0-9.%]+)?\s*\)|[a-zA-Z]{3,30})$`)

// checkBoardLook checks a board's colours and column width.
func checkBoardLook(b *BoardSettings) error {
	for _, c := range []struct{ name, value string }{{"card_color", b.CardColor}, {"column_background", b.ColumnBackground}} {
		if c.value != "" && !cssColorRE.MatchString(strings.TrimSpace(c.value)) {
			return fmt.Errorf("board.%s %q is not a colour: use #rrggbb (#2f80ed), rgb(47, 128, 237) or a colour name (teal)", c.name, c.value)
		}
	}
	if b.ColumnWidth != 0 && (b.ColumnWidth < BoardColumnWidthMin || b.ColumnWidth > BoardColumnWidthMax) {
		return fmt.Errorf("board.column_width %d is out of range: %d to %d pixels, or 0 to share the widget's width", b.ColumnWidth, BoardColumnWidthMin, BoardColumnWidthMax)
	}
	return nil
}

// RecordSort is a records widget's fixed order.
type RecordSort struct {
	Field string `json:"field"`
	Desc  bool   `json:"desc,omitempty"`
}

// CheckRecordWidgetProps checks the record settings in props of a widget of
// widgetType ("form", "board" or "gantt") over the table formID: the fields they
// name are the table's, of the kind each setting needs, and the filters are
// filters the records query answers. Other widget types pass.
func CheckRecordWidgetProps(ctx context.Context, db DB, widgetType, formID string, props json.RawMessage) error {
	if widgetType != "form" && widgetType != "board" && widgetType != "gantt" {
		return nil
	}
	if len(props) == 0 || string(props) == "null" {
		if widgetType == "board" {
			return fmt.Errorf(`a board needs widget_props.board.column_field: the dimension or select field whose members are its columns`)
		}
		if widgetType == "gantt" {
			return fmt.Errorf(`a Gantt widget needs widget_props.gantt.start_field: the date field each record's bar starts on`)
		}
		return nil
	}
	var p struct {
		Board   *BoardSettings   `json:"board"`
		Gantt   *GanttSettings   `json:"gantt"`
		Filters []crudapp.Filter `json:"record_filters"`
		Columns []string         `json:"record_columns"`
		Sort    *RecordSort      `json:"record_sort"`
		Selects bool             `json:"record_selects"`
		Follows []string         `json:"record_follows"`
	}
	if err := json.Unmarshal(props, &p); err != nil {
		return fmt.Errorf("widget_props: %w", err)
	}
	form, err := crudapp.NewStoreOn(db).GetForm(ctx, formID)
	if err != nil {
		return fmt.Errorf("the widget's table: %w", err)
	}
	if len(p.Filters) > 0 {
		if err := crudapp.CheckFilters(form, p.Filters); err != nil {
			return fmt.Errorf("record_filters: %w", err)
		}
	}
	for _, c := range p.Columns {
		if !form.HasColumn(c) {
			return fmt.Errorf("record_columns names %q, which is not a field of %s (its fields: %s)", c, form.Label, fieldNames(form))
		}
	}
	if p.Sort != nil && !form.HasColumn(p.Sort.Field) {
		return fmt.Errorf("record_sort names %q, which is not a field of %s", p.Sort.Field, form.Label)
	}
	if p.Sort != nil {
		if f := form.Field(p.Sort.Field); f != nil && f.Multiple {
			return fmt.Errorf("record_sort names %q, which holds several members and has no order", p.Sort.Field)
		}
	}
	seen := map[string]bool{}
	for _, name := range p.Follows {
		f := form.Field(name)
		if f == nil || f.Type != "dimension" || f.DimensionID == "" {
			return fmt.Errorf("record_follows names %q, which is not a dimension field of %s (its dimension fields: %s)", name, form.Label, dimensionFieldNames(form))
		}
		if seen[f.DimensionID] {
			return fmt.Errorf("record_follows names two fields of the same dimension (%q): the dashboard selects one member of it", name)
		}
		seen[f.DimensionID] = true
	}
	if widgetType == "gantt" {
		if p.Selects {
			return fmt.Errorf("record_selects belongs to a records widget, not a Gantt widget")
		}
		return checkGantt(form, p.Gantt)
	}
	if p.Selects {
		if widgetType != "form" {
			return fmt.Errorf("record_selects belongs to a records widget, not a board: a card clicked opens its record")
		}
		if !form.KeepsDimension() {
			return fmt.Errorf("record_selects needs a table whose records are a dimension's members (one that keeps a dimension); %s keeps none", form.Label)
		}
	}
	if widgetType == "form" {
		if p.Board != nil {
			return fmt.Errorf(`"board" settings belong to a board widget, not a records widget`)
		}
		return nil
	}
	if p.Board == nil || p.Board.ColumnField == "" {
		return fmt.Errorf(`a board needs widget_props.board.column_field: the dimension or select field whose members are its columns`)
	}
	b := p.Board
	col := form.Field(b.ColumnField)
	if col == nil || (col.Type != "dimension" && col.Type != "select") || (col.Type == "dimension" && col.DimensionID == "") {
		return fmt.Errorf("board.column_field %q is not a dimension or select field of %s (its fields: %s)", b.ColumnField, form.Label, fieldNames(form))
	}
	if col.Multiple {
		return fmt.Errorf("board.column_field %q holds several members: a card stands in one column — choose a field holding one", b.ColumnField)
	}
	if b.TitleField != "" && form.Field(b.TitleField) == nil {
		return fmt.Errorf("board.title_field %q is not a field of %s", b.TitleField, form.Label)
	}
	for _, c := range b.CardFields {
		if !form.HasColumn(c) {
			return fmt.Errorf("board.card_fields names %q, which is not a field of %s (its fields: %s)", c, form.Label, fieldNames(form))
		}
	}
	if b.SumField != "" {
		if f := form.Field(b.SumField); f == nil || f.Type != "number" {
			return fmt.Errorf("board.sum_field %q is not a number field of %s", b.SumField, form.Label)
		}
	}
	if err := checkBoardLook(b); err != nil {
		return err
	}
	if b.ColorProperty != "" {
		if col.Type != "dimension" {
			return fmt.Errorf("board.color_property reads a member property: the column field must be a dimension field")
		}
		var ok bool
		if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.dimension_property WHERE dimension_id = $1::uuid AND name = $2)`,
			col.DimensionID, b.ColorProperty).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("board.color_property %q is not a property of the column field's dimension", b.ColorProperty)
		}
	}
	return nil
}

// dimensionFieldNames lists f's dimension fields, for an error naming one
// that is not.
func dimensionFieldNames(f *crudapp.FormDef) string {
	var names []string
	for _, x := range f.Fields {
		if x.Type == "dimension" && x.DimensionID != "" {
			names = append(names, x.Name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func fieldNames(f *crudapp.FormDef) string {
	names := make([]string, 0, len(f.Fields))
	for _, fd := range f.Fields {
		names = append(names, fd.Name)
	}
	return strings.Join(names, ", ")
}

// GanttSettings are a Gantt widget's "gantt" props (web GanttPanel.tsx).
type GanttSettings struct {
	StartField         string `json:"start_field"`
	EndField           string `json:"end_field,omitempty"`
	LabelField         string `json:"label_field,omitempty"`
	BaselineStartField string `json:"baseline_start_field,omitempty"`
	BaselineEndField   string `json:"baseline_end_field,omitempty"`
	GroupField         string `json:"group_field,omitempty"`
	ColorField         string `json:"color_field,omitempty"`
	ProgressField      string `json:"progress_field,omitempty"`
	PredecessorField   string `json:"predecessor_field,omitempty"`
	// DragDates lets people move a bar, or stretch either end, to change the
	// start and end dates of the records they may edit (owner 2026-11-28).
	// Saved as an edit in the record: PUT /api/records/{id} checks it.
	DragDates bool `json:"drag_dates,omitempty"`
}

// checkGantt refuses settings naming no start date, or fields the table
// does not have or of the wrong kind: a misnamed field draws nothing.
func checkGantt(form *crudapp.FormDef, g *GanttSettings) error {
	if g == nil || g.StartField == "" {
		return fmt.Errorf(`a Gantt widget needs widget_props.gantt.start_field: the date field each record's bar starts on`)
	}
	date := func(setting, name string) error {
		if name == "" {
			return nil
		}
		if f := form.Field(name); f == nil || f.Type != "date" {
			return fmt.Errorf("gantt.%s %q is not a date field of %s (its fields: %s)", setting, name, form.Label, fieldNames(form))
		}
		return nil
	}
	for _, c := range []struct{ setting, name string }{{"start_field", g.StartField}, {"end_field", g.EndField},
		{"baseline_start_field", g.BaselineStartField}, {"baseline_end_field", g.BaselineEndField}} {
		if err := date(c.setting, c.name); err != nil {
			return err
		}
	}
	for _, c := range []struct{ setting, name string }{{"label_field", g.LabelField}, {"group_field", g.GroupField},
		{"predecessor_field", g.PredecessorField}} {
		if c.name != "" && form.Field(c.name) == nil {
			return fmt.Errorf("gantt.%s %q is not a field of %s (its fields: %s)", c.setting, c.name, form.Label, fieldNames(form))
		}
	}
	if g.ColorField != "" && g.ColorField != "status" && form.Field(g.ColorField) == nil {
		return fmt.Errorf("gantt.color_field %q is not a field of %s (its fields: %s)", g.ColorField, form.Label, fieldNames(form))
	}
	if g.ProgressField != "" {
		if f := form.Field(g.ProgressField); f == nil || (f.Type != "number" && f.Type != "metric") {
			return fmt.Errorf("gantt.progress_field %q is not a number field of %s", g.ProgressField, form.Label)
		}
	}
	return nil
}
