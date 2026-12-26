package securitycheck

import "testing"

func TestDataAndAI(t *testing.T) {
	reach := []Item{{"OpenAI", "the workspace's key; 2 people through ChatGPT"}}
	want(t, DataAndAI(DataAI{Hosting: "Northwind Hosting, Germany", Mode: "on", Reach: reach}), Attention, "nobody has chosen", "Data is kept: Northwind Hosting, Germany", "OpenAI: the workspace's key")
	want(t, DataAndAI(DataAI{Mode: "on", Chosen: true, Reach: reach}), Passed, "only as its administrators allow")
	want(t, DataAndAI(DataAI{Mode: "only", Allowed: []string{"Anthropic", "Mistral"}, Chosen: true, Reach: reach}), Passed, "only through Anthropic and Mistral")
	want(t, DataAndAI(DataAI{Mode: "off", Chosen: true, Reach: reach}), Passed, "AI is off")
	want(t, DataAndAI(DataAI{Mode: "on"}), Passed, "No AI provider")
	if c := DataAndAI(DataAI{Mode: "on", Reach: reach}); c.Link != "ai-keys" {
		t.Errorf("leads to %q", c.Link)
	}
}

func TestOutbound(t *testing.T) {
	want(t, Outbound([]Destination{{"smtp.example.test", "e-mail"}, {"api.openai.com", "AI"}}, ""), Passed, "2 places", "smtp.example.test: e-mail")
	want(t, Outbound(nil, "with a database per workspace"), Passed, "no place outside", "Not listed here")
}
