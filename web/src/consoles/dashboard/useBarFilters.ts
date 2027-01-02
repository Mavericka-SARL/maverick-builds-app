import { useContext } from "react";
import { DashboardContextSyncContext, useFollowsBar } from "../dashboardContextSync";

// The dashboard selector bar's choice for the dimensions a Forecast or
// Optimisation widget lets a person narrow by: as for every widget, a
// dimension on the bar is chosen by the bar alone, and the widget follows it
// (consoles/dashboardContextSync.ts). The widget's other filters stay its own.

/** A bar dimension's choice: the member code ("" for all), and whether the person may see it. */
export interface BarChoice {
  code: string;
  visible: boolean;
}

export function useBarFilters(dims: { dimension_id: string; members: { code: string }[] }[]): Record<string, BarChoice> {
  const sync = useContext(DashboardContextSyncContext);
  const bar = new Set(sync?.barDims ?? []);
  const onBar = dims.filter(d => bar.has(d.dimension_id));
  useFollowsBar(onBar.length > 0);
  const out: Record<string, BarChoice> = {};
  for (const d of onBar) {
    const code = sync?.values[d.dimension_id] ?? "";
    out[d.dimension_id] = { code, visible: !code || d.members.some(m => m.code === code) };
  }
  return out;
}

/** filters with each bar dimension set to the bar's choice (dropped where it is all, or one the person may not see). */
export function withBar(filters: Record<string, string[]> | undefined, bar: Record<string, BarChoice>): Record<string, string[]> {
  const next = { ...(filters ?? {}) };
  for (const [dim, c] of Object.entries(bar)) {
    if (c.code && c.visible) next[dim] = [c.code];
    else delete next[dim];
  }
  return next;
}
