package gateway

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/aipolicy"
	"github.com/mavericks-engine/mavericks/internal/securitycheck"
)

// providerHosts are where each AI provider is reached (buildProvider).
var providerHosts = map[string]string{
	"openai": "api.openai.com", "anthropic": "api.anthropic.com", "google": "generativelanguage.googleapis.com",
	"mistral": "api.mistral.ai", "deepseek": "api.deepseek.com",
}

// connectorHosts are the chat hosts behind the default connector clients.
var connectorHosts = map[string]string{"chatgpt-connector": "ChatGPT", "claude-connector": "Claude"}

func countOf(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// dataAI is where the tenant's data goes: the installation's hosting, the
// tenant's AI switch, and each provider that can receive its data.
func (s *securityChecker) dataAI(ctx context.Context, db *pgxpool.Pool, tenant string, o securitycheck.Outside) securitycheck.DataAI {
	d := securitycheck.DataAI{Hosting: s.hosting, Mode: string(aipolicy.On)}
	p, err := aipolicy.Get(ctx, db, tenant)
	if err != nil {
		p = aipolicy.Policy{Mode: aipolicy.On}
	}
	d.Mode, d.Chosen = string(p.Mode), p.UpdatedAt != nil
	for _, x := range p.Providers {
		d.Allowed = append(d.Allowed, aipolicy.Name(x))
	}
	via := map[string][]string{}
	if o.TenantAIKey != "" {
		via[o.TenantAIKey] = append(via[o.TenantAIKey], "the workspace's key")
	}
	for prov, n := range o.PersonalByProvider {
		via[prov] = append(via[prov], countOf(n, "person's own key", "people's own keys"))
	}
	for prov, env := range providerEnvKeys {
		if os.Getenv(env) != "" {
			via[prov] = append(via[prov], "the installation's key, for anyone without their own")
		}
	}
	other := 0
	for client, n := range o.AssistantsByClient {
		prov, ok := connectorProviders[client]
		if !ok {
			other += n
			continue
		}
		via[prov] = append(via[prov], countOf(n, "person", "people")+" through "+connectorHosts[client])
	}
	for _, prov := range aipolicy.Providers {
		if len(via[prov]) > 0 && p.Allows(prov) {
			d.Reach = append(d.Reach, securitycheck.Item{Label: aipolicy.Name(prov), Detail: strings.Join(via[prov], "; ")})
		}
	}
	if other > 0 && p.Mode == aipolicy.On {
		d.Reach = append(d.Reach, securitycheck.Item{Label: "Another chat host", Detail: countOf(other, "person", "people") + " through the chat connector"})
	}
	return d
}

func hostOf(address string) string {
	if u, err := url.Parse(strings.TrimSpace(address)); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return strings.TrimSpace(address)
}

// outbound is every place outside the installation it sends data to, as far
// as the gateway knows, and what it cannot list from here.
func (s *securityChecker) outbound(ctx context.Context, backups securitycheck.Backups) ([]securitycheck.Destination, string) {
	var dests []securitycheck.Destination
	if h := strings.TrimSpace(os.Getenv("SMTP_HOST")); h != "" {
		dests = append(dests, securitycheck.Destination{Host: h, What: "e-mail: invitations, notifications and alerts, with the addresses and words in them"})
	}
	if run := backups.LastOK; run != nil && run.Target != "" && !securitycheck.SameServer(run.Target) {
		what := "backups of every database"
		if run.Encrypted != nil && *run.Encrypted {
			what += ", encrypted to a key this server does not hold"
		} else {
			what += ", not encrypted"
		}
		dests = append(dests, securitycheck.Destination{Host: run.Target, What: what})
	}
	for _, prov := range aipolicy.Providers {
		if env := providerEnvKeys[prov]; os.Getenv(env) != "" {
			dests = append(dests, securitycheck.Destination{Host: providerHosts[prov],
				What: "AI: what people ask the assistant and the model data it reads, with the installation's " + aipolicy.Name(prov) + " key, where a workspace's switch allows"})
		}
	}
	// Workspaces' and people's own AI keys: in the control database, every
	// workspace's in a shared one.
	var keyed []string
	if rows, err := s.control.Query(ctx, `
		SELECT DISTINCT coalesce(nullif(provider, ''), 'openai') FROM (
		    SELECT provider FROM ai_assistant.tenant_llm_settings WHERE api_key_enc <> ''
		    UNION ALL SELECT provider FROM ai_assistant.llm_settings WHERE api_key_enc <> '') k`); err == nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil && os.Getenv(providerEnvKeys[p]) == "" {
				keyed = append(keyed, p)
			}
		}
		rows.Close()
	}
	for _, prov := range aipolicy.Providers {
		for _, k := range keyed {
			if k == prov {
				dests = append(dests, securitycheck.Destination{Host: providerHosts[prov],
					What: "AI: with keys of workspaces or people, where a workspace's switch allows"})
			}
		}
	}
	if s.mcp.Enabled {
		dests = append(dests, securitycheck.Destination{Host: "ChatGPT, Claude",
			What: "the chat connector: what people who connect it ask for, where their workspace's switch allows"})
	}
	if s.updates != nil {
		dests = append(dests, securitycheck.Destination{Host: hostOf(s.updates.url), What: "the update check: one request a day, with nothing about this installation"})
	}
	if e := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); e != "" {
		dests = append(dests, securitycheck.Destination{Host: hostOf(e), What: "traces and metrics of the gateway"})
	}
	// Workspaces' webhooks (2026-12-28): each address, with how many
	// workspaces post their notifications there.
	if rows, err := s.control.Query(ctx, `SELECT webhook_url FROM notification.settings WHERE webhook_enabled AND webhook_url <> ''`); err == nil {
		perHost, order := map[string]int{}, []string{}
		for rows.Next() {
			var u string
			if rows.Scan(&u) == nil {
				h := hostOf(u)
				if perHost[h] == 0 {
					order = append(order, h)
				}
				perHost[h]++
			}
		}
		rows.Close()
		slices.Sort(order)
		for _, h := range order {
			dests = append(dests, securitycheck.Destination{Host: h,
				What: "notifications of " + countOf(perHost[h], "workspace", "workspaces") + ", posted to its webhook: what happened, to which record or step, and who did it"})
		}
	}
	var connections int
	_ = s.control.QueryRow(ctx, `SELECT count(*) FROM model.integration_connection`).Scan(&connections)
	if connections > 0 {
		dests = append(dests, securitycheck.Destination{Host: "Other systems",
			What: countOf(connections, "connection", "connections") + " of the workspaces' integrations; each workspace's Security check names them"})
	}
	partial := ""
	if s.dedicated {
		partial = "with a database per workspace, the AI keys, connections and webhooks a workspace keeps in its own database show on that workspace's Security check"
	}
	return dests, partial
}
