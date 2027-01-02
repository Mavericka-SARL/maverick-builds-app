package advisor

import (
	"strings"
	"testing"
	"time"
)

func turnFor(kind, person, model string, now time.Time) *TurnContext {
	tc := &TurnContext{Kind: kind, Now: now, Knowledge: "Grids: Demand (id g1)."}
	tc.Person.Name = person
	tc.Person.Roles = []string{"Demand Planner"}
	tc.Model.Name = model
	tc.Question = "How many units?"
	return tc
}

// The provider reuses a prompt, at a fraction of the price, only as far as it
// matches an earlier one from its first word: the fixed instructions must come
// first, the same for everyone, and the person, the model and the date after
// them (2027-01-01: the name and the minute in the first line made every
// question's first call full price).
func TestSystemPromptStartsTheSameForEveryone(t *testing.T) {
	for _, kind := range []string{"chat_turn", "investigation"} {
		a := SystemPrompt(turnFor(kind, "Anna Becker", "Demand & Promotion", time.Date(2027, 1, 1, 9, 3, 0, 0, time.UTC)))
		b := SystemPrompt(turnFor(kind, "Félix Martin", "Capacity", time.Date(2027, 1, 2, 17, 44, 0, 0, time.UTC)))
		n := 0
		for n < len(a) && n < len(b) && a[n] == b[n] {
			n++
		}
		if fixed := strings.Index(a, "\nThe planning model: "); fixed < 0 || n < fixed {
			t.Errorf("%s: the prompts differ at character %d, before the end of the fixed instructions (%d): %q", kind, n, fixed, a[max(0, n-40):min(len(a), n+40)])
		}
		for _, p := range []string{a, b} {
			if strings.Contains(p, "%!") {
				i := strings.Index(p, "%!")
				t.Errorf("%s: a stray verb in the instructions: %q", kind, p[max(0, i-40):min(len(p), i+20)])
			}
			if strings.Contains(p, "2027") || strings.Contains(p, "17:44") {
				t.Errorf("%s: the date belongs with the question, not the instructions", kind)
			}
		}
		if !strings.Contains(a, `The planning model: "Demand & Promotion". You work for Anna Becker (Demand Planner).`) {
			t.Errorf("%s: the person and model are missing after the instructions", kind)
		}
	}
	q := question(turnFor("chat_turn", "Anna Becker", "M", time.Date(2027, 1, 1, 9, 3, 0, 0, time.UTC)))
	if !strings.HasSuffix(q, "(Today is Friday 1 January 2027, 09:03 UTC.)") {
		t.Errorf("the question should carry the date: %q", q)
	}
}
