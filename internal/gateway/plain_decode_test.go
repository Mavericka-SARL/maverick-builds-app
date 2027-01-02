package gateway

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPlainDecodeError: a body the decoder cannot read is answered in words,
// never in the decoder's ("json: cannot unmarshal … Go struct field").
func TestPlainDecodeError(t *testing.T) {
	type run struct {
		LimitValues map[string]float64 `json:"limit_values"`
		Horizon     int                `json:"horizon"`
		Methods     []string           `json:"methods"`
		Save        bool               `json:"save"`
	}
	for _, c := range []struct{ body, want string }{
		{`{"limit_values":{"0":"lots"}}`, `"limit_values" must be a number, not text`},
		{`{"horizon":"six"}`, `"horizon" must be a whole number, not text`},
		{`{"horizon":2.5}`, `"horizon" must be a whole number, not a number`},
		{`{"methods":"auto_ets"}`, `"methods" must be a list, not text`},
		{`{"save":"yes"}`, `"save" must be true or false, not text`},
		{`{"horizon":6,}`, `it is not valid JSON`},
		{`{"horizon":6`, `it ends too soon`},
		{``, `it is empty`},
	} {
		var v run
		err := json.NewDecoder(strings.NewReader(c.body)).Decode(&v)
		rec := httptest.NewRecorder()
		jsonErr(rec, fmt.Errorf("invalid body: %w", err), 400)
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != 400 || !strings.Contains(got["error"], c.want) {
			t.Errorf("%s: %d %q, want it to say %q", c.body, rec.Code, got["error"], c.want)
		}
		for _, inner := range []string{"json:", "Go struct", "unmarshal", "EOF"} {
			if strings.Contains(got["error"], inner) {
				t.Errorf("%s: %q shows the decoder's %q", c.body, got["error"], inner)
			}
		}
	}
	// Any other error keeps its own words.
	rec := httptest.NewRecorder()
	jsonErr(rec, fmt.Errorf("horizon must be 1 to 24 months"), 400)
	if !strings.Contains(rec.Body.String(), "horizon must be 1 to 24 months") {
		t.Errorf("an ordinary refusal changed: %s", rec.Body.String())
	}
}
