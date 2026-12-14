import React, { useState } from "react";
import { IntegrationTemplatesPanel } from "./IntegrationTemplatesPanel";
import { ApiIntegrationSection } from "./api-integrations/ApiIntegrationSection";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Pencil, Trash2, Plus, FileSpreadsheet, Table2, Database, ClipboardList, Globe, FileDown, Columns3, Server, Scale } from "lucide-react";
import { api, type FormDef, type FormField as TableField, type DevMetric, type DevDimension, type GridDef, type FormMetricMapping, type FormRecordPosting, type RowCondition } from "../../api/client";
import { Field, TextInput, Select, FilterChip, Switch, Button, StatusBadge, SectionHeader, EmptyState, InlineAlert, useConfirm, Txt } from "../../ui";
import { ExcelImportSection, GoogleSheetsImportSection } from "./ImportWizard";
import { ExportSection } from "./ExportSection";
import { ReconcileTab } from "./ReconcileTab";

type IntegrationSource = "csv" | "google_sheets" | "rest_api" | "supabase" | "clickhouse" | "mysql" | "form_records" | "export" | "reconcile";

// ── Form Records Integration Section ─────────────────────────────────────────

const STATUS_OPTIONS = ["draft", "submitted", "approved", "rejected"];
const AGG_OPTIONS = ["sum", "replace", "average", "min", "max", "count", "last"];

function FormMappingEditor({
  forms,
  metrics,
  dims,
  grids,
  initial,
  onSave,
  onCancel,
}: {
  forms: FormDef[];
  metrics: DevMetric[];
  dims: DevDimension[];
  grids: GridDef[];
  initial?: Partial<FormMetricMapping>;
  onSave: (m: Omit<FormMetricMapping, "id">) => void;
  onCancel: () => void;
}) {
  const [formId, setFormId] = useState(initial?.form_id ?? "");
  const [gridId, setGridId] = useState(initial?.grid_id ?? "");
  const [name, setName] = useState(initial?.name ?? "");
  const [sourceField, setSourceField] = useState(initial?.source_field ?? "");
  const [targetMetricId, setTargetMetricId] = useState(initial?.target_metric_id ?? "");
  const [aggregation, setAggregation] = useState(initial?.aggregation ?? "sum");
  const [postingStatuses, setPostingStatuses] = useState<string[]>(initial?.posting_statuses ?? ["approved"]);
  const [dimMappings, setDimMappings] = useState<Record<string, string>>(initial?.dimension_mappings ?? {});
  const [livePosting, setLivePosting] = useState(initial?.live_posting ?? true);
  // The fields the target metric takes (crudapp.checkPostsSomething): a
  // number field; any field into a text metric; into a pick-list, a
  // dimension field of the pick-list's own dimension; any field when
  // counting records.
  const targetMetric = metrics.find(m => m.id === targetMetricId);
  const fieldFits = (f: TableField) => {
    if (targetMetric?.format === "picklist") {
      return f.type === "dimension" && !f.multiple && f.dimension_id === targetMetric.picklist_dimension_id;
    }
    return aggregation === "count" || targetMetric?.format === "text" || f.type === "number";
  };
  // "Only records where": the conditions a record meets to post — one
  // measure of a register that keeps several in a code column.
  const [rowFilter, setRowFilter] = useState<RowCondition[]>(initial?.row_filter ?? []);
  const setCondition = (i: number, c: RowCondition) => setRowFilter(prev => prev.map((x, j) => j === i ? c : x));

  const selectedForm = forms.find(f => f.id === formId);
  const formFields = selectedForm?.fields ?? [];

  // When a grid is selected, limit selectable metrics to those in that grid.
  const selectedGrid = grids.find(g => g.id === gridId);
  const gridMetricIds = selectedGrid?.metric_ids ?? null;
  const inputMetrics = metrics.filter(m =>
    m.is_input && (gridMetricIds === null || gridMetricIds.includes(m.id))
  );

  // Dimensions relevant to the selected grid (optional filter for UX clarity)
  const gridDimIds = selectedGrid?.dimension_ids ?? null;
  const relevantDims = dims.filter(d => gridDimIds === null || gridDimIds.includes(d.id));

  const toggleStatus = (s: string) =>
    setPostingStatuses(prev => prev.includes(s) ? prev.filter(x => x !== s) : [...prev, s]);

  return (
    <div className="mvx-panel" style={{ padding: 20, background: "var(--color-surface-subtle)" }}>
      <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12, marginBottom: 12 }}>
        <Field label="Integration name">
          <TextInput value={name} onChange={e => setName(e.target.value)}
            placeholder="e.g. HC Requests → hc_cost" />
        </Field>
        <Field label="Source table">
          <Select value={formId} onChange={e => { setFormId(e.target.value); setSourceField(""); setDimMappings({}); }}>
            <option value="">Select table…</option>
            {forms.map(f => <option key={f.id} value={f.id}>{f.label || f.name}</option>)}
          </Select>
        </Field>
      </div>

      {/* Grid selector — filters available metrics and dimensions */}
      <div style={{ marginBottom: 12 }}>
        <Field
          label="Target grid"
          description={selectedGrid
            ? `Grid has ${selectedGrid.metric_ids.length} metric(s) and ${selectedGrid.dimension_ids.length} dimension(s)`
            : "filters metrics and dimensions to those in this grid"}
        >
          <Select value={gridId} onChange={e => { setGridId(e.target.value); setTargetMetricId(""); }}>
            <option value="">— All metrics (no grid filter) —</option>
            {grids.map(g => <option key={g.id} value={g.id}>{g.name}</option>)}
          </Select>
        </Field>
      </div>

      <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12, marginBottom: 12 }}>
        <Field label="Source value field">
          <Select value={sourceField} onChange={e => setSourceField(e.target.value)}>
            <option value="">Select field…</option>
            {formFields.filter(fieldFits).map(f => (
              <option key={f.name} value={f.name}>{f.label || f.name}</option>
            ))}
          </Select>
        </Field>
        <Field
          label={selectedGrid ? `Target input metric (from ${selectedGrid.name})` : "Target input metric"}
          error={gridId && inputMetrics.length === 0 ? "No input metrics in selected grid" : undefined}
        >
          <Select value={targetMetricId} onChange={e => {
              setTargetMetricId(e.target.value);
              // A text or pick-list cell takes the latest record's, as the
              // server stores "sum" for one.
              const format = metrics.find(m => m.id === e.target.value)?.format;
              if ((format === "text" || format === "picklist") && aggregation === "sum") setAggregation("last");
            }}
            error={Boolean(gridId && !targetMetricId)}>
            <option value="">Select metric…</option>
            {inputMetrics.map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
          </Select>
        </Field>
      </div>

      <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12, marginBottom: 12 }}>
        <Field label="Aggregation">
          <Select value={aggregation} onChange={e => setAggregation(e.target.value)}>
            {AGG_OPTIONS.map(a => <option key={a} value={a}>{a}</option>)}
          </Select>
        </Field>
        {/* Statuses decide only in a table with a status field: elsewhere every record posts as it is saved. */}
        {!selectedForm || selectedForm.fields.some(f => f.type === "status") ? (
          <Field label="Post when status is">
            <div style={{ display: "flex", gap: 6, flexWrap: "wrap" }}>
              {STATUS_OPTIONS.map(s => (
                <FilterChip key={s} active={postingStatuses.includes(s)} onClick={() => toggleStatus(s)}>
                  {s}
                </FilterChip>
              ))}
            </div>
          </Field>
        ) : (
          <Field label="Posts">
            <p className="mvx-admin-muted" style={{ fontSize: 13, margin: 0 }}>
              Every record, as soon as it is saved: this table has no status field.
            </p>
          </Field>
        )}
      </div>

      {relevantDims.length > 0 && formFields.length > 0 && (
        <div style={{ marginBottom: 12 }}>
          <div style={{ fontSize: 13, fontWeight: 500, marginBottom: 6 }}>
            Dimension field mappings
            {selectedGrid && <span className="mvx-admin-muted" style={{ fontWeight: 400, marginLeft: 4 }}>(dimensions in {selectedGrid.name})</span>}
          </div>
          <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 8 }}>
            {relevantDims.map(d => (
              <label key={d.id} style={{ fontSize: 13, display: "flex", alignItems: "center", gap: 8 }}>
                <span style={{ minWidth: 100 }}>{d.name}</span>
                <Select
                  value={dimMappings[d.id] ?? ""}
                  onChange={e => {
                    const v = e.target.value;
                    setDimMappings(prev => v ? { ...prev, [d.id]: v } : Object.fromEntries(Object.entries(prev).filter(([k]) => k !== d.id)));
                  }}
                  style={{ flex: 1 }}
                >
                  <option value="">— skip —</option>
                  {formFields.filter(f => f.type === "dimension" || f.type === "text" || f.type === "select").map(f => (
                    <option key={f.name} value={f.name}>{f.label || f.name}</option>
                  ))}
                </Select>
              </label>
            ))}
          </div>
        </div>
      )}

      {formFields.length > 0 && (
        <div style={{ marginBottom: 12 }}>
          <div style={{ fontSize: 13, fontWeight: 500, marginBottom: 6 }}>
            Only records where
            <span className="mvx-admin-muted" style={{ fontWeight: 400, marginLeft: 4 }}>
              (none: every record posts; a register keeping several measures in a code column posts each into its own metric)
            </span>
          </div>
          {rowFilter.map((c, i) => {
            const negated = (c.is_not?.length ?? 0) > 0;
            const values = (negated ? c.is_not : c.is) ?? [];
            return (
              <div key={i} style={{ display: "flex", gap: 8, alignItems: "center", marginBottom: 6 }}>
                <Select aria-label="Field" value={c.field} onChange={e => setCondition(i, { ...c, field: e.target.value })} style={{ flex: 1 }}>
                  <option value="">Select field…</option>
                  {formFields.map(f => <option key={f.name} value={f.name}>{f.label || f.name}</option>)}
                </Select>
                <Select aria-label="Condition" value={negated ? "is_not" : "is"} style={{ width: 120 }}
                  onChange={e => setCondition(i, e.target.value === "is_not" ? { field: c.field, is_not: values } : { field: c.field, is: values })}>
                  <option value="is">is one of</option>
                  <option value="is_not">is none of</option>
                </Select>
                <TextInput aria-label="Values" value={values.join(", ")} placeholder="e.g. Produced tonnes"
                  style={{ flex: 2 }}
                  onChange={e => {
                    const list = e.target.value.split(",").map(v => v.trim()).filter(Boolean);
                    setCondition(i, negated ? { field: c.field, is_not: list } : { field: c.field, is: list });
                  }} />
                <Button onClick={() => setRowFilter(prev => prev.filter((_, j) => j !== i))}>Remove</Button>
              </div>
            );
          })}
          <Button onClick={() => setRowFilter(prev => [...prev, { field: "", is: [] }])}>Add a condition</Button>
        </div>
      )}

      <div style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 13, marginBottom: 12 }}>
        <Switch checked={livePosting} onChange={setLivePosting} aria-label="Live update" />
        <span style={{ fontWeight: 500 }}>Live update</span>
        <span className="mvx-admin-muted">— post records as they are saved or change status</span>
      </div>

      <div className="mvx-admin-inline-form">
        <Button
          variant="primary"
          disabled={!name || !formId || !sourceField || !targetMetricId}
          onClick={() => {
            if (!name || !formId || !sourceField || !targetMetricId) return;
            onSave({ form_id: formId, grid_id: gridId || undefined, name,
              source_field: sourceField, target_metric_id: targetMetricId,
              aggregation, posting_statuses: postingStatuses, dimension_mappings: dimMappings,
              live_posting: livePosting,
              row_filter: rowFilter.filter(c => c.field && ((c.is?.length ?? 0) > 0 || (c.is_not?.length ?? 0) > 0)) });
          }}
        >
          Save
        </Button>
        <Button onClick={onCancel}>Cancel</Button>
      </div>
    </div>
  );
}

function FormMappingCard({
  mapping,
  forms,
  metrics,
  dims,
  grids,
  onDelete,
  onSave,
}: {
  mapping: FormMetricMapping;
  forms: FormDef[];
  metrics: DevMetric[];
  dims: DevDimension[];
  grids: GridDef[];
  onDelete: () => void;
  onSave: (m: Omit<FormMetricMapping, "id">) => void;
}) {
  const qc = useQueryClient();
  const [editing, setEditing] = useState(false);
  const [previews, setPreviews] = useState<FormRecordPosting[] | null>(null);
  const [backfillMsg, setBackfillMsg] = useState("");

  const form = forms.find(f => f.id === mapping.form_id);
  const metric = metrics.find(m => m.id === mapping.target_metric_id);
  const grid = grids.find(g => g.id === mapping.grid_id);

  const doBackfill = async () => {
    setBackfillMsg("Running…");
    try {
      const res = await api.backfillFormMapping(mapping.id);
      const skipped = res.postings_skipped ?? 0;
      setBackfillMsg(skipped
        ? `Done — ${res.records_processed} record(s) processed; ${skipped} posting(s) not made: ${res.skipped_reasons?.[0]?.reason ?? "kept out"}`
        : `Done — ${res.records_processed} record(s) processed`);
      qc.invalidateQueries({ queryKey: ["form-mappings"] });
    } catch {
      setBackfillMsg("Backfill failed");
    }
  };

  const loadPreview = async () => {
    if (previews) { setPreviews(null); return; }
    const p = await api.previewFormMapping(mapping.id);
    setPreviews(p);
  };

  if (editing) {
    return (
      <FormMappingEditor
        forms={forms} metrics={metrics} dims={dims} grids={grids}
        initial={mapping}
        onSave={m => { onSave(m); setEditing(false); }}
        onCancel={() => setEditing(false)}
      />
    );
  }

  return (
    <div className="mvx-panel" style={{ padding: 16 }}>
      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "flex-start", gap: 12 }}>
        <div>
          <div style={{ fontWeight: 600, fontSize: 14, marginBottom: 4, display: "flex", alignItems: "center", gap: 8 }}>
            {mapping.name}
            {grid && <StatusBadge tone="success">Grid: {grid.name}</StatusBadge>}
          </div>
          <div className="mvx-admin-muted">
            <span style={{ marginRight: 12 }}>Table: <b>{form?.label || form?.name || mapping.form_id.slice(0, 8)}</b></span>
            <span style={{ marginRight: 12 }}>Field: <b>{mapping.source_field}</b></span>
            <span style={{ marginRight: 12 }}>→ Metric: <b>{metric?.name || mapping.target_metric_id.slice(0, 8)}</b></span>
            <span style={{ marginRight: 12 }}>→ <Txt>{grid ? <><b>{grid.name}</b> grid</> : "all grids using this metric"}</Txt></span>
            <span>Agg: <b>{mapping.aggregation}</b></span>
          </div>
          {(mapping.row_filter?.length ?? 0) > 0 && (
            <div className="mvx-admin-muted" style={{ marginTop: 4 }}>
              Only records where{" "}
              {(mapping.row_filter ?? []).map((c, i) => (
                <span key={i}><Txt>{i > 0 ? " and " : ""}</Txt><b>{c.field}</b> <Txt>{c.is_not?.length ? "is none of" : "is"}</Txt> <b>{(c.is_not?.length ? c.is_not : c.is ?? []).join(", ")}</b></span>
              ))}
            </div>
          )}
          <div className="mvx-admin-muted" style={{ marginTop: 4, display: "flex", alignItems: "center", gap: 10, flexWrap: "wrap" }}>
            {form && !form.fields.some(f => f.type === "status") ? (
              <span>Posts every record as it is saved</span>
            ) : (
              <span style={{ display: "inline-flex", alignItems: "center", gap: 4 }}>
                Posts when:
                {mapping.posting_statuses.map(s => <StatusBadge key={s} tone="brand">{s}</StatusBadge>)}
              </span>
            )}
            <StatusBadge tone={mapping.live_posting ? "success" : "neutral"}>
              {mapping.live_posting ? "live update on" : "live update off"}
            </StatusBadge>
          </div>
        </div>
        <div className="mvx-admin-inline-form" style={{ flexWrap: "nowrap" }}>
          <Button size="sm" onClick={loadPreview}>{previews ? "Hide" : "Preview"}</Button>
          <Button size="sm" onClick={doBackfill}>Backfill</Button>
          <Button size="sm" variant="ghost" leadingIcon={<Pencil size={13} />} onClick={() => setEditing(true)}>Edit</Button>
          <Button size="sm" variant="dangerSecondary" leadingIcon={<Trash2 size={13} />} onClick={onDelete}>Delete</Button>
        </div>
      </div>
      {backfillMsg && <div style={{ fontSize: 12, color: "var(--color-success)", marginTop: 8 }}>{backfillMsg}</div>}
      {previews !== null && (
        <div className="mvx-table-wrap" style={{ marginTop: 12 }}>
          {previews.length === 0 ? (
            <div className="mvx-admin-muted">No postings yet.</div>
          ) : (
            <table className="mvx-table mvx-table--compact">
              <thead>
                <tr>
                  {["Record ID", "Revision", "Dimensions", "Value", "Posted at"].map(h => (
                    <th key={h}>{h}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {previews.map((p, i) => (
                  <tr key={i}>
                    <td className="mvx-admin-mono">{p.form_record_id.slice(0, 8)}</td>
                    <td className="mvx-admin-mono">{p.revision_id?.slice(0, 8) ?? "—"}</td>
                    <td className="mvx-admin-mono">
                      {Object.entries(p.dim_members ?? {}).map(([k, v]) => `${k.slice(0, 6)}:${v}`).join(", ") || "—"}
                    </td>
                    <td style={{ fontWeight: 500 }}>{p.posted_value ?? "—"}</td>
                    <td className="mvx-admin-muted">{p.posted_at ? new Date(p.posted_at).toLocaleString() : "—"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}
    </div>
  );
}

function FormRecordsSection({ revisionId }: { revisionId?: string }) {
  const qc = useQueryClient();
  const [showNew, setShowNew] = useState(false);

  // Everything the section lists is the working revision's (O204): without
  // it the server took the X-Model-Id or default model, and a model built
  // beside another listed the other's tables, metrics and grids.
  const { data: mappings = [] } = useQuery({ queryKey: ["form-mappings", revisionId], queryFn: () => api.listFormMappings(revisionId) });
  const { data: forms = [] } = useQuery({ queryKey: ["forms", revisionId], queryFn: () => api.listForms(revisionId) });
  const { data: model } = useQuery({ queryKey: ["dev-model", revisionId], queryFn: () => api.getDevModel(revisionId) });
  const { data: dims = [] } = useQuery({ queryKey: ["dev-dimensions-all", revisionId], queryFn: () => api.getDevDimensions(revisionId) });
  const { data: gridsRaw = [] } = useQuery({ queryKey: ["dev-grids", revisionId], queryFn: () => api.listGrids(revisionId) });
  // Deduplicate by name — same grid may exist in multiple revisions.
  const grids = gridsRaw.filter((g, i, arr) => arr.findIndex(x => x.name === g.name) === i);

  const metrics: DevMetric[] = model?.metrics ?? [];
  const inv = () => qc.invalidateQueries({ queryKey: ["form-mappings"] });
  const { confirm, confirmElement } = useConfirm();

  // A metric records feed shows its records only: the values typed into it
  // before are set aside, and the answer says how many.
  const [setAside, setSetAside] = useState<string | null>(null);
  const noteSetAside = (m: Omit<FormMetricMapping, "id">, n?: number) => {
    if (!n) return;
    const metric = metrics.find(x => x.id === m.target_metric_id);
    const name = metric?.label || metric?.name || "the metric";
    setSetAside(`${n} typed value${n === 1 ? "" : "s"} of ${name} ${n === 1 ? "is" : "are"} set aside: it now shows its records only. Metrics › Clear values removes them.`);
  };

  const doCreate = async (m: Omit<FormMetricMapping, "id">) => {
    const res = await api.createFormMapping(m);
    setShowNew(false);
    noteSetAside(m, res.typed_set_aside);
    inv();
  };

  const doUpdate = async (id: string, m: Omit<FormMetricMapping, "id">) => {
    const res = await api.updateFormMapping(id, m);
    noteSetAside(m, res.typed_set_aside);
    inv();
  };

  const doDelete = (id: string) => {
    confirm({
      title: "Delete integration?",
      body: "This removes the table-to-metric mapping and stops future postings.",
      confirmLabel: "Delete integration",
      onConfirm: async () => { await api.deleteFormMapping(id); inv(); },
    });
  };

  return (
    <div>
      <SectionHeader
        title="Records → Metrics"
        subtitle="Post the records of a table to input metrics with aggregation rules. In a table with a status field, only records in the posting statuses post."
        actions={
          <Button variant="primary" leadingIcon={<Plus size={14} />} onClick={() => setShowNew(true)}>
            New integration
          </Button>
        }
      />

      {setAside && (
        <div style={{ marginBottom: 16 }} data-testid="typed-set-aside">
          <InlineAlert tone="info">{setAside}</InlineAlert>
        </div>
      )}

      {showNew && (
        <div style={{ marginBottom: 16 }}>
          <FormMappingEditor
            forms={forms} metrics={metrics} dims={dims} grids={grids}
            onSave={doCreate}
            onCancel={() => setShowNew(false)}
          />
        </div>
      )}

      {mappings.length === 0 && !showNew && (
        <EmptyState label="No table integrations yet. Create one to post the values of a table's records to input metrics." />
      )}

      <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
        {mappings.map(m => (
          <FormMappingCard
            key={m.id}
            mapping={m}
            forms={forms}
            metrics={metrics}
            dims={dims}
            grids={grids}
            onDelete={() => doDelete(m.id)}
            onSave={upd => doUpdate(m.id, upd)}
          />
        ))}
      </div>
      {confirmElement}
    </div>
  );
}

// ── Excel/CSV Integrations Tab ─────────────────────────────────────────────────

export function IntegrationsTab({ revisionId }: { revisionId?: string } = {}) {
  const [activeSource, setActiveSource] = useState<IntegrationSource>("csv");

  const sources: { id: IntegrationSource; icon: React.ReactNode; title: string; description: string; available: boolean }[] = [
    {
      id: "csv",
      icon: <FileSpreadsheet size={24} />,
      title: "Excel / CSV Import",
      description: "Upload .xlsx or .csv files, map columns, validate, and commit data.",
      available: true,
    },
    {
      id: "google_sheets",
      icon: <Table2 size={24} />,
      title: "Google Sheets",
      description: "Paste a link-shared sheet URL, map columns, and re-sync on demand.",
      available: true,
    },
    {
      id: "rest_api",
      icon: <Globe size={24} />,
      title: "REST API",
      description: "Connect a JSON API, an SFTP file or another model's grid, map data, and run or schedule syncs.",
      available: true,
    },
    {
      id: "supabase",
      icon: <Database size={24} />,
      title: "Supabase",
      description: "Import data directly from a Supabase table or view.",
      available: false,
    },
    {
      id: "clickhouse",
      icon: <Columns3 size={24} />,
      title: "ClickHouse",
      description: "Import data directly from a ClickHouse table or query.",
      available: false,
    },
    {
      id: "mysql",
      icon: <Server size={24} />,
      title: "MySQL",
      description: "Import data directly from a MySQL table or view.",
      available: false,
    },
    {
      id: "form_records",
      icon: <ClipboardList size={24} />,
      title: "Records",
      description: "Post the records of a table to input metrics.",
      available: true,
    },
    {
      id: "export",
      icon: <FileDown size={24} />,
      title: "Data Export",
      description: "Download a grid's values as CSV, Excel or JSON in a fixed format.",
      available: true,
    },
    {
      id: "reconcile",
      icon: <Scale size={24} />,
      title: "Workbook reconciliation",
      description: "Compare the workbook this revision rebuilds with the model, cell by cell and scenario by scenario.",
      available: true,
    },
  ];

  return (
    <div>
      {/* Source tiles */}
      <div className="mvx-source-tiles">
        {sources.map(src => (
          <button
            key={src.id}
            type="button"
            disabled={!src.available}
            onClick={() => src.available && setActiveSource(src.id)}
            className={["mvx-source-tile", activeSource === src.id ? "mvx-source-tile--active" : ""].filter(Boolean).join(" ")}
          >
            <div className="mvx-source-tile__icon">{src.icon}</div>
            <div className="mvx-source-tile__title">{src.title}</div>
            <div className="mvx-source-tile__description">{src.description}</div>
            {!src.available && <StatusBadge className="mvx-source-tile__badge">Coming soon</StatusBadge>}
          </button>
        ))}
      </div>

      {/* Source content */}
      {activeSource === "csv" && <ExcelImportSection revisionId={revisionId} />}

      {activeSource === "google_sheets" && <GoogleSheetsImportSection revisionId={revisionId} />}

      {activeSource === "rest_api" && <ApiIntegrationSection revisionId={revisionId} />}

      {activeSource === "supabase" && (
        <EmptyState label="Supabase integration is coming soon — import data directly from a Supabase table or view." />
      )}

      {activeSource === "form_records" && <FormRecordsSection revisionId={revisionId} />}

      {activeSource === "export" && <ExportSection revisionId={revisionId} />}

      {activeSource === "reconcile" && <ReconcileTab revisionId={revisionId} />}

      <IntegrationTemplatesPanel revisionId={revisionId} />
    </div>
  );
}
