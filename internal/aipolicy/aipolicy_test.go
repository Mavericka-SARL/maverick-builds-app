package aipolicy

import (
	"errors"
	"strings"
	"testing"
)

func TestPolicy(t *testing.T) {
	if !(Policy{Mode: On}).Allows("deepseek") || (Policy{Mode: Off}).Allows("openai") {
		t.Error("on allows all, off none")
	}
	only := Policy{Mode: Only, Providers: []string{"anthropic", "mistral"}}
	if !only.Allows("mistral") || only.Allows("openai") || only.Allows("") {
		t.Error("only allows what it names")
	}
	err := only.Refusal("openai")
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "only through Anthropic and Mistral, not OpenAI") {
		t.Errorf("refusal: %v", err)
	}
	if (Policy{Mode: Off}).Refusal("openai") == nil || only.Refusal("anthropic") != nil {
		t.Error("refusals")
	}
	for _, bad := range []Policy{{Mode: "maybe"}, {Mode: Only}, {Mode: Only, Providers: []string{"skynet"}}} {
		if _, err := bad.Check(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	p, err := Policy{Mode: Only, Providers: []string{"mistral", "openai", "mistral"}}.Check()
	if err != nil || strings.Join(p.Providers, ",") != "openai,mistral" {
		t.Errorf("check orders and dedupes: %v %v", p.Providers, err)
	}
	if p, _ := (Policy{Mode: Off, Providers: []string{"openai"}}).Check(); p.Providers != nil {
		t.Error("off keeps no providers")
	}
}
