import React, { useEffect, useMemo, useState } from "react";
import { useQuery, useMutation, useQueryClient, keepPreviousData } from "@tanstack/react-query";
import { invalidateModelData } from "../modelDataQueries";
import { X as XIcon, Pencil as PencilIcon, Eye, Plus as PlusIcon, Upload, Download, ArrowUp, ArrowDown, Filter, Lock, Link2, RefreshCw, Copy, Trash2 } from "lucide-react";
import { api, statusFieldOf, type Metric, type DevDimension, type FormDef, type FormRecord, recordStatusOptions, type FormImportRowError, type ApiError, type RecordFilter } from "../../api/client";
import { ActionsMenu, Button, Checkbox, Dialog, InlineAlert, LoadingState, IconButton, Field, Select, TextInput, SearchInput, FilterBar, FilterBarGroup, FilterChip, Txt, useConfirm } from "../../ui";
import { downloadBlob, fileToBase64 } from "./blobUtils";
import { canCreateRecords, canSyncForm, createStatusesOf, createStatusFor, syncFailure, syncRefused, syncResultMessage, type SyncMessage } from "./formPermissions";
import { cellClass, defaultsOf, describeFilter, filterOps, inSentence, isToken, listColumns, listQuery, localDate, memberCodeOf, memberLabels, newRecordLabel, nextSort, postsMember, recordTitle, statusLabel, type FilterOp, type ListColumn, type ListSort } from "./recordList";
import { RecordStatusBadge } from "./RecordFieldInput";
import { useDateFormat } from "../dateFormat";
import { DateInput } from "../DateInput";
import { DeleteRecordButton, RecordDialog, RecordFields, RecordFieldValue } from "./RecordLinks";
import { useRecordChoices } from "./useRecordChoices";

const PAGE = 50;

// ── Filter builder: one condition at a time, added as a chip ─────────────────

export function FilterBuilder({ cols, dims, metrics, statuses, onAdd, onCancel }: {
  cols: ListColumn[];
  dims: DevDimension[];
  metrics: Metric[];
  statuses: string[];
  onAdd: (f: RecordFilter) => void;
  onCancel: () => void;
}) {
  const [key, setKey] = useState(cols[0]?.key ?? "");
  const col = cols.find(c => c.key === key) ?? cols[0];
  const ops = filterOps(col?.kind ?? "text");
  const [op, setOp] = useState<FilterOp>(ops[0].op);
  const [value, setValue] = useState<string>("");
  const dateFormat = useDateFormat();
  const opDef = ops.find(o => o.op === op) ?? ops[0];
  const pickKey = (k: string) => {
    setKey(k);
    const c = cols.find(x => x.key === k);
    setOp(filterOps(c?.kind ?? "text")[0].op);
    setValue("");
  };
  const f = col?.field;
  const typed = (): unknown => {
    if (col?.kind === "number") return value === "" ? undefined : Number(value);
    if (col?.kind === "boolean") return value === "true";
    return value;
  };
  const ready = !opDef.takesValue || value !== "" || col?.kind === "status";
  const counts = op === "next_days" || op === "last_days";
  let input: React.ReactNode;
  if (!opDef.takesValue) input = null;
  else if (col?.kind === "status") {
    input = (
      <Select aria-label="Status" value={value} onChange={e => setValue(e.target.value)}>
        <option value="">no status</option>
        {statuses.map(s => <option key={s} value={s}>{s}</option>)}
      </Select>
    );
  } else if (col?.kind === "boolean") {
    input = (
      <Select aria-label="Value" value={value} onChange={e => setValue(e.target.value)}>
        <option value="">Choose…</option>
        <option value="true">Yes</option>
        <option value="false">No</option>
      </Select>
    );
  } else if (f?.type === "dimension" && (op === "eq" || op === "ne")) {
    const labels = memberLabels(dims, f.dimension_id);
    input = (
      <Select aria-label="Member" value={value} onChange={e => setValue(e.target.value)}>
        <option value="">Choose…</option>
        {[...labels].map(([code, label]) => <option key={code} value={code}>{label}</option>)}
      </Select>
    );
  } else if (f?.type === "select" && (op === "eq" || op === "ne")) {
    input = (
      <Select aria-label="Choice" value={value} onChange={e => setValue(e.target.value)}>
        <option value="">Choose…</option>
        {(f.options ?? []).map(o => <option key={o} value={o}>{o}</option>)}
      </Select>
    );
  } else if (f?.type === "metric" && !f.metric_id && (op === "eq" || op === "ne")) {
    input = (
      <Select aria-label="Metric" value={value} onChange={e => setValue(e.target.value)}>
        <option value="">Choose…</option>
        {metrics.filter(m => m.is_input).map(m => <option key={m.id} value={m.name}>{m.label || m.name}</option>)}
      </Select>
    );
  } else if ((col?.kind === "date" || col?.kind === "datetime") && !counts) {
    input = <DateInput ariaLabel="Value" value={value} format={dateFormat} onCommit={setValue} className="mvx-input" style={{ width: 160 }} />;
  } else {
    input = (
      <TextInput aria-label={counts ? "Days" : "Value"} value={value} onChange={e => setValue(e.target.value)} style={{ width: counts ? 80 : 160 }}
        type={col?.kind === "number" || counts ? "number" : "text"} />
    );
  }
  return (
    <div style={{ display: "flex", gap: 6, alignItems: "center", flexWrap: "wrap", padding: "8px 16px" }} role="group" aria-label="New filter">
      <Select aria-label="Field" value={col?.key ?? ""} onChange={e => pickKey(e.target.value)}>
        {cols.map(c => <option key={c.key} value={c.key}>{c.label}</option>)}
      </Select>
      <Select aria-label="Condition" value={op} onChange={e => setOp(e.target.value as FilterOp)}>
        {ops.map(o => <option key={o.op} value={o.op}>{o.label}</option>)}
      </Select>
      {input}
      <Button size="sm" variant="primary" disabled={!ready}
        onClick={() => onAdd(opDef.takesValue ? { field: col.key, op, value: counts ? Number(value) : typed() } : { field: col.key, op })}>
        Add filter
      </Button>
      <Button size="sm" variant="ghost" onClick={onCancel}>Cancel</Button>
    </div>
  );
}

// ── Records panel: one table's records, as a dashboard's records widget shows them ──

/**
 * One table's records and everything a person may do with them: search,
 * filter and sort them, add (when the widget offers it), edit, change
 * status, delete, export, import and sync. It is the records widget's body —
 * tables reach business users and business admins only through dashboards,
 * so this is the one place records are worked on. Every action is offered
 * only when the server's per-table and per-record permissions say the
 * caller may take it; "+ New record" also only when the widget's developer
 * added it (newRecordButton). A widget may keep filters its viewers cannot
 * remove (fixedFilters: overdue tasks), and choose its columns and order.
 * Its header names the widget (title) or the table, says which filters the
 * widget keeps, and holds one primary action — the new record — with the
 * rest (export, import, sync) under "⋯". On a dashboard, a widget may select
 * its records for the other widgets (selection: a row clicked selects its
 * member, the eye opens it) and start new records with the values of the
 * dashboard's selection (prefill).
 */
export function FormPanel({ form, revisionId, title, newRecordButton = false, fixedFilters, columns, fixedSort, prefill, selection, followFilters }: {
  form: FormDef;
  revisionId: string;
  title?: string;
  newRecordButton?: boolean;
  fixedFilters?: RecordFilter[];
  columns?: string[];
  fixedSort?: { field: string; desc?: boolean };
  prefill?: Record<string, unknown>;
  selection?: { code?: string; onSelect: (code: string) => void };
  /** The dashboard's selection the widget follows, applied like fixed filters and shown apart from them. */
  followFilters?: RecordFilter[];
}) {
  const qc = useQueryClient();
  const dateFormat = useDateFormat();
  const formId = form.id;
  const hasStatus = !!statusFieldOf(form);
  const cols = useMemo(() => listColumns(form, columns), [form, columns]);
  // Every column, for describing filters on fields the widget does not show.
  const allCols = useMemo(() => listColumns(form), [form]);
  const [showNewRecord, setShowNewRecord] = useState(false);
  const [draft, setDraft] = useState<Record<string, unknown>>({});
  // The status the user picked for the new record; null until they pick.
  const [newStatusPick, setNewStatusPick] = useState<string | null>(null);
  const [syncMsg, setSyncMsg] = useState<SyncMessage | null>(null);
  // The record being edited, with its status when the editor opened.
  // readAt: the record's updated_at when its editor opened — a save is not
  // written over someone's change since (409).
  const [editing, setEditing] = useState<{ id: string; openedStatus: string; readAt?: string } | null>(null);
  const [editDraft, setEditDraft] = useState<Record<string, unknown>>({});
  // The status the user picked, with the status it was picked from; null
  // until they pick one. A pick made from a status the record no longer has
  // is void, so a save never undoes a decision made meanwhile.
  const [editStatusPick, setEditStatusPick] = useState<{ from: string; to: string } | null>(null);
  const [editNotice, setEditNotice] = useState<string | null>(null);
  // The latest failed record action and the record it was on. Starting
  // another action clears it, a later failure replaces it, and it is not
  // shown once that record has left the list.
  const [recordError, setRecordError] = useState<{ recordId: string; message: string } | null>(null);
  const [importErrors, setImportErrors] = useState<FormImportRowError[] | null>(null);
  // The record opened as its own page (a row clicked): its fields, the records naming it, its history.
  const [opened, setOpened] = useState<FormRecord | null>(null);
  const importRef = React.useRef<HTMLInputElement>(null);

  // What the list shows: the search (sent once typing pauses), filters, sort and how many pages.
  const [searchText, setSearchText] = useState("");
  const [search, setSearch] = useState("");
  useEffect(() => {
    const t = setTimeout(() => setSearch(searchText), 250);
    return () => clearTimeout(t);
  }, [searchText]);
  const [filters, setFilters] = useState<RecordFilter[]>([]);
  const [buildingFilter, setBuildingFilter] = useState(false);
  const [sort, setSort] = useState<ListSort>(null);
  // Pages shown of this search, filters and sort: changing any starts again at one.
  const listKey = JSON.stringify([search, filters, sort]);
  const [paging, setPaging] = useState<{ key: string; pages: number }>({ key: listKey, pages: 1 });
  const pages = paging.key === listKey ? paging.pages : 1;
  const query = listQuery({ search, filters, sort: sort ?? (fixedSort ? { field: fixedSort.field, desc: !!fixedSort.desc } : null), limit: PAGE * pages, fixedFilters: followFilters?.length ? [...(fixedFilters ?? []), ...followFilters] : fixedFilters });

  const { data: dimsRaw = [] } = useQuery({ queryKey: ["dimensions"], queryFn: api.getDimensions });
  // The model's tables: a field naming a member another table keeps offers "+ New" of it.
  const { data: formsRaw = [] } = useQuery({ queryKey: ["forms", revisionId], queryFn: () => api.listForms(revisionId || undefined) });
  const forms = formsRaw as FormDef[];
  // Who is working: a record of their own posts within their access.
  const { data: me } = useQuery({ queryKey: ["me"], queryFn: api.getMe });
  useRecordChoices(form, forms); // a person field reads by name
  const dims = dimsRaw as DevDimension[];
  const { data: metricsRaw = [] } = useQuery({
    queryKey: ["metrics", revisionId],
    queryFn: () => api.getMetrics(revisionId),
    enabled: !!revisionId,
  });
  const metrics = metricsRaw as Metric[];
  // What the server lets this caller do with the table's records as a whole.
  const canSync = canSyncForm(form);
  const canCreate = canCreateRecords(form);
  const createStatuses = createStatusesOf(form);
  const newStatus = createStatusFor(form, newStatusPick);

  const { data: page, isLoading: recLoading, isSuccess: recLoaded, isFetching, error: listError } = useQuery({
    queryKey: ["records", formId, query],
    queryFn: () => api.queryRecords(formId, query),
    placeholderData: keepPreviousData,
    // Another person's record shows within two seconds; an unchanged poll is
    // a 304 (records_change_scope.go).
    refetchInterval: 2000,
  });
  const records: FormRecord[] = page?.records ?? [];
  // The text columns whose values on this page are all single words (codes): cellClass.
  const tokenCols = new Set(records.length === 0 ? [] : cols
    .filter(c => c.field?.type === "text" && records.every(r => isToken(r.data[c.key]))).map(c => c.key));
  const total = page?.total ?? 0;
  // The record being edited, read from the live list so its status and
  // permissions are the server's current answer.
  const liveEditing = editing ? records.find(r => r.id === editing.id) : undefined;
  const editingRecord = liveEditing?.permissions?.edit ? liveEditing : null;
  // A refresh took the right to edit away (someone decided the record, or
  // removed it): close the editor and say so, rather than let it vanish with
  // the user's changes — and so it cannot come back with a stale draft if a
  // later refresh gives the right back. A record the filters now leave out
  // is not "removed": the editor closes quietly.
  if (editing && recLoaded && !isFetching && !editingRecord) {
    setEditing(null);
    setEditDraft({});
    setEditStatusPick(null);
    if (liveEditing) setEditNotice(`This record can no longer be edited — it is now ${statusLabel(liveEditing.status)}. Your changes were not saved.`);
  }
  const editStatusOptions = editingRecord ? recordStatusOptions(editingRecord) : { options: [], changeable: false };
  // The status to show and send: the user's pick while it still applies,
  // otherwise the record's live status (which a save then leaves alone).
  const pickedStatus = editingRecord && editStatusPick && editStatusPick.from === editingRecord.status && editStatusPick.to !== editingRecord.status
    ? editStatusPick.to : undefined;
  const statusMovedMeanwhile = !!editing && !!editingRecord && editingRecord.status !== editing.openedStatus;

  const closeEditor = () => {
    setEditing(null);
    setEditDraft({});
    setEditStatusPick(null);
  };

  const createRecord = useMutation({
    mutationFn: () => api.createRecord(formId, draft, revisionId || undefined, hasStatus ? newStatus : undefined),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["records"] });
      invalidateModelData(qc);
      setDraft({});
      setNewStatusPick(null);
      setShowNewRecord(false);
    },
  });

  const saveEdit = useMutation({
    // The status goes only when the user picked one: otherwise the server
    // keeps the record's status as it has it.
    mutationFn: () => api.updateRecord(editingRecord!.id, { status: pickedStatus, data: editDraft }, editing?.readAt),
    onSuccess: () => {
      closeEditor();
      qc.invalidateQueries({ queryKey: ["records"] });
      invalidateModelData(qc);
    },
  });

  // A status change from the list sends the status alone: the server keeps
  // the fields as it has them, so it cannot undo an edit made after this
  // list was read. It can post the record into metrics, so the figures
  // beside it refresh.
  const updateStatus = useMutation({
    mutationFn: ({ id, status }: { id: string; status: string }) => api.updateRecord(id, { status }),
    onMutate: () => setRecordError(null),
    onError: (err: Error, { id }) => setRecordError({ recordId: id, message: `Status not changed — ${err.message}` }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["records"] });
      invalidateModelData(qc);
    },
  });

  const shownRecordError = recordError && records.some((r) => r.id === recordError.recordId) ? recordError.message : null;

  // Records picked for "Delete selected": those the list shows that the
  // caller may delete. One request deletes them all or none, and
  // recalculates once (POST /api/records/delete) — a planning model's 92
  // projects had to be deleted one at a time (2026-12-11).
  const [picked, setPicked] = useState<{ key: string; ids: Set<string> }>({ key: listKey, ids: new Set() });
  const deletable = records.filter((r) => r.permissions?.delete);
  const pickedIds = picked.key === listKey ? deletable.filter((r) => picked.ids.has(r.id)).map((r) => r.id) : [];
  const pick = (ids: string[], on: boolean) => setPicked((p) => {
    const next = new Set(p.key === listKey ? p.ids : []);
    for (const id of ids) {
      if (on) next.add(id);
      else next.delete(id);
    }
    return { key: listKey, ids: next };
  });
  const { confirm: confirmBulk, confirmElement: bulkConfirmElement } = useConfirm();
  const [bulkMsg, setBulkMsg] = useState<SyncMessage | null>(null);
  const bulkDeleteFailure = (e: unknown): string => {
    const refusals = (e as ApiError).body?.refusals as { id: string; error: string }[] | undefined;
    if (!refusals?.length) return `Records not deleted — ${(e as Error).message}`;
    const rec = records.find((r) => r.id === refusals[0].id);
    const more = refusals.length > 1 ? ` (and ${refusals.length - 1} more)` : "";
    return `Nothing was deleted: ${rec ? `${recordTitle(form, rec)} — ` : ""}${refusals[0].error}${more}`;
  };
  const deletePicked = useMutation({
    mutationFn: (ids: string[]) => api.deleteRecords(ids),
    onSuccess: (data, ids) => {
      pick(ids, false);
      setBulkMsg({ tone: "success", text: `Deleted ${data.deleted} record${data.deleted === 1 ? "" : "s"}.` });
      setTimeout(() => setBulkMsg(null), 5000);
    },
    onError: (e) => setBulkMsg({ tone: "danger", text: bulkDeleteFailure(e) }),
    // A delete that failed part way has deleted the records before it.
    onSettled: () => {
      qc.invalidateQueries({ queryKey: ["records"] });
      qc.invalidateQueries({ queryKey: ["dimensions"] });
      invalidateModelData(qc);
    },
  });
  const askDeletePicked = async () => {
    setBulkMsg(null);
    const ids = pickedIds;
    let total: number;
    try {
      total = (await api.deleteRecords(ids, true)).deleted;
    } catch (e) {
      setBulkMsg({ tone: "danger", text: bulkDeleteFailure(e) });
      return;
    }
    const withThem = total - ids.length;
    confirmBulk({
      title: `Delete ${ids.length} record${ids.length === 1 ? "" : "s"}?`,
      body: `${ids.length === 1 ? "This record" : `These ${ids.length} records`} will be permanently removed${withThem > 0 ? `, with ${withThem} linked record${withThem === 1 ? "" : "s"} their delete rules take with them` : ""}.`,
      confirmLabel: "Delete", destructive: true, onConfirm: () => deletePicked.mutate(ids),
    });
  };

  const syncForm = useMutation({
    mutationFn: () => api.syncForm(formId),
    onSuccess: (data) => {
      invalidateModelData(qc);
      qc.invalidateQueries({ queryKey: ["records"] });
      const msg = syncResultMessage(data);
      setSyncMsg(msg);
      // A warning stays until it is read; it says what was not posted.
      if (msg.tone === "success") setTimeout(() => setSyncMsg(null), 5000);
    },
    onError: (err: Error) => {
      setSyncMsg(syncFailure(err));
      // The list's permissions said sync; reload them so the button follows the server.
      if (syncRefused(err)) qc.invalidateQueries({ queryKey: ["forms"] });
      setTimeout(() => setSyncMsg(null), 6000);
    },
  });

  // The export holds the records the list shows, in its order — every
  // page of them.
  const exportRecords = useMutation({
    mutationFn: () => api.exportFormRecords(formId, "xlsx", { ...query, limit: undefined }),
    onSuccess: ({ blob, filename }) => downloadBlob(blob, filename),
  });

  // Copy the records the list shows into another period (their date field
  // moved): last month's matches and loans brought into this month's close.
  const dateFields = (form?.fields ?? []).filter(fd => fd.type === "date");
  const typedCode = (form?.fields ?? []).some(fd => fd.type === "text" && fd.code);
  const [copyOpen, setCopyOpen] = useState(false);
  const [copyField, setCopyField] = useState("");
  const [copyValue, setCopyValue] = useState("");
  const [copyMsg, setCopyMsg] = useState<SyncMessage | null>(null);
  const copyRecords = useMutation({
    mutationFn: () => api.copyRecords(formId, records.map(r => r.id), copyField || dateFields[0]?.name || "", copyValue),
    onSuccess: (data) => {
      qc.invalidateQueries({ queryKey: ["records"] });
      invalidateModelData(qc);
      setCopyOpen(false);
      setCopyMsg({ tone: "success", text: `Copied ${data.copied} record${data.copied === 1 ? "" : "s"}.` });
      setTimeout(() => setCopyMsg(null), 5000);
    },
    onError: (e) => {
      const errs = (e as ApiError).body?.errors as FormImportRowError[] | undefined;
      setCopyMsg({ tone: "danger", text: errs?.length ? `Nothing was copied: ${errs[0].message}` : (e as Error).message });
    },
  });
  const importRecords = useMutation({
    mutationFn: async (file: File) => {
      if (file.name.toLowerCase().endsWith(".csv")) {
        return api.importFormRecords(formId, await file.text());
      }
      return api.importFormRecordsXlsx(formId, await fileToBase64(file));
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["records"] });
      invalidateModelData(qc);
      setImportErrors(null);
    },
    onError: (e) => setImportErrors((e as ApiError).body?.errors as FormImportRowError[] | undefined ?? null),
    onMutate: () => setImportErrors(null),
  });

  const filtered = search !== "" || filters.length > 0 || (fixedFilters?.length ?? 0) > 0 || (followFilters?.length ?? 0) > 0;
  const statusChoices = page?.statuses ?? (hasStatus ? ["draft", "submitted", "approved", "rejected"] : []);

  // The panel fills its widget's box: the head and filters keep their
  // height and the list takes the rest, scrolling inside it. A list capped at
  // 360px ran 60px past a 420px box, its last record under the box's edge
  // (a ninth restaurant added and not to be seen, 2026-11-05).
  return (
    <div className="mvx-records-fill">
      <div>
        <div className="mvx-panel-head">
          <div className="mvx-panel-head__titles">
            <span className="mvx-panel-head__title">{title || form.label}</span>
            {(fixedFilters ?? []).length > 0 && (
              <span className="mvx-panel-head__note" title="Set on this widget">
                <Lock size={11} aria-hidden="true" />
                {(fixedFilters ?? []).map((f, i) => (
                  <React.Fragment key={i}>
                    <Txt>{i > 0 && " · "}</Txt>
                    <span aria-label={`Filter set on this widget: ${describeFilter(f, allCols, dims, metrics, dateFormat)}`}>{describeFilter(f, allCols, dims, metrics, dateFormat)}</span>
                  </React.Fragment>
                ))}
              </span>
            )}
            {(followFilters ?? []).length > 0 && (
              <span className="mvx-panel-head__note" title="Follows the record selected on the dashboard">
                <Link2 size={11} aria-hidden="true" />
                {(followFilters ?? []).map((f, i) => (
                  <React.Fragment key={i}>
                    <Txt>{i > 0 && " · "}</Txt>
                    <span aria-label={`Follows the dashboard's selection: ${describeFilter(f, allCols, dims, metrics, dateFormat)}`}>{describeFilter(f, allCols, dims, metrics, dateFormat)}</span>
                  </React.Fragment>
                ))}
              </span>
            )}
          </div>
          <div className="mvx-panel-head__actions">
            {newRecordButton && canCreate && (
              <Button
                size="sm"
                variant="primary"
                leadingIcon={<PlusIcon size={13} />}
                onClick={() => { setDraft({ ...defaultsOf(form), ...prefill }); setNewStatusPick(null); createRecord.reset(); setShowNewRecord(true); closeEditor(); }}
              >
                {newRecordLabel(form)}
              </Button>
            )}
            <ActionsMenu label={`${form.label} actions`} items={[
              { label: exportRecords.isPending ? "Exporting…" : "Export", icon: <Download size={14} />, disabled: exportRecords.isPending, onSelect: () => exportRecords.mutate() },
              // Import creates records: offered only to a caller who may create one.
              ...(canCreate ? [{ label: importRecords.isPending ? "Importing…" : "Import", icon: <Upload size={14} />, disabled: importRecords.isPending, onSelect: () => importRef.current?.click() }] : []),
              // Sync re-posts the records into the grids: only a table that posts into one has it.
              ...(canSync && form.posts ? [{ label: syncForm.isPending ? "Syncing…" : "Sync to grid", icon: <RefreshCw size={14} />, disabled: syncForm.isPending, onSelect: () => { setSyncMsg(null); syncForm.mutate(); } }] : []),
              // Copies are new records: offered to a caller who may create one, in a table with a date field and server-given codes.
              ...(canCreate && dateFields.length > 0 && !typedCode && records.length > 0 ? [{ label: "Copy to another period…", icon: <Copy size={14} />, onSelect: () => { setCopyMsg(null); setCopyOpen(true); } }] : []),
            ]} />
            {canCreate && (
              <input
                ref={importRef}
                type="file"
                aria-label={`Import records into ${form.label}`}
                accept=".csv,.xlsx,text/csv,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
                style={{ display: "none" }}
                onChange={(e) => {
                  const file = e.target.files?.[0];
                  e.target.value = "";
                  if (file) importRecords.mutate(file);
                }}
              />
            )}
          </div>
        </div>
        <Dialog open={copyOpen} onClose={() => setCopyOpen(false)} title={`Copy ${records.length} record${records.length === 1 ? "" : "s"} to another period`} width={440}>
          <div style={{ display: "grid", gap: 12 }}>
            <p style={{ margin: 0, fontSize: 13 }}>The records this list shows are copied as new records of yours, with new codes<Txt>{createStatusesOf(form).length ? ", as drafts" : ""}</Txt><Txt>. Only the date below changes.</Txt></p>
            {dateFields.length > 1 && (
              <Field label="Date to move">
                <Select value={copyField || dateFields[0].name} onChange={e => setCopyField(e.target.value)}>
                  {dateFields.map(fd => <option key={fd.name} value={fd.name}>{fd.label || fd.name}</option>)}
                </Select>
              </Field>
            )}
            <Field label={`New ${(dateFields.find(fd => fd.name === (copyField || dateFields[0]?.name))?.label ?? "date").toLowerCase()}`}>
              <DateInput value={copyValue} format={dateFormat} live onCommit={setCopyValue} className="mvx-input" ariaLabel="New date" />
            </Field>
            <div style={{ display: "flex", justifyContent: "flex-end", gap: 8 }}>
              <Button variant="ghost" onClick={() => setCopyOpen(false)}>Cancel</Button>
              <Button disabled={!copyValue || copyRecords.isPending} onClick={() => copyRecords.mutate()}>{copyRecords.isPending ? "Copying…" : "Copy"}</Button>
            </div>
          </div>
        </Dialog>
        {copyMsg && (
          <InlineAlert tone={copyMsg.tone}>{copyMsg.text}</InlineAlert>
        )}
        {syncMsg && (
          <InlineAlert tone={syncMsg.tone}>
            {syncMsg.text}
          </InlineAlert>
        )}
        {exportRecords.isError && (
          <InlineAlert tone="danger">Export failed — {(exportRecords.error as Error).message}</InlineAlert>
        )}
        {importRecords.isError && (
          <div>
            <InlineAlert tone="danger">{(importRecords.error as Error).message}</InlineAlert>
            {importErrors && importErrors.length > 0 && (
              <div className="mvx-table-wrap" style={{ margin: "8px 16px" }}>
                <table className="mvx-table mvx-table--compact">
                  <thead><tr><th>Row</th><th>Column</th><th>Problem</th></tr></thead>
                  <tbody>
                    {importErrors.map((e, i) => (
                      <tr key={i}>
                        <td>{e.row}</td>
                        <td className="mvx-admin-mono">{e.column}</td>
                        <td>{e.message}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        )}
      </div>

      {/* New record form: offered when the widget has the button and the server lets this caller create */}
      {newRecordButton && canCreate && showNewRecord && (
        <Dialog open onClose={() => setShowNewRecord(false)} title={newRecordLabel(form)} width={640}>
          <div style={{ display: "flex", flexDirection: "column", gap: 14 }}>
            <RecordFields form={form} forms={forms} draft={draft} setDraft={setDraft} dims={dims} metrics={metrics} revisionId={revisionId}
              readOnlyOut={f => postsMember(form, f)} />
            {/* The statuses the server accepts for this caller; no choice when there is one. */}
            {hasStatus && createStatuses.length > 1 && (
              <Field label={statusFieldOf(form)?.label || "Status"}>
                <Select value={newStatus} onChange={(e) => setNewStatusPick(e.target.value)} style={{ alignSelf: "flex-start" }}>
                  {createStatuses.map((s) => (
                    <option key={s} value={s}>{s}</option>
                  ))}
                </Select>
              </Field>
            )}
            <div style={{ display: "flex", gap: 8 }}>
              <Button variant="primary" loading={createRecord.isPending} loadingLabel="Saving…" onClick={() => createRecord.mutate()}>
                Save
              </Button>
              <Button variant="ghost" onClick={() => setShowNewRecord(false)}>Cancel</Button>
            </div>
            {createRecord.isError && <p className="mvx-admin-error">{(createRecord.error as Error).message}</p>}
          </div>
        </Dialog>
      )}

      {/* Search, filters and how many match */}
      <FilterBar className="mvx-filter-bar--inset">
        <FilterBarGroup>
          <SearchInput value={searchText} onChange={e => setSearchText(e.target.value)} placeholder="Search records…" width={220}
            aria-label={`Search ${form.label}`} />
          <Button size="sm" variant="ghost" leadingIcon={<Filter size={13} />} onClick={() => setBuildingFilter(v => !v)} aria-expanded={buildingFilter}>
            Filter
          </Button>
          {filters.map((f, i) => (
            <FilterChip key={i} active aria-label={`Remove filter: ${describeFilter(f, cols, dims, metrics, dateFormat)}`}
              onClick={() => setFilters(fs => fs.filter((_, j) => j !== i))} onClear={() => setFilters(fs => fs.filter((_, j) => j !== i))}>
              {describeFilter(f, cols, dims, metrics, dateFormat)}
            </FilterChip>
          ))}
        </FilterBarGroup>
        <FilterBarGroup>
          <span className="mvx-admin-muted" style={{ fontSize: 12 }} aria-live="polite">
            {recLoaded ? (filtered ? `${total} matching record${total === 1 ? "" : "s"}` : `${total} record${total === 1 ? "" : "s"}`) : ""}
          </span>
        </FilterBarGroup>
      </FilterBar>
      {buildingFilter && (
        <FilterBuilder cols={cols} dims={dims} metrics={metrics} statuses={statusChoices}
          onAdd={f => { setFilters(fs => [...fs, f]); setBuildingFilter(false); }}
          onCancel={() => setBuildingFilter(false)} />
      )}
      {listError && <InlineAlert tone="danger">Records could not be read — {(listError as Error).message}</InlineAlert>}
      {pickedIds.length > 0 && (
        <div style={{ display: "flex", alignItems: "center", gap: 8, padding: "0 16px 8px" }}>
          <span style={{ fontSize: 13 }} aria-live="polite">{pickedIds.length} selected</span>
          <Button size="sm" variant="danger" leadingIcon={<Trash2 size={13} />} loading={deletePicked.isPending} loadingLabel="Deleting…" onClick={askDeletePicked}>
            Delete selected
          </Button>
          <Button size="sm" variant="ghost" onClick={() => pick(pickedIds, false)}>Clear</Button>
        </div>
      )}
      {bulkMsg && <InlineAlert tone={bulkMsg.tone}>{bulkMsg.text}</InlineAlert>}
      {bulkConfirmElement}

      {/* Records table */}
      {recLoading ? <LoadingState /> : (
        <div className="mvx-table-wrap" style={{ overflowY: "auto", flex: "1 1 auto", minHeight: 120, marginBottom: 12 }}>
          <table className="mvx-table mvx-table--compact mvx-records-table">
            <thead>
              <tr>
                {deletable.length > 0 && (
                  <th className="mvx-cell--select" style={{ width: 32 }}>
                    <Checkbox label="" aria-label="Select every record shown"
                      checked={pickedIds.length > 0 && pickedIds.length === deletable.length}
                      indeterminate={pickedIds.length > 0 && pickedIds.length < deletable.length}
                      onChange={(e) => pick(deletable.map((r) => r.id), e.target.checked)} />
                  </th>
                )}
                {cols.map((c) => {
                  const sorted = sort?.field === c.key ? (sort.desc ? "descending" : "ascending") : undefined;
                  return (
                    <th key={c.key} aria-sort={c.field?.multiple ? undefined : sorted ?? "none"} className={c.kind === "number" ? "mvx-cell--num" : undefined}>
                      {/* A list of members has no order to sort by. */}
                      {c.field?.multiple ? <Txt>{c.label}</Txt> : (
                      <button type="button" className="mvx-th-sort" onClick={() => setSort(s => nextSort(s, c.key))}
                        title={`Sort by ${c.label}`}
                        style={{ all: "unset", cursor: "pointer", display: "inline-flex", alignItems: "center", gap: 4 }}>
                        {c.label}
                        {sorted === "ascending" && <ArrowUp size={12} aria-hidden="true" />}
                        {sorted === "descending" && <ArrowDown size={12} aria-hidden="true" />}
                      </button>
                      )}
                    </th>
                  );
                })}
                <th style={{ width: 70 }} />
              </tr>
            </thead>
            <tbody>
              {records.map((rec) => {
                // The server says what this caller may do with each record;
                // none of it is offered when it says nothing (an older server).
                const statuses = recordStatusOptions(rec);
                const isEditing = editingRecord?.id === rec.id;
                // A record that is a member selects it for the dashboard; any other opens.
                const code = selection ? memberCodeOf(form, rec.data) : "";
                const isSelected = !!code && code === selection?.code;
                const choose = () => (code ? selection!.onSelect(code) : setOpened(rec));
                return (
                  <tr key={rec.id} style={isEditing ? { background: "var(--color-brand-50)" } : undefined}
                    className={isSelected ? "mvx-row-link mvx-row--selected" : "mvx-row-link"} tabIndex={0}
                    title={code ? "Select the record: the dashboard shows what belongs to it" : "Open the record"}
                    aria-selected={code ? isSelected : undefined}
                    onClick={(e) => { if (!(e.target as HTMLElement).closest("button, select, a, input, textarea")) choose(); }}
                    onKeyDown={(e) => { if (e.key === "Enter" && e.target === e.currentTarget) choose(); }}>
                    {deletable.length > 0 && (
                      <td className="mvx-cell--select" onClick={(e) => e.stopPropagation()}>
                        {rec.permissions?.delete && (
                          <Checkbox label="" aria-label={`Select ${recordTitle(form, rec)}`} checked={pickedIds.includes(rec.id)}
                            onChange={(e) => pick([rec.id], e.target.checked)} />
                        )}
                      </td>
                    )}
                    {cols.map((c) => {
                      if (c.kind === "status") {
                        return (
                          <td key={c.key}>
                            {statuses.changeable && !isEditing ? (
                              <Select
                                value={rec.status}
                                onChange={(e) => updateStatus.mutate({ id: rec.id, status: e.target.value })}
                                aria-label={`Record ${inSentence(c.label)}`}
                              >
                                {statuses.options.map((s) => (
                                  <option key={s} value={s} disabled={s === ""}>{statusLabel(s)}</option>
                                ))}
                              </Select>
                            ) : (
                              <RecordStatusBadge status={rec.status} />
                            )}
                          </td>
                        );
                      }
                      if (c.key === "created_at") {
                        return <td key={c.key} className="mvx-admin-muted mvx-cell--nowrap">{localDate(rec.created_at, dateFormat)}</td>;
                      }
                      return <td key={c.key} className={cellClass(c, tokenCols.has(c.key))}>{c.field ? <RecordFieldValue form={form} f={c.field} data={rec.data} dims={dims} metrics={metrics} /> : String(rec.data[c.key] ?? "—")}</td>;
                    })}
                    <td style={{ whiteSpace: "nowrap" }}>
                      <div style={{ display: "flex", gap: 2 }}>
                        {code && (
                          <IconButton aria-label="Open record" title="Open" size={26} onClick={() => setOpened(rec)}>
                            <Eye size={13} />
                          </IconButton>
                        )}
                        {rec.permissions?.edit && (
                          <IconButton
                            aria-label={isEditing ? "Cancel editing record" : "Edit record"}
                            title={isEditing ? "Cancel" : "Edit"}
                            size={26}
                            onClick={() => {
                              if (isEditing) {
                                closeEditor();
                              } else {
                                setEditing({ id: rec.id, openedStatus: rec.status, readAt: rec.updated_at });
                                setEditDraft({ ...rec.data });
                                setEditStatusPick(null);
                                setEditNotice(null);
                                saveEdit.reset();
                                setShowNewRecord(false);
                              }
                            }}
                          >
                            {isEditing ? <XIcon size={13} /> : <PencilIcon size={13} />}
                          </IconButton>
                        )}
                        {rec.permissions?.delete && (
                          <DeleteRecordButton record={rec} withPlan={!!form.keeps_dimension_id}
                            onDeleted={() => { setRecordError(null); if (editing?.id === rec.id) closeEditor(); }}
                            onError={(message) => setRecordError({ recordId: rec.id, message })} />
                        )}
                      </div>
                    </td>
                  </tr>
                );
              })}
              {records.length === 0 && (
                <tr><td colSpan={cols.length + 1 + (deletable.length > 0 ? 1 : 0)} className="mvx-admin-muted" style={{ textAlign: "center", padding: 24 }}>
                  {filtered ? "No records match." : "No records yet."}
                </td></tr>
              )}
            </tbody>
          </table>
        </div>
      )}
      {records.length < total && (
        <div style={{ padding: "0 16px 12px" }}>
          <Button size="sm" variant="ghost" loading={isFetching} loadingLabel="Loading…" onClick={() => setPaging({ key: listKey, pages: pages + 1 })}>
            Show more ({records.length} of {total})
          </Button>
        </div>
      )}
      {shownRecordError && (
        <InlineAlert tone="danger" className="mvx-toolbar--spaced">
          {shownRecordError}
        </InlineAlert>
      )}
      {editNotice && (
        <InlineAlert tone="warning" className="mvx-toolbar--spaced">{editNotice}</InlineAlert>
      )}

      {opened && (
        <RecordDialog form={form} forms={forms} record={opened} revisionId={revisionId} onClose={() => setOpened(null)} />
      )}

      {/* Edit record form: a dialog over the list, where the person is,
          not a panel below a long list they would have to scroll to. */}
      {editingRecord && (
        <Dialog open onClose={closeEditor} title={`Edit ${recordTitle(form, editingRecord)}`} width={640}>
          <div style={{ display: "flex", flexDirection: "column", gap: 14 }}>
            {statusMovedMeanwhile && (
              <InlineAlert tone="warning">
                This record was moved to {statusLabel(editingRecord.status)} while you were editing it. Saving keeps that status unless you pick another.
              </InlineAlert>
            )}
            <RecordFields form={form} forms={forms} draft={editDraft} setDraft={setEditDraft} dims={dims} metrics={metrics} revisionId={revisionId}
              record={editingRecord}
              readOnlyOut={f => postsMember(form, f) && !!me && editingRecord.created_by === me.user_id} />
            {editStatusOptions.options.length > 0 && (
              <Field label={statusFieldOf(form)?.label || "Status"}>
                <Select
                  value={pickedStatus ?? editingRecord.status}
                  onChange={(e) => setEditStatusPick({ from: editingRecord.status, to: e.target.value })}
                  disabled={!editStatusOptions.changeable}
                  style={{ alignSelf: "flex-start" }}
                >
                  {editStatusOptions.options.map((s) => (
                    <option key={s} value={s} disabled={s === ""}>{statusLabel(s)}</option>
                  ))}
                </Select>
              </Field>
            )}
            <div style={{ display: "flex", gap: 8 }}>
              <Button variant="primary" loading={saveEdit.isPending} loadingLabel="Saving…" onClick={() => saveEdit.mutate()}>
                Save
              </Button>
              <Button onClick={closeEditor}>Cancel</Button>
            </div>
            {saveEdit.isError && <p className="mvx-admin-error">{(saveEdit.error as Error).message}</p>}
          </div>
        </Dialog>
      )}
    </div>
  );
}
