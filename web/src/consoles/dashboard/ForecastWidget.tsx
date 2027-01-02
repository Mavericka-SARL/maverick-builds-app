import { formatValue } from "./metricFormat";
import { DashboardContextSyncContext } from "../dashboardContextSync";
import { useContext, useEffect, useMemo, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Area, CartesianGrid, ComposedChart, Legend, Line, ReferenceArea, ReferenceLine, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import {
  api,
  type ApiError,
  type ForecastAdjustment,
  type ForecastResult,
  type ForecastMethodInfo,
  type ForecastRunRequest,
  type ForecastSeries,
  type ForecastWidgetSetup,
  type ServiceJob,
  type ValueFormat,
} from "../../api/client";
import { Badge, Button, Checkbox, EmptyState, Field, InlineAlert, LoadingState, NumberInput, SearchSelect, SegmentedControl, Select, Table, Td, Th, Tr, TextInput, useConfirm, Txt } from "../../ui";
import { ChipPicks } from "../../ui/ChipPicks";
import { CHART_COLORS } from "./chartTypes";
import { versionText } from "./forecastFormat";
import { ResultPanel } from "./ResultPanel";
import { matching } from "./resultRows";
import { Step } from "./Step";
import { planFingerprint } from "./planFingerprint";
import { useBarFilters, withBar, type BarChoice } from "./useBarFilters";

// The Forecast widget (MAN-01 to MAN-03): a person chooses from what the
// developer offers, runs a forecast as themselves through the Forecasting
// Engine, compares the methods, previews the cells a result fills and saves
// it there with their own rights. No AI is involved.

type Mode = "auto" | "best_overall" | "fixed";

const ALL = "";

/** A number as the console writes it: whole from 1,000, else one decimal. */
/** Where a run's pretrained model ran, for its record ("" when none ran). */
function pretrainedOn(on: { device: string; gpu?: string } | undefined): string {
  if (!on) return "";
  return on.device === "gpu" ? `; the pretrained model ran on a GPU${on.gpu ? ` (${on.gpu})` : ""}` : "; the pretrained model ran on the CPU";
}

function num(v: number | null | undefined): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "—";
  return v.toLocaleString(undefined, { maximumFractionDigits: Math.abs(v) >= 1000 ? 0 : 1 });
}

function pct(v: number | null | undefined): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "—";
  return `${(v * 100).toLocaleString(undefined, { maximumFractionDigits: 1 })}%`;
}

/** A run's time as the reader's locale writes it ("—" when it has none yet). */
function when(t?: string) {
  return t ? new Date(t).toLocaleString() : "—";
}

function errorText(e: unknown): string {
  const err = e as ApiError;
  const msg = err?.body?.error;
  return typeof msg === "string" ? msg : String(err?.message ?? e);
}

const STAGES: Record<string, string> = {
  read: "Reading the history",
  checks: "Checking the data",
  backtest: "Backtesting",
  forecast: "Forecasting",
  reconcile: "Making totals add up",
};

function progressText(job: ServiceJob): string {
  if (job.status === "queued") return "Waiting to run…";
  const p = job.progress;
  if (!p?.stage) return "Starting…";
  let text = STAGES[p.stage] ?? p.stage;
  if (p.method) text += ` with ${p.method}`;
  if (p.of) text += ` (${(p.done ?? 0) + 1} of ${p.of})`;
  return `${text}…`;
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

export function ForecastWidget({ widgetId, title }: { widgetId: string; title?: string }) {
  const setupQ = useQuery({ queryKey: ["forecast-widget", widgetId], queryFn: () => api.forecastWidgetSetup(widgetId), refetchInterval: 30_000 });
  if (setupQ.isLoading) return <LoadingState />;
  if (setupQ.error) return <InlineAlert tone="danger">{errorText(setupQ.error)}</InlineAlert>;
  if (!setupQ.data) return null;
  return <ForecastWidgetBody widgetId={widgetId} title={title} setup={setupQ.data} />;
}

/** The choices a run was made with, over c for what it does not say. */
function choiceOfRun(j: ServiceJob, c: ForecastRunRequest): ForecastRunRequest {
  const inp = (j.input ?? {}) as Record<string, unknown>;
  const target = (inp.target ?? {}) as { metric_id?: string; filters?: Record<string, string[]> };
  return { ...c, metric_id: target.metric_id ?? c.metric_id, filters: target.filters ?? {},
    horizon: Number(inp.horizon ?? c.horizon), methods: (inp.methods as string[] | undefined) ?? c.methods,
    history_from: ((inp.history ?? {}) as { from?: string }).from ?? c.history_from,
    features: ((inp.features ?? []) as { metric_id: string }[]).map(f => f.metric_id), reconcile: !!inp.reconcile };
}

function modeOfRun(j: ServiceJob): Mode {
  const sel = ((j.input ?? {}) as Record<string, unknown>).selection as string | undefined;
  return sel === "fixed" ? "fixed" : sel === "best_overall" ? "best_overall" : "auto";
}

/** Whether the run forecast the metric and members chosen: what the chart is about. */
function sameTarget(choice: ForecastRunRequest, job: ServiceJob): boolean {
  const target = (((job.input ?? {}) as Record<string, unknown>).target ?? {}) as { metric_id?: string; filters?: Record<string, string[]> };
  const norm = (f?: Record<string, string[]>) =>
    JSON.stringify(Object.keys(f ?? {}).filter(k => (f?.[k] ?? []).length).sort().map(k => [k, [...(f?.[k] ?? [])].sort()]));
  return target.metric_id === choice.metric_id && norm(target.filters) === norm(choice.filters);
}

/** Whether the choices are the ones the run was made with: metric, members, periods ahead and history. */
function sameAsRun(choice: ForecastRunRequest, job: ServiceJob): boolean {
  const inp = (job.input ?? {}) as Record<string, unknown>;
  const from = ((inp.history ?? {}) as { from?: string }).from;
  return sameTarget(choice, job)
    && Number(inp.horizon) === Number(choice.horizon) && (!choice.history_from || !from || from === choice.history_from);
}

// The run shown when none forecast the members chosen.
const NO_RUN = "-";

function defaultChoice(setup: ForecastWidgetSetup): ForecastRunRequest {
  const filters: Record<string, string[]> = {};
  for (const f of setup.filters ?? []) if (f.default.length) filters[f.dimension_id] = f.default;
  return { metric_id: setup.metrics?.[0]?.id ?? "", filters, horizon: setup.horizon?.default ?? 1,
    history_from: setup.time?.history_from || undefined, methods: (setup.methods ?? []).map(m => m.id), features: [], reconcile: false };
}

function ForecastWidgetBody({ widgetId, title, setup }: { widgetId: string; title?: string; setup: ForecastWidgetSetup }) {
  const qc = useQueryClient();
  const { confirm, confirmElement } = useConfirm();
  const runsQ = useQuery({ queryKey: ["forecast-runs", widgetId], queryFn: () => api.forecastWidgetRuns(widgetId) });
  const presetsQ = useQuery({ queryKey: ["forecast-presets", widgetId], queryFn: () => api.forecastPresets(widgetId), enabled: setup.configured });

  const [choice, setChoice] = useState<ForecastRunRequest>(() => defaultChoice(setup));
  const [mode, setMode] = useState<Mode>(() => (setup.auto_selection ? "auto" : "fixed"));
  const [opened, setOpened] = useState<string>("");
  const [startError, setStartError] = useState("");
  // The run shown: the one opened, else the latest; none (NO_RUN) when no
  // run of this person forecast the metric and members now chosen.
  const jobId = opened === NO_RUN ? "" : opened || runsQ.data?.runs?.[0]?.id || "";

  const jobQ = useQuery({
    queryKey: ["forecast-run", widgetId, jobId],
    queryFn: () => api.forecastWidgetRun(widgetId, jobId),
    enabled: !!jobId,
    refetchInterval: q => (q.state.data && (q.state.data.status === "queued" || q.state.data.status === "running") ? 1000 : false),
  });
  const job = jobQ.data;
  const finished = !!job && (job.status === "succeeded" || job.status === "failed" || job.status === "cancelled");
  useEffect(() => {
    if (finished) void qc.invalidateQueries({ queryKey: ["forecast-runs", widgetId] });
  }, [finished, qc, widgetId]);
  // The choices follow the run shown: opening a run (the latest when the
  // widget opens, or one from the history) sets them to its own, so what is
  // chosen above is what made what is shown below until the person changes it.
  // The dashboard's selector bar chooses the dimensions it holds, for this
  // widget as for every other: they follow it, the run's own included.
  const bar = useBarFilters(setup.filters ?? []);
  const barKey = JSON.stringify(bar);
  const [syncedFor, setSyncedFor] = useState("");
  const [barSynced, setBarSynced] = useState<string | null>(null);
  // The chart is always about the metric and members chosen (owner,
  // 2026-12-30: the selector bar moved to another product and the chart
  // still showed the last one's forecast). When they change, the person's
  // latest run that forecast them is shown, else none, until they run one.
  // A run opened from the history is shown as it is, with its note.
  const runs = runsQ.data?.runs ?? [];
  const retarget = (next: ForecastRunRequest) => {
    if (!runsQ.data || (job && sameTarget(next, job))) return;
    const match = runs.find(r => r.status !== "failed" && r.status !== "cancelled" && sameTarget(next, r));
    setOpened(match ? match.id : NO_RUN);
  };
  if (job && job.id !== syncedFor) {
    const first = syncedFor === "" && !opened;
    setSyncedFor(job.id);
    const r = choiceOfRun(job, choice);
    const next = { ...r, filters: withBar(r.filters, bar) };
    setChoice(next);
    setMode(modeOfRun(job));
    if (first) retarget(next);
  }
  if (barKey !== barSynced) {
    const changed = barSynced !== null;
    setBarSynced(barKey);
    const next = { ...choice, filters: withBar(choice.filters, bar) };
    setChoice(next);
    if (changed) retarget(next);
  }
  const choose = (c: ForecastRunRequest) => { setChoice(c); retarget(c); };

  const start = useMutation({
    mutationFn: (body: ForecastRunRequest) => api.startForecastWidgetRun(widgetId, body),
    onSuccess: j => { setStartError(""); setOpened(j.id); void qc.invalidateQueries({ queryKey: ["forecast-runs", widgetId] }); },
    onError: e => setStartError(errorText(e)),
  });
  const cancel = useMutation({
    mutationFn: () => api.cancelForecastWidgetRun(widgetId, jobId),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["forecast-run", widgetId, jobId] }),
    onError: e => setStartError(errorText(e)),
  });

  const status = setup.service_status;
  const running = status.state === "running";
  const busy = !!job && (job.status === "queued" || job.status === "running");

  const request = (): ForecastRunRequest | null => {
    const body: ForecastRunRequest = { ...choice, selection: mode };
    if (mode === "fixed") body.methods = choice.methods?.slice(0, 1);
    return body;
  };

  return (
    <div className="mvx-panel" style={{ padding: 14, display: "flex", flexDirection: "column", gap: 12, height: "100%", overflow: "auto" }}
      data-forecast-run={job?.id ?? ""} data-forecast-status={job?.status ?? ""}>
      {confirmElement}
      <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
        <strong style={{ fontSize: 15 }}>{title || "Forecast"}</strong>
        <Badge color={running ? "success" : status.state === "stopped" ? "warning" : "neutral"}>
          {running ? "Forecasting ready" : status.state === "stopped" ? "Forecasting stopped" : "Forecasting not installed"}
        </Badge>
      </div>
      {!setup.configured ? (
        <EmptyState title="This Forecast widget is not set up yet" label="A developer of the model chooses the metrics, algorithms and destinations it offers." />
      ) : (
        <>
          {!running && <InlineAlert tone="warning">{status.message || "Forecasting is not running on this server: forecasts cannot be run now."}</InlineAlert>}
          <Step n={1} title="Choose what to forecast" hint={`${capital(comboWords(setup.series_dimensions).each)} is forecast on its own.`}>
            <ForecastSettings setup={setup} choice={choice} onChange={choose} mode={mode} onMode={setMode} bar={bar}
              presets={presetsQ.data?.presets ?? []} widgetId={widgetId}
              onPresetsChanged={() => void qc.invalidateQueries({ queryKey: ["forecast-presets", widgetId] })} />
          </Step>
          <Step n={2} title="Run the forecast">
            <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
              <Button variant="primary" disabled={!running || busy || start.isPending || !choice.metric_id}
                onClick={() => { const b = request(); if (b) start.mutate(b); }}>
                {start.isPending ? "Starting…" : "Run forecast"}
              </Button>
              {busy && job && (
                <>
                  <span style={{ color: "var(--color-text-muted)" }}>{progressText(job)}</span>
                  <Button variant="secondary" size="sm" disabled={cancel.isPending || job.cancel_requested} onClick={() => cancel.mutate()}>
                    {job.cancel_requested ? "Cancelling…" : "Cancel"}
                  </Button>
                </>
              )}
            </div>
            {startError && <InlineAlert tone="danger">{startError}</InlineAlert>}
            {job?.status === "succeeded" && !sameAsRun(choice, job) && (
              <InlineAlert tone="info">Your choices changed since this forecast ran: run it again to use them.</InlineAlert>
            )}
          </Step>
          {job ? <RunOutcome key={job.id} job={job} setup={setup} widgetId={widgetId} confirm={confirm} />
            : <Step n={3} title="Check the forecast" hint={opened === NO_RUN ? "No forecast for these choices yet: run one above." : "Appears here once a forecast has run."} muted />}
          <RunHistory runs={runsQ.data?.runs ?? []} current={jobId} setup={setup} onOpen={setOpened}
            onReuse={j => { setChoice(c => choiceOfRun(j, c)); setMode(modeOfRun(j)); }} />
        </>
      )}
    </div>
  );
}

// ── settings ─────────────────────────────────────────────────────────────────

function ForecastSettings({ setup, choice, onChange, mode, onMode, presets, widgetId, onPresetsChanged, bar }: {
  setup: ForecastWidgetSetup;
  /** The dimensions the dashboard's selector bar chooses, and its choice. */
  bar: Record<string, BarChoice>;
  choice: ForecastRunRequest;
  onChange: (c: ForecastRunRequest) => void;
  mode: Mode;
  onMode: (m: Mode) => void;
  presets: { id: string; name: string; settings: ForecastRunRequest }[];
  widgetId: string;
  onPresetsChanged: () => void;
}) {
  const [presetName, setPresetName] = useState("");
  const [note, setNote] = useState<{ tone: "success" | "danger"; text: string } | null>(null);
  const methods = setup.methods ?? [];
  const periods = setup.time?.periods ?? [];
  const firstAllowed = setup.time?.history_from ? periods.findIndex(p => p.code === setup.time?.history_from) : 0;
  const set = (patch: Partial<ForecastRunRequest>) => onChange({ ...choice, ...patch });
  const picked = new Set(choice.methods ?? []);
  const segments = [
    ...(setup.auto_selection ? [{ id: "auto" as Mode, label: "Best per combination" }, { id: "best_overall" as Mode, label: "Best overall" }] : []),
    { id: "fixed" as Mode, label: "One algorithm" },
  ];
  const savePreset = async () => {
    try {
      await api.saveForecastPreset(widgetId, presetName.trim(), { ...choice, selection: mode });
      setNote({ tone: "success", text: `Saved as "${presetName.trim()}".` });
      setPresetName("");
      onPresetsChanged();
    } catch (e) {
      setNote({ tone: "danger", text: errorText(e) });
    }
  };
  return (
    <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(190px, 1fr))", gap: 12, alignItems: "start" }}>
      <Field label="Metric">
        <SearchSelect ariaLabel="Metric" value={choice.metric_id} onChange={v => set({ metric_id: v })}
          options={(setup.metrics ?? []).map(m => ({ value: m.id, label: m.label }))} />
      </Field>
      {(setup.filters ?? []).map(f => {
        const depth = memberDepths(f.members);
        const value = choice.filters?.[f.dimension_id]?.[0] ?? ALL;
        const fromBar = bar[f.dimension_id];
        if (fromBar) {
          const label = f.members.find(m => m.code === fromBar.code)?.label ?? fromBar.code;
          return (
            <Field key={f.dimension_id} label={f.name} description={fromBar.code && !fromBar.visible ? "The selector bar's choice is not one you may see" : "From the selector bar"}>
              <TextInput aria-label={f.name} disabled value={fromBar.code && fromBar.visible ? label : "All you may see"} onChange={() => {}} />
            </Field>
          );
        }
        return (
          <Field key={f.dimension_id} label={f.name}>
            <SearchSelect ariaLabel={f.name} value={value === ALL ? "" : value} empty="All you may see"
              options={f.members.map(m => ({ value: m.code, label: `${"\u00a0\u00a0".repeat(depth.get(m.code) ?? 0)}${m.label}`, hint: m.code }))}
              onChange={v => {
                const filters = { ...(choice.filters ?? {}) };
                if (!v) delete filters[f.dimension_id];
                else filters[f.dimension_id] = [v];
                set({ filters });
              }} />
          </Field>
        );
      })}
      <Field label="History from">
        <SearchSelect ariaLabel="History from" value={choice.history_from ?? ""} onChange={v => set({ history_from: v || undefined })}
          options={periods.filter((_, i) => i >= Math.max(0, firstAllowed)).map(p => ({ value: p.code, label: p.label }))} />
      </Field>
      <Field label={`Periods ahead (up to ${setup.horizon?.max ?? 1})`}>
        <NumberInput min={1} max={setup.horizon?.max} value={choice.horizon}
          onChange={e => set({ horizon: Math.max(1, Math.min(setup.horizon?.max ?? 1, Number(e.target.value) || 1)) })} />
      </Field>
      <div style={{ gridColumn: "1 / -1", display: "flex", flexDirection: "column", gap: 6 }}>
        <SegmentedControl aria-label="How the algorithm is chosen" segments={segments} value={mode} onChange={onMode} />
        {mode === "fixed" ? (
          <Select aria-label="Algorithm" value={choice.methods?.[0] ?? ""} onChange={e => set({ methods: [e.target.value] })}>
            {methods.map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
          </Select>
        ) : (
          <ChipPicks ariaLabel="Algorithms compared" items={methods.map(m => ({ id: m.id, label: m.name }))}
            isOn={id => picked.has(id)}
            set={(ids, on) => {
              const next = new Set(picked);
              for (const id of ids) { if (on) next.add(id); else next.delete(id); }
              set({ methods: methods.map(m => m.id).filter(id => next.has(id)) });
            }} />
        )}
      </div>
      {(setup.features ?? []).length > 0 && (
        <Field label="Other metrics to learn from" description={learnersNote(methods)}>
          <div style={{ display: "flex", flexDirection: "column", gap: 4 }}>
            {(setup.features ?? []).map(f => (
              <Checkbox key={f.metric_id} label={f.blank === "zero" ? `${f.label} (blank = 0)` : f.label} checked={(choice.features ?? []).includes(f.metric_id)}
                onChange={e => set({ features: e.target.checked ? [...(choice.features ?? []), f.metric_id] : (choice.features ?? []).filter(x => x !== f.metric_id) })} />
            ))}
          </div>
        </Field>
      )}
      {setup.reconcile && (
        <Field label="Totals">
          <Checkbox label={`Make totals add up — ${setup.reconcile.name}`} checked={!!choice.reconcile} onChange={e => set({ reconcile: e.target.checked })} />
        </Field>
      )}
      <div style={{ gridColumn: "1 / -1", display: "flex", gap: 12, alignItems: "start", flexWrap: "wrap" }}>
        {presets.length > 0 && (
          <Field label="Saved settings">
            <Select value="" onChange={e => {
              const p = presets.find(x => x.id === e.target.value);
              if (!p) return;
              onChange({ ...choice, ...p.settings });
              const s = p.settings.selection;
              onMode(s === "fixed" ? "fixed" : s === "best_overall" ? "best_overall" : "auto");
            }}>
              <option value="">Use saved settings…</option>
              {presets.map(p => <option key={p.id} value={p.id}>{p.name}</option>)}
            </Select>
          </Field>
        )}
        <Field label="Save these settings as" description={note?.text} error={note?.tone === "danger" ? note.text : undefined}>
          <div style={{ display: "flex", gap: 8, alignItems: "stretch" }}>
            <TextInput aria-label="Save these settings as" value={presetName} placeholder="A name" onChange={e => setPresetName(e.target.value)} />
            <Button variant="secondary" disabled={!presetName.trim()} onClick={() => void savePreset()}>Save</Button>
          </div>
        </Field>
      </div>
    </div>
  );
}

// ── one run ──────────────────────────────────────────────────────────────────

function RunOutcome({ job, setup, widgetId, confirm }: {
  job: ServiceJob;
  setup: ForecastWidgetSetup;
  widgetId: string;
  confirm: ReturnType<typeof useConfirm>["confirm"];
}) {
  if (job.status === "failed") return <InlineAlert tone="danger">The forecast failed: <Txt>{job.error || job.error_code}</Txt></InlineAlert>;
  if (job.status === "cancelled") return <InlineAlert tone="info">The forecast was cancelled.</InlineAlert>;
  if (job.status !== "succeeded" || !job.result) return null;
  return <ForecastOutcome job={job} result={job.result} setup={setup} widgetId={widgetId} confirm={confirm} />;
}

function ForecastOutcome({ job, result, setup, widgetId, confirm }: {
  job: ServiceJob;
  result: ForecastResult;
  setup: ForecastWidgetSetup;
  widgetId: string;
  confirm: ReturnType<typeof useConfirm>["confirm"];
}) {
  const series = result.series ?? [];
  const labels = useMemo(() => {
    const m = new Map<string, string>();
    for (const f of setup.filters ?? []) for (const mem of f.members) m.set(`${f.dimension_id}|${mem.code}`, mem.label);
    return m;
  }, [setup.filters]);
  const keyLabel = (key: Record<string, string>) =>
    result.dimensions.filter(d => key[d.id] !== undefined).map(d => labels.get(`${d.id}|${key[d.id]}`) ?? key[d.id]).join(" · ");
  const methods = result.methods ?? [];
  const methodName = (id: string) => methods.find(m => m.id === id)?.name ?? id;
  // One set of choices drives the chart, the method table and the save:
  // what is shown, which values, and the plan they are compared with and
  // saved into.
  const [view, setView] = useState<string>("total");
  const [values, setValues] = useState<string>("selected");
  const target = ((job.input as Record<string, unknown>).target ?? {}) as { metric_id?: string };
  const dests = (setup.destinations ?? []).filter(d => d.source_metric_id === target.metric_id);
  const [dest, setDest] = useState<number>(dests[0]?.index ?? -1);
  const destination = dests.find(d => d.index === dest);
  // Values are written in their metric's own format (currency, percentage,
  // decimals), as the grid writes them: the forecast metric's on the chart,
  // the destination's in the save.
  const fmt = setup.metrics?.find(m => m.id === target.metric_id)?.value_format;
  const destFmt = destination?.value_format ?? fmt;
  const shown = view === "total" ? null : series[Number(view)];
  // Values dragged on the chart (D22): series index → period index → value,
  // for the forecast values they were dragged on; other values have none.
  const [adjOf, setAdjOf] = useState<{ values: string; map: Record<number, Record<number, number>> }>({ values, map: {} });
  const adj = adjOf.values === values ? adjOf.map : {};
  const adjusted = Object.values(adj).reduce((n, m) => n + Object.keys(m).length, 0);
  const current = (i: number, h: number) => adj[i]?.[h] ?? valuesOf(series[i], values)?.[h] ?? NaN;
  const onDrag = (h: number, value: number) => {
    const next: Record<number, Record<number, number>> = Object.fromEntries(Object.entries(adj).map(([k, v]) => [k, { ...v }]));
    const put = (i: number, v: number) => { next[i] = { ...(next[i] ?? {}), [h]: Math.round(v * 1e6) / 1e6 }; };
    if (shown) {
      put(series.indexOf(shown), value);
    } else {
      // A total: spread to its series in proportion to their values (equally when they add up to 0).
      const now = series.map((_, i) => current(i, h));
      const total = now.reduce((a, b) => a + (Number.isFinite(b) ? b : 0), 0);
      series.forEach((_, i) => put(i, total !== 0 ? now[i] * (value / total) : value / series.length));
    }
    setAdjOf({ values, map: next });
  };
  const adjustments: ForecastAdjustment[] = Object.entries(adj).flatMap(([i, m]) =>
    Object.entries(m).map(([h, value]) => ({ key: series[Number(i)].key, period: result.time.periods[Number(h)].code, value })));

  // What the plan holds now, kept in step with every change to it: a save
  // here, a value typed in a grid, another person's save.
  const planQ = useQuery({
    queryKey: ["forecast-plan", widgetId, job.id, dest],
    queryFn: () => api.forecastWidgetPlan(widgetId, job.id, dest),
    enabled: dest >= 0,
    refetchInterval: 5000,
    refetchOnWindowFocus: true,
    // Drawn again only when the plan's values change, not on each look.
    notifyOnChangeProps: ["data", "error"],
  });
  const plan = useMemo(() => {
    const m = new Map<string, number | null>();
    for (const v of planQ.data?.values ?? []) m.set(`${keyText(v.key)}|${v.period}`, v.value);
    return m;
  }, [planQ.data]);
  const planAt = (s: ForecastSeries, h: number) => plan.get(`${keyText(s.key)}|${result.time.periods[h]?.code}`);
  // Clicks are shared with the dashboard's other widgets (owner, 2026-12-30:
  // "this is not synchronised when click on chart above"): a period clicked
  // on the chart, and a combination chosen in Show, choose those members for
  // every grid that follows the dashboard, with the scenario the forecast is
  // saved into, so the grid below shows the very cells the chart does.
  const shared = useContext(DashboardContextSyncContext);
  const timeDimId = result.time.dimension_id || setup.time?.dimension_id || "";
  const publish = (members: Record<string, string>) => {
    if (!shared) return;
    for (const [dim, code] of Object.entries(members)) if (code) shared.setValue(dim, code, widgetId);
  };
  const pickPeriod = (code: string) => publish({ ...(destination?.fixed_members ?? {}), ...(shown ? shown.key : {}), [timeDimId]: code });
  const planLabel = destination ? `${destination.label} now` : "";

  const metric = result.metric.label || result.metric.name;
  const reconciled = !!result.reconciliation?.done;
  const cw = comboWords(setup.series_dimensions);
  const featureName = (id: string) => setup.features?.find(f => f.metric_id === id)?.label ?? setup.metrics?.find(m => m.id === id)?.label ?? "another metric";
  const valuesName = values === "selected" ? "the algorithm chosen per combination" : values === "reconciled" ? "the reconciled forecast" : methodName(values);
  return (
    <>
      <Step n={3} title="Check the forecast">
        <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>
          {metric} · {cw.count(series.length)} · {result.time.periods.length} {result.time.grain === "unknown" ? "periods" : `${result.time.grain}s`} after {result.time.cutoff} · ran {when(job.finished_at)} on {job.revision_name || "its revision"}
        </div>
        <IssueList result={result} keyLabel={keyLabel} cw={cw} />
        <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(240px, 1fr))", gap: 12, alignItems: "start" }}>
          <Field label="Show">
            <SearchSelect ariaLabel="Show" value={view} onChange={v => { setView(v || "total"); const s = v ? series[Number(v)] : undefined; if (s) publish(s.key); }}
              options={[{ value: "total", label: cw.all(series.length) }, ...series.map((s, i) => ({ value: String(i), label: keyLabel(s.key) }))]} />
          </Field>
          <Field label="Forecast values">
            <Select value={values} onChange={e => setValues(e.target.value)}>
              <option value="selected">Chosen per combination</option>
              {reconciled && <option value="reconciled">Reconciled (totals add up)</option>}
              {methods.filter(m => !m.failed).map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
            </Select>
          </Field>
          {dests.length > 0 && (
            <Field label="Plan: compared and saved into">
              <Select value={String(dest)} onChange={e => setDest(Number(e.target.value))}>
                {dests.map(d => <option key={d.index} value={String(d.index)}>{d.label} ({d.metric_label})</option>)}
              </Select>
            </Field>
          )}
        </div>
        <ForecastChart result={result} setup={setup} series={shown ? [shown] : series} values={values} methodName={methodName}
          valueAt={(s, h) => current(series.indexOf(s), h)} onDrag={setup.allow_adjust ? onDrag : undefined}
          planAt={destination ? planAt : undefined} planLabel={planLabel} fmt={fmt}
          picked={timeDimId ? shared?.values[timeDimId] : undefined} onPick={pickPeriod} />
        <ChartKey result={result} methodName={methodName} planLabel={planLabel} single={!!shown}
          drag={setup.allow_adjust} />
        {setup.allow_adjust && adjusted > 0 && (
          <div style={{ display: "flex", gap: 8, alignItems: "center", fontSize: 12 }}>
            <span>{adjusted} value<Txt>{adjusted === 1 ? "" : "s"}</Txt> <Txt>changed by hand: they are saved with the forecast.</Txt></span>
            <Button size="sm" variant="ghost" onClick={() => setAdjOf({ values, map: {} })}>Undo the changes</Button>
          </div>
        )}
        <MethodTable result={result} shown={shown} values={values} onPick={setValues} fmt={fmt} cw={cw} featureName={featureName} />
        {result.assumptions.length > 0 && (
          <details>
            <summary style={{ cursor: "pointer", fontSize: 13 }}>Assumptions and how it was made</summary>
            <ul style={{ margin: "6px 0", paddingLeft: 18, fontSize: 13 }}>
              <li>Learnt from {result.time.history_from} to {result.time.cutoff}; queued {when(job.created_at)}, ran {when(job.started_at)} to {when(job.finished_at)} on {job.revision_name || "its revision"}'s data as of {when(job.data_read_at)}; engine {result.provenance.engine_version}{pretrainedOn(result.provenance.pretrained_on)}.</li>
              {result.assumptions.map((a, i) => <li key={i}>{a}</li>)}
              {methods.map(m => <li key={m.id}>{m.name}: {versionText(m.version)}<Txt>{m.features.length ? `; learnt from ${m.features.map(featureName).join(", ")}` : ""}</Txt><Txt>{m.failed ? `; failed: ${m.failed}` : ""}</Txt></li>)}
            </ul>
          </details>
        )}
      </Step>
      <Step n={4} title="Save it into the plan"
        hint={destination ? <>Saves {valuesName}<Txt>{adjusted ? ", with your changes," : ""}</Txt> <Txt>into </Txt>{destination.label}, as if you typed it.</> : undefined}>
        <SavePanel job={job} widgetId={widgetId} dest={dest} hasDest={dests.length > 0} values={values} valuesName={valuesName}
          confirm={confirm} adjustments={adjustments} onSaved={() => void planQ.refetch()} planStamp={planFingerprint(planQ.data)} fmt={destFmt} />
      </Step>
    </>
  );
}

// What is forecast on its own, in the grid's words (owner, 2026-12-30:
// "series" said nothing): each combination of the members of the
// dimensions it runs by besides time, "each combination of market and
// product"; the chart's total adds them up.
interface ComboWords { of: string; each: string; all: (n: number) => string; count: (n: number) => string }

function comboWords(names?: string[]): ComboWords {
  const n = (names ?? []).map(x => x.toLowerCase());
  const of = n.length <= 1 ? (n[0] ?? "") : `${n.slice(0, -1).join(", ")} and ${n[n.length - 1]}`;
  return {
    of,
    each: of ? `each combination of ${of}` : "each combination of members",
    all: k => `Total of ${k} combination${k === 1 ? "" : "s"}`,
    count: k => `${k} combination${k === 1 ? "" : "s"}`,
  };
}

const capital = (t: string) => t.charAt(0).toUpperCase() + t.slice(1);

/** x rounded up to a round number for an axis' top: 10,473 → 11,000; 0.37 → 0.4. */
function niceCeil(x: number): number {
  if (!(x > 0)) return x;
  const step = Math.pow(10, Math.floor(Math.log10(x))) / 2;
  return Math.ceil(x / step) * step;
}

// Which offered algorithms learn from other metrics: said under the tick
// boxes, short (owner, 2026-12-30: "too many hardcoded explanations").
function learnersNote(methods: ForecastMethodInfo[]): string {
  const learners = methods.filter(m => m.covariates).map(m => m.name);
  return learners.length ? `Used by ${learners.join(" and ")}; the others ignore them.` : "No algorithm offered here uses them.";
}

/** A series' key as text, its dimensions in order: to match a series with the plan's values. */
function keyText(key: Record<string, string>): string {
  return Object.keys(key).sort().map(d => `${d}=${key[d]}`).join("&");
}

/** What the legend does not say: the baseline, the band, dragging, the plan line. */
function ChartKey({ result, methodName, planLabel, single, drag }: {
  result: ForecastResult; methodName: (id: string) => string; planLabel: string; single: boolean; drag?: boolean;
}) {
  const level = result.settings.levels?.[0];
  const parts = [
    `Baseline: ${methodName(result.settings.baseline)}`,
    single && level ? `shaded: ${level}% interval` : "",
    drag ? (single ? "drag a forecast point to change it" : "drag a forecast point to change it, spread over its combinations") : "",
  ].filter(Boolean);
  return <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{parts.join(" · ")}<Txt>{planLabel ? ` · ${planLabel}: what the plan holds now` : ""}</Txt></div>;
}

function IssueList({ result, keyLabel, cw }: { result: ForecastResult; keyLabel: (k: Record<string, string>) => string; cw: ComboWords }) {
  const shown = result.issues.filter(i => i.severity !== "info" || i.code === "unsupported_capability");
  if (!shown.length) return null;
  const tone = (s: string) => (s === "refused" || s === "excluded" ? "warning" : "info") as "warning" | "info";
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
      {shown.map((i, n) => (
        <InlineAlert key={n} tone={tone(i.severity)}>
          <span><Txt>{i.count ? `${cw.count(i.count)}: ` : ""}</Txt><Txt>{i.message}</Txt></span>
          {i.series && i.series.length > 0 && (
            <details style={{ marginTop: 4 }}>
              <summary style={{ cursor: "pointer", fontSize: 12 }}>Which</summary>
              <span style={{ fontSize: 12, display: "block", maxHeight: 160, overflow: "auto" }}>{i.series.map(keyLabel).join(", ")}<Txt>{i.count > i.series.length ? `, and ${i.count - i.series.length} more` : ""}</Txt></span>
            </details>
          )}
        </InlineAlert>
      ))}
    </div>
  );
}

function valuesOf(s: ForecastSeries, values: string): number[] | null {
  const pick = values === "selected" ? (s.selected ? s.forecasts[s.selected] : undefined)
    : values === "reconciled" ? s.reconciled : s.forecasts[values];
  return pick ? pick.mean.map(v => v ?? NaN) : null;
}

/** Periods in a year, by the time grain the engine reports. */
const PERIODS_PER_YEAR: Record<string, number> = { day: 365, week: 52, month: 12, quarter: 4, year: 1 };

function ForecastChart({ result, setup, series, values, methodName, valueAt, onDrag, planAt, planLabel, fmt, picked, onPick }: {
  fmt?: ValueFormat;
  /** The period the dashboard has chosen (its code), marked on the chart. */
  picked?: string;
  /** A period clicked: the dashboard's other widgets follow it. */
  onPick?: (code: string) => void;
  result: ForecastResult;
  setup: ForecastWidgetSetup;
  series: ForecastSeries[];
  values: string;
  methodName: (id: string) => string;
  /** A series' forecast value at period h, a dragged one included. */
  valueAt?: (s: ForecastSeries, h: number) => number;
  /** Where dragging is allowed: the shown line's new value at period h. */
  onDrag?: (h: number, value: number) => void;
  /** What the plan holds now for a series at period h (undefined: not read yet; null: blank). */
  planAt?: (s: ForecastSeries, h: number) => number | null | undefined;
  planLabel?: string;
}) {
  const periods = setup.time?.periods ?? [];
  const index = new Map(periods.map((p, i) => [p.code, i]));
  const cutoff = index.get(result.time.cutoff) ?? -1;
  const first = Math.min(...series.map(s => index.get(s.start) ?? cutoff));
  const baseline = result.settings.baseline;
  const single = series.length === 1 ? series[0] : null;
  const level = String(result.settings.levels?.[0] ?? "");
  const rows: Record<string, unknown>[] = [];
  for (let i = Math.max(0, first); i <= cutoff; i++) {
    let actual = 0;
    let any = false;
    for (const s of series) {
      const at = i - (index.get(s.start) ?? 0);
      const v = s.history?.[at];
      if (at >= 0 && v !== null && v !== undefined) { actual += v; any = true; }
    }
    rows.push({ period: periods[i]?.label ?? String(i), code: periods[i]?.code ?? "", actual: any ? actual : null });
  }
  const sumOf = (pick: (s: ForecastSeries) => number | undefined): number | null => {
    let total = 0;
    for (const s of series) {
      const v = pick(s);
      if (v === undefined || !Number.isFinite(v)) return null;
      total += v;
    }
    return total;
  };
  // The plan's total: blank cells count as nothing; no line where all are blank.
  const planSum = (h: number): number | null => {
    if (!planAt) return null;
    let total = 0;
    let any = false;
    for (const s of series) {
      const v = planAt(s, h);
      if (typeof v === "number" && Number.isFinite(v)) { total += v; any = true; }
    }
    return any ? total : null;
  };
  result.time.periods.forEach((p, h) => {
    const row: Record<string, unknown> = {
      period: p.label, code: p.code, h,
      forecast: sumOf(s => (valueAt ? valueAt(s, h) : valuesOf(s, values)?.[h])),
      baseline: sumOf(s => s.forecasts[baseline]?.mean[h] ?? NaN),
      plan: planSum(h),
    };
    if (single && level) {
      const f = values === "selected" ? (single.selected ? single.forecasts[single.selected] : undefined)
        : values === "reconciled" ? single.reconciled : single.forecasts[values];
      const lo = f?.lo?.[level]?.[h];
      const hi = f?.hi?.[level]?.[h];
      if (lo !== null && lo !== undefined && hi !== null && hi !== undefined) row.band = [lo, hi];
    }
    rows.push(row);
  });
  // The forecast line starts at the last actual, so the two meet.
  const history = rows.length - result.time.periods.length;
  if (cutoff >= 0 && history > 0) {
    const last = rows[history - 1];
    last.forecast = last.actual;
    last.baseline = last.actual;
  }
  // The periods shown: everything, a recent stretch with the forecast, or
  // any from-to the person picks. The forecast's periods are always in it
  // unless they choose otherwise.
  const [range, setRange] = useState<{ start: number; end: number } | null>(null);
  const start = Math.max(0, Math.min(range?.start ?? 0, rows.length - 1));
  const end = Math.max(start, Math.min(range?.end ?? rows.length - 1, rows.length - 1));
  // A year in the grid's own periods (the engine reads the grain from the
  // periods' dates); where it cannot tell, the ranges count in forecasts.
  const perYear = PERIODS_PER_YEAR[result.time.grain];
  const ahead = result.time.periods.length;
  const quickRanges: { id: string; label: string; n: number | null }[] = [
    { id: "all", label: "Everything", n: null },
    perYear ? { id: "3y", label: "3 years + forecast", n: 3 * perYear } : { id: "3y", label: `${3 * ahead} periods + forecast`, n: 3 * ahead },
    perYear ? { id: "1y", label: "1 year + forecast", n: perYear } : { id: "1y", label: `${ahead} periods + forecast`, n: ahead },
    { id: "fc", label: "Forecast only", n: 0 },
  ];
  const quickStart = (n: number | null) => (n === null ? 0 : Math.max(0, history - n));
  const activeQuick = quickRanges.find(q => quickStart(q.n) === start && end === rows.length - 1)?.id ?? "";
  const shownRows = rows.slice(start, end + 1);
  // The value scale, held still while a point is dragged.
  const [frozen, setFrozen] = useState<[number, number] | null>(null);
  const all = shownRows.flatMap(r => [r.actual, r.forecast, r.baseline, r.plan, ...(Array.isArray(r.band) ? r.band : [])])
    .filter((v): v is number => typeof v === "number" && Number.isFinite(v));
  const lo = all.length ? Math.min(0, ...all) : 0;
  const hi = all.length ? niceCeil(Math.max(...all) * 1.1) || 1 : 1;
  const domain: [number, number] = frozen ?? [lo, hi];
  const valuesLabel = values === "selected" ? "Forecast (chosen algorithms)" : values === "reconciled" ? "Forecast (reconciled)" : `Forecast (${methodName(values)})`;

  // Zoom by dragging across the chart (owner, 2026-12-30: "i cant zoom in
  // to the section"): the periods between where the press starts and ends
  // become the range shown; a double click, or Everything, shows all again.
  // A press on a forecast point drags the point instead.
  const [zoomSel, setZoomSel] = useState<{ a: string; b: string } | null>(null);
  const labelOf = (e: unknown) => {
    const l = (e as { activeLabel?: string | number } | null)?.activeLabel;
    return l === undefined || l === null ? "" : String(l);
  };
  const rowIndex = (label: string) => rows.findIndex(r => String(r.period) === label);
  const finishZoom = () => {
    if (zoomSel) {
      const [i, j] = [rowIndex(zoomSel.a), rowIndex(zoomSel.b)].sort((x, y) => x - y);
      if (i >= 0 && j > i) setRange({ start: i, end: j });
      // A click, not a drag: that period is chosen for the whole dashboard.
      else if (i >= 0 && onPick && rows[i].code) onPick(String(rows[i].code));
    }
    setZoomSel(null);
  };
  const pickedLabel = picked ? rows.find(r => r.code === picked)?.period : undefined;
  // The label on the side with room: right of a period in the first half, left of one in the second.
  const pickedLeft = pickedLabel !== undefined && shownRows.findIndex(r => r.period === pickedLabel) < shownRows.length / 2;
  const startDrag = (h: number) => (e: React.MouseEvent<SVGElement>) => {
    if (!onDrag) return;
    e.preventDefault();
    e.stopPropagation();
    const svg = (e.target as SVGElement).ownerSVGElement;
    const grid = svg?.querySelector(".recharts-cartesian-grid");
    if (!grid) return;
    const box = grid.getBoundingClientRect();
    const [a, b] = domain;
    setFrozen([a, b]);
    const move = (ev: MouseEvent) => {
      const y = Math.min(Math.max(ev.clientY, box.top), box.bottom);
      onDrag(h, b - ((y - box.top) / box.height) * (b - a));
    };
    const up = () => { window.removeEventListener("mousemove", move); window.removeEventListener("mouseup", up); setFrozen(null); };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };
  const dot = (props: { cx?: number; cy?: number; payload?: Record<string, unknown>; index?: number }) => {
    const h = props.payload?.h;
    if (props.cx === undefined || props.cy === undefined || typeof h !== "number") return <g key={props.index} />;
    return onDrag
      ? <circle key={props.index} cx={props.cx} cy={props.cy} r={6} fill={CHART_COLORS[1]} stroke="var(--color-surface)" strokeWidth={1.5}
          style={{ cursor: "ns-resize" }} onMouseDown={startDrag(h)}><title>Drag up or down to change this value</title></circle>
      : <circle key={props.index} cx={props.cx} cy={props.cy} r={2} fill={CHART_COLORS[1]} />;
  };
  const periodOptions = rows.map((r, i) => ({ value: String(i), label: String(r.period) }));
  return (
    <ResultPanel title={`${result.metric.label || result.metric.name} by period`} height={0}>{full => (
    <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
      <div style={{ display: "flex", gap: 12, alignItems: "start", flexWrap: "wrap", fontSize: 12 }}>
        <Field label="Periods shown">
          <SegmentedControl aria-label="Periods shown" value={activeQuick}
            segments={quickRanges.map(q => ({ id: q.id, label: q.label }))}
            onChange={id => {
              const q = quickRanges.find(x => x.id === id);
              if (q) setRange(q.n === null ? null : { start: quickStart(q.n), end: rows.length - 1 });
            }} />
        </Field>
        <Field label="Show from">
          <SearchSelect ariaLabel="Show from" value={String(start)} width={140} options={periodOptions.slice(0, end + 1)}
            onChange={v => v !== "" && setRange({ start: Number(v), end })} />
        </Field>
        <Field label="to">
          <SearchSelect ariaLabel="Show to" value={String(end)} width={140} options={periodOptions.slice(start)}
            onChange={v => v !== "" && setRange({ start, end: Number(v) })} />
        </Field>
      </div>
      <span style={{ fontSize: 12, color: "var(--color-text-muted)" }}>Click: show that period in the grids · drag: zoom in · double-click: show all</span>
      <div style={{ width: "100%", height: full ? "calc(100vh - 230px)" : 300, minHeight: 300, userSelect: "none", cursor: zoomSel ? "col-resize" : "crosshair" }}
        onDoubleClick={() => { setRange(null); setZoomSel(null); }}>
        <ResponsiveContainer>
          <ComposedChart data={shownRows} margin={{ top: 6, right: 12, bottom: 0, left: 0 }}
            onMouseDown={e => { const l = labelOf(e); if (l) setZoomSel({ a: l, b: l }); }}
            onMouseMove={e => { const l = labelOf(e); if (zoomSel && l && l !== zoomSel.b) setZoomSel({ ...zoomSel, b: l }); }}
            onMouseUp={finishZoom}
            onMouseLeave={() => setZoomSel(null)}>
            <CartesianGrid stroke="var(--color-border)" strokeDasharray="3 3" />
            <XAxis dataKey="period" tick={{ fontSize: 11 }} minTickGap={8} interval="preserveStartEnd" />
            <YAxis tick={{ fontSize: 11 }} tickFormatter={v => formatValue(Number(v), fmt)} width={72} domain={domain} allowDataOverflow />
            <Tooltip formatter={(v, name) => [Array.isArray(v) ? `${formatValue(Number(v[0]), fmt)} to ${formatValue(Number(v[1]), fmt)}` : formatValue(Number(v), fmt), name]} />
            <Legend wrapperStyle={{ fontSize: 12 }} />
            {single && level && <Area type="monotone" dataKey="band" name={`${level}% interval`} stroke="none" fill={CHART_COLORS[1]} fillOpacity={0.18} isAnimationActive={false} />}
            {/* Where points are dragged, no line's hover dot is drawn: the
                baseline's lay over a forecast point and took the press. */}
            <Line type="monotone" dataKey="actual" name="Actual" stroke={CHART_COLORS[0]} dot={false} activeDot={onDrag ? false : undefined} strokeWidth={2} isAnimationActive={false} />
            <Line type="monotone" dataKey="baseline" name={`Baseline (${methodName(baseline)})`} stroke={CHART_COLORS[3]} strokeDasharray="4 3" dot={false} activeDot={onDrag ? false : undefined} isAnimationActive={false} />
            {planLabel && <Line type="monotone" dataKey="plan" name={planLabel} stroke={CHART_COLORS[2]} strokeDasharray="2 3" strokeWidth={2}
              dot={{ r: 2 }} activeDot={onDrag ? false : undefined} connectNulls isAnimationActive={false} />}
            <Line type="monotone" dataKey="forecast" name={valuesLabel} stroke={CHART_COLORS[1]} strokeWidth={2} dot={dot} activeDot={onDrag ? false : undefined} isAnimationActive={false} />
            {pickedLabel !== undefined && <ReferenceLine x={String(pickedLabel)} stroke="var(--color-text-strong)" strokeDasharray="3 3"
              label={{ value: String(pickedLabel), position: pickedLeft ? "insideTopLeft" : "insideTopRight", fontSize: 11, fill: "var(--color-text-strong)" }} />}
            {zoomSel && zoomSel.a !== zoomSel.b && (
              <ReferenceArea x1={zoomSel.a} x2={zoomSel.b} fill="var(--color-brand-solid)" fillOpacity={0.12} stroke="var(--color-brand-solid)" strokeOpacity={0.4} />
            )}
          </ComposedChart>
        </ResponsiveContainer>
      </div>
    </div>
    )}</ResultPanel>
  );
}

function MethodTable({ result, shown, values, onPick, fmt, cw, featureName }: {
  featureName: (id: string) => string;
  result: ForecastResult; shown: ForecastSeries | null; values: string; onPick: (values: string) => void; fmt?: ValueFormat; cw: ComboWords;
}) {
  const bt = result.backtest;
  const methods = result.methods ?? [];
  if (!bt) return null;
  const score = (id: string) => (shown ? shown.scores[id] : bt.overall[id]);
  return (
    <div>
      <div style={{ fontSize: 13, marginBottom: 4 }}>
        Tested on the past{shown ? " of this combination" : ` of ${cw.count(bt.compared_on)}`}, {bt.windows} time<Txt>{bt.windows === 1 ? "" : "s"}</Txt><Txt>: lower WAPE is better. Click an algorithm to show it.</Txt>
      </div>
      <Table>
        <thead>
          <Tr><Th>Algorithm</Th><Th>WAPE</Th><Th>MAE</Th><Th>Bias</Th><Th>{shown ? "Chosen" : "Chosen for"}</Th><Th>Version</Th></Tr>
        </thead>
        <tbody>
          <Tr onClick={() => onPick("selected")} style={{ cursor: "pointer", background: values === "selected" ? "var(--color-brand-subtle, var(--color-surface-muted))" : undefined }}
            aria-selected={values === "selected"}>
            <Td><strong>{capital(`the algorithm chosen for ${cw.each}`)}</strong></Td><Td>—</Td><Td>—</Td><Td>—</Td>
            <Td style={{ whiteSpace: "normal" }}>{shown ? methods.find(m => m.id === shown.selected)?.name ?? "—" : `the best for ${cw.each}`}</Td><Td />
          </Tr>
          {methods.map(m => {
            const sc = score(m.id);
            const on = values === m.id;
            return (
              <Tr key={m.id} onClick={() => !m.failed && onPick(m.id)} aria-selected={on}
                style={{ cursor: m.failed ? "default" : "pointer", background: on ? "var(--color-brand-subtle, var(--color-surface-muted))" : undefined }}>
                <Td style={{ whiteSpace: "normal" }}><Txt>{on ? <strong>{m.name}</strong> : m.name}</Txt><Txt>{m.id === bt.baseline ? " (baseline)" : ""}</Txt><Txt>{m.failed ? " — failed" : ""}</Txt>
                  {m.features.length > 0 && <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>learnt from {m.features.map(featureName).join(", ")}</div>}</Td>
                <Td>{pct(sc?.wape)}</Td>
                <Td>{formatValue(sc?.mae, fmt)}</Td>
                <Td>{pct(sc?.bias_pct)}</Td>
                <Td>{shown ? (shown.selected === m.id ? "Yes" : "") : cw.count(bt.selected[m.id] ?? 0)}</Td>
                <Td style={{ fontSize: 12, whiteSpace: "normal" }}>{versionText(m.version)}</Td>
              </Tr>
            );
          })}
        </tbody>
      </Table>
    </div>
  );
}

// ── preview and save ────────────────────────────────────────────────────────

function SavePanel({ job, widgetId, dest, hasDest, values, valuesName, confirm, adjustments, onSaved, planStamp, fmt }: {
  fmt?: ValueFormat;
  job: ServiceJob;
  widgetId: string;
  dest: number;
  hasDest: boolean;
  values: string;
  valuesName: string;
  confirm: ReturnType<typeof useConfirm>["confirm"];
  adjustments: ForecastAdjustment[];
  onSaved: () => void;
  /** The plan's values, fingerprinted: the preview's "now" follows them. */
  planStamp: string;
}) {
  const qc = useQueryClient();
  const [saved, setSaved] = useState("");
  const [saveError, setSaveError] = useState("");
  const [previewSearch, setPreviewSearch] = useState("");
  const body = { destination: dest, method: values, ...(adjustments.length ? { adjustments } : {}) };
  // The preview follows every choice above (series shown, values, plan,
  // dragged points) and every change to the plan: it is what Save writes.
  const previewQ = useQuery({
    queryKey: ["forecast-preview", widgetId, job.id, dest, values, JSON.stringify(adjustments), planStamp],
    queryFn: () => api.previewForecastSave(widgetId, job.id, body),
    enabled: hasDest && dest >= 0,
    placeholderData: prev => prev,
    staleTime: 2000,
  });
  const preview = previewQ.data ?? null;
  const doSave = useMutation({
    mutationFn: () => api.saveForecast(widgetId, job.id, body),
    onSuccess: r => {
      setSaveError("");
      setSaved(`Saved ${num(r.cells)} values into ${r.destination}. The plan line on the chart now shows them.`);
      onSaved();
      void qc.invalidateQueries({ queryKey: ["forecast-run", widgetId, job.id] });
      void qc.invalidateQueries({ queryKey: ["forecast-runs", widgetId] });
    },
    onError: e => setSaveError(errorText(e)),
  });
  if (!hasDest) return <InlineAlert tone="info">This widget saves no forecast of this metric.</InlineAlert>;
  const memberLabel = (dim: string, code: string) => preview?.labels?.[dim]?.[code] ?? code;
  const previewRows = matching(preview?.rows ?? [], previewSearch,
    r => (preview?.dimensions ?? []).map(d => `${r.members[d.id]} ${memberLabel(d.id, r.members[d.id])}`).join(" "));
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
      {previewQ.error && <InlineAlert tone="danger">{errorText(previewQ.error)}</InlineAlert>}
      {preview && (
        <>
          {preview.data_changed_warning && <InlineAlert tone="warning">{preview.data_changed_warning}</InlineAlert>}
          {(preview.refused ?? []).length > 0 && (
            <InlineAlert tone="danger">
              {preview.refused.length} value<Txt>{preview.refused.length === 1 ? "" : "s"}</Txt> <Txt>cannot be written by you, so nothing would be saved: </Txt>{preview.refused[0].error}
            </InlineAlert>
          )}
          <span style={{ fontSize: 13 }}>
            {num(preview.cells)} values into {preview.destination.metric_label}
            <Txt>{preview.destination.fixed_members && Object.keys(preview.destination.fixed_members).length > 0
              ? ` at ${Object.entries(preview.destination.fixed_members).map(([d, c]) => memberLabel(d, c)).join(", ")}` : ""}</Txt><Txt>: in total </Txt>{formatValue(preview.total, fmt)}, where the plan holds {formatValue(preview.current_total, fmt)} now.
            <Txt>{preview.adjusted_by_hand ? ` ${num(preview.adjusted_by_hand)} of them changed by hand on the chart.` : ""}</Txt>
            <Txt>{preview.accuracy_values ? ` With them, ${num(preview.accuracy_values)} accuracy figures into their metrics.` : ""}</Txt>
            <Txt>{previewQ.isFetching ? " Updating…" : ""}</Txt>
          </span>
        </>
      )}
      <div style={{ display: "flex", gap: 8, alignItems: "center", flexWrap: "wrap" }}>
        <Button variant="primary" disabled={!preview?.can_save || doSave.isPending || previewQ.isFetching}
          onClick={() => confirm({
            title: "Save this forecast into the plan?",
            body: `${num(preview?.cells)} values of ${valuesName} will be written into ${preview?.destination.label} (${preview?.destination.metric_label}), with your rights, as if you typed them. The run and its data cutoff ${preview?.data_cutoff} are recorded with them.`,
            confirmLabel: "Save", destructive: false, onConfirm: () => doSave.mutate(),
          })}>
          {doSave.isPending ? "Saving…" : `Save ${preview ? num(preview.cells) : ""} values`}
        </Button>
      </div>
      {saveError && <InlineAlert tone="danger">{saveError}</InlineAlert>}
      {saved && <InlineAlert tone="success">{saved}</InlineAlert>}
      {(job.applications ?? []).map((a, i) => (
        <span key={i} style={{ fontSize: 12, color: "var(--color-text-muted)" }}>
          Saved into {a.destination} on {when(a.at)}: {num(a.cells)} values ({a.method === "selected" ? "chosen algorithms" : a.method}), learnt from {a.revision || "its revision"}'s data as of {when(a.data_read_at)}<Txt>{a.data_changed_since_read === "yes" ? ", which had changed by then" : ""}</Txt><Txt>.</Txt>
        </span>
      ))}
      {preview && (preview.rows ?? []).length > 0 && (
        <details>
          <summary style={{ cursor: "pointer", fontSize: 13 }}>The values, now and as they would be saved<Txt>{preview.shown < preview.cells ? ` (the first ${num(preview.shown)})` : ""}</Txt></summary>
          <ResultPanel title="The values to save" height={320}
            count={previewSearch ? `${num(previewRows.length)} of ${num((preview.rows ?? []).length)} match` : `${num((preview.rows ?? []).length)} values`}
            search={previewSearch} onSearch={setPreviewSearch} searchLabel="Search the values">{() => (
            <Table>
              <thead>
                <Tr>{(preview.dimensions ?? []).map(d => <Th key={d.id}>{d.name}</Th>)}<Th>In the plan now</Th><Th>Would be saved</Th></Tr>
              </thead>
              <tbody>
                {previewRows.map((r, i) => (
                  <Tr key={i}>
                    {(preview.dimensions ?? []).map(d => <Td key={d.id}>{memberLabel(d.id, r.members[d.id])}</Td>)}
                    <Td>{formatValue(r.current, fmt)}</Td>
                    <Td>{formatValue(r.value, fmt)}</Td>
                  </Tr>
                ))}
              </tbody>
            </Table>
          )}</ResultPanel>
        </details>
      )}
    </div>
  );
}

// ── history ─────────────────────────────────────────────────────────────────

function RunHistory({ runs, current, setup, onOpen, onReuse }: {
  runs: ServiceJob[];
  current: string;
  setup: ForecastWidgetSetup;
  onOpen: (id: string) => void;
  onReuse: (job: ServiceJob) => void;
}) {
  if (!runs.length) return null;
  const metricLabel = (j: ServiceJob) => {
    const id = ((j.input as Record<string, unknown>).target as { metric_id?: string } | undefined)?.metric_id;
    return setup.metrics?.find(m => m.id === id)?.label ?? "A metric of another revision";
  };
  const statusColor = (s: string) => (s === "succeeded" ? "success" : s === "failed" ? "danger" : s === "cancelled" ? "neutral" : "info") as "success" | "danger" | "neutral" | "info";
  return (
    <details open={runs.length > 0 && !current}>
      <summary style={{ cursor: "pointer", fontSize: 13 }}>Your forecasts ({runs.length})</summary>
      <Table style={{ marginTop: 6 }}>
        <thead><Tr><Th>Queued</Th><Th>Ran</Th><Th>Revision</Th><Th>Metric</Th><Th>Status</Th><Th>Saved</Th><Th /></Tr></thead>
        <tbody>
          {runs.map(j => (
            <Tr key={j.id} style={j.id === current ? { background: "var(--color-selected-subtle, transparent)" } : undefined}>
              <Td>{when(j.created_at)}</Td>
              <Td style={{ whiteSpace: "normal" }}>{j.started_at ? `${when(j.started_at)} to ${when(j.finished_at)}` : "—"}</Td>
              <Td style={{ whiteSpace: "normal" }}>{j.revision_name || "—"}</Td>
              <Td>{metricLabel(j)}</Td>
              <Td><Badge color={statusColor(j.status)}>{j.status}</Badge></Td>
              <Td>{(j.applications ?? []).length ? `${j.applications!.length}×` : ""}</Td>
              <Td style={{ whiteSpace: "nowrap" }}>
                <Button size="sm" variant="ghost" onClick={() => onOpen(j.id)}>Open</Button>
                <Button size="sm" variant="ghost" onClick={() => onReuse(j)}>Use these settings</Button>
              </Td>
            </Tr>
          ))}
        </tbody>
      </Table>
    </details>
  );
}
