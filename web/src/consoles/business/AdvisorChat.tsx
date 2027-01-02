import { useEffect, useRef, useState } from "react";
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { PanelLeftClose, PanelLeftOpen, Plus, Send, Trash2, X as XIcon } from "lucide-react";
import {
  api,
  type AdvisorAskContext,
  type AdvisorChatMessage,
  type AdvisorEvidence,
  type AdvisorNotifyPref,
  type AdvisorProposal,
  type DemoContext,
} from "../../api/client";
import { Button, Drawer, EmptyState, ErrorState, IconButton, InlineAlert, LoadingState, RichText, SearchInput, Select, TextInput, Textarea, useConfirm, Txt } from "../../ui";
import { InsightsList } from "./InsightsWidget";
import { downloadBlob } from "./blobUtils";

const CONVERSATIONS_COLLAPSED_KEY = "mvx.advisor.conversations.collapsed";

// The AI Advisor's chat (docs/ADVISOR_FORECASTING_PLAN.md, stage 7): the
// person's own conversations in the model they are in. Every figure an
// answer gives was read by the Advisor as them, and each answer lists what it
// read.

const TOOL_WORDS: Record<string, string> = {
  list_grids: "Listed the grids", describe_grid: "Read a grid's metrics", list_members: "Looked up members",
  query_grid: "Read values", compare_grid: "Compared values", list_tables: "Listed the tables", query_records: "Read records",
  list_dashboards: "Listed the dashboards", describe_dashboard: "Read a dashboard", list_workflows: "Listed the workflows",
  describe_workflow: "Read a workflow", search_documents: "Searched the documents", read_document: "Read a document",
  calculate: "Calculated", remember: "Noted for later",
  list_algorithms: "Listed the algorithms", run_forecast: "Ran a forecast", forecast_result: "Read a forecast",
  create_scenario: "Added a scenario", record_insight: "Kept a finding", propose_values: "Proposed values", propose_action: "Recommended an action",
  list_optimisations: "Listed the optimisations", run_optimisation: "Ran an optimisation", optimisation_result: "Read an optimisation",
  research: "Searched the web", notify: "Sent a notification", suggest_preference: "Suggested a preference",
};

function when(iso: string): string {
  const d = new Date(iso);
  return d.toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });
}

function contextLabel(c?: AdvisorAskContext | null): string {
  if (!c) return "";
  return [c.widget, c.dashboard].filter(Boolean).join(" · ");
}

/** The findings list asked for from a notification: why a finding could not be
 * opened, if it could not, and the one to show first. */
export interface FindingsRequest {
  notice?: string;
  focus?: string;
}

export function AdvisorChat({ ctx, ask, onAskUsed, findings, onFindingsUsed, onOpenFinding }: {
  ctx: DemoContext; ask?: AdvisorAskContext | null; onAskUsed?: () => void;
  findings?: FindingsRequest | null; onFindingsUsed?: () => void; onOpenFinding?: (id: string) => void;
}) {
  const qc = useQueryClient();
  const modelId = ctx.model_id;
  const state = useQuery({ queryKey: ["advisor-chat", modelId], queryFn: () => api.getAdvisorChat(modelId), refetchInterval: 30000 });
  // Search: a title or any message holding the text. Only the list is
  // narrowed; the open conversation stays open.
  const [search, setSearch] = useState("");
  const [q, setQ] = useState("");
  useEffect(() => {
    const t = setTimeout(() => setQ(search.trim()), 250);
    return () => clearTimeout(t);
  }, [search]);
  const found = useQuery({ queryKey: ["advisor-chat", modelId, "search", q], queryFn: () => api.getAdvisorChat(modelId, q),
    enabled: q !== "", placeholderData: keepPreviousData });
  const [convId, setConvId] = useState<string | null>(null);
  // Asked from a widget: a new conversation, about it.
  const [askSeen, setAskSeen] = useState<AdvisorAskContext | null>(null);
  if (ask && ask !== askSeen) {
    setAskSeen(ask);
    setConvId(null);
  }
  const [memoryOpen, setMemoryOpen] = useState(false);
  // The conversation list folds to a rail, as the AI Developer's sessions
  // do; the choice is remembered in this browser.
  const [collapsed, setCollapsedState] = useState(() => {
    try { return localStorage.getItem(CONVERSATIONS_COLLAPSED_KEY) === "1"; } catch { return false; }
  });
  const setCollapsed = (on: boolean) => {
    setCollapsedState(on);
    try { localStorage.setItem(CONVERSATIONS_COLLAPSED_KEY, on ? "1" : "0"); } catch { /* not remembered */ }
  };
  // A notification's findings: the list opens, with its note.
  const [findingsOpen, setFindingsOpen] = useState(false);
  const [findingsSeen, setFindingsSeen] = useState<FindingsRequest | null>(null);
  if (findings && findings !== findingsSeen) {
    setFindingsSeen(findings);
    setFindingsOpen(true);
  }
  // Taken: the console forgets it, so it opens once.
  useEffect(() => {
    if (findingsSeen) onFindingsUsed?.();
  }, [findingsSeen]); // eslint-disable-line react-hooks/exhaustive-deps
  const { confirm, confirmElement } = useConfirm();
  const conversations = state.data?.conversations ?? [];
  // A conversation of another model is not this page's: start from the newest.
  const current = convId && conversations.some((c) => c.id === convId) ? convId : null;

  const remove = useMutation({
    mutationFn: (id: string) => api.deleteAdvisorConversation(id),
    onSuccess: (_, id) => {
      if (id === current) setConvId(null);
      void qc.invalidateQueries({ queryKey: ["advisor-chat", modelId] });
    },
  });

  if (state.isLoading) return <LoadingState label="Opening the AI Advisor…" />;
  if (state.error) return <ErrorState message={(state.error as Error).message} />;
  const st = state.data!;

  return (
    <div className={["mvx-advisor", collapsed ? "mvx-advisor--collapsed" : ""].join(" ")}>
      {collapsed ? (
        <aside className="mvx-advisor__rail" aria-label="Conversations">
          <IconButton size={30} aria-label="Show the conversations" title="Show the conversations" aria-expanded={false} onClick={() => setCollapsed(false)}>
            <PanelLeftOpen size={16} />
          </IconButton>
          <IconButton size={30} aria-label="New conversation" title="New conversation" disabled={!st.ready && conversations.length === 0} onClick={() => setConvId(null)}>
            <Plus size={16} />
          </IconButton>
        </aside>
      ) : (
      <aside className="mvx-advisor__list" aria-label="Conversations">
        <div className="mvx-advisor__list-head">
          <span>Conversations</span>
          <IconButton size={26} aria-label="Hide the conversations" title="Hide the conversations" aria-expanded onClick={() => setCollapsed(true)}>
            <PanelLeftClose size={14} />
          </IconButton>
        </div>
        <Button variant="primary" size="sm" onClick={() => setConvId(null)} disabled={!st.ready && conversations.length === 0}>
          <Plus size={14} /> New conversation
        </Button>
        {conversations.length > 0 && (
          <SearchInput value={search} onChange={(e) => setSearch(e.target.value)} placeholder="Search conversations"
            aria-label="Search conversations" maxLength={200} />
        )}
        <div className="mvx-advisor__convs">
          {q !== "" && found.data && found.data.conversations.length === 0 && (
            <div className="mvx-muted mvx-advisor__conv-none">No conversation holds “{q}”.</div>
          )}
          {(q !== "" ? found.data?.conversations ?? [] : conversations).map((c) => (
            <div key={c.id} className={["mvx-advisor__conv", c.id === current ? "mvx-advisor__conv--on" : ""].join(" ")}>
              <button type="button" className="mvx-advisor__conv-open" onClick={() => setConvId(c.id)}>
                <span className="mvx-advisor__conv-title">{c.title || "New conversation"}</span>
                {q !== "" && c.match && <span className="mvx-advisor__conv-match">{c.match}</span>}
                <span className="mvx-advisor__conv-when">{when(c.updated_at)}</span>
              </button>
              <IconButton size={24} aria-label={`Delete ${c.title || "conversation"}`} title="Delete"
                onClick={() => confirm({ title: "Delete this conversation?", body: "Its messages and what the AI Advisor read for them are deleted.",
                  confirmLabel: "Delete", destructive: true, onConfirm: () => remove.mutate(c.id) })}>
                <Trash2 size={13} />
              </IconButton>
            </div>
          ))}
        </div>
        <Button variant="ghost" size="sm" onClick={() => { setFindingsSeen(null); setFindingsOpen(true); }}>Your findings</Button>
        <Button variant="ghost" size="sm" onClick={() => setMemoryOpen(true)}>What it keeps about you</Button>
      </aside>
      )}
      <section className="mvx-advisor__main">
        {!st.ready && <InlineAlert tone="info">{st.reason}</InlineAlert>}
        <Thread key={current ?? "new"} modelId={modelId} convId={current} ready={st.ready} provider={st.provider}
          ask={ask} onAskUsed={onAskUsed}
          onCreated={(id) => { setConvId(id); void qc.invalidateQueries({ queryKey: ["advisor-chat", modelId] }); }} />
      </section>
      <MemoryDrawer open={memoryOpen} onClose={() => setMemoryOpen(false)} modelId={modelId} />
      <FindingsDrawer open={findingsOpen} onClose={() => setFindingsOpen(false)} modelId={modelId}
        notice={findingsSeen?.notice} focus={findingsSeen?.focus} onOpen={onOpenFinding} />
      {confirmElement}
    </div>
  );
}

function Thread({ modelId, convId, ready, provider, ask, onAskUsed, onCreated }: {
  modelId: string; convId: string | null; ready: boolean; provider: string;
  ask?: AdvisorAskContext | null; onAskUsed?: () => void; onCreated: (id: string) => void;
}) {
  const qc = useQueryClient();
  const [text, setText] = useState("");
  const [about, setAbout] = useState<AdvisorAskContext | null>(ask ?? null);
  const [error, setError] = useState("");
  const endRef = useRef<HTMLDivElement>(null);
  // A widget's "Ask the AI Advisor" arriving while the page is open.
  const [seenAsk, setSeenAsk] = useState<AdvisorAskContext | null>(null);
  if (ask && ask !== seenAsk) {
    setSeenAsk(ask);
    setAbout(ask);
  }
  useEffect(() => { if (ask) onAskUsed?.(); }, [ask, onAskUsed]);
  const thread = useQuery({
    queryKey: ["advisor-thread", convId],
    queryFn: () => api.getAdvisorConversation(convId!),
    enabled: !!convId,
    refetchInterval: (q) => (q.state.data?.messages.some((m) => m.status === "pending") ? 1000 : false),
  });
  const messages = thread.data?.messages ?? [];
  const pending = messages.some((m) => m.status === "pending");
  useEffect(() => { endRef.current?.scrollIntoView({ block: "end" }); }, [messages.length, pending]);

  const send = useMutation({
    mutationFn: async () => {
      let id = convId;
      if (!id) id = (await api.createAdvisorConversation(modelId)).id;
      const out = await api.postAdvisorMessage(id, text.trim(), about);
      return { id, out };
    },
    onSuccess: ({ id, out }) => {
      setText("");
      setAbout(null);
      setError("");
      qc.setQueryData(["advisor-thread", id], out);
      if (id !== convId) onCreated(id);
      else void qc.invalidateQueries({ queryKey: ["advisor-chat", modelId] });
    },
    onError: (e: Error) => setError(e.message),
  });
  const canSend = ready && !pending && !send.isPending && text.trim().length > 0;

  return (
    <div className="mvx-advisor__thread">
      <div className="mvx-advisor__messages">
        {messages.length === 0 && (
          <EmptyState title="Ask about your model"
            label={`It reads the model as you may see it and shows what it read. What you write is sent to ${provider === "anthropic" ? "Anthropic" : provider === "" ? "the AI provider" : provider === "openai" ? "OpenAI" : provider} to answer.`} />
        )}
        {messages.map((m) => <Message key={m.id} m={m} modelId={modelId} />)}
        <div ref={endRef} />
      </div>
      <form className="mvx-advisor__compose" onSubmit={(e) => { e.preventDefault(); if (canSend) send.mutate(); }}>
        {about && (
          <div className="mvx-advisor__about">
            About: {contextLabel(about) || "a widget"}
            <IconButton size={22} aria-label="Ask without it" onClick={() => setAbout(null)}><XIcon size={12} /></IconButton>
          </div>
        )}
        {error && <InlineAlert tone="danger">{error}</InlineAlert>}
        <div className="mvx-advisor__input">
          <Textarea value={text} rows={2} maxLength={8000} placeholder={ready ? "Ask the AI Advisor…" : ""} disabled={!ready}
            aria-label="Your message"
            onChange={(e) => setText(e.target.value)}
            onKeyDown={(e) => { if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); if (canSend) send.mutate(); } }} />
          <Button type="submit" variant="primary" disabled={!canSend} aria-label="Send"><Send size={15} /></Button>
        </div>
      </form>
    </div>
  );
}

function Message({ m, modelId }: { m: AdvisorChatMessage; modelId: string }) {
  const [open, setOpen] = useState(false);
  if (m.role === "user") {
    return (
      <div className="mvx-advisor__msg mvx-advisor__msg--user">
        {m.context && <div className="mvx-advisor__msg-about">About: {contextLabel(m.context)}</div>}
        <div style={{ whiteSpace: "pre-wrap" }}>{m.content}</div>
      </div>
    );
  }
  if (m.status === "pending") {
    return <div className="mvx-advisor__msg mvx-advisor__msg--pending" aria-live="polite">{m.progress?.step ?? "Waiting to start"}…</div>;
  }
  return (
    <div className={["mvx-advisor__msg", `mvx-advisor__msg--${m.status}`].join(" ")}>
      {m.status === "done" ? <RichText text={m.content} /> : <div>{m.content}</div>}
      {m.status === "done" && (
        <div className="mvx-advisor__msg-foot">
          <span>{when(m.created_at)}</span>
          {m.evidence > 0 && (
            <button type="button" className="mvx-link-button" aria-expanded={open} onClick={() => setOpen(!open)}>
              {open ? "Hide what it read" : `What it read (${m.evidence})`}
            </button>
          )}
          <AnswerFeedback m={m} modelId={modelId} />
        </div>
      )}
      {open && <EvidenceList messageId={m.id} />}
      {(m.proposals ?? []).map((p) => <ProposalCard key={p.id} p={p} />)}
    </div>
  );
}

/** Helpful or not, with why and what it should have said (MEM-02): the AI
 * Advisor fits its later advice to it, for this person alone. */
function AnswerFeedback({ m, modelId }: { m: AdvisorChatMessage; modelId: string }) {
  const qc = useQueryClient();
  const [asking, setAsking] = useState(false);
  const [why, setWhy] = useState(m.feedback?.reason ?? "");
  const [should, setShould] = useState(m.feedback?.correction ?? "");
  const give = useMutation({
    mutationFn: (v: { verdict: "helpful" | "not_helpful"; reason?: string; correction?: string }) =>
      api.giveAdvisorFeedback(modelId, m.id, v.verdict, v.reason, v.correction),
    onSuccess: () => { setAsking(false); void qc.invalidateQueries({ queryKey: ["advisor-thread"] }); },
  });
  const verdict = m.feedback?.verdict;
  return (
    <>
      <button type="button" className="mvx-link-button" aria-pressed={verdict === "helpful"} disabled={give.isPending}
        onClick={() => give.mutate({ verdict: "helpful" })}>{verdict === "helpful" ? "Helpful ✓" : "Helpful"}</button>
      <button type="button" className="mvx-link-button" aria-pressed={verdict === "not_helpful"} aria-expanded={asking}
        onClick={() => setAsking(!asking)}>{verdict === "not_helpful" ? "Not helpful ✓" : "Not helpful"}</button>
      {asking && (
        <form className="mvx-advisor__feedback" onSubmit={(e) => { e.preventDefault(); give.mutate({ verdict: "not_helpful", reason: why.trim(), correction: should.trim() }); }}>
          <TextInput value={why} maxLength={1000} placeholder="Why? (optional)" aria-label="Why" onChange={(e) => setWhy(e.target.value)} />
          <Textarea value={should} rows={2} maxLength={2000} placeholder="What should it have said? (optional)" aria-label="What it should have said"
            onChange={(e) => setShould(e.target.value)} />
          <Button type="submit" size="sm" disabled={give.isPending}>Send</Button>
        </form>
      )}
      {give.error && <span className="mvx-muted">{(give.error as Error).message}</span>}
    </>
  );
}

const NUM = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 });
const STATUS_WORD: Record<AdvisorProposal["status"], string> = {
  proposed: "Waiting for you", applied: "Applied", rejected: "Rejected", stale: "Out of date", failed: "Not applied",
};

/** A proposal under the answer that made it: the exact cells with their value
 * now and proposed, for the person to approve or reject (ACT-03). */
export function ProposalCard({ p }: { p: AdvisorProposal }) {
  const qc = useQueryClient();
  const [note, setNote] = useState("");
  const [why, setWhy] = useState("");
  const act = useMutation({
    mutationFn: (a: "approve" | "reject" | "done" | "reverse") => api.actOnAdvisorProposal(p.id, a, a === "reverse" ? undefined : why.trim() || undefined),
    onSuccess: (r) => {
      setNote(r.note);
      void qc.invalidateQueries({ queryKey: ["advisor-thread"] });
      void qc.invalidateQueries({ queryKey: ["advisor-insights"] });
    },
    onError: (e: Error) => setNote(e.message),
  });
  const values = p.kind === "values";
  const run = p.kind === "run";
  // The cells fold (owner, 2027-01-01): a saved forecast or plan is 150 of
  // them; a short proposal shows them at once.
  const [showCells, setShowCells] = useState(p.cells.length <= 6);
  const changing = p.cells.filter((c) => c.clear ? c.before != null : c.before == null || c.before !== c.after).length;
  return (
    <div className={`mvx-advisor__proposal mvx-advisor__proposal--${p.status}`}>
      <div className="mvx-advisor__proposal-head">
        <strong>{p.title}</strong>
        <span className="mvx-advisor__proposal-status">
          {values ? "Proposed change" : run ? "Proposed run" : "Recommendation"} · {run && p.status === "applied" ? "Started" : STATUS_WORD[p.status]}
        </span>
      </div>
      {p.reason && <RichText text={p.reason} />}
      {values && (
        <CellFiles p={p} onError={setNote}>
          <button type="button" className="mvx-link-button" aria-expanded={showCells} onClick={() => setShowCells(!showCells)}>
            {showCells ? "Hide the cells" : `Show the cells (${p.cells.length})`}
          </button>
          <span className="mvx-muted">{changing === p.cells.length ? "all of them change" : `${changing} of them change`}</span>
        </CellFiles>
      )}
      {values && showCells && (
        <table className="mvx-advisor__proposal-cells">
          <thead><tr><th>Cell</th><th>Now</th><th>Proposed</th></tr></thead>
          <tbody>
            {p.cells.slice(0, 50).map((c, i) => (
              <tr key={i}><td>{c.label}</td><td>{c.before == null ? "blank" : NUM.format(c.before)}</td><td>{c.clear ? "blank" : NUM.format(c.after)}</td></tr>
            ))}
          </tbody>
        </table>
      )}
      {values && showCells && p.cells.length > 50 && <CellFiles p={p} onError={setNote} more={p.cells.length - 50} />}
      {p.assumptions.length > 0 && (
        <ul className="mvx-advisor__proposal-list">{p.assumptions.map((a, i) => <li key={i}>Assumes: {a}</li>)}</ul>
      )}
      {p.effect && <div>Effect: {p.effect}</div>}
      {p.error && !(note && note.includes(p.error)) && <div className="mvx-muted">{p.error}</div>}
      {note && <div className="mvx-muted" aria-live="polite">{note}</div>}
      {p.status === "proposed" && (
        <TextInput value={why} maxLength={1000} placeholder="Why? (optional, helps the AI Advisor)" aria-label="Why"
          onChange={(e) => setWhy(e.target.value)} />
      )}
      <div className="mvx-advisor__proposal-actions">
        {p.status === "proposed" && (values || run) && (
          <>
            <Button size="sm" variant="primary" disabled={act.isPending} onClick={() => act.mutate("approve")}>Approve</Button>
            <Button size="sm" disabled={act.isPending} onClick={() => act.mutate("reject")}>Reject</Button>
          </>
        )}
        {p.status === "proposed" && !values && (
          <>
            <Button size="sm" disabled={act.isPending} onClick={() => act.mutate("done")}>Done</Button>
            <Button size="sm" variant="ghost" disabled={act.isPending} onClick={() => act.mutate("reject")}>Dismiss</Button>
          </>
        )}
        {p.status === "applied" && values && (
          <Button size="sm" variant="ghost" disabled={act.isPending} onClick={() => act.mutate("reverse")}>Undo</Button>
        )}
      </div>
    </div>
  );
}

/** A value proposal's cells as a file, CSV or Excel: above the table, and
 *  again under it when the card shows only the first 50 (owner, 2027-01-01). */
function CellFiles({ p, onError, more, children }: { p: AdvisorProposal; onError: (m: string) => void; more?: number; children?: React.ReactNode }) {
  return (
    <div className="mvx-advisor__proposal-files">
      {children}
      {more ? <span className="mvx-muted">and {more} more cells, in the file:</span> : <span className="mvx-muted" aria-hidden="true">·</span>}
      {(["csv", "xlsx"] as const).map((f) => (
        <button key={f} type="button" className="mvx-link-button"
          onClick={() => api.downloadAdvisorProposalCells(p.id, f).then(({ blob, filename }) => downloadBlob(blob, filename)).catch((e: Error) => onError(e.message))}>
          {f === "csv" ? "Download CSV" : "Download Excel"}
        </button>
      ))}
    </div>
  );
}

type Named = { name?: string; label?: string; member_label?: string; member_code?: string };

/** What one reading was about, in the model's own names where its result has them. */
function argsSummary(e: AdvisorEvidence): string {
  const r = (e.result ?? {}) as {
    source?: Named; metrics?: Named[]; filters?: Named[]; metric?: string; combinations?: number; learnt_from?: string;
    name?: string; title?: string; reused?: string;
  };
  const parts: string[] = [];
  if (e.tool === "run_forecast" && r.metric) {
    parts.push(`${r.metric}, ${r.combinations ?? 0} combinations, learnt from ${r.learnt_from ?? ""}`);
    if (r.reused) parts.push("reused");
  } else if (r.source?.name || r.metrics?.length) {
    if (r.source?.name) parts.push(r.source.name);
    if (r.metrics?.length) parts.push(r.metrics.map((m) => m.name ?? m.label ?? "").filter(Boolean).join(", "));
    if (r.filters?.length) parts.push(r.filters.map((f) => f.member_label ?? f.member_code ?? "").filter(Boolean).join(", "));
  } else if (r.name || r.title) {
    parts.push(r.name ?? r.title ?? "");
  }
  if (parts.length === 0) {
    for (const [k, v] of Object.entries(e.arguments ?? {})) {
      if (v == null || v === "") continue;
      if (k === "expression" || k === "query" || k === "search" || k === "what" || k === "text") parts.push(String(v));
      else if (k === "filters" && typeof v === "object") parts.push(Object.values(v as Record<string, string>).flat().join(", "));
    }
  }
  return parts.filter(Boolean).join(" · ");
}

function EvidenceList({ messageId }: { messageId: string }) {
  const q = useQuery({ queryKey: ["advisor-evidence", messageId], queryFn: () => api.getAdvisorEvidence(messageId) });
  if (q.isLoading) return <LoadingState />;
  if (q.error) return <ErrorState message={(q.error as Error).message} />;
  return (
    <ol className="mvx-advisor__evidence">
      {(q.data?.evidence ?? []).map((e) => (
        <li key={e.seq}>
          <span>{TOOL_WORDS[e.tool] ?? "Used a tool"}</span>
          {argsSummary(e) && <span className="mvx-advisor__evidence-args">{argsSummary(e)}</span>}
          {e.error && <span className="mvx-advisor__evidence-error">{e.error}</span>}
          <span className="mvx-advisor__evidence-at">{when(e.at)}</span>
        </li>
      ))}
    </ol>
  );
}

/** The person's findings in this model, and how they hear of new ones. */
function FindingsDrawer({ open, onClose, modelId, notice, focus, onOpen }: {
  open: boolean; onClose: () => void; modelId: string; notice?: string; focus?: string; onOpen?: (id: string) => void;
}) {
  return (
    <Drawer open={open} onClose={onClose} title="Your findings" width={560}>
      <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
        {notice && <InlineAlert tone="warning">{notice}</InlineAlert>}
        <NotifyChoice modelId={modelId} />
        {open && (
          <InsightsList modelId={modelId} metricIds={[]} filters={{}} title="Kept for you in this model" focusId={focus}
            onOpen={onOpen ? (i) => { onClose(); onOpen(i.id); } : undefined} />
        )}
      </div>
    </Drawer>
  );
}

const HOURS = Array.from({ length: 24 }, (_, h) => h);

/** How the person hears of the AI Advisor's findings here (UX-03), once a
 * developer has turned notifications on in the model. */
function NotifyChoice({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["advisor-notify-pref", modelId], queryFn: () => api.getAdvisorNotifyPref(modelId) });
  const set = useMutation({
    mutationFn: (b: { delivery: AdvisorNotifyPref["delivery"]; digest_hour: number; time_zone: string }) => api.setAdvisorNotifyPref(modelId, b),
    onSuccess: (d) => qc.setQueryData(["advisor-notify-pref", modelId], d),
  });
  const p = q.data;
  if (!p?.notify_enabled) return null;
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  const save = (delivery: AdvisorNotifyPref["delivery"], hour: number) => set.mutate({ delivery, digest_hour: hour, time_zone: zone });
  return (
    <div style={{ display: "flex", gap: 8, alignItems: "center", flexWrap: "wrap" }}>
      <span>Tell me of new findings</span>
      <Select value={p.delivery} aria-label="How you hear of new findings" disabled={set.isPending} style={{ width: 160 }}
        onChange={(e) => save(e.target.value as AdvisorNotifyPref["delivery"], p.digest_hour)}>
        <option value="now">as they happen</option>
        <option value="digest">once a day</option>
        <option value="off">never</option>
      </Select>
      {p.delivery === "digest" && (
        <>
          <span>at</span>
          <Select value={String(p.digest_hour)} aria-label="Hour of the daily digest" disabled={set.isPending} style={{ width: 96 }}
            onChange={(e) => save("digest", Number(e.target.value))}>
            {HOURS.map((h) => <option key={h} value={h}>{String(h).padStart(2, "0")}:00</option>)}
          </Select>
          <span className="mvx-muted">{p.time_zone}</span>
        </>
      )}
      {set.error && <InlineAlert tone="danger">{(set.error as Error).message}</InlineAlert>}
    </div>
  );
}

const FEEDBACK_WORD: Record<string, string> = {
  helpful: "Helpful", not_helpful: "Not helpful", approved: "You approved", rejected: "You rejected",
  acknowledged: "You acknowledged", dismissed: "You dismissed", resolved: "You resolved",
};

function MemoryDrawer({ open, onClose, modelId }: { open: boolean; onClose: () => void; modelId: string }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["advisor-memory", modelId], queryFn: () => api.getAdvisorMemory(modelId), enabled: open });
  const [kind, setKind] = useState("objective");
  const [text, setText] = useState("");
  const [editing, setEditing] = useState<{ id: string; text: string } | null>(null);
  const [error, setError] = useState("");
  const refresh = () => qc.invalidateQueries({ queryKey: ["advisor-memory", modelId] });
  const act = useMutation({
    mutationFn: (f: () => Promise<unknown>) => f(),
    onSuccess: () => { setError(""); void refresh(); },
    onError: (e: Error) => setError(e.message),
  });
  const all = q.data?.memory ?? [];
  const suggested = all.filter((m) => m.state === "suggested");
  const declined = all.filter((m) => m.state === "declined");
  const items = all.filter((m) => m.state === "active" || m.state === "stopped");
  const feedback = q.data?.feedback ?? [];
  return (
    <Drawer open={open} onClose={onClose} title="What the AI Advisor keeps about you" width={520}>
      <p className="mvx-muted" style={{ marginTop: 0 }}>Only you and your AI Advisor in this model read it.</p>
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
      {q.isLoading && <LoadingState />}
      {suggested.length > 0 && (
        <>
          <strong style={{ display: "block", margin: "12px 0 4px" }}>Suggested from your feedback</strong>
          <ul className="mvx-advisor__memory">
            {suggested.map((m) => (
              <li key={m.id}>
                <span>{m.text}{m.why && <span className="mvx-muted" style={{ display: "block", fontSize: 12 }}>Why: {m.why}</span>}</span>
                <span className="mvx-advisor__memory-actions">
                  <Button size="sm" variant="primary" onClick={() => act.mutate(() => api.updateAdvisorMemory(m.id, { state: "active" }))}>Keep</Button>
                  <Button size="sm" variant="ghost" onClick={() => act.mutate(() => api.updateAdvisorMemory(m.id, { state: "declined" }))}>No</Button>
                </span>
              </li>
            ))}
          </ul>
        </>
      )}
      {items.length === 0 && !q.isLoading && <p className="mvx-muted">Nothing yet.</p>}
      <ul className="mvx-advisor__memory">
        {items.map((m) => (
          <li key={m.id} className={m.state === "stopped" ? "mvx-advisor__memory--stopped" : undefined}>
            <span className="mvx-advisor__memory-kind">{m.kind_name}<Txt>{m.state === "stopped" ? " (stopped)" : ""}</Txt></span>
            {editing?.id === m.id ? (
              <form onSubmit={(e) => { e.preventDefault(); act.mutate(() => api.updateAdvisorMemory(m.id, { text: editing.text })); setEditing(null); }}>
                <Textarea value={editing.text} rows={2} maxLength={2000} aria-label="Text" onChange={(e) => setEditing({ id: m.id, text: e.target.value })} />
                <Button type="submit" size="sm" variant="primary">Save</Button>
                <Button type="button" size="sm" variant="ghost" onClick={() => setEditing(null)}>Cancel</Button>
              </form>
            ) : (
              <span>{m.text}</span>
            )}
            {editing?.id !== m.id && (
              <span className="mvx-advisor__memory-actions">
                <Button size="sm" variant="ghost" onClick={() => setEditing({ id: m.id, text: m.text })}>Correct</Button>
                {m.kind === "follow_up" && (
                  <Button size="sm" variant="ghost" onClick={() => act.mutate(() => api.updateAdvisorMemory(m.id, { state: m.state === "stopped" ? "active" : "stopped" }))}>
                    {m.state === "stopped" ? "Restart" : "Stop"}
                  </Button>
                )}
                <Button size="sm" variant="ghost" onClick={() => act.mutate(() => api.deleteAdvisorMemory(m.id))}>Remove</Button>
              </span>
            )}
          </li>
        ))}
      </ul>
      {feedback.length > 0 && (
        <>
          <strong style={{ display: "block", margin: "12px 0 4px" }}>What you thought of its advice</strong>
          <ul className="mvx-advisor__memory">
            {feedback.map((f) => (
              <li key={f.id}>
                <span>
                  {FEEDBACK_WORD[f.verdict]}<Txt>{f.about && `: ${f.about}`}</Txt>
                  {(f.reason || f.correction) && (
                    <span className="mvx-muted" style={{ display: "block", fontSize: 12 }}>
                      <Txt>{f.reason && `Why: ${f.reason}`}</Txt><Txt>{f.reason && f.correction && " · "}</Txt><Txt>{f.correction && `It should have said: ${f.correction}`}</Txt>
                    </span>
                  )}
                </span>
                <span className="mvx-advisor__memory-actions">
                  <Button size="sm" variant="ghost" onClick={() => act.mutate(() => api.deleteAdvisorFeedback(f.id))}>Remove</Button>
                </span>
              </li>
            ))}
          </ul>
        </>
      )}
      {declined.length > 0 && (
        <>
          <strong style={{ display: "block", margin: "12px 0 4px" }}>Suggestions you declined</strong>
          <ul className="mvx-advisor__memory">
            {declined.map((m) => (
              <li key={m.id} className="mvx-advisor__memory--stopped">
                <span>{m.text}</span>
                <span className="mvx-advisor__memory-actions">
                  <Button size="sm" variant="ghost" onClick={() => act.mutate(() => api.deleteAdvisorMemory(m.id))}>Forget</Button>
                </span>
              </li>
            ))}
          </ul>
        </>
      )}
      {(q.data?.names ?? []).length > 0 && (
        <>
          <strong style={{ display: "block", margin: "12px 0 4px" }}>Outside names you answered</strong>
          <ul className="mvx-advisor__memory">
            {(q.data?.names ?? []).map((n) => (
              <li key={n.id}>
                <span>“{n.external}” {n.status === "confirmed" ? "is" : "is not"} {n.label}<Txt>{n.dimension ? ` (${n.dimension})` : ""}</Txt></span>
                <span className="mvx-advisor__memory-actions">
                  <Button size="sm" variant="ghost" onClick={() => act.mutate(() => api.deleteAdvisorName(n.id))}>Remove</Button>
                </span>
              </li>
            ))}
          </ul>
        </>
      )}
      <form className="mvx-advisor__memory-add" onSubmit={(e) => {
        e.preventDefault();
        if (!text.trim()) return;
        act.mutate(() => api.addAdvisorMemory(modelId, kind, text.trim()));
        setText("");
      }}>
        <Select value={kind} aria-label="Kind" onChange={(e) => setKind(e.target.value)}>
          {(q.data?.kinds ?? []).map((k) => <option key={k.id} value={k.id}>{k.name}</option>)}
        </Select>
        <Textarea value={text} rows={2} maxLength={2000} placeholder="Add something it should keep in mind" aria-label="New item"
          onChange={(e) => setText(e.target.value)} />
        <Button type="submit" size="sm" disabled={!text.trim()}>Add</Button>
      </form>
    </Drawer>
  );
}
