import { useQuery } from "@tanstack/react-query";
import { api, type DevDimension, type ForecastAccuracyDest, type ForecastDestination, type ForecastKPI, type ForecastWidgetConfig, type GridDef, type Metric } from "../../api/client";
import { Button, Checkbox, Field, InlineAlert, NumberInput, SearchSelect, Select, TextInput, Txt } from "../../ui";
import { ChipPicks } from "../../ui/ChipPicks";
import { PageLink, WidgetGridField } from "./WidgetSource";

// A developer's settings of a Forecast widget (MAN-01): the metrics people
// may forecast, the dimensions they may filter by, the methods, the limits
// on their settings, and where results are saved. The gateway checks them
// against the model when the dashboard is saved (gateway/forecast_widget.go).
//
// The same settings describe a forecast that runs by itself (mode
// "automation": a rule's, a schedule's, a workflow step's): one metric, the
// members it forecasts, the methods it compares and where it may be saved.


const EMPTY: ForecastWidgetConfig = { metric_ids: [], horizon: 6, max_horizon: 12, auto_selection: true, levels: [80, 95], destinations: [] };

const WORDS = {
  widget: {
    metrics: "Metrics people may forecast", narrow: "People may narrow it by", opens: "when it opens", all: "All the person may see",
    methods: "Algorithms offered", auto: "People may leave the choice of algorithm to the backtest", features: "Other metrics people may let the forecast learn from",
    reconcile: "Not offered",
  },
  automation: {
    metrics: "Metric forecast", narrow: "Narrowed by", opens: "forecast", all: "All the person it runs as may see",
    methods: "Algorithms compared", auto: "The backtest chooses the algorithm for each series (off: the one algorithm chosen)", features: "Other metrics the forecast learns from",
    reconcile: "No",
  },
};

export function ForecastWidgetSettings({ grid, revisionId, modelId, value, onChange, mode = "widget", grids, onGridChange }: {
  grid: GridDef | undefined;
  /** The revision's grids and a change of the widget's grid (the designer): the first field. */
  grids?: GridDef[];
  onGridChange?: (gridId: string) => void;
  revisionId: string;
  modelId: string;
  value: ForecastWidgetConfig | undefined;
  onChange: (next: ForecastWidgetConfig) => void;
  mode?: "widget" | "automation";
}) {
  const cfg = value ?? EMPTY;
  const words = WORDS[mode];
  const auto = mode === "automation";
  const { data: dims = [] } = useQuery({ queryKey: ["dev-dimensions-all", revisionId], queryFn: () => api.getDevDimensions(revisionId) });
  const { data: metrics = [] } = useQuery({ queryKey: ["metrics", revisionId], queryFn: () => api.getMetrics(revisionId) });
  const { data: library } = useQuery({ queryKey: ["forecast-library", modelId], queryFn: () => api.forecastLibrary(modelId), enabled: !!modelId });
  if (!grid) {
    return grids && onGridChange
      ? <WidgetGridField grids={grids} gridId="" onChange={onGridChange} metrics={0} dimensions={0} />
      : <p style={{ fontSize: 12, color: "var(--color-text-muted)" }}>Choose the grid first.</p>;
  }

  const set = (patch: Partial<ForecastWidgetConfig>) => onChange({ ...cfg, ...patch });
  const dimById = new Map((dims as DevDimension[]).map(d => [d.id, d]));
  const metricById = new Map((metrics as Metric[]).map(m => [m.id, m]));
  const name = (d?: { name: string; label?: string }) => d?.label || d?.name || "";
  const gridDims = grid.dimension_ids.map(id => dimById.get(id)).filter((d): d is DevDimension => !!d);
  const timeDims = gridDims.filter(d => d.dimension_type === "time");
  const timeDim = dimById.get(cfg.time_dimension_id || timeDims[0]?.id || "");
  const otherDims = gridDims.filter(d => d.id !== timeDim?.id);
  const numeric = grid.metric_ids.map(id => metricById.get(id)).filter((m): m is Metric => !!m && m.format !== "text" && m.format !== "picklist");
  const inputs = (metrics as Metric[]).filter(m => m.is_input && m.format !== "text" && m.format !== "picklist");
  const periods = (timeDim?.members ?? []).filter(m => m.time_index !== undefined && !m.formula);
  // The methods the Library has on for this model (and at a version the
  // engine offers): what the widget can offer. One chosen here that the
  // Library turns off, pins to another version or no longer holds is said
  // below, not offered silently to nobody.
  const libraryUp = library?.service_status.state === "running";
  const methods = (library?.methods ?? []).filter(m => m.usable);
  const unusable = libraryUp ? (cfg.method_ids ?? []).filter(id => !methods.some(m => m.id === id)) : [];
  const methodLabel = (id: string) => library?.methods.find(m => m.id === id)?.name ?? id;
  const picksOf = (list: string[] | undefined) => new Set(list ?? []);

  const setDest = (i: number, patch: Partial<ForecastDestination>) =>
    set({ destinations: cfg.destinations.map((d, j) => (j === i ? { ...d, ...patch } : d)) });

  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 10 }}>
      {grids && onGridChange && <WidgetGridField grids={grids} gridId={grid.id} onChange={onGridChange} metrics={numeric.length} dimensions={gridDims.length} />}
      <Field label={words.metrics} description={auto ? "The grid's metrics: choose the one forecast." : "The grid's metrics. The highlighted ones are offered to people to forecast."}>
        <ChipPicks searchable ariaLabel={words.metrics} items={numeric.map(m => ({ id: m.id, label: m.label || m.name, text: `${m.label} ${m.name}` }))}
          isOn={id => picksOf(cfg.metric_ids).has(id)}
          set={(ids, on) => {
            if (auto) {
              // One metric: choosing one replaces the other.
              const id = ids[ids.length - 1];
              set({ metric_ids: on && id ? [id] : [], destinations: cfg.destinations.map(d => ({ ...d, source_metric_id: on && id ? id : "" })) });
              return;
            }
            const next = picksOf(cfg.metric_ids);
            for (const id of ids) { if (on) next.add(id); else next.delete(id); }
            set({ metric_ids: numeric.map(m => m.id).filter(id => next.has(id)) });
          }} />
      </Field>
      {timeDims.length > 1 && (
        <Field label="Forecast along">
          <Select value={cfg.time_dimension_id ?? ""} onChange={e => set({ time_dimension_id: e.target.value || undefined })}>
            {timeDims.map(d => <option key={d.id} value={d.id}>{name(d)}</option>)}
          </Select>
        </Field>
      )}
      {!timeDim && <InlineAlert tone="warning">The grid has no time dimension: a forecast runs along one.</InlineAlert>}
      <Field label={words.narrow} description={auto ? "The grid's dimensions other than time: choose those whose members the forecast is limited to." : "The grid's dimensions other than time. People may filter the forecast by the highlighted ones; below, what each shows when the widget opens."}>
        <ChipPicks searchable ariaLabel="Filter dimensions" items={otherDims.map(d => ({ id: d.id, label: name(d), text: `${d.label} ${d.name}` }))}
          isOn={id => picksOf(cfg.filter_dimension_ids).has(id)}
          set={(ids, on) => {
            const next = picksOf(cfg.filter_dimension_ids);
            for (const id of ids) { if (on) next.add(id); else next.delete(id); }
            const filter_dimension_ids = otherDims.map(d => d.id).filter(id => next.has(id));
            const default_filters = Object.fromEntries(Object.entries(cfg.default_filters ?? {}).filter(([d]) => next.has(d)));
            set({ filter_dimension_ids, default_filters });
          }} />
      </Field>
      {(cfg.filter_dimension_ids ?? []).map(id => {
        const d = dimById.get(id);
        if (!d) return null;
        return (
          <Field key={id} label={`${name(d)} ${words.opens}`}>
            <SearchSelect ariaLabel={`${name(d)} ${words.opens}`} value={cfg.default_filters?.[id]?.[0] ?? ""} empty={words.all}
              options={d.members.filter(m => !m.formula).map(m => ({ value: m.code, label: m.label || m.code, hint: m.code }))}
              onChange={v => {
                const default_filters = { ...(cfg.default_filters ?? {}) };
                if (v) default_filters[id] = [v]; else delete default_filters[id];
                set({ default_filters });
              }} />
          </Field>
        );
      })}
      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(140px, 1fr))", gap: 8 }}>
        <Field label="Learn from">
          <SearchSelect ariaLabel="Learn from" value={cfg.history_from ?? ""} empty="The first period"
            options={periods.map(m => ({ value: m.code, label: m.label || m.code }))}
            onChange={v => set({ history_from: v || undefined })} />
        </Field>
        <Field label="Learn up to">
          <Select value={cfg.history_to ?? ""} onChange={e => set({ history_to: (e.target.value || undefined) as ForecastWidgetConfig["history_to"] })}>
            <option value="">The last period with a value</option>
            <option value="previous_period">The period before the one it runs in</option>
          </Select>
        </Field>
        <Field label="Periods ahead">
          <NumberInput min={1} max={auto ? 400 : cfg.max_horizon} value={cfg.horizon} onChange={e => {
            const horizon = Math.max(1, Math.min(400, Number(e.target.value) || 1));
            set(auto ? { horizon, max_horizon: horizon } : { horizon });
          }} />
        </Field>
        {!auto && (
          <Field label="At most">
            <NumberInput min={1} max={400} value={cfg.max_horizon} onChange={e => set({ max_horizon: Math.max(1, Number(e.target.value) || 1) })} />
          </Field>
        )}
        <Field label="Backtest windows">
          <NumberInput min={0} max={12} value={cfg.validation_windows ?? 3} onChange={e => set({ validation_windows: Math.max(0, Math.min(12, Number(e.target.value) || 0)) })} />
        </Field>
      </div>
      <Field label={words.methods} description={library?.service_status.state === "running" ? "The algorithms on for this model in the Library. The highlighted ones are offered; none highlighted: all of them." : "Forecasting is not running, so its algorithms cannot be listed."}>
        <span style={{ fontSize: 12 }}><PageLink href="page:Developer › Library">Open the Library</PageLink> to turn algorithms on or off for the model.</span>
        <ChipPicks searchable ariaLabel={words.methods} items={methods.map(m => ({ id: m.id, label: m.name, text: `${m.name} ${m.category}` }))}
          isOn={id => picksOf(cfg.method_ids).has(id)}
          set={(ids, on) => {
            const next = picksOf(cfg.method_ids);
            for (const id of ids) { if (on) next.add(id); else next.delete(id); }
            set({ method_ids: methods.map(m => m.id).filter(id => next.has(id)) });
          }} />
      </Field>
      {unusable.length > 0 && (
        <InlineAlert tone="warning">
          Not usable now, so not offered: {unusable.map(methodLabel).join(", ")}. The Library has {unusable.length === 1 ? "it" : "them"} turned off for this model,
          pinned to a version the engine does not run, or no longer holds {unusable.length === 1 ? "it" : "them"}.
          <Button size="sm" variant="ghost" onClick={() => set({ method_ids: (cfg.method_ids ?? []).filter(id => !unusable.includes(id)) })}>Take {unusable.length === 1 ? "it" : "them"} off</Button>
        </InlineAlert>
      )}
      <Checkbox label={words.auto} checked={cfg.auto_selection} onChange={e => set({ auto_selection: e.target.checked })} />
      {auto && !cfg.auto_selection && (cfg.method_ids ?? []).length !== 1 && <InlineAlert tone="warning">Choose exactly one algorithm, or let the backtest choose.</InlineAlert>}
      <Field label="Prediction intervals (%)" description="Up to four, such as 80, 95; none for no intervals.">
        <TextInput value={(cfg.levels ?? []).join(", ")} onChange={e => set({
          levels: e.target.value.split(/[ ,;]+/).map(Number).filter(n => Number.isInteger(n) && n >= 1 && n <= 99).slice(0, 4),
        })} />
      </Field>
      <Field label={words.features} description="The grid's other metrics, such as promotions or price. Some algorithms learn from them how they drive the forecast metric (they are called features); each needs values for every period forecast. The highlighted ones are offered: a person ticks them when running a forecast.">
        <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
          <ChipPicks searchable ariaLabel={words.features}
            items={numeric.filter(m => !cfg.metric_ids.includes(m.id)).map(m => ({ id: m.id, label: m.label || m.name, text: `${m.label} ${m.name}` }))}
            isOn={id => (cfg.features ?? []).some(x => x.metric_id === id)}
            set={(ids, on) => {
              const kept = (cfg.features ?? []).filter(x => !ids.includes(x.metric_id));
              set({ features: on ? [...kept, ...ids.map(id => (cfg.features ?? []).find(x => x.metric_id === id) ?? { metric_id: id, blank: "refuse" as const })] : kept });
            }} />
          {(cfg.features ?? []).map(f => {
            // A metric whose empty cell means none counts blanks as 0 in
            // every forecast; the widget cannot turn that off.
            const byMetric = metricById.get(f.metric_id)?.blank_as_zero === true;
            return (
              <Checkbox key={f.metric_id} label={`${name(metricById.get(f.metric_id))}: a blank cell counts as 0${byMetric ? " (set on the metric)" : ""}`}
                checked={byMetric || f.blank === "zero"} disabled={byMetric} onChange={e => set({
                  features: (cfg.features ?? []).map(x => (x.metric_id === f.metric_id ? { ...x, blank: e.target.checked ? "zero" : "refuse" } : x)),
                })} />
            );
          })}
        </div>
      </Field>
      <Field label="Make totals add up">
        <Select value={cfg.reconcile ?? ""} onChange={e => set({ reconcile: e.target.value || undefined })}>
          <option value="">{words.reconcile}</option>
          {(library?.reconciliation ?? []).filter(r => r.usable || r.id === cfg.reconcile).map(r => <option key={r.id} value={r.id}>{r.name}<Txt>{r.usable ? "" : " (turned off in the Library)"}</Txt></option>)}
        </Select>
      </Field>
      <div className="mvx-prop-section">Where results are saved</div>
      {cfg.destinations.length === 0 && <InlineAlert tone="info">Add at least one destination: an input metric that keeps forecasts apart from approved plans, such as a scenario member "Forecast".</InlineAlert>}
      {cfg.destinations.map((d, i) => {
        const dest = metricById.get(d.metric_id);
        const source = metricById.get(d.source_metric_id);
        const extra = (dest?.dimension_ids ?? []).filter(id => !(source?.dimension_ids ?? []).includes(id));
        return (
          <div key={i} style={{ border: "1px solid var(--color-border)", borderRadius: 6, padding: 8, display: "flex", flexDirection: "column", gap: 6 }}>
            <Field label="Name">
              <TextInput value={d.label} onChange={e => setDest(i, { label: e.target.value })} />
            </Field>
            <Field label="Forecast of">
              <Select value={d.source_metric_id} onChange={e => setDest(i, { source_metric_id: e.target.value })}>
                <option value="">—</option>
                {cfg.metric_ids.map(id => <option key={id} value={id}>{metricById.get(id)?.label || id}</option>)}
              </Select>
            </Field>
            <Field label="Saved into (an existing input metric)">
              <SearchSelect ariaLabel="Saved into" value={d.metric_id} options={inputs.map(m => ({ value: m.id, label: m.label || m.name, hint: m.name }))}
                onChange={v => setDest(i, { metric_id: v, fixed_members: {} })} />
            </Field>
            {extra.map(id => {
              const dim = dimById.get(id);
              return (
                <Field key={id} label={`At ${name(dim)}`}>
                  <SearchSelect ariaLabel={`At ${name(dim)}`} value={d.fixed_members?.[id] ?? ""}
                    options={(dim?.members ?? []).filter(m => !m.formula).map(m => ({ value: m.code, label: m.label || m.code, hint: m.code }))}
                    onChange={v => setDest(i, { fixed_members: { ...(d.fixed_members ?? {}), [id]: v } })} />
                </Field>
              );
            })}
            <Button size="sm" variant="ghost" onClick={() => set({ destinations: cfg.destinations.filter((_, j) => j !== i) })}>Remove</Button>
          </div>
        );
      })}
      <Button size="sm" variant="secondary" onClick={() => set({ destinations: [...cfg.destinations, { label: "Forecast", source_metric_id: cfg.metric_ids[0] ?? "", metric_id: "" }] })}>
        Add a destination
      </Button>
      <div className="mvx-prop-section">Accuracy saved with a forecast</div>
      <p style={{ margin: 0, fontSize: 12, color: "var(--color-text-muted)" }}>
        Each series' backtest figure of the algorithm saved, written into an existing input metric at the series' members (and at
        the data cutoff when the metric runs along time), in the same save as the forecast.
      </p>
      {(cfg.accuracy ?? []).map((a, i) => (
        <AccuracyDestEditor key={i} value={a} kpis={library?.accuracy ?? []} cfgMetrics={cfg.metric_ids} metricById={metricById} dimById={dimById} inputs={inputs} timeDimId={timeDim?.id}
          onChange={next => set({ accuracy: (cfg.accuracy ?? []).map((x, j) => (j === i ? next : x)) })}
          onRemove={() => set({ accuracy: (cfg.accuracy ?? []).filter((_, j) => j !== i) })} />
      ))}
      <Button size="sm" variant="secondary" disabled={!(library?.accuracy ?? []).length}
        onClick={() => set({ accuracy: [...(cfg.accuracy ?? []), { kpi: library?.accuracy?.[0]?.id ?? "", source_metric_id: cfg.metric_ids[0] ?? "", metric_id: "" }] })}>
        Add an accuracy figure
      </Button>
      {!auto && (
        <Checkbox label="People may drag forecast points on the chart before saving (a total's change is spread to its series in proportion)"
          checked={!!cfg.allow_adjust} onChange={e => set({ allow_adjust: e.target.checked })} />
      )}
    </div>
  );
}

function AccuracyDestEditor({ value, kpis, cfgMetrics, metricById, dimById, inputs, timeDimId, onChange, onRemove }: {
  /** The figures the engine's backtest scores (its library). */
  kpis: { id: string; name: string; description?: string }[];
  value: ForecastAccuracyDest; cfgMetrics: string[]; metricById: Map<string, Metric>; dimById: Map<string, DevDimension>;
  inputs: Metric[]; timeDimId?: string; onChange: (v: ForecastAccuracyDest) => void; onRemove: () => void;
}) {
  const source = metricById.get(value.source_metric_id);
  const dest = metricById.get(value.metric_id);
  const extra = (dest?.dimension_ids ?? []).filter(id => id !== timeDimId && !(source?.dimension_ids ?? []).includes(id));
  return (
    <div style={{ border: "1px solid var(--color-border)", borderRadius: 6, padding: 8, display: "flex", flexDirection: "column", gap: 6 }}>
      <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 8 }}>
        <Field label="Figure">
          <Select value={value.kpi} onChange={e => onChange({ ...value, kpi: e.target.value as ForecastKPI })}>
            {!kpis.some(k => k.id === value.kpi) && <option value={value.kpi}>{value.kpi.toUpperCase() || "—"}</option>}
            {kpis.map(k => <option key={k.id} value={k.id}>{k.name}<Txt>{k.description ? `: ${k.description}` : ""}</Txt></option>)}
          </Select>
        </Field>
        <Field label="Of the forecasts of">
          <Select value={value.source_metric_id} onChange={e => onChange({ ...value, source_metric_id: e.target.value })}>
            <option value="">—</option>
            {cfgMetrics.map(id => <option key={id} value={id}>{metricById.get(id)?.label || id}</option>)}
          </Select>
        </Field>
      </div>
      <Field label="Saved into (an existing input metric)">
        <SearchSelect ariaLabel="Accuracy saved into" value={value.metric_id} options={inputs.map(m => ({ value: m.id, label: m.label || m.name, hint: m.name }))}
          onChange={v => onChange({ ...value, metric_id: v, fixed_members: {} })} />
      </Field>
      {extra.map(id => {
        const dim = dimById.get(id);
        return (
          <Field key={id} label={`At ${dim?.label || dim?.name || id}`}>
            <SearchSelect ariaLabel={`At ${dim?.label || dim?.name || id}`} value={value.fixed_members?.[id] ?? ""}
              options={(dim?.members ?? []).filter(m => !m.formula).map(m => ({ value: m.code, label: m.label || m.code, hint: m.code }))}
              onChange={v => onChange({ ...value, fixed_members: { ...(value.fixed_members ?? {}), [id]: v } })} />
          </Field>
        );
      })}
      <Button size="sm" variant="ghost" onClick={onRemove}>Remove</Button>
    </div>
  );
}
