// What the records widget shows of a table and how its list is asked for:
// columns, the sort a header click moves to, the filters a person can add,
// and how a stored value reads on screen. The list itself is the server's
// records query (POST /api/forms/{id}/records/query), so search, filters,
// sort and pages cover every record the person may see, not one page.
import { shownDecimals } from "../shownDecimals";
import type { DevDimension, FieldCondition, FormDef, FormField, FormRecord, Metric, RecordFilter, RecordsQuery } from "../../api/client";
import { localToday, statusFieldOf } from "../../api/client";
import { effectiveDateFormat, formatIsoDate, isoToLocal } from "../dateSerial";
import { selectionScope, type ScopeDim } from "../selectionScope";

/** A sortable, filterable column of the list. */
export interface ListColumn {
  key: string;
  label: string;
  kind: "text" | "number" | "date" | "boolean" | "datetime" | "status";
  field?: FormField;
}

/** The kind a field compares and sorts as. */
export function fieldKind(f: FormField): ListColumn["kind"] {
  if (f.type === "status") return "status";
  if (f.type === "number" || (f.type === "metric" && !!f.metric_id)) return "number";
  if (f.type === "date") return "date";
  if (f.type === "boolean") return "boolean";
  return "text";
}

/**
 * The list's columns: the table's fields — its status field last among
 * them, under the name the developer gave it — then when each record was
 * created. A table without a status field has no status column.
 */
export function listColumns(form: FormDef, only?: string[]): ListColumn[] {
  const cols: ListColumn[] = form.fields
    .filter(f => f.type !== "status" && !f.hidden)
    .map(f => ({ key: f.name, label: f.label || f.name, kind: fieldKind(f), field: f }));
  const status = statusFieldOf(form);
  if (status) cols.push({ key: status.name, label: status.label || "Status", kind: "status", field: status });
  cols.push({ key: "created_at", label: "Created", kind: "datetime" });
  // A widget naming its columns shows those, in its order.
  if (only && only.length > 0) {
    const byKey = new Map(cols.map(c => [c.key, c]));
    const picked = only.map(k => byKey.get(k)).filter((c): c is ListColumn => !!c);
    if (picked.length > 0) return picked;
  }
  return cols;
}

export type ListSort = { field: string; desc: boolean } | null;

/** A header click: ascending, then descending, then back to newest first. */
export function nextSort(sort: ListSort, field: string): ListSort {
  if (!sort || sort.field !== field) return { field, desc: false };
  if (!sort.desc) return { field, desc: true };
  return null;
}

export type FilterOp = NonNullable<RecordFilter["op"]>;

/** The operations a column offers, with what they read as. */
export function filterOps(kind: ListColumn["kind"]): { op: FilterOp; label: string; takesValue: boolean }[] {
  const empty = [
    { op: "empty" as const, label: "is empty", takesValue: false },
    { op: "not_empty" as const, label: "is not empty", takesValue: false },
  ];
  switch (kind) {
    case "date":
      return [
        ...filterOps("datetime"),
        ...relativeDateOps,
        ...empty,
      ];
    case "number":
    case "datetime":
      return [
        { op: "eq", label: kind === "number" ? "=" : "on", takesValue: true },
        { op: "ne", label: kind === "number" ? "≠" : "not on", takesValue: true },
        { op: "gt", label: kind === "number" ? ">" : "after", takesValue: true },
        { op: "gte", label: kind === "number" ? "≥" : "on or after", takesValue: true },
        { op: "lt", label: kind === "number" ? "<" : "before", takesValue: true },
        { op: "lte", label: kind === "number" ? "≤" : "on or before", takesValue: true },
        ...(kind === "datetime" ? [] : empty),
      ];
    case "boolean":
      return [{ op: "eq", label: "is", takesValue: true }, ...empty];
    case "status":
      return [{ op: "eq", label: "is", takesValue: true }, { op: "ne", label: "is not", takesValue: true }];
    default:
      return [
        { op: "eq", label: "is", takesValue: true },
        { op: "ne", label: "is not", takesValue: true },
        { op: "contains", label: "contains", takesValue: true },
        ...empty,
      ];
  }
}

/** The date filters counted from the viewer's day. */
export const relativeDateOps: { op: FilterOp; label: string; takesValue: boolean }[] = [
  { op: "before_today", label: "before today", takesValue: false },
  { op: "on_or_before_today", label: "today or earlier", takesValue: false },
  { op: "today", label: "is today", takesValue: false },
  { op: "on_or_after_today", label: "today or later", takesValue: false },
  { op: "after_today", label: "after today", takesValue: false },
  { op: "next_days", label: "in the next … days", takesValue: true },
  { op: "last_days", label: "in the last … days", takesValue: true },
];

/** Members of a dimension by code, for its fields' values. */
export function memberLabels(dims: DevDimension[], dimensionId?: string): Map<string, string> {
  const dim = dims.find(d => d.id === dimensionId) ?? dims.find(d => d.name === dimensionId);
  return new Map((dim?.members ?? []).map(m => [m.code, m.label || m.code]));
}

/**
 * The names of the people person fields name, by id, as the tables' choices
 * served them (useRecordChoices fills it): a list reads a person by name.
 */
const personNames = new Map<string, string>();
export function rememberPeople(named: Record<string, string>) {
  for (const [id, name] of Object.entries(named)) personNames.set(id, name);
}

/** How a stored value reads in the list: a member's or metric's name, Yes/No, a grouped number. */
/** The member codes a value names: a list's (a field holding several members), or the one code; none when empty. */
export function memberList(value: unknown): string[] {
  if (Array.isArray(value)) return value.map(v => String(v ?? "").trim()).filter(Boolean);
  if (value === null || value === undefined) return [];
  const s = String(value).trim();
  return s ? [s] : [];
}

export function displayValue(f: FormField | undefined, value: unknown, dims: DevDimension[], metrics: Metric[], dateFormat = ""): string {
  if (Array.isArray(value) && value.length === 0) return "—";
  if (value === null || value === undefined || value === "") return "—";
  if (!f) return Array.isArray(value) ? value.join(", ") : String(value);
  if (f.type === "person") return personNames.get(String(value)) ?? "…";
  if (f.type === "dimension") {
    const labels = memberLabels(dims, f.dimension_id);
    return memberList(value).map(code => labels.get(code) ?? code).join(", ") || "—";
  }
  if (f.type === "metric" && !f.metric_id) {
    const m = metrics.find(x => x.name === value || x.label === value);
    return m ? (m.label || m.name) : String(value);
  }
  if (f.type === "boolean") return value === true || value === "true" ? "Yes" : "No";
  if (f.type === "date" && typeof value === "string") return isoToLocal(value, dateFormat);
  if (f.format === "money" && typeof value === "number") {
    const d = shownDecimals(value, 2); // a large amount is written whole
    return value.toLocaleString(undefined, { minimumFractionDigits: d, maximumFractionDigits: d });
  }
  if (typeof value === "number") return value.toLocaleString(undefined, { maximumFractionDigits: 6 });
  return String(value);
}

/** Whether a deadline field of rec is past and its done field does not say it is done. */
export function isOverdue(f: FormField, data: Record<string, unknown>, today = localToday()): boolean {
  if (!f.deadline) return false;
  const v = data[f.name];
  if (typeof v !== "string" || v === "" || v.slice(0, 10) >= today) return false;
  if (f.done_field) {
    const done = data[f.done_field];
    const doneValues = f.done_values && f.done_values.length > 0 ? f.done_values : ["true"];
    if (done !== undefined && done !== null && doneValues.includes(String(done))) return false;
  }
  return true;
}

/** Whether a deadline field of rec falls today (and is not done). */
export function isDueToday(f: FormField, data: Record<string, unknown>, today = localToday()): boolean {
  if (!f.deadline) return false;
  const v = data[f.name];
  if (typeof v !== "string" || v.slice(0, 10) !== today) return false;
  if (f.done_field && (f.done_values ?? ["true"]).includes(String(data[f.done_field]))) return false;
  return true;
}

/** The code of the member a record is, in a table that keeps a dimension ("" otherwise): its auto-code. */
export function memberCodeOf(form: FormDef, data: Record<string, unknown>): string {
  if (!form.keeps_dimension_id) return "";
  const f = form.fields.find(x => x.type === "autocode") ?? form.fields.find(x => x.code);
  const v = f ? data[f.name] : undefined;
  return typeof v === "string" ? v : "";
}

/**
 * What a widget following the dashboard's selection (widget_props.record_follows) keeps: for each followed dimension
 * field, a filter to the members the selection leaves of its dimension (selectionScope: the selected member and those
 * under it, a parent dimension's or a grouping's selection included); nothing applies, no filter. A leaf of the
 * field's own dimension selected is also the value a new record starts with. dims: the model's dimensions as the
 * grids read them (members by code, parent_code crossing into a parent dimension).
 */
export function followSelection(form: FormDef, follows: string[] | undefined, selected: Record<string, string> | undefined, dims: ScopeDim[]): { filters: RecordFilter[]; prefill: Record<string, string | string[]> } {
  const filters: RecordFilter[] = [];
  const prefill: Record<string, string | string[]> = {};
  if (!selected || !follows?.length) return { filters, prefill };
  for (const name of follows) {
    const f = form.fields.find(x => x.name === name && x.type === "dimension" && x.dimension_id);
    if (!f) continue;
    const scope = selectionScope(f.dimension_id!, dims, selected);
    if (!scope) continue;
    const codes = [...scope];
    filters.push(codes.length === 1 ? { field: name, op: "eq", value: codes[0] } : { field: name, op: "in", values: codes.length > 0 ? codes : [""] });
    const own = selected[f.dimension_id!];
    const members = dims.find(d => d.id === f.dimension_id)?.members ?? [];
    // A field holding several members starts as a list of the one selected.
    if (own && scope.has(own) && members.some(m => m.code === own) && !members.some(m => m.parent_code === own)) prefill[name] = f.multiple ? [own] : own;
  }
  return { filters, prefill };
}

/** A new record's starting values: each field's default ("today" for a date is the viewer's day). */
export function defaultsOf(form: FormDef): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const f of form.fields) {
    if (f.default === undefined || f.default === null || f.type === "autocode" || f.type === "status") continue;
    out[f.name] = f.type === "date" && f.default === "today" ? localToday() : f.default;
  }
  return out;
}

/** The fields a person fills in, as a form shows them: not the status (set apart) and not hidden ones. */
export function editableFields(form: FormDef): FormField[] {
  return form.fields.filter(f => f.type !== "status" && !f.hidden);
}

/** The field paired with f by required_with, either way round. */
export function pairedField(form: FormDef, f: FormField): FormField | undefined {
  if (f.required_with) return form.fields.find(x => x.name === f.required_with);
  return form.fields.find(x => x.required_with === f.name);
}

/** The table keeping the dimension a field names, when one does. */
export function keeperOf(forms: FormDef[], f: FormField): FormDef | undefined {
  if (f.type !== "dimension" || !f.dimension_id) return undefined;
  return forms.find(t => t.keeps_dimension_id === f.dimension_id);
}

/** A record's title: its table's member label field, else its first text field, else its code. */
export function recordTitle(form: FormDef, rec: Pick<FormRecord, "data" | "id">): string {
  const pick = (name?: string) => (name && rec.data[name] !== undefined && rec.data[name] !== null && rec.data[name] !== "" ? String(rec.data[name]) : "");
  return pick(form.member_label_field)
    || pick(form.fields.find(f => f.type === "text")?.name)
    || pick(form.fields.find(f => f.type === "autocode")?.name)
    || "Record";
}

/** How a status reads: a record without one reads as no status. */
export function statusLabel(status: string): string {
  return status ? status : "no status";
}

/** A filter as a chip reads it: "Region is Europe". */
export function describeFilter(filter: RecordFilter, cols: ListColumn[], dims: DevDimension[], metrics: Metric[], dateFormat = ""): string {
  const col = cols.find(c => c.key === filter.field);
  const label = col?.label ?? filter.field;
  const op = filterOps(col?.kind ?? "text").find(o => o.op === (filter.op ?? "eq"));
  if (filter.op === "next_days" || filter.op === "last_days") {
    return `${label} in the ${filter.op === "next_days" ? "next" : "last"} ${String(filter.value ?? 0)} days`;
  }
  if (filter.op === "in" || filter.op === "not_in") {
    const values = filter.values ?? (Array.isArray(filter.value) ? filter.value : [filter.value]);
    const shown = values.map(v => (col?.kind === "status" ? statusLabel(String(v ?? "")) : displayValue(col?.field, v, dims, metrics, dateFormat))).join(", ");
    return `${label} ${filter.op === "in" ? "is one of" : "is not one of"} ${shown}`;
  }
  if (!op?.takesValue) return `${label} ${op?.label ?? filter.op}`;
  const shown = col?.kind === "status" ? statusLabel(String(filter.value ?? "")) : displayValue(col?.field, filter.value, dims, metrics, dateFormat);
  return `${label} ${op.label} ${shown}`;
}

/** The records query for what the widget shows. */
export function listQuery(opts: { search: string; filters: RecordFilter[]; sort: ListSort; limit: number; fixedFilters?: RecordFilter[] }): RecordsQuery {
  const q: RecordsQuery = { limit: opts.limit };
  const search = opts.search.trim();
  if (search) q.search = search;
  const filters = [...(opts.fixedFilters ?? []), ...opts.filters];
  if (filters.length > 0) q.filters = filters;
  if (opts.sort) q.sort = [{ field: opts.sort.field, desc: opts.sort.desc }];
  // Relative dates count from the viewer's own day.
  if (filters.some(f => f.op && relativeDateOps.some(r => r.op === f.op))) q.today = localToday();
  return q;
}

/**
 * Whether the field's member is posted into a metric, in any status a
 * record posts in. A record posts within its creator's access, so where it
 * is, a member the creator may only read cannot be chosen for their record.
 */
export function postsMember(form: FormDef, field: FormField): boolean {
  return (form.posting_fields?.[field.name] ?? []).length > 0;
}

/** A table's label for one of its records: "Accounts" → "Account", "Categories" → "Category". */
export function singular(label: string): string {
  // A qualifier in parentheses stays: "Acquisitions (IFRS 3)" → "Acquisition (IFRS 3)".
  const paren = label.match(/^(.*?)(\s*\(.*\))$/);
  if (paren && paren[1]) return singular(paren[1]) + paren[2];
  // -ches, -shes, -sses, -xes, -zes drop "es": "IC matches" read "New IC matche" (2026-11-13).
  if (/(ch|sh|ss|x|z)es$/i.test(label)) return label.slice(0, -2);
  if (label.endsWith("ies")) return label.slice(0, -3) + "y";
  if (label.endsWith("s") && !/(ss|us|is)$/i.test(label)) return label.slice(0, -1);
  return label;
}

/**
 * A label inside a sentence: each capitalised word in lower case, an
 * acronym or a name with more capitals kept ("GL postings", "POS sales",
 * "P&L lines" read "New gl posting" before).
 */
export function inSentence(label: string): string {
  return label.split(" ").map(w => (/^[A-Z][^A-Z]*$/.test(w) ? w.toLowerCase() : w)).join(" ");
}

/** What the button adding a record of form says: "New account", "New GL posting". */
export function newRecordLabel(form: Pick<FormDef, "label">): string {
  return `New ${inSentence(singular(form.label))}`;
}

/**
 * How a column's cells lay out: a number aligns right, a code, date or
 * yes/no stays on one line, free text keeps a readable width. A text column
 * whose values are all single words (token: codes such as PRG-BJ1) keeps
 * each on one line too, and in a narrow list is only as wide as they are
 * (design-system.css, .mvx-records-table).
 */
export function cellClass(c: ListColumn, token = false): string | undefined {
  if (c.kind === "number") return "mvx-cell--num";
  if (c.kind === "date" || c.kind === "datetime" || c.kind === "boolean" || c.field?.type === "autocode") return "mvx-cell--nowrap";
  if (c.field?.type === "text" && token) return "mvx-cell--text mvx-cell--token";
  if (c.field?.type === "text" || c.field?.type === "longtext") return "mvx-cell--text";
  return undefined;
}

/** A value that reads as one word — a code such as PRG-BJ1: no space, at most 24 characters — or no value. */
export function isToken(v: unknown): boolean {
  if (v == null || v === "") return true;
  return typeof v === "string" && v.length <= 24 && !/\s/.test(v);
}

const pad2 = (n: number) => String(n).padStart(2, "0");

/** A moment's local date as date fields show theirs: in the model's date format, else the browser's (effectiveDateFormat). */
export function localDate(ts: string, dateFormat = ""): string {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  const iso = `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`;
  return formatIsoDate(iso, effectiveDateFormat(dateFormat));
}

/** A moment's local date and time, the date as localDate writes it: 18/10/2026 09:43. */
export function localDateTime(ts: string, dateFormat = ""): string {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  return `${localDate(ts, dateFormat)} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

/** Whether data meets a field rule's condition (as the server's RowFilterMatches). */
export function conditionMet(c: FieldCondition | undefined, data: Record<string, unknown>): boolean {
  if (!c) return false;
  const raw = data[c.field];
  const v = raw === null || raw === undefined ? "" : String(raw).trim().toLowerCase();
  const has = (list?: string[]) => (list ?? []).some(x => x.trim().toLowerCase() === v);
  if (c.is?.length && !has(c.is)) return false;
  if (c.is_not?.length && has(c.is_not)) return false;
  return true;
}

/** Whether f must be filled in for a record holding data: required, or required in the state it is in. */
export function requiredNow(f: FormField, data: Record<string, unknown>): boolean {
  return f.required || conditionMet(f.required_when, data);
}

/** A condition as words: "Status is Resolved or Closed". */
export function conditionWords(form: FormDef, c: FieldCondition): string {
  const other = form.fields.find(x => x.name === c.field);
  const label = other?.label || c.field;
  return c.is?.length ? `${label} is ${c.is.join(" or ")}` : `${label} is not ${(c.is_not ?? []).join(" or ")}`;
}
