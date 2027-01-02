import React, { Suspense, useCallback, useContext, useEffect, useMemo, useRef, useState } from "react";
import type { TimeWindow } from "../../api/client";
import { useTimeWindowCodes, windowedShowMembers } from "../dashboard/timeWindow";
import { amountDecimals, widgetDecimals } from "../shownDecimals";
import { serialToLocal } from "../dateSerial";
import { DateFormatContext, useDateFormat } from "../dateFormat";
import { scaleFor, scales } from "../numberScale";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Check as CheckIcon, ChevronRight, Maximize2, X as XIcon } from "lucide-react";
import { api, type ApiError, type ImportRowError, type AutomationRule, type DashboardWidget, type DemoContext, type WidgetProps, type GridData, type IntegrationDef, type FormDef, type ChartContextDim, type ButtonCorners, type SelectorBarEntry, type RecordFilter, type BoardSettings, type GanttSettings } from "../../api/client";
import { useDemo } from "../../api/useDemo";
import { useImportKey } from "../../api/useImportKey";
import { ContextSelectors } from "../dashboard/ContextSelectors";
import { DashboardContextSyncContext, DashboardSlotContext, useFollowsBar, useSelectorOwnership, useWidgetContextSync } from "../dashboardContextSync";
import { WidgetErrorBoundary, CommandButton, LoadingState, EmptyState, Button, useConfirm, RichText, Txt } from "../../ui";
import { RunParametersDialog } from "../RunParametersDialog";
import { runParametersOf } from "../runParameters";
import { groupWidgetsIntoRows, INTRINSIC_HEIGHT_WIDGET_TYPES, BUTTON_WIDGET_TYPES, FIT_HEIGHT_WIDGET_TYPES, buttonRadius, defaultLeafCode } from "../dashboardLayout";
import { readKeptChoice, writeKeptChoice } from "../keptChoice";
import { DashboardContextSyncProvider } from "../DashboardContextSyncProvider";
import { modelMetaQuery } from "../modelDataQueries";
import { ChartWidget } from "../dashboard/lazyChart";
import { ForecastWidget, OptimisationWidget } from "../dashboard/lazyForecast";
import { AskAdvisorButton } from "./AskAdvisorButton";
import { InsightsWidget } from "./InsightsWidget";
import { FormPanel } from "./FormPanel";
import { BoardPanel } from "./BoardPanel";
import { GanttPanel } from "./GanttPanel";
import { followSelection } from "./recordList";
import { ImportWidget } from "./ImportWidget";
import { downloadBlob, fileToBase64 } from "./blobUtils";
import { PlanningGrid } from "./PlanningGrid";
import { WorkflowStatusWidget } from "./WorkflowStatusWidget";
import { memberFormatAt } from "./memberFormat";

// The one place row-grouped widgets actually get laid out and painted —
// used both here (the real business-facing page) and by the Developer
// Console's Preview mode, so what a developer previews is pixel-for-pixel
// what a business user gets: same borderless widgets, same minHeight (not
// a fixed height + overflow:hidden) so taller-than-designed content grows
// the row instead of getting silently clipped. See INTRINSIC_HEIGHT_WIDGET_TYPES
// for why small widgets don't stretch to match a taller row-mate.
export function DashboardWidgetGrid({ widgets, ctx, dashboardId, selectorBar, onOpenInstance, seed }: { widgets: DashboardWidget[]; ctx: DemoContext; dashboardId?: string; selectorBar?: SelectorBarEntry[]; onOpenInstance?: (instanceId: string) => void; seed?: Record<string, string> }) {
  // Widgets keep the design canvas's coordinates: placed and sized in 20px
  // columns exactly as in Design, so Design and Preview stay identical.
  // Pinning 60 columns squeezed or cut anything designed beyond 1200px
  // (reported live: the fourth KPI clipped). Each segment is as wide as its
  // own widgets (DashboardBody); wider than the viewport, it scrolls sideways
  // rather than reflowing.
  const bar = (selectorBar ?? []).filter(e => e.dimension_id);
  const barKey = bar.map(e => `${e.dimension_id}=${e.default ?? ""}`).join(",") + (seed ? "|" + JSON.stringify(seed) : "");
  // The bar is part of the key: a changed bar (the designer's Preview)
  // starts the shared selection, and who follows it, again.
  return (
    // The model's date format, for every widget that shows or takes a date.
    <DateFormatContext.Provider value={ctx.date_format ?? ""}>
      <DashboardBody key={`${dashboardId ?? "default"}|${barKey}`} widgets={widgets} ctx={ctx} bar={bar}
        onOpenInstance={onOpenInstance} seed={seed} />
    </DateFormatContext.Provider>
  );
}

// The widgets a full-screen view helps: tables, charts and long texts — not a
// tile or a button.
const FULL_SCREEN_TYPES = new Set(["grid", "chart", "form", "board", "gantt", "text", "image", "workflow_status"]);

// A part of a dashboard wider than the space beside the sidebar scrolls
// sideways, and says so: a fade over the edge with more beyond it, a button
// that scrolls on, and a scroll bar that stays in sight. On a 1,440 px laptop
// a 1,180 px widget lost its right edge with no sign of it (O127, O138).
// How far content must pass the right edge before the segment says so.
const MORE_RIGHT_MIN = 24;

function ScrollSegment({ children }: { children: React.ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);
  const [more, setMore] = useState({ left: false, right: false });
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const measure = () => {
      const left = el.scrollLeft > 1;
      // A sliver past the edge — a widget's own padding — is no "more".
      const right = el.scrollLeft + el.clientWidth < el.scrollWidth - MORE_RIGHT_MIN;
      setMore(m => (m.left === left && m.right === right ? m : { left, right }));
    };
    measure();
    el.addEventListener("scroll", measure, { passive: true });
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    if (el.firstElementChild) observer.observe(el.firstElementChild);
    return () => { el.removeEventListener("scroll", measure); observer.disconnect(); };
  }, []);
  return (
    <div className="mvx-dash-scroll">
      <div ref={ref} className="mvx-dash-segment">{children}</div>
      {more.left && <div className="mvx-dash-scroll__fade mvx-dash-scroll__fade--left" aria-hidden="true" />}
      {more.right && (
        <>
          <div className="mvx-dash-scroll__fade mvx-dash-scroll__fade--right" aria-hidden="true" />
          <button type="button" className="mvx-dash-scroll__more" data-testid="dashboard-more-right"
            onClick={() => ref.current?.scrollBy({ left: Math.round(ref.current.clientWidth * 0.8), behavior: "smooth" })}>
            <span>More to the right</span>
            <ChevronRight size={14} aria-hidden="true" />
          </button>
        </>
      )}
    </div>
  );
}

function DashboardBody({ widgets, ctx, bar, onOpenInstance, seed }: { widgets: DashboardWidget[]; ctx: DemoContext; bar: SelectorBarEntry[]; onOpenInstance?: (instanceId: string) => void; seed?: Record<string, string> }) {
  // The bar stands above the first row with a widget that follows it, so a
  // changed selector shows its effect right below it; rows above (a grid
  // with the scenarios as columns, text) ignore it. Until a widget says it
  // follows (they load first), and with none, it stands at the top. It stays
  // in view from there while the page scrolls.
  const [follows, setFollows] = useState<ReadonlySet<string>>(() => new Set());
  const followBar = useCallback((slot: string) => {
    setFollows(prev => (prev.has(slot) ? prev : new Set(prev).add(slot)));
  }, []);
  const rows = groupWidgetsIntoRows(widgets);
  const followRow = Math.max(0, rows.findIndex(row => row.some(w => follows.has(w.id))));
  // The bar takes its place once the widgets have said whether they follow
  // it — 250 ms after the last one did — not at every answer: widgets report
  // as their data arrives, in any order, and each move mounted the rows it
  // passed again, their charts and grids loading a second and third time on
  // a dashboard's first opening (2026-11-27).
  const [barRow, setBarRow] = useState(0);
  useEffect(() => {
    if (followRow === barRow) return;
    const t = setTimeout(() => setBarRow(followRow), 250);
    return () => clearTimeout(t);
  }, [followRow, barRow]);
  // One widget at a time fills the screen beside the left panel (the button
  // on its top edge); the close button or Escape returns. The widget is the
  // same one, moved into a fixed frame: a grid keeps its layout and search.
  const [full, setFull] = useState<{ id: string; left: number } | null>(null);
  const sidebarEdge = () => document.querySelector(".mvx-app-shell__sidebar")?.getBoundingClientRect().right ?? 0;
  const isFull = full !== null;
  useEffect(() => {
    if (!isFull) return;
    const onKey = (e: KeyboardEvent) => { if (e.key === "Escape") setFull(null); };
    const onResize = () => setFull(f => (f ? { ...f, left: sidebarEdge() } : f));
    window.addEventListener("keydown", onKey);
    window.addEventListener("resize", onResize);
    return () => { window.removeEventListener("keydown", onKey); window.removeEventListener("resize", onResize); };
  }, [isFull]);
  // A segment is as wide as its own rightmost widget — not the whole
  // dashboard's width, nor the design canvas's 1200px minimum — so "More to
  // the right" shows only where a widget lies past the edge (owner,
  // 2026-12-17: not when there is nothing there). Widgets keep their
  // designed place and size: only the empty canvas beyond them is gone.
  const segmentColumns = (part: DashboardWidget[][]) =>
    Math.max(1, ...part.flat().map(w => Math.round(((w.pos_x || 0) + (w.size_w || 300)) / 20)));
  const segment = (part: DashboardWidget[][], key: string) => part.length > 0 && (
    // maxWidth pins the rendered dashboard to the design canvas's
    // coordinate space (CANVAS_MIN_W in DashboardCanvas.tsx), so a
    // widget designed at 600px wide IS 600px wide here — previously the
    // 60-column grid spanned the whole viewport and silently scaled
    // every widget up on wide monitors, making Preview disagree with
    // Design (reported live). Narrower than that, the dashboard keeps its
    // design width and scrolls sideways, and ScrollSegment shows that it
    // does (owner, 2026-12-14: keep the design width).
    <ScrollSegment key={key}>
      <div style={{ display: "flex", flexDirection: "column", gap: 8, width: segmentColumns(part) * 20, maxWidth: segmentColumns(part) * 20 }}>
        {part.map(row => (
          // Keyed by its widgets, not its place: when the bar moves below
          // the first rows (a widget below reports it follows the bar), the
          // rows after it keep their widgets mounted — keyed by place, every
          // chart and grid below was mounted again and read its data twice
          // on a dashboard's first opening (2026-11-27).
          <div key={row.map(w => w.id).join("|")} style={{ display: "grid", gridTemplateColumns: `repeat(${segmentColumns(part)}, 20px)` }}>
            {row.map(widget => (
              <div
                key={widget.id}
                // Names the widget a box shows, for a script that measures
                // or checks a page (as tests and layout fitting do).
                data-widget-id={widget.id}
                className={[
                  "mvx-dash-cell",
                  widget.widget_type === "metric_kpi" ? "mvx-dash-cell--kpi" : "",
                  BUTTON_WIDGET_TYPES.has(widget.widget_type) ? "mvx-dash-cell--button" : "",
                  // Developer-chosen surface (widget_props.background): a card
                  // for a bare widget type, or nothing at all.
                  widget.widget_type !== "metric_kpi" && widget.widget_props?.background === "white" ? "mvx-dash-cell--card" : "",
                ].filter(Boolean).join(" ")}
                style={{
                  // Both edges rounded to the 20px columns, the span between
                  // them: rounding the width alone gave tiles at 275px steps
                  // a column too many, and the fourth of a row dropped to a
                  // row of its own.
                  "--dash-col-start": Math.round((widget.pos_x || 0) / 20) + 1,
                  "--dash-col-span": Math.max(1, Math.round(((widget.pos_x || 0) + (widget.size_w || 300)) / 20) - Math.round((widget.pos_x || 0) / 20)),
                  minWidth: 0, padding: "0 8px",
                  // A designed size_h is EXACT, not a minimum: taller
                  // content scrolls inside its widget (overflow auto — the
                  // scrollbar makes the cut visible, unlike the silent
                  // clipping that motivated the old grow-the-row behavior).
                  // Widgets that never got an explicit height keep the old
                  // semantics: intrinsic types size themselves, everything
                  // else stretches to the row.
                  // A KPI tile takes its designed height as a MINIMUM and
                  // stretches to its row: a row of tiles stays aligned (as in
                  // Design) and one carrying a selector row grows instead of
                  // clipping its value.
                  // A button IS its designed box, as Design draws it: the
                  // minimum height an intrinsic type gets left it shrunk to
                  // its label (reported live, 2026-10-10).
                  // A grid's designed size_h is its MOST: a grid with fewer
                  // rows than its box shrinks to them and the rows below move
                  // up, instead of leaving the rest of the box blank (owner,
                  // 2026-11-08: "huge spaces between widgets must be
                  // eliminated"); its frame below scrolls a taller one.
                  ...(widget.widget_type === "metric_kpi"
                    ? { minHeight: widget.size_h || undefined, alignSelf: "stretch" as const }
                    : widget.size_h && FIT_HEIGHT_WIDGET_TYPES.has(widget.widget_type)
                    ? { alignSelf: "start" as const }
                    : widget.size_h && BUTTON_WIDGET_TYPES.has(widget.widget_type)
                    ? { height: widget.size_h + (buttonTitleBand(widget) ? BUTTON_TITLE_BAND_PX : 0), alignSelf: "start" as const }
                    : widget.size_h && !INTRINSIC_HEIGHT_WIDGET_TYPES.has(widget.widget_type)
                    ? { height: widget.size_h, alignSelf: "start" as const } // scrolls inside its frame
                    : {
                        minHeight: widget.size_h || (widget.widget_type === "chart" ? 360 : undefined),
                        alignSelf: INTRINSIC_HEIGHT_WIDGET_TYPES.has(widget.widget_type) ? ("start" as const) : ("stretch" as const),
                      }),
                } as unknown as React.CSSProperties}
              >
                <DashboardSlotContext.Provider value={widget.id}>
                  {full?.id !== widget.id && <AskAdvisorButton widget={widget} ctx={ctx} />}
                  {FULL_SCREEN_TYPES.has(widget.widget_type) && full?.id !== widget.id && (
                    <button type="button" className="mvx-dash-cell__expand" title="Full screen"
                      aria-label={`Full screen: ${widget.title || widget.widget_type.replace(/_/g, " ")}`}
                      onClick={() => setFull({ id: widget.id, left: sidebarEdge() })}>
                      <Maximize2 size={13} />
                    </button>
                  )}
                  <div key="frame" className={full?.id === widget.id ? "mvx-dash-full" : "mvx-dash-cell__frame"}
                    style={full?.id === widget.id ? { left: full.left } : {
                      overflow: widget.size_h && !INTRINSIC_HEIGHT_WIDGET_TYPES.has(widget.widget_type) && !BUTTON_WIDGET_TYPES.has(widget.widget_type) && widget.widget_type !== "metric_kpi" ? "auto" : undefined,
                      // A grid's box: a column at most size_h tall that its
                      // body and the grid shrink into, so the grid's own
                      // table area scrolls a taller grid under a header that
                      // stays in view.
                      ...(widget.size_h && FIT_HEIGHT_WIDGET_TYPES.has(widget.widget_type) ? { display: "flex", flexDirection: "column" as const, maxHeight: widget.size_h } : {}),
                    }}
                    role={full?.id === widget.id ? "dialog" : undefined} aria-modal={full?.id === widget.id || undefined}
                    aria-label={full?.id === widget.id ? (widget.title || widget.widget_type) : undefined}>
                    {full?.id === widget.id && (
                      <div key="head" className="mvx-dash-full__head">
                        {/* The widget's own title bar names it when it has one. */}
                        {!(widget.show_title && widget.title) && <span className="mvx-dash-full__title">{widget.title || widget.widget_type.replace(/_/g, " ")}</span>}
                        {bar.length > 0 && <DashboardSelectorBar entries={bar} ctx={ctx} inline />}
                        <button type="button" className="mvx-dash-full__close" aria-label="Close full screen" title="Close (Esc)" onClick={() => setFull(null)}>
                          <XIcon size={16} />
                        </button>
                      </div>
                    )}
                    <div key="body" className={full?.id === widget.id ? "mvx-dash-full__body"
                        : widget.size_h && FIT_HEIGHT_WIDGET_TYPES.has(widget.widget_type) ? "mvx-dash-cell__body mvx-dash-cell__body--fit" : "mvx-dash-cell__body"}
                      style={full?.id !== widget.id && widget.size_h && FIT_HEIGHT_WIDGET_TYPES.has(widget.widget_type) ? { height: "auto", minHeight: 0, display: "flex", flexDirection: "column" } : undefined}>
                      <WidgetRenderer widget={widget} ctx={ctx} onOpenInstance={onOpenInstance} />
                    </div>
                  </div>
                </DashboardSlotContext.Provider>
              </div>
            ))}
          </div>
        ))}
      </div>
    </ScrollSegment>
  );
  return (
    <DashboardContextSyncProvider
      reserved={bar.map(e => e.dimension_id)}
      initial={{
        ...Object.fromEntries(bar
          .map(e => [e.dimension_id, (e.keep_choice ? readKeptChoice(ctx.model_id, e.dimension_id) : undefined) ?? e.default] as const)
          .filter((kv): kv is readonly [string, string] => !!kv[1])),
        // A notification's finding: its members, chosen on opening.
        ...seed,
      }}
      followBar={bar.length > 0 ? followBar : undefined}
    >
      {segment(rows.slice(0, barRow), "above")}
      {bar.length > 0 && <DashboardSelectorBar entries={bar} ctx={ctx} below={barRow > 0} />}
      {/* Two parts, not one: the bar sticks to the page only outside a
          sideways-scrolling box. */}
      {segment(rows.slice(barRow), "below")}
    </DashboardContextSyncProvider>
  );
}

// The dashboard's selector bar: one selector per dimension the developer chose,
// drawn once, above the first widget that follows it. It drives the dashboard's shared selection
// directly; no widget draws a selector of its own for these dimensions, and
// every grid and chart (sync_context false too) and every KPI in "sync" or
// "bar" mode follows it.
function DashboardSelectorBar({ entries, ctx, below, inline }: { entries: SelectorBarEntry[]; ctx: DemoContext; below?: boolean; inline?: boolean }) {
  const sync = useContext(DashboardContextSyncContext);
  // The same model-wide meta read the KPI tiles use (shared cache): every
  // dimension with the members this viewer may see.
  const { data: meta } = useQuery({
    ...modelMetaQuery(ctx.revision_id),
    staleTime: 30_000,
  });
  const m = meta as GridData | undefined;
  const all = m?.all_dimensions ?? m?.dimensions ?? [];
  // A selector naming the members it offers shows those, in its order; a
  // member it names keeps its parent only when that is offered too.
  const dims = entries
    .map(e => {
      const d = all.find(x => x.id === e.dimension_id);
      if (!d || !e.members?.length) return d;
      const offered = new Set(e.members);
      const order = new Map(e.members.map((c, i) => [c, i]));
      const members = d.members
        .filter(mm => offered.has(mm.code))
        .map(mm => (mm.parent_code && !offered.has(mm.parent_code) ? { ...mm, parent_code: undefined } : mm))
        .sort((a, b) => (order.get(a.code) ?? 0) - (order.get(b.code) ?? 0));
      return { ...d, members };
    })
    .filter((d): d is NonNullable<typeof d> => !!d && d.members.length > 0);

  // Open on the developer's default when this viewer can see it, else on the
  // dimension's first member — a default hidden from the viewer must not
  // become the dashboard's selection. A first member the bar fell back to
  // gives way to the default once a fresher member list has it: a list
  // cached from before the default was added opened the page on France
  // for good (2026-10-23). A member the viewer chose stays.
  const values = sync?.values;
  const setValue = sync?.setValue;
  const fellBackTo = useRef<Record<string, string>>({});
  // Members this bar set by itself (a default, a fallback): not a person's
  // choice, so not kept for the next dashboard.
  const autoSet = useRef<Record<string, string>>({});
  useEffect(() => {
    if (!setValue) return;
    for (const d of dims) {
      const current = values?.[d.id];
      const def = entries.find(e => e.dimension_id === d.id)?.default;
      const defVisible = !!def && d.members.some(mm => mm.code === def);
      const fellBack = !!current && fellBackTo.current[d.id] === current;
      if (current && d.members.some(mm => mm.code === current) && !(fellBack && defVisible)) continue;
      const code = defVisible ? def : defaultLeafCode(d);
      if (!code || code === current) continue;
      if (defVisible) delete fellBackTo.current[d.id];
      else fellBackTo.current[d.id] = code;
      autoSet.current[d.id] = code;
      setValue(d.id, code);
    }
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dims.map(d => `${d.id}:${d.members.length}`).join(","), values, setValue]);

  // A selector that keeps its choice (keep_choice) keeps the member a person
  // picks — here, or by clicking a widget that selects on the dimension — for
  // the next dashboard whose selector on it keeps its choice too. What the
  // page opened on is not a choice; nor is a member this bar set by itself.
  const keep = entries.filter(e => e.keep_choice).map(e => e.dimension_id).join(",");
  const seen = useRef<Record<string, string | undefined>>({ ...values });
  useEffect(() => {
    if (!values || !keep) return;
    for (const id of keep.split(",")) {
      const cur = values[id];
      if (!cur || cur === seen.current[id]) continue;
      seen.current[id] = cur;
      if (autoSet.current[id] === cur) {
        delete autoSet.current[id];
        continue;
      }
      writeKeptChoice(ctx.model_id, id, cur);
    }
  }, [values, keep, ctx.model_id]);

  if (!sync || dims.length === 0) return null;
  return (
    <div className={inline ? "mvx-selector-bar mvx-selector-bar--inline" : below ? "mvx-selector-bar mvx-selector-bar--below" : "mvx-selector-bar"} role="toolbar" aria-label="Dashboard selectors">
      <ContextSelectors
        dims={dims as unknown as ChartContextDim[]}
        context={sync.values}
        onChange={(dimId, code) => { delete fellBackTo.current[dimId]; delete autoSet.current[dimId]; sync.setValue(dimId, code); }}
      />
    </div>
  );
}

// onOpenInstance is optional because this same renderer powers the Developer
// Console's Preview, where there's no console tab to navigate to.
// A button's title is its label when it has none of its own: a title band
// above a button sized for the button alone pushed the button out of its box
// (an AI-built Start here and Actuals & checks, 2026-11-08). A button with a
// label of its own keeps its title band, and its box grows by the band.
const BUTTON_TITLE_BAND_PX = 34;
function buttonTitleBand(widget: DashboardWidget): boolean {
  return BUTTON_WIDGET_TYPES.has(widget.widget_type) && !!widget.show_title && !!widget.title && !!widget.content?.trim();
}
function buttonLabel(widget: DashboardWidget, fallback: string): string {
  if (widget.content?.trim()) return widget.content;
  return widget.show_title && widget.title ? widget.title : fallback;
}

// A grid widget with a rolling window shows the window's periods on its time
// dimension (dashboard/timeWindow.ts); without one, PlanningGrid as it is.
function WindowedGrid({ timeWindow, showMembers, ...props }: React.ComponentProps<typeof PlanningGrid> & { timeWindow?: TimeWindow }) {
  const codes = useTimeWindowCodes(props.ctx.revision_id, timeWindow);
  return <PlanningGrid {...props} showMembers={windowedShowMembers(showMembers, timeWindow, codes)} />;
}

export function WidgetRenderer({ widget, ctx, onOpenInstance }: { widget: DashboardWidget; ctx: DemoContext; onOpenInstance?: (instanceId: string) => void }) {
  let inner: React.ReactNode = null;

  if (widget.widget_type === "grid" && widget.ref_id) {
    // sync_context defaults ON: one dashboard, one shared context (and one
    // set of selectors) — widgets opt OUT with an explicit false. The title
    // goes INTO the grid's own toolbar row (beside the ··· actions) instead
    // of a separate header bar — see the show_title branch below, which
    // deliberately skips grid widgets.
    inner = <WindowedGrid ctx={ctx} gridDefId={widget.ref_id} timeWindow={widget.widget_props?.time_window} defaultView={widget.widget_props?.default_view} metricIds={widget.widget_props?.metric_ids} showMembers={widget.widget_props?.show_members} syncContext={widget.widget_props?.sync_context !== false} selectorsPosition={widget.widget_props?.selectors_position} rowsCollapsed={widget.widget_props?.rows_collapsed} multiSelect={widget.widget_props?.multi_select} hideSearch={widget.widget_props?.hide_search} numberScale={widget.widget_props?.number_scale} decimals={widget.widget_props?.decimals} hideTotalRow={widget.widget_props?.hide_total_row} hideEmptyRows={widget.widget_props?.hide_empty_rows} labelWidth={widget.widget_props?.label_width} hideLegend={widget.widget_props?.hide_legend} hideBadges={widget.widget_props?.hide_badges} footer={widget.widget_props?.footer} followRows={!!widget.widget_props?.follow_rows} followColumns={!!widget.widget_props?.follow_columns} rowSort={widget.widget_props?.row_sort} title={widget.show_title && widget.title ? widget.title : undefined} />;
  } else if (widget.widget_type === "text" && widget.content) {
    const wp = widget.widget_props ?? {};
    // Explanatory copy needs headings, emphasis, lists and links, so the
    // text widget reads a small Markdown subset (ui/RichText). Text that
    // uses none of it renders exactly as before.
    inner = (
      <RichText
        text={widget.content}
        style={{ fontSize: wp.font_size ?? 14, color: wp.color ?? "var(--color-text)", fontWeight: wp.font_weight ?? "normal", fontFamily: wp.font_family, textAlign: wp.text_align }}
      />
    );
  } else if (widget.widget_type === "image" && widget.content) {
    // The picture IS the content: a data URL kept inline so it travels with
    // the dashboard (internal/imagedata). Always an <img>, never inline
    // SVG — a browser runs no script in an image element.
    const wp = widget.widget_props ?? {};
    inner = (
      <img
        src={widget.content}
        alt={wp.alt ?? widget.title ?? ""}
        style={{ display: "block", width: "100%", height: "100%", objectFit: wp.image_fit ?? "contain", objectPosition: "center" }}
      />
    );
  } else if (widget.widget_type === "workflow_status" && widget.ref_id) {
    // ref_id holds the workflow's name: a revision copy or a package keeps it.
    inner = <div className="mvx-panel" style={{ padding: 14 }}><WorkflowStatusWidget name={widget.ref_id} /></div>;
  } else if (widget.widget_type === "automation_button" && widget.ref_id) {
    inner = <AutomationButtonWidget ruleId={widget.ref_id} label={buttonLabel(widget, "Trigger")} buttonColor={widget.widget_props?.button_color} corners={widget.widget_props?.button_corners} ctx={ctx} staticContext={widget.widget_props?.context} confirmText={widget.widget_props?.confirm_text} onOpenInstance={onOpenInstance} />;
  } else if (widget.widget_type === "form" && widget.ref_id) {
    // mvx-records-box fills the widget's box, or, in a box at most as tall
    // as designed (mvx-dash-cell__body--fit), takes the records' height.
    inner = (
      <div className="mvx-panel mvx-records-box" style={{ padding: 0, overflow: "hidden" }}>
        <FormWidgetPanel formId={widget.ref_id} ctx={ctx} title={widget.show_title && widget.title ? widget.title : undefined} newRecordButton={!!widget.widget_props?.new_record_button}
          fixedFilters={widget.widget_props?.record_filters} columns={widget.widget_props?.record_columns} fixedSort={widget.widget_props?.record_sort}
          selects={!!widget.widget_props?.record_selects} follows={widget.widget_props?.record_follows} />
      </div>
    );
  } else if (widget.widget_type === "board" && widget.ref_id && widget.widget_props?.board) {
    inner = (
      <div className="mvx-panel" style={{ padding: 0, overflow: "hidden", height: "100%" }}>
        <BoardWidgetPanel formId={widget.ref_id} ctx={ctx} settings={widget.widget_props.board} title={widget.title ?? undefined}
          newRecordButton={!!widget.widget_props?.new_record_button} fixedFilters={widget.widget_props?.record_filters} follows={widget.widget_props?.record_follows} />
      </div>
    );
  } else if (widget.widget_type === "gantt" && widget.ref_id && widget.widget_props?.gantt) {
    // A column the timeline shrinks in: the box is at most as tall as
    // designed and its rows' height when fewer (FIT_HEIGHT_WIDGET_TYPES).
    inner = (
      <div className="mvx-panel" style={{ padding: 0, overflow: "hidden", display: "flex", flexDirection: "column", minHeight: 0, flex: "1 1 auto" }}>
        <GanttWidgetPanel formId={widget.ref_id} ctx={ctx} settings={widget.widget_props.gantt} title={widget.title ?? undefined}
          fixedFilters={widget.widget_props?.record_filters} follows={widget.widget_props?.record_follows} />
      </div>
    );
  } else if (widget.widget_type === "integration_button" && widget.ref_id) {
    inner = <IntegrationButtonWidget integrationId={widget.ref_id} label={buttonLabel(widget, "Import")} buttonColor={widget.widget_props?.button_color} corners={widget.widget_props?.button_corners} />;
  } else if (widget.widget_type === "chart" && widget.ref_id && widget.widget_props?.chart) {
    inner = <Suspense fallback={<LoadingState />}><ChartWidget widget={widget} ctx={ctx} /></Suspense>;
  } else if (widget.widget_type === "metric_kpi" && widget.ref_id) {
    inner = <MetricKpiWidget metricId={widget.ref_id} ctx={ctx} widgetProps={widget.widget_props ?? undefined} title={widget.show_title && widget.title ? widget.title : undefined} />;
  } else if (widget.widget_type === "forecast") {
    inner = <Suspense fallback={<LoadingState />}><ForecastWidget widgetId={widget.id} title={widget.show_title && widget.title ? widget.title : undefined} /></Suspense>;
  } else if (widget.widget_type === "optimisation") {
    inner = <Suspense fallback={<LoadingState />}><OptimisationWidget widgetId={widget.id} title={widget.show_title && widget.title ? widget.title : undefined} /></Suspense>;
  } else if (widget.widget_type === "advisor_insights") {
    inner = <InsightsWidget widget={widget} ctx={ctx} />;
  } else if (widget.widget_type === "import" && widget.ref_id) {
    inner = (
      <div className="mvx-panel" style={{ padding: 16 }}>
        <ImportWidget gridDefId={widget.ref_id} ctx={ctx} />
      </div>
    );
  }

  if (!inner) return null;

  const isNoPad = widget.widget_type === "grid" || widget.widget_type === "form" || widget.widget_type === "chart" || widget.widget_type === "image" || widget.widget_type === "forecast" || widget.widget_type === "optimisation";
  const widgetLabel = widget.title || widget.widget_type.replace(/_/g, " ");

  // A grid, a records list, a board, a Gantt and a KPI tile carry their
  // title in their own header or card; the others get a title band above
  // them (a Gantt showed its title twice, 2026-11-27).
  const titleInside = widget.widget_type === "advisor_insights" || widget.widget_type === "grid" || widget.widget_type === "form" || widget.widget_type === "board" || widget.widget_type === "gantt" || widget.widget_type === "metric_kpi" || widget.widget_type === "forecast" || widget.widget_type === "optimisation"
    || (BUTTON_WIDGET_TYPES.has(widget.widget_type) && !buttonTitleBand(widget));
  if (widget.show_title && widget.title && !titleInside) {
    return (
      <WidgetErrorBoundary widgetLabel={widgetLabel}>
        <div style={{ display: "flex", flexDirection: "column", height: "100%" }}>
          <div className="mvx-widget__header">{widget.title}</div>
          <div className={["mvx-widget__body", isNoPad ? "mvx-widget__body--flush" : ""].filter(Boolean).join(" ")}>
            {inner}
          </div>
        </div>
      </WidgetErrorBoundary>
    );
  }

  return <WidgetErrorBoundary widgetLabel={widgetLabel}>{inner}</WidgetErrorBoundary>;
}

export function MetricKpiWidget({ metricId, ctx, widgetProps, title }: { metricId: string; ctx: DemoContext; widgetProps?: WidgetProps; title?: string }) {
  const dateFormat = useDateFormat();
  const staticScope = widgetProps?.kpi_scope;
  // How this tile picks its context, set by the developer in the widget
  // editor. Legacy widgets (no explicit mode) infer it from the old fields so
  // their behaviour is unchanged: a kpi_scope means "pin", sync_context===false
  // means "total", otherwise "sync".
  const mode: "total" | "sync" | "pin" | "bar" =
    widgetProps?.kpi_context_mode ??
    (staticScope ? "pin" : widgetProps?.sync_context === false ? "total" : "sync");
  const sync = useContext(DashboardContextSyncContext);

  // Meta-only read: dimensions + metrics with no cells/totals, so it stays
  // fast on large models and gives us the metric's own dims for the selectors.
  const { data: meta } = useQuery({
    ...modelMetaQuery(ctx.revision_id),
    staleTime: 30_000,
  });
  const m = meta as GridData | undefined;
  const metric = (m?.all_metrics ?? m?.metrics)?.find(mm => mm.id === metricId);

  // "sync" mode: this KPI's selectors join the dashboard-wide context sync —
  // one deduped selector row drives every synced KPI and the grid/chart.
  const syncOn = mode === "sync";
  const kpiDims = (m?.all_dimensions ?? m?.dimensions ?? []).filter(
    d => metric?.dimension_ids?.includes(d.id),
  );
  const [context, setContext] = useState<Record<string, string>>({});
  const setContextValue = useWidgetContextSync(kpiDims, syncOn, context, setContext);
  const ownsSelector = useSelectorOwnership(syncOn);
  const selectorDims = syncOn ? kpiDims.filter(d => ownsSelector(d.id)) : [];

  // The scope sent to the server, per mode. "pin" fixes one member (works for
  // input AND calc metrics now — the server resolves the scoped total, fast
  // via a precomputed slice); "sync" follows the shared context once it has
  // seeded; "total" sends nothing (whole-model grand total, the '{}' fast
  // path). Every mode reads totals_only and keys on (revision, scope,
  // metric): two tiles of one metric and scope share a fetch, and each
  // fetch works out its own metric only.
  const syncScoped = syncOn && Object.keys(context).length > 0;
  // "bar": the bar's member for each bar dimension this metric has; the
  // total over the rest. Without a bar (or none of its dimensions on the
  // metric) that is the whole-model total.
  const barDimsOfMetric = mode === "bar" ? (sync?.barDims ?? []).filter(id => metric?.dimension_ids?.includes(id)) : [];
  useFollowsBar(barDimsOfMetric.length > 0);
  const barScope: Record<string, string> = Object.fromEntries(
    barDimsOfMetric.filter(id => sync?.values[id]).map(id => [id, sync!.values[id]]),
  );
  // A tile following the bar may also pin a member of a dimension the bar
  // does not hold ("open deals": the stage pinned, the bar's period and
  // manager followed).
  if (mode === "bar" && staticScope && !barDimsOfMetric.includes(staticScope.dimension_id) && metric?.dimension_ids?.includes(staticScope.dimension_id)) {
    barScope[staticScope.dimension_id] = staticScope.member_code;
  }
  const scope: Record<string, string> | undefined =
    mode === "pin" && staticScope
      ? { [staticScope.dimension_id]: staticScope.member_code }
      : syncScoped
        ? context
        : mode === "bar" && Object.keys(barScope).length > 0
          ? barScope
          : undefined;
  const valueReady = mode === "bar"
    ? !!metric && barDimsOfMetric.every(id => !!barScope[id])
    : mode !== "sync" || kpiDims.length === 0 || syncScoped;
  const scopeKey = JSON.stringify(scope ?? {});
  const { data: grid } = useQuery({
    queryKey: ["kpi-totals", ctx.revision_id, scopeKey, metricId],
    // fields "totals": the tile has its metadata (the meta query above) and
    // polls this every two seconds, so only the totals travel. metricIds:
    // the server works out this tile's metric and what it reads, not every
    // metric of the model — a scoped read of a 60-metric OPEX budget took
    // over a second per tile (2026-11-22).
    // Read with the dashboard's other tiles on this selection: one read
    // names all their metrics (api.getGridTotals, 2026-11-28).
    queryFn: ({ signal }) => api.getGridTotals(ctx.revision_id, metricId, scope, signal),
    enabled: valueReady,
    staleTime: 0,
    // Same cadence as the grid and chart widgets, so a change made elsewhere
    // (another user, a form, an import) reaches the card without a reload.
    // A same-page write reaches it sooner via invalidateModelData. While a
    // recalculation is running (an activation, an import) it polls as the
    // grid does, so the final figure replaces the interim one at once.
    refetchInterval: (q) => ((q.state.data as GridData | undefined)?.recalc_pending ? 250 : 2000),
  });
  const g = grid as GridData | undefined;
  // A calculated total read mid-recalculation is interim (EBITDA equal to
  // gross profit while the costs are still computing): marked as the grid
  // marks its calculated cells, never shown as final.
  const pending = !!g?.recalc_pending && metric?.is_input === false;

  // Absent ≠ zero: a scoped read omits a calc metric whose slice genuinely
  // has no value (the scheduler writes no row where the formula can't
  // evaluate), and rendering 0 for it would fabricate a number. Keep the
  // value undefined and show "—" below — the same display contract the grid
  // follows. A total the server WITHHOLDS from this viewer (its computation
  // reads a member they cannot see — GridData.withheld, keyed by the bare
  // metric id) is blank too, never 0, even if a value were ever sent with it.
  const value: number | undefined = g?.withheld?.includes(metricId) ? undefined : g?.totals?.[metricId];
  // A pinned member may carry its own number format (a Variance %
  // scenario, a margin line — format_property): the tile reads in it, as
  // the grid's cell there does.
  const memberFmt = memberFormatAt(m?.all_dimensions ?? m?.dimensions ?? [], scope);
  const fmt = memberFmt || (metric?.format ?? "number");

  // The comparison (widget_props.kpi_compare): the same total with one
  // dimension pinned to another member — Budget beside Actual+Forecast,
  // last year beside this one — when the metric has that dimension.
  const compare = widgetProps?.kpi_compare;
  const compareOn = !!compare && !!metric?.dimension_ids?.includes(compare.dimension_id);
  const compareScope = compareOn ? { ...(scope ?? {}), [compare!.dimension_id]: compare!.member_code } : undefined;
  const { data: compareGrid } = useQuery({
    queryKey: ["kpi-totals", ctx.revision_id, JSON.stringify(compareScope ?? {}), metricId],
    queryFn: ({ signal }) => api.getGridTotals(ctx.revision_id, metricId, compareScope, signal),
    enabled: valueReady && compareOn,
    staleTime: 0,
    refetchInterval: (q) => ((q.state.data as GridData | undefined)?.recalc_pending ? 250 : 2000),
  });
  const cg = compareGrid as GridData | undefined;
  const compareValue: number | undefined = !compareOn || cg?.withheld?.includes(metricId) ? undefined : cg?.totals?.[metricId];

  // The same reading as the grid (PlanningGrid's fmtMetric): a Percentage
  // metric is stored in percent units (67.7 shows as 67.7%), and the metric's
  // decimals apply. The tile used to multiply by 100 (67.7 → 6772.1%) and to
  // round currency to whole units whatever the metric said. An amount is
  // written at the tile's number_scale — "auto" unless the developer chose
  // otherwise: €20.1M, not €20,098,192 (IBCS).
  const scaleMode = widgetProps?.number_scale ?? "auto";
  // A model holding fractions stores 0.25 for 25% (migration 208).
  const pctScale = fmt === "percentage" && (memberFmt ? !!m?.percent_fractions : !!metric?.percent_fraction) ? 100 : 1;
  const fmtValue = (v: number, scaleBy = v): string => {
    const sc = scales(fmt) ? scaleFor(scaleMode, scaleBy) : scaleFor("none");
    const n = (v * pctScale) / sc.div;
    const dec0 = sc.decimals ?? metric?.format_decimals ?? (fmt === "percentage" ? 1 : 0);
    // A large amount is written whole: €20,418,650 (shownDecimals), unless
    // the tile's own Decimals setting asks for more (€20,418,650.00, €20.42M).
    const fixed = scales(fmt) ? widgetDecimals(widgetProps?.decimals) : undefined;
    const dec = fmt === "percentage" ? dec0 : amountDecimals(n, dec0, fixed);
    const digits = { minimumFractionDigits: dec, maximumFractionDigits: dec };
    return fmt === "picklist"
      ? (v === 0 ? "—" : metric?.picklist_options?.find(o => o.key === v)?.label ?? "—")
      : fmt === "boolean"
      ? (v ? "Yes" : "No")
      : fmt === "date"
      ? (v === 0 ? "—" : serialToLocal(v, dateFormat))
      : fmt === "currency"
      ? `${n < 0 ? "-" : ""}${metric?.format_currency || "$"}${Math.abs(n).toLocaleString("en-US", digits)}${sc.suffix}`
      : fmt === "percentage"
      ? `${n.toLocaleString("en-US", digits)}%`
      : `${n.toLocaleString("en-US", digits)}${sc.suffix}`;
  };
  const formatted = value === undefined ? "—" : fmtValue(value);
  // The difference, in the comparison's unit; a percentage's difference is
  // in points. Toned by kpi_good: "up" — more is good (revenue), "down" —
  // less is good (costs); without it, untoned.
  let compareLine: React.ReactNode = null;
  if (compareOn && value !== undefined && compareValue !== undefined && fmt !== "picklist" && fmt !== "date" && fmt !== "boolean") {
    const delta = value - compareValue;
    const scaleBy = Math.max(Math.abs(value), Math.abs(compareValue));
    const pct = compareValue !== 0 && fmt !== "percentage" ? (delta / Math.abs(compareValue)) * 100 : null;
    const good = widgetProps?.kpi_good;
    const tone = !good || delta === 0 ? "" : (delta > 0) === (good === "up") ? "mvx-kpi__delta--good" : "mvx-kpi__delta--bad";
    const memberLabel = compare!.label
      || (m?.all_dimensions ?? m?.dimensions)?.find(d => d.id === compare!.dimension_id)?.members.find(mm => mm.code === compare!.member_code)?.label
      || compare!.member_code;
    const deltaText = `${delta > 0 ? "+" : delta < 0 ? "−" : "±"}${fmtValue(Math.abs(delta), scaleBy).replace(/^-/, "")}${fmt === "percentage" ? " pts" : ""}`;
    compareLine = (
      <span className="mvx-kpi__compare" title={`${memberLabel}: ${fmtValue(compareValue, compareValue)}`}>
        vs {memberLabel} {fmtValue(compareValue, scaleBy)} · <span className={["mvx-kpi__delta", tone].filter(Boolean).join(" ")}>
          {deltaText}<Txt>{pct !== null ? ` (${pct > 0 ? "+" : pct < 0 ? "−" : ""}${Math.abs(pct).toFixed(1)}%)` : ""}</Txt>
        </span>
      </span>
    );
  }

  // No fallback to scope.member_code: a member absent from all_dimensions/
  // dimensions is exactly what a hidden dimension_member access rule looks
  // like (the server already filters it out) — falling back to the raw
  // code would leak its identity even though its value stays correctly
  // hidden above.
  const scopeLabel = mode === "pin" && staticScope
    ? ((m?.all_dimensions ?? m?.dimensions)?.find(d => d.id === staticScope.dimension_id)?.members.find(mm => mm.code === staticScope.member_code)?.label ?? null)
    : null;

  // Developer-chosen selector placement (widget_props.selectors_position).
  // Wherever they sit, the selectors must not move the number: the label /
  // value band is centred in the TILE (a grid row between two equal free
  // rows, or the cross-axis centre for a side placement), so two tiles of
  // the same height print their label and value at the same level whether
  // one, both or neither carries a selector row. Before, the selectors were
  // just another flex item in a centred column, which pushed the number of
  // a tile that had them down against its neighbour's (reported live:
  // "COST" and "HEADCOUNT" on different levels).
  const selPos = widgetProps?.selectors_position ?? "top";
  const selVertical = selPos === "left" || selPos === "right";
  return (
    <div
      className={[
        "mvx-kpi",
        selVertical ? `mvx-kpi--side mvx-kpi--side-${selPos}` : "mvx-kpi--stacked",
        widgetProps?.background === "none" ? "mvx-kpi--plain" : "",
      ].filter(Boolean).join(" ")}
    >
      {selectorDims.length > 0 && (
        <div className={`mvx-kpi__selectors mvx-kpi__selectors--${selPos}`}>
          <ContextSelectors
            dims={selectorDims as unknown as ChartContextDim[]}
            context={context}
            onChange={setContextValue}
            vertical={selVertical}
          />
        </div>
      )}
      <div className="mvx-kpi__body">
        {metric && (
          <span className="mvx-kpi__label" title={title ?? `${metric.label || metric.name}${scopeLabel ? ` · ${scopeLabel}` : ""}`}>
            {title ?? <>{metric.label || metric.name}{scopeLabel && <span className="mvx-kpi__scope"> · {scopeLabel}</span>}</>}
          </span>
        )}
        <span
          className={["mvx-kpi__value", pending ? "mvx-cell--pending" : ""].filter(Boolean).join(" ")}
          style={widgetProps?.color ? { color: widgetProps.color } : undefined}
          title={pending ? "Recalculating — this value is about to change" : g?.withheld?.includes(metricId) ? "Not shown: this value is worked out from members hidden from you" : undefined}
          aria-busy={pending || undefined}
        >{valueReady && g ? formatted : "—"}</span>
        {compareLine}
        <div className="mvx-kpi__accent" />
      </div>
    </div>
  );
}

export function IntegrationButtonWidget({ integrationId, label, buttonColor, corners }: { integrationId: string; label: string; buttonColor?: string; corners?: ButtonCorners }) {
  const radius = { borderRadius: buttonRadius(corners) };
  const fileRef = React.useRef<HTMLInputElement>(null);
  const [result, setResult] = useState<{ rows_imported?: number; rows_replaced?: number; rows_updated?: number; rows_unchanged?: number; error_rows?: number; errors?: { row: number; message: string }[]; message?: string } | null>(null);

  // A google_sheets integration needs no file — the server re-fetches its
  // configured sheet on every run — so its button syncs on click instead of
  // opening a picker. The list is how the widget learns the type.
  const { data: integrations = [] } = useQuery({ queryKey: ["integrations"], queryFn: () => api.listIntegrations() });
  const integration = (integrations as IntegrationDef[]).find(i => i.id === integrationId);
  const type = integration?.type;
  const isSheets = type === "google_sheets";
  // A REST API connector, an SFTP source or a model link reads its own
  // source: the click queues a run the worker carries out, and the button
  // follows it to its outcome (O109). It used to open a file picker.
  const isRemote = type === "rest_api";
  const [queued, setQueued] = useState("");
  const followed = useQuery({
    queryKey: ["my-integration-run", queued],
    queryFn: () => api.getMyIntegrationRun(queued),
    enabled: !!queued,
    refetchInterval: (q) => (q.state.data?.finished ? false : 1500),
  });
  // An export downloads a file built from this user's own view of the grid.
  const isExport = type === "file_export";

  // Values the loader asks for at each run ("Period end"): asked before the
  // file is chosen, sent with it, stamped on every row by the server.
  const params = runParametersOf(integration?.config);
  const [askParams, setAskParams] = useState(false);
  const [paramValues, setParamValues] = useState<Record<string, string>>({});

  const importKey = useImportKey();
  const run = useMutation({
    mutationFn: (file?: { csv?: string; xlsx_base64?: string }) =>
      api.runIntegration(integrationId, file && params.length ? { ...file, parameters: paramValues } : file, undefined, undefined, undefined,
        importKey.keyFor(JSON.stringify([integrationId, file ?? null, params.length ? paramValues : null]))),
    onSuccess: (data) => {
      importKey.done();
      const queuedRun = (data as { run_id?: string }).run_id;
      if (queuedRun) setQueued(queuedRun);
      else setResult(data as typeof result);
    },
    // A refused file lists its rows in the error's body: nothing went in.
    onError: (err) => setResult({ message: (err as Error).message, errors: (err as ApiError).body?.errors as ImportRowError[] | undefined }),
  });
  // The dashboard's selector bar: an export that follows it downloads the
  // members it shows (the period being looked at).
  const barSync = React.useContext(DashboardContextSyncContext);
  const download = useMutation({
    mutationFn: async () => {
      const bar = Object.fromEntries((barSync?.barDims ?? []).filter(id => barSync?.values[id]).map(id => [id, barSync!.values[id]]));
      const { blob, filename } = await api.downloadIntegrationExport(integrationId, bar);
      downloadBlob(blob, filename);
    },
    onError: (err) => setResult({ message: (err as Error).message }),
  });

  // A load this person could not put anything in (its table's records or
  // its grid's inputs are not theirs to change) is not offered at all.
  if (integration?.may_run === false) return null;

  if (isExport) {
    return (
      <div style={{ display: "flex", flexDirection: "column", width: "100%", height: "100%" }}>
        <CommandButton color={buttonColor} style={radius} onClick={() => { setResult(null); download.mutate(); }} disabled={download.isPending}>
          {download.isPending ? "Preparing…" : label}
        </CommandButton>
        {result?.message && !download.isPending && (
          <div style={{ fontSize: 12, color: "var(--color-danger)" }}>{result.message}</div>
        )}
      </div>
    );
  }

  // The file goes as it is — a workbook as base64, a CSV as text — and the
  // server applies the integration's saved column map.
  async function handleFile(e: React.ChangeEvent<HTMLInputElement>) {
    const file = e.target.files?.[0];
    e.target.value = "";
    if (!file) return;
    if (/\.xls[xm]$/i.test(file.name)) run.mutate({ xlsx_base64: await fileToBase64(file) });
    else run.mutate({ csv: await file.text() });
  }

  return (
    <div style={{ display: "flex", flexDirection: "column", width: "100%", height: "100%" }}>
      <input ref={fileRef} type="file" accept=".csv,.xlsx,.xlsm,text/csv" style={{ display: "none" }} onChange={handleFile} />
      <CommandButton
        style={radius}
        color={run.isSuccess ? "var(--color-info-solid)" : buttonColor}
        onClick={() => {
          setResult(null);
          setQueued("");
          if (isSheets || isRemote) run.mutate(undefined);
          else if (params.length > 0) setAskParams(true);
          else fileRef.current?.click();
        }}
        disabled={run.isPending || (!!queued && !followed.data?.finished)}
      >
        {run.isSuccess && (!queued || followed.data?.finished) && <CheckIcon size={15} aria-hidden="true" />}
        <Txt>{run.isPending ? (isSheets ? "Syncing…" : isRemote ? "Starting…" : "Importing…")
          : queued && !followed.data?.finished ? "Running…"
          : run.isSuccess ? "Done" : label}</Txt>
      </CommandButton>
      {queued && followed.data?.finished && (
        <div style={{ fontSize: 12, color: followed.data.status === "success" || followed.data.status === "partial" ? "var(--color-live)" : "var(--color-danger)" }}
          data-testid="integration-run-outcome">
          {followed.data.status === "success" || followed.data.status === "partial"
            ? `${followed.data.records_written} values written${followed.data.records_skipped ? `, ${followed.data.records_skipped} skipped` : ""}`
            : followed.data.message || `The run ended: ${followed.data.status}`}
        </div>
      )}
      <RunParametersDialog open={askParams} title={label} params={params} values={paramValues} onChange={setParamValues}
        onCancel={() => setAskParams(false)} onChoose={() => { setAskParams(false); fileRef.current?.click(); }} />
      {result && !run.isPending && (
        <div style={{ fontSize: 12, color: result.message ? "var(--color-danger)" : "var(--color-live)" }}>
          {result.message
            ? result.message
            : `${result.rows_imported ?? 0} rows imported${result.rows_updated ? ` (${result.rows_updated} updated by ${result.rows_updated === 1 ? "its" : "their"} code)` : ""}${result.rows_unchanged ? `, ${result.rows_unchanged} unchanged` : ""}${result.rows_replaced ? `, replacing ${result.rows_replaced} earlier record${result.rows_replaced === 1 ? "" : "s"}` : ""}${result.error_rows ? `, ${result.error_rows} errors` : ""}`}
          {result.errors && result.errors.length > 0 && (
            <div style={{ color: "var(--color-danger)" }}>
              Row {result.errors[0].row}: {result.errors[0].message}<Txt>{result.errors.length > 1 ? ` (+${result.errors.length - 1} more)` : ""}</Txt>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

// ctx/staticContext give every automation_button the same baseline
// (model_id, revision_id) plus the widget's own static widget_props.context
// (e.g. {"target_revision_id": "<uuid>"}) that a WorkflowActionWidget used
// to provide directly — TriggerRule/ResolveStartContext (internal/workflow)
// merges this payload with server-resolved RACI context before starting the
// instance, so a manual trigger button gets the same scoping a direct
// POST /api/workflow/start call would.
export function AutomationButtonWidget({ ruleId, label, buttonColor, corners, ctx, staticContext, confirmText, onOpenInstance }: { ruleId: string; label: string; buttonColor?: string; corners?: ButtonCorners; ctx: DemoContext; staticContext?: Record<string, string>; confirmText?: string; onOpenInstance?: (instanceId: string) => void }) {
  const radius = { borderRadius: buttonRadius(corners) };
  const { confirm, confirmElement } = useConfirm();

  // The rule list is the only way this widget can tell a runnable rule from
  // one that is disabled, event-triggered, or gone — the trigger endpoint
  // only reports that after a click. Rules outside the caller's access scope
  // simply don't appear, which is the "unauthorized" case below.
  // Scoped to the dashboard's revision (ctx): a dashboard previewed in a
  // non-active revision showed its own button as "not available" because the
  // rule list defaulted to the active revision (found live, 2026-09-11).
  const { data: rulesRaw = [], isLoading: rulesLoading } = useQuery({
    queryKey: ["automation-rules", ctx.revision_id],
    queryFn: () => api.listAutomationRules(ctx.revision_id),
  });
  const rule = (rulesRaw as AutomationRule[]).find(r => r.id === ruleId);

  const queryClient = useQueryClient();
  const trigger = useMutation({
    mutationFn: () => api.triggerRule(ruleId, { model_id: ctx.model_id, revision_id: ctx.revision_id, ...staticContext }),
    // A workflow status widget on the same page showed the run it had
    // replaced until its next 30-second poll: the button started a run the
    // page did not show (2026-12-18).
    onSuccess: () => { void queryClient.invalidateQueries({ queryKey: ["workflow-status"] }); },
  });

  // A workflow this person may not start (its "who starts it") is not
  // offered at all: the server would refuse the click.
  if (rule?.may_run === false) return null;

  // Explicit states, rather than a button that looks live and fails on click.
  const blocked =
    rulesLoading ? null
    : !rule ? "This automation isn't available to you, or no longer exists."
    : !rule.enabled ? `"${rule.name}" is disabled.`
    : rule.trigger_type !== "manual" ? `"${rule.name}" runs ${triggerWhen(rule.trigger_type)}, not on demand.`
    : null;

  if (blocked) {
    return (
      <div style={{ display: "flex", flexDirection: "column", width: "100%", height: "100%", gap: 4 }}>
        <CommandButton color="var(--color-disabled)" style={radius} disabled onClick={() => {}}>
          {label}
        </CommandButton>
        <span style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{blocked}</span>
      </div>
    );
  }

  const run = () => {
    if (confirmText) {
      confirm({ title: label, body: confirmText, confirmLabel: "Run", onConfirm: () => trigger.mutate() });
      return;
    }
    trigger.mutate();
  };

  const instanceId = trigger.data?.instance_id;

  return (
    <div style={{ display: "flex", flexDirection: "column", width: "100%", height: "100%", gap: 4 }}>
      <CommandButton
        style={radius}
        color={trigger.isSuccess ? "var(--color-success-solid)" : (buttonColor ?? "var(--color-success-solid)")}
        onClick={run}
        disabled={trigger.isPending || rulesLoading}
      >
        {trigger.isSuccess && <CheckIcon size={15} aria-hidden="true" />}
        <Txt>{trigger.isPending ? "Running…" : trigger.isSuccess ? "Started" : label}</Txt>
      </CommandButton>
      {trigger.isSuccess && (
        <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>
          {instanceId ? (
            onOpenInstance ? (
              <>
                Run started —{" "}
                <Button size="sm" variant="ghost" onClick={() => onOpenInstance(instanceId)}>
                  view its progress
                </Button>
              </>
            ) : (
              <>Run started — instance <code>{instanceId.slice(0, 8)}</code></>
            )
          ) : trigger.data?.service_job_id ? (
            <>Forecast started — it is saved when it ends; you are told if it fails.</>
          ) : (
            <>Started, but no instance was recorded.</>
          )}
        </div>
      )}
      {trigger.isError && <p className="mvx-admin-error">{(trigger.error as Error).message}</p>}
      {confirmElement}
    </div>
  );
}

// When an event rule runs, in words: its trigger type's event.
function triggerWhen(triggerType: string): string {
  switch (triggerType) {
    case "form_submit": return "when a record is submitted";
    case "form_approval": return "when a record is approved";
    case "record_updated": return "when a record changes";
    case "grid_change": return "when grid values change";
    case "forecast_finished": return "when a forecast finishes";
    case "schedule": return "on its schedule";
    case "integration_completed": return "when an integration run completes";
    case "integration_failed": return "when an integration run fails";
    default: return `on ${triggerType.replace(/_/g, " ")}`;
  }
}

// A records widget: the table of the dashboard's revision (hostCtx) — "not
// found" appeared for a dashboard previewed in a non-active revision because
// the list defaulted to the active one (found live, 2026-09-11). Tables reach
// business users and business admins only this way; see FormPanel. The
// widget offers "+ New record" only when its developer added the button.
export function FormWidgetPanel({ formId, ctx: hostCtx, title, newRecordButton, fixedFilters, columns, fixedSort, selects, follows }: {
  formId: string;
  ctx?: DemoContext;
  title?: string;
  newRecordButton?: boolean;
  fixedFilters?: RecordFilter[];
  columns?: string[];
  fixedSort?: { field: string; desc?: boolean };
  selects?: boolean;
  follows?: string[];
}) {
  const { data: formsRaw = [], isLoading } = useQuery({
    queryKey: ["forms", hostCtx?.revision_id ?? ""],
    queryFn: () => api.listForms(hostCtx?.revision_id),
    refetchInterval: 20_000,
  });
  const { data: demoCtx } = useDemo(undefined, { enabled: !hostCtx });
  const revisionId = (hostCtx ?? demoCtx)?.revision_id ?? "";
  const form = (formsRaw as FormDef[]).find((f) => f.id === formId);
  const follow = useFollowSelection(form, follows, revisionId);
  // A records widget following or making the dashboard's selection follows
  // the selector bar's: the bar stands above it.
  useFollowsBar((follows?.length ?? 0) > 0 || !!selects);
  const sync = useContext(DashboardContextSyncContext);
  const kept = form?.keeps_dimension_id;
  const selection = useMemo(
    () => (selects && sync && kept ? { code: sync.values[kept], onSelect: (code: string) => sync.setValue(kept, code) } : undefined),
    [selects, sync, kept],
  );
  if (!form) return isLoading ? <LoadingState /> : <EmptyState label="Table not found." />;
  return <FormPanel form={form} revisionId={revisionId} title={title} newRecordButton={newRecordButton} fixedFilters={fixedFilters} columns={columns} fixedSort={fixedSort}
    followFilters={follow.follow} prefill={follow.prefill} selection={selection} />;
}

// useFollowSelection: for each dimension field a records widget or board
// follows (record_follows), a filter to the dashboard's selected member of
// that field's dimension, and what a new record starts with. Outside a
// dashboard, or nothing selected, none.
function useFollowSelection(form: FormDef | undefined, follows: string[] | undefined, revisionId: string) {
  const sync = useContext(DashboardContextSyncContext);
  const following = (follows?.length ?? 0) > 0 && !!sync;
  // The model's dimensions as the grids and the selector bar read them (shared cache).
  const { data: meta } = useQuery({
    ...modelMetaQuery(revisionId),
    staleTime: 30_000,
    enabled: following,
  });
  const values = following ? sync!.values : undefined;
  return useMemo(() => {
    const m = meta as GridData | undefined;
    if (!form || !values || !m) return { follow: undefined, prefill: undefined };
    const f = followSelection(form, follows, values, m.all_dimensions ?? m.dimensions ?? []);
    return { follow: f.filters, prefill: f.prefill };
  }, [form, follows, values, meta]);
}

// A board widget's body: the table's records as cards in columns (BoardPanel).
// A table's records on a timeline (GanttPanel.tsx), with the widget's
// filters and the dashboard selection it follows, as the board.
export function GanttWidgetPanel({ formId, ctx: hostCtx, settings, fixedFilters, title, follows }: {
  formId: string;
  ctx?: DemoContext;
  settings: GanttSettings;
  fixedFilters?: RecordFilter[];
  title?: string;
  follows?: string[];
}) {
  const { data: formsRaw = [], isLoading } = useQuery({
    queryKey: ["forms", hostCtx?.revision_id ?? ""],
    queryFn: () => api.listForms(hostCtx?.revision_id),
    refetchInterval: 20_000,
  });
  const { data: demoCtx } = useDemo(undefined, { enabled: !hostCtx });
  const revisionId = (hostCtx ?? demoCtx)?.revision_id ?? "";
  const form = (formsRaw as FormDef[]).find((f) => f.id === formId);
  const follow = useFollowSelection(form, follows, revisionId);
  useFollowsBar((follows?.length ?? 0) > 0);
  if (!form) return isLoading ? <LoadingState /> : <EmptyState label="Table not found." />;
  return <GanttPanel form={form} revisionId={revisionId} settings={settings} fixedFilters={fixedFilters} followFilters={follow.follow} title={title} />;
}

export function BoardWidgetPanel({ formId, ctx: hostCtx, settings, newRecordButton, fixedFilters, title, follows }: {
  formId: string;
  ctx?: DemoContext;
  settings: BoardSettings;
  newRecordButton?: boolean;
  fixedFilters?: RecordFilter[];
  title?: string;
  follows?: string[];
}) {
  const { data: formsRaw = [], isLoading } = useQuery({
    queryKey: ["forms", hostCtx?.revision_id ?? ""],
    queryFn: () => api.listForms(hostCtx?.revision_id),
    refetchInterval: 20_000,
  });
  const { data: demoCtx } = useDemo(undefined, { enabled: !hostCtx });
  const revisionId = (hostCtx ?? demoCtx)?.revision_id ?? "";
  const form = (formsRaw as FormDef[]).find((f) => f.id === formId);
  const follow = useFollowSelection(form, follows, revisionId);
  useFollowsBar((follows?.length ?? 0) > 0);
  if (!form) return isLoading ? <LoadingState /> : <EmptyState label="Table not found." />;
  return <BoardPanel form={form} revisionId={revisionId} settings={settings} newRecordButton={newRecordButton} fixedFilters={fixedFilters} followFilters={follow.follow} title={title} prefill={follow.prefill} />;
}
