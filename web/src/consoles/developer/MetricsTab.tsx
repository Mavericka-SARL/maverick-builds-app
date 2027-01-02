import { useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { invalidateModelData } from "../modelDataQueries";
import { Plus, X, Pencil, Trash2, Check, AlertTriangle, Sigma } from "lucide-react";
import { api, type DevModel, type DevMetric, type TimeSummary, type HighlightRule, type ClosedRule, type InputRules, type TotalRule, type RowStyle, TIME_SUMMARIES } from "../../api/client";
import { HighlightRulesEditor } from "./HighlightRulesEditor";
import { ClosedRulesEditor } from "./ClosedRulesEditor";
import { InputRulesEditor } from "./InputRulesEditor";
import { TotalRulesEditor } from "./TotalRulesEditor";
import { SaveWarnings } from "./ModelCheckTab";
import { showSaveWarnings } from "./saveWarnings";
import { Toolbar, ToolbarGroup, SearchInput, useUnsavedGuard, EmptyState, Button, TextInput, Select, NumberInput, StatusBadge, IconButton, useConfirm, Field, SegmentedControl, FilterChip, TagInput, TagFilter, Txt } from "../../ui";

// Time summary (how a metric totals ACROSS its time dimension) is only
// meaningful for a metric on a grid that carries a time dimension, so the
// selector is shown only there. Computed once per tab from the revision's
// grids and dimensions: metric id → true when its grid has a time dimension.
function useTimeDimensionedMetrics(revisionId?: string): Set<string> {
  const { data: grids = [] } = useQuery({ queryKey: ["dev-grids", revisionId], queryFn: () => api.listGrids(revisionId) });
  const { data: dims = [] } = useQuery({ queryKey: ["dev-dimensions", revisionId], queryFn: () => api.getDevDimensions(revisionId) });
  const timeDimIDs = new Set(dims.filter(d => d.dimension_type === "time").map(d => d.id));
  const out = new Set<string>();
  for (const g of grids) {
    if (g.dimension_ids.some(id => timeDimIDs.has(id))) for (const mid of g.metric_ids) out.add(mid);
  }
  return out;
}

const TIME_SUMMARY_HELP: Record<TimeSummary, string> = {
  sum: "flows — revenue, cost, units — add up over periods",
  average: "rates — the mean over every period, an empty period counting as 0",
  min: "the smallest period value",
  max: "the largest period value",
  first: "an opening balance: the first period's value",
  last: "a closing balance: the last period's value",
  none: "a time total is meaningless for this metric and is not shown",
};

function TimeSummarySelect({ value, onChange, width = 130 }: { value: TimeSummary; onChange: (v: TimeSummary) => void; width?: number }) {
  return (
    <Select value={value} onChange={(e) => onChange(e.target.value as TimeSummary)} style={{ width }} aria-label="Time summary"
      title={`Time summary: ${TIME_SUMMARY_HELP[value]}`}>
      {TIME_SUMMARIES.map(t => <option key={t} value={t}>{t === "sum" ? "Time: sum" : `Time: ${t}`}</option>)}
    </Select>
  );
}

function fmtBadge(format: string, decimals: number, currency: string): string {
  switch (format) {
    case "percentage": return decimals > 0 ? `%.${decimals}` : "%";
    case "currency":   return `${currency || "$"}${decimals > 0 ? `.${decimals}` : ""}`;
    case "boolean":    return "Y/N";
    case "text":       return "TXT";
    case "picklist":   return "LIST";
    case "date":       return "DATE";
    default:           return decimals > 0 ? `#.${decimals}` : "#";
  }
}

/**
 * The two operands for agg_rule "rate" — Anaplan's Ratio summary. The total
 * becomes numerator ÷ denominator, taken from two other metrics rather than
 * from this metric's own member values, which is what lets a ratio work on an
 * input metric: a price typed per product totals as revenue ÷ volume, never as
 * a sum or a mean of the prices.
 *
 * The metric being edited is excluded from both lists — dividing by itself, or
 * feeding its own total back in, is what the server rejects.
 */
function RatioOperands({
  metrics, selfId, numeratorId, denominatorId, onNumerator, onDenominator,
}: {
  metrics: DevMetric[];
  selfId?: string;
  numeratorId: string;
  denominatorId: string;
  onNumerator: (id: string) => void;
  onDenominator: (id: string) => void;
}) {
  const options = metrics.filter(m => m.id !== selfId);
  const render = (m: DevMetric) => <option key={m.id} value={m.id}>{m.label || m.name}</option>;
  return (
    <>
      <Field label="Numerator">
        <Select value={numeratorId} onChange={e => onNumerator(e.target.value)} aria-label="Ratio numerator">
          <option value="">Select a metric…</option>
          {options.map(render)}
        </Select>
      </Field>
      <Field label="Denominator" description="total = numerator ÷ denominator">
        <Select value={denominatorId} onChange={e => onDenominator(e.target.value)} aria-label="Ratio denominator">
          <option value="">Select a metric…</option>
          {options.map(render)}
        </Select>
      </Field>
    </>
  );
}

// Aggregation rules as a person reads them, in the type column.
const AGG_WORD: Record<string, string> = { sum: "Sum", average: "Average", count: "Count", min: "Min", max: "Max", none: "No total", formula: "Formula", rate: "Rate", first: "First", last: "Last" };

export function MetricsTab({ model, revisionId }: { model: DevModel; revisionId?: string }) {
  const timeMetrics = useTimeDimensionedMetrics(revisionId);
  // Same query key as useTimeDimensionedMetrics, so this reads the cache.
  const { data: revisionDims = [] } = useQuery({ queryKey: ["dev-dimensions", revisionId], queryFn: () => api.getDevDimensions(revisionId) });
  const dimNames = revisionDims.map(d => d.name);
  const [showAdd, setShowAdd] = useState(false);
  // The metric edited, in the side panel beside the catalogue (target UI
  // proposal of 2026-12-16: "keep the catalog visible while a right-side
  // inspector edits the selected metric"). One at a time; a row's unsaved
  // edits stay with it when another is opened.
  const [editingId, setEditingId] = useState<string | null>(null);
  const [inspector, setInspector] = useState<HTMLElement | null>(null);
  const [search, setSearch] = useState("");
  const [filterTag, setFilterTag] = useState<string | null>(null);
  const allTags = useMemo(() => [...new Set(model.metrics.flatMap(m => m.tags ?? []))].sort(), [model.metrics]);
  const toggleTag = (t: string) => setFilterTag(cur => cur === t ? null : t);

  const q = search.trim().toLowerCase();
  const match = (m: DevMetric) =>
    (!filterTag || (m.tags ?? []).includes(filterTag)) && (
      !q ||
      m.name.toLowerCase().includes(q) ||
      m.label?.toLowerCase().includes(q) ||
      m.formula?.toLowerCase().includes(q) ||
      (m.tags ?? []).some(t => t.includes(q)));
  const filtering = !!q || !!filterTag;

  const inputs = model.metrics.filter((m) => m.is_input && match(m));
  const calcs = model.metrics.filter((m) => !m.is_input && match(m));
  const allInputs = model.metrics.filter((m) => m.is_input);
  const allCalcs = model.metrics.filter((m) => !m.is_input);

  return (
    <div>
      <SaveWarnings />
      {/* Search first, then filters and the count; creating is the header
          action (target UI proposal of 2026-12-16). The application and
          model are the context bar's: not repeated here. */}
      <Toolbar className="mvx-toolbar--spaced">
        <ToolbarGroup>
          <SearchInput
            placeholder="Search metrics…"
            value={search}
            onChange={e => setSearch(e.target.value)}
            width={240}
          />
          <TagFilter tags={allTags} active={filterTag} onChange={setFilterTag} />
          <span className="mvx-admin-muted" role="status">
            {filtering
              ? `${inputs.length + calcs.length} of ${allInputs.length + allCalcs.length} metrics`
              : `${allInputs.length} input · ${allCalcs.length} calculated`}
          </span>
        </ToolbarGroup>
        <ToolbarGroup align="end">
          <Button
            variant={showAdd ? "ghost" : "primary"}
            leadingIcon={showAdd ? undefined : <Plus size={14} />}
            onClick={() => setShowAdd((v) => !v)}
          >
            {showAdd ? "Cancel" : "Add metric"}
          </Button>
        </ToolbarGroup>
      </Toolbar>
      {showAdd && (
        <div className="mvx-metrics-add">
          <AddMetricForm model={model} revisionId={revisionId} onSuccess={() => setShowAdd(false)} />
        </div>
      )}

      {/* First use: what a metric is for, and the way to the first one. */}
      {model.metrics.length === 0 && !showAdd && (
        <EmptyState icon={<Sigma size={28} />} title="No metrics yet"
          label="A metric is a figure the model plans or calculates: an input people enter, or a formula over other metrics."
          action="Add the first metric" onAction={() => setShowAdd(true)} />
      )}

      {model.metrics.length > 0 && (
      <div className={["mvx-metrics-layout", editingId ? "mvx-metrics-layout--inspecting" : ""].filter(Boolean).join(" ")}>
      <div className="mvx-metrics-layout__list">
      <div className="mvx-table-wrap">
        <table className="mvx-table">
          <thead>
            <tr>
              <th style={{ width: "28%", minWidth: 240 }}>Metric</th>
              <th style={{ width: 200 }}>Type / format</th>
              <th>Formula / Dependencies</th>
              <th className="mvx-metrics-col--used">Used by</th>
              <th style={{ width: 80 }}>Actions</th>
            </tr>
          </thead>
          <tbody>
            {inputs.map((m) => <MetricRow key={m.id} m={m} modelId={model.model_id} percentFractions={model.percent_mode === "fractions"} allMetrics={model.metrics} dimNames={dimNames} dims={revisionDims} onTimeGrid={timeMetrics.has(m.id)} activeTag={filterTag} onTagClick={toggleTag}
              editing={editingId === m.id} onEditingChange={(on) => setEditingId(on ? m.id : null)} inspector={inspector} />)}
            {inputs.length > 0 && calcs.length > 0 && (
              <tr><td colSpan={5} className="mvx-table__group-row">Calculated</td></tr>
            )}
            {calcs.map((m) => <MetricRow key={m.id} m={m} modelId={model.model_id} percentFractions={model.percent_mode === "fractions"} allMetrics={model.metrics} dimNames={dimNames} dims={revisionDims} onTimeGrid={timeMetrics.has(m.id)} activeTag={filterTag} onTagClick={toggleTag}
              editing={editingId === m.id} onEditingChange={(on) => setEditingId(on ? m.id : null)} inspector={inspector} />)}
            {inputs.length === 0 && calcs.length === 0 && filtering && (
              <tr><td colSpan={5} style={{ padding: 20, textAlign: "center" }} className="mvx-admin-muted">
                {q ? `No metrics match "${search.trim()}"${filterTag ? ` with tag "${filterTag}"` : ""}` : `No metrics have tag "${filterTag}"`}
              </td></tr>
            )}
          </tbody>
        </table>
      </div>
      </div>
      {editingId && <aside ref={setInspector} className="mvx-metric-inspector" aria-label="Edit metric" />}
      </div>
      )}
    </div>
  );
}

type RecalcRow = { revision_id: string; metric: string; value: number | null };

// useUnknownFormulaNames lists the names in a formula that are neither a
// metric nor a dimension of the revision, from the server's own parser
// (/api/formula/refs: plain and {name} references, keyword arguments left
// out), matched regardless of case as the save matches them. A formula may
// name dimensions too (`region = "EMEA"`, LOOKUP's dimension arguments). It
// is only a hint and never blocks saving: the server validates on save and
// its 400 message is shown — blocking once made every formula that mentions a
// dimension impossible to edit.
function useUnknownFormulaNames(formula: string, metricNames: string[], dimNames: string[], enabled: boolean): string[] {
  const { data } = useQuery({
    queryKey: ["formula-refs", formula],
    queryFn: () => api.formulaRefs(formula),
    enabled: enabled && formula.trim() !== "",
    staleTime: Infinity,
  });
  const known = new Set([...metricNames, ...dimNames].map(n => n.toLowerCase()));
  return (data?.refs ?? []).filter(ref => !known.has(ref.toLowerCase()));
}

function MetricRow({ m, modelId, percentFractions, allMetrics, dimNames, dims, onTimeGrid, activeTag, onTagClick, editing, onEditingChange, inspector }: {
  m: DevMetric;
  modelId: string;
  /** The model holds percentages as fractions (0.25 is 25%, migration 208). */
  percentFractions: boolean;
  allMetrics: DevMetric[];
  dimNames: string[];
  dims: { id: string; name: string; dimension_type?: string; agg_rule?: string }[];
  onTimeGrid: boolean;
  activeTag: string | null;
  onTagClick: (tag: string) => void;
  /** This metric is the one in the side panel. */
  editing: boolean;
  onEditingChange: (on: boolean) => void;
  /** The side panel the editor is drawn in. */
  inspector: HTMLElement | null;
}) {
  const qc = useQueryClient();
  const rowRef = useRef<HTMLTableRowElement>(null);
  // Closing the panel gives focus back to the row's Edit button.
  // A field changed in the panel: changing page asks first (leaveGuard).
  const [touched, setTouched] = useState(false);
  const setEditing = (on: boolean) => {
    setTouched(false);
    onEditingChange(on);
    if (!on) window.setTimeout(() => rowRef.current?.querySelector<HTMLElement>('button[aria-label^="Edit metric"]')?.focus(), 0);
  };
  // Opening it moves focus to its first field.
  useEffect(() => {
    if (editing && inspector) inspector.querySelector<HTMLElement>("input, select, textarea")?.focus();
  }, [editing, inspector]);
  const [name, setName] = useState(m.name);
  const [label, setLabel] = useState(m.label_set ? m.label : "");
  const [formula, setFormula] = useState(m.formula ?? "");
  const [aggRule, setAggRule] = useState(m.agg_rule ?? "sum");
  const [timeSummary, setTimeSummary] = useState<TimeSummary>(m.time_summary ?? "sum");
  const [numeratorId, setNumeratorId] = useState(m.agg_numerator_metric_id ?? "");
  const [denominatorId, setDenominatorId] = useState(m.agg_denominator_metric_id ?? "");
  const [format, setFormat] = useState(m.format ?? "number");
  const [formatDecimals, setFormatDecimals] = useState(m.format_decimals ?? 0);
  const [formatCurrency, setFormatCurrency] = useState(m.format_currency ?? "$");
  const [picklistDim, setPicklistDim] = useState(m.picklist_dimension_id ?? "");
  const [allowParents, setAllowParents] = useState(!!m.picklist_allow_parents);
  // Input or calculated: switching keeps the metric's id and the formulas
  // naming it (a total the workbook types in; a typed figure now derived).
  const [isInput, setIsInput] = useState(m.is_input);
  const [tags, setTags] = useState<string[]>(m.tags ?? []);
  const [highlightRules, setHighlightRules] = useState<HighlightRule[]>(m.highlight_rules ?? []);
  const [closedRules, setClosedRules] = useState<ClosedRule[]>(m.closed_when ?? []);
  const [inputRules, setInputRules] = useState<InputRules>(m.input_rules ?? {});
  // A rule's threshold on a percentage of a model holding fractions is shown
  // and typed in percent (25), stored as the cells are (0.25; migration 208).
  const pctScale = (metric?: string): number => {
    const tested = metric ? allMetrics.find(x => x.name.toLowerCase() === metric.toLowerCase())?.format : format;
    return percentFractions && tested === "percentage" ? 100 : 1;
  };
  const [dimensionRules, setDimensionRules] = useState<Record<string, TotalRule>>(m.dimension_rules ?? {});
  const dimensionRulesChanged = JSON.stringify(dimensionRules) !== JSON.stringify(m.dimension_rules ?? {});
  const [rowStyle, setRowStyle] = useState<RowStyle>(m.row_style ?? "");
  const [approvalWatch, setApprovalWatch] = useState(m.approval_watch !== false);
  const [blankAsZero, setBlankAsZero] = useState(m.blank_as_zero === true);
  const [recalcResults, setRecalcResults] = useState<RecalcRow[] | null>(null);
  // The recalc reports revision ids; the banner names them. Fetched only
  // while a banner is showing, for this metric's own model.
  const { data: modelRevisions = [] } = useQuery({
    queryKey: ["dev-revisions", modelId],
    queryFn: () => api.getDevRevisions(modelId),
    enabled: !!recalcResults && !!modelId,
  });
  const revisionLabel = (id: string) => modelRevisions.find(r => r.id === id)?.name ?? id.slice(0, 8);

  const invalidRefs = useUnknownFormulaNames(formula, allMetrics.map(x => x.name), dimNames, !isInput);
  const isPicklist = format === "picklist";
  // A text input holds notes: never totalled, across members or time.
  const isNotes = format === "text" && isInput;
  const isCalcText = format === "text" && !isInput;
  // Input rules bound a number: a number, percentage or currency input's.
  const takesInputRules = isInput && (format === "number" || format === "percentage" || format === "currency");
  const canSave = name.trim() !== "" && (isInput || formula.trim() !== "") && (!isPicklist || picklistDim !== "");
  const kindChanged = isInput !== m.is_input;

  const update = useMutation({
    mutationFn: (opts?: { dropValues?: boolean }) => api.updateMetric(m.id, {
      name, label, formula: isInput ? "" : formula,
      ...(kindChanged ? { is_input: isInput, drop_values: !!opts?.dropValues } : {}),
      // A pick-list never totals: "none", or "formula" for a calculated one.
      // Dates are never added up: Sum becomes None (no total).
      agg_rule: isNotes || ((isPicklist || isCalcText) && aggRule !== "formula") || (format === "date" && (aggRule === "sum" || aggRule === "rate")) ? "none" : aggRule,
      agg_numerator_metric_id: aggRule === "rate" ? numeratorId : "",
      agg_denominator_metric_id: aggRule === "rate" ? denominatorId : "",
      format, format_decimals: formatDecimals, format_currency: formatCurrency,
      time_summary: isPicklist || isNotes || isCalcText || (format === "date" && timeSummary === "sum") ? "none" : timeSummary, tags,
      picklist_dimension_id: isPicklist ? picklistDim : "",
      picklist_allow_parents: isPicklist ? allowParents : false,
      highlight_rules: highlightRules,
      row_style: rowStyle,
      approval_watch: approvalWatch,
      ...(isInput ? { closed_when: closedRules, blank_as_zero: blankAsZero } : {}),
      // Left out for any other metric: the server drops rules that no
      // longer apply.
      ...(takesInputRules ? { input_rules: inputRules } : {}),
      // Sent when changed: it moves the metric's totals (a recalculation).
      ...(dimensionRulesChanged ? { dimension_rules: dimensionRules } : {}),
    }),
    onSuccess: (data) => {
      qc.invalidateQueries({ queryKey: ["dev-model"] });
      invalidateModelData(qc);
      setEditing(false);
      if (data.recalc && data.recalc.length > 0) setRecalcResults(data.recalc);
      showSaveWarnings(qc, data.warnings);
    },
    // An input holding values becomes calculated only once they may go.
    onError: (err) => {
      if (kindChanged && !isInput && /drop_values/.test((err as Error).message)) {
        confirm({
          title: "Drop its values?",
          body: `"${m.name}" holds typed values. Calculated from now on, it drops them (the cell history keeps them).`,
          confirmLabel: "Drop values and calculate", onConfirm: () => update.mutate({ dropValues: true }),
        });
      }
    },
  });
  useUnsavedGuard(editing && touched, {
    what: `the metric ${m.label || m.name}`,
    save: () => update.mutateAsync({}).then(() => true, () => false),
  });
  // The metrics reading this one, when every one of them is known: they can
  // be deleted together with it (refused only while a metric outside them
  // reads one — a cycle of copies goes in one delete).
  const readerIds = m.depended_by
    .map(name => allMetrics.find(o => o.name === name)?.id)
    .filter((id): id is string => !!id);
  const del = useMutation({
    mutationFn: (withIds: string[]) => api.deleteMetric(m.id, withIds),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["dev-model"] }),
  });
  const { confirm, confirmElement } = useConfirm();

  const resultsBanner = recalcResults && (
    <tr style={{ background: "var(--color-success-bg)" }}>
      <td colSpan={5} style={{ padding: "8px 12px" }}>
        <div style={{ display: "flex", alignItems: "flex-start", gap: 12 }}>
          <span style={{ color: "var(--color-live)", fontWeight: 600, fontSize: 12, whiteSpace: "nowrap" }}>Recalc results</span>
          <div style={{ display: "flex", flexDirection: "column", gap: 2, flex: 1 }}>
            {recalcResults.map((r, i) => (
              <span key={i} className="mvx-admin-mono">
                {revisionLabel(r.revision_id)} → <strong>{r.metric}</strong> = {r.value != null ? r.value.toLocaleString() : "—"}
              </span>
            ))}
          </div>
          <IconButton aria-label="Dismiss recalc results" size={24} onClick={() => setRecalcResults(null)}>
            <X size={13} />
          </IconButton>
        </div>
      </td>
    </tr>
  );

  const editor = editing && (
      <>
            <div className="mvx-admin-inline-form">
              <label className="mvx-inspector-field">
                <span className="mvx-inspector-field__label">Label</span>
                <TextInput value={label} onChange={(e) => setLabel(e.target.value)} aria-label="Display name"
                  style={{ width: 160 }} placeholder="display name (optional)" />
              </label>
              <label className="mvx-inspector-field">
                <span className="mvx-inspector-field__label">Internal name</span>
                <TextInput value={name} onChange={(e) => setName(e.target.value)}
                  style={{ width: 160 }} placeholder="name" />
              </label>
              <label className="mvx-inspector-field">
              <span className="mvx-inspector-field__label">Type</span>
              <Select value={isInput ? "input" : "calc"} onChange={(e) => {
                const toInput = e.target.value === "input";
                setIsInput(toInput);
                if (toInput && (aggRule === "formula" || aggRule === "rate")) setAggRule("sum");
              }} style={{ width: 120 }} aria-label="Input or calculated">
                <option value="input">Input</option>
                <option value="calc">Calculated</option>
              </Select>
              </label>
              {!isInput && (
                <label className="mvx-inspector-field">
                  <span className="mvx-inspector-field__label">Formula</span>
                  <TextInput value={formula} onChange={(e) => setFormula(e.target.value)}
                    error={invalidRefs.length > 0}
                    style={{ width: 260, fontFamily: "var(--font-mono)" }} placeholder="formula" />
                </label>
              )}
              <label className="mvx-inspector-field">
              <span className="mvx-inspector-field__label">Totals</span>
              <Select value={aggRule} onChange={(e) => setAggRule(e.target.value)} style={{ width: 130 }} aria-label="Aggregation rule">
                {!isPicklist && <>
                  <option value="sum">Sum</option>
                  <option value="average">Average</option>
                  <option value="count">Count</option>
                  <option value="rate">Rate</option>
                </>}
                {/* Calculated metrics only: "formula" means evaluating this
                    metric's formula at the total level, which an input metric
                    has none to do. The server rejects it for inputs too. */}
                {!isInput && <option value="formula">Formula</option>}
                <option value="none">None (no total)</option>
              </Select>
              </label>
              {aggRule === "rate" && (
                <RatioOperands
                  metrics={allMetrics}
                  selfId={m.id}
                  numeratorId={numeratorId}
                  denominatorId={denominatorId}
                  onNumerator={setNumeratorId}
                  onDenominator={setDenominatorId}
                />
              )}
              {onTimeGrid && !isPicklist && <TimeSummarySelect value={timeSummary} onChange={setTimeSummary} />}
              <label className="mvx-inspector-field">
              <span className="mvx-inspector-field__label">Format</span>
              <Select value={format} onChange={(e) => {
                setFormat(e.target.value);
                if (e.target.value === "picklist" && aggRule !== "formula" && aggRule !== "none") setAggRule(isInput ? "none" : "formula");
              }} style={{ width: 120 }} aria-label="Format">
                <option value="number">Number</option>
                <option value="percentage">Percentage</option>
                <option value="currency">Currency</option>
                <option value="boolean">Boolean</option>
                <option value="text">Text</option>
                <option value="picklist">Pick-list</option>
                <option value="date">Date</option>
              </Select>
              </label>
              {isPicklist && (
                <PicklistDimensionSelect dims={dims} value={picklistDim} onChange={setPicklistDim} />
              )}
              {isPicklist && (
                <label style={{ display: "flex", alignItems: "center", gap: 4, fontSize: 12 }} title="A cell may hold a member with members under it (a total)">
                  <input type="checkbox" aria-label="Parents can be chosen" checked={allowParents} onChange={e => setAllowParents(e.target.checked)} />
                  Parents too
                </label>
              )}
              {(format === "number" || format === "percentage" || format === "currency") && (
                <label className="mvx-inspector-field">
                  <span className="mvx-inspector-field__label">Decimals</span>
                  <NumberInput min={0} max={4} value={formatDecimals}
                    onChange={e => setFormatDecimals(Math.min(4, Math.max(0, parseInt(e.target.value) || 0)))}
                    style={{ width: 56 }} title="Decimal places" placeholder="0" />
                </label>
              )}
              {format === "currency" && (
                <label className="mvx-inspector-field">
                  <span className="mvx-inspector-field__label">Currency symbol</span>
                  <TextInput value={formatCurrency} onChange={e => setFormatCurrency(e.target.value)}
                    style={{ width: 52 }} placeholder="$" title="Currency symbol" />
                </label>
              )}
            </div>
            <div style={{ display: "flex", gap: 6, alignItems: "center", flexWrap: "wrap", marginTop: 8 }}>
              <span className="mvx-admin-muted">Tags:</span>
              <TagInput value={tags} onChange={setTags} inputWidth={110} />
            </div>
            <div style={{ display: "flex", gap: 6, alignItems: "center", marginTop: 8 }}>
              <span className="mvx-admin-muted">Row:</span>
              <Select value={rowStyle} onChange={e => setRowStyle(e.target.value as RowStyle)} aria-label="Row style" style={{ width: 260 }}>
                <option value="">As any row</option>
                <option value="total">A total (bold, a rule above)</option>
              </Select>
            </div>
            <label style={{ display: "flex", gap: 6, alignItems: "flex-start", marginTop: 8 }}>
              <input type="checkbox" aria-label="Kept by approvals" checked={approvalWatch} onChange={e => setApprovalWatch(e.target.checked)} style={{ marginTop: 3 }} />
              <span>
                <Txt>Kept by approvals</Txt>
                <span className="mvx-admin-muted">
                  {" — an approved run keeps its figures and warns when one changes. Untick for a view that moves with the calendar (year to date at the last closed month, a rolling window), so a month-end is not reported as a change."}
                </span>
              </span>
            </label>
            {isInput && (
              <label style={{ display: "flex", gap: 6, alignItems: "flex-start", marginTop: 8 }}>
                <input type="checkbox" aria-label="A blank cell counts as 0" checked={blankAsZero} onChange={e => setBlankAsZero(e.target.checked)} style={{ marginTop: 3 }} />
                <span>
                  <Txt>A blank cell counts as 0</Txt>
                  <span className="mvx-admin-muted">
                    {" — for an input recorded only where something happened (a promotion flag, a holiday): charts, the AI Advisor and forecasting read its empty cells as 0, and the cell stays empty. Leave it off where empty means not known yet."}
                  </span>
                </span>
              </label>
            )}
            <div style={{ marginTop: 8 }}>
              <div className="mvx-admin-muted" style={{ marginBottom: 4 }}>Highlight cells (the first rule that holds tints the cell):</div>
              <HighlightRulesEditor rules={highlightRules} onChange={setHighlightRules} pctScale={pctScale}
                metricNames={allMetrics.filter(x => x.id !== m.id).map(x => x.name)} dimensionNames={dims.map(d => d.name)} />
            </div>
            {isInput && (
              <div style={{ marginTop: 8 }}>
                <div className="mvx-admin-muted" style={{ marginBottom: 4 }}>
                  Closed cells (no input where a rule holds — e.g. months up to the actuals: a calculated metric of the same grid):
                </div>
                <ClosedRulesEditor rules={closedRules} onChange={setClosedRules} pctScale={pctScale}
                  metricNames={allMetrics.filter(x => x.id !== m.id && !x.is_input).map(x => x.name)} />
              </div>
            )}
            <div style={{ marginTop: 8 }}>
              <div className="mvx-admin-muted" style={{ marginBottom: 4 }}>
                Totals by dimension (this metric's own rule; otherwise each dimension's Members total):
              </div>
              <TotalRulesEditor rules={dimensionRules} onChange={setDimensionRules} dims={dims.filter(d => d.dimension_type !== "time")} />
            </div>
            {takesInputRules && (
              <div style={{ marginTop: 8 }}>
                <div className="mvx-admin-muted" style={{ marginBottom: 4 }}>
                  Accepted values (every write of another value is refused — typed, pasted, imported):
                </div>
                <InputRulesEditor rules={inputRules} onChange={setInputRules} unit={format === "percentage" ? "%" : undefined}
                  scale={format === "percentage" && percentFractions ? 100 : 1} />
              </div>
            )}
            {invalidRefs.length > 0 && (
              <p className="mvx-admin-muted" style={{ marginTop: 4 }}>
                Not a metric or dimension in this revision: {invalidRefs.join(", ")}
              </p>
            )}
            {update.isError && <p className="mvx-admin-error" style={{ marginTop: 4 }}>{(update.error as Error).message}</p>}
      </>
  );

  return (
    <>
      <tr ref={rowRef} className={editing ? "mvx-metric-row--selected" : undefined} aria-current={editing || undefined}>
        <td>
          {/* The label first, the name formulas use beneath it. */}
          <div className="mvx-metric-cell__label">{m.label || m.name}</div>
          {((m.label && m.label !== m.name) || (m.tags ?? []).length > 0) && (
            <div className="mvx-metric-cell__meta">
              {m.label && m.label !== m.name && <span className="mvx-metric-cell__name">{m.name}</span>}
              {(m.tags ?? []).map(t => (
                <FilterChip key={t} active={t === activeTag} onClick={() => onTagClick(t)} title={t === activeTag ? "Clear tag filter" : "Filter by this tag"}>
                  {t}
                </FilterChip>
              ))}
            </div>
          )}
        </td>
        <td>
          {/* Type and format are metadata: neutral words, not colours. */}
          <div className="mvx-metric-cell__type">
            {m.is_input ? "Input" : "Calculated"} · {AGG_WORD[m.agg_rule ?? "sum"] ?? (m.agg_rule ?? "sum")} · {fmtBadge(m.format ?? "number", m.format_decimals ?? 0, m.format_currency ?? "$")}
          </div>
          <div className="mvx-metric-cell__badges">
            {onTimeGrid && (m.time_summary ?? "sum") !== "sum" && (
              <span title={`Time summary: ${TIME_SUMMARY_HELP[m.time_summary ?? "sum"]}`}>
                <StatusBadge>time: <Txt>{m.time_summary}</Txt></StatusBadge>
              </span>
            )}
            {m.is_input && m.blank_as_zero && (
              <span title="An empty cell of this input reads as 0 for charts, the AI Advisor and forecasting.">
                <StatusBadge>blank = 0</StatusBadge>
              </span>
            )}
            {m.approval_watch === false && (
              <span title="Approvals do not keep this metric's figures: a view that moves with the calendar.">
                <StatusBadge>not kept by approvals</StatusBadge>
              </span>
            )}
            {(m.highlight_rules ?? []).length > 0 && (
              <StatusBadge>{m.highlight_rules!.length === 1 ? "1 highlight" : `${m.highlight_rules!.length} highlights`}</StatusBadge>
            )}
          </div>
        </td>
        <td className="mvx-admin-mono mvx-admin-muted">
          <div style={{ display: "flex", alignItems: "center", gap: 6 }}>
            <span>{m.formula ?? (m.depends_on.length ? m.depends_on.join(" + ") : "—")}</span>
            {m.calc_error && (
              <span title={`Calculation failing: ${m.calc_error}`} style={{ display: "inline-flex", color: "var(--color-danger)" }}>
                <AlertTriangle size={13} />
              </span>
            )}
          </div>
        </td>
        <td className="mvx-admin-muted mvx-metrics-col--used">
          {m.depended_by.length ? m.depended_by.join(", ") : "—"}
        </td>
        <td>
          <div style={{ display: "flex", gap: 4 }}>
            <IconButton aria-label={`Edit metric ${m.name}`} title="Edit" size={26}
              onClick={() => { setEditing(true); setRecalcResults(null); setTags(m.tags ?? []); }}>
              <Pencil size={13} />
            </IconButton>
            <IconButton aria-label={`Delete metric ${m.name}`} title="Delete" danger size={26} disabled={del.isPending}
              onClick={() => confirm(m.depended_by.length && readerIds.length === m.depended_by.length ? {
                title: "Delete metric?",
                // The server refuses the delete while a metric outside the
                // ones deleted reads one (METRIC_IN_USE): deleting the readers
                // too goes through when nothing else reads them.
                body: `"${m.name}" is read by ${m.depended_by.join(", ")}. Delete them together with it — refused if a metric outside them reads one — or change those formulas first.`,
                confirmLabel: `Delete with ${m.depended_by.length} reader(s)`, onConfirm: () => del.mutate(readerIds),
              } : {
                title: "Delete metric?",
                body: m.depended_by.length
                  ? `"${m.name}" is read by ${m.depended_by.join(", ")}. The delete is refused until no metric reads it: change those formulas first.`
                  : `This permanently removes "${m.name}".`,
                confirmLabel: "Delete metric", onConfirm: () => del.mutate([]),
              })}>
              <Trash2 size={13} />
            </IconButton>
          </div>
        </td>
      </tr>
      {resultsBanner}
      {editing && inspector && createPortal(
        // Escape closes the panel as Cancel does.
        <div className="mvx-metric-inspector__content" onChangeCapture={() => setTouched(true)} onKeyDown={(e) => {
          if (e.key !== "Escape" || e.defaultPrevented) return;
          e.stopPropagation();
          setEditing(false);
          setRecalcResults(null);
        }}>
          <div className="mvx-metric-inspector__head">
            <div style={{ minWidth: 0 }}>
              <div className="mvx-metric-inspector__title">{m.label || m.name}</div>
              <div className="mvx-metric-inspector__subtitle">Edit metric</div>
            </div>
            <IconButton aria-label="Close the metric editor" title="Close" size={28} onClick={() => { setEditing(false); setRecalcResults(null); }}>
              <X size={16} />
            </IconButton>
          </div>
          <div className="mvx-metric-inspector__body">
            {editor}
            <p className="mvx-admin-muted" style={{ marginTop: 12 }}>
              {m.depended_by.length ? `Read by ${m.depended_by.length} metric${m.depended_by.length === 1 ? "" : "s"}: ${m.depended_by.join(", ")}` : "No metric reads it."}
            </p>
          </div>
          <div className="mvx-metric-inspector__foot">
            <Button
              variant="primary"
              disabled={!canSave}
              loading={update.isPending}
              loadingLabel="Saving…"
              onClick={() => update.mutate({})}
            >
              Save
            </Button>
            <Button onClick={() => { setEditing(false); setRecalcResults(null); }}>Cancel</Button>
          </div>
        </div>,
        inspector,
      )}
      {del.isError && (
        <tr>
          <td colSpan={5} className="mvx-admin-error" style={{ padding: "6px 12px" }}>{(del.error as Error).message}</td>
        </tr>
      )}
      {confirmElement}
    </>
  );
}

// The dimension whose members a pick-list's cells hold.
function PicklistDimensionSelect({ dims, value, onChange, width = 160 }: {
  dims: { id: string; name: string }[]; value: string; onChange: (v: string) => void; width?: number;
}) {
  return (
    <Select value={value} onChange={(e) => onChange(e.target.value)} style={{ width }} aria-label="Pick-list dimension"
      title="Each cell holds one member of this dimension">
      <option value="">Members of…</option>
      {dims.map(d => <option key={d.id} value={d.id}>{d.name}</option>)}
    </Select>
  );
}

function AddMetricForm({ model, revisionId, onSuccess }: { model: DevModel; revisionId?: string; onSuccess?: () => void }) {
  const qc = useQueryClient();
  const [name, setName] = useState("");
  const [label, setLabel] = useState("");
  const [isInput, setIsInput] = useState(false);
  const [formula, setFormula] = useState("");
  const [timeSummary, setTimeSummary] = useState<TimeSummary>("sum");
  // A new metric is not on any grid yet; offer the time summary whenever the
  // revision has a time dimension it could land on.
  const { data: revisionDims = [] } = useQuery({ queryKey: ["dev-dimensions", revisionId], queryFn: () => api.getDevDimensions(revisionId) });
  const hasTimeDim = revisionDims.some(d => d.dimension_type === "time");
  const [format, setFormat] = useState("number");
  const [formatDecimals, setFormatDecimals] = useState(0);
  const [formatCurrency, setFormatCurrency] = useState("$");
  const [aggRule, setAggRule] = useState("sum");
  const [numeratorId, setNumeratorId] = useState("");
  const [denominatorId, setDenominatorId] = useState("");
  const [picklistDim, setPicklistDim] = useState("");
  const [allowParents, setAllowParents] = useState(false);
  const [tags, setTags] = useState<string[]>([]);
  const isPicklist = format === "picklist";
  // A text input holds notes: never totalled, across members or time.
  const isNotes = format === "text" && isInput;
  const isCalcText = format === "text" && !isInput;
  // A calculated pick-list whose aggregation is not chosen (Formula or None).
  const autoPick = isPicklist && !isInput && aggRule !== "formula" && aggRule !== "none";

  const add = useMutation({
    mutationFn: () => api.addMetric({
      name, label, is_input: isInput, formula, revision_id: revisionId,
      // A pick-list never totals: "none", or "formula" for a calculated one.
      // A calculated one left on Automatic sends none: the server totals it
      // by its formula only when what the formula reads has a total.
      agg_rule: isNotes || (isCalcText && aggRule !== "formula") || (format === "date" && (aggRule === "sum" || aggRule === "rate")) ? "none" : !isPicklist ? aggRule : isInput || aggRule === "none" ? "none" : aggRule === "formula" ? "formula" : "",
      // Only sent for "rate"; any other rule has no operands and the server
      // rejects a pair it did not ask for.
      agg_numerator_metric_id: aggRule === "rate" ? numeratorId : "",
      agg_denominator_metric_id: aggRule === "rate" ? denominatorId : "",
      format, format_decimals: formatDecimals, format_currency: formatCurrency,
      time_summary: isPicklist || isNotes || isCalcText || (format === "date" && timeSummary === "sum") ? "none" : timeSummary, tags,
      picklist_dimension_id: isPicklist ? picklistDim : undefined,
      picklist_allow_parents: isPicklist ? allowParents : undefined,
    }),
    onSuccess: (data) => {
      qc.invalidateQueries({ queryKey: ["dev-model"] });
      showSaveWarnings(qc, data.warnings);
      setName(""); setLabel(""); setFormula(""); setNumeratorId(""); setDenominatorId(""); setTimeSummary("sum"); setTags([]); setPicklistDim("");
      onSuccess?.();
    },
  });

  const unknownNames = useUnknownFormulaNames(formula, model.metrics.map(m => m.name), revisionDims.map(d => d.name), !isInput);

  return (
    <div style={{ maxWidth: 520 }}>
      <div style={{ display: "flex", flexDirection: "column", gap: 14 }}>
        <Field label="Metric name" description="snake_case">
          <TextInput value={name}
            onChange={(e) => setName(e.target.value.toLowerCase().replace(/[^a-z0-9_]/g, "_"))}
            placeholder="e.g. gross_margin" />
        </Field>
        <Field label="Display name" description="optional — shown in grids, charts and KPIs; defaults to the name">
          <TextInput value={label} onChange={(e) => setLabel(e.target.value)}
            placeholder="e.g. Gross Margin %" />
        </Field>

        <Field label="Type">
          <SegmentedControl
            aria-label="Metric type"
            segments={[
              { id: "calc", label: "Calc" },
              { id: "input", label: "Input" },
            ]}
            value={isInput ? "input" : "calc"}
            onChange={(v) => { const inputSel = v === "input"; setIsInput(inputSel); if (inputSel) setFormula(""); }}
          />
        </Field>

        <Field label="Format">
          <SegmentedControl
            aria-label="Metric format"
            segments={[
              { id: "number", label: "Number" },
              { id: "percentage", label: "Percentage" },
              { id: "currency", label: "Currency" },
              { id: "boolean", label: "Boolean" },
              { id: "text", label: "Text" },
              { id: "picklist", label: "Pick-list" },
              { id: "date", label: "Date" },
            ]}
            value={format}
            onChange={setFormat}
          />
        </Field>
        {isNotes && (
          <p style={{ margin: 0, fontSize: "var(--font-size-caption)", color: "var(--color-text-muted)" }}>
            Each cell holds a note typed in the grid — a comment, an owner. Notes are never totalled, and formulas do not read them.
          </p>
        )}
        {isCalcText && (
          <p style={{ margin: 0, fontSize: "var(--font-size-caption)", color: "var(--color-text-muted)" }}>
            Each cell shows the text its formula gives — a key such as <code>EMPLOYEE_ID &amp; "|" &amp; ACTION</code>, a status. Text is never added up (totals rule Formula evaluates it at the total), and formulas do not read it.
          </p>
        )}
        {isPicklist && (
          <Field label="Members of" description="each cell holds one member of this dimension — a drop-down list such as Yes/No, a status, or a region">
            <PicklistDimensionSelect dims={revisionDims} value={picklistDim} onChange={setPicklistDim} width={220} />
            <label style={{ display: "flex", alignItems: "center", gap: 6, fontSize: 12, marginTop: 6 }}>
              <input type="checkbox" aria-label="Parents can be chosen" checked={allowParents} onChange={e => setAllowParents(e.target.checked)} />
              Parents can be chosen too (a total such as "All Departments"); otherwise a cell holds a leaf member
            </label>
          </Field>
        )}
        {(format === "number" || format === "percentage" || format === "currency") && (
          <div style={{ display: "flex", gap: 12 }}>
            <Field label="Decimal places">
              <NumberInput min={0} max={4} value={formatDecimals}
                onChange={e => setFormatDecimals(Math.min(4, Math.max(0, parseInt(e.target.value) || 0)))}
                style={{ width: 80 }} />
            </Field>
            {format === "currency" && (
              <Field label="Symbol">
                <TextInput value={formatCurrency} onChange={e => setFormatCurrency(e.target.value)}
                  style={{ width: 70 }} placeholder="$" />
              </Field>
            )}
          </div>
        )}

        {!isInput && (
          <Field label="Formula" description="name metrics and the cell's dimensions, e.g. revenue - cost">
            <TextInput value={formula} onChange={(e) => setFormula(e.target.value)}
              placeholder="e.g. revenue - cost"
              style={{ fontFamily: "var(--font-mono)" }} />
            {unknownNames.length > 0 && (
              <p className="mvx-admin-muted" style={{ marginTop: 6, marginBottom: 0 }}>
                Not a metric or dimension in this revision: {unknownNames.join(", ")}
              </p>
            )}
          </Field>
        )}

        {!(isInput && isPicklist) && (
          <Field
            label="Aggregation rule"
            description={autoPick
              ? "the formula evaluated at the total when everything it reads has a total; no total when it reads a metric without one or the row's own member (a class or an action of one item means nothing on a total row)"
              : aggRule === "formula"
              ? "the total is this metric's formula evaluated against aggregated inputs — use for ratios and percentages, where summing members is meaningless"
              : aggRule === "rate"
              ? "the total is one metric divided by another, so it reflects weight rather than averaging members equally"
              : aggRule === "none"
              ? "no total: values at the members only, nothing on total rows — an index, a correction %, a pick-list"
              : "how per-member results combine into this metric's total"}
          >
            <Select value={autoPick ? "auto" : aggRule} onChange={(e) => setAggRule(e.target.value)} style={{ width: 160 }} aria-label="Aggregation rule">
              {isPicklist && !isInput && <option value="auto">Automatic</option>}
              {!isPicklist && <>
                <option value="sum">Sum</option>
                <option value="average">Average</option>
                <option value="count">Count</option>
                <option value="rate">Rate</option>
              </>}
              {!isInput && <option value="formula">Formula</option>}
              <option value="none">None (no total)</option>
            </Select>
          </Field>
        )}

        {aggRule === "rate" && (
          <RatioOperands
            metrics={model.metrics}
            numeratorId={numeratorId}
            denominatorId={denominatorId}
            onNumerator={setNumeratorId}
            onDenominator={setDenominatorId}
          />
        )}

        {hasTimeDim && !isPicklist && (
          <Field label="Time summary" description={`across the time dimension: ${TIME_SUMMARY_HELP[timeSummary]}`}>
            <TimeSummarySelect value={timeSummary} onChange={setTimeSummary} width={160} />
          </Field>
        )}

        <Field label="Tags">
          <TagInput value={tags} onChange={setTags} />
        </Field>

        <Button
          variant="primary"
          style={{ alignSelf: "flex-start" }}
          leadingIcon={add.isSuccess ? <Check size={14} /> : undefined}
          disabled={!name || (!isInput && !formula) || (isPicklist && !picklistDim) ||
            (aggRule === "rate" && (!numeratorId || !denominatorId))}
          loading={add.isPending}
          loadingLabel="Adding…"
          onClick={() => add.mutate()}
        >
          {add.isSuccess ? "Added" : "Add metric"}
        </Button>

        {add.isError && <p className="mvx-admin-error">{(add.error as Error).message}</p>}
        {add.isSuccess && (
          <p style={{ color: "var(--color-live)", fontSize: 13, margin: 0 }}>
            Metric <code>{name}</code> added.
          </p>
        )}
      </div>
    </div>
  );
}
