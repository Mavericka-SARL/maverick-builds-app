package securitycheck

import (
	"fmt"
	"strings"
)

// DataAI is where a workspace's data is kept, and which AI providers can
// receive it.
type DataAI struct {
	// Hosting is where the installation keeps data, as its operator states
	// it (LEGAL_HOSTING); "" when unsaid.
	Hosting string
	// Mode is the workspace's AI switch: "on", "off" or "only", with
	// Allowed naming the providers of "only". Chosen: its administrators set
	// it, rather than leaving what every workspace starts with.
	Mode    string
	Allowed []string
	Chosen  bool
	// Reach is each provider that can receive the workspace's data, and
	// through whose key or connection.
	Reach []Item
}

// DataAndAI says where the workspace's data is and which AI providers it can
// reach, and asks the administrators to choose the latter deliberately.
func DataAndAI(d DataAI) Check {
	c := Check{Key: "data_ai", Title: "Where the data goes: hosting and AI", Risk: Medium, Link: "ai-keys"}
	var items []Item
	if d.Hosting != "" {
		items = append(items, Item{"Data is kept", d.Hosting})
	}
	switch d.Mode {
	case "off":
		items = append(items, Item{"AI", "off: no data of this workspace goes to an AI provider"})
		c.list(items)
		c.Status, c.Found = Passed, "AI is off for this workspace: its data goes to no AI provider."
		return c
	case "only":
		items = append(items, Item{"AI", "only through " + strings.Join(d.Allowed, " and ")})
	default:
		items = append(items, Item{"AI", "on, for every provider people set up"})
	}
	items = append(items, d.Reach...)
	c.list(items)
	switch {
	case len(d.Reach) == 0:
		c.Status, c.Found = Passed, "No AI provider can receive this workspace's data yet."
	case !d.Chosen:
		c.Status = Attention
		c.Found = fmt.Sprintf("%s can receive this workspace's data, and nobody has chosen which providers may.", plural(len(d.Reach), "AI provider", "AI providers"))
		c.Fix = "Choose on the AI keys page: AI on for every provider, only for the providers you trust, or off. The assistant and the chat connector are held to it."
	default:
		c.Status = Passed
		c.Found = "AI providers receive this workspace's data only as its administrators allow."
	}
	return c
}

// Destination is a place outside the installation that it sends data to.
type Destination struct {
	Host, What string
}

// Outbound lists every place outside the installation that it sends data to,
// so an operator knows what to list in their records of processing.
func Outbound(dests []Destination, partial string) Check {
	c := Check{Key: "outbound", Title: "Where the installation sends data", Risk: Low, Doc: "SELF_HOSTING.md#security-checklist"}
	items := make([]Item, 0, len(dests)+1)
	for _, d := range dests {
		items = append(items, Item{d.Host, d.What})
	}
	if partial != "" {
		items = append(items, Item{"Not listed here", partial})
	}
	c.list(items)
	c.Status = Passed
	if len(dests) == 0 {
		c.Found = "This installation sends data to no place outside it that it knows of."
		return c
	}
	c.Found = fmt.Sprintf("This installation sends data to %s outside it. Each belongs in your records of who processes your data.", plural(len(dests), "place", "places"))
	return c
}
