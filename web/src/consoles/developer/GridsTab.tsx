import { useMemo, useState } from "react";
import { PasteScope } from "../../ui/PasteScope";
import type { useCellPaste } from "../../ui/cellPaste";

import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { ArrowDown, ArrowUp, Pencil, Plus, Trash2 } from "lucide-react";
import { api, type GridDef, type DevDimension } from "../../api/client";
import { GridValuesDialog } from "./GridValuesDialog";
import { ValuesMemberDialog, type ValuesMemberNeed } from "./ValuesMemberDialog";
import { Toolbar, ToolbarGroup, Button, Field, TextInput, SearchInput, EmptyState, IconButton, Checkbox, StatusBadge, Select, FilterChip, TagInput, TagFilter, useConfirm, UnsavedChangesBar, useUnsavedGuard, InlineAlert } from "../../ui";

// What a picker row's click needs (PasteScope).
type PasteCells = Omit<ReturnType<typeof useCellPaste<boolean>>, "scope">;

/** What the open grid's picker will save: its metrics in order, its dimensions and their levels. */
interface GridDraft {
  gridId: string;
  metric_ids: string[];
  dimension_ids: string[];
  levels: Record<string, number | null>;
  // The grid whose metrics this one mirrors through the cross-dimension
  // rollup; "" for none.
  rollup_source: string;
}

function draftOf(g: GridDef): GridDraft {
  return { gridId: g.id, metric_ids: [...g.metric_ids], dimension_ids: [...g.dimension_ids], levels: { ...(g.dimension_levels ?? {}) }, rollup_source: g.rollup_source_grid_id ?? "" };
}

/** Whether d differs from the grid as saved. */
function draftChanged(g: GridDef, d: GridDraft): boolean {
  return d.metric_ids.join() !== g.metric_ids.join()
    || [...d.dimension_ids].sort().join() !== [...g.dimension_ids].sort().join()
    || d.dimension_ids.some(id => (d.levels[id] ?? null) !== (g.dimension_levels?.[id] ?? null))
    || d.rollup_source !== (g.rollup_source_grid_id ?? "");
}

type AskMembers = (need: ValuesMemberNeed) => Promise<Record<string, string> | null>;

/**
 * Runs a grid change that moves stored values; when they need a member
 * (409 VALUES_NEED_MEMBER) asks which one and runs it again with it.
 */
async function withMembers<T>(call: (members?: Record<string, string>) => Promise<T>, what: string, ask: AskMembers): Promise<T> {
  try {
    return await call();
  } catch (e) {
    const body = (e as { body?: { code?: string; dimension_ids?: string[]; count?: number } }).body;
    if (body?.code !== "VALUES_NEED_MEMBER" || !body.dimension_ids?.length) throw e;
    const members = await ask({ what, dimension_ids: body.dimension_ids, count: body.count ?? 0 });
    if (!members) throw e;
    return call(members);
  }
}

/**
 * Writes d over g: dimensions out and in, their levels, metrics out and in,
 * then the metric order. Answers what happened to values already stored.
 */
async function saveDraft(g: GridDef, d: GridDraft, ask: AskMembers, names: Map<string, string>): Promise<string[]> {
  const notes: string[] = [];
  if (d.rollup_source !== (g.rollup_source_grid_id ?? "")) await api.updateGrid(g.id, { rollup_source_grid_id: d.rollup_source });
  for (const id of g.dimension_ids) if (!d.dimension_ids.includes(id)) await api.removeGridDimension(g.id, id);
  for (const id of d.dimension_ids) {
    if (g.dimension_ids.includes(id)) continue;
    const r = await withMembers(m => api.addGridDimension(g.id, id, m?.[id]), `adding ${names.get(id) ?? "the dimension"}`, ask);
    if (r.moved) notes.push(`${r.moved} stored value${r.moved === 1 ? "" : "s"} filed under the member chosen for ${names.get(id) ?? "the new dimension"}.`);
  }
  for (const id of d.dimension_ids) {
    const want = d.levels[id] ?? null;
    const had = g.dimension_ids.includes(id) ? (g.dimension_levels?.[id] ?? null) : null;
    if (want !== had) await api.setGridDimLevel(g.id, id, want);
  }
  for (const id of g.metric_ids) if (!d.metric_ids.includes(id)) await api.removeGridMetric(g.id, id);
  for (const id of d.metric_ids) {
    if (g.metric_ids.includes(id)) continue;
    const r = await withMembers(m => api.addGridMetric(g.id, id, m), `moving ${names.get(id) ?? "the metric"} onto this grid`, ask);
    if (r.moved) notes.push(`${names.get(id) ?? "A metric"}: ${r.moved} stored value${r.moved === 1 ? "" : "s"} filed under the member chosen.`);
    if (r.combined) notes.push(`${names.get(id) ?? "A metric"}: ${r.combined} stored value${r.combined === 1 ? " was" : "s were"} combined by its own rule along the dimensions this grid has not got.`);
  }
  // Added metrics land at the end; the order is sent when it is not that.
  const afterAdds = [...g.metric_ids.filter(id => d.metric_ids.includes(id)), ...d.metric_ids.filter(id => !g.metric_ids.includes(id))];
  if (afterAdds.join() !== d.metric_ids.join()) await api.reorderGridMetrics(g.id, d.metric_ids);
  return notes;
}

/**
 * A grid's picker lists every metric and dimension in the model. At a hundred
 * metrics that is a wall of checkboxes in which the handful actually in the
 * grid are invisible, so each list is searched and split: what is already in
 * the grid first, everything else below.
 */
function PickerSection({ label, count, children }: { label: string; count: number; children: React.ReactNode }) {
  return (
    <div style={{ marginBottom: 12 }}>
      <div className="mvx-admin-muted" style={{ fontSize: 11, fontWeight: 700, letterSpacing: "0.04em", marginBottom: 6 }}>
        {label} ({count})
      </div>
      {count === 0
        ? <p className="mvx-admin-muted" style={{ margin: 0 }}>None</p>
        : children}
    </div>
  );
}

// A grid's header in edit mode: its name and its tags, as a dimension's and a
// dashboard's header edit theirs.
function GridHeaderEditor({ grid, revisionId, onClose }: { grid: GridDef; revisionId?: string; onClose: () => void }) {
  const qc = useQueryClient();
  const [name, setName] = useState(grid.name);
  const [tags, setTags] = useState<string[]>(grid.tags ?? []);
  const save = useMutation({
    mutationFn: () => api.updateGrid(grid.id, { name, tags }),
    onSuccess: () => { qc.invalidateQueries({ queryKey: ["dev-grids", revisionId] }); onClose(); },
  });
  return (
    <div style={{ flex: 1, display: "flex", flexDirection: "column", gap: 8 }}>
      <div className="mvx-admin-inline-form">
        <TextInput value={name} onChange={(e) => setName(e.target.value)} style={{ width: 240 }} aria-label="Grid name" autoFocus
          onKeyDown={(e) => e.key === "Enter" && name.trim() && save.mutate()} />
        <Button variant="primary" size="sm" disabled={!name.trim()} loading={save.isPending} onClick={() => save.mutate()}>Save</Button>
        <Button size="sm" onClick={onClose}>Cancel</Button>
      </div>
      <div style={{ display: "flex", gap: 6, alignItems: "center", flexWrap: "wrap" }}>
        <span className="mvx-admin-muted">Tags:</span>
        <TagInput value={tags} onChange={setTags} inputWidth={110} />
      </div>
      {save.isError && <p className="mvx-admin-error">{(save.error as Error).message}</p>}
    </div>
  );
}

export function GridsTab({ revisionId }: { revisionId?: string }) {
  const qc = useQueryClient();
  const [showCreate, setShowCreate] = useState(false);
  const [newName, setNewName] = useState("");
  const [newTags, setNewTags] = useState<string[]>([]);
  const [editingGrid, setEditingGrid] = useState<string | null>(null);
  const [filterTag, setFilterTag] = useState<string | null>(null);
  const [expandedGrid, setExpandedGrid] = useState<string | null>(null);
  // One pair of filters, not one per grid: only a single grid is open at a
  // time, and carrying a stale search into the next one you open would hide
  // most of its contents for no reason.
  const [metricFilter, setMetricFilter] = useState("");
  const [dimFilter, setDimFilter] = useState("");
  // The open grid's metrics and dimensions as edited: written by Save,
  // dropped by Cancel, as the dashboard designer's changes are.
  const [draft, setDraft] = useState<GridDraft | null>(null);
  const [saveError, setSaveError] = useState<string | null>(null);
  // What the last save did to values already stored, and the open question
  // of which member they belong to.
  const [saveNotes, setSaveNotes] = useState<string[]>([]);
  const [memberAsk, setMemberAsk] = useState<{ need: ValuesMemberNeed; resolve: (m: Record<string, string> | null) => void } | null>(null);
  const askMembers: AskMembers = (need) => new Promise(resolve => setMemberAsk({ need, resolve }));

  const { data: model } = useQuery({ queryKey: ["dev-model", revisionId], queryFn: () => api.getDevModel(revisionId) });
  const { data: dims = [] } = useQuery({ queryKey: ["dev-dimensions", revisionId], queryFn: () => api.getDevDimensions(revisionId) });
  const { data: grids = [] } = useQuery({ queryKey: ["dev-grids", revisionId], queryFn: () => api.listGrids(revisionId) });
  // The grid whose values dialog is open (Fill with sample values / Clear values).
  const [valuesGrid, setValuesGrid] = useState<string | null>(null);

  const inv = () => qc.invalidateQueries({ queryKey: ["dev-grids", revisionId] });
  const openGridDef = (grids as GridDef[]).find(g => g.id === expandedGrid);
  const isDirty = !!draft && !!openGridDef && draft.gridId === openGridDef.id && draftChanged(openGridDef, draft);
  const { guard: guardUnsaved, guardElement } = useUnsavedGuard(isDirty);
  const openGrid = (g: GridDef | null) => guardUnsaved(() => {
    setExpandedGrid(g?.id ?? null);
    setDraft(g ? draftOf(g) : null);
    setSaveError(null);
    setSaveNotes([]);
    setMetricFilter("");
    setDimFilter("");
  });
  const save = useMutation({
    mutationFn: ({ g, d }: { g: GridDef; d: GridDraft }) => saveDraft(g, d, askMembers, new Map([
      ...(model?.metrics ?? []).map(m => [m.id, m.label || m.name] as [string, string]),
      ...(dims as DevDimension[]).map(x => [x.id, x.label || x.name] as [string, string]),
    ])),
    onMutate: () => { setSaveError(null); setSaveNotes([]); },
    onSuccess: (notes) => setSaveNotes(notes),
    onError: (e: Error) => setSaveError(`Not everything was saved — ${e.message}`),
    onSettled: inv,
  });
  const edit = (fn: (d: GridDraft) => GridDraft) => setDraft(d => (d ? fn(d) : d));

  const createGrid = useMutation({
    mutationFn: () => api.createGrid({ name: newName, revision_id: revisionId, tags: newTags }),
    onSuccess: () => { inv(); setNewName(""); setNewTags([]); setShowCreate(false); },
  });
  const deleteGrid = useMutation({
    mutationFn: (id: string) => api.deleteGrid(id),
    onSuccess: inv,
  });
  const moveMetric = (metricId: string, delta: -1 | 1) => edit(d => {
    const ids = [...d.metric_ids];
    const i = ids.indexOf(metricId);
    const j = i + delta;
    if (i < 0 || j < 0 || j >= ids.length) return d;
    [ids[i], ids[j]] = [ids[j], ids[i]];
    return { ...d, metric_ids: ids };
  });
  const toggleMetric = (metricId: string) => edit(d => ({
    ...d, metric_ids: d.metric_ids.includes(metricId) ? d.metric_ids.filter(x => x !== metricId) : [...d.metric_ids, metricId],
  }));
  // Several in or out at once: one box's tick pasted onto chosen ones (PasteScope).
  const setMetrics = (metricIds: string[], on: boolean) => edit(d => ({
    ...d, metric_ids: on ? [...d.metric_ids, ...metricIds.filter(id => !d.metric_ids.includes(id))] : d.metric_ids.filter(x => !metricIds.includes(x)),
  }));
  const toggleDim = (dimId: string) => edit(d => ({
    ...d, dimension_ids: d.dimension_ids.includes(dimId) ? d.dimension_ids.filter(x => x !== dimId) : [...d.dimension_ids, dimId],
  }));
  const { confirm, confirmElement } = useConfirm();

  // A grid matches by its own name, a tag, or a metric or dimension it
  // holds; the open one stays in view. A chosen tag narrows the list first.
  const [search, setSearch] = useState("");
  const q = search.trim().toLowerCase();
  const allTags = useMemo(() => [...new Set((grids as GridDef[]).flatMap(g => g.tags ?? []))].sort(), [grids]);
  const metricName = new Map((model?.metrics ?? []).map(m => [m.id, `${m.name} ${m.label}`.toLowerCase()]));
  const dimName = new Map((dims as DevDimension[]).map(d => [d.id, d.name.toLowerCase()]));
  const shownGrids = (grids as GridDef[]).filter(g => g.id === expandedGrid || (
    (!filterTag || (g.tags ?? []).includes(filterTag)) && (!q
    || g.name.toLowerCase().includes(q)
    || (g.tags ?? []).some(t => t.includes(q))
    || g.metric_ids.some(id => metricName.get(id)?.includes(q))
    || g.dimension_ids.some(id => dimName.get(id)?.includes(q)))));
  const narrowed = [q ? `"${search.trim()}"` : "", filterTag ? `the tag "${filterTag}"` : ""].filter(Boolean).join(" and ");

  return (
    <div>
      <Toolbar className="mvx-toolbar--spaced">
        <ToolbarGroup>
          <span className="mvx-admin-muted">
            Grids combine metrics and dimensions. Users see grids inside dashboards.
          </span>
        </ToolbarGroup>
        <ToolbarGroup align="end">
          <SearchInput value={search} onChange={(e) => setSearch(e.target.value)}
            placeholder="Search grids, tags, metrics, dimensions…" width={300} />
          <Button leadingIcon={showCreate ? undefined : <Plus size={14} />} onClick={() => { setShowCreate((v) => !v); setNewName(""); setNewTags([]); }}>
            {showCreate ? "Cancel" : "New grid"}
          </Button>
        </ToolbarGroup>
      </Toolbar>
      {allTags.length > 0 && (
        <Toolbar className="mvx-toolbar--spaced">
          <ToolbarGroup>
            <span className="mvx-admin-muted">Tags:</span>
            <TagFilter tags={allTags} active={filterTag} onChange={setFilterTag} />
          </ToolbarGroup>
        </Toolbar>
      )}

      {showCreate && (
        <div className="mvx-admin-inline-form" style={{ marginBottom: 20, alignItems: "flex-end", flexWrap: "wrap" }}>
          <Field label="Grid name">
            <TextInput value={newName} onChange={(e) => setNewName(e.target.value)} placeholder="OPEX Budget" style={{ width: 280 }} />
          </Field>
          <Field label="Tags">
            <TagInput value={newTags} onChange={setNewTags} />
          </Field>
          <Button variant="primary" disabled={!newName} loading={createGrid.isPending} onClick={() => createGrid.mutate()}>
            Create
          </Button>
        </div>
      )}

      {(grids as GridDef[]).length === 0 ? (
        <EmptyState label="No grids yet. Create one above." />
      ) : shownGrids.length === 0 ? (
        <EmptyState label={`No grids match ${narrowed}.`} />
      ) : (
        <div className="mvx-admin-stack">
          {shownGrids.map((g) => (
            <div key={g.id} className="mvx-admin-object">
              <div className="mvx-admin-object__header" style={expandedGrid === g.id ? undefined : { borderBottom: "none" }}>
                {editingGrid === g.id ? (
                  <GridHeaderEditor grid={g} revisionId={revisionId} onClose={() => setEditingGrid(null)} />
                ) : (
                <div className="mvx-admin-object__title">
                  <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
                    <span className="mvx-admin-object__name">{g.name}</span>
                    {(g.tags ?? []).map(t => (
                      <FilterChip key={t} active={t === filterTag} onClick={() => setFilterTag(t === filterTag ? null : t)}
                        title={t === filterTag ? "Clear tag filter" : "Filter by this tag"}>
                        {t}
                      </FilterChip>
                    ))}
                  </div>
                  <div className="mvx-admin-object__meta">{g.metric_ids.length} metrics · {g.dimension_ids.length} dimensions</div>
                </div>
                )}
                {editingGrid !== g.id && (
                  <IconButton aria-label={`Edit grid ${g.name}`} title="Edit name and tags" onClick={() => setEditingGrid(g.id)}>
                    <Pencil size={14} />
                  </IconButton>
                )}
                {/* Changes wait for Save or Cancel; closing with unsaved ones asks first. */}
                <Button size="sm" onClick={() => openGrid(expandedGrid === g.id ? null : g)}>
                  {expandedGrid === g.id ? "Close" : "Configure"}
                </Button>
                <Button size="sm" variant="ghost" aria-label={`Values of ${g.name}`} title="Fill with sample values, or clear values"
                  onClick={() => setValuesGrid(g.id)}>
                  Values
                </Button>
                <IconButton
                  aria-label={`Delete grid ${g.name}`}
                  title="Delete grid"
                  danger
                  onClick={() => confirm({ title: "Delete grid?", body: `This removes "${g.name}" from all dashboards that use it.`, confirmLabel: "Delete grid", onConfirm: () => deleteGrid.mutate(g.id) })}
                >
                  <Trash2 size={14} />
                </IconButton>
              </div>
              {expandedGrid === g.id && draft?.gridId === g.id && (isDirty || saveError) && (
                <div style={{ padding: "12px 16px 0" }}>
                  <UnsavedChangesBar
                    onSave={() => {
                      // A dimension taken off the grid takes the values its
                      // metrics keep along it (they would show in the grid
                      // but no formula could read them).
                      const removed = g.dimension_ids.filter(id => !draft.dimension_ids.includes(id))
                        .map(id => dims.find(x => x.id === id)?.name ?? id);
                      if (removed.length === 0) { save.mutate({ g, d: draft }); return; }
                      confirm({
                        title: `Remove ${removed.join(", ")} from the grid?`,
                        body: `The values this grid's metrics hold for each member of ${removed.join(", ")} are deleted with it; the cell history keeps them.`,
                        confirmLabel: "Remove and save",
                        onConfirm: () => save.mutate({ g, d: draft }),
                      });
                    }}
                    onCancel={() => { setDraft(draftOf(g)); setSaveError(null); }}
                    saving={save.isPending}
                    error={saveError ?? undefined}
                  />
                </div>
              )}
              {expandedGrid === g.id && draft?.gridId === g.id && (
                <div style={{ padding: "12px 16px 0" }}>
                  <Field label="Mirrors grid" description="A grid of this revision whose metrics this one shows, rolled up along related dimensions; its cells are then read-only.">
                    <Select
                      aria-label="Mirrors grid"
                      value={draft.rollup_source}
                      onChange={e => edit(d => ({ ...d, rollup_source: e.target.value }))}
                      style={{ maxWidth: 320 }}
                    >
                      <option value="">— none —</option>
                      {(grids as GridDef[]).filter(o => o.id !== g.id).map(o => <option key={o.id} value={o.id}>{o.name}</option>)}
                    </Select>
                  </Field>
                </div>
              )}
              {expandedGrid === g.id && draft?.gridId === g.id && (() => { const view = draft; return (
                <div className="mvx-admin-object__body" style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 24 }}>
                  <div>
                    <div className="mvx-admin-revisions__label" style={{ marginBottom: 10 }}>Metrics</div>
                    <SearchInput
                      aria-label="Search metrics"
                      placeholder="Search metrics…"
                      value={metricFilter}
                      onChange={e => setMetricFilter(e.target.value)}
                      style={{ marginBottom: 12 }}
                    />
                    {!model ? <p className="mvx-admin-muted">Loading…</p> : (() => {
                      // Search matches the display label and the snake_case
                      // name: a developer looking for a metric knows one or the
                      // other, rarely both.
                      const q = metricFilter.trim().toLowerCase();
                      const matches = model.metrics.filter(m =>
                        !q || (m.label || "").toLowerCase().includes(q) || m.name.toLowerCase().includes(q));
                      const renderMetric = (m: typeof matches[number], cells: PasteCells) => {
                        const included = view.metric_ids.includes(m.id);
                        const position = view.metric_ids.indexOf(m.id);
                        const chosen = cells.isChosen(m.id) && cells.chosen.size > 1;
                        const box = (
                          <Checkbox
                            key={m.id}
                            checked={included}
                            onClick={e => { if (cells.click(m.id, e)) { e.preventDefault(); return; } toggleMetric(m.id); }}
                            onChange={() => {}}
                            label={
                              <>
                                {m.label || m.name}{" "}
                                <StatusBadge tone={m.is_input ? "info" : "success"}>{m.is_input ? "Input" : "Calc"}</StatusBadge>
                              </>
                            }
                          />
                        );
                        if (!included) return <div key={m.id} data-chosen={chosen || undefined} style={chosen ? { background: "var(--color-selected-bg)", borderRadius: 4 } : undefined}>{box}</div>;
                        return (
                          <div key={m.id} data-chosen={chosen || undefined} style={{ display: "flex", alignItems: "center", gap: 4, ...(chosen ? { background: "var(--color-selected-bg)", borderRadius: 4 } : {}) }}>
                            <div style={{ flex: 1 }}>{box}</div>
                            <IconButton aria-label={`Move ${m.name} up`} title="Move up" size={24}
                              disabled={position <= 0}
                              onClick={() => moveMetric(m.id, -1)}>
                              <ArrowUp size={14} />
                            </IconButton>
                            <IconButton aria-label={`Move ${m.name} down`} title="Move down" size={24}
                              disabled={position >= view.metric_ids.length - 1}
                              onClick={() => moveMetric(m.id, 1)}>
                              <ArrowDown size={14} />
                            </IconButton>
                          </div>
                        );
                      };
                      // In the grid's own order — the order its rows show in.
                      const inGrid = view.metric_ids
                        .map(id => matches.find(m => m.id === id))
                        .filter((m): m is typeof matches[number] => m !== undefined);
                      const available = matches.filter(m => !view.metric_ids.includes(m.id));
                      return (
                        <PasteScope ids={[...inGrid, ...available].map(m => m.id)} hint="box"
                          valueOf={id => view.metric_ids.includes(id)} paste={setMetrics}>
                          {cells => (
                            <>
                              <PickerSection label="In this grid" count={inGrid.length}>
                                {inGrid.map(m => renderMetric(m, cells))}
                              </PickerSection>
                              <PickerSection label="Available" count={available.length}>
                                {available.map(m => renderMetric(m, cells))}
                              </PickerSection>
                            </>
                          )}
                        </PasteScope>
                      );
                    })()}
                  </div>
                  <div>
                    <div className="mvx-admin-revisions__label" style={{ marginBottom: 10 }}>Dimensions</div>
                    <SearchInput
                      aria-label="Search dimensions"
                      placeholder="Search dimensions…"
                      value={dimFilter}
                      onChange={e => setDimFilter(e.target.value)}
                      style={{ marginBottom: 12 }}
                    />
                    {(dims as DevDimension[]).length === 0 ? (
                      <p className="mvx-admin-muted">No dimensions defined yet.</p>
                    ) : (() => {
                    const q = dimFilter.trim().toLowerCase();
                    const matches = (dims as DevDimension[]).filter(d => !q || d.name.toLowerCase().includes(q));
                    const renderDim = (d: DevDimension) => {
                      const included = view.dimension_ids.includes(d.id);
                      const hasHierarchy = d.members.some(m => m.parent_member_id);
                      const currentLevel = view.levels[d.id] ?? null;
                      // Compute max depth for dynamic level options
                      const maxDepth = d.members.reduce((mx, m) => {
                        let depth = 0, cur = m;
                        while (cur.parent_member_id) {
                          const parent = d.members.find(x => x.id === cur.parent_member_id);
                          if (!parent) break;
                          depth++; cur = parent;
                        }
                        return Math.max(mx, depth);
                      }, 0);
                      return (
                        <div key={d.id} style={{ marginBottom: 10 }}>
                          <Checkbox
                            checked={included}
                            onChange={() => toggleDim(d.id)}
                            label={<>{d.name} <span className="mvx-admin-muted">{d.members.length} members</span></>}
                          />
                          {included && hasHierarchy && (
                            <div style={{ marginLeft: 24, marginTop: 4, display: "flex", alignItems: "center", gap: 6 }}>
                              <span className="mvx-admin-muted">Show:</span>
                              <Select
                                aria-label={`Hierarchy level for ${d.name}`}
                                value={currentLevel === null ? "" : String(currentLevel)}
                                onChange={e => edit(dr => ({
                                  ...dr, levels: { ...dr.levels, [d.id]: e.target.value === "" ? null : parseInt(e.target.value) },
                                }))}
                              >
                                <option value="">All levels (hierarchy)</option>
                                <option value="0">Root only (level 0)</option>
                                {Array.from({ length: maxDepth }, (_, i) => i + 1).map(lv => (
                                  <option key={lv} value={String(lv)}>Level {lv} only</option>
                                ))}
                                <option value="-1">Leaves only</option>
                              </Select>
                            </div>
                          )}
                        </div>
                      );
                    };
                    const inGrid = matches.filter(d => view.dimension_ids.includes(d.id));
                    const available = matches.filter(d => !view.dimension_ids.includes(d.id));
                    return (
                      <>
                        <PickerSection label="In this grid" count={inGrid.length}>
                          {inGrid.map(renderDim)}
                        </PickerSection>
                        <PickerSection label="Available" count={available.length}>
                          {available.map(renderDim)}
                        </PickerSection>
                      </>
                    );
                    })()}
                  </div>
                </div>
              ); })()}
            </div>
          ))}
        </div>
      )}
      {confirmElement}
      {guardElement}
      {memberAsk && (
        <ValuesMemberDialog need={memberAsk.need} dims={dims as DevDimension[]}
          onDone={(m) => { memberAsk.resolve(m); setMemberAsk(null); }} />
      )}
      {saveNotes.length > 0 && (
        <InlineAlert tone="info">
          {saveNotes.map(n => <div key={n}>{n}</div>)}
        </InlineAlert>
      )}
      {valuesGrid && model && (() => {
        const g = grids.find(x => x.id === valuesGrid);
        return g ? <GridValuesDialog grid={g} metrics={model.metrics} dims={dims} open onClose={() => setValuesGrid(null)} /> : null;
      })()}
    </div>
  );
}
