package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestTextWidgetAlignmentIsSavedAndChecked: a text widget's text_align
// (left, center or right) is stored on add and on change and comes back with
// the dashboard; any other value is refused at save, where the console would
// otherwise draw it left-aligned without a word.
func TestTextWidgetAlignmentIsSavedAndChecked(t *testing.T) {
	f := setupRestrictedFixture(t)
	dash := f.dev_("POST", "/api/developer/dashboards", map[string]any{"name": "T", "revision_id": f.revID})
	widgets := "/api/developer/dashboards/" + dash + "/widgets"
	text := func(align any) map[string]any {
		return map[string]any{"widget_type": "text", "content": "Start here", "size_w": 400, "size_h": 60,
			"widget_props": map[string]any{"font_size": 20, "text_align": align}}
	}
	for _, bad := range []any{"middle", "Center", "", 2} {
		status, raw := f.req("POST", widgets, f.dev, text(bad))
		if status != http.StatusBadRequest || !strings.Contains(string(raw), "text_align is left, center or right") {
			t.Errorf("add with text_align %v: %d %s, want 400 naming the three values", bad, status, raw)
		}
	}
	w := f.dev_("POST", widgets, text("center"))
	stored := func() any {
		status, raw := f.req("GET", "/api/dashboards/"+dash, f.dev, nil)
		if status != http.StatusOK {
			t.Fatalf("read the dashboard: %d %s", status, raw)
		}
		var d struct {
			Widgets []struct {
				ID          string         `json:"id"`
				WidgetProps map[string]any `json:"widget_props"`
			} `json:"widgets"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("dashboard: %v", err)
		}
		for _, x := range d.Widgets {
			if x.ID == w {
				return x.WidgetProps["text_align"]
			}
		}
		t.Fatalf("widget %s not on the dashboard: %s", w, raw)
		return nil
	}
	if got := stored(); got != "center" {
		t.Errorf("text_align after add = %v, want center", got)
	}
	f.dev_("PATCH", widgets+"/"+w, map[string]any{"widget_props": map[string]any{"font_size": 20, "text_align": "right"}})
	if got := stored(); got != "right" {
		t.Errorf("text_align after change = %v, want right", got)
	}
	status, raw := f.req("PATCH", widgets+"/"+w, f.dev, map[string]any{"widget_props": map[string]any{"text_align": "justify"}})
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "text_align is left, center or right") {
		t.Errorf("change to justify: %d %s, want 400", status, raw)
	}
	if got := stored(); got != "right" {
		t.Errorf("text_align after a refused change = %v, want right", got)
	}
}
