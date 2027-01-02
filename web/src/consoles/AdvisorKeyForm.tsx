import { providerLabel } from "./aiProviders";
import { useState } from "react";
import type { AdvisorKeySettings, AdvisorKeyUpdate } from "../api/client";
import { Button, Checkbox, Field, InlineAlert, NumberInput, Select, TextInput, Txt } from "../ui";

const SOURCE_WORD: Record<string, string> = {
  tenant_enforced: "the tenant's key (enforced by the tenant admin)",
  application: "this application's key",
  tenant: "the tenant's key",
  server: "this server's own key",
  none: "no key: the Advisor cannot answer until one is set",
};

const BY_WORD: Record<string, string> = { application: "this application", tenant: "the tenant admin", server: "the server" };

/**
 * The AI Advisor's key and call limits (D2): an application's, set by its
 * developer, or the tenant's, set by its tenant admin, who may enforce it.
 * The key is never shown; leaving it empty keeps the one stored.
 */
export function AdvisorKeyForm({ settings, tenant, onSave, onRemove, saving, notice, onNotice }: {
  settings: AdvisorKeySettings;
  tenant?: boolean;
  /** "Saved." or "Removed.", kept by the page: the form is made again from the saved settings, which cleared its own message, so a save showed no sign it was done. */
  notice?: string;
  onNotice?: (text: string) => void;
  onSave: (b: AdvisorKeyUpdate) => Promise<unknown>;
  onRemove: () => Promise<unknown>;
  saving?: boolean;
}) {
  const [provider, setProvider] = useState(settings.provider);
  const [model, setModel] = useState(settings.model);
  const [key, setKey] = useState("");
  const [daily, setDaily] = useState(settings.daily_limit == null ? "" : String(settings.daily_limit));
  const [monthly, setMonthly] = useState(settings.monthly_limit == null ? "" : String(settings.monthly_limit));
  const [enforced, setEnforced] = useState(!!settings.enforced);
  const [error, setError] = useState("");
  const [doneHere, setDoneHere] = useState("");
  const done = notice ?? doneHere;
  const setDone = onNotice ?? setDoneHere;
  const save = async () => {
    const b: AdvisorKeyUpdate = { provider, model };
    if (key.trim()) b.api_key = key.trim();
    if (daily.trim()) b.daily_limit = Number(daily); else b.clear_daily_limit = true;
    if (monthly.trim()) b.monthly_limit = Number(monthly); else b.clear_monthly_limit = true;
    if (tenant) b.enforced = enforced;
    try {
      await onSave(b);
      setKey(""); setError(""); setDone("Saved.");
    } catch (e) {
      setDone(""); setError(e instanceof Error ? e.message : String(e));
    }
  };
  const use = settings.in_use;
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
      {settings.application && (
        <div>
          The key of the application <strong>{settings.application.name}</strong>, used in all its models
          <Txt>{settings.application.models.length > 0 ? `: ${settings.application.models.join(", ")}` : ""}</Txt><Txt>.</Txt>
        </div>
      )}
      {use && (
        <div className="mvx-panel" style={{ padding: 10, fontSize: 13 }}>
          In use: <strong>{SOURCE_WORD[use.source] ?? use.source}</strong><Txt>{use.source !== "none" ? ` · ${use.provider}${use.model ? ` ${use.model}` : ""}` : ""}</Txt>
          <div className="mvx-admin-muted" style={{ fontSize: 12 }}>
            Today {use.used_today.toLocaleString()} of {use.daily_limit.toLocaleString()} calls (limit by {BY_WORD[use.daily_limit_by] ?? use.daily_limit_by}) ·
            this month {use.used_this_month.toLocaleString()} of {use.monthly_limit.toLocaleString()} (by {BY_WORD[use.monthly_limit_by] ?? use.monthly_limit_by})
          </div>
        </div>
      )}
      {settings.error && <InlineAlert tone="warning">{settings.error}</InlineAlert>}
      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(200px, 1fr))", gap: 12, alignItems: "start" }}>
        <Field label="Provider" description={provider !== "openai" ? "Web research (investigations' searches, Look for outside news) uses OpenAI's web search: with this provider, the AI Advisor does not search." : undefined}>
          {/* A model name is a provider's own: changing provider empties it (a Claude key cannot run an OpenAI model). */}
          <Select value={provider} aria-label="AI provider" onChange={e => { setProvider(e.target.value); setModel(""); }}>
            {settings.providers.map(p => <option key={p} value={p}>{providerLabel(p)}</option>)}
          </Select>
        </Field>
        <Field label="Model" description={settings.default_models?.[provider] ? `Empty: ${settings.default_models[provider]}, ${providerLabel(provider)}'s default here` : "Empty: the provider's default"}>
          <TextInput value={model} aria-label="Model" placeholder={settings.default_models?.[provider] ?? ""} onChange={e => setModel(e.target.value)} />
        </Field>
        <Field label="API key" description={settings.has_key ? "Stored. Enter a new one to replace it." : "None stored"}>
          <TextInput type="password" autoComplete="off" value={key} placeholder={settings.has_key ? "••••••••" : ""} onChange={e => setKey(e.target.value)} />
        </Field>
        <Field label="Calls per day" description={`Empty: the server's ${settings.server.daily_limit.toLocaleString()}`}>
          <NumberInput min={1} value={daily} onChange={e => setDaily(e.target.value)} />
        </Field>
        <Field label="Calls per month" description={`Empty: the server's ${settings.server.monthly_limit.toLocaleString()}`}>
          <NumberInput min={1} value={monthly} onChange={e => setMonthly(e.target.value)} />
        </Field>
      </div>
      {tenant && (
        <Checkbox label="Use the tenant's key for every application's Advisor (applications' own keys are then ignored)"
          checked={enforced} onChange={e => setEnforced(e.target.checked)} />
      )}
      <div style={{ display: "flex", gap: 8, alignItems: "center" }}>
        <Button variant="primary" disabled={saving} onClick={() => void save()}>Save</Button>
        {settings.has_key && <Button variant="ghost" disabled={saving} onClick={() => void onRemove().then(() => setDone("Removed."))}>Remove the key and limits</Button>}
        {done && <span className="mvx-admin-muted" style={{ fontSize: 12 }}>{done}</span>}
      </div>
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
      {settings.updated_by && <span className="mvx-admin-muted" style={{ fontSize: 12 }}>Last set by {settings.updated_by}.</span>}
    </div>
  );
}
