import { useState } from "react";
import { Plus } from "lucide-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type AdvisorInsight, type DevAdvisorInsight, type DevAdvisorInsights, type DevInsightTold } from "../../api/client";
import { ChipPicks } from "../../ui/ChipPicks";
import { INSIGHT_KINDS, kindOf } from "../insightKinds";
import { Button, Checkbox, Drawer, Field, InlineAlert, LoadingState, SearchInput, Select, Table, Td, TextInput, Textarea, Th, Toolbar, ToolbarGroup, Tr, Txt } from "../../ui";

type Kind = AdvisorInsight["kind"];
const KINDS = INSIGHT_KINDS;
const kindLabel = (k: string) => kindOf(k)?.label ?? k;

function errorText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

const isWithdrawn = (d: DevAdvisorInsight) => d.people.every(p => p.status === "withdrawn");

const STATUS_WORD: Record<string, string> = {
  new: "not opened yet", read: "opened", acknowledged: "acknowledged", dismissed: "dismissed", resolved: "resolved", withdrawn: "withdrawn",
};

function forText(d: DevAdvisorInsight): string {
  const names = d.people.filter(p => p.status !== "withdrawn").map(p => p.name);
  if (names.length === 0) return "Nobody now";
  return names.length <= 3 ? names.join(", ") : `${names.length} people`;
}

function toldText(d: DevAdvisorInsight): string {
  const sent = d.people.filter(p => p.told === "sent").length;
  const queued = d.people.filter(p => p.told === "queued").length;
  const parts = [];
  if (sent) parts.push(d.people.length === 1 ? `Sent ${new Date(d.people[0].told_at!).toLocaleString()}` : `Sent to ${sent}`);
  if (queued) parts.push(d.people.length === 1 ? `In the digest of ${new Date(d.people[0].told_at!).toLocaleString()}` : `${queued} in a digest`);
  return parts.join(" · ") || "Not told";
}

function toldNote(r: DevInsightTold): string {
  const parts = [];
  if (r.sent) parts.push(`${r.sent} told now`);
  if (r.queued) parts.push(`${r.queued} in their digest`);
  if (r.off) parts.push(`${r.off} turned notifications off`);
  if (r.failed) parts.push(`${r.failed} could not be told`);
  return parts.join(", ");
}

type About = { metricIds: string[]; members: Record<string, string[]> };

/** What an insight is about: metrics, and members of some dimensions. Its
 * Insights widgets and the dashboard a notification opens follow these. */
function AboutFields({ value, onChange }: { value: About; onChange: (v: About) => void }) {
  const metrics = useQuery({ queryKey: ["advisor-insight-metrics"], queryFn: () => api.getMetrics() });
  const dims = useQuery({ queryKey: ["advisor-insight-dims"], queryFn: () => api.getDimensions() });
  const [extra, setExtra] = useState("");
  const shown = [...Object.keys(value.members), ...(extra && !(extra in value.members) ? [extra] : [])];
  return (
    <>
      <Field label="Metrics" description="None: about the model as a whole">
        <ChipPicks ariaLabel="Metrics" searchable items={(metrics.data ?? []).map(m => ({ id: m.id, label: m.label }))}
          isOn={id => value.metricIds.includes(id)}
          set={(ids, on) => onChange({ ...value, metricIds: on ? [...new Set([...value.metricIds, ...ids])] : value.metricIds.filter(x => !ids.includes(x)) })} />
      </Field>
      {shown.map(id => {
        const d = dims.data?.find(x => x.id === id);
        if (!d) return null;
        const codes = value.members[id] ?? [];
        return (
          <Field key={id} label={d.label ?? d.name}>
            <ChipPicks ariaLabel={d.label ?? d.name} searchable items={d.members.map(m => ({ id: m.code, label: m.label, text: m.label }))}
              isOn={c => codes.includes(c)}
              set={(cs, on) => {
                const next = on ? [...new Set([...codes, ...cs])] : codes.filter(c => !cs.includes(c));
                const members = { ...value.members };
                if (next.length) members[id] = next;
                else delete members[id];
                onChange({ ...value, members });
              }} />
          </Field>
        );
      })}
      <Select value="" aria-label="Only for members of" onChange={e => setExtra(e.target.value)}>
        <option value="">Only for members of…</option>
        {(dims.data ?? []).filter(d => !shown.includes(d.id)).map(d => <option key={d.id} value={d.id}>{d.label ?? d.name}</option>)}
      </Select>
    </>
  );
}

/**
 * Developer › AI Advisor › Insights (D31): what the AI Advisor found for the
 * model's people through its rules, and what developers added by hand. A
 * developer adds one, corrects one (every copy, and what its notifications
 * say), withdraws or restores it, and tells people of it. A person's own chat
 * findings are theirs and are not listed.
 */
export function InsightsView({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const key = ["advisor-dev-insights", modelId];
  const q = useQuery({ queryKey: key, queryFn: () => api.listDeveloperInsights(modelId), refetchInterval: 30_000 });
  const [search, setSearch] = useState("");
  const [from, setFrom] = useState<"all" | "rules" | "developers">("all");
  const [show, setShow] = useState<"open" | "withdrawn" | "all">("open");
  const [adding, setAdding] = useState(false);
  const [openId, setOpenId] = useState("");
  const [note, setNote] = useState("");
  if (q.isLoading) return <LoadingState />;
  if (q.error) return <InlineAlert tone="danger">{errorText(q.error)}</InlineAlert>;
  const data = q.data as DevAdvisorInsights;
  const words = search.trim().toLowerCase();
  const rows = data.insights.filter(d =>
    (from === "all" || (from === "developers") === (d.source === "developer")) &&
    (show === "all" || (show === "withdrawn") === isWithdrawn(d)) &&
    (!words || [d.title, d.body, d.about, d.rule ?? "", d.added_by ?? "", ...d.people.map(p => p.name)].join(" ").toLowerCase().includes(words)));
  const open = data.insights.find(d => d.id === openId);
  const refresh = () => qc.invalidateQueries({ queryKey: key });
  return (
    <div className="mvx-admin-stack">
      <Toolbar>
        <ToolbarGroup>
          <SearchInput value={search} onChange={e => setSearch(e.target.value)} placeholder="Search" aria-label="Search insights" width={240} />
          <Select value={from} aria-label="From" style={{ width: 230 }} onChange={e => setFrom(e.target.value as typeof from)}>
            <option value="all">From rules and developers</option>
            <option value="rules">From rules</option>
            <option value="developers">Added by developers</option>
          </Select>
          <Select value={show} aria-label="Show" style={{ width: 170 }} onChange={e => setShow(e.target.value as typeof show)}>
            <option value="open">Not withdrawn</option>
            <option value="withdrawn">Withdrawn</option>
            <option value="all">All</option>
          </Select>
        </ToolbarGroup>
        <ToolbarGroup align="end">
          <Button leadingIcon={<Plus size={14} />} onClick={() => { setNote(""); setAdding(true); }}>Add an insight</Button>
        </ToolbarGroup>
      </Toolbar>
      {note && <InlineAlert tone="success">{note}</InlineAlert>}
      {rows.length === 0 ? (
        <span className="mvx-admin-muted">{data.insights.length ? "None match." : "None yet. Rules that ask the AI Advisor to investigate add them; you can add your own."}</span>
      ) : (
        <div style={{ overflowX: "auto" }}>
          <Table>
            <thead>
              <Tr><Th>Insight</Th><Th>For</Th><Th>From</Th><Th>Told</Th><Th>Corrected</Th></Tr>
            </thead>
            <tbody>
              {rows.map(d => (
                <Tr key={d.id} onClick={() => setOpenId(d.id)}>
                  <Td style={{ whiteSpace: "normal", minWidth: 280 }}>
                    <span className="mvx-admin-muted" title={kindOf(d.kind)?.help}>{kindLabel(d.kind)} · </span>{d.title}
                    {isWithdrawn(d) && <span className="mvx-admin-muted"> · withdrawn</span>}
                    {d.about && <div className="mvx-admin-muted" style={{ fontSize: 12 }}>{d.about}</div>}
                  </Td>
                  <Td style={{ whiteSpace: "normal", minWidth: 140 }}>{forText(d)}</Td>
                  <Td style={{ whiteSpace: "normal", minWidth: 140 }}>{d.source === "developer" ? `Added by ${d.added_by}` : `Rule: ${d.rule || "removed"}`}</Td>
                  <Td style={{ whiteSpace: "normal", minWidth: 120 }}>{toldText(d)}</Td>
                  <Td style={{ whiteSpace: "normal", minWidth: 120 }}>{d.corrected_by ? `${d.corrected_by}, ${new Date(d.corrected_at!).toLocaleDateString()}` : ""}</Td>
                </Tr>
              ))}
            </tbody>
          </Table>
        </div>
      )}
      <Drawer open={adding} onClose={() => setAdding(false)} title="Add an insight" width={560}>
        <AddForm modelId={modelId} data={data} onDone={text => { setAdding(false); setNote(text); refresh(); }} />
      </Drawer>
      <Drawer open={!!open} onClose={() => setOpenId("")} title={open ? kindLabel(open.kind) : ""} width={560}>
        {open && <EditForm key={open.id} modelId={modelId} insight={open} notifyEnabled={data.notify_enabled} onChanged={refresh} />}
      </Drawer>
    </div>
  );
}

function AddForm({ modelId, data, onDone }: { modelId: string; data: DevAdvisorInsights; onDone: (note: string) => void }) {
  const [roleIds, setRoleIds] = useState<string[]>([]);
  const [userIds, setUserIds] = useState<string[]>([]);
  const [kind, setKind] = useState<Kind>("fact");
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [about, setAbout] = useState<About>({ metricIds: [], members: {} });
  const [notify, setNotify] = useState(false);
  const [summary, setSummary] = useState("");
  const [error, setError] = useState("");
  const tick = (list: string[], set: (v: string[]) => void) => (ids: string[], on: boolean) =>
    set(on ? [...new Set([...list, ...ids])] : list.filter(x => !ids.includes(x)));
  const add = useMutation({
    mutationFn: () => api.addDeveloperInsight(modelId, {
      kind, title: title.trim(), body: body.trim(), metric_ids: about.metricIds, members: about.members,
      role_ids: roleIds, user_ids: userIds, notify, ...(notify && summary.trim() ? { summary: summary.trim() } : {}),
    }),
    onSuccess: r => {
      const parts = [`Added for ${r.people === 1 ? "1 person" : `${r.people} people`}`];
      if (r.skipped.length) parts.push(`not for ${r.skipped.map(s => `${s.name} (${s.reason})`).join(", ")}`);
      const told = toldNote(r);
      if (told) parts.push(told);
      onDone(parts.join("; ") + ".");
    },
    onError: e => setError(errorText(e)),
  });
  const everyone = !roleIds.length && !userIds.length;
  return (
    <div className="mvx-admin-stack">
      <Field label="For" description={everyone ? "Everyone with a role here who may see it; choose roles or people to narrow it" : "Only the roles and people chosen, if they may see it"}>
        <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
          <ChipPicks ariaLabel="Roles" searchable items={data.roles.map(r => ({ id: r.id, label: r.name }))} isOn={id => roleIds.includes(id)} set={tick(roleIds, setRoleIds)} />
          <ChipPicks ariaLabel="People" searchable items={data.people.map(p => ({ id: p.id, label: p.name }))} isOn={id => userIds.includes(id)} set={tick(userIds, setUserIds)} />
        </div>
      </Field>
      <Field label="Kind" description={kindOf(kind)?.help}>
        <Select value={kind} aria-label="Kind" onChange={e => setKind(e.target.value as Kind)}>
          {KINDS.map(k => <option key={k.id} value={k.id}>{k.label}</option>)}
        </Select>
      </Field>
      <Field label="Title">
        <TextInput value={title} aria-label="Title" maxLength={300} onChange={e => setTitle(e.target.value)} />
      </Field>
      <Field label="Text">
        <Textarea value={body} aria-label="Text" rows={5} maxLength={8000} onChange={e => setBody(e.target.value)} />
      </Field>
      <AboutFields value={about} onChange={setAbout} />
      <Checkbox checked={notify} disabled={!data.notify_enabled} onChange={e => setNotify(e.target.checked)}
        label={data.notify_enabled ? "Tell them now, as each chose to hear" : "Tell them now (notifications are off in this model: What it may do)"} />
      {notify && (
        <Field label="What the notification says" description="The text when left empty">
          <Textarea value={summary} aria-label="What the notification says" rows={2} maxLength={1000} onChange={e => setSummary(e.target.value)} />
        </Field>
      )}
      <div><Button disabled={!title.trim() || add.isPending} onClick={() => add.mutate()}>Add</Button></div>
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
    </div>
  );
}

function EditForm({ modelId, insight, notifyEnabled, onChanged }: {
  modelId: string; insight: DevAdvisorInsight; notifyEnabled: boolean; onChanged: () => void;
}) {
  const [kind, setKind] = useState<Kind>(insight.kind);
  const [title, setTitle] = useState(insight.title);
  const [body, setBody] = useState(insight.body);
  const [about, setAbout] = useState<About>({ metricIds: insight.metric_ids, members: insight.members });
  const [aboutChanged, setAboutChanged] = useState(false);
  const [summary, setSummary] = useState(insight.summary);
  const [tellAgain, setTellAgain] = useState(false);
  const [msg, setMsg] = useState("");
  const [error, setError] = useState("");
  const withdrawn = isWithdrawn(insight);
  const told = insight.people.some(p => p.told === "sent");
  const changed = kind !== insight.kind || title !== insight.title || body !== insight.body || aboutChanged || summary !== insight.summary;
  const done = (text: string) => { setMsg(text); setError(""); onChanged(); };
  const save = useMutation({
    mutationFn: () => api.correctDeveloperInsight(modelId, insight.id, {
      ...(kind !== insight.kind ? { kind } : {}),
      ...(title !== insight.title ? { title } : {}),
      ...(body !== insight.body ? { body } : {}),
      ...(aboutChanged ? { metric_ids: about.metricIds, members: about.members } : {}),
      ...(summary !== insight.summary ? { summary } : {}),
      ...(tellAgain ? { tell_again: true } : {}),
    }),
    onSuccess: r => {
      const parts = ["Corrected"];
      if (r.no_longer_for.length) parts.push(`no longer for ${r.no_longer_for.map(s => `${s.name} (${s.reason})`).join(", ")}`);
      const t = toldNote(r);
      if (t) parts.push(t);
      done(parts.join("; ") + ".");
    },
    onError: e => setError(errorText(e)),
  });
  const act = useMutation({
    mutationFn: (a: "withdraw" | "restore" | "notify") => api.actOnDeveloperInsight(modelId, insight.id, a),
    onSuccess: (r, a) => done(a === "withdraw" ? "Withdrawn from everyone it was for." : a === "restore" ? "Restored." : (toldNote(r) || "Nobody to tell") + "."),
    onError: e => setError(errorText(e)),
  });
  return (
    <div className="mvx-admin-stack">
      <div>
        <strong>For</strong>
        {insight.people.map(p => (
          <div key={p.insight_id} className="mvx-admin-muted" style={{ fontSize: 13 }}>
            {p.name}: {STATUS_WORD[p.status] ?? p.status}<Txt>{p.told === "sent" ? ", told" : p.told === "queued" ? ", in their digest" : ""}</Txt>
          </div>
        ))}
      </div>
      <div className="mvx-admin-muted" style={{ fontSize: 13 }}>
        {insight.source === "developer" ? `Added by ${insight.added_by}` : `From the rule ${insight.rule || "(removed)"}`}, {new Date(insight.created_at).toLocaleString()}
        <Txt>{insight.corrected_by && ` · corrected by ${insight.corrected_by}, ${new Date(insight.corrected_at!).toLocaleString()}`}</Txt>
      </div>
      {insight.original && insight.original.title !== insight.title && (
        <div className="mvx-admin-muted" style={{ fontSize: 13 }}>First: {insight.original.title}</div>
      )}
      {insight.sources.length > 0 && (
        <div style={{ fontSize: 13 }}>
          <strong>Sources</strong>
          {insight.sources.map(s => (
            <div key={s.source}><a href={s.source} target="_blank" rel="noreferrer">{s.title || s.source}</a><Txt>{s.published && ` · ${s.published}`}</Txt></div>
          ))}
        </div>
      )}
      <Field label="Kind" description={kindOf(kind)?.help}>
        <Select value={kind} aria-label="Kind" onChange={e => setKind(e.target.value as Kind)}>
          {KINDS.map(k => <option key={k.id} value={k.id}>{k.label}</option>)}
        </Select>
      </Field>
      <Field label="Title">
        <TextInput value={title} aria-label="Title" maxLength={300} onChange={e => setTitle(e.target.value)} />
      </Field>
      <Field label="Text">
        <Textarea value={body} aria-label="Text" rows={5} maxLength={8000} onChange={e => setBody(e.target.value)} />
      </Field>
      <AboutFields value={about} onChange={v => { setAbout(v); setAboutChanged(true); }} />
      {(insight.summary || told) && (
        <Field label="What its notification says">
          <Textarea value={summary} aria-label="What its notification says" rows={2} maxLength={1000} onChange={e => setSummary(e.target.value)} />
        </Field>
      )}
      {told && (
        <Checkbox checked={tellAgain} disabled={!notifyEnabled} onChange={e => setTellAgain(e.target.checked)}
          label={notifyEnabled ? "Tell them it was corrected" : "Tell them it was corrected (notifications are off)"} />
      )}
      <div style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
        <Button disabled={!changed || !title.trim() || save.isPending} onClick={() => save.mutate()}>Save correction</Button>
        <Button variant="ghost" disabled={act.isPending} onClick={() => act.mutate(withdrawn ? "restore" : "withdraw")}>{withdrawn ? "Restore" : "Withdraw"}</Button>
        {!withdrawn && notifyEnabled && <Button variant="ghost" disabled={act.isPending} onClick={() => act.mutate("notify")}>Tell them now</Button>}
      </div>
      {msg && <InlineAlert tone="success">{msg}</InlineAlert>}
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
    </div>
  );
}
