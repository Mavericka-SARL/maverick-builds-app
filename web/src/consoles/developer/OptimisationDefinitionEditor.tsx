import { useQuery } from "@tanstack/react-query";
import { api, type GridDef, type OptimisationAutomationDefinition, type OptimisationDefinition } from "../../api/client";
import { Field, InlineAlert, Select } from "../../ui";
import { OptimisationWidgetSettings } from "./OptimisationWidgetSettings";

// An optimisation that runs by itself (owner, 2026-12-30): the grid it plans
// on and its definition, set as in an Optimisation widget's settings (the
// same fields), and whether its plan is saved when it ends. A rule that runs
// an optimisation and a workflow's "Run optimisation" step both edit one;
// the gateway checks it against the model when it is saved
// (gateway/optimisation_auto.go).

const EMPTY_DEFINITION: OptimisationDefinition = {
  filters: {}, decision: { metric_id: "", lower: { value: 0 } }, objective: { sense: "maximise", coefficient: { value: 1 } },
  limits: [], solver: "", time_limit_seconds: 30, blank: "refuse",
};

export function OptimisationDefinitionEditor({ revisionId, modelId, value, onChange }: {
  revisionId: string;
  modelId: string;
  value: OptimisationAutomationDefinition | undefined;
  onChange: (next: OptimisationAutomationDefinition) => void;
}) {
  const { data: grids = [] } = useQuery({ queryKey: ["dev-grids", revisionId], queryFn: () => api.listGrids(revisionId), enabled: !!revisionId });
  const grid = (grids as GridDef[]).find(g => g.id === value?.grid_id);
  const def = value?.definition ?? EMPTY_DEFINITION;
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 10 }}>
      <OptimisationWidgetSettings mode="automation" grid={grid} revisionId={revisionId} modelId={modelId}
        value={{ definition: def }} grids={grids as GridDef[]}
        onGridChange={gridId => onChange({ grid_id: gridId, definition: EMPTY_DEFINITION, save: value?.save ?? true })}
        onChange={next => value && onChange({ ...value, definition: next.definition })} />
      {value?.grid_id && (
        <Field label="When it ends" description="Saved as the person it runs as, into the decisions' own cells, all or nothing. A run with no plan (infeasible, or none in time) saves nothing and takes a workflow step's failed way.">
          <Select value={value.save ? "save" : "keep"} onChange={e => onChange({ ...value, save: e.target.value === "save" })}>
            <option value="save">Save the plan into its cells</option>
            <option value="keep">Keep the plan on the run, save nothing</option>
          </Select>
        </Field>
      )}
      {value?.grid_id && !def.decision.metric_id && <InlineAlert tone="info">Choose the metric it decides.</InlineAlert>}
    </div>
  );
}
