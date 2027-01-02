import { useCallback, useContext, useEffect, useRef, useState } from "react";
import { firstParagraph } from "../firstParagraph";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Globe, Sparkles } from "lucide-react";
import { api, type AdvisorInsight, type DashboardWidget, type DemoContext } from "../../api/client";
import { DashboardContextSyncContext, useFollowsBar } from "../dashboardContextSync";
import { Button, EmptyState, ErrorState, LoadingState, RichText, TextInput, Txt } from "../../ui";
import { ProposalCard } from "./AdvisorChat";
import { askAdvisor } from "./askAdvisor";
import { FOCUS_INSIGHT_EVENT, peekInsightFocus } from "./insightFocus";
import { INSIGHT_KINDS, kindOf } from "../insightKinds";


/** A finding's text: what it means first (its implication), then the
 *  evidence. The list shows the first under the title (owner, 2027-01-01:
 *  "there must be more specific hypothesis or conclusions"). */
function splitBody(body: string): { lead: string; rest: string } {
  const lead = firstParagraph(body);
  return { lead, rest: body.trim().slice(lead.length).trim() };
}

/** The AI Advisor's insights for the person viewing it (UX-02): those about
 * the widget's metrics (all, when it names none) and the dashboard's chosen
 * members, newest first; read, acknowledged, dismissed or resolved here. */
export function InsightsWidget({ widget, ctx }: { widget: DashboardWidget; ctx: DemoContext }) {
  // The dashboard's selector bar alone narrows the list, as it does a
  // Forecast or Optimisation widget: another widget's own selector (a grid's
  // month, at its first member until someone picks one) hid every finding
  // about other months.
  const sync = useContext(DashboardContextSyncContext);
  const bar = new Set(sync?.barDims ?? []);
  const filters = Object.fromEntries(Object.entries(sync?.values ?? {}).filter(([d, code]) => bar.has(d) && !!code));
  useFollowsBar(bar.size > 0);
  // A finding a notification opened: this widget opens it (the list is made
  // again with it as its first open one).
  const [focus, setFocus] = useState<string | null>(() => peekInsightFocus());
  useEffect(() => {
    const on = (e: Event) => setFocus((e as CustomEvent<string>).detail);
    window.addEventListener(FOCUS_INSIGHT_EVENT, on);
    return () => window.removeEventListener(FOCUS_INSIGHT_EVENT, on);
  }, []);
  return (
    <InsightsList key={focus ?? "list"} focusId={focus ?? undefined} modelId={ctx.model_id} metricIds={widget.widget_props?.metric_ids ?? []} filters={filters}
      title={widget.show_title && widget.title ? widget.title : "Insights"}
      research={widget.widget_props?.research?.enabled ? widget.id : undefined}
      onAsk={(i) => askAdvisor({ widget_id: widget.id, widget: `the insight "${i.title}"`, widget_type: "advisor_insights", filters: { ...filters }, insight_id: i.id })} />
  );
}

/** "Look for outside news": an investigation with web research about what
 *  the dashboard shows, for the person (owner, 2027-01-01); its findings
 *  join the list when it ends. */
function ResearchButton({ widgetId, filters }: { widgetId: string; filters: Record<string, string> }) {
  const qc = useQueryClient();
  const [job, setJob] = useState<string | null>(null);
  const start = useMutation({
    mutationFn: () => api.startInsightsResearch(widgetId, filters),
    onSuccess: (r) => setJob(r.job_id),
  });
  const st = useQuery({
    queryKey: ["insights-research", widgetId, job],
    queryFn: () => api.getInsightsResearch(widgetId, job!),
    enabled: !!job,
    refetchInterval: (q) => (q.state.data && ["succeeded", "failed", "cancelled"].includes(q.state.data.status) ? false : 4000),
  });
  const s = st.data;
  const finished = !!s && ["succeeded", "failed", "cancelled"].includes(s.status);
  useEffect(() => {
    if (finished) void qc.invalidateQueries({ queryKey: ["advisor-insights"] });
  }, [finished, qc]);
  const searches = (n: number) => `${n} web ${n === 1 ? "search" : "searches"}`;
  const note = start.error ? (start.error as Error).message
    : !job ? ""
    : !finished || !s ? "Looking outside: about a minute."
    : s.status !== "succeeded" ? `It did not finish: ${s.error || s.status}.`
    : s.kept > 0 ? `Kept ${s.kept} ${s.kept === 1 ? "finding" : "findings"} from ${searches(s.searches)}.`
    : `Nothing material found in ${searches(s.searches)}.`;
  return (
    <span className="mvx-insights__research">
      <Button size="sm" variant="ghost" disabled={start.isPending || (!!job && !finished)} onClick={() => start.mutate()}>
        <Globe size={13} /> Look for outside news
      </Button>
      {note && <span className="mvx-muted" aria-live="polite">{note}</span>}
    </span>
  );
}

/** A person's insights about metricIds (all, when empty) and the members
 * chosen in filters. focusId opens one at once; onOpen, where given, opens
 * the dashboard that shows one. */
export function InsightsList({ modelId, metricIds, filters, title, focusId, onAsk, onOpen, research }: {
  modelId: string; metricIds: string[]; filters: Record<string, string>; title?: string; focusId?: string;
  onAsk?: (i: AdvisorInsight) => void; onOpen?: (i: AdvisorInsight) => void;
  /** The widget whose developer turned outside research on. */
  research?: string;
}) {
  const qc = useQueryClient();
  const [closed, setClosed] = useState(false);
  const [legend, setLegend] = useState(false);
  const [open, setOpen] = useState<string | null>(focusId ?? null);
  // The finding asked for comes into view once, when it is first shown.
  const scrolled = useRef(false);
  const focusRef = useCallback((el: HTMLLIElement | null) => {
    if (el && !scrolled.current) {
      scrolled.current = true;
      el.scrollIntoView({ behavior: "smooth", block: "center" });
    }
  }, []);
  const q = useQuery({
    queryKey: ["advisor-insights", modelId, metricIds.join(","), JSON.stringify(filters), closed],
    queryFn: () => api.getAdvisorInsights(modelId, metricIds, filters, closed),
    refetchInterval: 60_000,
  });
  const [why, setWhy] = useState("");
  const act = useMutation({
    mutationFn: ({ id, a }: { id: string; a: "read" | "acknowledge" | "dismiss" | "resolve" | "reopen" }) =>
      api.actOnAdvisorInsight(id, a, a === "read" || a === "reopen" ? undefined : why.trim() || undefined),
    onSuccess: (_, v) => { if (v.a !== "read") setWhy(""); return qc.invalidateQueries({ queryKey: ["advisor-insights"] }); },
  });
  const mapping = useMutation({
    mutationFn: ({ id, answer }: { id: string; answer: "yes" | "no" }) => api.answerAdvisorMapping(id, answer),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["advisor-insights"] }),
  });
  const list = q.data?.insights ?? [];
  return (
    <div className="mvx-panel mvx-insights">
      <div className="mvx-insights__head">
        <strong>{title ?? "Insights"}</strong>
        <span className="mvx-insights__head-actions">
          {research && <ResearchButton widgetId={research} filters={filters} />}
          <Button size="sm" variant="ghost" aria-expanded={legend} onClick={() => setLegend(!legend)}>What the kinds mean</Button>
          <Button size="sm" variant="ghost" onClick={() => setClosed(!closed)}>{closed ? "Hide closed" : "Show closed"}</Button>
        </span>
      </div>
      {legend && (
        <ul className="mvx-insights__legend">
          {INSIGHT_KINDS.map(k => (
            <li key={k.id}><span className={`mvx-insights__kind mvx-insights__kind--${k.id}`}>{k.label}</span> {k.help}</li>
          ))}
        </ul>
      )}
      {q.isLoading && <LoadingState />}
      {q.error && <ErrorState message={(q.error as Error).message} />}
      {!q.isLoading && list.length === 0 && (
        <EmptyState label="Nothing yet. Findings the AI Advisor keeps for you appear here." />
      )}
      <ul className="mvx-insights__list">
        {list.map((i) => (
          <li key={i.id} className={`mvx-insights__item mvx-insights__item--${i.status}`}
            ref={i.id === focusId ? focusRef : undefined}>
            <button type="button" className="mvx-insights__open" aria-expanded={open === i.id}
              onClick={() => {
                setOpen(open === i.id ? null : i.id);
                if (i.status === "new") act.mutate({ id: i.id, a: "read" });
              }}>
              <span className={`mvx-insights__kind mvx-insights__kind--${i.kind}`} title={kindOf(i.kind)?.help}>{kindOf(i.kind)?.label ?? i.kind}</span>
              <span className="mvx-insights__title">{i.title}</span>
              {i.status === "new" && <span className="mvx-insights__new">New</span>}
              {splitBody(i.body).lead && <span className="mvx-insights__lead">{splitBody(i.body).lead}</span>}
            </button>
            {open === i.id && (
              <div className="mvx-insights__body">
                <span className="mvx-insights__kind-help"><Txt>{kindOf(i.kind)?.label}</Txt><Txt>: </Txt><Txt>{kindOf(i.kind)?.help}</Txt></span>
                {splitBody(i.body).rest && <RichText text={splitBody(i.body).rest} />}
                {(i.sources ?? []).length > 0 && (
                  <ul className="mvx-insights__sources">
                    {(i.sources ?? []).map((s) => (
                      <li key={s.source}>
                        <a href={s.source} target="_blank" rel="noopener noreferrer">{s.title || new URL(s.source).host}</a>
                        {s.published && <span className="mvx-muted"> · {s.published}</span>}
                      </li>
                    ))}
                  </ul>
                )}
                {i.needs_review && (
                  <div className="mvx-insights__review">
                    <span>Is “{i.needs_review}” about {Object.values(i.review_members ?? i.members).flat().map((c) => i.member_names?.[c] ?? c).join(", ") || "these members"}?</span>
                    <Button size="sm" disabled={mapping.isPending} onClick={() => mapping.mutate({ id: i.id, answer: "yes" })}>Yes</Button>
                    <Button size="sm" variant="ghost" disabled={mapping.isPending} onClick={() => mapping.mutate({ id: i.id, answer: "no" })}>No</Button>
                  </div>
                )}
                <div className="mvx-muted" style={{ fontSize: 12 }}>
                  As of {new Date(i.as_of).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}
                  <Txt>{i.added_by && ` · added by ${i.added_by}`}</Txt>
                  <Txt>{i.corrected_by && ` · corrected by ${i.corrected_by}`}</Txt>
                </div>
                {i.proposal && <ProposalCard p={i.proposal} />}
                {i.status !== "resolved" && i.status !== "dismissed" && !i.added_by && (
                  <TextInput className="mvx-insights__why" value={why} maxLength={1000} placeholder="Why? (optional, helps the AI Advisor)"
                    aria-label="Why" onChange={(e) => setWhy(e.target.value)} />
                )}
                <div className="mvx-insights__actions">
                  {(i.status === "new" || i.status === "read") && <Button size="sm" onClick={() => act.mutate({ id: i.id, a: "acknowledge" })}>Acknowledge</Button>}
                  {i.status !== "resolved" && i.status !== "dismissed" && (
                    <>
                      <Button size="sm" onClick={() => act.mutate({ id: i.id, a: "resolve" })}>Resolved</Button>
                      <Button size="sm" variant="ghost" onClick={() => act.mutate({ id: i.id, a: "dismiss" })}>Dismiss</Button>
                    </>
                  )}
                  {(i.status === "resolved" || i.status === "dismissed") && <Button size="sm" variant="ghost" onClick={() => act.mutate({ id: i.id, a: "reopen" })}>Reopen</Button>}
                  {onOpen && <Button size="sm" variant="ghost" onClick={() => onOpen(i)}>Open its dashboard</Button>}
                  {onAsk && (
                    <Button size="sm" variant="ghost" onClick={() => onAsk(i)}>
                      <Sparkles size={13} /> Ask about it
                    </Button>
                  )}
                </div>
              </div>
            )}
          </li>
        ))}
      </ul>
    </div>
  );
}
