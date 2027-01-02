import { useQuery } from "@tanstack/react-query";
import { api, type ForecastDefinition, type GridDef } from "../../api/client";
import { Field, InlineAlert, Select } from "../../ui";
import { ForecastWidgetSettings } from "./ForecastWidgetSettings";

// A forecast that runs by itself (stage 4 of docs/ADVISOR_FORECASTING_PLAN.md):
// the grid it reads, the settings of a Forecast widget read as one run (one
// metric, the members it forecasts, the methods it compares) and where its
// result is saved. A rule that runs a forecast and a workflow's "Run
// forecast" step both edit one; the gateway checks it against the model when
// it is saved (gateway/forecast_auto.go).

export function ForecastDefinitionEditor({ revisionId, modelId, value, onChange }: {
  revisionId: string;
  modelId: string;
  value: ForecastDefinition | undefined;
  onChange: (next: ForecastDefinition) => void;
}) {
  const { data: grids = [] } = useQuery({ queryKey: ["dev-grids", revisionId], queryFn: () => api.listGrids(revisionId), enabled: !!revisionId });
  const grid = (grids as GridDef[]).find(g => g.id === value?.grid_id);
  const cfg = value?.forecast;
  const dests = cfg?.destinations ?? [];
  const save = value?.save;
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 10 }}>
      {/* The grid, chosen as in a Forecast widget's settings: the same field. */}
      <ForecastWidgetSettings mode="automation" grid={grid} revisionId={revisionId} modelId={modelId} value={cfg}
        grids={grids as GridDef[]}
        onGridChange={gridId => onChange({ grid_id: gridId, forecast: { metric_ids: [], horizon: 6, max_horizon: 6, auto_selection: true, levels: [80], destinations: [] } })}
        onChange={next => onChange({ ...value!, forecast: next, save: save && save.destination >= next.destinations.length ? undefined : save })} />
      {value?.grid_id && (
        <Field label="When it ends" description="Saved as the person it runs as, all or nothing. If the data it learnt from changed while it ran, it is still saved, and the run's note says so.">
          <Select value={save ? String(save.destination) : ""} onChange={e => onChange({ ...value, save: e.target.value === "" ? undefined : { destination: Number(e.target.value), values: save?.values ?? "selected" } })}>
            <option value="">Keep it on the run, save nothing</option>
            {dests.map((d, i) => <option key={i} value={i}>Save into {d.label || `destination ${i + 1}`}</option>)}
          </Select>
        </Field>
      )}
      {save && cfg?.reconcile && (
        <Field label="Values saved">
          <Select value={save.values ?? "selected"} onChange={e => onChange({ ...value!, save: { ...save, values: e.target.value as "selected" | "reconciled" } })}>
            <option value="selected">Each series' selected algorithm</option>
            <option value="reconciled">Reconciled, so totals add up</option>
          </Select>
        </Field>
      )}
      {value?.grid_id && cfg && cfg.metric_ids.length !== 1 && <InlineAlert tone="info">Choose the metric it forecasts.</InlineAlert>}
    </div>
  );
}
