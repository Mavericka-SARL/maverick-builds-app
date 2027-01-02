import { useContext, useEffect, useMemo, useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Bar, BarChart, CartesianGrid, Cell, ComposedChart, Legend, Line, ReferenceLine, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import {
  api,
  type ApiError,
  type OptimisationResult,
  type OptimisationShownValue,
  type OptimisationWidgetSetup,
  type ServiceJob,
  type ValueFormat,
} from "../../api/client";
import { Badge, Button, Checkbox, EmptyState, Field, InlineAlert, LoadingState, NumberInput, SearchSelect, Select, Table, Td, TextInput, Th, Tr, Txt } from "../../ui";
import { MoreRows, ResultPanel } from "./ResultPanel";
import { matching, usePaged } from "./resultRows";
import { CHART_COLORS } from "./chartTypes";
import { Step } from "./Step";
import { formatChange, formatValue } from "./metricFormat";
import { planFingerprint } from "./planFingerprint";
import { useBarFilters, withBar } from "./useBarFilters";
import { DashboardContextSyncContext } from "../dashboardContextSync";

// The Optimisation widget (D23 of docs/ADVISOR_FORECASTING_PLAN.md): the
// developer sets the optimisation in the widget; a person narrows its slice
// and changes its limits' numbers where the widget allows, runs it as
// themselves through the Forecasting Engine (a solver of its library), reads the
// solver's status as it is, and saves the plan into its own cells with their
// own rights, as the Forecast widget saves a forecast. No AI is involved.

const STATUS_COLOR: Record<string, "success" | "info" | "danger" | "warning" | "neutral"> = {
  optimal: "success", feasible: "info", infeasible: "danger", unbounded: "warning", infeasible_or_unbounded: "warning",
  no_solution_in_time: "warning",
};
const STATUS_WORD: Record<string, string> = {
  optimal: "Optimal", feasible: "Feasible, not proven optimal", infeasible: "Infeasible", unbounded: "Unbounded",
  infeasible_or_unbounded: "Infeasible or unbounded", no_solution_in_time: "No plan found in time",
};
const OP_WORD: Record<string, string> = { "<=": "at most", ">=": "at least", "=": "exactly" };

/** A number as the console writes it: whole from 1,000, else up to two decimals. */
function num(v: number | null | undefined): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "—";
  return v.toLocaleString(undefined, { maximumFractionDigits: Math.abs(v) >= 1000 ? 0 : 2 });
}

function when(t?: string) {
  return t ? new Date(t).toLocaleString() : "—";
}

function errorText(e: unknown): string {
  const err = e as ApiError;
  const msg = err?.body?.error;
  return typeof msg === "string" ? msg : String(err?.message ?? e);
}

function shown(v: OptimisationShownValue | undefined, cellWord = "its cell's", fmt?: ValueFormat): string {
  if (!v) return "";
  return "value" in v ? formatValue(v.value, fmt) : `${v.metric_label || "a metric"} (${cellWord})`;
}

// How the widget writes its amounts (owner, 2026-12-30): the decision's
// values in its metric's own format; a sum of each value times a metric in
// that metric's currency (units times a margin); times a number, in the
// decision's format; else a plain number.
interface Formats { decision?: ValueFormat; objective?: ValueFormat; limit: (label: string) => ValueFormat | undefined }

function amountFormat(decision: ValueFormat | undefined, coefficient: OptimisationShownValue | undefined): ValueFormat | undefined {
  if (!coefficient || "value" in coefficient) return decision;
  return coefficient.value_format?.format === "currency" ? coefficient.value_format : undefined;
}

function formatsOf(setup: OptimisationWidgetSetup): Formats {
  const decision = setup.decision?.value_format;
  const limits = new Map((setup.limits ?? []).map(l => [l.label, amountFormat(decision, l.coefficient)]));
  return { decision, objective: amountFormat(decision, setup.objective?.coefficient), limit: label => limits.get(label) };
}

function memberDepths(members: { code: string; parent?: string }[]): Map<string, number> {
  const parent = new Map(members.map(m => [m.code, m.parent ?? ""]));
  const depth = new Map<string, number>();
  for (const m of members) {
    let d = 0;
    let p = parent.get(m.code) ?? "";
    const seen = new Set<string>();
    while (p && !seen.has(p)) { seen.add(p); d++; p = parent.get(p) ?? ""; }
    depth.set(m.code, d);
  }
  return depth;
}

export function OptimisationWidget({ widgetId, title }: { widgetId: string; title?: string }) {
  const setupQ = useQuery({ queryKey: ["optimisation-widget", widgetId], queryFn: () => api.optimisationWidgetSetup(widgetId), refetchInterval: 30_000 });
  if (setupQ.isLoading) return <LoadingState />;
  if (setupQ.error) return <InlineAlert tone="danger">{errorText(setupQ.error)}</InlineAlert>;
  if (!setupQ.data) return null;
  return <OptimisationWidgetBody widgetId={widgetId} title={title} setup={setupQ.data} />;
}

/** Whether the person's choices are the ones the run was made with: its slice and its limits' numbers. */
/** Whether the run planned the members chosen: what the charts are about. */
function sameSlice(job: ServiceJob, setup: OptimisationWidgetSetup, filters: Record<string, string[]>): boolean {
  const inp = (job.input ?? {}) as { filters?: Record<string, string[]> };
  for (const f of setup.filters ?? []) {
    const ran = [...(inp.filters?.[f.dimension_id] ?? [])].sort().join(",");
    const now = [...(filters[f.dimension_id] ?? [])].sort().join(",");
    if (ran !== now) return false;
  }
  return true;
}

// The run shown when none planned the members chosen.
const NO_RUN = "-";

function sameAsRun(job: ServiceJob, setup: OptimisationWidgetSetup, filters: Record<string, string[]>, limitValues: Record<string, number>): boolean {
  const inp = (job.input ?? {}) as { filters?: Record<string, string[]>; limits?: { bound?: { value?: number } }[] };
  if (!sameSlice(job, setup, filters)) return false;
  for (const l of setup.limits ?? []) {
    if (!l.adjustable || !l.bound || !("value" in l.bound)) continue;
    const want = limitValues[String(l.index)] ?? l.bound.value;
    if (inp.limits?.[l.index]?.bound?.value !== want) return false;
  }
  return true;
}

function OptimisationWidgetBody({ widgetId, title, setup }: { widgetId: string; title?: string; setup: OptimisationWidgetSetup }) {
  const qc = useQueryClient();
  const runsQ = useQuery({ queryKey: ["optimisation-runs", widgetId], queryFn: () => api.optimisationWidgetRuns(widgetId), enabled: setup.configured });
  const [filters, setFilters] = useState<Record<string, string[]>>(() => {
    const out: Record<string, string[]> = {};
    for (const f of setup.filters ?? []) if (f.default.length) out[f.dimension_id] = f.default;
    return out;
  });
  const [limitValues, setLimitValues] = useState<Record<string, number>>({});
  const [opened, setOpened] = useState("");
  const [startError, setStartError] = useState("");
  const jobId = opened === NO_RUN ? "" : opened || runsQ.data?.runs?.[0]?.id || "";
  const jobQ = useQuery({
    queryKey: ["optimisation-run", widgetId, jobId],
    queryFn: () => api.optimisationWidgetRun(widgetId, jobId),
    enabled: !!jobId,
    refetchInterval: q => (q.state.data && (q.state.data.status === "queued" || q.state.data.status === "running") ? 1000 : false),
  });
  const job = jobQ.data;
  const finished = !!job && (job.status === "succeeded" || job.status === "failed" || job.status === "cancelled");
  useEffect(() => {
    if (finished) void qc.invalidateQueries({ queryKey: ["optimisation-runs", widgetId] });
  }, [finished, qc, widgetId]);
  // The dashboard's selector bar chooses the dimensions it holds, as for
  // every widget; the choices follow the run shown otherwise.
  const bar = useBarFilters(setup.filters ?? []);
  const barKey = JSON.stringify(bar);
  const [barSynced, setBarSynced] = useState<string | null>(null);
  // The charts are always about the members chosen (owner, 2026-12-30, as
  // for the Forecast widget): when they change, this widget's latest run
  // that planned them is shown, else none until one is run. A run opened
  // from the history is shown as it is, with its note.
  const runs = runsQ.data?.runs ?? [];
  const retarget = (next: Record<string, string[]>) => {
    if (!runsQ.data || (job && sameSlice(job, setup, next))) return;
    const match = runs.find(r => r.status !== "failed" && r.status !== "cancelled" && sameSlice(r, setup, next));
    setOpened(match ? match.id : NO_RUN);
  };
  if (barKey !== barSynced) {
    const changed = barSynced !== null;
    setBarSynced(barKey);
    const next = withBar(filters, bar);
    setFilters(next);
    if (changed) retarget(next);
  }
  const chooseFilters = (next: Record<string, string[]>) => { setFilters(next); retarget(next); };
  const [syncedFor, setSyncedFor] = useState("");
  if (job && job.id !== syncedFor) {
    const first = syncedFor === "" && !opened;
    setSyncedFor(job.id);
    const inp = (job.input ?? {}) as { filters?: Record<string, string[]>; limits?: { bound?: { value?: number } }[] };
    const f: Record<string, string[]> = {};
    for (const d of setup.filters ?? []) if (inp.filters?.[d.dimension_id]?.length) f[d.dimension_id] = inp.filters[d.dimension_id];
    setFilters(withBar(f, bar));
    if (first) retarget(withBar(f, bar));
    const lv: Record<string, number> = {};
    for (const l of setup.limits ?? []) {
      const ran = inp.limits?.[l.index]?.bound?.value;
      if (l.adjustable && l.bound && "value" in l.bound && typeof ran === "number" && ran !== l.bound.value) lv[String(l.index)] = ran;
    }
    setLimitValues(lv);
  }

  const start = useMutation({
    mutationFn: () => api.startOptimisationWidgetRun(widgetId, { filters, limit_values: Object.keys(limitValues).length ? limitValues : undefined }),
    onSuccess: j => { setStartError(""); setOpened(j.id); void qc.invalidateQueries({ queryKey: ["optimisation-runs", widgetId] }); },
    onError: e => setStartError(errorText(e)),
  });
  const cancel = useMutation({
    mutationFn: () => api.cancelOptimisationWidgetRun(widgetId, jobId),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["optimisation-run", widgetId, jobId] }),
    onError: e => setStartError(errorText(e)),
  });

  const status = setup.service_status;
  const running = status.state === "running";
  const busy = !!job && (job.status === "queued" || job.status === "running");
  const dec = setup.decision;

  return (
    <div className="mvx-panel" style={{ padding: 14, display: "flex", flexDirection: "column", gap: 12, height: "100%", overflow: "auto" }}
      data-optimisation-run={job?.id ?? ""} data-optimisation-status={job?.status ?? ""}>
      <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
        <strong style={{ fontSize: 15 }}>{title || "Optimisation"}</strong>
        <Badge color={running ? "success" : status.state === "stopped" ? "warning" : "neutral"}>
          {running ? "Forecasting ready" : status.state === "stopped" ? "Forecasting stopped" : "Forecasting not installed"}
        </Badge>
      </div>
      {!setup.configured || !dec ? (
        <EmptyState title="This Optimisation widget is not set up yet" label="A developer of the model sets what it decides, its objective and its limits." />
      ) : (
        <>
          {!running && <InlineAlert tone="warning">{status.message || "Forecasting is not running on this server: optimisations cannot be run now."}</InlineAlert>}
          <Step n={1} title="What it plans" hint="Set by the model's developer.">
            <p style={{ margin: 0, lineHeight: 1.5 }}>
              It sets <strong>{dec.label}</strong><Txt>{dec.integer ? " in whole numbers" : ""}</Txt><Txt>, each at least </Txt>{shown(dec.lower, undefined, dec.value_format)}
              {dec.upper ? <> and at most {shown(dec.upper, undefined, dec.value_format)}</> : null}<Txt>, so that the sum of each value times </Txt>{shown(setup.objective?.coefficient) || "1"} is
              as {setup.objective?.sense === "minimise" ? "small" : "large"} as it can be, within the limits below.
              {(setup.fixed_filters ?? []).length > 0 && (
                <> It plans {(setup.fixed_filters ?? []).map(f => `${f.name} ${f.members.join(", ")}`).join("; ")}.</>
              )}
            </p>
          </Step>
          <Step n={2} title="Your choices"
            hint={(setup.filters ?? []).length || (setup.limits ?? []).some(l => l.adjustable)
              ? "Narrow what it plans, or change a limit's number for this run. Nothing runs until you press Run optimisation."
              : "This optimisation has nothing to choose: run it as it is."}>
            {(setup.filters ?? []).length > 0 && (
              <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(200px, 1fr))", gap: 8 }}>
                {(setup.filters ?? []).map(f => {
                  const depth = memberDepths(f.members);
                  const fromBar = bar[f.dimension_id];
                  if (fromBar) {
                    const label = f.members.find(m => m.code === fromBar.code)?.label ?? fromBar.code;
                    return (
                      <Field key={f.dimension_id} label={f.name} description="From the selector bar">
                        <TextInput aria-label={f.name} disabled value={fromBar.code && fromBar.visible ? label : "All you may see"} onChange={() => {}} />
                      </Field>
                    );
                  }
                  return (
                    <Field key={f.dimension_id} label={f.name}>
                      <SearchSelect ariaLabel={f.name} value={filters[f.dimension_id]?.[0] ?? ""} empty="All you may see"
                        options={f.members.map(m => ({ value: m.code, label: `${"\u00a0\u00a0".repeat(depth.get(m.code) ?? 0)}${m.label}`, hint: m.code }))}
                        onChange={v => {
                          const next = { ...filters };
                          if (v) next[f.dimension_id] = [v]; else delete next[f.dimension_id];
                          chooseFilters(next);
                        }} />
                    </Field>
                  );
                })}
              </div>
            )}
            {(setup.limits ?? []).length > 0 && (
              <Table>
                <thead><Tr><Th>Limit</Th><Th>For each</Th><Th>Sum of each value times</Th><Th>Must be</Th></Tr></thead>
                <tbody>
                  {(setup.limits ?? []).map(l => (
                    <Tr key={l.index}>
                      <Td style={{ whiteSpace: "normal" }}>{l.label}</Td>
                      <Td style={{ whiteSpace: "normal" }}>{l.group_by.join(", ") || "All the cells together"}</Td>
                      <Td style={{ whiteSpace: "normal" }}>{shown(l.coefficient) || "1"}</Td>
                      <Td style={{ whiteSpace: "normal" }}>
                        {OP_WORD[l.op] ?? l.op}{" "}
                        <Txt>{l.adjustable && l.bound && "value" in l.bound ? (
                          <NumberInput aria-label={`${l.label}: bound`} style={{ width: 120, display: "inline-block" }}
                            value={String(limitValues[String(l.index)] ?? l.bound.value)}
                            onChange={e => {
                              const n = Number(e.target.value);
                              setLimitValues(prev => {
                                const next = { ...prev };
                                if (e.target.value === "" || !Number.isFinite(n) || (l.bound && "value" in l.bound && n === l.bound.value)) delete next[String(l.index)];
                                else next[String(l.index)] = n;
                                return next;
                              });
                            }} />
                        ) : shown(l.bound, "its total over the group", amountFormat(setup.decision?.value_format, l.coefficient))}</Txt>
                      </Td>
                    </Tr>
                  ))}
                </tbody>
              </Table>
            )}
          </Step>
          <Step n={3} title="Run the optimisation" hint={`The solver (${setup.solver_name || setup.solver}) reads the values as you see them and looks for the best plan, for at most ${setup.time_limit_seconds} s.`}>
            <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
              <Button variant="primary" disabled={!running || busy || start.isPending} onClick={() => start.mutate()}>
                {start.isPending ? "Starting…" : "Run optimisation"}
              </Button>
              {busy && job && (
                <>
                  <span style={{ color: "var(--color-text-muted)" }}>{job.status === "queued" ? "Waiting to run…" : "Solving…"}</span>
                  <Button variant="secondary" size="sm" disabled={cancel.isPending || job.cancel_requested} onClick={() => cancel.mutate()}>
                    {job.cancel_requested ? "Cancelling…" : "Cancel"}
                  </Button>
                </>
              )}
            </div>
            {startError && <InlineAlert tone="danger">{startError}</InlineAlert>}
            {job?.status === "succeeded" && !sameAsRun(job, setup, filters, limitValues) && (
              <InlineAlert tone="info">You changed your choices since this plan was made: what follows is the plan as it ran. Press Run optimisation to plan with your new choices.</InlineAlert>
            )}
          </Step>
          {job ? <RunOutcome key={job.id} job={job} widgetId={widgetId} setup={setup} />
            : <Step n={4} title="Check the plan" hint={opened === NO_RUN ? "No plan for these choices yet: run one above." : "Appears here once the optimisation has run."} muted />}
          <RunHistory runs={runsQ.data?.runs ?? []} current={jobId} onOpen={setOpened} />
        </>
      )}
    </div>
  );
}

function RunOutcome({ job, widgetId, setup }: { job: ServiceJob; widgetId: string; setup: OptimisationWidgetSetup }) {
  const qc = useQueryClient();
  const shared = useContext(DashboardContextSyncContext);
  const [saved, setSaved] = useState("");
  const [error, setError] = useState("");
  const [search, setSearch] = useState("");
  const [cellsOpen, setCellsOpen] = useState(false);
  const [valuesN, moreValues] = usePaged(search);
  const res = job.status === "succeeded" ? (job.result as unknown as OptimisationResult) : undefined;
  const hasPlan = !!res && (res.status === "optimal" || res.status === "feasible");
  const decisionLabel = setup.decision?.label ?? "";
  const fmts = useMemo(() => formatsOf(setup), [setup]);
  // What the plan in the model holds now, kept in step with every change:
  // a save here, a value typed in a grid, another person's save.
  const planQ = useQuery({
    queryKey: ["optimisation-plan", widgetId, job.id],
    queryFn: () => api.optimisationWidgetPlan(widgetId, job.id),
    enabled: hasPlan,
    refetchInterval: 5000,
    refetchOnWindowFocus: true,
    // Drawn again only when the plan's values change, not on each look.
    notifyOnChangeProps: ["data", "error"],
  });
  const nowOf = useMemo(() => {
    const m = new Map<string, number | null>();
    for (const v of planQ.data?.values ?? []) m.set(`${cellKey(v.key)}|${v.period}`, v.value);
    return m;
  }, [planQ.data]);
  const nowAt = (c: { key: Record<string, string>; period: string }) => nowOf.get(`${cellKey(c.key)}|${c.period}`);
  // The save's preview follows the plan in the model: it is what Save writes.
  const previewQ = useQuery({
    queryKey: ["optimisation-preview", widgetId, job.id, planFingerprint(planQ.data)],
    queryFn: () => api.previewOptimisationSave(widgetId, job.id),
    enabled: hasPlan,
    placeholderData: prev => prev,
    staleTime: 2000,
  });
  const preview = previewQ.data ?? null;
  const doSave = useMutation({
    mutationFn: () => api.saveOptimisation(widgetId, job.id),
    onSuccess: a => {
      setError("");
      setSaved(`Saved ${num(a.cells)} values.${a.data_changed_warning ? ` ${a.data_changed_warning}` : ""} The charts' "in the plan now" shows them.`);
      void planQ.refetch();
      void qc.invalidateQueries({ queryKey: ["optimisation-run", widgetId, job.id] });
    },
    onError: e => setError(errorText(e)),
  });

  // The dimension the plan is broken down by: the one with the most members
  // among the decisions (product, say), unless the person picks another.
  const dimName = (id: string) => setup.dimensions?.find(d => d.id === id)?.name ?? id;
  const memberLabel = (dim: string, code: string) => setup.labels?.[dim]?.[code] ?? code;
  const keyDims = useMemo(() => {
    const counts = new Map<string, Set<string>>();
    for (const c of res?.decisions?.cells ?? []) for (const [d, code] of Object.entries(c.key)) {
      if (!counts.has(d)) counts.set(d, new Set());
      counts.get(d)!.add(code);
    }
    return [...counts.entries()].filter(([, set]) => set.size > 1).sort((a, b) => b[1].size - a[1].size).map(([d]) => d);
  }, [res]);
  const [byPick, setBy] = useState("");
  const by = keyDims.includes(byPick) ? byPick : keyDims[0] ?? "";

  if (job.status === "failed") return <Step n={4} title="Check the plan"><InlineAlert tone="danger">{job.error || job.error_code || "The run failed."}</InlineAlert></Step>;
  if (job.status === "cancelled") return <Step n={4} title="Check the plan"><InlineAlert tone="info">The run was cancelled.</InlineAlert></Step>;
  if (!res) return null;
  const words = search.toLowerCase().split(/\s+/).filter(Boolean);
  const cells = res.decisions.cells.filter(c => {
    if (!words.length) return true;
    const text = [...Object.entries(c.key).map(([d, code]) => `${code} ${memberLabel(d, code)}`), c.period].join(" ").toLowerCase();
    return words.every(w => text.includes(w));
  });
  const applied = job.applications?.length ?? 0;
  const show = (text: string) => { setSearch(text); setCellsOpen(true); };
  // A click is shared with the dashboard's other widgets too (owner,
  // 2026-12-30, as on the Forecast widget's chart): the period and member
  // clicked, at the members the definition plans (a scenario "Optimised"),
  // so a grid below shows the very cells.
  const fixed: Record<string, string> = {};
  for (const f of setup.fixed_filters ?? []) if (f.members.length === 1) fixed[f.dimension_id] = f.members[0];
  const publish = (members: Record<string, string>) => {
    if (!shared) return;
    for (const [dim, code] of Object.entries({ ...fixed, ...members })) if (dim && code) shared.setValue(dim, code, widgetId);
  };
  const timeDim = res?.time?.dimension_id ?? "";
  return (
    <>
      <Step n={4} title="Check the plan" hint={hasPlan ? <>The charts compare this plan with what the model holds now, and follow every change to it. Click a bar to list its values.</> : undefined}>
        <div style={{ display: "flex", gap: 8, alignItems: "center", flexWrap: "wrap" }}>
          <Badge color={STATUS_COLOR[res.status] ?? "neutral"}>{STATUS_WORD[res.status] ?? res.status}</Badge>
          <span>{res.status_text}</span>
        </div>
        <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>
          {res.status === "feasible" && res.solver.gap != null && <>Within {(res.solver.gap * 100).toLocaleString(undefined, { maximumFractionDigits: 2 })}% of the best bound proved ({num(res.solver.best_bound)}). </>}
          <Txt>Solver </Txt>{res.solver.version}; queued {when(job.created_at)}, ran {when(job.started_at)} to {when(job.finished_at)} on {job.revision_name || "its revision"}'s data as of {when(job.data_read_at)}.
        </div>
        {res.notes.map((n, i) => <span key={i} style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{n}</span>)}
        {hasPlan && <PlanSummary res={res} nowAt={nowAt} sense={setup.objective?.sense ?? "maximise"} fmts={fmts} />}
        {hasPlan && keyDims.length > 1 && (
          <Field label="Break the plan down by">
            <Select value={by} onChange={e => setBy(e.target.value)} style={{ width: 220 }}>
              {keyDims.map(d => <option key={d} value={d}>{dimName(d)}</option>)}
            </Select>
          </Field>
        )}
        {hasPlan && <PlanByPeriod res={res} nowAt={nowAt} decisionLabel={decisionLabel} fmt={fmts.decision} onPick={period => { show(period); publish({ [timeDim]: period }); }} />}
        {hasPlan && by && <PlanMap res={res} by={by} byName={dimName(by)} memberLabel={memberLabel} nowAt={nowAt} fmt={fmts.decision} onPick={(text, code, period) => { show(text); publish({ [by]: code, [timeDim]: period }); }} />}
        {hasPlan && by && (
          <ChangeByMember res={res} by={by} byName={dimName(by)} memberLabel={memberLabel} nowAt={nowAt} fmt={fmts.decision}
            onPick={code => { show(code); publish({ [by]: code }); }} />
        )}
        {res.limits.length > 0 && <LimitBars res={res} memberLabel={memberLabel} fmts={fmts} onPick={text => hasPlan && show(text)} />}
        {hasPlan && (
          <details open={cellsOpen} onToggle={e => setCellsOpen((e.target as HTMLDetailsElement).open)}>
            <summary style={{ cursor: "pointer", fontSize: 13 }}>Each value ({num(res.decisions.cells.length)})<Txt>{search ? `: ${num(cells.length)} match "${search}"` : ""}</Txt></summary>
            <ResultPanel title="Each value" count={search ? `${num(cells.length)} of ${num(res.decisions.cells.length)} match` : `${num(res.decisions.cells.length)} values`}
              search={search} onSearch={setSearch} searchLabel="Search the values"
              tools={search ? <Button size="sm" variant="ghost" onClick={() => setSearch("")}>Show all</Button> : undefined}>{() => (
            <>
            <Table>
              <thead><Tr><Th>Cell</Th><Th>In the plan now</Th><Th>This plan</Th><Th>Change</Th></Tr></thead>
              <tbody>
                {cells.slice(0, valuesN).map((c, i) => {
                  const now = nowAt(c);
                  const change = c.after != null && typeof now === "number" ? c.after - now : null;
                  return (
                    <Tr key={i}>
                      <Td style={{ whiteSpace: "normal" }}>{[...Object.entries(c.key).map(([d, code]) => memberLabel(d, code)), c.period].join(" · ")}</Td>
                      <Td>{formatValue(now, fmts.decision)}</Td>
                      <Td>{formatValue(c.after, fmts.decision)}</Td>
                      <Td style={{ color: change == null || change === 0 ? undefined : change > 0 ? "var(--color-success)" : "var(--color-danger-text, inherit)" }}>
                        {change == null ? "—" : change === 0 ? "no change" : formatChange(change, fmts.decision)}
                      </Td>
                    </Tr>
                  );
                })}
              </tbody>
            </Table>
            <MoreRows shown={Math.min(valuesN, cells.length)} total={cells.length} onMore={moreValues} />
            </>
            )}</ResultPanel>
          </details>
        )}
      </Step>
      {hasPlan && (
        <Step n={5} title="Save the plan" hint="Writes this plan's values into their cells, with your rights, as if you typed them.">
          {previewQ.error && <InlineAlert tone="danger">{errorText(previewQ.error)}</InlineAlert>}
          {preview?.data_changed_warning && <InlineAlert tone="warning">{preview.data_changed_warning}</InlineAlert>}
          {(preview?.refused ?? []).length > 0 && (
            <InlineAlert tone="danger">{preview!.refused!.length} values cannot be written by you, so nothing would be saved: {preview!.refused![0].error}</InlineAlert>
          )}
          <div style={{ display: "flex", gap: 8, alignItems: "center", flexWrap: "wrap" }}>
            <Button variant="primary" disabled={!preview?.can_save || doSave.isPending} onClick={() => doSave.mutate()}>
              {doSave.isPending ? "Saving…" : `Save ${preview ? num(preview.cells) : ""} values`}
            </Button>
            {applied > 0 && <span style={{ fontSize: 12, color: "var(--color-text-muted)" }}>Saved {applied === 1 ? "once" : `${applied} times`} already.</span>}
          </div>
          {error && <InlineAlert tone="danger">{error}</InlineAlert>}
          {saved && <InlineAlert tone="success">{saved}</InlineAlert>}
        </Step>
      )}
    </>
  );
}

type NowAt = (c: { key: Record<string, string>; period: string }) => number | null | undefined;

/** The plan in figures: the objective, how many values change, the limits at their limit. */
function PlanSummary({ res, nowAt, sense, fmts }: { res: OptimisationResult; nowAt: NowAt; sense: string; fmts: Formats }) {
  let changed = 0;
  let up = 0;
  let down = 0;
  let totalNow = 0;
  let totalPlan = 0;
  for (const c of res.decisions.cells) {
    const now = nowAt(c);
    const after = c.after ?? 0;
    totalPlan += after;
    if (typeof now === "number") totalNow += now;
    const diff = after - (typeof now === "number" ? now : 0);
    if (Math.abs(diff) > 1e-9) { changed++; if (diff > 0) up++; else down++; }
  }
  const groups = res.limits.flatMap(l => l.groups);
  const binding = groups.filter(g => g.binding).length;
  const before = res.objective.before;
  const gain = before != null && res.objective.value != null && before !== 0 ? (res.objective.value - before) / Math.abs(before) : null;
  const tile = (label: string, value: string, sub?: ReactNode, tone?: "good" | "bad") => (
    <div style={{ border: "1px solid var(--color-border)", borderRadius: 8, padding: "8px 12px", minWidth: 150, flex: "1 1 150px" }}>
      <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{label}</div>
      <div style={{ fontSize: 22, fontWeight: 600, color: tone === "good" ? "var(--color-success)" : tone === "bad" ? "var(--color-danger-text, inherit)" : undefined }}>{value}</div>
      {sub && <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{sub}</div>}
    </div>
  );
  const better = gain != null && (sense === "minimise" ? gain < 0 : gain > 0);
  return (
    <div style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
      {tile(`Objective (${sense === "minimise" ? "lower" : "higher"} is better)`, formatValue(res.objective.value, fmts.objective),
        before != null ? <>{formatValue(before, fmts.objective)} with the values when it ran{gain != null ? <> · <strong><Txt>{gain > 0 ? "+" : ""}</Txt><Txt>{(gain * 100).toLocaleString(undefined, { maximumFractionDigits: 1 })}</Txt>%</strong></> : null}</> : null,
        gain == null || gain === 0 ? undefined : better ? "good" : "bad")}
      {tile("Total of this plan", formatValue(totalPlan, fmts.decision), <>{formatValue(totalNow, fmts.decision)} in the plan now</>)}
      {tile("Values that change", `${num(changed)} of ${num(res.decisions.cells.length)}`, <>{num(up)} up · {num(down)} down, against the plan now</>)}
      {groups.length > 0 && tile("Limits at their limit", `${num(binding)} of ${num(groups.length)}`, <>these decide the plan: easing one would improve it</>)}
    </div>
  );
}

/** Each period's total: this plan against the plan now, with a limit set by period drawn as a line. */
function PlanByPeriod({ res, nowAt, decisionLabel, fmt, onPick }: {
  res: OptimisationResult; nowAt: NowAt; decisionLabel: string; fmt?: ValueFormat; onPick: (period: string) => void;
}) {
  const data = useMemo(() => {
    const periods = res.time?.periods?.length ? res.time.periods : [...new Set(res.decisions.cells.map(c => c.period))];
    // A limit set by period alone (a monthly capacity): drawn as a line.
    const limit = res.limits.find(l => l.groups.length > 0 && l.groups.every(g => Object.keys(g.group).length === 1 && g.group[res.time.dimension_id] !== undefined));
    const rows = periods.map(p => ({
      period: p, plan: 0, now: null as number | null,
      limit: limit ? limit.groups.find(g => g.group[res.time.dimension_id] === p)?.bound ?? null : null,
    }));
    const byPeriod = new Map(rows.map(r => [r.period, r]));
    for (const c of res.decisions.cells) {
      const row = byPeriod.get(c.period);
      if (!row) continue;
      row.plan += c.after ?? 0;
      const now = nowAt(c);
      if (typeof now === "number") row.now = (row.now ?? 0) + now;
    }
    return { rows, limitLabel: limit ? `${limit.label} (${OP_WORD[limit.op] ?? limit.op})` : "" };
  }, [res, nowAt]);
  if (!data.rows.length) return null;
  return (
    <ResultPanel title={`${decisionLabel} by period`} height={0}>{full => (
      <div className="mvx-chart-nofocus" style={{ height: full ? "calc(100vh - 140px)" : 240, minHeight: 240 }}>
        <ResponsiveContainer width="100%" height="100%">
          <ComposedChart data={data.rows} margin={{ top: 8, right: 8, left: 8, bottom: 0 }}
            onClick={e => { const p = (e as { activeLabel?: string } | null)?.activeLabel; if (p) onPick(String(p)); }}>
            <CartesianGrid strokeDasharray="3 3" stroke="var(--color-border)" />
            <XAxis dataKey="period" tick={{ fontSize: 11 }} />
            <YAxis tick={{ fontSize: 11 }} tickFormatter={v => formatValue(Number(v), fmt)} width={76} />
            <Tooltip cursor={{ fill: "var(--color-surface-muted)" }} formatter={(v, name) => [formatValue(Number(v), fmt), name]} />
            <Legend wrapperStyle={{ fontSize: 11 }} />
            <Bar dataKey="plan" name="This plan" fill={CHART_COLORS[0]} cursor="pointer" />
            <Line type="monotone" dataKey="now" name="In the plan now" stroke="var(--color-text-strong)" strokeDasharray="4 3" strokeWidth={2} dot={{ r: 3 }} isAnimationActive={false} />
            {data.limitLabel && <Line type="stepAfter" dataKey="limit" name={data.limitLabel} stroke="var(--color-danger-solid)" strokeWidth={2} dot={false} isAnimationActive={false} />}
          </ComposedChart>
        </ResponsiveContainer>
      </div>
    )}</ResultPanel>
  );
}

/** The plan as a map: a row for each member of the breakdown, a column for each period, each cell shaded by
 * its planned value and marked where it changes from the plan now. */
function PlanMap({ res, by, byName, memberLabel, nowAt, fmt, onPick }: {
  res: OptimisationResult; by: string; byName: string; memberLabel: (dim: string, code: string) => string; nowAt: NowAt; fmt?: ValueFormat;
  onPick: (text: string, code: string, period: string) => void;
}) {
  const [search, setSearch] = useState("");
  const [sort, setSort] = useState<"total" | "name" | "change">("total");
  const data = useMemo(() => {
    const periods = res.time?.periods?.length ? res.time.periods : [...new Set(res.decisions.cells.map(c => c.period))];
    const cells = new Map<string, { plan: number; now: number; hasNow: boolean }>();
    const totals = new Map<string, number>();
    const moves = new Map<string, number>();
    for (const c of res.decisions.cells) {
      const code = c.key[by] ?? "";
      const k = `${code}|${c.period}`;
      const cell = cells.get(k) ?? { plan: 0, now: 0, hasNow: false };
      cell.plan += c.after ?? 0;
      const now = nowAt(c);
      if (typeof now === "number") { cell.now += now; cell.hasNow = true; }
      cells.set(k, cell);
      totals.set(code, (totals.get(code) ?? 0) + (c.after ?? 0));
      const now_ = typeof now === "number" ? now : 0;
      moves.set(code, (moves.get(code) ?? 0) + Math.abs((c.after ?? 0) - now_));
    }
    const members = [...totals.keys()];
    const max = Math.max(1, ...[...cells.values()].map(c => c.plan));
    return { periods, members, cells, totals, moves, max };
  }, [res, by, nowAt]);
  const found = useMemo(() => {
    const rows = matching(data.members, search, code => `${code} ${memberLabel(by, code)}`);
    const name = (c: string) => memberLabel(by, c);
    return sort === "name" ? [...rows].sort((a, b) => name(a).localeCompare(name(b)))
      : sort === "change" ? [...rows].sort((a, b) => (data.moves.get(b) ?? 0) - (data.moves.get(a) ?? 0))
      : [...rows].sort((a, b) => (data.totals.get(b) ?? 0) - (data.totals.get(a) ?? 0));
  }, [data, search, sort, by, memberLabel]);
  const [shownN, more] = usePaged(`${by}|${search}|${sort}`);
  if (!by || data.members.length < 2) return null;
  const rows = found.slice(0, shownN);
  const thStyle = { fontWeight: 500, color: "var(--color-text-muted)", padding: "2px 6px", whiteSpace: "nowrap" as const };
  return (
    <ResultPanel title={`The plan by ${byName.toLowerCase()} and period`}
      count={search ? `${num(found.length)} of ${num(data.members.length)} match` : `${num(data.members.length)} rows`}
      search={search} onSearch={setSearch} searchLabel={`Search ${byName.toLowerCase()}`}
      tools={(
        <Select aria-label="Sort by" value={sort} onChange={e => setSort(e.target.value as typeof sort)} style={{ width: 170 }}>
          <option value="total">Largest in this plan</option>
          <option value="change">Most changed</option>
          <option value="name">By name</option>
        </Select>
      )}
      note={<>Darker: more in this plan. ▲ more than the plan holds now, ▼ less. Click a cell or a name to list its values.</>}>{() => (
      <>
        {!found.length && <span className="mvx-result__note">Nothing matches "{search}".</span>}
        {found.length > 0 && <table style={{ borderCollapse: "separate", borderSpacing: 2, fontSize: 11 }}>
          <thead>
            <tr>
              <th className="mvx-result__sticky-col" style={{ ...thStyle, textAlign: "left" }}>{byName}</th>
              {data.periods.map(p => <th key={p} style={thStyle}>{p}</th>)}
              <th style={thStyle}>Total</th>
            </tr>
          </thead>
          <tbody>
            {rows.map(code => (
              <tr key={code}>
                <td className="mvx-result__sticky-col" style={{ padding: "2px 6px", whiteSpace: "nowrap", cursor: "pointer" }} onClick={() => onPick(code, code, "")}>{memberLabel(by, code)}</td>
                {data.periods.map(p => {
                  const c = data.cells.get(`${code}|${p}`);
                  const plan = c?.plan ?? 0;
                  const diff = c && c.hasNow ? plan - c.now : plan;
                  const share = plan / data.max;
                  const changed = Math.abs(diff) > 1e-9;
                  return (
                    <td key={p} onClick={() => onPick(`${code} ${p}`, code, p)} title={`${memberLabel(by, code)}, ${p}: this plan ${formatValue(plan, fmt)}; in the plan now ${formatValue(c?.hasNow ? c.now : null, fmt)}`}
                      style={{
                        minWidth: 64, padding: "4px 6px", textAlign: "right", cursor: "pointer", borderRadius: 4,
                        background: plan > 0 ? `color-mix(in srgb, var(--color-brand-solid) ${Math.round(12 + share * 70)}%, transparent)` : "var(--color-surface-muted)",
                        color: share > 0.55 ? "var(--color-text-inverse)" : "var(--color-text-strong)",
                      }}>
                      {formatValue(plan, fmt)}
                      {changed && <span aria-label={diff > 0 ? "up" : "down"} style={{ marginLeft: 3, fontWeight: 700, color: share > 0.55 ? "inherit" : diff > 0 ? "var(--color-success)" : "var(--color-danger-text)" }}>{diff > 0 ? "▲" : "▼"}</span>}
                    </td>
                  );
                })}
                <td style={{ padding: "2px 6px", textAlign: "right", fontWeight: 600 }}>{formatValue(data.totals.get(code), fmt)}</td>
              </tr>
            ))}
          </tbody>
        </table>}
        <MoreRows shown={rows.length} total={found.length} onMore={more} />
      </>
    )}</ResultPanel>
  );
}

/** How much each member's total changes from the plan now to this plan: what the optimisation moves. */
function ChangeByMember({ res, by, byName, memberLabel, nowAt, fmt, onPick }: {
  res: OptimisationResult; by: string; byName: string; memberLabel: (dim: string, code: string) => string; nowAt: NowAt; fmt?: ValueFormat;
  onPick: (code: string) => void;
}) {
  const rows = useMemo(() => {
    const m = new Map<string, { code: string; now: number; plan: number }>();
    for (const c of res.decisions.cells) {
      const code = c.key[by] ?? "";
      const r = m.get(code) ?? { code, now: 0, plan: 0 };
      const now = nowAt(c);
      r.now += typeof now === "number" ? now : 0;
      r.plan += c.after ?? 0;
      m.set(code, r);
    }
    return [...m.values()].map(r => ({ ...r, change: r.plan - r.now, label: memberLabel(by, r.code) }))
      .sort((a, b) => b.change - a.change);
  }, [res, by, nowAt, memberLabel]);
  const [search, setSearch] = useState("");
  const [way, setWay] = useState<"all" | "up" | "down">("all");
  const moved = rows.filter(r => Math.abs(r.change) > 1e-9);
  const found = matching(moved.filter(r => way === "all" || (way === "up" ? r.change > 0 : r.change < 0)), search, r => `${r.code} ${r.label}`);
  const [shownN, more] = usePaged(`${by}|${search}|${way}`);
  if (!moved.length) {
    return <span style={{ fontSize: 12, color: "var(--color-text-muted)" }}>This plan is what the model holds now: nothing changes by {byName.toLowerCase()}.</span>;
  }
  const shownRows = found.slice(0, shownN);
  return (
    <ResultPanel title={`What changes, by ${byName.toLowerCase()}`}
      count={`${num(found.length)} of ${num(moved.length)} that change`}
      search={search} onSearch={setSearch} searchLabel={`Search ${byName.toLowerCase()}`}
      tools={(
        <Select aria-label="Which changes" value={way} onChange={e => setWay(e.target.value as typeof way)} style={{ width: 150 }}>
          <option value="all">Rises and falls</option>
          <option value="up">Rises only</option>
          <option value="down">Falls only</option>
        </Select>
      )}
      note="Green: this plan sets more than the model holds now; red: less. Largest rise first.">{() => (
      <>
      {!found.length && <span className="mvx-result__note">Nothing matches.</span>}
      {found.length > 0 && <div className="mvx-chart-nofocus" style={{ height: Math.max(160, shownRows.length * 22 + 40) }}>
        <ResponsiveContainer width="100%" height="100%">
          <BarChart data={shownRows} layout="vertical" margin={{ top: 4, right: 24, left: 8, bottom: 0 }}>
            <CartesianGrid strokeDasharray="3 3" stroke="var(--color-border)" horizontal={false} />
            <XAxis type="number" tick={{ fontSize: 11 }} tickFormatter={v => formatValue(Number(v), fmt)} />
            <YAxis type="category" dataKey="label" width={140} tick={{ fontSize: 11 }} interval={0} />
            <ReferenceLine x={0} stroke="var(--color-text-muted)" />
            <Tooltip cursor={{ fill: "var(--color-surface-muted)" }} formatter={(v, _n, item) => {
              const r = (item as { payload?: { now: number; plan: number } }).payload;
              return [`${formatChange(Number(v), fmt)} (from ${formatValue(r?.now, fmt)} to ${formatValue(r?.plan, fmt)})`, "Change"];
            }} />
            <Bar dataKey="change" name="Change" cursor="pointer" onClick={d => { const code = (d as { payload?: { code?: string } }).payload?.code; if (code) onPick(code); }}>
              {shownRows.map(r => <Cell key={r.code} fill={r.change >= 0 ? "var(--color-success-solid, #2a9d5c)" : "var(--color-danger-solid, #d33)"} />)}
            </Bar>
          </BarChart>
        </ResponsiveContainer>
      </div>}
      <MoreRows shown={shownRows.length} total={found.length} onMore={more} />
      </>
    )}</ResultPanel>
  );
}

/** Each limit's groups as bars: how much of the limit this plan uses, the ones at their limit marked. */
function LimitBars({ res, memberLabel, fmts, onPick }: { res: OptimisationResult; memberLabel: (dim: string, code: string) => string; fmts: Formats; onPick: (text: string) => void }) {
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
      {res.limits.map(l => <LimitPanel key={l.label} limit={l} memberLabel={memberLabel} fmt={fmts.limit(l.label)} onPick={onPick} />)}
    </div>
  );
}

/** One limit's groups: how much of the bound this plan uses, searched, and
 *  narrowed to those at their limit when asked. */
function LimitPanel({ limit: l, memberLabel, fmt, onPick }: {
  limit: OptimisationResult["limits"][number]; memberLabel: (dim: string, code: string) => string; fmt?: ValueFormat; onPick: (text: string) => void;
}) {
  const [search, setSearch] = useState("");
  const [tight, setTight] = useState(false);
  const groupLabel = (g: (typeof l.groups)[number]) => Object.entries(g.group).map(([d, code]) => memberLabel(d, code)).join(" · ") || "All";
  const found = matching(l.groups.filter(g => !tight || g.binding || g.cannot_be_met), search,
    g => `${groupLabel(g)} ${Object.values(g.group).join(" ")}`);
  const [shownN, more] = usePaged(`${search}|${tight}`);
  const atLimit = l.groups.filter(g => g.binding || g.cannot_be_met).length;
  return (
    <ResultPanel title={`The limit: ${l.label}`} count={`${OP_WORD[l.op] ?? l.op} the bound · ${num(atLimit)} of ${num(l.groups.length)} groups at it`}
      search={l.groups.length > 8 ? search : undefined} onSearch={l.groups.length > 8 ? setSearch : undefined} searchLabel="Search the groups"
      tools={l.groups.length > 8 ? <Checkbox label="Only those at the limit" checked={tight} onChange={e => setTight(e.target.checked)} /> : undefined}>{() => (
      <div style={{ display: "flex", flexDirection: "column", gap: 3 }}>
          {!found.length && <span className="mvx-result__note">Nothing matches.</span>}
          {found.slice(0, shownN).map((g, i) => {
            const label = groupLabel(g);
            const after = g.after ?? 0;
            const share = g.bound > 0 ? Math.max(0, Math.min(1, after / g.bound)) : 0;
            const color = g.cannot_be_met ? "var(--color-danger-solid, #d33)" : g.binding ? "var(--color-brand-solid)" : "var(--color-border-strong, #bbb)";
            return (
              <div key={i} role="button" tabIndex={0} onClick={() => onPick(Object.values(g.group)[0] ?? "")}
                onKeyDown={e => { if (e.key === "Enter") onPick(Object.values(g.group)[0] ?? ""); }}
                style={{ display: "grid", gridTemplateColumns: "140px 1fr 230px", gap: 8, alignItems: "center", fontSize: 12, cursor: "pointer" }}>
                <span style={{ overflowWrap: "anywhere" }}>{label}</span>
                <div style={{ position: "relative", height: 12, background: "var(--color-surface-muted)", borderRadius: 6, overflow: "hidden" }}>
                  <div style={{ width: `${share * 100}%`, height: "100%", background: color }} />
                </div>
                <span>
                  {g.cannot_be_met
                    ? <span style={{ color: "var(--color-danger-text, inherit)" }}>cannot be met: the values allow {formatValue(g.reachable.lowest, fmt)} to {formatValue(g.reachable.highest, fmt)}, bound {formatValue(g.bound, fmt)}</span>
                    : <>{formatValue(g.after, fmt)} of {formatValue(g.bound, fmt)}{g.binding ? <strong> · at its limit</strong> : <> · {formatValue(g.slack, fmt)} to spare</>}</>}
                </span>
              </div>
            );
          })}
          <MoreRows shown={Math.min(shownN, found.length)} total={found.length} onMore={more} />
      </div>
    )}</ResultPanel>
  );
}

/** A cell's key as text, its dimensions in order: to match a decision with the plan's value. */
function cellKey(key: Record<string, string>): string {
  return Object.keys(key).sort().map(d => `${d}=${key[d]}`).join("&");
}

function RunHistory({ runs, current, onOpen }: { runs: ServiceJob[]; current: string; onOpen: (id: string) => void }) {
  if (runs.length < 2) return null;
  return (
    <details>
      <summary style={{ cursor: "pointer" }}>Your earlier runs ({runs.length})</summary>
      <Table>
        <thead><Tr><Th>Queued</Th><Th>Status</Th><Th>Revision</Th><Th /></Tr></thead>
        <tbody>
          {runs.map(r => (
            <Tr key={r.id}>
              <Td>{when(r.created_at)}</Td>
              <Td>{r.status}</Td>
              <Td>{r.revision_name || "—"}</Td>
              <Td>{r.id === current ? <span style={{ fontSize: 12 }}>Shown</span> : <Button size="sm" variant="ghost" onClick={() => onOpen(r.id)}>Open</Button>}</Td>
            </Tr>
          ))}
        </tbody>
      </Table>
    </details>
  );
}
