import { lazy, Suspense, useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { api, type AITargetModel, type DashboardDef, type DashboardWidget, type DevDimension, type DevModel, type GridDef } from "../../api/client";
import { ErrorState, LoadingState, Tabs } from "../../ui";
import { ArchitectureScheme } from "./AIArchitecture";

const DepGraph = lazy(() => import("./DependencyGraphTab").then(m => ({ default: m.DepGraph })));

type View = "metrics" | "map";

/**
 * Developer › Dependency Graph: the metrics and what each reads, and the
 * Model Map (owner, 2026-12-17) — the model as it is: dimensions → grids
 * (with their dimensions and metrics) → dashboards (with the grids they
 * show), drawn as the AI Developer's plan draws the model it will build.
 */
export function DependencyGraphPage({ model, grids, dims, revisionId }: {
  model: DevModel;
  grids: GridDef[];
  dims: DevDimension[];
  revisionId?: string;
}) {
  const [view, setView] = useState<View>("map");
  return (
    <div>
      <Tabs<View>
        tabs={[{ id: "map", label: "Map" }, { id: "metrics", label: "Metric dependencies" }]}
        active={view}
        onChange={setView}
      />
      {view === "metrics" ? (
        <Suspense fallback={<LoadingState label="Loading the graph…" />}>
          <DepGraph model={model} grids={grids} dims={dims} />
        </Suspense>
      ) : (
        <ModelMap model={model} grids={grids} dims={dims} revisionId={revisionId} />
      )}
    </div>
  );
}

function ModelMap({ model, grids, dims, revisionId }: { model: DevModel; grids: GridDef[]; dims: DevDimension[]; revisionId?: string }) {
  const { data: dashboards = [], isLoading, error, refetch } = useQuery({
    queryKey: ["dev-dashboards", revisionId],
    queryFn: () => api.listDashboards(revisionId),
  });
  const target = useMemo(() => modelMapOf(model, grids, dims, dashboards as DashboardDef[]), [model, grids, dims, dashboards]);
  if (isLoading) return <LoadingState label="Loading the dashboards…" />;
  if (error) return <ErrorState title="The Model Map could not be drawn" message={(error as Error).message} onRetry={() => { void refetch(); }} />;
  return (
    <div style={{ marginTop: 16 }}>
      <p className="mvx-admin-muted" style={{ margin: "0 0 12px" }}>
        The model as it is in this revision: its dimensions, the grids they shape with the metrics each holds, and the dashboards that show those grids or save into them.
      </p>
      <ArchitectureScheme target={target} tools />
    </div>
  );
}

/** The model as the Model Map draws it (the shape of an AI plan's target). */
// The grids a widget saves into (owner, 2026-12-30): an Optimisation
// widget's plan goes into its own grid; a Forecast widget's values and
// accuracy figures into their metrics, on the widget's grid when it holds
// the metric, else on every grid that does.
function savesInto(w: DashboardWidget, grids: GridDef[]): string[] {
  const props = w.widget_props;
  if (w.widget_type === "optimisation" && props?.optimisation && w.ref_id) return [w.ref_id];
  const fc = w.widget_type === "forecast" ? props?.forecast : undefined;
  if (!fc) return [];
  const metrics = [...(fc.destinations ?? []).map(d => d.metric_id), ...(fc.accuracy ?? []).map(a => a.metric_id)];
  return metrics.flatMap(m => {
    const own = grids.find(g => g.id === w.ref_id && g.metric_ids.includes(m));
    return own ? [own.id] : grids.filter(g => g.metric_ids.includes(m)).map(g => g.id);
  });
}

function modelMapOf(model: DevModel, grids: GridDef[], dims: DevDimension[], dashboards: DashboardDef[]): AITargetModel {
  const dimName = new Map(dims.map(d => [d.id, d.label || d.name]));
  const metric = new Map(model.metrics.map(m => [m.id, m]));
  const gridName = new Map(grids.map(g => [g.id, g.name]));
  const membersLine = (d: DevDimension) => {
    const labels = (d.members ?? []).map(m => m.label || m.code);
    if (labels.length === 0) return "No members yet";
    return labels.length <= 4 ? labels.join(", ") : `${labels.slice(0, 4).join(", ")} +${labels.length - 4} more`;
  };
  const roleOf = (g: GridDef) => {
    const ms = g.metric_ids.map(id => metric.get(id)).filter(Boolean);
    const inputs = ms.filter(m => m!.is_input).length;
    if (ms.length === 0) return "no metrics";
    if (inputs === ms.length) return "inputs";
    if (inputs === 0) return "calculated";
    return "inputs and calculated";
  };
  return {
    summary: model.model_name,
    dimensions: dims.map(d => ({ name: d.label || d.name, members: membersLine(d) })),
    sheets: grids.map(g => ({
      sheet: g.name,
      role: roleOf(g),
      grid: g.name,
      dimensions: g.dimension_ids.map(id => dimName.get(id) ?? id),
      metrics: g.metric_ids.map(id => { const m = metric.get(id); return m ? (m.label || m.name) : id; }),
    })),
    pages: dashboards.map(d => {
      const shown = [...new Set((d.widgets ?? []).map(w => (w.ref_id ? gridName.get(w.ref_id) : undefined)).filter((n): n is string => !!n))];
      const saves = [...new Set((d.widgets ?? []).flatMap(w => savesInto(w, grids)).map(id => gridName.get(id)).filter((n): n is string => !!n))];
      return { name: d.name, grids: shown, saves, guide: (d.widgets ?? []).length > 0 && (d.widgets ?? []).every(w => w.widget_type === "text") };
    }),
  };
}
