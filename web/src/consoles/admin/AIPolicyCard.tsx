import { useState } from "react";
import { useQuery, useQueryClient, useMutation } from "@tanstack/react-query";
import { api, type AIPolicy } from "../../api/client";
import { Button, Card, ErrorState, InlineAlert, LoadingState, Txt } from "../../ui";

const MODES: { mode: AIPolicy["mode"]; label: string; hint: string }[] = [
  { mode: "on", label: "On", hint: "Every AI provider the people of this workspace set up." },
  { mode: "only", label: "Only these providers", hint: "Data goes to the providers ticked below, and to no other." },
  { mode: "off", label: "Off", hint: "No data of this workspace goes to any AI provider." },
];

/**
 * A tenant's AI switch (docs/AI_KEYS.md): AI on, off, or only through chosen
 * providers. The assistant, the workspace's AI key and the chat connector
 * (ChatGPT, Claude) are held to it. Part of every edition.
 */
export function AIPolicyCard() {
  const qc = useQueryClient();
  const { data, isLoading, error, refetch } = useQuery({ queryKey: ["ai-policy"], queryFn: api.getAIPolicy });
  const [draft, setDraft] = useState<{ mode: AIPolicy["mode"]; providers: string[] } | null>(null);
  const save = useMutation({
    mutationFn: api.setAIPolicy,
    onSuccess: (p) => { qc.setQueryData(["ai-policy"], p); setDraft(null); },
  });
  if (isLoading) return <LoadingState label="Reading the AI switch…" />;
  if (error || !data) return <ErrorState title="The AI switch could not be read" message={(error as Error)?.message ?? ""} onRetry={() => { void refetch(); }} />;

  const cur = draft ?? { mode: data.mode, providers: data.providers ?? [] };
  const changed = draft !== null && (draft.mode !== data.mode || draft.providers.join() !== (data.providers ?? []).join());
  const toggle = (key: string) => setDraft({ ...cur, providers: cur.providers.includes(key) ? cur.providers.filter(p => p !== key) : [...cur.providers, key] });
  return (
    <Card>
      <section aria-label="AI in this workspace" data-testid="ai-policy">
        <strong style={{ fontSize: 15 }}>AI in this workspace</strong>
        <p className="mvx-admin-muted" style={{ margin: "4px 0 12px" }}>
          <Txt>The AI assistant, this workspace's AI key and the chat connector (ChatGPT, Claude) are held to this: data reaches no provider it does not allow.</Txt>
        </p>
        <div role="radiogroup" aria-label="AI in this workspace" style={{ display: "grid", gap: 8 }}>
          {MODES.map(m => (
            <label key={m.mode} style={{ display: "flex", gap: 8, alignItems: "baseline" }}>
              <input type="radio" name="ai-policy-mode" checked={cur.mode === m.mode} onChange={() => setDraft({ ...cur, mode: m.mode })} />
              <span><strong>{m.label}</strong> <span className="mvx-admin-muted"><Txt>{m.hint}</Txt></span></span>
            </label>
          ))}
        </div>
        {cur.mode === "only" && (
          <div style={{ display: "flex", flexWrap: "wrap", gap: 14, margin: "10px 0 0 24px" }}>
            {data.catalog.map(p => (
              <label key={p.key} style={{ display: "flex", gap: 6, alignItems: "center" }}>
                <input type="checkbox" checked={cur.providers.includes(p.key)} onChange={() => toggle(p.key)} />
                {p.name}
              </label>
            ))}
          </div>
        )}
        {save.error && <div style={{ marginTop: 10 }}><InlineAlert tone="danger">{(save.error as Error).message}</InlineAlert></div>}
        <div style={{ display: "flex", gap: 8, marginTop: 12 }}>
          <Button size="sm" variant="primary" disabled={!changed || (cur.mode === "only" && cur.providers.length === 0)} loading={save.isPending} loadingLabel="Saving…"
            onClick={() => save.mutate({ mode: cur.mode, providers: cur.mode === "only" ? cur.providers : [] })}>
            Save
          </Button>
          {changed && <Button size="sm" variant="ghost" onClick={() => setDraft(null)}>Cancel</Button>}
        </div>
      </section>
    </Card>
  );
}
