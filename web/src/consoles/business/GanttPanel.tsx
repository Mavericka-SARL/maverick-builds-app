/**
 * A table's records as a Gantt chart (widget_type "gantt"): each record a
 * bar from its start to its end date, its baseline drawn under it, the part
 * done filled, a record without an end a milestone, and an arrow from the
 * record it follows — red when it starts before that one ends. Until
 * 2026-11-27 a timeline was a grid of glyphs coloured by highlight rules and
 * the dependencies were checked, not drawn (development-programme build).
 *
 * How it is read and moved about follows the planning tools people know
 * (MS Project, Smartsheet, TeamGantt, Jira, Bryntum), owner 2026-11-28:
 *  - a bar (or its name) clicked opens a card with its dates, duration, slip
 *    against the baseline, progress, what it follows and what follows it, the
 *    record's other fields and Open; double-click opens the record. The bars
 *    it is linked to stay lit, the rest dim.
 *  - Ctrl/⌘ + wheel, or a trackpad pinch, zooms about the date under the
 *    pointer; − / + / Fit / Today in the toolbar, and + − 0 keys. A plain
 *    wheel scrolls the page as everywhere else. Dragging the empty timeline
 *    pans it.
 *  - a two-tier scale (year over quarters, month over weeks or days) that
 *    follows the zoom; weekends shaded at the day scale.
 *  - groups fold, each with a summary bar from its first start to its last end.
 *  - a bar whose finish moved from its baseline says by how much (+31 d).
 *  - with "drag_dates" on (owner 2026-11-28, opt-in per widget), a bar moved
 *    or stretched at either end changes the record's start and end dates —
 *    for whoever may edit the record, a field a workflow stamps excepted —
 *    saved as an edit in the record would be (PUT /api/records/{id}, so the
 *    server's checks, locks and the model's own rules apply), with Undo.
 *
 * The records are read as the records widget reads them (POST
 * /api/forms/{id}/records/query): the reader's access, the widget's fixed
 * filters and the dashboard selection it follows.
 */
import { Fragment, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode,
  type KeyboardEvent as ReactKeyboardEvent, type MouseEvent as ReactMouseEvent, type PointerEvent as ReactPointerEvent } from "react";
import { createPortal } from "react-dom";
import { useMutation, useQuery, useQueryClient, keepPreviousData } from "@tanstack/react-query";
import { ChevronDown, ChevronRight, ExternalLink, Scan, X, ZoomIn, ZoomOut } from "lucide-react";
import { api, type FormDef, type FormField, type FormRecord, type GanttSettings, type Metric, type RecordFilter, type DevDimension } from "../../api/client";
import { Button, IconButton, LoadingState, EmptyState, ErrorState, Txt } from "../../ui";
import { invalidateModelData } from "../modelDataQueries";
import { RecordDialog, RecordFieldValue } from "./RecordLinks";
import { useDateFormat } from "../dateFormat";
import { formatIsoDate } from "../dateSerial";

type Unit = "day" | "week" | "month" | "quarter" | "year";
/** The scales offered, finest first, each with the pixels per day it opens at. */
const UNITS: { unit: Unit; label: string; px: number }[] = [
  { unit: "day", label: "Days", px: 32 },
  { unit: "week", label: "Weeks", px: 9 },
  { unit: "month", label: "Months", px: 3.2 },
  { unit: "quarter", label: "Quarters", px: 1.1 },
  { unit: "year", label: "Years", px: 0.35 },
];
/** The scale's finer tier at px per day: the finest unit whose label fits. */
function unitFor(px: number): Unit {
  if (px >= 22) return "day";
  if (px * 7 >= 44) return "week";
  if (px * 30.4 >= 40) return "month";
  if (px * 91 >= 40) return "quarter";
  return "year";
}
/** The coarser tier above each. */
const TOP: Record<Unit, Unit | null> = { day: "month", week: "month", month: "year", quarter: "year", year: null };
const MAX_PX = 64;
const MIN_PX = 0.12;

const ROW_H = 30;
const LABEL_W = 240;
const TIER_H = 20;
const HEADER_H = TIER_H * 2;
const PALETTE = ["--color-chart-1", "--color-chart-2", "--color-chart-3", "--color-chart-4", "--color-chart-5",
  "--color-chart-6", "--color-chart-7", "--color-chart-8", "--color-chart-9", "--color-chart-10"];
const DAY = 86_400_000;
// The width a timeline fits in before its box is measured: a full-width widget's.
const FIT_PX = 860;

const dateOf = (v: unknown): number | null => {
  if (typeof v !== "string" || !/^\d{4}-\d{2}-\d{2}/.test(v)) return null;
  const t = Date.parse(v.slice(0, 10) + "T00:00:00Z");
  return Number.isNaN(t) ? null : t;
};
const text = (v: unknown): string => (v == null ? "" : typeof v === "string" ? v : String(v));
const iso = (t: number) => new Date(t).toISOString().slice(0, 10);
const days = (n: number) => `${n} day${Math.abs(n) === 1 ? "" : "s"}`;
const monthName = new Intl.DateTimeFormat(undefined, { month: "short", timeZone: "UTC" });

function floorTo(unit: Unit, t: number): number {
  const d = new Date(t);
  const y = d.getUTCFullYear(), m = d.getUTCMonth();
  switch (unit) {
    case "day": return Date.UTC(y, m, d.getUTCDate());
    case "week": { const day = Date.UTC(y, m, d.getUTCDate()); return day - ((new Date(day).getUTCDay() + 6) % 7) * DAY; }
    case "month": return Date.UTC(y, m, 1);
    case "quarter": return Date.UTC(y, m - (m % 3), 1);
    case "year": return Date.UTC(y, 0, 1);
  }
}
function stepFrom(unit: Unit, t: number): number {
  const d = new Date(t);
  switch (unit) {
    case "day": return t + DAY;
    case "week": return t + 7 * DAY;
    case "month": return Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + 1, 1);
    case "quarter": return Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + 3, 1);
    case "year": return Date.UTC(d.getUTCFullYear() + 1, 0, 1);
  }
}
function tickLabel(unit: Unit, t: number, tier: "top" | "bottom"): string {
  const d = new Date(t);
  const mon = monthName.format(d);
  if (tier === "top") return unit === "month" ? `${mon} ${d.getUTCFullYear()}` : String(d.getUTCFullYear());
  switch (unit) {
    case "day": return String(d.getUTCDate());
    case "week": return `${d.getUTCDate()} ${mon}`;
    case "month": return mon;
    case "quarter": return `Q${d.getUTCMonth() / 3 + 1}`;
    case "year": return String(d.getUTCFullYear());
  }
}

interface Bar {
  id: string;
  rec: FormRecord;
  code: string;
  label: string;
  group: string;
  start: number;
  end: number | null;
  baseStart: number | null;
  baseEnd: number | null;
  progress: number | null;
  color: string;
  after: string;
}
const isMilestone = (b: Bar) => b.end == null || b.end <= b.start;
/** The last day a bar covers. */
const lastDay = (b: Bar) => (isMilestone(b) ? b.start : b.end!);
/** Days a bar's finish (a milestone's date) moved from its baseline; null without one. */
function slipOf(b: Bar): number | null {
  if (isMilestone(b)) return b.baseStart != null ? Math.round((b.start - b.baseStart) / DAY) : null;
  return b.baseEnd != null ? Math.round((b.end! - b.baseEnd) / DAY) : null;
}
const slipText = (n: number) => (n > 0 ? `+${n} d` : `−${-n} d`);

type DragMode = "move" | "start" | "end";

type Row = { kind: "group"; label: string; key: string; from: number; to: number; count: number } | { kind: "bar"; bar: Bar };

export function GanttPanel({ form, revisionId, settings, fixedFilters, followFilters, title }: {
  form: FormDef;
  revisionId: string;
  settings: GanttSettings;
  fixedFilters?: RecordFilter[];
  followFilters?: RecordFilter[];
  title?: string;
}) {
  // Pixels per day a person zoomed to; null: the whole plan fits the box.
  const [chosenPx, setChosenPx] = useState<number | null>(null);
  // The timeline's box, measured: until a person zooms, the whole span fits
  // it — at the Years scale a 2026–2029 plan ran 118 px past the right edge
  // of a full-width widget, its last bars cut (2026-11-27).
  const [scrollEl, setScrollEl] = useState<HTMLDivElement | null>(null);
  // The same box, for what moves its scroll position.
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const [avail, setAvail] = useState<number | null>(null);
  useEffect(() => {
    if (!scrollEl) return;
    const ro = new ResizeObserver(([e]) => setAvail(Math.floor(e.contentRect.width)));
    ro.observe(scrollEl);
    return () => ro.disconnect();
  }, [scrollEl]);
  // Today's line: the day the widget opened.
  const [today] = useState(() => Date.now());
  const [selected, setSelected] = useState<string | null>(null);
  const [opened, setOpened] = useState<FormRecord | null>(null);
  const [hoverRow, setHoverRow] = useState<number | null>(null);
  // The bar under the pointer; the tip follows the pointer itself (HoverTip), so moving over a bar redraws nothing else.
  const [tip, setTip] = useState<{ bar: Bar; x: number; y: number } | null>(null);
  const [root, setRoot] = useState<HTMLDivElement | null>(null);
  // A card opened from the keyboard takes the focus, and gives it back to its bar.
  const [cardFocus, setCardFocus] = useState(false);
  const [collapsed, setCollapsed] = useState<Set<string>>(() => new Set());
  const [panning, setPanning] = useState(false);
  // A bar being moved or stretched (drag_dates): where it would go, shown
  // while the pointer is down, saved when it is let go.
  const drag = useRef<{ bar: Bar; mode: DragMode; x0: number; moved: boolean; start: number; end: number | null } | null>(null);
  const [dragView, setDragView] = useState<{ id: string; start: number; end: number | null; mode: DragMode; x: number; y: number } | null>(null);
  const justDragged = useRef(false);
  const [moveNote, setMoveNote] = useState<{ tone: "success" | "danger"; text: string; undo?: () => void } | null>(null);
  const dateFormat = useDateFormat();
  const showDate = (t: number) => dateFormat ? formatIsoDate(iso(t), dateFormat)
    : new Date(t).toLocaleDateString(undefined, { day: "numeric", month: "short", year: "numeric", timeZone: "UTC" });

  const filters = useMemo(() => [...(fixedFilters ?? []), ...(followFilters ?? [])], [fixedFilters, followFilters]);
  const queryKey = ["gantt", form.id, JSON.stringify(filters), settings.start_field];
  const { data: page, isLoading, error } = useQuery({
    queryKey,
    queryFn: () => api.queryRecords(form.id, { filters, sort: [{ field: settings.start_field }], limit: 1000 }),
    placeholderData: keepPreviousData,
    // Every two seconds, an unchanged poll a 304 (records_change_scope.go):
    // it read its 1,000 records every 20 s whether or not one changed.
    refetchInterval: 2000,
  });
  const { data: dimsRaw = [] } = useQuery({ queryKey: ["dimensions"], queryFn: api.getDimensions });
  const dims = dimsRaw as DevDimension[];
  // What the details card and Open need: the record's other fields read as the record reads them.
  const { data: metricsRaw = [] } = useQuery({ queryKey: ["metrics", revisionId], queryFn: () => api.getMetrics(revisionId), enabled: !!revisionId && !!selected });
  const { data: formsRaw = [] } = useQuery({ queryKey: ["forms", revisionId], queryFn: () => api.listForms(revisionId || undefined), enabled: !!opened });

  const fieldOf = (name?: string) => (name ? form.fields.find(f => f.name === name) : undefined);
  const codeField = form.fields.find(f => f.type === "autocode") ?? form.fields.find(f => f.code);
  const labelField = fieldOf(settings.label_field) ?? (form.member_label_field ? fieldOf(form.member_label_field) : undefined) ?? form.fields.find(f => f.type === "text");
  // A dimension field's value is a member code: shown by the member's label.
  const memberLabel = useMemo(() => {
    const byDim = new Map<string, Map<string, string>>();
    for (const d of dims) byDim.set(d.id, new Map((d.members ?? []).map(m => [m.code, m.label || m.code])));
    return (fieldName: string | undefined, v: unknown) => {
      const f = fieldOf(fieldName);
      const s = text(v);
      return f?.type === "dimension" && f.dimension_id ? byDim.get(f.dimension_id)?.get(s) ?? s : s;
    };
  }, [dims, form]); // eslint-disable-line react-hooks/exhaustive-deps

  const bars: Bar[] = useMemo(() => {
    const colors = new Map<string, string>();
    const out: Bar[] = [];
    for (const rec of page?.records ?? []) {
      const start = dateOf(rec.data[settings.start_field]);
      if (start == null) continue;
      const colorKey = settings.color_field ? (settings.color_field === "status" ? rec.status : text(rec.data[settings.color_field])) : "";
      if (!colors.has(colorKey)) colors.set(colorKey, PALETTE[colors.size % PALETTE.length]);
      const p = settings.progress_field ? Number(rec.data[settings.progress_field]) : NaN;
      out.push({
        id: rec.id,
        rec,
        code: codeField ? text(rec.data[codeField.name]) : rec.id,
        label: labelField ? text(rec.data[labelField.name]) : rec.id,
        group: settings.group_field ? memberLabel(settings.group_field, rec.data[settings.group_field]) : "",
        start,
        end: settings.end_field ? dateOf(rec.data[settings.end_field]) : null,
        baseStart: settings.baseline_start_field ? dateOf(rec.data[settings.baseline_start_field]) : null,
        baseEnd: settings.baseline_end_field ? dateOf(rec.data[settings.baseline_end_field]) : null,
        progress: Number.isFinite(p) ? Math.max(0, Math.min(1, p > 1 ? p / 100 : p)) : null,
        color: `var(${colors.get(colorKey)})`,
        after: settings.predecessor_field ? text(rec.data[settings.predecessor_field]) : "",
      });
    }
    out.sort((a, b) => a.group.localeCompare(b.group) || a.start - b.start);
    return out;
  }, [page, settings, codeField, labelField, memberLabel]);

  // Which ends of a bar may be dragged: drag_dates on, a record the reader may
  // edit and no field locking it, and date fields no workflow stamps.
  const startF = fieldOf(settings.start_field), endF = fieldOf(settings.end_field);
  const free = (f?: FormField) => !!f && !f.stamp_when && !f.hidden;
  const dragModes = (b: Bar) => {
    const p = b.rec.permissions;
    if (!settings.drag_dates || !p?.edit || p.locked_by) return { move: false, start: false, end: false };
    const s = free(startF), e = !!settings.end_field && free(endF);
    return { move: s && (b.end == null || e), start: s && !isMilestone(b) && e, end: e && !isMilestone(b) };
  };
  const qc = useQueryClient();
  const reschedule = useMutation({
    mutationFn: ({ rec, start, end }: { rec: FormRecord; start: number; end: number | null; label: string; was: { start: number; end: number | null }; undo?: boolean }) => {
      const data: Record<string, unknown> = { ...rec.data, [settings.start_field]: iso(start) };
      if (settings.end_field && end != null) data[settings.end_field] = iso(end);
      return api.updateRecord(rec.id, { data }, rec.updated_at);
    },
    // The bar stays where it was let go; a refusal puts it back.
    onMutate: ({ rec, start, end }) => {
      setMoveNote(null);
      qc.setQueryData(queryKey, (old: typeof page) => old ? {
        ...old, records: (old.records ?? []).map(r => r.id !== rec.id ? r : {
          ...r, data: { ...r.data, [settings.start_field]: iso(start), ...(settings.end_field && end != null ? { [settings.end_field]: iso(end) } : {}) },
        }),
      } : old);
    },
    onSuccess: (res, v) => {
      const span = (a: number, z: number | null) => z != null && z !== a ? `${showDate(a)} – ${showDate(z)}` : showDate(a);
      const after = res.record ?? { ...v.rec, data: { ...v.rec.data, [settings.start_field]: iso(v.start), ...(settings.end_field && v.end != null ? { [settings.end_field]: iso(v.end) } : {}) } };
      setMoveNote({
        tone: "success",
        text: v.undo ? `${v.label} is back on ${span(v.start, v.end)}.` : `${v.label}: ${span(v.start, v.end)} (was ${span(v.was.start, v.was.end)}).`,
        undo: v.undo ? undefined : () => reschedule.mutate({ rec: after, start: v.was.start, end: v.was.end, label: v.label, was: { start: v.start, end: v.end }, undo: true }),
      });
    },
    onError: (err: Error, v) => setMoveNote({ tone: "danger", text: `${v.label} was not moved — ${err.message}` }),
    onSettled: () => {
      qc.invalidateQueries({ queryKey: ["gantt", form.id] });
      qc.invalidateQueries({ queryKey: ["records", form.id] });
      void invalidateModelData(qc);
      // A model rule that moves the activities following it may answer a moment later.
      setTimeout(() => qc.invalidateQueries({ queryKey: ["gantt", form.id] }), 2000);
    },
  });
  // The bar as drawn: where a drag would put it, while it lasts.
  const shown = (b: Bar): Bar => dragView && dragView.id === b.id ? { ...b, start: dragView.start, end: dragView.end } : b;
  const cancelDrag = () => { drag.current = null; setDragView(null); };

  const byCode = useMemo(() => new Map(bars.filter(b => b.code).map(b => [b.code, b])), [bars]);
  const followers = useMemo(() => {
    const m = new Map<string, Bar[]>();
    for (const b of bars) if (b.after) m.set(b.after, [...(m.get(b.after) ?? []), b]);
    return m;
  }, [bars]);

  // The span: every bar and baseline, padded to whole months.
  const span = useMemo(() => {
    let lo = Infinity, hi = -Infinity;
    for (const b of bars) {
      for (const t of [b.start, b.end, b.baseStart, b.baseEnd]) if (t != null) { lo = Math.min(lo, t); hi = Math.max(hi, t); }
    }
    if (!Number.isFinite(lo)) return null;
    const first = new Date(lo), last = new Date(hi);
    const from = Date.UTC(first.getUTCFullYear(), first.getUTCMonth(), 1);
    const to = Date.UTC(last.getUTCFullYear(), last.getUTCMonth() + 1, 1);
    return { from, to, days: (to - from) / DAY };
  }, [bars]);

  // Room right of the last bar for its slip label.
  const padRight = settings.baseline_end_field || settings.baseline_start_field ? 52 : 12;
  const fit = avail != null ? Math.max(avail - LABEL_W - 2 - padRight, 200) : FIT_PX;
  const fitPx = span ? fit / span.days : 1;
  const px = chosenPx ?? fitPx;
  const from = span?.from ?? 0;
  const x = (t: number) => ((t - from) / DAY) * px;
  // Zoomed out past the whole plan, the scale goes on to the box's edge.
  const drawnTo = span ? Math.max(span.to, from + (fit / px) * DAY) : 0;
  const width = span ? Math.max(x(drawnTo), 200) + padRight : 200;
  const unit = unitFor(px);

  // Zooming keeps the date under the pointer (or the middle of the view) where it was.
  const anchor = useRef<{ t: number; cx: number } | null>(null);
  const zoomTo = (next: number | null, cx?: number) => {
    const target = next == null ? null : Math.min(MAX_PX, Math.max(MIN_PX, next));
    const sc = scrollRef.current;
    if (sc && span) {
      const at = cx ?? LABEL_W + (sc.clientWidth - LABEL_W) / 2;
      anchor.current = { t: from + ((sc.scrollLeft + at - LABEL_W) / px) * DAY, cx: at };
    }
    // Back at (or past) the whole plan's fit: fit it again, and keep fitting as the box resizes.
    setChosenPx(target == null || Math.abs(target - fitPx) / fitPx < 0.02 ? null : target);
  };
  useLayoutEffect(() => {
    const a = anchor.current, sc = scrollRef.current;
    if (!a || !sc) return;
    anchor.current = null;
    sc.scrollLeft = Math.max(0, LABEL_W + ((a.t - from) / DAY) * px - a.cx);
  }, [px, from]);

  // Ctrl/⌘ + wheel and a trackpad pinch (a wheel with ctrlKey) zoom; a plain
  // wheel scrolls as anywhere else. Listened to natively: React's wheel
  // listener is passive and could not keep the browser from zooming the page.
  useEffect(() => {
    if (!scrollEl) return;
    const h = (e: WheelEvent) => {
      if (!(e.ctrlKey || e.metaKey)) return;
      e.preventDefault();
      const delta = e.deltaY * (e.deltaMode === 1 ? 16 : 1);
      const cx = e.clientX - scrollEl.getBoundingClientRect().left;
      if (cx < LABEL_W) return;
      zoomTo(px * Math.exp(-delta * 0.0025), cx);
    };
    scrollEl.addEventListener("wheel", h, { passive: false });
    return () => scrollEl.removeEventListener("wheel", h);
  });

  // Rows: a group heading (folded or not), then its bars.
  const rows: Row[] = useMemo(() => {
    const out: Row[] = [];
    if (!settings.group_field) return bars.map(bar => ({ kind: "bar" as const, bar }));
    let head: Extract<Row, { kind: "group" }> | null = null;
    for (const b of bars) {
      if (!head || head.key !== b.group) {
        head = { kind: "group", label: b.group || "—", key: b.group, from: b.start, to: lastDay(b), count: 0 };
        out.push(head);
      }
      head.from = Math.min(head.from, b.start);
      head.to = Math.max(head.to, lastDay(b));
      head.count++;
      if (!collapsed.has(b.group)) out.push({ kind: "bar", bar: b });
    }
    return out;
  }, [bars, settings.group_field, collapsed]);
  const rowOf = new Map<string, number>();
  rows.forEach((r, i) => { if (r.kind === "bar") { rowOf.set(r.bar.id, i); if (r.bar.code) rowOf.set(r.bar.code, i); } });
  const height = rows.length * ROW_H;

  const scale = useMemo(() => {
    if (!span) return { bottom: [] as { t: number; label: string }[], top: [] as { t: number; end: number; label: string }[], weekends: [] as number[] };
    const bottom: { t: number; label: string }[] = [];
    for (let t = floorTo(unit, from); t < drawnTo; t = stepFrom(unit, t)) bottom.push({ t, label: tickLabel(unit, t, "bottom") });
    const top: { t: number; end: number; label: string }[] = [];
    const tu = TOP[unit];
    if (tu) for (let t = floorTo(tu, from); t < drawnTo; t = stepFrom(tu, t)) top.push({ t, end: stepFrom(tu, t), label: tickLabel(tu, t, "top") });
    const weekends: number[] = [];
    if (unit === "day") for (let t = from; t < drawnTo; t += DAY) { const d = new Date(t).getUTCDay(); if (d === 0 || d === 6) weekends.push(t); }
    return { bottom, top, weekends };
  }, [span, unit, from, drawnTo]);

  const selectedBar = selected ? bars.find(b => b.id === selected) ?? null : null;
  // The selected bar and those it is linked to stay lit.
  const related = useMemo(() => {
    if (!selectedBar) return null;
    const s = new Set<string>([selectedBar.id]);
    const pre = selectedBar.after ? byCode.get(selectedBar.after) : undefined;
    if (pre) s.add(pre.id);
    for (const f of followers.get(selectedBar.code) ?? []) s.add(f.id);
    return s;
  }, [selectedBar, byCode, followers]);

  // A bar chosen by its name may be off screen: brought into view.
  const reveal = (b: Bar) => {
    const sc = scrollRef.current;
    if (!sc) return;
    const left = x(b.start), right = x(lastDay(b) + DAY);
    const viewL = sc.scrollLeft, viewR = sc.scrollLeft + sc.clientWidth - LABEL_W;
    if (left < viewL || right > viewR) sc.scrollLeft = Math.max(0, left - 24);
    const i = rowOf.get(b.id);
    if (i != null) {
      const top = HEADER_H + i * ROW_H;
      if (top < sc.scrollTop + HEADER_H || top + ROW_H > sc.scrollTop + sc.clientHeight) sc.scrollTop = Math.max(0, top - HEADER_H - ROW_H);
    }
  };
  const choose = (b: Bar, bringIntoView = false, fromKeyboard = false) => {
    setTip(null);
    setCardFocus(fromKeyboard);
    if (b.group && collapsed.has(b.group)) setCollapsed(c => { const n = new Set(c); n.delete(b.group); return n; });
    setSelected(b.id);
    if (bringIntoView) requestAnimationFrame(() => reveal(b));
  };
  const closeCard = () => {
    const back = cardFocus && selected && scrollRef.current?.querySelector<SVGGElement>(`[data-gantt-id="${CSS.escape(selected)}"]`);
    setSelected(null);
    if (back) back.focus();
  };
  const zoomToBar = (b: Bar) => {
    const sc = scrollRef.current;
    if (!sc) return;
    const n = (lastDay(b) - b.start) / DAY + 1;
    const view = sc.clientWidth - LABEL_W;
    const next = Math.min(MAX_PX, Math.max(MIN_PX, (view * 0.7) / n));
    const mid = b.start + ((lastDay(b) + DAY - b.start) / 2);
    anchor.current = { t: mid, cx: LABEL_W + view / 2 };
    setChosenPx(Math.abs(next - fitPx) / fitPx < 0.02 ? null : next);
  };
  const scrollToToday = () => {
    const sc = scrollRef.current;
    sc?.scrollTo({ left: Math.max(0, x(today) - (sc.clientWidth - LABEL_W) / 2), behavior: "smooth" });
  };

  // Dragging the empty timeline pans it; a click there lets the selection go.
  const pan = useRef<{ x: number; y: number; left: number; top: number; moved: boolean } | null>(null);

  const onKeyDown = (e: ReactKeyboardEvent) => {
    const tag = (e.target as HTMLElement).tagName;
    if (tag === "INPUT" || tag === "SELECT" || tag === "TEXTAREA") return;
    if (e.key === "Escape" && drag.current) { cancelDrag(); return; }
    if (e.key === "Escape" && selected) { closeCard(); return; }
    if (e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === "+" || e.key === "=") { e.preventDefault(); zoomTo(px * 1.5); }
    else if (e.key === "-" || e.key === "_") { e.preventDefault(); zoomTo(px / 1.5); }
    else if (e.key === "0") { e.preventDefault(); zoomTo(null); }
  };

  if (isLoading && !page) return <LoadingState label="Loading the timeline…" />;
  if (error) return <ErrorState message={(error as Error).message} />;
  if (bars.length === 0 || !span) return <EmptyState label={`No ${form.label || form.name} with a ${fieldOf(settings.start_field)?.label ?? settings.start_field} to show.`} />;

  const todayIn = today >= from && today <= drawnTo;
  const isMac = typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform);
  const zoomHint = (isMac ? "Pinch or ⌘ + scroll to zoom, drag to pan" : "Ctrl + scroll to zoom, drag to pan")
    + (settings.drag_dates ? "; drag a bar or its ends to change its dates" : "");
  const tipFor = (b: Bar) => {
    const slip = slipOf(b);
    return `${b.label}: ${showDate(b.start)}${!isMilestone(b) ? ` – ${showDate(b.end!)}` : ""}` +
      (b.baseStart != null ? ` (baseline ${showDate(b.baseStart)}${b.baseEnd != null ? ` – ${showDate(b.baseEnd)}` : ""})` : "") +
      (slip ? `, ${slipText(slip)} against the baseline` : "") +
      (b.progress != null ? `, ${Math.round(b.progress * 100)}% done` : "");
  };

  return (
    <div ref={setRoot} className="mvx-gantt" style={{ display: "flex", flexDirection: "column", flex: "1 1 auto", minHeight: 0 }} onKeyDown={onKeyDown}>
      <div className="mvx-gantt__toolbar">
        {title && <strong style={{ fontSize: 13 }}>{title}</strong>}
        <span className="mvx-admin-muted" style={{ fontSize: 12 }}>{bars.length} {form.label || form.name}</span>
        {/* Today and the zoom follow the count, not the far edge: a widget wider
            than the screen took them out of sight (UAT 2026-12-30). */}
        {(avail ?? 0) > 760 && <span className="mvx-admin-muted mvx-gantt__hint">{zoomHint}</span>}
        <Button size="sm" variant="ghost" onClick={scrollToToday} disabled={!todayIn}
          title={todayIn ? "Scroll to today" : "Today is outside this plan"}>Today</Button>
        <div className="mvx-gantt__zoom" role="group" aria-label="Zoom">
          <IconButton aria-label="Zoom out" title={`Zoom out (−) · ${zoomHint}`} size={26} onClick={() => zoomTo(px / 1.5)} disabled={px <= MIN_PX}>
            <ZoomOut size={14} aria-hidden="true" />
          </IconButton>
          <select value={unit} onChange={e => zoomTo(UNITS.find(u => u.unit === e.target.value)!.px)} aria-label="Timeline zoom"
            className="mvx-gantt__scale" title="The scale; Ctrl/⌘ + scroll zooms in between">
            {UNITS.map(u => <option key={u.unit} value={u.unit}>{u.label}</option>)}
          </select>
          <IconButton aria-label="Zoom in" title={`Zoom in (+) · ${zoomHint}`} size={26} onClick={() => zoomTo(px * 1.5)} disabled={px >= MAX_PX}>
            <ZoomIn size={14} aria-hidden="true" />
          </IconButton>
          <Button size="sm" variant="ghost" onClick={() => zoomTo(null)} disabled={chosenPx == null} title="Fit the whole plan (0)">Fit</Button>
        </div>
      </div>
      {moveNote && (
        <div className={`mvx-gantt__note mvx-gantt__note--${moveNote.tone}`} role={moveNote.tone === "danger" ? "alert" : "status"}>
          <span>{moveNote.text}</span>
          {moveNote.undo && <Button size="sm" variant="ghost" onClick={moveNote.undo} disabled={reschedule.isPending}>Undo</Button>}
          <IconButton aria-label="Dismiss" size={22} onClick={() => setMoveNote(null)}><X size={13} aria-hidden="true" /></IconButton>
        </div>
      )}
      <div ref={el => { scrollRef.current = el; setScrollEl(el); }} className="mvx-gantt__scroll" style={{ overflow: "auto", flex: "0 1 auto", minHeight: 0 }} data-testid="gantt"
        tabIndex={0} aria-label={`Timeline. ${zoomHint}.`}>
        <div style={{ display: "grid", gridTemplateColumns: `${LABEL_W}px ${width}px`, minWidth: LABEL_W + width }}>
          <div style={{ position: "sticky", left: 0, top: 0, zIndex: 3, background: "var(--color-surface)", height: HEADER_H, borderBottom: "1px solid var(--color-border)" }} />
          <svg width={width} height={HEADER_H} style={{ position: "sticky", top: 0, zIndex: 2, background: "var(--color-surface)", borderBottom: "1px solid var(--color-border)" }}
            aria-hidden="true">
            {scale.top.map(tk => <line key={`top-${tk.t}`} x1={x(tk.t)} x2={x(tk.t)} y1={0} y2={HEADER_H} stroke="var(--color-border)" />)}
            <TopTier scrollEl={scrollEl} segments={scale.top.map(tk => ({ x0: Math.max(0, x(tk.t)), x1: x(tk.end), label: tk.label }))} />
            <line x1={0} x2={width} y1={TIER_H} y2={TIER_H} stroke="var(--color-border)" strokeOpacity={0.6} />
            {scale.bottom.map((tk, i) => {
              const next = scale.bottom[i + 1]?.t ?? drawnTo;
              const w = x(next) - x(tk.t);
              return (
                <g key={`bot-${tk.t}`}>
                  <line x1={x(tk.t)} x2={x(tk.t)} y1={TIER_H} y2={HEADER_H} stroke="var(--color-border)" strokeOpacity={0.6} />
                  {w > tk.label.length * 6 + 4 && <text x={x(tk.t) + (unit === "day" ? w / 2 : 4)} y={TIER_H + 14} fontSize={11} textAnchor={unit === "day" ? "middle" : "start"} fill="var(--color-text-muted)">{tk.label}</text>}
                </g>
              );
            })}
            {todayIn && (
              <g>
                <line x1={x(today)} x2={x(today)} y1={17} y2={HEADER_H} stroke="var(--color-danger)" strokeDasharray="4 3" />
                <rect x={x(today) - 20} y={3} width={40} height={14} rx={7} fill="var(--color-danger)" />
                <text x={x(today)} y={13.5} fontSize={10} fontWeight={600} textAnchor="middle" fill="var(--color-text-inverse)">Today</text>
              </g>
            )}
          </svg>
          <div style={{ position: "sticky", left: 0, zIndex: 1, background: "var(--color-surface)", borderRight: "1px solid var(--color-border)" }}
            onPointerLeave={() => setHoverRow(null)}>
            {rows.map((r, i) => r.kind === "group" ? (
              <button key={`g-${r.key}`} type="button" className="mvx-gantt__group" style={{ height: ROW_H }}
                aria-expanded={!collapsed.has(r.key)}
                title={collapsed.has(r.key) ? `Show the ${r.count} in ${r.label}` : `Fold ${r.label}`}
                onPointerEnter={() => setHoverRow(i)}
                onClick={() => setCollapsed(c => { const n = new Set(c); if (n.has(r.key)) n.delete(r.key); else n.add(r.key); return n; })}>
                {collapsed.has(r.key) ? <ChevronRight size={13} aria-hidden="true" /> : <ChevronDown size={13} aria-hidden="true" />}
                <span>{r.label}</span>
                {collapsed.has(r.key) && <span className="mvx-admin-muted" style={{ fontWeight: 400 }}>· {r.count}</span>}
              </button>
            ) : (
              <div key={r.bar.id} className={"mvx-gantt__label" + (hoverRow === i ? " is-hover" : "") + (selected === r.bar.id ? " is-selected" : "")}
                style={{ height: ROW_H, paddingLeft: settings.group_field ? 26 : 8 }}
                onPointerEnter={() => setHoverRow(i)}
                onClick={() => choose(r.bar, true)}
                onDoubleClick={() => { setSelected(null); setOpened(r.bar.rec); }}>
                <span>{r.bar.label}</span>
              </div>
            ))}
          </div>
          <svg width={width} height={height} role="img" aria-label={`Timeline of ${bars.length} ${form.label || form.name}`}
            style={{ cursor: panning ? "grabbing" : "grab", touchAction: "pan-x pan-y" }}
            onPointerMove={e => {
              const p = pan.current;
              if (p) {
                const dx = e.clientX - p.x, dy = e.clientY - p.y;
                if (!p.moved && Math.hypot(dx, dy) < 4) return;
                if (!p.moved) { p.moved = true; setPanning(true); setTip(null); }
                const sc = scrollRef.current;
                if (sc) { sc.scrollLeft = p.left - dx; sc.scrollTop = p.top - dy; }
                return;
              }
              const r = Math.floor(e.nativeEvent.offsetY / ROW_H);
              if (r !== hoverRow) setHoverRow(r >= 0 && r < rows.length ? r : null);
            }}
            onPointerLeave={() => { if (!pan.current) setHoverRow(null); }}
            onPointerDown={e => {
              const sc = scrollRef.current;
              if (e.button !== 0 || (e.target as Element).closest("[data-gantt-bar],[data-gantt-jump]") || !sc) return;
              pan.current = { x: e.clientX, y: e.clientY, left: sc.scrollLeft, top: sc.scrollTop, moved: false };
              e.currentTarget.setPointerCapture(e.pointerId);
            }}
            onPointerUp={() => {
              const p = pan.current;
              pan.current = null;
              setPanning(false);
              if (p && !p.moved) setSelected(null);
            }}
            onPointerCancel={() => { pan.current = null; setPanning(false); }}>
            {scale.weekends.map(t => <rect key={`we-${t}`} x={x(t)} y={0} width={px} height={height} fill="var(--color-surface-subtle)" />)}
            {rows.map((r, i) => r.kind === "group"
              ? <rect key={`gb-${i}`} x={0} y={i * ROW_H} width={width} height={ROW_H} fill="var(--color-surface-subtle)" />
              : hoverRow === i || selected === r.bar.id
                ? <rect key={`hb-${i}`} x={0} y={i * ROW_H} width={width} height={ROW_H} fill={selected === r.bar.id ? "var(--color-selected-bg)" : "var(--color-surface-faint)"} />
                : null)}
            {scale.bottom.map(tk => <line key={tk.t} x1={x(tk.t)} x2={x(tk.t)} y1={0} y2={height} stroke="var(--color-border)" strokeOpacity={unit === "day" ? 0.25 : 0.4} />)}
            {scale.top.map(tk => <line key={`tl-${tk.t}`} x1={x(tk.t)} x2={x(tk.t)} y1={0} y2={height} stroke="var(--color-border)" strokeOpacity={0.8} />)}
            {/* A group's summary: from its first start to its last end. */}
            {rows.map((r, i) => {
              if (r.kind !== "group") return null;
              const x1 = x(r.from), x2 = x(r.to + DAY), y = i * ROW_H + ROW_H / 2 - 3;
              return (
                <path key={`sum-${i}`} d={`M${x1},${y + 9} V${y} H${x2} V${y + 9} L${x2 - 4},${y + 6} H${x1 + 4} z`} fill="var(--color-text-subtle)" opacity={0.75}>
                  <title>{`${r.label}: ${showDate(r.from)} – ${showDate(r.to)}`}</title>
                </path>
              );
            })}
            {/* Dependencies under the bars. */}
            {rows.map((r, i) => {
              if (r.kind !== "bar" || !r.bar.after) return null;
              const j = rowOf.get(r.bar.after);
              if (j == null) return null;
              const pre = shown((rows[j] as { kind: "bar"; bar: Bar }).bar);
              const me = shown(r.bar);
              const preEnd = pre.end ?? pre.start;
              const late = me.start < preEnd; // starts before what it follows ends
              const lit = related != null && related.has(r.bar.id) && related.has(pre.id) && (selected === r.bar.id || selected === pre.id);
              const x1 = x(preEnd + (isMilestone(pre) ? 0 : DAY)), y1 = j * ROW_H + ROW_H / 2, x2 = x(me.start), y2 = i * ROW_H + ROW_H / 2;
              const mid = Math.max(x1 + 6, x2 - 6);
              return (
                <path key={`dep-${i}`} d={`M${x1},${y1} H${mid} V${y2} H${x2}`} fill="none"
                  stroke={late ? "var(--color-danger)" : lit ? "var(--color-brand-600)" : "var(--color-text-muted)"}
                  strokeWidth={late || lit ? 1.8 : 1} opacity={related && !lit ? 0.3 : 1} markerEnd="url(#gantt-arrow)">
                  <title>{`${r.bar.label} follows ${pre.label}${late ? ` — but starts ${iso(me.start)}, before it ends ${iso(preEnd)}` : ""}`}</title>
                </path>
              );
            })}
            <defs>
              <marker id="gantt-arrow" viewBox="0 0 6 6" refX={5} refY={3} markerWidth={6} markerHeight={6} orient="auto">
                <path d="M0,0 L6,3 L0,6 z" fill="var(--color-text-muted)" />
              </marker>
            </defs>
            {rows.map((r, i) => {
              if (r.kind !== "bar") return null;
              const orig = r.bar;
              const b = shown(orig);
              const dragging = dragView?.id === orig.id;
              const modes = dragModes(orig);
              const draggable = modes.move || modes.start || modes.end;
              const y = i * ROW_H;
              const isSel = selected === b.id;
              const dim = related != null && !related.has(b.id);
              const slip = slipOf(b);
              const base = b.baseStart != null && (
                <rect x={x(b.baseStart)} y={y + ROW_H - 8} width={Math.max(2, x((b.baseEnd ?? b.baseStart) + DAY) - x(b.baseStart))} height={4}
                  fill="var(--color-text-muted)" opacity={0.45} rx={1} />
              );
              const endX = isMilestone(b) ? x(b.start) + 8 : x(b.end! + DAY);
              const slipLabel = slip ? (
                <text x={endX + 5} y={y + ROW_H / 2 + 2} fontSize={10.5} fontWeight={600} aria-hidden="true"
                  fill={slip > 0 ? "var(--color-danger)" : "var(--color-success)"}>{slipText(slip)}</text>
              ) : null;
              const common = {
                "data-gantt-bar": b.code,
                "data-gantt-id": b.id,
                tabIndex: 0,
                role: "button",
                "aria-label": tipFor(b),
                "aria-pressed": isSel,
                className: "mvx-gantt__bar" + (draggable ? " is-draggable" : "") + (dragging ? " is-dragging" : ""),
                opacity: dim ? 0.35 : 1,
                onClick: (e: ReactMouseEvent) => {
                  e.stopPropagation();
                  if (justDragged.current) { justDragged.current = false; return; }
                  choose(orig);
                },
                onDoubleClick: () => { setSelected(null); setOpened(b.rec); },
                onPointerDown: (e: ReactPointerEvent) => {
                  if (e.button !== 0 || !draggable) return;
                  const handle = (e.target as Element).getAttribute("data-gantt-handle") as "start" | "end" | null;
                  const mode: DragMode | null = handle && modes[handle] ? handle : modes.move ? "move" : null;
                  if (!mode) return;
                  drag.current = { bar: orig, mode, x0: e.clientX, moved: false, start: orig.start, end: orig.end };
                  e.currentTarget.setPointerCapture(e.pointerId);
                },
                onPointerMove: (e: ReactPointerEvent) => {
                  const d = drag.current;
                  if (!d || d.bar.id !== orig.id) return;
                  const dx = e.clientX - d.x0;
                  if (!d.moved && Math.abs(dx) < 4) return;
                  d.moved = true;
                  const n = Math.round(dx / px) * DAY;
                  d.start = d.mode === "end" ? orig.start : d.mode === "start" ? Math.min(orig.start + n, orig.end!) : orig.start + n;
                  d.end = d.mode === "start" ? orig.end : d.mode === "end" ? Math.max(orig.end! + n, orig.start) : orig.end != null ? orig.end + n : null;
                  setTip(null);
                  setDragView({ id: orig.id, start: d.start, end: d.end, mode: d.mode, x: e.clientX, y: e.clientY });
                },
                onPointerUp: () => {
                  const d = drag.current;
                  drag.current = null;
                  if (!d || d.bar.id !== orig.id) return;
                  setDragView(null);
                  if (!d.moved) return;
                  justDragged.current = true;
                  if (d.start !== orig.start || d.end !== orig.end) {
                    reschedule.mutate({ rec: orig.rec, start: d.start, end: d.end, label: orig.label, was: { start: orig.start, end: orig.end } });
                  }
                },
                onPointerCancel: cancelDrag,
                onKeyDown: (e: ReactKeyboardEvent) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); choose(b, false, true); } },
                onPointerEnter: (e: ReactPointerEvent) => { if (!pan.current && !drag.current && !isSel) setTip({ bar: b, x: e.clientX, y: e.clientY }); },
                onPointerLeave: () => setTip(null),
              };
              const ghost = dragging && (
                <rect x={x(orig.start)} y={y + 6} width={Math.max(3, x(lastDay(orig) + DAY) - x(orig.start))} height={ROW_H - 16} rx={3}
                  fill="none" stroke="var(--color-text-muted)" strokeDasharray="3 2" pointerEvents="none" />
              );
              if (isMilestone(b)) {
                const cx = x(b.start), cy = y + ROW_H / 2 - 2;
                return (
                  <g key={b.id} {...common}>
                    {base}
                    {ghost}
                    <path d={`M${cx},${cy - 7} L${cx + 7},${cy} L${cx},${cy + 7} L${cx - 7},${cy} z`} fill={b.color}
                      stroke={isSel ? "var(--color-text-strong)" : "none"} strokeWidth={1.5} />
                    {slipLabel}
                  </g>
                );
              }
              const w = Math.max(3, x(b.end! + DAY) - x(b.start));
              return (
                <g key={b.id} {...common}>
                  {base}
                  {ghost}
                  <rect x={x(b.start)} y={y + 6} width={w} height={ROW_H - 16} rx={3} fill={b.color} opacity={b.progress != null ? 0.45 : 0.9}
                    stroke={isSel || dragging ? "var(--color-text-strong)" : "none"} strokeWidth={1.5} />
                  {b.progress != null && <rect x={x(b.start)} y={y + 6} width={w * b.progress} height={ROW_H - 16} rx={3} fill={b.color} />}
                  {modes.start && <rect data-gantt-handle="start" className="mvx-gantt__handle" x={x(b.start) - 3} y={y + 4} width={8} height={ROW_H - 12} rx={2} />}
                  {modes.end && <rect data-gantt-handle="end" className="mvx-gantt__handle" x={x(b.start) + w - 5} y={y + 4} width={8} height={ROW_H - 12} rx={2} />}
                  {slipLabel}
                </g>
              );
            })}
            {todayIn && (
              <line x1={x(today)} x2={x(today)} y1={0} y2={height} stroke="var(--color-danger)" strokeDasharray="4 3" pointerEvents="none" />
            )}
            <OffScreen scrollEl={scrollEl} viewW={(avail ?? fit + LABEL_W) - LABEL_W}
              items={rows.flatMap((r, i) => r.kind === "bar" ? [{ i, left: x(r.bar.start), right: x(lastDay(r.bar) + DAY), bar: r.bar }] : [])}
              onJump={b => choose(b, true)} />
          </svg>
        </div>
      </div>
      {dragView && createPortal((() => {
        const orig = bars.find(b => b.id === dragView.id);
        if (!orig) return null;
        const moved = Math.round((dragView.mode === "start" ? dragView.start - orig.start : (dragView.end ?? dragView.start) - lastDay(orig)) / DAY);
        const dur = dragView.end != null ? Math.round((dragView.end - dragView.start) / DAY) + 1 : null;
        return (
          <div className="mvx-gantt__tip" style={{ left: Math.min(dragView.x + 14, window.innerWidth - 300), top: dragView.y + 18 }} role="status">
            <strong>{orig.label}</strong>
            <span>{showDate(dragView.start)}{dragView.end != null && dragView.end !== dragView.start && <> – {showDate(dragView.end)}</>}{dur != null && <> · {days(dur)}</>}</span>
            {moved !== 0 && <span className="mvx-admin-muted">{dragView.mode === "start" ? "Start" : "Finish"} {moved > 0 ? `${days(moved)} later` : `${days(-moved)} earlier`}</span>}
          </div>
        );
      })(), document.body)}
      {tip && !panning && !dragView && createPortal(<HoverTip bar={tip.bar} x={tip.x} y={tip.y} showDate={showDate} />, document.body)}
      {selectedBar && scrollEl && root && createPortal(
        <BarCard
          bar={selectedBar}
          root={root}
          autoFocus={cardFocus}
          form={form}
          settings={settings}
          scrollEl={scrollEl}
          px={px}
          pre={selectedBar.after ? byCode.get(selectedBar.after) ?? null : null}
          preCode={selectedBar.after}
          next={followers.get(selectedBar.code) ?? []}
          dims={dims}
          metrics={metricsRaw as Metric[]}
          shownFields={[labelField?.name, codeField?.name, settings.start_field, settings.end_field, settings.baseline_start_field,
            settings.baseline_end_field, settings.progress_field, settings.predecessor_field, settings.group_field, settings.label_field]}
          showDate={showDate}
          onClose={closeCard}
          onChoose={b => choose(b, true)}
          onOpen={() => { setOpened(selectedBar.rec); setSelected(null); }}
          onZoom={() => zoomToBar(selectedBar)}
        />, document.body)}
      {opened && (
        <RecordDialog form={form} forms={formsRaw as FormDef[]} record={page?.records?.find(r => r.id === opened.id) ?? opened}
          revisionId={revisionId} onClose={() => setOpened(null)} />
      )}
    </div>
  );
}

/** The scroll position of the timeline's box, read as it scrolls: only what reads it is redrawn. */
function useScrollLeft(el: HTMLElement | null): number {
  const [left, setLeft] = useState(0);
  useEffect(() => {
    if (!el) return;
    let raf = 0;
    const read = () => { cancelAnimationFrame(raf); raf = requestAnimationFrame(() => setLeft(el.scrollLeft)); };
    read();
    el.addEventListener("scroll", read, { passive: true });
    return () => { el.removeEventListener("scroll", read); cancelAnimationFrame(raf); };
  }, [el]);
  return left;
}

/** The scale's upper tier: each label stays in view while any of its span is. */
function TopTier({ scrollEl, segments }: { scrollEl: HTMLElement | null; segments: { x0: number; x1: number; label: string }[] }) {
  const left = useScrollLeft(scrollEl);
  return (
    <>
      {segments.map(sg => {
        const w = sg.label.length * 6.5 + 8;
        if (sg.x1 - sg.x0 < w) return null;
        const at = Math.min(Math.max(sg.x0, left) + 4, sg.x1 - w + 4);
        return <text key={sg.x0} x={at} y={14} fontSize={11} fontWeight={600} fill="var(--color-text-subtle)">{sg.label}</text>;
      })}
    </>
  );
}

/** A bar scrolled out of view leaves a mark at the edge it went past; the mark brings it back. */
function OffScreen({ scrollEl, viewW, items, onJump }: {
  scrollEl: HTMLElement | null;
  viewW: number;
  items: { i: number; left: number; right: number; bar: Bar }[];
  onJump: (b: Bar) => void;
}) {
  const left = useScrollLeft(scrollEl);
  const right = left + viewW;
  return (
    <>
      {items.map(it => {
        const before = it.right < left + 2, after = it.left > right - 2;
        if (!before && !after) return null;
        const cx = before ? left + 10 : right - 10, cy = it.i * ROW_H + ROW_H / 2;
        return (
          <g key={it.bar.id} data-gantt-jump="" role="button" tabIndex={-1} style={{ cursor: "pointer" }}
            onClick={e => { e.stopPropagation(); onJump(it.bar); }}>
            <title>{`${it.bar.label} is ${before ? "earlier" : "later"}: show it`}</title>
            <circle cx={cx} cy={cy} r={8} fill="var(--color-surface)" stroke="var(--color-border-strong)" />
            <path d={before ? `M${cx + 2},${cy - 4} L${cx - 2},${cy} L${cx + 2},${cy + 4}` : `M${cx - 2},${cy - 4} L${cx + 2},${cy} L${cx - 2},${cy + 4}`}
              fill="none" stroke="var(--color-text-muted)" strokeWidth={1.6} strokeLinecap="round" strokeLinejoin="round" />
          </g>
        );
      })}
    </>
  );
}

/** The quick look on hover: what the bar is, when, and how far it moved. */
function HoverTip({ bar: b, x: x0, y: y0, showDate }: { bar: Bar; x: number; y: number; showDate: (t: number) => string }) {
  const [at, setAt] = useState({ x: x0, y: y0 });
  useEffect(() => {
    const move = (e: PointerEvent) => setAt({ x: e.clientX, y: e.clientY });
    window.addEventListener("pointermove", move);
    return () => window.removeEventListener("pointermove", move);
  }, []);
  const slip = slipOf(b);
  const left = Math.min(at.x + 14, window.innerWidth - 300);
  const top = at.y + 18 + 80 > window.innerHeight ? at.y - 80 : at.y + 18;
  return (
    <div className="mvx-gantt__tip" style={{ left, top }} role="tooltip">
      <strong>{b.label}</strong>
      <span>
        {showDate(b.start)}{!isMilestone(b) && <> – {showDate(b.end!)} · {days(Math.round((b.end! - b.start) / DAY) + 1)}</>}
        <Txt>{isMilestone(b) && " · milestone"}</Txt>
      </span>
      {slip ? <span style={{ color: slip > 0 ? "var(--color-danger)" : "var(--color-success)" }}>
        {slip > 0 ? `Finishes ${days(slip)} after its baseline` : `Finishes ${days(-slip)} before its baseline`}
      </span> : null}
      {b.progress != null && <span>{Math.round(b.progress * 100)}% done</span>}
    </div>
  );
}

/** The details card of the bar clicked, beside it, following it as the timeline scrolls. */
function BarCard({ bar: b, root, autoFocus, form, settings, scrollEl, px, pre, preCode, next, dims, metrics, shownFields, showDate, onClose, onChoose, onOpen, onZoom }: {
  bar: Bar;
  root: HTMLElement;
  autoFocus: boolean;
  form: FormDef;
  settings: GanttSettings;
  scrollEl: HTMLDivElement;
  px: number;
  pre: Bar | null;
  preCode: string;
  next: Bar[];
  dims: DevDimension[];
  metrics: Metric[];
  shownFields: (string | undefined)[];
  showDate: (t: number) => string;
  onClose: () => void;
  onChoose: (b: Bar) => void;
  onOpen: () => void;
  onZoom: () => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const [pos, setPos] = useState<{ left: number; top: number } | null>(null);
  // Placed under the bar (above it when there is no room), kept on screen,
  // and hidden while the bar is scrolled out of the timeline's view.
  useLayoutEffect(() => {
    const place = () => {
      const el = scrollEl.querySelector(`[data-gantt-id="${CSS.escape(b.id)}"]`);
      const card = ref.current;
      if (!el || !card) { setPos(null); return; }
      const r = el.getBoundingClientRect(), view = scrollEl.getBoundingClientRect();
      if (r.bottom < view.top + HEADER_H || r.top > view.bottom || r.right < view.left + LABEL_W || r.left > view.right) { setPos(null); return; }
      const w = card.offsetWidth, h = card.offsetHeight;
      const left = Math.max(8, Math.min(Math.max(r.left, view.left + LABEL_W), window.innerWidth - w - 8));
      const below = r.bottom + 8;
      const top = below + h > window.innerHeight - 8 ? Math.max(8, r.top - h - 8) : below;
      setPos(p => (p && p.left === left && p.top === top ? p : { left, top }));
    };
    place();
    scrollEl.addEventListener("scroll", place);
    window.addEventListener("scroll", place, true);
    window.addEventListener("resize", place);
    return () => {
      scrollEl.removeEventListener("scroll", place);
      window.removeEventListener("scroll", place, true);
      window.removeEventListener("resize", place);
    };
  }, [b.id, scrollEl, px]);
  // Escape closes it, and so does a click anywhere but the card and the widget.
  useEffect(() => {
    const down = (e: PointerEvent) => {
      const t = e.target as Node;
      if (ref.current?.contains(t) || root.contains(t)) return;
      onClose();
    };
    const key = (e: KeyboardEvent) => { if (e.key === "Escape") onClose(); };
    document.addEventListener("pointerdown", down);
    document.addEventListener("keydown", key);
    return () => { document.removeEventListener("pointerdown", down); document.removeEventListener("keydown", key); };
  }, [onClose, root]);
  const placed = pos != null;
  useEffect(() => {
    if (autoFocus && placed) ref.current?.querySelector<HTMLButtonElement>("[data-gantt-open]")?.focus();
  }, [autoFocus, placed, b.id]);

  const fieldLabel = (name: string | undefined, fallback: string) => (name && form.fields.find(f => f.name === name)?.label) || fallback;
  const slip = slipOf(b);
  const startSlip = b.baseStart != null ? Math.round((b.start - b.baseStart) / DAY) : null;
  const duration = isMilestone(b) ? null : Math.round((b.end! - b.start) / DAY) + 1;
  const baseDuration = b.baseStart != null && b.baseEnd != null ? Math.round((b.baseEnd - b.baseStart) / DAY) + 1 : null;
  const preEnd = pre ? pre.end ?? pre.start : null;
  const late = pre && preEnd != null && b.start < preEnd;
  const shown = new Set(shownFields.filter(Boolean));
  const others = form.fields.filter((f: FormField) => !shown.has(f.name) && !f.hidden && f.type !== "status"
    && b.rec.data[f.name] != null && b.rec.data[f.name] !== "" && !(Array.isArray(b.rec.data[f.name]) && (b.rec.data[f.name] as unknown[]).length === 0)).slice(0, 6);
  const moved = (n: number | null) => n == null ? null : n === 0 ? <span className="mvx-gantt__ok">on baseline</span>
    : <span style={{ color: n > 0 ? "var(--color-danger)" : "var(--color-success)", fontWeight: 600 }}>{n > 0 ? `${days(n)} late` : `${days(-n)} early`}</span>;
  const item = (k: string, children: ReactNode) => <Fragment key={k}><dt>{k}</dt><dd>{children}</dd></Fragment>;

  return (
    <div ref={ref} className="mvx-gantt__card" role="dialog" aria-label={`${b.label} — details`}
      style={pos ? { left: pos.left, top: pos.top } : { left: -9999, top: -9999, visibility: "hidden" }}>
      <header>
        <span className="mvx-gantt__swatch" style={{ background: b.color }} aria-hidden="true" />
        <div style={{ minWidth: 0, flex: 1 }}>
          <strong>{b.label}</strong>
          <div className="mvx-admin-muted" style={{ fontSize: 12 }}>
            {[b.code !== b.rec.id ? b.code : "", b.group, b.rec.status].filter(Boolean).join(" · ")}
          </div>
        </div>
        <IconButton aria-label="Close" size={24} onClick={onClose}><X size={14} aria-hidden="true" /></IconButton>
      </header>
      <dl>
        {item(isMilestone(b) ? fieldLabel(settings.start_field, "Date") : fieldLabel(settings.start_field, "Start"), <>
          {showDate(b.start)}
          {b.baseStart != null && <div className="mvx-admin-muted">baseline {showDate(b.baseStart)} · {moved(startSlip)}</div>}
        </>)}
        {!isMilestone(b) && item(fieldLabel(settings.end_field, "Finish"), <>
          {showDate(b.end!)}
          {b.baseEnd != null && <div className="mvx-admin-muted">baseline {showDate(b.baseEnd)} · {moved(slip)}</div>}
        </>)}
        {duration != null && item("Duration", <>
          {days(duration)}
          {baseDuration != null && baseDuration !== duration && <span className="mvx-admin-muted"> (baseline {days(baseDuration)})</span>}
        </>)}
        {b.progress != null && item(fieldLabel(settings.progress_field, "Progress"), <>
          <span className="mvx-gantt__progress"><span style={{ width: `${Math.round(b.progress * 100)}%`, background: b.color }} /></span>
          {Math.round(b.progress * 100)}%
        </>)}
        {preCode && item(fieldLabel(settings.predecessor_field, "Follows"),
          pre ? <button type="button" className="mvx-gantt__link" onClick={() => onChoose(pre)}>{pre.label}</button> : preCode)}
        {next.length > 0 && item("Followed by", next.map((n, i) => (
          <span key={n.id}><Txt>{i > 0 && ", "}</Txt><button type="button" className="mvx-gantt__link" onClick={() => onChoose(n)}>{n.label}</button></span>
        )))}
        {others.map(f => item(f.label || f.name, <RecordFieldValue form={form} f={f} data={b.rec.data} dims={dims} metrics={metrics} />))}
      </dl>
      {late && pre && preEnd != null && (
        <p className="mvx-gantt__warn">Starts {showDate(b.start)}, before {pre.label} ends {showDate(preEnd)}.</p>
      )}
      <footer>
        <Button size="sm" variant="primary" leadingIcon={<ExternalLink size={13} />} onClick={onOpen} data-gantt-open="">Open</Button>
        <Button size="sm" variant="ghost" leadingIcon={<Scan size={13} />} onClick={onZoom}>Zoom to it</Button>
      </footer>
    </div>
  );
}
