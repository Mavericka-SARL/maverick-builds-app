import type { QueryClient } from "@tanstack/react-query";
import { api } from "../api/client";

// The model-wide description every widget of a page shares (one read per
// revision): every dimension with the members this viewer may see, and every
// metric, in all_dimensions and all_metrics. A grid widget reads its own
// grid's description apart (fields "grid") and takes these from here: each
// grid carried its own copy, 1.25 MB on a 31-dimension model, and a dashboard
// of four grids read the same members four times over (2026-11-29). Every
// reader of the "grid-meta" revision key must ask this same question.
//
// It is read in parts: the outline (every dimension without its members, and
// every metric) and each dimension's members, each part with its own tag. A
// record a table keeps as a member changes its member: the whole description,
// 1.25 MB on the development-programme model, was read again by every open
// dashboard every 30 s; now that dimension's members are, and the others
// answer 304 (grid_change_scope.go). When no part changed, the same object
// as before comes back, so nothing that reads it is worked out again.
export function modelMetaQuery(revisionId: string) {
  return {
    queryKey: ["grid-meta", revisionId] as const,
    queryFn: () => readModelMeta(revisionId),
  };
}

type ModelMeta = Awaited<ReturnType<typeof api.getGrid>>;
const assembled = new Map<string, { parts: unknown[]; meta: ModelMeta }>();

async function readModelMeta(revisionId: string): Promise<ModelMeta> {
  const outline = await api.getGrid(revisionId, undefined, { metaOnly: true, fields: "outline" });
  // An answer naming no all_dimensions is what its readers fall back from
  // (dimensions): passed on as it is.
  if (!outline.all_dimensions) return outline;
  const dims = outline.all_dimensions;
  const members = await Promise.all(dims.map((d) =>
    api.getGrid(revisionId, undefined, { metaOnly: true, fields: "members", dimensionId: d.id })));
  const parts: unknown[] = [outline, ...members];
  const held = assembled.get(revisionId);
  if (held && held.parts.length === parts.length && held.parts.every((p, i) => p === parts[i])) return held.meta;
  const meta: ModelMeta = {
    ...outline,
    all_dimensions: dims.map((d, i) => ({ ...d, members: members[i].all_dimensions?.find((m) => m.id === d.id)?.members ?? [] })),
  };
  assembled.set(revisionId, { parts, meta });
  if (assembled.size > 16) assembled.delete(assembled.keys().next().value as string);
  return meta;
}

// Every query whose result is derived from a revision's facts — grid cells
// and totals, KPI totals, chart series. Anything that writes facts (a cell
// writeback, a form record, an import, a metric change) must invalidate all
// of them together, or the widgets on the same dashboard disagree with each
// other until their own poll happens to fire: the grid showed 17 while the
// Revenue KPI next to it still said 15.
//
// Keep this list in step with the queryKeys the widgets use. `grid` is the
// legacy single-read key still used by the import and chart editors; the
// PlanningGrid reads `grid-meta` + `grid-cells` since the two-query split,
// which is why a bare ["grid"] invalidation no longer reaches it.
const MODEL_DATA_QUERY_KEYS = ["grid", "grid-meta", "grid-cells", "kpi-totals", "chart-data"] as const;

// Resolves once every matching ACTIVE query has refetched, so a caller can
// hold an optimistic value on screen until the server's answer has replaced
// it rather than until the request merely returned.
export function invalidateModelData(qc: QueryClient): Promise<void> {
  return Promise.all(MODEL_DATA_QUERY_KEYS.map((k) => qc.invalidateQueries({ queryKey: [k] }))).then(() => undefined);
}

// Every grid of a page sees the same recalculation land; the first to see it
// reloads the page's data and the others, within half a second, do not.
let lastRecalcRefresh = 0;
export function refreshAfterRecalc(qc: QueryClient): void {
  const now = Date.now();
  if (now - lastRecalcRefresh < 500) return;
  lastRecalcRefresh = now;
  void invalidateModelData(qc);
}
