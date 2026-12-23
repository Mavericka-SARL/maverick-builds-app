package modeledit

import (
	"encoding/json"
	"strings"
	"testing"
)

// A text widget's alignment is left, center or right; null clears it, and a
// widget without it is not affected.
func TestTextAlignIsChecked(t *testing.T) {
	for _, ok := range []string{`{"text_align":"left"}`, `{"text_align":"center"}`, `{"text_align":"right"}`, `{"text_align":null}`, `{"font_size":14}`} {
		if err := CheckWidgetPropKeys(json.RawMessage(ok), nil); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{`{"text_align":"middle"}`, `{"text_align":"Center"}`, `{"text_align":""}`, `{"text_align":2}`} {
		if err := CheckWidgetPropKeys(json.RawMessage(bad), nil); err == nil || !strings.Contains(err.Error(), "text_align is left, center or right") {
			t.Errorf("%s: err = %v, want the three values named", bad, err)
		}
	}
}
