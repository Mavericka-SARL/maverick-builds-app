import { createContext, useCallback, useContext, useEffect, useId, useMemo, useRef } from "react";
import type { Dispatch, SetStateAction } from "react";
import { defaultLeafCode, type LeafCodeMember } from "./dashboardLayout";
import { ALL_MEMBERS } from "./dashboard/allMembers";

export interface DashboardContextSyncValue {
  values: Record<string, string>; // dimension id -> shared member code
  // Per dimension, each setter's latest choice, newest first (a widget's own
  // id, "" for the bar and selectors): a grid whose rows follow the selection
  // reads the newest one not its own, so its own clicks never narrow it.
  trail: Record<string, { code: string; source: string }[]>;
  setValue: (dimId: string, code: string, source?: string) => void;
  // Selector dedup: the first synced widget to claim a dimension renders
  // its selector; every other synced widget hides that dimension's selector
  // and just follows the shared value. Claiming is idempotent per widget.
  claimSelector: (dimId: string, widgetId: string) => boolean;
  releaseSelectors: (widgetId: string) => void;
  // The dimensions on the dashboard's selector bar (empty without one): no
  // widget claims their selector, and a KPI in "bar" mode is scoped by them.
  barDims: string[];
  // A widget that follows a bar dimension says so, by its dashboard slot:
  // the dashboard draws the bar above the first one, next to what it changes.
  followBar?: (slot: string) => void;
}

export const DashboardContextSyncContext = createContext<DashboardContextSyncValue | undefined>(undefined);

// The dashboard widget a component renders in (its id), for followBar.
export const DashboardSlotContext = createContext<string | undefined>(undefined);

// useFollowsBar reports the widget's slot to the dashboard once it follows
// the selector bar (a KPI in "bar" mode; grids and charts through
// useSelectorOwnership).
export function useFollowsBar(follows: boolean) {
  const sync = useContext(DashboardContextSyncContext);
  const slot = useContext(DashboardSlotContext);
  useEffect(() => {
    if (follows && slot) sync?.followBar?.(slot);
  }, [follows, slot, sync]);
}

// useWidgetContextSync mirrors a shared, dashboard-wide selection into a
// widget's OWN existing context/filterSel state, rather than returning a
// second "effective" value the caller has to remember to read from — every
// existing read of that state elsewhere in the widget (query keys,
// fullCombo, aria-live summaries) needs zero changes; only the setter
// passed to the selector's onChange changes. Called once per widget (not
// once per dimension — a per-dim hook inside a .map() would violate rules
// of hooks the moment the widget's own dim list changes size across
// renders, e.g. PlanningGrid's pivotContext on drag-reorder).
// useSelectorOwnership dedupes context selectors across a dashboard: the
// same dimension must not render a picker on every widget (reported live —
// two widgets each showing "period:" and "product:"). Returns a predicate:
// "should THIS widget render the selector for dimId?". Outside a sync
// provider, or with sync disabled, every widget owns all its selectors.
// Claims happen during render (idempotent per widget, so StrictMode's
// double render is safe) — tree order decides the owner; unmount releases.
// A dimension on the dashboard's selector bar is drawn by the bar alone, for
// every widget — one with sync off as well (sync off keeps a widget's OTHER
// selectors to itself).
export function useSelectorOwnership(syncEnabled: boolean): (dimId: string) => boolean {
  const sync = useContext(DashboardContextSyncContext);
  const widgetId = useId();
  // A bar dimension asked about is one this widget filters by (not on an
  // axis): it follows the bar. Set during render, reported after it.
  const followsBar = useRef(false);
  const slot = useContext(DashboardSlotContext);
  useEffect(() => {
    if (followsBar.current && slot) sync?.followBar?.(slot);
  });
  // Dims this widget successfully claimed, so the effect can RE-claim them:
  // StrictMode runs setup→cleanup→setup on mount, and a cleanup that only
  // released would leave the registry empty until this widget's next render —
  // a window where any other widget re-rendering alone (poll refetch) steals
  // ownership and the selector hops between widgets. Re-claiming in setup
  // closes the window; a real unmount ends at the cleanup and stays released.
  const claimedRef = useRef<Set<string>>(new Set());
  useEffect(() => {
    if (!sync) return;
    for (const dimId of claimedRef.current) sync.claimSelector(dimId, widgetId);
    return () => sync.releaseSelectors(widgetId);
  }, [sync, widgetId]);
  const active = syncEnabled && sync !== undefined;
  return useCallback(
    (dimId: string) => {
      if (sync?.barDims.includes(dimId)) { followsBar.current = true; return false; }
      if (!active || !sync) return true;
      const owns = sync.claimSelector(dimId, widgetId);
      if (owns) claimedRef.current.add(dimId);
      return owns;
    },
    [active, sync, widgetId],
  );
}

// useSyncSetter lets a widget PUSH a member selection into the dashboard-wide
// context for a dimension it does not itself select on — a chart's plotted
// dimension, a grid's row/column axis. Clicking "EMEA" on a bar or "Germany"
// in a column header moves every synced selector for that dimension there
// (KPIs, other charts, grid filters). Returns null when the widget is not
// synced or no provider is mounted, which callers also use as "is
// click-to-select available here?".
export function useSyncSetter(syncEnabled: boolean): ((dimId: string, code: string, source?: string) => void) | null {
  const sync = useContext(DashboardContextSyncContext);
  return useMemo(() => (syncEnabled && sync ? sync.setValue : null), [syncEnabled, sync]);
}

export function useWidgetContextSync<T extends { id: string; members: LeafCodeMember[] }>(
  dims: T[],
  syncEnabled: boolean,
  local: Record<string, string>,
  setLocal: Dispatch<SetStateAction<Record<string, string>>>,
): (dimId: string, code: string) => void {
  const sync = useContext(DashboardContextSyncContext);
  const active = syncEnabled && sync !== undefined;
  const dimIdsKey = dims.map(d => d.id).join(",");

  useEffect(() => {
    if (!sync) return;
    for (const d of dims) {
      const shared = sync.values[d.id];
      // The selector bar's dimensions are followed by every widget, synced
      // or not; the bar itself seeds them.
      if (sync.barDims.includes(d.id)) {
        if (shared !== undefined && local[d.id] !== shared) {
          setLocal(prev => (prev[d.id] === shared ? prev : { ...prev, [d.id]: shared }));
        }
        continue;
      }
      if (!active) continue;
      // A chart reading all of a dimension's members keeps them until its
      // viewer picks one: no member to share, nor one to adopt (O243).
      if (local[d.id] === ALL_MEMBERS) continue;
      if (shared === undefined) {
        // First synced widget to touch this dimension on this dashboard —
        // seed the shared pool from its own already-resolved default.
        // A local value that is not among the (viewer-visible) members —
        // a saved default pinned to a member hidden from this viewer — must
        // not become the dashboard-wide value.
        const own = local[d.id];
        const seed = (own && d.members.some(m => m.code === own) ? own : defaultLeafCode(d)) ?? "";
        if (seed) sync.setValue(d.id, seed);
      } else if (local[d.id] !== shared) {
        // Someone else already claimed this dimension — adopt it.
        setLocal(prev => (prev[d.id] === shared ? prev : { ...prev, [d.id]: shared }));
      }
    }
  // `local` is deliberately excluded — this should only re-evaluate when
  // the dim set or the shared pool changes, not on every local edit
  // (which is already broadcast via the returned setter below).
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dimIdsKey, active, sync?.values]);

  return useCallback(
    (dimId: string, code: string) => {
      setLocal(prev => (prev[dimId] === code ? prev : { ...prev, [dimId]: code }));
      if (active && sync && code !== ALL_MEMBERS) sync.setValue(dimId, code);
    },
    [active, sync, setLocal],
  );
}

// foreignSelection: the dashboard's selection as the widget source sees it —
// per dimension, the newest member someone else chose (a value the bar opened
// with counts too).
export function foreignSelection(sync: DashboardContextSyncValue, source: string): Record<string, string> {
  const out: Record<string, string> = { ...sync.values };
  for (const [dimId, trail] of Object.entries(sync.trail)) {
    const other = trail.find(t => t.source !== source);
    if (other?.code) out[dimId] = other.code;
    else delete out[dimId];
  }
  return out;
}
