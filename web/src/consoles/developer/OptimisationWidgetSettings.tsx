import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import {
  api, type DevDimension, type ForecastLibraryEntry, type GridDef, type Metric, type OptimisationDefinition, type OptimisationValue,
  type OptimisationWidgetConfig,
} from "../../api/client";
import { Button, Checkbox, Field, InlineAlert, NumberInput, SearchSelect, Select, TextInput } from "../../ui";
import { ChipPicks } from "../../ui/ChipPicks";
import { WidgetGridField } from "./WidgetSource";

// A developer's settings of an Optimisation widget (D23 of
// docs/ADVISOR_FORECASTING_PLAN.md): over the widget's grid, the cells to
// decide (an input metric's, in a slice), what is maximised or minimised,
// the limits and the solver; what a person may narrow, and whether they may
// change a limit's number for one run. The gateway checks them against the
// model when the dashboard is saved (gateway/optimisation.go), and again as
// the person on each run.

/** More dimensions than this: the slice's fields are only the filtered ones, with a list to add one. */
const MANY_DIMS = 6;

const EMPTY: OptimisationWidgetConfig = {
  definition: {
    filters: {}, decision: { metric_id: "", lower: { value: 0 } }, objective: { sense: "maximise", coefficient: { value: 1 } },
    limits: [], solver: "", time_limit_seconds: 30, blank: "refuse",
  },
  filter_dimension_ids: [],
  allow_limit_values: false,
};

function ValueInput({ label, value, onChange, metrics, optional, description }: {
  label: string; value: OptimisationValue | undefined; onChange: (v: OptimisationValue | undefined) => void;
  metrics: Metric[]; optional?: string; description?: string;
}) {
  const kind = value === undefined ? "none" : "metric_id" in value ? "metric" : "value";
  return (
    <Field label={label} description={description}>
      <div style={{ display: "flex", gap: 6, flexWrap: "wrap" }}>
        <Select aria-label={`${label}: kind`} value={kind} style={{ width: 130 }} onChange={e => {
          const k = e.target.value;
          onChange(k === "none" ? undefined : k === "metric" ? { metric_id: metrics[0]?.id ?? "" } : { value: 0 });
        }}>
          {optional && <option value="none">{optional}</option>}
          <option value="value">A number</option>
          <option value="metric">A metric</option>
        </Select>
        {kind === "value" && value && "value" in value && (
          <NumberInput aria-label={`${label}: number`} value={String(value.value)} style={{ width: 120 }}
            onChange={e => onChange({ value: Number(e.target.value) })} />
        )}
        {kind === "metric" && value && "metric_id" in value && (
          <SearchSelect ariaLabel={`${label}: metric`} value={value.metric_id} width={220}
            options={metrics.map(m => ({ value: m.id, label: m.label || m.name }))}
            onChange={v => onChange({ metric_id: v })} />
        )}
      </div>
    </Field>
  );
}

export function OptimisationWidgetSettings({ grid, revisionId, modelId, value, onChange, grids, onGridChange, mode = "widget" }: {
  grid: GridDef | undefined;
  /** "automation": a rule's or a workflow step's optimisation, which no person narrows. */
  mode?: "widget" | "automation";
  /** The revision's grids and a change of the widget's grid (the designer): the first field. */
  grids?: GridDef[];
  onGridChange?: (gridId: string) => void;
  revisionId: string;
  modelId: string;
  value: OptimisationWidgetConfig | undefined;
  onChange: (next: OptimisationWidgetConfig) => void;
}) {
  const cfg = value ?? EMPTY;
  // A dimension picked under "Add a filter on", shown until a member is chosen.
  const [addedFilter, setAddedFilter] = useState("");
  const def = cfg.definition;
  const { data: dims = [] } = useQuery({ queryKey: ["dev-dimensions-all", revisionId], queryFn: () => api.getDevDimensions(revisionId) });
  const { data: metrics = [] } = useQuery({ queryKey: ["metrics", revisionId], queryFn: () => api.getMetrics(revisionId) });
  const { data: library } = useQuery({ queryKey: ["forecast-library", modelId], queryFn: () => api.forecastLibrary(modelId), enabled: !!modelId });
  if (!grid) {
    return grids && onGridChange
      ? <WidgetGridField grids={grids} gridId="" onChange={onGridChange} metrics={0} dimensions={0} />
      : <p style={{ fontSize: 12, color: "var(--color-text-muted)" }}>Choose the grid first.</p>;
  }

  // The solvers are the engine's library's; none listed while it is stopped.
  const solvers: ForecastLibraryEntry[] = (library?.optimisation ?? []).filter(s => s.usable);
  const solver = solvers.find(s => s.id === def.solver);
  // A solver chosen here that the Library turned off, pinned elsewhere or no
  // longer holds: said, as a run would refuse it.
  const solverGone = library?.service_status.state === "running" && !!def.solver && !solver
    ? (library?.optimisation ?? []).find(s => s.id === def.solver)?.name ?? def.solver : "";
  const setCfg = (patch: Partial<OptimisationWidgetConfig>) => onChange({ ...cfg, ...patch });
  const set = (patch: Partial<OptimisationDefinition>) => setCfg({ definition: { ...def, ...patch } });
  const dimById = new Map((dims as DevDimension[]).map(d => [d.id, d]));
  const metricById = new Map((metrics as Metric[]).map(m => [m.id, m]));
  const name = (d?: { name: string; label?: string }) => d?.label || d?.name || "";
  const gridDims = grid.dimension_ids.map(id => dimById.get(id)).filter((d): d is DevDimension => !!d);
  const timeDim = gridDims.find(d => d.id === def.time_dimension_id) ?? gridDims.find(d => d.dimension_type === "time");
  const otherDims = gridDims.filter(d => d.id !== timeDim?.id);
  const numeric = grid.metric_ids.map(id => metricById.get(id)).filter((m): m is Metric => !!m && m.format !== "text" && m.format !== "picklist");
  const inputs = numeric.filter(m => m.is_input);
  const periods = (timeDim?.members ?? []).filter(m => m.time_index !== undefined && !m.formula);
  const filters = def.filters ?? {};
  const timeCodes = timeDim ? filters[timeDim.id] ?? [] : [];
  const from = timeCodes[0] ?? "";
  const to = timeCodes[timeCodes.length - 1] ?? "";
  const setPeriods = (a: string, b: string) => {
    if (!timeDim) return;
    const next = { ...filters };
    const i = periods.findIndex(p => p.code === a), j = periods.findIndex(p => p.code === b);
    if (i < 0 || j < 0) delete next[timeDim.id];
    else next[timeDim.id] = periods.slice(Math.min(i, j), Math.max(i, j) + 1).map(p => p.code);
    set({ filters: next });
  };
  const limits = def.limits ?? [];
  const setLimit = (i: number, patch: Partial<NonNullable<OptimisationDefinition["limits"]>[number]>) =>
    set({ limits: limits.map((l, j) => (j === i ? { ...l, ...patch } : l)) });
  const narrow = new Set(cfg.filter_dimension_ids ?? []);

  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 10 }}>
      {grids && onGridChange && <WidgetGridField grids={grids} gridId={grid.id} onChange={onGridChange} metrics={numeric.length} dimensions={gridDims.length} />}
      <div className="mvx-prop-section">The cells to decide</div>
      <Field label="Metric" description="An input metric of the grid: its cells in the slice below are what the plan sets.">
        <SearchSelect ariaLabel="Metric decided" value={def.decision.metric_id} placeholder="Choose a metric"
          options={inputs.map(m => ({ value: m.id, label: m.label || m.name }))}
          onChange={v => set({ decision: { ...def.decision, metric_id: v } })} />
      </Field>
      {/* A field for each dimension when there are few; with many, the
          ones filtered and a list to add another (a grid of a hundred
          dimensions showed a hundred fields). */}
      {(otherDims.length <= MANY_DIMS ? otherDims : otherDims.filter(d => filters[d.id]?.length || addedFilter === d.id)).map(d => (
        <Field key={d.id} label={name(d)}>
          <SearchSelect ariaLabel={name(d)} value={filters[d.id]?.[0] ?? ""} empty="All the person may see"
            options={d.members.filter(m => !m.formula).map(m => ({ value: m.code, label: m.label, hint: m.code }))}
            onChange={v => {
              const next = { ...filters };
              if (v) next[d.id] = [v]; else delete next[d.id];
              set({ filters: next });
            }} />
        </Field>
      ))}
      {otherDims.length > MANY_DIMS && (
        <Field label="Add a filter on">
          <SearchSelect ariaLabel="Add a filter on" value="" placeholder={`One of ${otherDims.length} dimensions…`}
            options={otherDims.filter(d => !filters[d.id]?.length && addedFilter !== d.id).map(d => ({ value: d.id, label: name(d) }))}
            onChange={v => setAddedFilter(v)} />
        </Field>
      )}
      {timeDim && (
        <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 8 }}>
          <Field label={`${name(timeDim)} from`}>
            <SearchSelect ariaLabel={`${name(timeDim)} from`} value={from} empty="Every period"
              options={periods.map(p => ({ value: p.code, label: p.label }))} onChange={v => setPeriods(v, to || v)} />
          </Field>
          <Field label="to">
            <SearchSelect ariaLabel={`${name(timeDim)} to`} value={to} empty="Every period"
              options={periods.map(p => ({ value: p.code, label: p.label }))} onChange={v => setPeriods(from || v, v)} />
          </Field>
        </div>
      )}
      <ValueInput label="Each at least" value={def.decision.lower} metrics={numeric}
        onChange={v => set({ decision: { ...def.decision, lower: v ?? { value: 0 } } })} />
      <ValueInput label="Each at most" value={def.decision.upper} metrics={numeric} optional="No upper bound"
        onChange={v => set({ decision: { ...def.decision, upper: v } })} />
      <Checkbox label="Whole numbers only" checked={!!def.decision.integer} onChange={e => set({ decision: { ...def.decision, integer: e.target.checked } })} />

      <div className="mvx-prop-section">The objective</div>
      <Field label="Aim">
        <Select value={def.objective.sense} onChange={e => set({ objective: { ...def.objective, sense: e.target.value as "maximise" | "minimise" } })}>
          <option value="maximise">Maximise</option>
          <option value="minimise">Minimise</option>
        </Select>
      </Field>
      <ValueInput label="The sum of each cell times" value={def.objective.coefficient} metrics={numeric}
        description="A margin per unit, a cost per unit; a number counts every cell alike."
        onChange={v => set({ objective: { ...def.objective, coefficient: v ?? { value: 1 } } })} />

      <div className="mvx-prop-section">Limits</div>
      {limits.map((l, i) => (
        <div key={i} style={{ border: "1px solid var(--color-border)", borderRadius: 8, padding: 8, display: "flex", flexDirection: "column", gap: 6 }}>
          <Field label="Label">
            <TextInput aria-label={`Limit ${i + 1}: label`} value={l.label} onChange={e => setLimit(i, { label: e.target.value })} />
          </Field>
          <Field label="For each" description="None chosen: all the cells together.">
            <ChipPicks searchable ariaLabel={`Limit ${i + 1}: for each`}
              items={gridDims.map(d => ({ id: d.id, label: name(d), text: `${d.label} ${d.name}` }))}
              isOn={id => (l.group_by ?? []).includes(id)}
              set={(ids, on) => {
                const next = new Set(l.group_by ?? []);
                for (const id of ids) { if (on) next.add(id); else next.delete(id); }
                setLimit(i, { group_by: gridDims.map(d => d.id).filter(id => next.has(id)) });
              }} />
          </Field>
          <ValueInput label="The sum of each cell times" value={l.coefficient} metrics={numeric} optional="1 (the cells themselves)"
            onChange={v => setLimit(i, { coefficient: v })} />
          <Field label="Is">
            <Select value={l.op} onChange={e => setLimit(i, { op: e.target.value as "<=" | ">=" | "=" })}>
              <option value="<=">at most</option>
              <option value=">=">at least</option>
              <option value="=">exactly</option>
            </Select>
          </Field>
          <ValueInput label="Bound" value={l.bound} metrics={numeric}
            description="A metric counts its total over the group (a budget by month, a capacity by product)."
            onChange={v => setLimit(i, { bound: v ?? { value: 0 } })} />
          <div><Button size="sm" variant="ghost" onClick={() => set({ limits: limits.filter((_, j) => j !== i) })}>Remove this limit</Button></div>
        </div>
      ))}
      <div>
        <Button size="sm" variant="ghost" onClick={() => set({ limits: [...limits, { label: `Limit ${limits.length + 1}`, group_by: [], op: "<=", bound: { value: 0 } }] })}>
          Add a limit
        </Button>
      </div>

      <div className="mvx-prop-section">Solver</div>
      <Field label="Solver" description={solvers.length ? solver?.description ?? "The solvers this server offers." : "Forecasting is not running, so its solvers cannot be listed."}>
        <Select value={def.solver} onChange={e => set({ solver: e.target.value })}>
          {!solver && <option value={def.solver}>{def.solver || "Choose a solver"}</option>}
          {solvers.map(s => <option key={s.id} value={s.id}>{s.name}</option>)}
        </Select>
      </Field>
      {solverGone && (
        <InlineAlert tone="warning">{solverGone} is not usable now: the Library has it turned off for this model, pinned to a version the engine does not run, or no longer holds it. A run would be refused; choose another.</InlineAlert>
      )}
      {solver?.needs_upper_bound && !def.decision.upper && (
        <InlineAlert tone="warning">{solver.name} needs an upper bound for each value: set "Each at most" above.</InlineAlert>
      )}
      <Field label="Time limit (seconds)">
        <NumberInput aria-label="Time limit (seconds)" value={String(def.time_limit_seconds)} min={1} max={600}
          onChange={e => set({ time_limit_seconds: Number(e.target.value) || 30 })} />
      </Field>
      <Field label="A blank value it reads">
        <Select value={def.blank ?? "refuse"} onChange={e => set({ blank: e.target.value as "refuse" | "zero" })}>
          <option value="refuse">Stops the run, named</option>
          <option value="zero">Counts as 0</option>
        </Select>
      </Field>

      {mode === "widget" && <>
      <div className="mvx-prop-section">What people may change</div>
      <Field label="People may narrow the slice by" description="The grid's dimensions other than time. People may narrow what is planned by the highlighted ones; their access rules narrow it in any case.">
        <ChipPicks searchable ariaLabel="People may narrow the slice by"
          items={otherDims.map(d => ({ id: d.id, label: name(d), text: `${d.label} ${d.name}` }))}
          isOn={id => narrow.has(id)}
          set={(ids, on) => {
            const next = new Set(narrow);
            for (const id of ids) { if (on) next.add(id); else next.delete(id); }
            setCfg({ filter_dimension_ids: [...next] });
          }} />
      </Field>
      <Checkbox label="People may change a limit's number for one run (a capacity, a budget)" checked={!!cfg.allow_limit_values}
        onChange={e => setCfg({ allow_limit_values: e.target.checked })} />
      </>}
    </div>
  );
}
