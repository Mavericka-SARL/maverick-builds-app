import React, { useState, useEffect, useLayoutEffect, useMemo, useRef, useContext, useId } from "react";
import { amountDecimals, widgetDecimals } from "../shownDecimals";
import { serialToISO, serialToLocal, isoToSerial, parseDateText } from "../dateSerial";
import { useDateFormat } from "../dateFormat";
import { DateInput } from "../DateInput";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { ChevronDown, ChevronRight, GripVertical, Download, MoreVertical, Rows3, X as XIcon, Lock } from "lucide-react";
import { api, dimLabel, memberTotalRule, type DemoContext, type GridData, type Metric, type DimMember, type DimInfo, type GridDefaultView , type SelectorsPosition, type HighlightRule, type HighlightTone, type NumberScale, type CellExpected, type RowSort } from "../../api/client";
import { CellHistoryDrawer, type CellRef } from "../../ee/cellhistory/CellHistoryDrawer";
import { AddMemberRow, MemberLabel } from "./BusinessMemberControls";
import { LoadingState, ErrorState, Toolbar, ToolbarGroup, Select, PropertyPanel, IconButton, SearchInput, Txt } from "../../ui";
import { defaultLeafCode } from "../dashboardLayout";
import { HierarchicalMemberSelect } from "../HierarchicalMemberSelect";
import { evalMemberFormula } from "./memberFormula";
import { scaleFor, scales, type Scale } from "../numberScale";
import { invalidateModelData, modelMetaQuery, refreshAfterRecalc } from "../modelDataQueries";
import { DashboardContextSyncContext, foreignSelection, useFollowsBar, useSelectorOwnership, useSyncSetter, useWidgetContextSync } from "../dashboardContextSync";
import { selectionScope } from "../selectionScope";
import { downloadBlob } from "./blobUtils";
import { parseCellNumber } from "./cellNumber";
import { cellAt, cellsBetween, copyText, editableIn, parseClipboard, pastedDate, toClipboard } from "./cellClipboard";

// ── Grid actions menu ─────────────────────────────────────────────────────────

// Export and Pivot data live under one ··· icon (reported live: two labeled
// buttons per grid widget ate dashboard space). Fixed-position dropdown from
// the trigger rect — the same pattern as WorkflowsTab's row menu — so the
// widget's own overflow container can't clip it.
// Two exports (2026-11-20: one Export gave a report of what is shown on one
// grid and a load file on the next): "Export values" writes every metric as
// shown, by label; "Export to edit and upload" (owner, 2026-11-20: "Export
// for re-import" read as jargon) the input metrics only, by name, in the shape
// the import reads back — offered where the grid has any.
function GridActionsMenu({
  canExport,
  canExportForImport,
  exporting,
  onExport,
  pivotActive,
  onTogglePivot,
}: {
  canExport: boolean;
  canExportForImport: boolean;
  exporting: boolean;
  onExport: (mode: "" | "values") => void;
  pivotActive: boolean;
  onTogglePivot: () => void;
}) {
  const [menuPos, setMenuPos] = useState<{ top: number; right: number } | null>(null);
  useEffect(() => {
    if (!menuPos) return;
    const close = () => setMenuPos(null);
    const onKey = (e: KeyboardEvent) => { if (e.key === "Escape") close(); };
    // Deferred so the opening click itself doesn't immediately close it.
    const t = setTimeout(() => document.addEventListener("click", close), 0);
    document.addEventListener("keydown", onKey);
    return () => { clearTimeout(t); document.removeEventListener("click", close); document.removeEventListener("keydown", onKey); };
  }, [menuPos]);

  const itemStyle: React.CSSProperties = {
    display: "flex", alignItems: "center", gap: 8, width: "100%",
    padding: "7px 12px", border: "none", background: "transparent",
    fontSize: 13, color: "var(--color-text)", cursor: "pointer", textAlign: "left",
    fontFamily: "inherit",
  };

  return (
    <>
      <IconButton
        aria-label="Grid actions"
        title="Grid actions"
        aria-expanded={menuPos !== null}
        onClick={(e) => {
          const r = (e.currentTarget as HTMLElement).getBoundingClientRect();
          setMenuPos(menuPos ? null : { top: r.bottom + 4, right: window.innerWidth - r.right });
        }}
      >
        <MoreVertical size={15} />
      </IconButton>
      {menuPos && (
        <div
          role="menu"
          style={{
            position: "fixed", top: menuPos.top, right: menuPos.right, zIndex: 1200,
            minWidth: 160, background: "var(--color-surface)",
            border: "1px solid var(--color-border)", borderRadius: "var(--radius-button)",
            boxShadow: "var(--shadow-popover, 0 4px 16px rgba(0,0,0,0.12))", padding: 4,
          }}
        >
          {canExport && (
            <button
              type="button" role="menuitem" style={itemStyle} disabled={exporting}
              title="Every metric as this grid shows it, calculated ones too"
              onClick={() => { onExport("values"); setMenuPos(null); }}
            >
              <Download size={14} />
              {exporting ? "Exporting…" : "Export values"}
            </button>
          )}
          {canExport && canExportForImport && (
            <button
              type="button" role="menuitem" style={itemStyle} disabled={exporting}
              title="The input metrics only, in the layout the grid's import reads back: change them in a spreadsheet and upload the file again"
              onClick={() => { onExport(""); setMenuPos(null); }}
            >
              <Download size={14} />
              Export to edit and upload
            </button>
          )}
          <button
            type="button" role="menuitem" style={itemStyle}
            onClick={() => { onTogglePivot(); setMenuPos(null); }}
          >
            <Rows3 size={14} />
            {pivotActive ? "Hide pivot" : "Pivot data"}
          </button>
        </div>
      )}
    </>
  );
}

// ── Dimensional Planning Grid (multi-dim) ─────────────────────────────────────

// Cartesian product of member arrays, each item = one member per dim.
function crossProduct(dims: DimInfo[]): DimMember[][] {
  if (dims.length === 0) return [[]];
  const [first, ...rest] = dims;
  const restProduct = crossProduct(rest);
  return first.members.flatMap(m => restProduct.map(combo => [m, ...combo]));
}

// Composite cell key for a metric + ordered member codes.
function cellKey(metricId: string, codes: string[]): string {
  return codes.length === 0 ? metricId : `${metricId}:${codes.join(":")}`;
}

// Unique key for a combo (independent of metric).
function comboKey(members: DimMember[]): string {
  return members.map(m => m.code).join(":");
}

// ── Dimension hierarchy helpers ───────────────────────────────────────────────

interface MemberTreeNode {
  member: DimMember;
  children: MemberTreeNode[];
  level: number;
  leafCount: number; // 1 for true leaves, sum of descendant leaves otherwise
  colCount: number;  // 1 for true leaves, else 1 (this node's own trailing Total column) + sum of children's colCount
}

// Siblings keep the order the API sends members in — the dimension's own
// order (time period, then sort_order, then code), which a
// flat axis already shows. Re-sorting by code here put a hierarchical axis in
// alphabetical order instead.
function buildMemberTree(members: DimMember[]): MemberTreeNode[] {
  const byCode = new Map<string, MemberTreeNode>();
  for (const m of members) {
    byCode.set(m.code, { member: m, children: [], level: 0, leafCount: 1, colCount: 1 });
  }
  const roots: MemberTreeNode[] = [];
  for (const node of byCode.values()) {
    const parent = node.member.parent_code ? byCode.get(node.member.parent_code) : undefined;
    if (parent) parent.children.push(node);
    else roots.push(node);
  }
  function init(nodes: MemberTreeNode[], level: number) {
    for (const n of nodes) {
      n.level = level;
      init(n.children, level + 1);
      n.leafCount = n.children.length === 0 ? 1 : n.children.reduce((s, c) => s + c.leafCount, 0);
      n.colCount = n.children.length === 0 ? 1 : 1 + n.children.reduce((s, c) => s + c.colCount, 0);
    }
  }
  init(roots, 0);
  return roots;
}

function memberTreeDepth(nodes: MemberTreeNode[]): number {
  let d = 0;
  function walk(n: MemberTreeNode) { if (n.level > d) d = n.level; n.children.forEach(walk); }
  nodes.forEach(walk);
  return d;
}

// Depth-first flat list for hierarchical row rendering; a collapsed parent's
// descendants are left out.
function flattenTree(nodes: MemberTreeNode[], collapsed: (code: string) => boolean = () => false): { member: DimMember; level: number; isLeaf: boolean }[] {
  const out: { member: DimMember; level: number; isLeaf: boolean }[] = [];
  function walk(n: MemberTreeNode) {
    out.push({ member: n.member, level: n.level, isLeaf: n.children.length === 0 });
    if (!collapsed(n.member.code)) n.children.forEach(walk);
  }
  nodes.forEach(walk);
  return out;
}

// The code of the ad-hoc parent a context selection of several members
// becomes (withSelection); no real member has it.
const SELECTION_CODE = "\u0000selection";

// withSelection makes the chosen members of a context dimension the children
// of one ad-hoc parent, so the grid aggregates them as it aggregates any
// parent — each metric by its own rule (flatValue). A member under another
// chosen member is dropped: it is already counted.
function withSelection(dim: DimInfo, codes: string[]): DimInfo {
  const byCode = new Map(dim.members.map(m => [m.code, m]));
  const under = (code: string, ancestor: string) => {
    let p = byCode.get(code)?.parent_code;
    for (let i = 0; p && i < 20; i++) {
      if (p === ancestor) return true;
      p = byCode.get(p)?.parent_code;
    }
    return false;
  };
  const picked = codes.filter(c => byCode.has(c) && !codes.some(o => o !== c && under(c, o)));
  const label = picked.map(c => byCode.get(c)!.label).join(" + ");
  return {
    ...dim,
    members: [
      { id: "", code: SELECTION_CODE, label },
      ...dim.members.map(m => picked.includes(m.code) ? { ...m, parent_code: SELECTION_CODE } : m),
    ],
  };
}

// searchAxis narrows an axis dimension to the members matching query (label
// or code) with their ancestors, for the hierarchy, and their descendants, so
// a matching parent shows what it adds up. null when nothing matches: that
// axis stays whole.
function searchAxis(dim: DimInfo, query: string): DimInfo | null {
  if (!query) return null;
  const hits = dim.members.filter(m => m.label.toLowerCase().includes(query) || m.code.toLowerCase().includes(query));
  if (hits.length === 0) return null;
  const byCode = new Map(dim.members.map(m => [m.code, m]));
  const keep = new Set<string>();
  for (const h of hits) {
    keep.add(h.code);
    let p = h.parent_code;
    for (let i = 0; p && byCode.has(p) && i < 20; i++) { keep.add(p); p = byCode.get(p)!.parent_code; }
  }
  const hitCodes = new Set(hits.map(h => h.code));
  const underHit = (m: DimMember) => {
    let p = m.parent_code;
    for (let i = 0; p && i < 20; i++) {
      if (hitCodes.has(p)) return true;
      p = byCode.get(p)?.parent_code;
    }
    return false;
  };
  return { ...dim, members: dim.members.filter(m => keep.has(m.code) || underHit(m)) };
}

// Depth-first list of only the leaf members (for column data combos).
function treeLeaves(nodes: MemberTreeNode[]): DimMember[] {
  const out: DimMember[] = [];
  function walk(n: MemberTreeNode) {
    if (n.children.length === 0) out.push(n.member);
    else n.children.forEach(walk);
  }
  nodes.forEach(walk);
  return out;
}


// Depth-first column-axis members for DATA columns: every leaf, plus a
// trailing entry for each group node's own aggregated Total column (visited
// after its children, matching this file's existing grand-Total-row
// convention, which is also trailing). Unlike treeLeaves, group/parent nodes
// ARE included — they get a real, read-only, aggregated data column instead
// of being header-only.
function colAxisEntries(nodes: MemberTreeNode[]): DimMember[] {
  const out: DimMember[] = [];
  function walk(n: MemberTreeNode) {
    if (n.children.length === 0) { out.push(n.member); return; }
    n.children.forEach(walk);
    out.push(n.member);
  }
  nodes.forEach(walk);
  return out;
}

// Multi-level column header structure. Each level is an array of cells with
// colSpan = number of columns spanned below (leaf descendants + one trailing
// Total column per intermediate group), rowSpan = 1 unless the cell is
// itself a leaf/Total column and needs to span down to the last header row.
// Every non-leaf node also gets a synthetic isTotal cell one level below its
// own, labeling that node's trailing aggregate column from colAxisEntries.
type ColHeaderCell = { member: DimMember; colSpan: number; rowSpan: number; isTotal?: boolean };
function buildColHeaderLevels(roots: MemberTreeNode[], depth: number): ColHeaderCell[][] {
  const levels: ColHeaderCell[][] = Array.from({ length: depth + 1 }, () => []);
  function walk(n: MemberTreeNode) {
    const leaf = n.children.length === 0;
    levels[n.level].push({
      member: n.member,
      colSpan: n.colCount,
      rowSpan: leaf ? depth - n.level + 1 : 1,
    });
    if (!leaf) {
      n.children.forEach(walk);
      levels[n.level + 1].push({
        member: n.member,
        colSpan: 1,
        rowSpan: depth - (n.level + 1) + 1,
        isTotal: true,
      });
    }
  }
  roots.forEach(walk);
  return levels;
}

// ── Cross-dimension rollup helpers ────────────────────────────────────────────
//
// A whole dimension can declare another as its parent_dimension_id (e.g. Cabinet
// is a child of Department), or derive its members from another dimension's
// member property (e.g. Region <- Employee.properties.region). These helpers
// let a formula/grid reference a metric that lives at a different, related
// dimension grain and get the correctly aggregated value — walking through
// any number of intermediate dimension levels, any number of the metric's own
// dimensions at once, and same-dimension hierarchy (e.g. months collapsed to
// years) too.

function dimensionById(grid: GridData, id: string): DimInfo | undefined {
  return (grid.all_dimensions ?? grid.dimensions).find(d => d.id === id);
}

// Recursively folds in every ancestor dimension's own members (walking
// parent_dimension_id, capped depth 10, same cap as dimensionChainTo) into
// dim's own member list — so a pivot axis placed on a dimension with a
// declared cross-dimension parent (e.g. employees -> cost_centers) can be
// grouped/subtotaled by that parent exactly like a same-dimension hierarchy
// (e.g. months -> years), with zero changes to buildMemberTree/isAggNode/
// resolveCell: a member's parent_code already resolves correctly across
// dimensions (the backend's parent_member_id join doesn't care which
// dimension the parent belongs to), so once the parent's own members are
// present in the combined list, the existing parent_code matching nests them
// automatically.
function withAncestorMembers(grid: GridData, dim: DimInfo, depth = 0): DimMember[] {
  if (depth > 10 || !dim.parent_dimension_id) return dim.members;
  const parent = dimensionById(grid, dim.parent_dimension_id);
  if (!parent) return dim.members;
  return [...dim.members, ...withAncestorMembers(grid, parent, depth + 1)];
}

// Chain of dimensions from `dim` up to (and including) `ancestorId`, e.g.
// [Cabinet, Department, Region] when walking from Cabinet to Region.
// undefined if ancestorId isn't actually an ancestor of dim (capped at depth 10).
function dimensionChainTo(grid: GridData, dim: DimInfo, ancestorId: string, depth = 0): DimInfo[] | undefined {
  if (depth > 10) return undefined;
  if (dim.id === ancestorId) return [dim];
  if (!dim.parent_dimension_id) return undefined;
  const parent = dimensionById(grid, dim.parent_dimension_id);
  if (!parent) return undefined;
  const rest = dimensionChainTo(grid, parent, ancestorId, depth + 1);
  return rest ? [dim, ...rest] : undefined;
}

// Every member of chain[0]'s dimension descending (through every level of the
// chain) from `ancestorMember`, which belongs to chain[chain.length-1].
function descendantsInChain(chain: DimInfo[], ancestorMember: DimMember): DimMember[] {
  let current = [ancestorMember];
  for (let i = chain.length - 2; i >= 0; i--) {
    const codes = new Set(current.map(m => m.code));
    current = chain[i].members.filter(m => m.parent_code !== undefined && codes.has(m.parent_code));
  }
  return current;
}

// Walk `startMember` (in chain[0]'s dimension) up through parent_code at each
// level to find its ancestor's code in chain[chain.length-1]'s dimension.
function ancestorCodeInChain(chain: DimInfo[], startMember: DimMember): string | undefined {
  let current = startMember;
  for (let i = 0; i < chain.length - 1; i++) {
    if (!current.parent_code) return undefined;
    const next = chain[i + 1].members.find(m => m.code === current.parent_code);
    if (!next) return undefined;
    current = next;
  }
  return current.code;
}

// Every leaf-descendant code of `code` within `dim` (same-dimension hierarchy
// via parent_code) — or just [code] when it has no children (it's already a
// leaf). Lets a grid display a hierarchical dimension collapsed to a parent
// level (e.g. months -> years) and still get real summed values instead of a
// blank/direct lookup against a member no fact is ever entered against.
function leafDescendantCodes(dim: DimInfo, code: string): string[] {
  const children = dim.members.filter(m => m.parent_code === code);
  if (children.length === 0) return [code];
  return children.flatMap(c => leafDescendantCodes(dim, c.code));
}

// Every leaf code in `dim` — used when a referenced metric has a dimension
// that isn't sliced by the referencing grid/chart at all (see
// crossDimensionSources): rather than fail the whole resolution, that
// axis is aggregated over in full, exactly like a plain SUM with no filter.
function allLeafCodes(dim: DimInfo): string[] {
  const hasChildren = new Set(dim.members.filter(m => m.parent_code !== undefined).map(m => m.parent_code as string));
  return dim.members.filter(m => !hasChildren.has(m.code)).map(m => m.code);
}

// Resolves the set of metricDim member codes that correspond to gridDim's
// current member `gridMember` — one axis of crossDimensionSources'
// per-metric-dimension resolution. undefined when metricDim has no
// relationship to gridDim at all (exact, structural, or property-based).
function resolveAxisCodes(
  grid: GridData,
  metricDim: DimInfo,
  gridDim: DimInfo,
  gridMember: DimMember,
): string[] | undefined {
  // Exact match: same dimension, possibly viewed at a different hierarchy
  // level than the metric's native data (e.g. a grid showing `months`
  // collapsed to year parents while salary is entered per leaf month).
  if (metricDim.id === gridDim.id) {
    return leafDescendantCodes(metricDim, gridMember.code);
  }

  // Structural relation (parent_dimension_id), either direction, any number
  // of levels — e.g. employees -> cost_centers.
  const childChain = dimensionChainTo(grid, metricDim, gridDim.id);
  if (childChain && childChain.length > 1) {
    return descendantsInChain(childChain, gridMember).map(mm => mm.code);
  }
  const parentChain = dimensionChainTo(grid, gridDim, metricDim.id);
  if (parentChain && parentChain.length > 1) {
    const ancestorCode = ancestorCodeInChain(parentChain, gridMember);
    return ancestorCode === undefined ? [] : [ancestorCode];
  }

  // Property relation — gridDim's members are a grouping of metricDim's
  // members by a property value (e.g. regions <- employees.properties.region),
  // directly or through groupings of groupings (priorities <-
  // objectives.priority <- outputs.objective), one grouping at a time, as the
  // engine's rollup relates them.
  const chain = groupingChainTo(grid, gridDim, metricDim.id);
  if (chain) {
    let groups = new Set([gridMember.code]);
    for (let i = 0; i + 1 < chain.length; i++) {
      // The key matches case-insensitively, as the engine's rollup does.
      const prop = (chain[i].source_property ?? "").toLowerCase();
      const valueOf = (props?: Record<string, string>) =>
        props ? Object.entries(props).find(([k]) => k.toLowerCase() === prop)?.[1] : undefined;
      const grouped = i + 1 === chain.length - 1 ? metricDim : chain[i + 1];
      groups = new Set(grouped.members.filter(mm => groups.has(valueOf(mm.properties) ?? "")).map(mm => mm.code));
    }
    return metricDim.members.filter(mm => groups.has(mm.code)).map(mm => mm.code);
  }

  return undefined;
}

// The chain of dimensions from `dim` down to the one with id `groupedId`
// through property groupings ([priorities, objectives, outputs]), or
// undefined when `dim` groups it at no level (rollup.groupingChainTo).
function groupingChainTo(grid: GridData, dim: DimInfo, groupedId: string): DimInfo[] | undefined {
  const chain = [dim];
  for (let cur = dim; chain.length <= 10;) {
    if (!cur.source_dimension_id || !cur.source_property) return undefined;
    const next = dimensionById(grid, cur.source_dimension_id);
    if (!next) return undefined;
    chain.push(next);
    if (next.id === groupedId) return chain;
    cur = next;
  }
  return undefined;
}

// The cells metric `m`'s value for the current grid's `combo` is read from,
// rolling up (or broadcasting down) each of m's own dimensions against
// whichever of the current grid's `dims` it relates to (exactly,
// structurally, or by property) — e.g. a target grid dimensioned by
// [departments] reads every [staff] cell under the current department
// (structural roll-up), or the one parent [departments] cell for every
// [staff] row (structural broadcast). Metrics assigned to more than one
// dimension (e.g. salary: [employees, months]) combine each dimension's
// resolved code-set via Cartesian product — e.g. a cost_centers x months
// grid rolls employees up (structural) while holding months fixed (exact
// match).
//
// A dimension of m's that has NO relationship to any of the current grid's
// dims at all (the grid doesn't slice by it in any way — e.g. a `months`
// axis on a metric referenced from a plain department-only grid) is read in
// full (allLeafCodes) rather than aborting the whole resolution — "months"
// isn't a filter here, it just isn't broken out. Returns undefined only when
// m has no dimensions of its own to relate (the caller falls back to its own
// cell or the broadcast total, grid.totals[m.id]).
//
// Each source maps its cell key to the code of its leaf period on m's time
// dimension (undefined when m has none), so a caller can reduce the periods
// by the metric's time_summary. An empty axis (e.g. a cost center with no
// employees yet) gives no sources at all.
function crossDimensionSources(
  grid: GridData,
  m: Metric,
  dims: DimInfo[],
  combo: DimMember[],
): Map<string, string | undefined> | undefined {
  const ownDimIds = m.dimension_ids ?? [];
  if (ownDimIds.length === 0) return undefined;

  const axisCodeSets: string[][] = [];
  let timeAxis = -1;
  for (const [j, ownDimId] of ownDimIds.entries()) {
    const ownDim = dimensionById(grid, ownDimId);
    if (!ownDim) return undefined;
    if (ownDim.dimension_type === "time" && timeAxis < 0) timeAxis = j;

    // Every grid dimension relating to it narrows it: a country × sector
    // grid over projects (two groupings of project) reads the projects of
    // that country AND that sector — stopping at the first relation read
    // every country's row as the sector's total (2026-11-27).
    let resolved: string[] | undefined;
    for (let i = 0; i < dims.length; i++) {
      const gridMember = combo[i];
      if (!gridMember) continue;
      const codes = resolveAxisCodes(grid, ownDim, dims[i], gridMember);
      if (codes === undefined) continue;
      if (resolved === undefined) {
        resolved = codes;
      } else {
        const keep = new Set(codes);
        resolved = resolved.filter(c => keep.has(c));
      }
    }
    // No relationship to any of the current grid's dims — not a failure,
    // just an axis this view doesn't slice by. Read all of it.
    if (resolved === undefined) resolved = allLeafCodes(ownDim);
    axisCodeSets.push(resolved);
  }

  // Cartesian product across all resolved axes, in m.dimension_ids order —
  // matching how the backend keys grid.cells for this metric.
  let combos: string[][] = [[]];
  for (const codes of axisCodeSets) {
    const next: string[][] = [];
    for (const prefix of combos) {
      for (const code of codes) next.push([...prefix, code]);
    }
    combos = next;
  }
  return new Map(combos.map(codes => [cellKey(m.id, codes), timeAxis >= 0 ? codes[timeAxis] : undefined]));
}

// Combines the recorded values under one coordinate by a metric's agg_rule,
// FLAT — once over the leaves, never level by level, as the calculation
// scheduler's totals and rollup.ResolveTimeFlat do: sum adds them (a leaf
// with no value adds nothing), average is the mean of the leaves that have
// a value (a missing leaf is left out, not counted as 0; undefined when
// none has one), count is the number of leaves whose value is not 0.
function combineFlat(vals: number[], aggRule: string): number | undefined {
  switch (aggRule) {
    case "average": return vals.length ? vals.reduce((a, b) => a + b, 0) / vals.length : undefined;
    // The leaves with a non-zero value, as the server's rollup.CombineAgg
    // counts them: a calculated metric has a (0) row at every intersection
    // its formula saw no inputs at, so counting every present cell would
    // count those too, and the grid would disagree with the scheduler's
    // totals, the KPIs and chart-data.
    case "count":   return vals.filter(v => v !== 0).length;
    default:        return vals.reduce((a, b) => a + b, 0);
  }
}

// Reduces the values of the periods that have one (in chronological order)
// by a metric's time_summary, as calculation.TimeSummaryOver does: an
// average counts every one of `periods` periods, one with no value as 0
// (FY = the months' sum / 12, as a workbook's SUM(Jan:Dec)/12). undefined
// for "none" or when no period has a value.
function combineTime(vals: number[], summary: string, periods: number): number | undefined {
  if (vals.length === 0 || summary === "none") return undefined;
  switch (summary) {
    case "average": return vals.reduce((a, b) => a + b, 0) / Math.max(periods, vals.length);
    case "min":     return Math.min(...vals);
    case "max":     return Math.max(...vals);
    case "first":   return vals[0];
    case "last":    return vals[vals.length - 1];
    default:        return vals.reduce((a, b) => a + b, 0);
  }
}

const METRICS_ID = "__metrics__";

// A widget's chosen metrics, in its order; none chosen, or none of them left
// on the grid, shows all of the grid's.
function pickMetrics<T extends { id: string }>(all: T[], ids?: string[]): T[] {
  if (!ids || ids.length === 0) return all;
  const byId = new Map(all.map(m => [m.id, m]));
  const picked = ids.map(id => byId.get(id)).filter((m): m is T => m !== undefined);
  return picked.length > 0 ? picked : all;
}

export function PlanningGrid({ ctx, gridDefId, defaultView, metricIds, showMembers, syncContext, title, selectorsPosition, rowsCollapsed, multiSelect, hideSearch, numberScale, decimals, hideTotalRow, hideEmptyRows, labelWidth, hideLegend, hideBadges, footer, followRows, followColumns, rowSort }: { ctx: DemoContext; gridDefId?: string; defaultView?: GridDefaultView; metricIds?: string[]; showMembers?: Record<string, string[]>; syncContext?: boolean; title?: string; selectorsPosition?: SelectorsPosition;
  /** Amounts in thousands or millions (widget_props.number_scale "k"/"m"); "auto" is a tile's, a grid keeps every digit. */
  numberScale?: NumberScale;
  /** The widget's Decimals setting (widget_props.decimals): every amount is written with exactly these. */
  decimals?: number;
  /** Parent rows start collapsed (widget_props.rows_collapsed, the developer's choice); the viewer opens and closes them by click. */
  rowsCollapsed?: boolean;
  /** Context selectors take several members (widget_props.multi_select): the grid shows their aggregate. */
  multiSelect?: boolean;
  /** No "Find a row or column…" box (widget_props.hide_search): a grid of a few rows needs none. */
  hideSearch?: boolean;
  /** No Total row under flat rows (widget_props.hide_total_row): prices, rates and dates have nothing to add up. */
  hideTotalRow?: boolean;
  /** Rows whose every shown cell is blank or zero, at the selected context, are left out
      (widget_props.hide_empty_rows): a table's records of other periods (2026-11-13). */
  hideEmptyRows?: boolean;
  /** The row-label column's width in pixels (widget_props.label_width), instead of a narrow default that wraps labels. */
  labelWidth?: number;
  /** No legend and hints under the grid (widget_props.hide_legend): a read-only statement needs neither. */
  hideLegend?: boolean;
  /** No INPUT / CALC tags beside the metric labels (widget_props.hide_badges). */
  hideBadges?: boolean;
  /** A line of text under the grid (widget_props.footer): a source, a unit, a note. */
  footer?: string;
  /** Rows / columns show only what is under the dashboard's selection (widget_props.follow_rows / follow_columns). */
  followRows?: boolean;
  followColumns?: boolean;
  /** Rows in the order of one metric's figure, smallest first or, with desc, largest first (widget_props.row_sort). */
  rowSort?: RowSort }) {
  const qc = useQueryClient();
  // A grid divides by one unit throughout ("k", "m"); "auto" sizes a tile's
  // single number, and a table keeps its every digit then.
  const gridScale: Scale = { ...scaleFor(numberScale === "auto" ? undefined : numberScale), fixed: widgetDecimals(decimals) };
  // Parent rows the viewer flipped from the developer's default.
  const [rowsFlipped, setRowsFlipped] = useState<Set<string>>(() => new Set());
  const rowCollapsed = (code: string) => !!rowsCollapsed !== rowsFlipped.has(code);
  // Frozen header: the table scrolls inside its own box (a dashboard widget's
  // height), its header rows and row labels stay in view (.mvx-grid-frozen).
  // Each header row sticks just below the rows above it, so a two-level
  // header (FY 2026 over its months) stays whole.
  const scrollRef = useRef<HTMLDivElement>(null);
  // The box keeps at least its table's height up to 160px: a widget drawn
  // shorter than toolbar + table scrolls as a whole, as it did before.
  useLayoutEffect(() => {
    const box = scrollRef.current, table = box?.querySelector<HTMLTableElement>("table.mvx-grid-frozen");
    if (!box || !table) return;
    // A row's own offset in the table (rows don't move, their cells do), so
    // collapsed borders between header rows leave no gap.
    const tableTop = table.getBoundingClientRect().top;
    table.querySelectorAll<HTMLTableRowElement>(":scope > thead > tr").forEach(tr => {
      const top = Math.floor(tr.getBoundingClientRect().top - tableTop);
      for (const cell of Array.from(tr.cells)) cell.style.top = `${top}px`;
    });
    box.style.minHeight = `${Math.min(table.offsetHeight + box.offsetHeight - box.clientHeight, 160)}px`;
  });
  const flipRow = (code: string) => setRowsFlipped(prev => {
    const next = new Set(prev);
    if (next.has(code)) next.delete(code); else next.add(code);
    return next;
  });

  // Two-query split for server-side context scoping. The META query is cheap
  // (dimensions/metrics/access, no cells) and tells us the context selectors;
  // the CELLS query then fetches only the pinned slice. This is what keeps a
  // 500-member grid sub-second — the old single whole-model read returned the
  // entire cross-product (~120k cells, ~9s) on every 2s poll.
  const [pivotContextReady, setPivotContextReady] = useState(false);
  // A grid's own description (fields "grid", the one its charts read too) and
  // the model's dimensions and metrics from the description every widget of
  // the page shares (modelMetaQuery), merged into what one read gave before:
  // each grid carried its own copy of the model's members (2026-11-29).
  const { data: ownMeta, isLoading: ownLoading, error: ownError } = useQuery({
    queryKey: gridDefId ? ["grid-meta", ctx.revision_id, gridDefId, "own"] : ["grid-meta", ctx.revision_id, "all"],
    queryFn: () => gridDefId
      ? api.getGrid(ctx.revision_id, gridDefId, { metaOnly: true, fields: "grid" })
      : api.getGrid(ctx.revision_id, undefined, { metaOnly: true }),
    refetchInterval: 30000, // structure changes rarely
  });
  const following = !!(followRows || followColumns);
  const followSync = useContext(DashboardContextSyncContext);
  const { data: modelMeta, isLoading: modelLoading, error: modelError } = useQuery({
    ...modelMetaQuery(ctx.revision_id),
    refetchInterval: 30000,
    enabled: !!gridDefId || (following && !!followSync),
  });
  const gridMeta = useMemo(() => {
    if (!ownMeta || !gridDefId) return ownMeta;
    if (!modelMeta) return undefined;
    return { ...ownMeta, all_dimensions: modelMeta.all_dimensions, all_metrics: modelMeta.all_metrics };
  }, [ownMeta, modelMeta, gridDefId]);
  const metaLoading = ownLoading || (!!gridDefId && modelLoading);
  const metaError = ownError ?? (gridDefId ? modelError : null);

  // Optimistic overlay: the value the user just committed, keyed like
  // g.cells, shown (and summed into the client-side rollups) from the moment
  // of commit until the refetch that follows the write has landed. Without
  // it the cell snapped back to the OLD server value for the whole round
  // trip — the write plus a synchronous recalc is a second or two on a real
  // model — and only then jumped to the new one.
  // A cleared cell is pending as null (blank until the refetch); a text
  // cell's pending note sits in pendingText.
  const [pending, setPending] = useState<Record<string, number | null>>({});
  const [pendingText, setPendingText] = useState<Record<string, string | null>>({});
  // Two people changing one cell: a save names the cell as the server last
  // answered it (served, no overlay), and one someone changed meanwhile is
  // refused rather than written over (cell_conflict.go). A cell with this
  // person's own save on its way, or saved since the last answer, names
  // nothing: the person's own change is not a conflict.
  const served = useRef<{ cells?: Record<string, number>; texts?: Record<string, string> } | undefined>(undefined);
  const ownSaves = useRef<Map<string, number>>(new Map());
  const expectedFor = (k: string, isText: boolean): CellExpected | undefined => {
    const s = served.current;
    if (!s || ownSaves.current.has(k)) return undefined;
    if (isText) return s.texts && k in s.texts ? { text: s.texts[k] } : { blank: true };
    return s.cells && k in s.cells ? { value: s.cells[k] } : { blank: true };
  };
  const writeback = useMutation({
    mutationFn: ({ cellKey, metric_id, dim_codes, value, text, clear }: { cellKey: string; metric_id: string; dim_codes: Record<string, string>; value?: number; text?: string; clear?: boolean }) => {
      const isText = gridMeta?.metrics?.find(m => m.id === metric_id)?.format === "text";
      const expected = expectedFor(cellKey, isText);
      ownSaves.current.set(cellKey, (ownSaves.current.get(cellKey) ?? 0) + 1);
      return api.writeback({ metric_id, dim_codes, value, text, clear, model_id: ctx.model_id, revision_id: ctx.revision_id, recalc: "background", ...(expected ? { expected } : {}) });
    },
    // Every fact-derived query on the page, not just this grid's own: the
    // KPI cards and charts beside it must show the new number too.
    // Returning the promise defers onSettled until those refetches complete.
    onSuccess: () => invalidateModelData(qc),
    // A refused save (someone changed the cell) shows the cell as it now is.
    onError: () => invalidateModelData(qc),
    onSettled: (_data, _err, { cellKey: k }) => {
      const n = (ownSaves.current.get(k) ?? 1) - 1;
      if (n > 0) ownSaves.current.set(k, n); else ownSaves.current.delete(k);
      setPending((p) => { if (!(k in p)) return p; const n = { ...p }; delete n[k]; return n; });
      setPendingText((p) => { if (!(k in p)) return p; const n = { ...p }; delete n[k]; return n; });
    },
  });

  // Export requires a specific grid_def_id (the raw fact_input values are
  // resolved per-grid, see gridExport in internal/gateway) — unavailable
  // when this panel is rendered for the whole-model "all dimensions" view.
  const exportGrid = useMutation({
    mutationFn: (mode: "" | "values") => api.exportGrid(gridDefId!, ctx.revision_id, "xlsx", mode),
    onSuccess: ({ blob, filename }) => downloadBlob(blob, filename),
  });

  const [editing, setEditing]   = useState<Record<string, string>>({});
  // The model's date format: date cells are shown and typed in it.
  const dateFormat = useDateFormat();

  // ── Copy and paste, as a spreadsheet does (cellClipboard.ts) ──────────────
  // Shift+click selects the cells between the one in hand and the one
  // clicked; ⌘/Ctrl+C copies them as tab-separated lines; ⌘/Ctrl+V pastes
  // one value into every selected cell, or a block (from Excel, Sheets or
  // another grid) from the cell in hand down and across, in one write.
  const [sel, setSel] = useState<{ a: string; b: string } | null>(null);
  const [pasteNote, setPasteNote] = useState<{ tone: "ok" | "error"; text: string } | null>(null);
  const cellEl = (k: string) => scrollRef.current?.querySelector<HTMLElement>(`[data-cell="${CSS.escape(k)}"]`) ?? null;
  const selectedCells = (): HTMLTableCellElement[][] => {
    if (!sel) return [];
    const a = cellEl(sel.a), b = cellEl(sel.b);
    return a && b ? cellsBetween(a, b) : [];
  };
  // The selection's highlight, on the table cells themselves (React does
  // not manage data-sel, so a re-render keeps it).
  useEffect(() => {
    const root = scrollRef.current;
    if (!root) return;
    root.querySelectorAll("td[data-sel]").forEach(td => td.removeAttribute("data-sel"));
    if (!sel || sel.a === sel.b) return;
    const a = root.querySelector(`[data-cell="${CSS.escape(sel.a)}"]`), b = root.querySelector(`[data-cell="${CSS.escape(sel.b)}"]`);
    if (a && b) cellsBetween(a, b).flat().forEach(td => td.setAttribute("data-sel", "1"));
  });
  const pasteBatch = useMutation({
    mutationFn: (cells: { metric_id: string; dim_codes: Record<string, string>; value?: number; text?: string; member?: string; clear?: boolean }[]) =>
      api.writebackBatch({ model_id: ctx.model_id, revision_id: ctx.revision_id, recalc: "background", cells }),
    onSuccess: () => invalidateModelData(qc),
  });
  function onGridMouseDown(e: React.MouseEvent) {
    const target = (e.target as Element).closest<HTMLElement>("[data-cell]");
    if (!target) return;
    const k = target.dataset.cell!;
    const inHand = (document.activeElement as HTMLElement | null)?.dataset?.cell;
    if (e.shiftKey && (sel?.a || inHand)) {
      e.preventDefault();
      setSel({ a: sel?.a ?? inHand!, b: k });
      return;
    }
    setSel({ a: k, b: k });
  }
  function onGridCopy(e: React.ClipboardEvent) {
    const block = selectedCells();
    if (block.length === 0 || (block.length === 1 && block[0].length <= 1)) return;
    e.preventDefault();
    e.clipboardData.setData("text/plain", toClipboard(block.map(row => row.map(copyText))));
    setPasteNote({ tone: "ok", text: `Copied ${block.length} × ${block[0].length} cells.` });
  }
  function onGridPaste(e: React.ClipboardEvent) {
    const target = (e.target as Element).closest<HTMLElement>("[data-cell]");
    if (!target) return;
    const values = parseClipboard(e.clipboardData.getData("text/plain"));
    const block = selectedCells();
    const many = block.length > 1 || (block[0]?.length ?? 0) > 1;
    const one = values.length === 1 && values[0].length === 1;
    if (one && !many) return; // one value into one cell: typed as pasted, saved on leaving
    e.preventDefault();
    // Where each value goes: one value into every selected cell, or the block
    // from the selection's (or the cell in hand's) top-left, down and across.
    const pairs: [HTMLElement, string][] = [];
    let skipped = 0;
    if (one) {
      block.flat().forEach(td => { const el = editableIn(td); if (el) pairs.push([el, values[0][0]]); else skipped++; });
    } else {
      const start = many ? block[0][0] : target;
      values.forEach((row, r) => row.forEach((v, c) => {
        const el = editableIn(cellAt(start, r, c));
        if (el) pairs.push([el, v]); else skipped++;
      }));
    }
    const cells: { metric_id: string; dim_codes: Record<string, string>; value?: number; text?: string; member?: string; clear?: boolean }[] = [];
    const shown: Record<string, number | null> = {};
    for (const [el, raw] of pairs) {
      const v = raw.trim();
      const base = { metric_id: el.dataset.metric!, dim_codes: JSON.parse(el.dataset.codes ?? "{}") as Record<string, string> };
      if (v === "") { cells.push({ ...base, clear: true }); shown[el.dataset.cell!] = null; continue; }
      switch (el.dataset.kind) {
        case "number": {
          const typed = parseCellNumber(v);
          if (typed === null) { setPasteNote({ tone: "error", text: `Nothing pasted: “${v}” is not a number.` }); return; }
          const n = el.dataset.pct === "1" ? typed / 100 : typed; // as shown: 25 into a fraction is 0.25
          cells.push({ ...base, value: n }); shown[el.dataset.cell!] = n;
          break;
        }
        case "date": {
          const iso = (dateFormat ? parseDateText(v, dateFormat) : null) ?? pastedDate(v);
          if (!iso) { setPasteNote({ tone: "error", text: `Nothing pasted: “${v}” is not a date.` }); return; }
          cells.push({ ...base, text: iso });
          break;
        }
        case "picklist": cells.push({ ...base, member: v }); break;
        default: cells.push({ ...base, text: v });
      }
    }
    if (cells.length === 0) { setPasteNote({ tone: "error", text: "Nothing pasted: no cell there takes input." }); return; }
    if (cells.length > 500) { setPasteNote({ tone: "error", text: `Nothing pasted: ${cells.length} cells at once; paste up to 500.` }); return; }
    setPending(p => ({ ...p, ...shown }));
    pasteBatch.mutate(cells, {
      onSuccess: () => setPasteNote({ tone: "ok", text: `Pasted ${cells.length} cell${cells.length === 1 ? "" : "s"}${skipped ? `; ${skipped} read-only or total cell${skipped === 1 ? "" : "s"} left as they were` : ""}.` }),
      onError: (err) => setPasteNote({ tone: "error", text: `Nothing pasted: ${(err as Error).message}` }),
      onSettled: () => setPending(p => { const n = { ...p }; Object.keys(shown).forEach(k => delete n[k]); return n; }),
    });
  }
  // A cell whose text is not a number: it keeps the text, outlined, and the
  // grid says it was not saved (it used to revert silently).
  const [badInput, setBadInput] = useState<{ key: string; raw: string } | null>(null);
  // Right-click on an input cell opens its change history (enterprise).
  const [historyCell, setHistoryCell] = useState<CellRef | null>(null);
  const [showPivot, setShowPivot] = useState(false);

  // Pivot config: ordered arrays of item IDs (dim ID or METRICS_ID)
  const [pivotRows, setPivotRows]       = useState<string[]>([METRICS_ID]);
  const [pivotCols, setPivotCols]       = useState<string[]>([]);
  const [pivotContext, setPivotContext] = useState<string[]>([]);
  const [filterSel, setFilterSel]       = useState<Record<string, string>>({});
  // Several members chosen in one context selector (multiSelect), kept with
  // the single selection they were chosen over: a synced widget's later
  // choice moves filterSel, and that replaces them.
  const [multiSel, setMultiSel] = useState<Record<string, { codes: string[]; base: string }>>({});
  const multiOf = (dimId: string): string[] | null => {
    const m = multiSel[dimId];
    return multiSelect && m && m.codes.length > 1 && m.base === (filterSel[dimId] ?? "") ? m.codes : null;
  };
  const chooseMany = (dimId: string, codes: string[]) => {
    if (codes.length === 1) {
      setMultiSel(p => { const n = { ...p }; delete n[dimId]; return n; });
      setFilterValue(dimId, codes[0]);
      return;
    }
    setMultiSel(p => ({ ...p, [dimId]: { codes, base: filterSel[dimId] ?? "" } }));
  };
  // Find a row or column: narrows each axis to what matches (see searchAxis).
  const [find, setFind] = useState("");
  // Which metric is selected when METRICS_ID is in the context zone
  const [contextMetric, setContextMetric] = useState<string>("");

  // DnD state
  const [draggedId, setDraggedId]       = useState<string | null>(null);
  const [dragOverZone, setDragOverZone] = useState<string | null>(null);

  // The pinned context sent to the server: each context dim's current
  // selection (or default). METRICS_ID isn't a real dimension, so it's
  // excluded. Empty → server returns the whole model (small grids with no
  // context dims keep working unchanged).
  // A calculated member is not pinned: its values come from its siblings',
  // so the whole dimension is read and the grid works them out (resolveCell).
  const scope = useMemo(() => {
    const s: Record<string, string> = {};
    for (const dimId of pivotContext) {
      if (dimId === METRICS_ID) continue;
      // Several members: the whole dimension is read and the grid adds
      // up the chosen ones, as for a calculated member.
      if (multiOf(dimId)) continue;
      const code = filterSel[dimId];
      const calculated = gridMeta?.dimensions.find(d => d.id === dimId)?.members.some(m => m.code === code && m.formula);
      if (code && !calculated) s[dimId] = code;
    }
    return s;
  // eslint-disable-next-line react-hooks/exhaustive-deps -- multiOf reads multiSel, filterSel and multiSelect
  }, [pivotContext, filterSel, gridMeta, multiSel, multiSelect]);
  const scopeKey = JSON.stringify(scope);

  // Rows or columns following the dashboard's selection (follow_rows /
  // follow_columns) show what is under the member another widget selected —
  // in the same dimension, a parent dimension or a grouping. This grid's own
  // clicks select for the others, never narrow it: it reads, per dimension,
  // the newest member someone else selected.
  // It follows the selection the selector bar drives: the bar stands above it
  // (the bar stood half-way down a project dashboard, above its first chart,
  // while the activity grids above it already showed the bar's project).
  useFollowsBar(following);
  const selfId = useId();
  const foreignSel = useMemo(() => (following && followSync ? foreignSelection(followSync, selfId) : {}), [following, followSync, selfId]);
  const modelDims = modelMeta;
  // The members a followed axis shows go with the read (members): served from
  // stored rows, the server reads only those — a project's eleven activities,
  // not the portfolio's 1,200 (2026-11-27). Until the model's dimensions are
  // known, the read waits for them rather than reading everything first.
  const readMembers = useMemo(() => {
    if (!following || !followSync) return undefined;
    const all = (modelDims as GridData | undefined)?.all_dimensions;
    if (!all) return undefined;
    const out: Record<string, string[]> = {};
    for (const id of [...(followRows ? pivotRows : []), ...(followColumns ? pivotCols : [])]) {
      if (id === METRICS_ID) continue;
      const shown = selectionScope(id, all, foreignSel);
      if (shown && shown.size > 0 && shown.size <= 500) out[id] = [...shown].sort();
    }
    return Object.keys(out).length > 0 ? out : undefined;
  }, [following, followSync, modelDims, foreignSel, followRows, followColumns, pivotRows, pivotCols]);
  const membersReady = !following || !followSync || !!modelDims;
  const membersKey = readMembers ? JSON.stringify(readMembers) : "";
  // The metrics read: those shown, and the one the rows are sorted by when it
  // is not among them.
  const readMetricIds = metricIds && metricIds.length > 0 && rowSort?.metric_id && !metricIds.includes(rowSort.metric_id)
    ? [...metricIds, rowSort.metric_id] : metricIds;

  // While a new scope loads, the last scope's answer is kept for the grid's
  // layout. Its cells are keyed by the members chosen before, so no cell of
  // the new scope is in them: read from them, every input showed an editable
  // 0 until the answer landed — 5 s on the Playground, for values that were
  // there (2026-10-23) — as it did before the first answer. Until the scope's
  // own answer is in (cellsLoading), every value reads as not yet known
  // ("…") and takes no input.
  const { data: cellsData, error: cellsError, isPlaceholderData } = useQuery({
    queryKey: ["grid-cells", ctx.revision_id, gridDefId ?? "all", scopeKey, membersKey, readMetricIds?.join(",") ?? ""],
    // fields "cells": the metadata comes from gridMeta above; the model's
    // dimensions and metrics (~1 MB on a 31-dimension model) are not sent
    // again with every grid's cells (2026-11-28).
    // metricIds: a widget showing some of the grid's metrics reads those
    // alone (pickMetrics shows the same ones).
    // collapse: each pinned context dimension is added up at its member by
    // the server where it can (GridData.collapsed) — one cell per row and
    // column, not one per project under "All projects" (2026-11-29).
    queryFn: ({ signal }) => api.getGrid(ctx.revision_id, gridDefId, { scope, members: readMembers, fields: "cells", metricIds: readMetricIds, collapse: Object.keys(scope), signal }),
    enabled: pivotContextReady && membersReady,
    // While a write's dependents are being recalculated the grid asks every
    // 0.4 s instead of every 2 s, so the result shows as soon as it lands.
    refetchInterval: (q) => (q.state.data?.recalc_pending ? 250 : 2000),
    // An answer younger than the poll is current: a grid mounted again (its
    // row moved below the selector bar as the widgets around it loaded) used
    // it instead of reading the same cells again (2026-11-27). A save
    // invalidates it at once.
    staleTime: 2000,
    placeholderData: (prev) => prev,
  });
  // The server's answer as the next save names it (expectedFor).
  useEffect(() => { served.current = cellsData ? { cells: cellsData.cells, texts: cellsData.texts } : undefined; }, [cellsData]);
  const cellsLoading = isPlaceholderData || cellsData === undefined;

  // A write answered before its dependents were recalculated: calculated
  // cells show as pending until the grid's poll reports the pass landed.
  const recalcPending = !!cellsData?.recalc_pending;
  // When it lands, every widget of the page reads the new values at once:
  // the KPI tiles and charts reloaded when the value was saved, before the
  // pass, and would otherwise wait for their own 2 s poll.
  const wasPending = useRef(false);
  useEffect(() => {
    if (wasPending.current && !recalcPending) refreshAfterRecalc(qc);
    wasPending.current = recalcPending;
  }, [recalcPending, qc]);

  // Merge cheap metadata with the scoped cells so everything downstream still
  // reads a single `grid` object (dimensions/metrics from meta, cells/totals
  // from the scoped query).
  const grid = useMemo(() => {
    if (!gridMeta) return undefined;
    return {
      ...gridMeta,
      cells: overlay(cellsData?.cells ?? {}, pending),
      texts: overlay(cellsData?.texts ?? {}, pendingText),
      totals: cellsData?.totals ?? {},
      // Which metrics a table of records posts into come with the cells.
      posted_from: cellsData?.posted_from ?? {},
    };
  }, [gridMeta, cellsData, pending, pendingText]);
  // Cells (and totals, by bare metric id) the server withholds from this
  // viewer — fail-closed, see GridData.withheld. Everything that would be
  // built from one renders blank.
  const withheld = useMemo(() => new Set(cellsData?.withheld ?? []), [cellsData]);
  // The context dimensions the server added up at their selected member, and
  // for which metrics: their cell AT the member stands for every leaf under it.
  const collapsedAt = useMemo(() => new Map(Object.entries(cellsData?.collapsed ?? {})
    .map(([dimId, c]) => [dimId, { code: c.code, metrics: new Set(c.metric_ids) }])), [cellsData]);
  const isLoading = metaLoading;
  const error = metaError ?? cellsError;

  // Initialise pivot config when dims first arrive or grid changes
  const dimsKey = (grid?.dimensions ?? []).map(d => d.id).join(",");
  useEffect(() => {
    if (!gridMeta) return;
    const dims = grid?.dimensions ?? [];
    // A grid with no dimension (one setting, such as an actual-through
    // month) has no pivot to set up, but its values still need the cells
    // query: returning before marking it ready left the cell at "—" while
    // the stored value drove every formula.
    if (!dims.length) {
      // eslint-disable-next-line react-hooks/set-state-in-effect -- initialize pivot state when the grid's structure arrives
      setPivotContextReady(true);
      return;
    }
    const allKnown = new Set([...pivotRows, ...pivotCols, ...pivotContext]);
    const needsInit = dims.some(d => !allKnown.has(d.id)) || allKnown.size === 0;
    if (!needsInit) return;

    const validId = (id: string) => id === METRICS_ID || dims.some(d => d.id === id);
    if (defaultView) {
      // A saved layout may leave a zone out ({"rows": [...], "cols": [...]}
      // from the API or the AI Developer): a missing zone is empty.
      const rows = defaultView.rows ?? [], cols = defaultView.cols ?? [], context = defaultView.context ?? [];
      setPivotRows(rows.filter(validId));
      // Metrics the layout places nowhere are drawn across the columns: they
      // are listed there, so Pivot data offers them to drag (to Context, to
      // name one metric once instead of over every column). Unlisted, they
      // could not be moved at all (2026-11-05).
      const metricsPlaced = [...rows, ...cols, ...context].includes(METRICS_ID);
      // One metric placed nowhere is named once, above the grid, as a
      // context: under every column it repeated its name (and INPUT/CALC)
      // month after month (2026-11-06). Dragged to Columns, it goes back.
      const oneMetric = !metricsPlaced && pickMetrics(grid?.metrics ?? [], metricIds).length === 1;
      setPivotCols([...cols.filter(validId), ...(metricsPlaced || oneMetric ? [] : [METRICS_ID])]);
      // A dimension the saved layout puts in no zone (a layout naming only
      // its pins in filter_sel) is a context selector at its pinned member,
      // never dropped: dropped, every cell key missed it and read nothing.
      const placed = new Set([...rows, ...cols, ...context]);
      setPivotContext([...context.filter(validId), ...(oneMetric ? [METRICS_ID] : []), ...dims.filter(d => !placed.has(d.id)).map(d => d.id)]);
      const baseSel = Object.fromEntries(dims.map(d => [d.id, defaultLeafCode(d) ?? ""]));
      setFilterSel({ ...baseSel, ...(defaultView.filter_sel ?? {}) });
    } else {
      // Fallback: Metrics in Rows, first dim in Cols, rest in Context
      setPivotRows([METRICS_ID]);
      setPivotCols(dims.length > 0 ? [dims[0].id] : []);
      setPivotContext(dims.slice(1).map(d => d.id));
      // A context dim's default selection must be a leaf — d.members[0] is
      // sorted by code, and for a same-dimension hierarchy (e.g. months
      // with year parents) a parent code like "2026" sorts before its own
      // leaf "2026-01", which would make comboIsAgg/resolveCell treat every
      // combo as touching an agg node instead of showing real data.
      setFilterSel(Object.fromEntries(dims.map(d => [d.id, defaultLeafCode(d) ?? ""])));
    }
    setContextMetric(cm => cm || (pickMetrics(grid?.metrics ?? [], metricIds)[0]?.id ?? ""));
    setPivotContextReady(true);
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dimsKey, !!gridMeta]);

  // Must be called unconditionally on every render (rules of hooks), so
  // this sits before the early-return guards below. Uses raw
  // grid?.dimensions rather than the fully-processed post-guard `dims`/
  // `ctxDims` (display-level filtering, ancestor augmentation) — a
  // deliberate simplification that only affects the seed value in the
  // edge case of a context dim with a non-null display_level; actual
  // rendering/cell-lookup always uses the real ctxDims + filterSel below.
  const ctxDimsForSync = (grid?.dimensions ?? []).filter(d => pivotContext.includes(d.id));
  const setFilterValue = useWidgetContextSync(ctxDimsForSync, !!syncContext, filterSel, setFilterSel);
  const ownsSelector = useSelectorOwnership(!!syncContext);
  // Click-to-select: a member label on a row/column axis pushes that member
  // into the dashboard-wide context, so every synced selector for the same
  // dimension (KPIs, charts, other grids' filters) follows — "click Germany,
  // see Germany everywhere". Null when this grid is not synced.
  // Works on any dashboard, independent of this grid's own sync flag: the
  // click is the user's explicit choice (see ChartWidget for the same rule).
  const pushSync = useSyncSetter(true);
  const selPos: SelectorsPosition = selectorsPosition ?? "top";
  const selVertical = selPos === "left" || selPos === "right";
  // The row-label column: widget_props.label_width when set, else a minimum
  // the labels may grow past.
  const labelCol = (dflt: number): React.CSSProperties =>
    labelWidth ? { minWidth: labelWidth, width: labelWidth, maxWidth: labelWidth } : { minWidth: dflt };
  const pickProps = (dimId: string | undefined, dimName: string | undefined, code: string, label: string) =>
    pushSync && dimId
      ? { className: "mvx-header-cell--pickable", title: `Set ${dimName ?? "context"} to ${label} for synced widgets`, onClick: () => pushSync(dimId, code, selfId) }
      : {};
  // The Total row's label selects every member of each row dimension for the
  // synced widgets: the dimension's one top member, or no selection where it
  // has several (the rows a following grid narrowed come back).
  const pickAllProps = (axisDims: { id: string; name: string; label?: string }[]) => {
    if (!pushSync || axisDims.length === 0) return {};
    const topOf = (dimId: string) => {
      const members = (grid?.dimensions ?? []).find(d => d.id === dimId)?.members ?? [];
      const codes = new Set(members.map(m => m.code));
      const tops = members.filter(m => !m.parent_code || !codes.has(m.parent_code));
      return tops.length === 1 ? tops[0].code : "";
    };
    return {
      className: "mvx-header-cell--pickable",
      title: `Show every ${axisDims.map(d => d.label || d.name).join(" and ")} in synced widgets`,
      onClick: () => axisDims.forEach(d => pushSync(d.id, topOf(d.id), selfId)),
    };
  };
  const pickComboProps = (combo: { code: string; label: string }[], axisDims: { id: string; name: string }[]) =>
    pushSync && combo.length > 0
      ? {
          className: "mvx-header-cell--pickable",
          title: `Set ${combo.map((m, i) => `${axisDims[i]?.name ?? "context"} to ${m.label}`).join(", ")} for synced widgets`,
          onClick: () => combo.forEach((m, i) => { if (axisDims[i]) pushSync(axisDims[i].id, m.code, selfId); }),
        }
      : {};

  if (isLoading) return <LoadingState label="Loading grid…" />;
  if (error) return <ErrorState message={(error as Error).message} />;
  if (!grid) return null;
  // Alias to a non-optional const so nested closures see the narrowed type.
  const g = grid;

  // Backend has already filtered hidden members/metrics and marked readonly ones.
  // Just unpack — no client-side ID lookup needed.
  const dimsBase = (g.dimensions ?? []).map(dim => {
    const level = dim.display_level;
    if (level == null) return dim; // null = all levels, no filtering
    const lvl: number = level;    // narrow away null for closures below
    const tree = buildMemberTree(dim.members);
    let filtered: DimMember[];
    if (lvl === -1) {
      filtered = treeLeaves(tree);
    } else {
      const out: DimMember[] = [];
      function collectLevel(nodes: MemberTreeNode[]) {
        for (const n of nodes) {
          if (n.level === lvl) out.push(n.member);
          else if (n.level < lvl) collectLevel(n.children);
        }
      }
      collectLevel(tree);
      filtered = out.length > 0 ? out : dim.members;
    }
    // Return a dim with only the filtered members and no parent_code relationships
    // (the selected level is treated as flat — no further hierarchy).
    return { ...dim, display_level: null, members: filtered.map(m => ({ ...m, parent_code: undefined })) };
  }).map(dim => ({ ...dim, members: withAncestorMembers(g, dim) }));
  // A context selection of several members is one ad-hoc parent of them in
  // the grid's own copy of the dimension; its selector lists them as they are.
  const dims = dimsBase.map(dim => {
    const codes = pivotContext.includes(dim.id) ? multiOf(dim.id) : null;
    return codes ? withSelection(dim, codes) : dim;
  });
  const selectorMembers = (dimId: string) => dimsBase.find(d => d.id === dimId)?.members ?? [];
  // A dimension whose members carry their own number format (its
  // format_property, migration 190): a cell at such a member is shown, and
  // its calculated members evaluated, in that format — the margin row of a
  // line dimension that mixes amounts, percentages and headcount.
  const memberFormatOf = dims.map(d => {
    if (!d.format_property) return null;
    const prop = d.format_property.toLowerCase();
    const byCode = new Map<string, Metric["format"]>();
    for (const mm of d.members) {
      const props = mm.properties ?? {};
      const k = Object.keys(props).find(x => x.toLowerCase() === prop);
      const v = k ? String(props[k]).trim().toLowerCase() : "";
      if (v === "percentage" || v === "number" || v === "currency") byCode.set(mm.code, v);
    }
    return byCode;
  });
  // A calculated member's own format wins (a Variance % column is a
  // percentage on every line); then the first other member that has one.
  const cellMetric = (m: Metric, fc: DimMember[]): Metric => {
    for (const calcFirst of [true, false]) {
      for (let i = 0; i < fc.length; i++) {
        if (!!fc[i]?.formula !== calcFirst) continue;
        const f = memberFormatOf[i]?.get(fc[i]?.code ?? "");
        // A percentage by its member is a fraction in a model holding them.
        if (f) return f === m.format ? m : { ...m, format: f, percent_fraction: f === "percentage" && !!g.percent_fractions };
      }
    }
    return m;
  };
  const visibleMetrics = pickMetrics(g.metrics ?? [], metricIds);
  const metricsInRows    = pivotRows.includes(METRICS_ID);
  const metricsInContext = pivotContext.includes(METRICS_ID);
  // In the zone's own order (a saved layout's rows [region, product] are
  // region then product), not the grid's.
  const inZone = (zone: string[]) => zone.flatMap(id => dims.filter(d => d.id === id));
  // A widget's show_members: the axis lists only those members, flat, in
  // the order given (FY, Q1, Q2, H2). Only the axis changes — dims keeps
  // the hierarchy, so a total among them still adds up its children.
  const onAxis = (d: DimInfo): DimInfo => {
    const codes = showMembers?.[d.id];
    if (!codes || codes.length === 0) return d;
    const picked = codes.flatMap(c => d.members.filter(m => m.code === c).map(m => ({ ...m, parent_code: undefined })));
    return picked.length > 0 ? { ...d, members: picked } : d;
  };
  // When metrics are in the context zone, only show the one selected metric in the grid
  const ctxMetricId = visibleMetrics.some(v => v.id === contextMetric) ? contextMetric : (visibleMetrics[0]?.id ?? "");
  const findQuery = find.trim().toLowerCase();
  // Members of a row dimension holding a value — a number other than 0 or a
  // text — in a shown metric at the selected context; their parents stay too.
  // Only cells the widget shows count: a column (or another row dimension)
  // narrowed by show_members or a followed selection, and the one metric
  // shown when metrics sit in the context, leave the rest out — a Top 10 of
  // the Base scenario kept projects whose value was only in Inflation
  // (2026-11-27).
  const withData = (axes: DimInfo[]) => (d: DimInfo): DimInfo => {
    if (!hideEmptyRows) return d;
    const at = dims.findIndex(x => x.id === d.id);
    if (at < 0) return d;
    const shown = new Set(metricsInContext ? [ctxMetricId] : visibleMetrics.map(m => m.id));
    const pins = inZone(pivotContext).map(c => ({ at: dims.findIndex(x => x.id === c.id), code: filterSel[c.id] ?? defaultLeafCode(c) ?? "" }))
      .filter(p => p.at >= 0 && p.code && p.code !== SELECTION_CODE);
    const onlyShown = axes.filter(a => a.id !== d.id && !dims.includes(a))
      .map(a => ({ at: dims.findIndex(x => x.id === a.id), codes: new Set(a.members.map(m => m.code)) }))
      .filter(a => a.at >= 0);
    const keep = new Set<string>();
    const consider = (key: string, has: boolean) => {
      if (!has) return;
      const parts = key.split(":");
      if (parts.length !== dims.length + 1 || !shown.has(parts[0])) return;
      if (pins.some(p => parts[p.at + 1] !== p.code)) return;
      if (onlyShown.some(a => !a.codes.has(parts[a.at + 1]))) return;
      keep.add(parts[at + 1]);
    };
    for (const [key, v] of Object.entries(g.cells ?? {})) consider(key, typeof v === "number" && v !== 0);
    for (const [key, t] of Object.entries(g.texts ?? {})) consider(key, !!t && t.trim() !== "");
    const byCode = new Map(d.members.map(m => [m.code, m]));
    for (const code of [...keep]) {
      let p = byCode.get(code)?.parent_code;
      for (let guard = 0; p && guard < 50; guard++) { keep.add(p); p = byCode.get(p)?.parent_code; }
    }
    const members = d.members.filter(m => keep.has(m.code));
    return members.length > 0 ? { ...d, members } : d;
  };
  // An axis following the dashboard's selection: only the members under it,
  // the highest of them on top (a member whose parent is left out heads its part).
  const scopeDims = (modelDims as GridData | undefined)?.all_dimensions ?? g.all_dimensions ?? g.dimensions ?? [];
  const followed: { dim: DimInfo; shown: number }[] = [];
  const narrowed = (on: boolean) => (d: DimInfo): DimInfo => {
    if (!on || !followSync) return d;
    const scope = selectionScope(d.id, scopeDims, foreignSel);
    if (!scope) return d;
    const members = d.members.filter(m => scope.has(m.code)).map(m => (m.parent_code && scope.has(m.parent_code) ? m : { ...m, parent_code: undefined }));
    followed.push({ dim: d, shown: members.length });
    return { ...d, members };
  };
  const rowAxes  = inZone(pivotRows).map(onAxis).map(narrowed(!!followRows));
  const colAxes  = inZone(pivotCols).map(onAxis).map(narrowed(!!followColumns));
  const rowDims  = rowAxes.map(withData([...rowAxes, ...colAxes])).map(d => searchAxis(d, findQuery) ?? d);
  const colDims  = colAxes.map(d => searchAxis(d, findQuery) ?? d);
  const ctxDims  = inZone(pivotContext);
  // Every context dimension is pinned in the read (scope): its totals are the
  // grid's total under the selection shown, each row and column dimension
  // taken whole — the one number a ratio's Total over a flat dimension has (a
  // Rate or Formula metric cannot be added up from its rows; a tester's fill
  // rate by SKU, scenario S1 selected, read "—", 2026-11-24). Not while a
  // search or a followed selection narrows an axis: the rows shown are then
  // fewer than the total's. colTotal reads it only once the selection's own
  // answer is in (cellsLoading), never the previous selection's.
  const totalsAtContext = ctxDims.every(d => scope[d.id] !== undefined) && !findQuery && !followRows && !followColumns;
  // On an axis, the metrics narrow to those matching the search, when any do.
  const foundMetrics = findQuery ? visibleMetrics.filter(m => m.label.toLowerCase().includes(findQuery) || m.name.toLowerCase().includes(findQuery)) : [];
  const gridMetrics = metricsInContext ? visibleMetrics.filter(m => m.id === ctxMetricId)
    : foundMetrics.length > 0 ? foundMetrics : visibleMetrics;
  const findMisses = !!findQuery && foundMetrics.length === 0 &&
    ![...inZone(pivotRows), ...inZone(pivotCols)].some(d => searchAxis(d, findQuery));

  // ── Hierarchy-aware dimension trees ────────────────────────────────────────
  // Trees are built only for single-dimension row/col zones; multi-dim zones
  // keep the existing flat crossProduct behaviour.
  const colTree  = colDims.length === 1 ? buildMemberTree(colDims[0].members)  : null;
  const rowTree  = rowDims.length === 1 ? buildMemberTree(rowDims[0].members)  : null;
  const colDepth = colTree ? memberTreeDepth(colTree) : 0;
  const rowDepth = rowTree ? memberTreeDepth(rowTree) : 0;
  const hasColHierarchy = colDepth > 0;
  const hasRowHierarchy = rowDepth > 0;

  // effectiveColCombos: leaves + one trailing group-Total column per parent
  // when hierarchy, full crossProduct otherwise. A parent/group node gets a
  // real, read-only, aggregated data column (via colAxisEntries) rather than
  // being header-only — comboIsAgg/resolveCell already aggregate it correctly
  // regardless of whether the hierarchy is same-dimension or cross-dimension.
  const colAxisMembers = hasColHierarchy && colTree ? colAxisEntries(colTree) : null;
  const effectiveColCombos: DimMember[][] = colAxisMembers
    ? colAxisMembers.map(m => [m])
    : crossProduct(colDims);

  // colHeaderLevels: multi-level header structure for hierarchical column dims.
  const colHeaderLevels: ColHeaderCell[][] | null = hasColHierarchy && colTree
    ? buildColHeaderLevels(colTree, colDepth)
    : null;

  // flatRowEntries: depth-first ordered row entries for hierarchical row dims.
  // While searching every match shows, whatever is collapsed.
  const flatRowEntries = hasRowHierarchy && rowTree ? flattenTree(rowTree, findQuery ? () => false : rowCollapsed) : null;

  const rowCombos = crossProduct(rowDims);   // [[]] when empty → one "All" row
  const colCombos = crossProduct(colDims);   // full crossProduct for formula evaluation
  // A grid with no dimension on its columns heads its one column with what
  // its context selects ("Sep 2026"), not "Value" (2026-11-13).
  const ctxHeader = ctxDims.map(d => {
    const label = (code: string) => selectorMembers(d.id).find(m => m.code === code)?.label ?? code;
    const many = multiOf(d.id);
    if (many) return many.map(label).join(", ");
    const code = filterSel[d.id] ?? defaultLeafCode(d) ?? "";
    return code ? label(code) : "";
  }).filter(Boolean).join(" · ") || "Value";
  // A wide matrix (a year of months) fits its box before it scrolls.
  const colMin = colCombos.length > 8 ? 74 : 90;
  // Its column headers keep 6 px each side, not 12: a one-word layer name
  // ("Intercompany") set its column's width, and 11 of them held a
  // consolidation matrix past its widget (O051).
  const wideHeaderPad: React.CSSProperties = colMin < 90 ? { paddingLeft: 6, paddingRight: 6 } : {};

  // Build full DimMember[] in dims order for a (rowCombo, colCombo) pair
  function fullCombo(rc: DimMember[], cc: DimMember[]): DimMember[] {
    const byId: Record<string, string> = {};
    rowDims.forEach((d, i) => { byId[d.id] = rc[i]?.code ?? ""; });
    colDims.forEach((d, i) => { byId[d.id] = cc[i]?.code ?? ""; });
    // Default context selection must land on a leaf member — d.members[0]
    // is sorted by code, and for a same-dimension hierarchy (e.g. months
    // with year parents) a parent code like "2026" sorts before its own
    // leaf "2026-01", which would make every combo look like it touches an
    // agg node (isAggNode below) and always resolve via aggregation instead
    // of a direct leaf lookup.
    ctxDims.forEach(d => { byId[d.id] = multiOf(d.id) ? SELECTION_CODE : (filterSel[d.id] ?? defaultLeafCode(d) ?? ""); });
    return dims.map(d => {
      const code = byId[d.id] ?? "";
      return d.members.find(m => m.code === code) ?? { id: "", code, label: code };
    });
  }

  // The grid's time dimension (a revision allows one per grid), and the
  // chronological position of a period code, for time_summary's first/last.
  const timeDimIdx = dims.findIndex(d => d.dimension_type === "time");
  const periodIndex = new Map<string, number>();
  for (const d of g.all_dimensions ?? g.dimensions ?? []) {
    if (d.dimension_type !== "time") continue;
    d.members.forEach((m, i) => { if (!periodIndex.has(m.code)) periodIndex.set(m.code, m.time_index ?? i); });
  }
  function periodOrder(code: string | undefined): number {
    return code === undefined ? -1 : (periodIndex.get(code) ?? Number.MAX_SAFE_INTEGER);
  }

  function getKey(metricId: string, fc: DimMember[]): string {
    return dims.length === 0 ? metricId : cellKey(metricId, fc.map(m => m.code));
  }

  // Returns true if the member is a parent aggregation node in its dimension
  function isAggNode(dim: DimInfo, member: DimMember): boolean {
    return dim.members.some(m => m.parent_code === member.code);
  }

  // The leaf members at or under code, in the dimension's order.
  function leavesUnder(dim: DimInfo, code: string): DimMember[] {
    const inTree = new Set([code]);
    for (let grew = true; grew;) {
      grew = false;
      for (const m of dim.members) {
        if (!inTree.has(m.code) && m.parent_code && inTree.has(m.parent_code)) { inTree.add(m.code); grew = true; }
      }
    }
    return dim.members.filter(m => inTree.has(m.code) && !m.formula && !isAggNode(dim, m));
  }

  // How a metric totals over each dimension (migration 174), as the server
  // reads it (rollup.RuleCombo): a dimension totalling as one member
  // (first, last) at a member with members under it is read at the first or
  // last leaf there; one with no total (none) has no value above its
  // members — undefined. Without such a rule the combo comes back as it is.
  function ruleCombo(metricId: string, fc: DimMember[]): DimMember[] | undefined {
    let out: DimMember[] | null = null;
    for (let i = 0; i < dims.length; i++) {
      const rule = memberTotalRule(dims[i], metricId);
      if (rule === "sum" || !fc[i] || !isAggNode(dims[i], fc[i])) continue;
      if (rule === "none") return undefined;
      const leaves = leavesUnder(dims[i], fc[i].code);
      if (leaves.length === 0) return undefined;
      out ??= [...fc];
      out[i] = rule === "first" ? leaves[0] : leaves[leaves.length - 1];
    }
    return out ?? fc;
  }

  // Recursively resolves a cell value for any metric (INPUT or CALC) at any combo.
  // For parent dimension members, reduces the leaves under them flat by the
  // metric's agg_rule (flatValue).
  // For leaf combos, reads grid.cells directly — the server now populates it
  // with calc-metric values (from runtime.calc_result) exactly like it always
  // has for input values, so no client-side formula evaluation is needed here.
  // All-metrics lookup carries dimension_ids (see backend grid() comment on
  // all_metrics) — g.metrics entries don't, so crossDimensionSources
  // (which needs a metric's own dims to roll up) must look up here.
  function fullMetric(metricId: string): Metric | undefined {
    return (g.all_metrics ?? g.metrics).find(m => m.id === metricId);
  }

  // Return values: a number; undefined = no value (rendered "—"); null = the
  // server WITHHELD this cell or something it is built from (rendered "—"
  // too, and — unlike undefined — never counted as 0 by a parent or total:
  // a restricted viewer must not see a partial sum of what they can see).
  function resolveCell(metricId: string, fc: DimMember[], depth = 0): number | null | undefined {
    if (cellsLoading) return undefined;
    if (dims.length === 0) return withheld.has(metricId) ? null : (g.totals[metricId] ?? 0);
    // A calculated member, at any level of the other dimensions: its formula
    // over its siblings at the same coordinate — the FY Variance % from the
    // FY RF and LY, never the months' percentages added up. The server works
    // out the same at the cells it sends (addCalculatedMemberCells).
    const calcAt = fc.findIndex(m => !!m?.formula);
    if (calcAt >= 0 && depth < 8) {
      const metric = fullMetric(metricId) ?? g.metrics.find(m => m.id === metricId);
      const cellFormat = metric ? cellMetric(metric, fc.map((x, i) => (i === calcAt ? ({ code: "" } as DimMember) : x))).format : undefined;
      return evalMemberFormula(fc[calcAt].formula!, cellFormat ?? "number", (code) => {
        const sibling = dims[calcAt].members.find(m => m.code.toUpperCase() === code.toUpperCase());
        if (!sibling) return undefined;
        const sfc = [...fc];
        sfc[calcAt] = sibling;
        return resolveCell(metricId, sfc, depth + 1);
      });
    }
    if (withheld.has(getKey(metricId, fc))) return null;
    // The grand total (every dimension at its root) is what the server's
    // `totals` answers; if the server withheld it, no client rollup of the
    // visible children may stand in for it.
    if (withheld.has(metricId) && dims.every((dim, i) => isAggNode(dim, fc[i]) && !fc[i].parent_code && fc[i].code !== SELECTION_CODE)) return null;
    // The metric's total rules (ruleCombo). The formula/rate branch below
    // reads the server's rows by the combo as shown: they follow the rules
    // already.
    const ruled = ruleCombo(metricId, fc);
    if (ruled === undefined) return undefined;
    const metric = g.metrics.find(m => m.id === metricId);
    const aggRule = metric?.agg_rule ?? "sum";
    // agg_rule none (an index, a pick-list): nothing above the leaves of
    // its non-time dimensions, as the server answers.
    if (aggRule === "none" && ruled.some((m, i) => dims[i].dimension_type !== "time" && isAggNode(dims[i], m))) return undefined;

    // 'formula' and 'rate' cannot be derived from children at all. The first
    // is this metric's own expression re-evaluated against aggregated inputs;
    // the second is one metric's total divided by another's. Neither is a
    // combination of the values below it, and the browser has no formula
    // evaluator to work one out — that was removed on purpose when grid values
    // converged on server-computed ones.
    //
    // The switch below has no case for either, so they fell to `default` and
    // were summed: a Sales metric set to Formula showed 92 + 200 = 292 where
    // its own rule says 13.5 x 54 = 729. That is the same silent-sum the
    // server's rollup.combineAgg used to do, still living in the client.
    //
    // So take the server's answer and never combine. Only the grand total is
    // published for these rules, which is the aggregate this grid actually
    // renders; an intermediate rollup in a deeper hierarchy has no
    // server-side value to read and is left blank rather than invented.
    //
    // A pure-ratio average (aggregate_evaluated with agg_rule average) is
    // the same above a NON-TIME parent: the scheduler evaluates its formula
    // at the aggregate (tsEvaluator.finish's useEval), so the mean of the
    // leaf cells is a number no server reader gives. Over time alone (a
    // leaf member at Q1) it is its leaf periods reduced by time_summary,
    // which flatValue below does.
    const evaluatedAvg = aggRule === "average" && !!metric?.aggregate_evaluated &&
      dims.some((dim, i) => i !== timeDimIdx && isAggNode(dim, fc[i]));
    if (aggRule === "formula" || aggRule === "rate" || evaluatedAvg) {
      const serverCell = g.cells[getKey(metricId, fc)];
      if (serverCell !== undefined) return serverCell;
      // g.totals is the server's aggregate over the WHOLE grid — it knows
      // nothing about the client's context selectors. The only combo it
      // truthfully answers is the one where EVERY dimension is rolled up to
      // its root: the grand total itself. Any other combo — a root rollup
      // while a context selector pins another dimension to a leaf, an
      // intermediate rollup, or a genuinely empty leaf intersection — has
      // no client-derivable value for these rules (no formula evaluator
      // here, and combining per-combo ratios is exactly the wrong math this
      // branch exists to prevent), so it renders as "—" rather than any
      // number that might be false. Two live incidents forced this shape:
      // empty leaf cells first showed the grand total (a Canada-restricted
      // user saw margin_pct 60 at a no-data intersection), and after that
      // was fixed, the World rollup column showed the all-periods total
      // under a Q1 context — "these mistakes must never happen".
      // A selection of several members is no root: the server's totals
      // know nothing of it, and these rules cannot be added up.
      const allRoots = dims.every((dim, i) => isAggNode(dim, fc[i]) && !fc[i].parent_code && fc[i].code !== SELECTION_CODE);
      if (!allRoots) return undefined;
      if (withheld.has(metricId)) return null;
      return g.totals[metricId] ?? (evaluatedAvg ? undefined : 0);
    }

    // A parent combo reduces FLAT over every leaf combo under it (see
    // flatValue); a leaf is its own cell, or — when this grid mirrors a
    // metric whose native dims differ from its own (a rollup grid, see
    // rollup_source_grid_id) and no direct cell will ever exist here — the
    // cells it relates to. A leaf with nothing to read is 0 here (getVal
    // shows it as "—").
    //
    // A leaf's own cell is its value as it is: running it through
    // flatValue would combine one value by agg_rule, and a count of one
    // leaf is 1, not the leaf's value.
    fc = ruled;
    if (!comboIsAgg(fc)) {
      const direct = g.cells[getKey(metricId, fc)];
      if (direct !== undefined) return direct;
      if (!leafSources(metricId, fc).mirrored) return 0;
      return flatValue(metricId, [fc], aggRule) ?? 0;
    }
    return flatValue(metricId, [fc], aggRule);
  }

  // The cells a LEAF combo's value is read from, each mapped to its leaf
  // period on a time dimension (undefined without one): the combo's own cell
  // when the server sent (or withheld) it, otherwise the cells a rollup grid
  // mirrors from the metric's native dimensions (crossDimensionSources),
  // otherwise the own cell with no value. `mirrored` is true for the second.
  function leafSources(metricId: string, fc: DimMember[]): { sources: Map<string, string | undefined>; mirrored: boolean } {
    const key = getKey(metricId, fc);
    const own = () => new Map([[key, timeDimIdx >= 0 ? fc[timeDimIdx]?.code : undefined]]);
    if (g.cells[key] !== undefined || withheld.has(key)) return { sources: own(), mirrored: false };
    const full = fullMetric(metricId);
    // A metric shown on its own dimensions mirrors nothing: its cell is its
    // only source, and no cell is no value. Read as mirrored, a never-entered
    // input added up nothing and showed 0 — "0.0%" beside an entered 0, where
    // blank and 0 differ (2026-11-19).
    const own_dims = full?.dimension_ids ?? [];
    if (own_dims.length === dims.length && dims.every(d => own_dims.includes(d.id))) return { sources: own(), mirrored: false };
    const mirrored = full ? crossDimensionSources(g, full, dims, fc) : undefined;
    return mirrored ? { sources: mirrored, mirrored: true } : { sources: own(), mirrored: false };
  }

  // Every distinct leaf cell under the combos, collected into `out`. A combo
  // is expanded through each dimension whose member has children, so a
  // parent two levels up reaches its leaves directly. Returns true when a
  // time dimension was expanded (an aggregate period such as Q1 or FY26).
  function collectLeafSources(metricId: string, fc: DimMember[], out: Map<string, string | undefined>, depth = 0): boolean {
    if (depth > 20) return false;
    // A withheld intermediate parent blanks everything above it, as before.
    const key = getKey(metricId, fc);
    if (withheld.has(key)) { out.set(key, undefined); return false; }
    for (let i = 0; i < dims.length; i++) {
      // Added up by the server at this member (collapse): its own cell holds its leaves' sum.
      const added = collapsedAt.get(dims[i].id);
      if (added && added.code === fc[i]?.code && added.metrics.has(metricId)) continue;
      const children = dims[i].members.filter(m => m.parent_code === fc[i]?.code);
      if (children.length === 0) continue;
      let aggPeriod = i === timeDimIdx;
      for (const child of children) {
        const childFc = [...fc];
        childFc[i] = child;
        if (collectLeafSources(metricId, childFc, out, depth + 1)) aggPeriod = true;
      }
      return aggPeriod;
    }
    for (const [k, p] of leafSources(metricId, fc).sources) out.set(k, p);
    return false;
  }

  // The value of a sum/average/count metric over the leaves under `combos`,
  // reduced FLAT, as the server's totals and scoped reads reduce them:
  //   - null when any of those cells is withheld — never a partial result;
  //   - within one period, the recorded leaf values combine ONCE by agg_rule
  //     (combineFlat): an average two levels up is the mean of its leaves,
  //     not the mean of its children's means, and a count is the number of
  //     leaves with a value;
  //   - over an aggregate period (the leaves span more than one period of a
  //     time dimension), each leaf period is combined that way first and the
  //     periods are then reduced by the metric's time_summary — the
  //     scheduler's summarizeOverTime order; an average counts every period
  //     under the combos, one with no value as 0;
  //   - with no recorded value at all, sum and count are 0 and average has
  //     no value (undefined).
  // Pending (unsaved) edits are in g.cells, so they flow in like any value.
  function flatValue(metricId: string, combos: DimMember[][], aggRule: string): number | null | undefined {
    const sources = new Map<string, string | undefined>();
    let aggPeriod = false;
    for (const fc of combos) {
      if (collectLeafSources(metricId, fc, sources)) aggPeriod = true;
    }
    const perPeriod = new Map<string | undefined, number[]>();
    for (const [key, period] of sources) {
      if (withheld.has(key)) return null;
      const v = g.cells[key];
      if (v === undefined) continue;
      const vals = perPeriod.get(period);
      if (vals) vals.push(v); else perPeriod.set(period, [v]);
    }
    const periods = new Set(sources.values());
    periods.delete(undefined);
    if (!aggPeriod && periods.size <= 1) {
      const all = [...perPeriod.values()].flat();
      return combineFlat(all, aggRule);
    }
    const ordered = [...perPeriod.keys()].sort((a, b) => periodOrder(a) - periodOrder(b));
    const vals: number[] = [];
    for (const p of ordered) {
      const v = combineFlat(perPeriod.get(p) ?? [], aggRule);
      if (v !== undefined) vals.push(v);
    }
    const summary = fullMetric(metricId)?.time_summary ?? g.metrics.find(m => m.id === metricId)?.time_summary ?? "sum";
    if (summary === "none") return undefined;
    return vals.length ? combineTime(vals, summary, periods.size) : combineFlat([], aggRule);
  }

  // Is any member in this combo a parent (agg node)?
  function comboIsAgg(fc: DimMember[]): boolean {
    return dims.some((dim, i) => isAggNode(dim, fc[i]));
  }

  // Same return contract as resolveCell: null = withheld (blank, and blanks
  // any total built from it).
  function getVal(metricId: string, fc: DimMember[]): number | null | undefined {
    if (cellsLoading) return undefined;
    if (dims.length === 0) return withheld.has(metricId) ? null : g.totals[metricId];
    // Parent combos always aggregate from children — stored direct values are
    // stale and ignored; a calculated member is computed from its siblings.
    if (comboIsAgg(fc) || fc.some(m => !!m?.formula)) return resolveCell(metricId, fc);
    const key = getKey(metricId, fc);
    if (withheld.has(key)) return null;
    const direct = g.cells[key];
    if (direct !== undefined) return direct;
    // A rollup grid's leaf: the mirrored cells, reduced flat.
    if (!leafSources(metricId, fc).mirrored) return undefined;
    const aggRule = g.metrics.find(m => m.id === metricId)?.agg_rule ?? "sum";
    // A formula/rate metric is never recombined; a mirrored cell (a
    // broadcast from a parent dimension) is read as it is.
    return flatValue(metricId, [fc], aggRule === "formula" || aggRule === "rate" ? "sum" : aggRule);
  }

  function commitCell(metric: Metric, fc: DimMember[]) {
    const key = getKey(metric.id, fc);
    const raw = editing[key];
    if (raw === undefined) return;
    let value = isTextMetric(metric) || raw.trim() === "" ? null : parseCellNumber(raw);
    // 25 typed into a percentage of a model holding fractions is 0.25.
    const target = cellMetric(metric, fc);
    if (value !== null && target.format === "percentage" && target.percent_fraction) value = value / 100;
    if (!isTextMetric(metric) && raw.trim() !== "" && value === null) {
      setBadInput({ key, raw });
      return;
    }
    if (badInput?.key === key) setBadInput(null);
    setEditing(e => { const n = { ...e }; delete n[key]; return n; });
    const dim_codes: Record<string, string> = {};
    dims.forEach((d, i) => { dim_codes[d.id] = fc[i]?.code ?? ""; });
    if (isTextMetric(metric)) {
      // A note: written as typed; emptied, the cell is cleared.
      const text = raw.trim();
      if (text === (g.texts?.[key] ?? "")) return;
      setPendingText((p) => ({ ...p, [key]: text === "" ? null : text }));
      writeback.mutate({ cellKey: key, metric_id: metric.id, dim_codes, ...(text === "" ? { clear: true } : { text }) });
      return;
    }
    if (raw.trim() === "") {
      // Emptied: the cell goes back to blank (no value, not 0).
      if (g.cells[key] === undefined) return;
      setPending((p) => ({ ...p, [key]: null }));
      writeback.mutate({ cellKey: key, metric_id: metric.id, dim_codes, clear: true });
      return;
    }
    if (value !== null) {
      setPending((p) => ({ ...p, [key]: value }));
      writeback.mutate({ cellKey: key, metric_id: metric.id, dim_codes, value });
    }
  }

  // Move an item to a zone (removes from any previous zone first)
  function moveToZone(id: string, zone: "rows" | "cols" | "context") {
    setPivotRows(p => p.filter(x => x !== id));
    setPivotCols(p => p.filter(x => x !== id));
    setPivotContext(p => p.filter(x => x !== id));
    if (zone === "rows")    setPivotRows(p => [...p, id]);
    else if (zone === "cols") setPivotCols(p => [...p, id]);
    else setPivotContext(p => [...p, id]);
  }

  // DnD handlers
  function onDragStart(e: React.DragEvent, id: string) {
    e.dataTransfer.setData("text/plain", id);
    e.dataTransfer.effectAllowed = "move";
    setDraggedId(id);
  }
  function onDragEnd() { setDraggedId(null); setDragOverZone(null); }
  function onDragOver(e: React.DragEvent, zone: string) {
    e.preventDefault(); e.dataTransfer.dropEffect = "move"; setDragOverZone(zone);
  }
  function onDragLeave() { setDragOverZone(null); }
  function onDrop(e: React.DragEvent, zone: "rows" | "cols" | "context") {
    e.preventDefault();
    const id = e.dataTransfer.getData("text/plain");
    if (id) moveToZone(id, zone);
    setDraggedId(null); setDragOverZone(null);
  }

  // Render one pivot zone (rows / cols / context)
  function renderZone(zone: "rows" | "cols" | "context", label: string, ids: string[]) {
    const isOver = dragOverZone === zone && draggedId !== null;
    return (
      <div style={{ marginBottom: 12 }}>
        <div className="mvx-prop-section">{label}</div>
        <div
          onDragOver={e => onDragOver(e, zone)}
          onDragLeave={onDragLeave}
          onDrop={e => onDrop(e, zone)}
          className={["mvx-pivot-zone", isOver ? "mvx-pivot-zone--over" : ""].filter(Boolean).join(" ")}
        >
          {ids.map(id => {
            const isMetrics = id === METRICS_ID;
            const dim = dims.find(d => d.id === id);
            const name = isMetrics ? "Metrics" : (dim ? dimLabel(dim) : id);
            return (
              <div
                key={id}
                draggable
                onDragStart={e => onDragStart(e, id)}
                onDragEnd={onDragEnd}
                className={["mvx-pivot-chip", draggedId === id ? "mvx-pivot-chip--dragging" : ""].filter(Boolean).join(" ")}
              >
                <GripVertical size={12} aria-hidden="true" style={{ color: "var(--color-text-subtle)", flexShrink: 0 }} />
                <span className="mvx-admin-mono" style={{
                  minWidth: 14, fontWeight: 600,
                  color: isMetrics ? "var(--color-brand-600)" : "var(--color-text-subtle)",
                }}>
                  {isMetrics ? "fx" : "≡"}
                </span>
                <span style={{ flex: 1, fontSize: 12, fontWeight: 500 }}>{name}</span>
                {zone === "context" && dim && (
                  // stopPropagation on click/mousedown: the trigger sits inside a
                  // draggable chip, and a custom <button> (unlike a native
                  // <select>) doesn't get the browser's own exemption from
                  // initiating an ancestor's HTML5 drag on mousedown.
                  <span onClick={e => e.stopPropagation()}>
                    <HierarchicalMemberSelect
                      ariaLabel={`${name} context`}
                      members={selectorMembers(id)}
                      value={filterSel[id] ?? defaultLeafCode(dim) ?? ""}
                      onChange={code => setFilterValue(id, code)}
                      onMouseDown={e => e.stopPropagation()}
                      multiple={multiSelect}
                      values={multiOf(id) ?? [filterSel[id] ?? defaultLeafCode(dim) ?? ""]}
                      onChangeMany={codes => chooseMany(id, codes)}
                    />
                  </span>
                )}
                {zone === "context" && isMetrics && (
                  <Select
                    value={ctxMetricId}
                    onChange={e => { e.stopPropagation(); setContextMetric(e.target.value); }}
                    onClick={e => e.stopPropagation()}
                    aria-label="Metric context"
                  >
                    {visibleMetrics.map(m => <option key={m.id} value={m.id}>{m.label}</option>)}
                  </Select>
                )}
              </div>
            );
          })}
          {ids.length === 0 && (
            <div className="mvx-pivot-zone__empty">drop here</div>
          )}
        </div>
      </div>
    );
  }

  // Grid helpers
  const hasColDims = colDims.length > 0;
  const hasRowDims = rowDims.length > 0;
  const numMetrics = gridMetrics.length;
  // With the metric in a context selector the header row under the columns
  // has nothing to name; it shows only when it also holds the corner label.
  const metricHeaderRow = !metricsInContext || (!hasColDims && !hasColHierarchy);
  // Metrics placed before every column dimension (Columns: Metrics, Month)
  // head the columns, each spanning its months; placed after them (or
  // nowhere), they sit under each column. Their place in Columns was ignored,
  // so moving Metrics first changed nothing (2026-11-05).
  const metricsOuter = !metricsInRows && !metricsInContext && hasColDims && pivotCols.indexOf(METRICS_ID) === 0;
  // The value columns in order: a column combination and a metric each, and
  // whether a stronger line separates it from the one before.
  const colSlots: { cc: DimMember[]; m: Metric; edge: boolean }[] = metricsOuter
    ? gridMetrics.flatMap((m, mi) => effectiveColCombos.map((cc, ci) => ({ cc, m, edge: mi > 0 && ci === 0 })))
    : effectiveColCombos.flatMap((cc, ci) => gridMetrics.map((m, mi) => ({ cc, m, edge: hasColDims && ci > 0 && mi === 0 })));
  // ── Row order (widget_props.row_sort) ──────────────────────────────────────
  // The rows in the order of one metric's figure in each row: in the metric's
  // column, or its last one when a dimension runs across the columns too (a
  // year's total after its months). Rows under a parent sort among
  // themselves, the parent above them; rows with no figure (blank, withheld,
  // not loaded yet) go last either way; equal figures keep the members' order.
  // Not with the metrics down the rows: they are the rows.
  const sortMetric = rowSort?.metric_id && !metricsInRows ? g.metrics.find(m => m.id === rowSort.metric_id) : undefined;
  const sortCol = effectiveColCombos[effectiveColCombos.length - 1] ?? [];
  function sortFigure(rc: DimMember[]): number | string | undefined {
    if (!sortMetric || cellsLoading) return undefined;
    const fc = fullCombo(rc, sortCol);
    if (isTextMetric(sortMetric)) {
      const t = g.texts?.[getKey(sortMetric.id, fc)];
      return t && t.trim() !== "" ? t : undefined;
    }
    const v = sortMetric.is_input ? getVal(sortMetric.id, fc) : resolveCell(sortMetric.id, fc);
    if (typeof v !== "number") return undefined;
    if (sortMetric.format === "picklist") return sortMetric.picklist_options?.find(o => o.key === v)?.label ?? undefined;
    return v;
  }
  function inFigureOrder<T>(items: T[], combo: (t: T) => DimMember[]): T[] {
    if (!sortMetric) return items;
    const desc = !!rowSort?.desc;
    return items.map((t, i) => ({ t, i, v: sortFigure(combo(t)) }))
      .sort((a, b) => {
        if (a.v === undefined || b.v === undefined) return (a.v === undefined ? 1 : 0) - (b.v === undefined ? 1 : 0) || a.i - b.i;
        const d = typeof a.v === "number" && typeof b.v === "number" ? a.v - b.v
          : String(a.v).localeCompare(String(b.v), undefined, { numeric: true, sensitivity: "base" });
        return (desc ? -d : d) || a.i - b.i;
      })
      .map(x => x.t);
  }
  const sortTree = (nodes: MemberTreeNode[]): MemberTreeNode[] =>
    inFigureOrder(nodes, n => [n.member]).map(n => ({ ...n, children: sortTree(n.children) }));
  const shownRowEntries = sortMetric && hasRowHierarchy && rowTree
    ? flattenTree(sortTree(rowTree), findQuery ? () => false : rowCollapsed)
    : flatRowEntries;
  const shownRowCombos = inFigureOrder(rowCombos, rc => rc);
  // One metric to choose is no choice: its name shows as text instead.
  const metricChoice = metricsInContext && visibleMetrics.length > 1;
  // Nothing for the toolbar row but the ··· menu: no row, the menu moves to
  // the legend line under the grid.
  const ownedCtxDims = ctxDims.filter(dim => ownsSelector(dim.id));
  const toolbarRow = !!title || ownedCtxDims.length > 0 || metricsInContext || !hideSearch || !!gridScale.unit;

  // The Total row of one column. Same return contract as resolveCell:
  // null = withheld, undefined = no value ("—").
  //   - Never a partial sum: null when any row's value is withheld, and
  //     null when this total IS the grid's grand total (no column or
  //     context dimension pins a member) and the server withheld it.
  //   - agg_rule formula / rate is never a sum of the rows (a sum of
  //     ratios): it is the server's value with every row dimension at its
  //     root — resolveCell's formula/rate branch — or "—" when the server
  //     has none there.
  function colTotal(metricId: string, cc: DimMember[]): number | null | undefined {
    if (cellsLoading) return undefined;
    // The column stands for the whole grid only where it is the ONE root of
    // each column dimension: with FY 2026 and FY 2027 both roots, each
    // column took the grid's one total (both years), and a ratio's Total
    // read the same, neither year's, under each (2026-11-08).
    const spansGrid = (ctxDims.length === 0 || totalsAtContext) &&
      colDims.every((dim, i) => cc[i] !== undefined && isAggNode(dim, cc[i]) && !cc[i].parent_code &&
        dim.members.every(m => m.parent_code || m.code === cc[i].code));
    if (spansGrid && withheld.has(metricId)) return null;
    const metric = g.metrics.find(m => m.id === metricId);
    const aggRule = metric?.agg_rule ?? "sum";
    // agg_rule none has no total across a non-time row dimension.
    if (aggRule === "none" && rowDims.some(dim => dim.dimension_type !== "time")) return undefined;
    // A pure-ratio average totalled across a non-time dimension is its
    // formula at the aggregate too (see resolveCell).
    const evaluatedAvg = aggRule === "average" && !!metric?.aggregate_evaluated &&
      rowDims.some(dim => dim.dimension_type !== "time");
    if (aggRule === "formula" || aggRule === "rate" || evaluatedAvg) {
      const roots = rowDims.map(dim => dim.members.filter(m => !m.parent_code));
      if (roots.every((r, i) => r.length === 1 && isAggNode(rowDims[i], r[0]))) {
        return resolveCell(metricId, fullCombo(roots.map(r => r[0]), cc));
      }
      // Flat (or multi-rooted) row dimensions have no member standing for
      // all rows; only the grand total itself is known.
      return spansGrid ? g.totals[metricId] : undefined;
    }
    // sum / average / count: the rows' leaves reduced FLAT, once (flatValue)
    // — the same number the server's totals give: an average is the mean of
    // every leaf with a value, not the mean of the rows, and a leaf reached
    // from two rows (a parent row beside its own children in a multi-
    // dimension row zone) counts once. A row dimension totalling as one
    // member reads only that member's rows; one with no total has none
    // (migration 174).
    const atRule = rowRuleMembers(metricId);
    if (atRule === undefined) return undefined;
    const combos = rowCombos.filter(rc => atRule.every(([j, code]) => rc[j]?.code === code)).map(rc => fullCombo(rc, cc));
    if (combos.some(fc => withheld.has(getKey(metricId, fc)))) return null;
    return flatValue(metricId, combos, aggRule);
  }

  // Whether colTotal gives a metric a total over the rows: text has none,
  // agg none none across a non-time dimension, and a ratio (formula, rate,
  // an evaluated average) only where one member stands for all rows.
  // The member each row dimension's total rule reads (row dimension index,
  // code) for a metric; undefined when a row dimension has no total.
  function rowRuleMembers(metricId: string): [number, string][] | undefined {
    const out: [number, string][] = [];
    for (let j = 0; j < rowDims.length; j++) {
      const rule = memberTotalRule(rowDims[j], metricId);
      if (rule === "sum") continue;
      if (rule === "none") return undefined;
      const leaves = rowDims[j].members.filter(x => !x.formula && !isAggNode(rowDims[j], x));
      if (leaves.length === 0) return undefined;
      out.push([j, (rule === "first" ? leaves[0] : leaves[leaves.length - 1]).code]);
    }
    return out;
  }

  function metricHasRowTotal(m: Metric): boolean {
    if (isTextMetric(m) || m.format === "date") return false;
    if (rowRuleMembers(m.id) === undefined) return false;
    const aggRule = m.agg_rule ?? "sum";
    const acrossNonTime = rowDims.some(dim => dim.dimension_type !== "time");
    if (aggRule === "none") return !acrossNonTime;
    if (aggRule === "formula" || aggRule === "rate" || (aggRule === "average" && !!m.aggregate_evaluated && acrossNonTime)) {
      const roots = rowDims.map(dim => dim.members.filter(x => !x.parent_code));
      if (roots.every((r, i) => r.length === 1 && isAggNode(rowDims[i], r[0]))) return true;
      // Flat rows: the read's total under the selection (totalsAtContext),
      // where a column stands for the whole grid (colTotal's spansGrid).
      return (ctxDims.length === 0 || totalsAtContext) &&
        colDims.every(dim => dim.members.filter(x => !x.parent_code).length === 1);
    }
    return true;
  }

  // Rows for "metrics in rows" mode: dim combos as group headers, metrics as sub-rows
  type RowEntry = { kind: "group"; rc: DimMember[] } | { kind: "metric"; metric: Metric; rc: DimMember[] };
  const metricRowEntries: RowEntry[] = metricsInRows
    ? (rowDims.length === 0
        ? visibleMetrics.map(m => ({ kind: "metric" as const, metric: m, rc: [] }))
        : rowCombos.flatMap(rc => [
            { kind: "group" as const, rc },
            ...visibleMetrics.map(m => ({ kind: "metric" as const, metric: m, rc })),
          ]))
    : [];

  // A business-maintained row dimension: business users add, rename and
  // remove its rows here (the server holds each change to their access).
  const maintainedRowDim = rowDims.length === 1 && rowDims[0].business_maintained && !g.rollup_source_grid_id ? rowDims[0] : null;

  // ── Highlight rules ───────────────────────────────────────────────────────
  // A metric's rules tint its cells (the first rule that holds). A metric a
  // rule names is read at the same cell when it is on this grid, else its
  // total (a threshold setting); a pick-list reads as its member's code, a
  // text metric as its note.
  const metricByName = new Map<string, Metric>();
  for (const x of [...(g.all_metrics ?? []), ...g.metrics]) metricByName.set(x.name.toLowerCase(), x);
  const onGrid = new Set(g.metrics.map(x => x.id));
  function probeAt(m: Metric, num: number | null | undefined, key?: string): Probe {
    if (isTextMetric(m)) return { num: undefined, text: key ? g.texts?.[key] : undefined };
    if (m.format === "picklist") return { num, text: num ? m.picklist_options?.find(o => o.key === num)?.code : undefined };
    return { num };
  }
  function cellTone(m: Metric, fc: DimMember[], num: number | null | undefined, atTotal?: (id: string) => number | null | undefined): HighlightTone | null {
    if (!m.highlight_rules?.length) return null;
    const read = (name: string): Probe => {
      const other = metricByName.get(name.toLowerCase());
      if (!other) return { num: undefined };
      if (!onGrid.has(other.id)) return probeAt(other, withheld.has(other.id) ? null : g.totals[other.id]);
      if (atTotal) return probeAt(other, atTotal(other.id));
      return probeAt(other, getVal(other.id, fc), getKey(other.id, fc));
    };
    // A rule with members holds only at their cells: the cell's member of
    // the rule's dimension (by name), or of any of the grid's dimensions.
    const at = (r: HighlightRule) => {
      if (!r.members?.length) return true;
      return dims.some((d, i) => {
        if (r.dimension && d.name.toLowerCase() !== r.dimension.toLowerCase()) return false;
        const code = fc[i]?.code;
        return code !== undefined && r.members!.includes(code);
      });
    };
    return ruleTone(m.highlight_rules.filter(at), probeAt(m, num, atTotal ? undefined : getKey(m.id, fc)), read);
  }
  const toneClass = (t: HighlightTone | null) => (t ? `mvx-cell--tone-${t}` : "");

  // Closed rules (metric.closed_when): a cell where one holds takes no input.
  // The server refuses such a write too (writeguard.ClosedReason).
  function cellClosed(m: Metric, fc: DimMember[]): boolean {
    if (!m.closed_when?.length) return false;
    return m.closed_when.some(r => {
      const other = metricByName.get(r.metric.toLowerCase());
      if (!other) return false;
      const v = Number((onGrid.has(other.id) ? getVal(other.id, fc) : g.totals[other.id]) ?? 0);
      switch (r.op) {
        case "=": return v === r.value;
        case "<>": return v !== r.value;
        case ">": return v > r.value;
        case ">=": return v >= r.value;
        case "<": return v < r.value;
        case "<=": return v <= r.value;
      }
      return false;
    });
  }

  // Workflow locks: the reason a cell's write would be refused, or "". The
  // grid drew such cells editable, and a business user learned a region was
  // locked only when the save failed (2026-10-25).
  function cellLock(m: Metric, fc: DimMember[]): string {
    for (const lock of g.workflow_locks ?? []) {
      if (!lock.metric_ids.includes(m.id)) continue;
      let present = false;
      let inside = true;
      for (const field of lock.fields) {
        let fieldPresent = false;
        let fieldMatch = false;
        for (const [dimId, codes] of Object.entries(field)) {
          const i = dims.findIndex(d => d.id === dimId);
          if (i < 0) continue;
          fieldPresent = true;
          if (codes.includes(fc[i]?.code ?? "")) fieldMatch = true;
        }
        if (!fieldPresent) continue;
        present = true;
        if (!fieldMatch) { inside = false; break; }
      }
      if (present && inside) return lock.reason;
    }
    return "";
  }

  // ── Shared cell renderers ─────────────────────────────────────────────────
  function loadingCell(m: Metric, borderLeft?: string) {
    return (
      <td className="mvx-cell--loading" aria-busy="true" title="Loading"
        style={{ ...td, whiteSpace: "nowrap", textAlign: isTextMetric(m) ? "left" : "right", borderLeft }}>…</td>
    );
  }

  function inputCell(m: Metric, fc: DimMember[], borderLeft?: string) {
    if (cellsLoading) return loadingCell(m, borderLeft);
    const isParent = comboIsAgg(fc);
    const key = getKey(m.id, fc);
    const val = getVal(m.id, fc);

    // Read-only when: parent agg node, backend flagged metric/any dim member
    // as readonly, or this grid mirrors another grid's metrics via
    // cross-dimension rollup (rollup_source_grid_id) — a rolled-up total
    // (e.g. a cost center's summed salary) isn't a real fact cell, so
    // there's nothing meaningful to write back.
    const closed = cellClosed(m, fc);
    const lockReason = isParent ? "" : cellLock(m, fc);
    // A metric a table of records posts into: its records change it, not
    // typing (a value typed over a posting was added to it).
    const postedFrom = g.posted_from?.[m.id] ?? "";
    const isReadOnly = isParent || closed || !!lockReason || !!postedFrom || !!m.readonly || fc.some(member => member.readonly || !!member.formula) || !!g.rollup_source_grid_id;

    const isText = isTextMetric(m);
    const note = isText ? (g.texts?.[key] ?? "") : "";
    const tone = toneClass(cellTone(m, fc, val));
    // What a copy or paste needs of an editable cell (cellClipboard.ts).
    // A percentage held as a fraction copies and pastes as shown (25, not 0.25).
    const pctFraction = cellMetric(m, fc).format === "percentage" && !!cellMetric(m, fc).percent_fraction;
    const pasteAttrs = (kind: "number" | "text" | "date" | "picklist", raw: string) => ({
      "data-cell": key, "data-kind": kind, "data-metric": m.id, "data-raw": raw, "data-pct": pctFraction ? "1" : undefined,
      "data-codes": JSON.stringify(Object.fromEntries(dims.map((d, i) => [d.id, fc[i]?.code ?? ""]))),
    });
    if (isReadOnly) {
      return (
        <td
          className={[isParent ? "mvx-cell--agg" : "mvx-cell--readonly", val == null && !note ? "mvx-cell--empty" : "", tone].filter(Boolean).join(" ")}
          style={{ ...td, whiteSpace: "nowrap", textAlign: isText ? "left" : "right", borderLeft, ...(isText ? textCellStyle : {}) }}
          onContextMenu={isParent ? undefined : (e) => openHistory(e, m, fc)}
          title={val === null ? WITHHELD_TITLE : isParent ? undefined : lockReason ? `${lockReason}. Right-click for history` : closed ? "Closed: this cell takes no input. Right-click for history" : postedFrom ? `From the records of ${postedFrom}: change them there. Right-click for history` : m.readonly || fc.some(member => member.readonly) ? `Read-only for you (an access rule).${note ? `\n\n${note}` : ""} Right-click for history` : (note ? `${note}\n\nRight-click for history` : "Right-click for history")}
        >
          {isText ? (isParent ? "" : note || (val ? fmtMetric(m, val) : "—"))
            : val === null ? <><WithheldLock /><Txt>{fmtCell(cellMetric(m, fc), fc, val, gridScale, dateFormat)}</Txt></>
            : fmtCell(cellMetric(m, fc), fc, val, gridScale, dateFormat)}
        </td>
      );
    }

    if (isText) {
      // A note (a comment, an owner): typed as text; emptied, it clears.
      // The box fills its column, wraps and grows with its text (owner,
      // 2026-11-20: a fixed 200px box cut a scenario's description); Enter
      // still saves.
      const isActive = editing[key] !== undefined;
      return (
        <td className={tone || undefined} style={{ ...td, textAlign: "left", paddingTop: 4, paddingRight: 5, paddingBottom: 4, paddingLeft: 5, borderLeft, minWidth: 200, maxWidth: 420 }} onContextMenu={(e) => openHistory(e, m, fc)} title={note ? `${note}\n\nRight-click for history` : "Right-click for history"}>
          {/* The whole note shows: the box grows with it (owner, 2026-11-21:
              text is never cut). Enter saves, as in the other cells. */}
          <GrowingText
            value={isActive ? editing[key] : note} placeholder="—"
            aria-label={`${m.label ?? m.name} — note`}
            {...pasteAttrs("text", note)}
            className={["mvx-cell-input", "mvx-cell-input--text", isActive ? "mvx-cell-input--active" : ""].filter(Boolean).join(" ")}
            onChange={e => setEditing(p => ({ ...p, [key]: e.target.value }))}
            onBlur={() => commitCell(m, fc)}
            onKeyDown={e => { if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); commitCell(m, fc); } }}
          />
        </td>
      );
    }

    if (m.format === "date") {
      // A date: picked or typed (in the model's date format), stored as its
      // serial (what DATE() gives); emptied, the cell clears. What is typed
      // stays the field's own until it is left or Enter pressed: written on
      // every change, typing a year wrote years 2, 20 and 202 on the way to
      // 2027 and each came back into the half-typed field (it read 1607).
      const stored = val != null && val !== 0 ? serialToISO(val) : "";
      const writeDate = (iso: string) => {
        const dim_codes: Record<string, string> = {};
        dims.forEach((d, i) => { dim_codes[d.id] = fc[i]?.code ?? ""; });
        if (iso === "") {
          setPending((p) => ({ ...p, [key]: null }));
          writeback.mutate({ cellKey: key, metric_id: m.id, dim_codes, clear: true });
          return;
        }
        setPending((p) => ({ ...p, [key]: isoToSerial(iso) }));
        writeback.mutate({ cellKey: key, metric_id: m.id, dim_codes, text: iso });
      };
      return (
        <td className={tone || undefined} style={{ ...td, whiteSpace: "nowrap", textAlign: "right", paddingTop: 4, paddingRight: colMin < 90 ? 3 : 5, paddingBottom: 4, paddingLeft: colMin < 90 ? 3 : 5, borderLeft }} onContextMenu={(e) => openHistory(e, m, fc)} title="Right-click for history">
          <DateInput value={stored} format={dateFormat} className="mvx-cell-input" ariaLabel={`${m.label ?? m.name} — date`}
            {...pasteAttrs("date", stored)} onCommit={writeDate} />
        </td>
      );
    }

    if (m.format === "picklist") {
      // A pick-list cell holds one member of its dimension: chosen from a
      // list, written at once (the key; "—" clears it).
      const current = val != null && val !== 0 ? String(val) : "";
      return (
        <td className={tone || undefined} style={{ ...td, whiteSpace: "nowrap", textAlign: "right", paddingTop: 4, paddingRight: colMin < 90 ? 3 : 5, paddingBottom: 4, paddingLeft: colMin < 90 ? 3 : 5, borderLeft }} onContextMenu={(e) => openHistory(e, m, fc)} title="Right-click for history">
          <select
            className="mvx-cell-input mvx-cell-select"
            aria-label={`${m.label ?? m.name} — choose a member`}
            {...pasteAttrs("picklist", (m.picklist_options ?? []).find(o => String(o.key) === current)?.label ?? "")}
            value={current}
            onChange={e => {
              const dim_codes: Record<string, string> = {};
              dims.forEach((d, i) => { dim_codes[d.id] = fc[i]?.code ?? ""; });
              if (e.target.value === "") {
                setPending((p) => ({ ...p, [key]: null }));
                writeback.mutate({ cellKey: key, metric_id: m.id, dim_codes, clear: true });
                return;
              }
              const value = Number(e.target.value);
              setPending((p) => ({ ...p, [key]: value }));
              writeback.mutate({ cellKey: key, metric_id: m.id, dim_codes, value });
            }}
          >
            <option value="">—</option>
            {(m.picklist_options ?? []).filter(o => !o.parent || m.picklist_allow_parents || String(o.key) === current)
              .map(o => <option key={o.code} value={String(o.key)}>{o.label}</option>)}
            {current !== "" && !(m.picklist_options ?? []).some(o => String(o.key) === current) && (
              <option value={current}>(a member no longer there)</option>
            )}
          </select>
        </td>
      );
    }

    const isActive = editing[key] !== undefined;
    const dispVal = editing[key] !== undefined
      ? editing[key]
      : (val != null ? fmtMetric(cellMetric(m, fc), val, gridScale) : "");
    return (
      <td className={tone || undefined} style={{ ...td, whiteSpace: "nowrap", textAlign: "right", paddingTop: 4, paddingRight: colMin < 90 ? 3 : 5, paddingBottom: 4, paddingLeft: colMin < 90 ? 3 : 5, borderLeft }} onContextMenu={(e) => openHistory(e, m, fc)} title="Right-click for history">
        <input
          value={dispVal} placeholder="—"
          className={["mvx-cell-input", isActive ? "mvx-cell-input--active" : ""].filter(Boolean).join(" ")}
          // As wide as its value (€44,000.00 or every digit while typing),
          // never narrower than the usual box: the column grows with it. In
          // a wide matrix (colMin's narrow column) the box is narrower too:
          // 78 px held each of 11 columns at 89 px (O051).
          style={{ width: `max(${colMin < 90 ? 64 : 78}px, calc(${dispVal.length}ch + 14px))` }}
          aria-invalid={badInput?.key === key || undefined}
          {...pasteAttrs("number", val != null ? String(pctFraction ? val * 100 : val) : "")}
          onChange={e => setEditing(p => ({ ...p, [key]: e.target.value }))}
          // A scaled grid shows 1,061.6 (thousands); typing starts from
          // every digit of the value, never from the scaled figure. The whole
          // value is selected, so what is typed or pasted replaces it ("€0"
          // and a pasted "€10,000.00" made "€0€10,000.00.00").
          onFocus={(e) => {
            const input = e.currentTarget;
            if (gridScale.div !== 1 && scales(m.format) && editing[key] === undefined && val != null) setEditing(p => ({ ...p, [key]: fmtMetric(m, val) }));
            requestAnimationFrame(() => { if (document.activeElement === input) input.select(); });
          }}
          onBlur={() => commitCell(m, fc)}
          onKeyDown={e => e.key === "Enter" && commitCell(m, fc)}
        />
      </td>
    );
  }

  function openHistory(e: React.MouseEvent, m: Metric, fc: DimMember[]) {
    e.preventDefault();
    const dim_codes: Record<string, string> = {};
    dims.forEach((d, i) => { dim_codes[d.id] = fc[i]?.code ?? ""; });
    setHistoryCell({
      model_id: ctx.model_id, revision_id: ctx.revision_id, metric_id: m.id, metric_label: m.label ?? m.name,
      dim_codes, member_labels: fc.map(x => x.label ?? x.code),
    });
  }

  function calcCell(m: Metric, fc: DimMember[], borderLeft?: string) {
    if (cellsLoading) return loadingCell(m, borderLeft);
    const isParent = comboIsAgg(fc);
    if (m.format === "text") {
      // A calculated text (an action key, a status): the text its formula
      // gave at this cell, totals included when its agg_rule is formula.
      const text = g.texts?.[getKey(m.id, fc)] ?? "";
      return (
        <td
          className={["mvx-cell--calc", isParent ? "mvx-cell--agg" : "", text ? "" : "mvx-cell--empty", recalcPending ? "mvx-cell--pending" : "", toneClass(cellTone(m, fc, undefined))].filter(Boolean).join(" ")}
          title={recalcPending ? "Recalculating — this value is about to change" : (text || undefined)}
          style={{ ...td, textAlign: "left", borderLeft, ...textCellStyle }}
        >
          {text || "—"}
        </td>
      );
    }
    const v = resolveCell(m.id, fc);
    return (
      <td
        className={["mvx-cell--calc", isParent ? "mvx-cell--agg" : "", recalcPending ? "mvx-cell--pending" : "", toneClass(cellTone(m, fc, v))].filter(Boolean).join(" ")}
        title={recalcPending ? "Recalculating — this value is about to change" : v === null ? WITHHELD_TITLE : undefined}
        style={{ ...td, whiteSpace: "nowrap", textAlign: "right", borderLeft }}
      >
        {v === null ? <><WithheldLock /><Txt>{fmtCell(cellMetric(m, fc), fc, v, gridScale, dateFormat)}</Txt></> : fmtCell(cellMetric(m, fc), fc, v, gridScale, dateFormat)}
      </td>
    );
  }

  return (
    // minHeight 0: in a dashboard box that is at most as tall as designed
    // (DashboardWidgets.tsx), the grid shrinks into it and its table area
    // scrolls.
    <div style={{ display: "flex", gap: 16, height: "100%", minHeight: 0 }}>
      <CellHistoryDrawer cell={historyCell} onClose={() => setHistoryCell(null)} />

      {/* ── Main content ─────────────────────────────────────────────────────── */}
      {/* Selector placement (widget_props.selectors_position): the toolbar
          with the title/context selectors sits along the top edge by
          default, or the bottom, or as a column on the left/right. */}
      <div style={{ flex: 1, minWidth: 0, minHeight: 0, display: "flex", flexDirection: selPos === "left" ? "row" : selPos === "right" ? "row-reverse" : "column", gap: selVertical ? 12 : 0 }}>

        <div style={{ order: selPos === "bottom" ? 2 : 0, flexShrink: 0, ...(selVertical ? { maxWidth: 260, display: "flex", flexDirection: "column" } : {}) }}>
        {/* One row: widget title (when hosted in a dashboard widget),
            context selectors, and the ··· actions — the title used to sit
            in its own header row with the menu on the next, stacking two
            mostly-empty bars (reported live). */}
        {toolbarRow && <Toolbar className="mvx-toolbar--tight">
          <ToolbarGroup>
            {title && <span style={{ fontWeight: 600, fontSize: "var(--font-size-body)", marginRight: 6 }}>{title}</span>}
            {gridScale.unit && <span className="mvx-admin-muted" style={{ fontSize: 12, marginRight: 6 }} title="Amounts are divided by this unit; a typed value keeps every digit">in {gridScale.unit}</span>}
            {ownedCtxDims.map(dim => (
              <div key={dim.id} style={{ display: "flex", alignItems: "center", gap: 5 }}>
                <span className="mvx-admin-muted" style={{ fontWeight: 500 }}>{dimLabel(dim)}:</span>
                <HierarchicalMemberSelect
                  ariaLabel={`${dimLabel(dim)} context`}
                  members={selectorMembers(dim.id)}
                  value={filterSel[dim.id] ?? defaultLeafCode(dim) ?? ""}
                  onChange={code => setFilterValue(dim.id, code)}
                  multiple={multiSelect}
                  values={multiOf(dim.id) ?? [filterSel[dim.id] ?? defaultLeafCode(dim) ?? ""]}
                  onChangeMany={codes => chooseMany(dim.id, codes)}
                />
              </div>
            ))}
            {/* The one metric, named once — unless the title already names it. */}
            {metricsInContext && !metricChoice && gridMetrics[0] && !(title ?? "").toLowerCase().includes((gridMetrics[0].label || gridMetrics[0].name).toLowerCase()) && (
              <span style={{ fontSize: 12, color: "var(--color-brand-600)", fontWeight: 500 }}>{gridMetrics[0].label}</span>
            )}
            {metricChoice && (
              <div style={{ display: "flex", alignItems: "center", gap: 5 }}>
                <span style={{ fontSize: 12, color: "var(--color-brand-600)", fontWeight: 500 }}>Metric:</span>
                <Select
                  value={ctxMetricId}
                  onChange={e => setContextMetric(e.target.value)}
                  aria-label="Metric context"
                >
                  {visibleMetrics.map(m => <option key={m.id} value={m.id}>{m.label}</option>)}
                </Select>
              </div>
            )}
          </ToolbarGroup>
          <ToolbarGroup align="end">
            {!hideSearch && <SearchInput value={find} onChange={e => setFind(e.target.value)} placeholder="Find a row or column…"
              width={190} aria-label="Find in this grid" />}
            {findMisses && <span className="mvx-admin-muted" style={{ fontSize: 12 }}>No match</span>}
            <GridActionsMenu
              canExport={!!gridDefId}
              canExportForImport={gridMetrics.some(m => m.is_input)}
              exporting={exportGrid.isPending}
              onExport={(mode) => exportGrid.mutate(mode)}
              pivotActive={showPivot}
              onTogglePivot={() => setShowPivot(p => !p)}
            />
          </ToolbarGroup>
        </Toolbar>}
        </div>

        <div style={{ flex: 1, minWidth: 0, minHeight: 0, display: "flex", flexDirection: "column" }}>
        {/* ── Grid table ── */}
        <div ref={scrollRef} aria-busy={cellsLoading || undefined} style={{ overflow: "auto", flex: "0 1 auto", minHeight: 0 }}
          onMouseDownCapture={onGridMouseDown} onCopy={onGridCopy} onPaste={onGridPaste}
          onKeyDown={e => { if (e.key === "Escape") setSel(null); }}>

          {metricsInRows ? (
            /* Metrics in ROWS */
            <table className="mvx-grid-frozen" style={{ borderCollapse: "collapse", fontSize: 13, width: "100%" }}>
              <thead>
                {hasColHierarchy && colHeaderLevels ? (
                  colHeaderLevels.map((level, li) => (
                    <tr key={li} style={{ background: "var(--color-grid-col-header-bg)", borderBottom: li === colHeaderLevels.length - 1 ? "2px solid var(--color-border)" : "1px solid var(--color-grid-col-header-border)" }}>
                      {li === 0 && (
                        <th style={{ ...th, ...labelCol(180) }} rowSpan={colHeaderLevels.length}>
                          {rowDims.length > 0 ? rowDims.map(dimLabel).join(" / ") + " / Metric" : "Metric"}
                        </th>
                      )}
                      {level.map((cell, ci) => (
                        <th key={`${cell.member.code}-${cell.isTotal ? "total" : "self"}-${ci}`}
                          {...(cell.isTotal ? {} : pickProps(colDims[0]?.id, colDims[0]?.name, cell.member.code, cell.member.label))}
                          colSpan={cell.colSpan} rowSpan={cell.rowSpan}
                          // Labels wrap at their spaces when the columns
                          // would overflow the widget, never inside a word;
                          // with room they keep one line (O051).
                          style={{ ...th, ...wideHeaderPad, whiteSpace: "normal", overflowWrap: "normal", textAlign: "center", minWidth: colMin * cell.colSpan,
                            borderLeft: "1px solid var(--color-grid-col-header-border)",
                            color: cell.isTotal ? "var(--color-text-quiet)" : (cell.colSpan > 1 ? "var(--color-grid-col-header-text)" : "var(--color-text-strong)"),
                            fontWeight: cell.isTotal ? 700 : (cell.colSpan > 1 ? 600 : 500),
                            fontStyle: cell.isTotal ? "italic" : undefined,
                            background: cell.colSpan > 1 ? "var(--color-grid-col-header-bg)" : "var(--color-grid-col-header-bg-soft)",
                            fontSize: cell.colSpan > 1 ? 12 : 11 }}>
                          {cell.isTotal ? "Total" : cell.member.label}
                        </th>
                      ))}
                    </tr>
                  ))
                ) : (
                  <tr style={{ background: colDims.length > 0 ? "var(--color-grid-col-header-bg)" : "var(--color-surface-faint)", borderBottom: "2px solid var(--color-border)" }}>
                    <th style={{ ...th, ...labelCol(180) }}>
                      {rowDims.length > 0 ? rowDims.map(dimLabel).join(" / ") + " / Metric" : "Metric"}
                    </th>
                    {colDims.length > 0
                      ? colCombos.map(cc => (
                          <th key={comboKey(cc)} {...pickComboProps(cc, colDims)} style={{ ...th, textAlign: "right", minWidth: colMin, borderLeft: "1px solid var(--color-grid-col-header-border-soft)", color: "var(--color-grid-col-header-text)" }}>
                            <span style={{ display: "inline-block", maxWidth: 120, whiteSpace: "normal", overflowWrap: "break-word" }}>{cc.map(m => m.label).join(" / ")}</span>
                          </th>
                        ))
                      : <th style={{ ...th, textAlign: "right", minWidth: 90 }}>{ctxHeader}</th>
                    }
                  </tr>
                )}
              </thead>
              <tbody>
                {metricRowEntries.map((entry, ei) => {
                  if (entry.kind === "group") {
                    const numDataCols = hasColHierarchy ? effectiveColCombos.length : (colDims.length > 0 ? colCombos.length : 1);
                    return (
                      <tr key={`grp-${comboKey(entry.rc)}`}
                        style={{ background: "var(--color-surface-muted)", borderTop: ei > 0 ? "2px solid var(--color-border)" : undefined }}>
                        <td colSpan={numDataCols + 1}
                          style={{ ...td, fontWeight: 700, color: "var(--color-text-strong)", paddingLeft: 10 }}>
                          {entry.rc.map(m => m.label).join(" / ")}
                        </td>
                      </tr>
                    );
                  }
                  const { metric: m, rc } = entry;
                  const cols = hasColHierarchy ? effectiveColCombos : (colDims.length > 0 ? colCombos : [[]]);
                  return (
                    <tr key={`${comboKey(rc)}-${m.id}`}
                      // A metric styled as a total (row_style): its label in
                      // the text colour, bold, and a rule above the row.
                      className={m.row_style === "total" ? "mvx-grid-row--total" : undefined}
                      style={{ borderBottom: "1px solid var(--color-surface-muted)", background: !m.is_input ? "var(--color-grid-row-alt-bg)" : undefined }}>
                      <td style={{
                        ...td, paddingLeft: rowDims.length > 0 ? 22 : 12,
                        fontWeight: m.is_input ? 400 : 700,
                        color: m.is_input || m.row_style === "total" ? "var(--color-text-strong)" : "var(--color-grid-calc-text)",
                      }}>
                        {m.label}
                        {!m.is_input && !hideBadges && <span style={{ fontSize: 10, color: "var(--color-disabled)", marginLeft: 6 }}>CALC</span>}
                      </td>
                      {cols.map(cc => {
                        const fc = fullCombo(rc, cc);
                        return m.is_input
                          ? <React.Fragment key={comboKey(cc)}>{inputCell(m, fc)}</React.Fragment>
                          : <React.Fragment key={comboKey(cc)}>{calcCell(m, fc)}</React.Fragment>;
                      })}
                    </tr>
                  );
                })}
                {/* The Total group: each metric's total over the rows, as the
                    metrics-in-columns table totals them — so one widget with
                    several metrics by a dimension keeps the totals a widget
                    per metric had (2026-11-08). A metric with no total over
                    these rows (text, agg none, a ratio over a flat dimension)
                    is left out. */}
                {!hasRowHierarchy && rowDims.length > 0 && rowCombos.length > 1 && !hideTotalRow && (() => {
                  const totalled = visibleMetrics.filter(metricHasRowTotal);
                  if (totalled.length === 0) return null;
                  const cols = hasColHierarchy ? effectiveColCombos : (colDims.length > 0 ? colCombos : [[]]);
                  return (
                    <>
                      <tr key="grp-total" style={{ background: "var(--color-surface-muted)", borderTop: "2px solid var(--color-border)" }}>
                        <td colSpan={cols.length + 1} style={{ ...td, fontWeight: 700, color: "var(--color-text-strong)", paddingLeft: 10 }}>Total</td>
                      </tr>
                      {totalled.map(m => (
                        <tr key={`total-${m.id}`} style={{ borderBottom: "1px solid var(--color-surface-muted)", background: "var(--color-surface-faint)" }}>
                          <td style={{ ...td, paddingLeft: 22, fontWeight: 700, color: "var(--color-text-strong)" }}>{m.label}</td>
                          {cols.map(cc => {
                            const total = colTotal(m.id, cc);
                            return (
                              <td key={`tot-${comboKey(cc)}`} className={toneClass(cellTone(m, cc, total, id => colTotal(id, cc))) || undefined}
                                style={{ ...td, whiteSpace: "nowrap", textAlign: "right", fontWeight: 700, color: m.is_input ? "var(--color-text-strong)" : "var(--color-grid-calc-text)" }}>
                                {fmtCell(m, cc, total, gridScale, dateFormat)}
                              </td>
                            );
                          })}
                        </tr>
                      ))}
                    </>
                  );
                })()}
              </tbody>
            </table>

          ) : (
            /* Metrics in COLS */
            <table className="mvx-grid-frozen" style={{ borderCollapse: "collapse", fontSize: 13, width: "100%",
              // What the columns need, and no more: a floor of 500 px pushed a
              // one-column grid in a 360 px widget past its edge, its values
              // out of view (2026-11-16). Past 8 columns the floor is the
              // narrow matrix column (colMin's 74 px): 86 px each held an
              // 11-layer consolidation matrix past its 1,100 px widget, its
              // Consolidated column out of view (O051).
              minWidth: effectiveColCombos.length * numMetrics * (effectiveColCombos.length * numMetrics > 8 ? 74 : 86) + (hasRowDims ? (labelWidth ?? 160) : 80) }}>
              <thead>
                {metricsOuter ? (<>
                  <tr style={{ background: "var(--color-surface-faint)", borderBottom: "1px solid var(--color-grid-col-header-border)" }}>
                    <th style={{ ...th, ...labelCol(160) }} rowSpan={1 + (hasColHierarchy && colHeaderLevels ? colHeaderLevels.length : 1)}>
                      {hasRowDims ? rowDims.map(dimLabel).join(" / ") : ""}
                    </th>
                    {gridMetrics.map((m, mi) => (
                      <th key={m.id} colSpan={effectiveColCombos.length}
                        style={{ ...th, textAlign: "center", borderLeft: mi > 0 ? "1px solid var(--color-border)" : undefined,
                          color: m.is_input ? "var(--color-text-strong)" : "var(--color-grid-calc-text)" }}>
                        {/* A metric of one column wraps its name at 120 px: the
                            column is as wide as its figures, not its one-line
                            name — "Estimate at completion (EUR)" took 190 px, and
                            ten such columns ran 430 px past a full-width widget,
                            the last four out of sight (2026-11-27). */}
                        <span style={effectiveColCombos.length <= 1 ? { display: "inline-block", maxWidth: 120, whiteSpace: "normal", overflowWrap: "break-word" } : undefined}>{m.label}</span>
                        {!hideBadges && <div style={{ fontSize: 10, fontWeight: 400, color: "var(--color-disabled)" }}>{m.is_input ? "INPUT" : "CALC"}</div>}
                      </th>
                    ))}
                  </tr>
                  {hasColHierarchy && colHeaderLevels ? colHeaderLevels.map((level, li) => (
                    <tr key={li} style={{ background: "var(--color-grid-col-header-bg)", borderBottom: li === colHeaderLevels.length - 1 ? "2px solid var(--color-border)" : "1px solid var(--color-grid-col-header-border)" }}>
                      {gridMetrics.flatMap((m, mi) => level.map((cell, ci) => (
                        <th key={`${m.id}-${cell.member.code}-${cell.isTotal ? "total" : "self"}-${ci}`}
                          {...(cell.isTotal ? {} : pickProps(colDims[0]?.id, colDims[0]?.name, cell.member.code, cell.member.label))}
                          colSpan={cell.colSpan} rowSpan={cell.rowSpan}
                          style={{ ...th, textAlign: "center", minWidth: 82 * cell.colSpan,
                            borderLeft: ci > 0 ? "1px solid var(--color-grid-col-header-border)" : mi > 0 ? "1px solid var(--color-border)" : undefined,
                            color: cell.isTotal ? "var(--color-text-quiet)" : (cell.colSpan > 1 ? "var(--color-grid-col-header-text)" : "var(--color-text-strong)"),
                            fontWeight: cell.isTotal ? 700 : (cell.colSpan > 1 ? 600 : 500), fontStyle: cell.isTotal ? "italic" : undefined,
                            background: cell.colSpan > 1 ? "var(--color-grid-col-header-bg)" : "var(--color-grid-col-header-bg-soft)",
                            fontSize: cell.colSpan > 1 ? 12 : 11 }}>
                          {cell.isTotal ? "Total" : cell.member.label}
                        </th>
                      )))}
                    </tr>
                  )) : (
                    <tr style={{ background: "var(--color-grid-col-header-bg)", borderBottom: "2px solid var(--color-border)" }}>
                      {gridMetrics.flatMap((m, mi) => effectiveColCombos.map((cc, ci) => (
                        <th key={`${m.id}-${comboKey(cc)}`} {...pickComboProps(cc, colDims)}
                          style={{ ...th, textAlign: "right", minWidth: 82, color: "var(--color-grid-col-header-text)", fontSize: 12,
                            borderLeft: ci === 0 && mi > 0 ? "1px solid var(--color-border)" : undefined }}>
                          {/* Wrapped at 120 px, as a metric's name: a column of
                              scenarios is as wide as its figures. */}
                          <span style={{ display: "inline-block", maxWidth: 120, whiteSpace: "normal", overflowWrap: "break-word" }}>{cc.map(x => x.label).join(" / ")}</span>
                        </th>
                      )))}
                    </tr>
                  )}
                </>) : (<>
                {hasColHierarchy && colHeaderLevels ? (
                  colHeaderLevels.map((level, li) => (
                    <tr key={li} style={{ background: "var(--color-grid-col-header-bg)", borderBottom: li === colHeaderLevels.length - 1 ? "2px solid var(--color-border)" : "1px solid var(--color-grid-col-header-border)" }}>
                      {li === 0 && (
                        <th style={{ ...th, ...labelCol(160) }} rowSpan={colHeaderLevels.length + (metricHeaderRow ? 1 : 0)}>
                          {hasRowDims ? rowDims.map(dimLabel).join(" / ") : ""}
                        </th>
                      )}
                      {level.map((cell, ci) => (
                        <th key={`${cell.member.code}-${cell.isTotal ? "total" : "self"}-${ci}`}
                          {...(cell.isTotal ? {} : pickProps(colDims[0]?.id, colDims[0]?.name, cell.member.code, cell.member.label))}
                          colSpan={cell.colSpan * numMetrics} rowSpan={cell.rowSpan}
                          style={{ ...th, ...wideHeaderPad, whiteSpace: "normal", overflowWrap: "normal", textAlign: "center",
                            minWidth: 82 * cell.colSpan * numMetrics,
                            borderLeft: ci > 0 ? "1px solid var(--color-grid-col-header-border)" : undefined,
                            color: cell.isTotal ? "var(--color-text-quiet)" : (cell.colSpan > 1 ? "var(--color-grid-col-header-text)" : "var(--color-text-strong)"),
                            fontWeight: cell.isTotal ? 700 : (cell.colSpan > 1 ? 600 : 500),
                            fontStyle: cell.isTotal ? "italic" : undefined,
                            background: cell.colSpan > 1 ? "var(--color-grid-col-header-bg)" : "var(--color-grid-col-header-bg-soft)",
                            fontSize: cell.colSpan > 1 ? 12 : 11 }}>
                          {cell.isTotal ? "Total" : cell.member.label}
                        </th>
                      ))}
                    </tr>
                  ))
                ) : hasColDims ? (
                  <tr style={{ background: "var(--color-grid-col-header-bg)", borderBottom: "1px solid var(--color-grid-col-header-border)" }}>
                    <th style={{ ...th, ...labelCol(160) }} rowSpan={metricHeaderRow ? 2 : 1}>
                      {hasRowDims ? rowDims.map(dimLabel).join(" / ") : ""}
                    </th>
                    {colCombos.map((cc, ci) => (
                      <th key={comboKey(cc)} colSpan={numMetrics} {...pickComboProps(cc, colDims)}
                        // Wrapped at spaces when the columns would overflow
                        // the widget, one line with room (O051).
                        style={{ ...th, ...wideHeaderPad, whiteSpace: "normal", overflowWrap: "normal", textAlign: "center", borderLeft: ci > 0 ? "1px solid var(--color-grid-col-header-border)" : undefined, color: "var(--color-grid-col-header-text)", fontSize: colMin < 90 ? 11 : 12 }}>
                        {cc.map(m => m.label).join(" / ")}
                      </th>
                    ))}
                  </tr>
                ) : null}
                {metricHeaderRow && <tr style={{ background: "var(--color-surface-faint)", borderBottom: "2px solid var(--color-border)" }}>
                  {!hasColDims && !hasColHierarchy && (
                    <th style={{ ...th, ...labelCol(160) }}>
                      {hasRowDims ? rowDims.map(dimLabel).join(" / ") : ""}
                    </th>
                  )}
                  {effectiveColCombos.flatMap((cc, ci) =>
                    gridMetrics.map(m => (
                      <th key={`${comboKey(cc)}-${m.id}`}
                        style={{
                          ...th, textAlign: "right", minWidth: 82,
                          borderLeft: hasColDims && ci > 0 && gridMetrics[0]?.id === m.id ? "1px solid var(--color-border-muted)" : undefined,
                          color: m.is_input ? "var(--color-text-strong)" : "var(--color-grid-calc-text)",
                        }}>
                        {/* Wrapped at 120 px: the column as wide as its figures (see the metric header above). */}
                        <span style={{ display: "inline-block", maxWidth: 120, whiteSpace: "normal", overflowWrap: "break-word" }}>{m.label}</span>
                        {!metricsInContext && !hideBadges && <div style={{ fontSize: 10, fontWeight: 400, color: "var(--color-disabled)" }}>{m.is_input ? "INPUT" : "CALC"}</div>}
                      </th>
                    ))
                  )}
                </tr>}
              </>)}
              </thead>
              <tbody>
                {(hasRowHierarchy && shownRowEntries
                  ? shownRowEntries.map(({ member, level, isLeaf }) => {
                      const rc = [member];
                      return (
                        <tr key={member.code}
                          style={{ borderBottom: "1px solid var(--color-surface-muted)",
                            background: isLeaf ? undefined : "var(--color-surface-subtle)" }}>
                          <td {...pickProps(rowDims[0]?.id, rowDims[0]?.name, member.code, member.label)} style={{ ...td,
                            paddingLeft: 12 + level * 20,
                            fontWeight: isLeaf ? 400 : 700,
                            color: "var(--color-text-strong)" }}>
                            {isLeaf
                              ? level > 0 && <span style={{ color: "var(--color-border-muted)", marginRight: 4, fontSize: 11 }}>└</span>
                              : (
                                <button type="button" onClick={() => flipRow(member.code)}
                                  aria-expanded={!rowCollapsed(member.code)}
                                  aria-label={`${rowCollapsed(member.code) ? "Expand" : "Collapse"} ${member.label}`}
                                  title={rowCollapsed(member.code) ? "Expand" : "Collapse"}
                                  style={{ background: "none", border: "none", padding: 0, marginRight: 4, cursor: "pointer", color: "var(--color-text-muted)", verticalAlign: "middle", display: "inline-flex" }}>
                                  {rowCollapsed(member.code) ? <ChevronRight size={14} /> : <ChevronDown size={14} />}
                                </button>
                              )}
                            <Txt>{maintainedRowDim && isLeaf && !member.formula ? <MemberLabel dim={maintainedRowDim} member={member} /> : member.label}</Txt>
                          </td>
                          {colSlots.map(({ cc, m, edge }) => {
                            const fc = fullCombo(rc, cc);
                            const bl = edge ? "1px solid var(--color-border)" : undefined;
                            return m.is_input
                              ? <React.Fragment key={`${comboKey(cc)}-${m.id}`}>{inputCell(m, fc, bl)}</React.Fragment>
                              : <React.Fragment key={`${comboKey(cc)}-${m.id}`}>{calcCell(m, fc, bl)}</React.Fragment>;
                          })}
                        </tr>
                      );
                    })
                  : shownRowCombos.map((rc, ri) => (
                      <tr key={comboKey(rc) || `row-${ri}`}
                        style={{ borderBottom: "1px solid var(--color-surface-muted)", background: ri % 2 === 1 ? "var(--color-grid-row-alt-bg)" : undefined }}>
                        <td {...pickComboProps(rc, rowDims)} style={{ ...td, fontWeight: 600, color: rc.length === 0 ? "var(--color-disabled)" : "var(--color-text-strong)" }}>
                          {rc.length === 0 ? "All"
                            : maintainedRowDim && rc.length === 1 && !rc[0].formula && !maintainedRowDim.members.some(x => x.parent_code === rc[0].code)
                              ? <MemberLabel dim={maintainedRowDim} member={rc[0]} />
                              : rc.map(m => m.label).join(" / ")}
                        </td>
                        {colSlots.map(({ cc, m, edge }) => {
                          const fc = fullCombo(rc, cc);
                          const bl = edge ? "1px solid var(--color-border)" : undefined;
                          return m.is_input
                            ? <React.Fragment key={`${comboKey(cc)}-${m.id}`}>{inputCell(m, fc, bl)}</React.Fragment>
                            : <React.Fragment key={`${comboKey(cc)}-${m.id}`}>{calcCell(m, fc, bl)}</React.Fragment>;
                        })}
                      </tr>
                    ))
                )}
                {maintainedRowDim && <AddMemberRow dim={maintainedRowDim} colSpan={1 + effectiveColCombos.length * gridMetrics.length} />}
                {!hasRowHierarchy && rowCombos.length > 1 && !hideTotalRow && (
                  <tr style={{ borderTop: "2px solid var(--color-border)", background: "var(--color-surface-faint)" }}>
                    <td {...pickAllProps(rowDims)} style={{ ...td, fontWeight: 700 }}>Total</td>
                    {colSlots.map(({ cc, m, edge }) => {
                        const bl = edge ? "1px solid var(--color-border)" : undefined;
                        const total = colTotal(m.id, cc);
                        return (
                          <td key={`tot-${comboKey(cc)}-${m.id}`}
                            className={toneClass(cellTone(m, cc, total, id => colTotal(id, cc))) || undefined}
                            style={{ ...td, whiteSpace: "nowrap", textAlign: "right", fontWeight: 700, color: m.is_input ? "var(--color-text-strong)" : "var(--color-grid-calc-text)", borderLeft: bl }}>
                            {fmtCell(m, cc, total, gridScale, dateFormat)}
                          </td>
                        );
                      })}
                  </tr>
                )}
              </tbody>
            </table>
          )}
        </div>

        {footer && <div className="mvx-grid-footer"><Txt>{footer}</Txt></div>}
        {(!hideLegend || !toolbarRow) && <div className="mvx-grid-legend" aria-label={hideLegend ? undefined : "Cell legend"}>
          {!hideLegend && <>
          {gridMetrics.some(m => m.is_input) && <span><span className="mvx-grid-legend__swatch mvx-grid-legend__swatch--input" />Editable</span>}
          {gridMetrics.some(m => !m.is_input) && <span><span className="mvx-grid-legend__swatch mvx-grid-legend__swatch--calc" />Calculated</span>}
          <span><span className="mvx-grid-legend__swatch mvx-grid-legend__swatch--readonly" />Read-only / total</span>
          <span><span className="mvx-grid-legend__mark" aria-hidden="true">—</span>No value</span>
          {withheld.size > 0 && <span><Lock size={11} aria-hidden="true" className="mvx-grid-legend__lock" />Not shown to you (hidden members)</span>}
          {/* Only where a label can be clicked: a grid of metrics alone has
              none, and the hint promised a click that did nothing. */}
          {pushSync && rowDims.length + colDims.length > 0 && <span>Click a row or column label to select it in synced widgets</span>}
          {followed.length > 0 && <span>{followed.some(f => f.shown === 0) ? "Nothing here is under the dashboard's selection" : "Shows what is under the dashboard's selection"}</span>}
          {gridMetrics.some(m => m.is_input) && <span>Shift+click selects cells; {COPY_PASTE_KEYS} copy and paste them, also from a spreadsheet</span>}
          </>}
          {!toolbarRow && (
            <span style={{ marginLeft: "auto" }}>
              <GridActionsMenu
                canExport={!!gridDefId}
                canExportForImport={gridMetrics.some(m => m.is_input)}
                exporting={exportGrid.isPending}
                onExport={(mode) => exportGrid.mutate(mode)}
                pivotActive={showPivot}
                onTogglePivot={() => setShowPivot(p => !p)}
              />
            </span>
          )}
        </div>}
        {(g.dimensions_without_members ?? []).map(d => (
          // A dimension of this grid with no member yet: no rows along it until
          // members are added — said, not shown as a grid of fewer dimensions.
          <p key={d.id} className="mvx-grid-status" role="note">{d.guidance}.</p>
        ))}
        {writeback.isPending && <p className="mvx-grid-status mvx-grid-status--saving">Saving…</p>}
        {pasteBatch.isPending && <p className="mvx-grid-status mvx-grid-status--saving">Pasting…</p>}
        {!pasteBatch.isPending && pasteNote && (
          <p className={`mvx-grid-status mvx-grid-status--${pasteNote.tone === "error" ? "error" : "saving"}`} role={pasteNote.tone === "error" ? "alert" : "status"}>{pasteNote.text}</p>
        )}
        {!writeback.isPending && recalcPending && <p className="mvx-grid-status mvx-grid-status--saving" role="status">Recalculating…</p>}
        {writeback.isError && <p className="mvx-grid-status mvx-grid-status--error">Save failed: {(writeback.error as Error).message}</p>}
        {/* Until 2026-11-20 a refused export said nothing: the menu closed and no file came. */}
        {exportGrid.isError && <p className="mvx-grid-status mvx-grid-status--error" role="alert">Export failed: {(exportGrid.error as Error).message}</p>}
        {badInput && editing[badInput.key] !== undefined && (
          <p className="mvx-grid-status mvx-grid-status--error" role="alert">
            “{badInput.raw}” is not a number, so it was not saved. Type a number such as 14.8, 1,250 or (2) for a reduction.
          </p>
        )}
        </div>

      </div>

      {/* ── Pivot Panel ────────────────────────────────────────────────────── */}
      {showPivot && (
        <PropertyPanel
          title="Pivot data"
          subtitle="Drag items between zones to change the layout."
          className="mvx-property-panel--floating"
          actions={
            <IconButton aria-label="Close pivot panel" title="Close" size={26} onClick={() => setShowPivot(false)}>
              <XIcon size={14} />
            </IconButton>
          }
        >
          {renderZone("rows", "Rows", pivotRows)}
          {renderZone("cols", "Columns", pivotCols)}
          {renderZone("context", "Context selectors", pivotContext)}
        </PropertyPanel>
      )}
    </div>
  );
}

// Padding as longhands: cells override paddingLeft (a row's indent), and a
// shorthand beside it makes React warn when a following grid's rows change
// in place (one cell losing its indent, 2026-11-15).
const th: React.CSSProperties = { paddingTop: 10, paddingRight: 12, paddingBottom: 10, paddingLeft: 12, textAlign: "left", fontWeight: 600, fontSize: 12, color: "var(--color-text-strong)", whiteSpace: "nowrap" };
const td: React.CSSProperties = { paddingTop: 8, paddingRight: 12, paddingBottom: 8, paddingLeft: 12, color: "var(--color-text)" };

// Probe is a value a highlight rule tests: a number, or text (a pick-list's
// member code, a note).
interface Probe { num: number | null | undefined; text?: string }

// ruleTone is the tone of the first rule that holds (metricformula's
// HighlightRule): blank tests nothing, text compares ignoring case, numbers
// as stored (abs: their absolute value).
function ruleTone(rules: HighlightRule[], own: Probe, read: (name: string) => Probe): HighlightTone | null {
  for (const r of rules) {
    if (ruleHolds(r, r.metric ? read(r.metric) : own, read)) return r.tone;
  }
  return null;
}

function ruleHolds(r: HighlightRule, s: Probe, read: (name: string) => Probe): boolean {
  const blank = s.num == null && !s.text;
  if (r.op === "blank") return blank;
  if (r.op === "not_blank") return !blank;
  if (blank) return false;
  if (typeof r.value === "string") {
    const t = (s.text ?? String(s.num ?? "")).toLowerCase();
    const v = r.value.toLowerCase();
    return r.op === "=" ? t === v : r.op === "<>" ? t !== v : false;
  }
  if (s.num == null) return false;
  const x = r.abs ? Math.abs(s.num) : s.num;
  if (r.op === "between" || r.op === "not_between") {
    const lo = Math.min(Number(r.value), Number(r.value2)), hi = Math.max(Number(r.value), Number(r.value2));
    const inside = x >= lo && x <= hi;
    return r.op === "between" ? inside : !inside;
  }
  const y = r.than ? read(r.than).num : typeof r.value === "number" ? r.value : undefined;
  if (y == null) return false;
  switch (r.op) {
    case ">": return x > y;
    case ">=": return x >= y;
    case "<": return x < y;
    case "<=": return x <= y;
    case "=": return x === y;
    case "<>": return x !== y;
  }
  return false;
}

// A text metric's cells hold text: an input's notes, or what a calculated
// one's formula gave. Both are read from the grid's texts.
function isTextMetric(m: Metric): boolean {
  return m.format === "text";
}

// The copy/paste keys of the reader's own keyboard (2026-11-20: one hint
// read "⌘/Ctrl+C" to everyone). The keys work either way: the grid copies
// and pastes on the browser's own copy and paste.
const COPY_PASTE_KEYS = (() => {
  const nav = typeof navigator === "undefined" ? undefined : navigator as Navigator & { userAgentData?: { platform?: string } };
  const platform = nav?.userAgentData?.platform || nav?.platform || nav?.userAgent || "";
  return /mac|iphone|ipad/i.test(platform) ? "⌘C and ⌘V" : "Ctrl+C and Ctrl+V";
})();

// A text cell shows its whole text, wrapped: it is never cut (owner,
// 2026-11-21). The column grows to a reading width, then the text wraps.
const textCellStyle: React.CSSProperties = { minWidth: 200, maxWidth: 420, whiteSpace: "pre-wrap", overflowWrap: "anywhere" };

/** A text box as tall as its text, wrapping at the cell's width: a note is read whole while it is typed. */
function GrowingText(props: React.TextareaHTMLAttributes<HTMLTextAreaElement>) {
  const ref = useRef<HTMLTextAreaElement>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    el.style.height = "auto";
    // scrollHeight leaves out the box's borders: add them, or its last line is clipped.
    el.style.height = `${el.scrollHeight + el.offsetHeight - el.clientHeight}px`;
  }, [props.value]);
  return <textarea ref={ref} rows={1} {...props} />;
}

// overlay applies pending writes over the server's cells: a value replaces
// the cell, null (a clear) removes it.
function overlay<T>(base: Record<string, T>, pending: Record<string, T | null>): Record<string, T> {
  const keys = Object.keys(pending);
  if (keys.length === 0) return base;
  const out = { ...base };
  for (const k of keys) {
    const v = pending[k];
    if (v === null) delete out[k];
    else out[k] = v;
  }
  return out;
}

// A withheld cell's dash says why: a bare dash read as "no value" (2026-11-06).
const WITHHELD_TITLE = "Not shown: this value is worked out from members hidden from you";

// A withheld value's mark: a lock before its dash, so it never reads as no
// value or as zero (target UI proposal of 2026-12-16, its grid section). No text: the
// cell still reads "—", and its title says why.
function WithheldLock() {
  return <Lock size={10} aria-hidden="true" className="mvx-cell__lock" />;
}

// A calculated member that is one member less another ({ACT} - {BUD}): a
// percentage there is a difference of percentages, in points — -0.9 pp, not
// -0.9%, which reads as a relative change.
const DIFFERENCE_MEMBER = /^\s*\{[^{}]+\}\s*-\s*\{[^{}]+\}\s*$/;
function inPoints(m: Metric, fc: DimMember[]): boolean {
  return m.format === "percentage" && fc.some(member => !!member.formula && DIFFERENCE_MEMBER.test(member.formula));
}
function fmtCell(m: Metric, fc: DimMember[], n: number | null | undefined, scale?: Scale, dateFormat = ""): string {
  const text = fmtMetric(m, n, scale, dateFormat);
  return n != null && inPoints(m, fc) ? text.replace(/%$/, " pp") : text;
}

function fmtMetric(m: Metric, n: number | null | undefined, scale?: Scale, dateFormat = ""): string {
  if (n == null) return "—";
  if (m.format === "date") return n === 0 ? "—" : serialToLocal(n, dateFormat);
  // A model holding fractions stores 0.25 for 25% (migration 208).
  if (m.format === "percentage" && m.percent_fraction) n = n * 100;
  let d = m.format_decimals ?? 0;
  // A grid's number_scale (thousands, millions) divides every amount alike;
  // its caption says the unit once.
  if (scale && scale.div !== 1 && scales(m.format)) {
    n = n / scale.div;
    d = scale.decimals ?? d;
  }
  // The widget's own Decimals setting wins for amounts, whatever their size.
  const fixed = scales(m.format) ? scale?.fixed : undefined;
  if (fixed !== undefined) d = fixed;
  // Float noise below the shown precision (a variance of -1e-16) is 0, not "-$0.00".
  if (m.format !== "picklist" && Math.abs(n) < 0.5 * Math.pow(10, -d)) n = 0;
  switch (m.format) {
    case "percentage":
      return n.toLocaleString("en-US", { minimumFractionDigits: d, maximumFractionDigits: d }) + "%";
    case "boolean":
      return n ? "Yes" : "No";
    case "text":
      // A calculated text's cell shows its text (calcCell); a number in
      // its place is a total, which text has none of.
      return m.is_input ? String(n) : "—";
    case "picklist": {
      // The member the cell holds; 0 is a cleared cell.
      if (n === 0) return "—";
      return m.picklist_options?.find(o => o.key === n)?.label ?? "(a member no longer there)";
    }
    case "currency": {
      // The sign before the symbol, as the KPI tile writes it: -$40.47, not $-40.47.
      const sym = m.format_currency || "$";
      const cd = amountDecimals(n, d, fixed); // a large amount is written whole, unless the widget says
      return (n < 0 ? "-" : "") + sym + Math.abs(n).toLocaleString("en-US", { minimumFractionDigits: cd, maximumFractionDigits: cd });
    }
    default: {
      const nd = amountDecimals(n, d, fixed);
      return n.toLocaleString("en-US", { minimumFractionDigits: nd, maximumFractionDigits: nd });
    }
  }
}
