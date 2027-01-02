import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type AdvisorActionPolicy, type AdvisorDestination, type AdvisorPolicyLimits, type AdvisorPolicyMode } from "../../api/client";
import { ChipPicks } from "../../ui/ChipPicks";
import { useDemo } from "../../api/useDemo";
import { Button, EmptyState, InlineAlert, LoadingState, NumberInput, SectionHeader, Select, Switch, Table, Tabs, Td, Th, Tr, Txt } from "../../ui";
import { AdvisorKeyForm } from "../AdvisorKeyForm";
import { InsightsView } from "./AdvisorInsightsView";

type View = "key" | "policy" | "insights" | "searches";

const MODE_WORD: Record<AdvisorPolicyMode, string> = {
  automatic: "Automatic", limited: "Automatic within limits", approval: "With approval", off: "Off",
};

function errorText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

/**
 * Developer › AI Advisor (stage 6 of the AI Advisor plan): the AI key and call
 * limits of this application's Advisor (D2), and what the Advisor may do in
 * the model, per action and business role (ACT-01, D25). What it knows of the
 * model's business is written by business admins (My models › Business context).
 */
export function AdvisorTab({ revisionId }: { revisionId?: string }) {
  const demo = useDemo(revisionId, { staleTime: 60_000 });
  const modelId = demo.data?.model_id ?? "";
  const [view, setView] = useState<View>("key");
  return (
    <div className="mvx-admin-stack">
      <Tabs<View> tabs={[{ id: "key", label: "AI key and limits" }, { id: "policy", label: "What it may do" }, { id: "insights", label: "Insights" }, { id: "searches", label: "Web searches" }]} active={view} onChange={setView} />
      {!modelId ? (demo.isPending ? <LoadingState /> : <EmptyState label="No model is open. Choose one under Models." />) : view === "key" ? <KeyView modelId={modelId} /> : view === "policy" ? <PolicyView modelId={modelId} />
        : view === "insights" ? <InsightsView modelId={modelId} /> : <SearchesView modelId={modelId} />}
    </div>
  );
}

/** Every web search the model's investigations sent (D5), newest first. */
function SearchesView({ modelId }: { modelId: string }) {
  const q = useQuery({ queryKey: ["advisor-searches", modelId], queryFn: () => api.listAdvisorSearches(modelId), refetchInterval: 30_000 });
  if (q.isLoading) return <LoadingState />;
  if (q.error) return <InlineAlert tone="danger">{errorText(q.error)}</InlineAlert>;
  const list = q.data?.searches ?? [];
  if (list.length === 0) return <span className="mvx-admin-muted">No web searches yet. A rule that asks the AI Advisor to investigate may let it research.</span>;
  return (
    <div style={{ overflowX: "auto" }}>
      <Table>
        <thead>
          <Tr><Th>When</Th><Th>For</Th><Th>Rule</Th><Th>Search</Th><Th>Result</Th></Tr>
        </thead>
        <tbody>
          {list.map((s) => (
            <Tr key={s.id}>
              <Td style={{ whiteSpace: "nowrap" }}>{new Date(s.started_at).toLocaleString()}</Td>
              <Td>{s.person}</Td>
              <Td>{s.rule}</Td>
              <Td style={{ whiteSpace: "normal", minWidth: 240 }}>{s.query}{s.why && <div className="mvx-admin-muted" style={{ fontSize: 12 }}>{s.why}</div>}</Td>
              <Td style={{ whiteSpace: "normal", minWidth: 200 }}>
                {s.status === "ok" ? `${s.findings} found` : `Failed: ${s.error}`}
                <Txt>{s.dropped > 0 && ` · ${s.dropped} without a returned link, left out`}</Txt>
                <Txt>{s.attempts > 1 && ` · ${s.attempts} tries`}</Txt>
                <Txt>{s.reused && " · reused, no call"}</Txt>
              </Td>
            </Tr>
          ))}
        </tbody>
      </Table>
    </div>
  );
}

function KeyView({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const [notice, setNotice] = useState("");
  const q = useQuery({ queryKey: ["advisor-key", modelId], queryFn: () => api.getDeveloperAdvisorKey(modelId) });
  const set = (d: unknown) => qc.setQueryData(["advisor-key", modelId], d);
  if (q.isLoading) return <LoadingState />;
  if (q.error) return <InlineAlert tone="danger">{errorText(q.error)}</InlineAlert>;
  return (
    <>
      <span className="mvx-admin-muted" style={{ fontSize: 13 }}>
        This application's AI Advisor uses this key, unless the tenant admin enforces the tenant's. Model data is sent to the provider you choose.
      </span>
      <AdvisorKeyForm key={JSON.stringify(q.data)} notice={notice} onNotice={setNotice} settings={q.data!}
        onSave={b => api.setDeveloperAdvisorKey(modelId, b).then(set)} onRemove={() => api.removeDeveloperAdvisorKey(modelId).then(set)} />
    </>
  );
}

/** Whether the model's people can chat with the AI Advisor (S7-1: off until a developer turns it on). */
function ChatSwitch({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["advisor-settings", modelId], queryFn: () => api.getAdvisorSettings(modelId) });
  const set = useMutation({
    mutationFn: (on: boolean) => api.setAdvisorSettings(modelId, { chat_enabled: on }),
    onSuccess: d => qc.setQueryData(["advisor-settings", modelId], d),
  });
  return (
    <label style={{ display: "flex", alignItems: "center", gap: 10 }}>
      <Switch checked={!!q.data?.chat_enabled} disabled={q.isLoading || set.isPending} aria-label="Chat"
        onChange={on => set.mutate(on)} />
      <span>Chat: the model's people can ask the AI Advisor (User › AI Advisor)</span>
      {set.error && <InlineAlert tone="danger">{errorText(set.error)}</InlineAlert>}
    </label>
  );
}

/** Notifications (UX-03): investigations may tell people of what they found,
 * apart from the chat; each rule says whether it may, and each person how
 * they hear. */
function NotifySwitch({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["advisor-settings", modelId], queryFn: () => api.getAdvisorSettings(modelId) });
  const set = useMutation({
    mutationFn: (on: boolean) => api.setAdvisorSettings(modelId, { notify_enabled: on }),
    onSuccess: d => qc.setQueryData(["advisor-settings", modelId], d),
  });
  return (
    <label style={{ display: "flex", alignItems: "center", gap: 10 }}>
      <Switch checked={!!q.data?.notify_enabled} disabled={q.isLoading || set.isPending} aria-label="Notifications"
        onChange={on => set.mutate(on)} />
      <span>Notifications: investigations may tell people what they found (each rule says if it may)</span>
      {set.error && <InlineAlert tone="danger">{errorText(set.error)}</InlineAlert>}
    </label>
  );
}

/** Where the AI Advisor's proposed values may be saved (S7-6): the policy's
 * "Save proposed values" action covers these cells; any other input cell is
 * official planning data. */
function Destinations({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["advisor-settings", modelId], queryFn: () => api.getAdvisorSettings(modelId) });
  const metrics = useQuery({ queryKey: ["advisor-dest-metrics", modelId], queryFn: () => api.getMetrics() });
  const dims = useQuery({ queryKey: ["advisor-dest-dims", modelId], queryFn: () => api.getDimensions() });
  const [metricId, setMetricId] = useState("");
  const [dimId, setDimId] = useState("");
  const [codes, setCodes] = useState<string[]>([]);
  const [error, setError] = useState("");
  const save = useMutation({
    mutationFn: (destinations: AdvisorDestination[]) => api.setAdvisorSettings(modelId, { destinations }),
    onSuccess: d => { qc.setQueryData(["advisor-settings", modelId], d); setError(""); setMetricId(""); setDimId(""); setCodes([]); },
    onError: e => setError(errorText(e)),
  });
  const list = settings.data?.destinations ?? [];
  const metricName = (id: string) => metrics.data?.find(m => m.id === id)?.label ?? "a metric";
  const dimOf = (id: string) => dims.data?.find(d => d.id === id);
  const dim = dimOf(dimId);
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
      <span>Where proposed values may be saved; anything else counts as official planning data:</span>
      {list.length === 0 && <span className="mvx-admin-muted">Nowhere yet.</span>}
      {list.map((d, i) => (
        <div key={i} style={{ display: "flex", gap: 8, alignItems: "center" }}>
          <span>
            {metricName(d.metric_id)}
            {Object.entries(d.members ?? {}).map(([dim, cs]) => ` · ${dimOf(dim)?.label ?? dimOf(dim)?.name ?? "a dimension"}: ${cs.map(c => dimOf(dim)?.members.find(m => m.code === c)?.label ?? c).join(", ")}`)}
          </span>
          <Button size="sm" variant="ghost" onClick={() => save.mutate(list.filter((_, j) => j !== i))}>Remove</Button>
        </div>
      ))}
      <div style={{ display: "flex", gap: 8, alignItems: "flex-start", flexWrap: "wrap" }}>
        <Select value={metricId} aria-label="Metric" onChange={e => setMetricId(e.target.value)}>
          <option value="">Metric…</option>
          {(metrics.data ?? []).filter(m => m.is_input).map(m => <option key={m.id} value={m.id}>{m.label}</option>)}
        </Select>
        <Select value={dimId} aria-label="Only where" onChange={e => { setDimId(e.target.value); setCodes([]); }}>
          <option value="">Every cell of it</option>
          {(dims.data ?? []).map(d => <option key={d.id} value={d.id}>Only where {d.label ?? d.name} is…</option>)}
        </Select>
        {dim && (
          <ChipPicks ariaLabel="Members" searchable
            items={dim.members.map(m => ({ id: m.code, label: m.label, text: m.label }))}
            isOn={c => codes.includes(c)}
            set={(ids, on) => setCodes(on ? [...new Set([...codes, ...ids])] : codes.filter(c => !ids.includes(c)))} />
        )}
        <Button size="sm" disabled={!metricId || (!!dim && codes.length === 0) || save.isPending}
          onClick={() => save.mutate([...list, { metric_id: metricId, ...(dim ? { members: { [dim.id]: codes } } : {}) }])}>Add</Button>
      </div>
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
    </div>
  );
}

function PolicyView({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["advisor-policy", modelId], queryFn: () => api.getAdvisorActionPolicy(modelId) });
  const [error, setError] = useState("");
  const set = useMutation({
    mutationFn: (b: { role_id?: string; action: string; mode: AdvisorPolicyMode | ""; limits?: AdvisorPolicyLimits }) => api.setAdvisorActionPolicy(modelId, b),
    onSuccess: d => { qc.setQueryData(["advisor-policy", modelId], d); setError(""); },
    onError: e => setError(errorText(e)),
  });
  if (q.isLoading) return <LoadingState />;
  if (q.error) return <InlineAlert tone="danger">{errorText(q.error)}</InlineAlert>;
  const p = q.data as AdvisorActionPolicy;
  const columns = [{ id: "", name: "Every role" }, ...p.roles];
  return (
    <>
      <ChatSwitch modelId={modelId} />
      <NotifySwitch modelId={modelId} />
      <Destinations modelId={modelId} />
      <span className="mvx-admin-muted" style={{ fontSize: 13 }}>
        A role's own setting comes before every role's; a person in several roles gets the most cautious. Nothing here goes beyond the model's access rules.
      </span>
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
      <div style={{ overflowX: "auto" }}>
        <Table>
          <thead><Tr><Th>Action</Th>{columns.map(c => <Th key={c.id || "all"}>{c.name}</Th>)}</Tr></thead>
          <tbody>
            {p.actions.map(a => (
              <Tr key={a.id}>
                <Td style={{ whiteSpace: "normal", minWidth: 220 }}>{a.name}</Td>
                {columns.map(c => {
                  if (a.fixed) return <Td key={c.id || "all"} className="mvx-admin-muted">Prohibited</Td>;
                  const own = a.settings.find(s => s.role_id === c.id);
                  return (
                    <Td key={c.id || "all"} style={{ minWidth: 170 }}>
                      <Select aria-label={`${a.name}: ${c.name}`} value={own?.mode ?? ""} disabled={set.isPending}
                        onChange={e => {
                          const mode = e.target.value as AdvisorPolicyMode | "";
                          if (mode === "limited") set.mutate({ role_id: c.id || undefined, action: a.id, mode, limits: own?.limits.max_values || own?.limits.max_change_percent ? own.limits : { max_values: 100 } });
                          else set.mutate({ role_id: c.id || undefined, action: a.id, mode });
                        }}>
                        <option value="">{c.id ? "As every role" : `Default: ${MODE_WORD[a.default]}`}</option>
                        {p.modes.filter(m => m !== "limited" || a.limitable).map(m => <option key={m} value={m}>{MODE_WORD[m]}</option>)}
                      </Select>
                      {own?.mode === "limited" && (
                        <div style={{ display: "flex", gap: 4, marginTop: 4, fontSize: 12, alignItems: "center" }}>
                          <NumberInput aria-label={`${a.name}: at most values`} min={1} style={{ width: 80 }} defaultValue={own.limits.max_values ?? ""}
                            onBlur={e => set.mutate({ role_id: c.id || undefined, action: a.id, mode: "limited",
                              limits: { ...own.limits, max_values: e.target.value ? Number(e.target.value) : undefined } })} />
                          <span>values</span>
                          <NumberInput aria-label={`${a.name}: at most change %`} min={1} style={{ width: 70 }} defaultValue={own.limits.max_change_percent ?? ""}
                            onBlur={e => set.mutate({ role_id: c.id || undefined, action: a.id, mode: "limited",
                              limits: { ...own.limits, max_change_percent: e.target.value ? Number(e.target.value) : undefined } })} />
                          <span>% change</span>
                        </div>
                      )}
                    </Td>
                  );
                })}
              </Tr>
            ))}
          </tbody>
        </Table>
      </div>
      <SectionHeader title="Changes" />
      {p.changes.length === 0 ? <span className="mvx-admin-muted" style={{ fontSize: 13 }}>No setting changed yet.</span> : (
        <Table>
          <thead><Tr><Th>When</Th><Th>Who</Th><Th>Action</Th><Th>Role</Th><Th>Before</Th><Th>After</Th></Tr></thead>
          <tbody>
            {p.changes.map((c, i) => (
              <Tr key={i}>
                <Td>{new Date(c.at).toLocaleString()}</Td>
                <Td>{c.by}</Td>
                <Td>{p.actions.find(a => a.id === c.action)?.name ?? c.action}</Td>
                <Td>{c.role}</Td>
                <Td>{c.before ? MODE_WORD[c.before as AdvisorPolicyMode] ?? c.before : "Default"}</Td>
                <Td>{c.after ? MODE_WORD[c.after as AdvisorPolicyMode] ?? c.after : "Default"}</Td>
              </Tr>
            ))}
          </tbody>
        </Table>
      )}
    </>
  );
}
