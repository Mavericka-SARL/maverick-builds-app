import React, { useState, useEffect, useContext, useId } from "react";
import { useQuery } from "@tanstack/react-query";
import {
  ResponsiveContainer,
  BarChart, Bar,
  LineChart, Line,
  PieChart, Pie, Cell,
  ScatterChart, Scatter, XAxis, YAxis, CartesianGrid, Tooltip, Legend,
  LabelList,
} from "recharts";
import {
  api,
  type DashboardWidget,
  type DemoContext,
  type GridChartConfig,
  type CategoryChartData,
  type ScatterChartData,
  type HistogramChartData,
  type ChartData,
  type ChartContextDim,
} from "../../api/client";
import { CHART_COLORS, formatValue, CHART_TYPE_LABELS, isChartConfigComplete, niceTicks, axisTickFormatter } from "./chartTypes";
import { ContextSelectors } from "./ContextSelectors";
import { withoutAllMembers } from "./allMembers";
import { useSelectorOwnership, useSyncSetter, useWidgetContextSync, DashboardContextSyncContext } from "../dashboardContextSync";
import { Txt } from "../../ui";

// ── Category labels ───────────────────────────────────────────────────────────

// A bar chart's category label, wrapped to the width its bar has on as many
// lines as it needs, so no category goes unlabelled (the axis used to drop
// every label that would overlap a neighbour) and no label is cut: text is
// never cut off (owner, 2026-11-21: "Unass…", "Business applicati…"). A word
// longer than a line breaks with a hyphen; the full name is the tooltip.
function tickChars(perTick: number): number {
  return Math.max(4, Math.floor((perTick - 6) / 6));
}

function categoryLines(label: string, maxChars: number): string[] {
  const lines: string[] = [];
  let line = "";
  for (let word of label.split(/\s+/).filter(Boolean)) {
    while (word.length > maxChars) {
      if (line) { lines.push(line); line = ""; }
      lines.push(word.slice(0, maxChars - 1) + "-");
      word = word.slice(maxChars - 1);
    }
    const next = line ? `${line} ${word}` : word;
    if (next.length <= maxChars) { line = next; continue; }
    lines.push(line);
    line = word;
  }
  if (line) lines.push(line);
  return lines.length ? lines : [""];
}

// The category axis is as tall as its longest label: two lines fit the
// height it always had.
function categoryAxisHeight(labels: string[], maxChars: number | undefined): number {
  if (maxChars === undefined) return 36;
  const most = labels.reduce((n, l) => Math.max(n, categoryLines(l, maxChars).length), 1);
  return Math.max(36, 10 + 13 * most);
}

function CategoryTick(props: { x?: number; y?: number; payload?: { value: string }; width?: number; visibleTicksCount?: number; maxChars?: number }) {
  const { x = 0, y = 0, payload, width = 0, visibleTicksCount = 1 } = props;
  const label = String(payload?.value ?? "");
  const maxChars = props.maxChars ?? tickChars(width > 0 && visibleTicksCount > 0 ? width / visibleTicksCount : 80);
  return (
    <g transform={`translate(${x},${y})`}>
      <title>{label}</title>
      <text textAnchor="middle" fontSize={11} fill="var(--color-text-muted)">
        {categoryLines(label, maxChars).map((l, i) => <tspan key={i} x={0} dy={i === 0 ? 12 : 13}>{l}</tspan>)}
      </text>
    </g>
  );
}

// ── Value formatter for axes ──────────────────────────────────────────────────

function makeAxisFormatter(format: string | undefined, currencySymbol: string, decimals?: number) {
  return (v: number) => formatValue(v, format, currencySymbol, decimals);
}

// ── Empty / error states ──────────────────────────────────────────────────────

// A chart's frame while its data loads: axes, and bars shimmering where the
// chart will be, instead of a line of text in an empty box (2026-11-29).
const SKELETON_BARS = [0.45, 0.7, 0.55, 0.85, 0.6, 0.75, 0.5];
function ChartSkeleton() {
  return (
    <div role="status" aria-label="Loading chart" style={{ position: "absolute", inset: 0, padding: "12px 16px 28px 44px", display: "flex" }}>
      <div style={{ flex: 1, display: "flex", alignItems: "flex-end", gap: "5%", padding: "0 4%",
        borderLeft: "1px solid var(--color-border)", borderBottom: "1px solid var(--color-border)" }}>
        {SKELETON_BARS.map((h, i) => (
          <div key={i} className="mvx-skeleton" style={{ flex: 1, height: `${h * 100}%`, borderRadius: "3px 3px 0 0" }} />
        ))}
      </div>
    </div>
  );
}

function EmptyState({ message }: { message: string }) {
  return (
    <div style={{ display: "flex", alignItems: "center", justifyContent: "center", height: "100%", color: "var(--color-text-muted)", fontSize: 13, textAlign: "center", padding: 16 }}>
      {message}
    </div>
  );
}

// ── Individual chart renderers ────────────────────────────────────────────────

// Recharts hands chart-level clicks the hovered category index; tolerate
// the string form some versions emit.
function tooltipIndex(state: unknown): number | null {
  const raw = (state as { activeTooltipIndex?: number | string } | null)?.activeTooltipIndex;
  const i = typeof raw === "string" ? parseInt(raw, 10) : raw;
  return typeof i === "number" && Number.isInteger(i) ? i : null;
}

type CategoryClick = ((index: number) => void) | undefined;

// SeriesLegend is a bar or line chart's legend: one entry per series, in the
// chart's order — Recharts' own sorted them by name and gave each series of a
// chart with forecast periods a second "(forecast)" entry — and, when some
// periods are forecast, one key saying how they are drawn.
function SeriesLegend({ series, forecast }: { series: Array<{ metric_id: string; label: string }>; forecast?: "line" | "bar" }) {
  return (
    <div className="mvx-chart-legend">
      {series.map((s, i) => (
        <span key={s.metric_id} className="mvx-chart-legend__item">
          <span className="mvx-chart-legend__swatch" style={{ background: CHART_COLORS[i % CHART_COLORS.length] }} />
          <Txt>{s.label}</Txt>
        </span>
      ))}
      {forecast === "line" && (
        <span className="mvx-chart-legend__item mvx-chart-legend__key">
          <svg width={22} height={8} aria-hidden><line x1={0} y1={4} x2={22} y2={4} stroke="currentColor" strokeWidth={2} /></svg>actual
          <svg width={22} height={8} aria-hidden><line x1={0} y1={4} x2={22} y2={4} stroke="currentColor" strokeWidth={2} strokeDasharray="5 4" /></svg>forecast
        </span>
      )}
      {forecast === "bar" && (
        <span className="mvx-chart-legend__item mvx-chart-legend__key">
          <span className="mvx-chart-legend__swatch" style={{ background: "currentColor" }} />actual
          <span className="mvx-chart-legend__swatch mvx-chart-legend__swatch--hatched" />forecast
        </span>
      )}
    </div>
  );
}

// valueTicks are a chart's round value-axis ticks over its values (each
// category's stacked sum when stacked), from zero unless the chart says not.
function valueTicks(data: CategoryChartData, stacked: boolean, fromZero: boolean): number[] {
  let lo = Infinity, hi = -Infinity;
  data.categories.forEach((_, i) => {
    if (stacked) {
      let pos = 0, neg = 0;
      data.series.forEach(s => { const v = s.values[i]; if (v != null) { if (v >= 0) pos += v; else neg += v; } });
      lo = Math.min(lo, neg); hi = Math.max(hi, pos);
    } else {
      data.series.forEach(s => { const v = s.values[i]; if (v != null) { lo = Math.min(lo, v); hi = Math.max(hi, v); } });
    }
  });
  if (!Number.isFinite(lo)) return [];
  if (fromZero) { lo = Math.min(0, lo); hi = Math.max(0, hi); }
  return niceTicks(lo, hi);
}

// categoryStep labels every n-th category so the labels keep even steps and
// do not overlap: the axis's own interval skipped unevenly (Apr 2027, then
// Aug 2027).
function categoryStep(count: number, plotWidth: number, labelWidth = 56): number {
  return plotWidth > 0 ? Math.max(1, Math.ceil((count * labelWidth) / Math.max(1, plotWidth - 80))) : 1;
}

// A forecast period's bar (the chart's actual_metric_id is 0 there): the
// series' colour hatched on the background, outlined — IBCS draws actual
// solid and forecast hatched.
function hatchId(uid: string, i: number) {
  return `mvx-hatch-${uid.replace(/[^a-zA-Z0-9_-]/g, "")}-${i}`;
}

function BarChartRenderer({ data, config, currencySymbol, decimals, onCategoryClick }: { data: CategoryChartData; config: GridChartConfig; currencySymbol: string; decimals?: number; onCategoryClick?: CategoryClick }) {
  const uid = useId();
  const fmt = makeAxisFormatter(config.value_format, currencySymbol, decimals);
  const showLegend = config.show_legend ?? data.series.length > 1;
  const actual = data.actual && data.actual.length === data.categories.length && data.actual.some(a => !a) ? data.actual : undefined;
  const chartData = data.categories.map((cat, i) => {
    const row: Record<string, unknown> = { name: cat.label };
    data.series.forEach(s => { row[s.label] = s.values[i] ?? null; });
    return row;
  });
  // Every category labelled while each has room for its two-line label;
  // a narrow chart labels every n-th (24 months in 275px overlapped).
  const [plotWidth, setPlotWidth] = useState(0);
  const every = categoryStep(data.categories.length, plotWidth, data.categories.length <= 24 ? 40 : 56);
  const ticks = valueTicks(data, !!config.stacked, true);
  const tickFmt = ticks.length > 1 ? axisTickFormatter(ticks, config.value_format, currencySymbol) : fmt;
  // The plot is the chart less its margins (8 + 32) and the value axis (60).
  const maxChars = plotWidth > 0 ? tickChars((plotWidth - 100) / Math.max(1, Math.ceil(data.categories.length / every))) : undefined;
  // A value written above the tallest bar needs room over the plot ("4" was cut in half).
  const top = config.show_values && !config.stacked ? 20 : 8;
  return (
    <ResponsiveContainer width="100%" height="100%" onResize={(w) => setPlotWidth(w)}>
      {/* The last bar's label is centred on a slot narrower than it once there are many bars (36 months). */}
      <BarChart data={chartData} margin={{ top, right: 32, left: 8, bottom: 8 }}
        style={{ cursor: onCategoryClick ? "pointer" : undefined }}
        onClick={onCategoryClick ? (state) => { const i = tooltipIndex(state); if (i !== null) onCategoryClick(i); } : undefined}>
        <CartesianGrid strokeDasharray="3 3" stroke="var(--color-border)" />
        {/* Every category labelled while there are few enough to read; a long run keeps the axis's own spacing. */}
        {data.categories.length <= 24
          ? <XAxis dataKey="name" interval={every - 1} height={categoryAxisHeight(data.categories.map(c => c.label), maxChars)} tick={<CategoryTick maxChars={maxChars} />} />
          : <XAxis dataKey="name" interval={every - 1} tick={{ fontSize: 11 }} />}
        {ticks.length > 1
          ? <YAxis tickFormatter={tickFmt} tick={{ fontSize: 11 }} ticks={ticks} domain={[ticks[0], ticks[ticks.length - 1]]} interval={0} />
          : <YAxis tickFormatter={fmt} tick={{ fontSize: 11 }} />}
        <Tooltip formatter={(v: unknown) => formatValue(v as number, config.value_format, currencySymbol, decimals)} />
        {(showLegend || actual) && <Legend content={() => <SeriesLegend series={showLegend ? data.series : []} forecast={actual ? "bar" : undefined} />} />}
        {actual && (
          <defs>
            {data.series.map((s, i) => (
              <pattern key={s.metric_id} id={hatchId(uid, i)} patternUnits="userSpaceOnUse" width={6} height={6} patternTransform="rotate(45)">
                <rect width={6} height={6} fill="var(--color-surface)" />
                <line x1={0} y1={0} x2={0} y2={6} stroke={CHART_COLORS[i % CHART_COLORS.length]} strokeWidth={2} />
              </pattern>
            ))}
          </defs>
        )}
        {data.series.map((s, i) => (
          <Bar key={s.metric_id} dataKey={s.label} fill={CHART_COLORS[i % CHART_COLORS.length]}
            stackId={config.stacked ? "stack" : undefined}>
            {actual && actual.map((a, j) => (
              <Cell key={j} fill={a ? CHART_COLORS[i % CHART_COLORS.length] : `url(#${hatchId(uid, i)})`}
                stroke={CHART_COLORS[i % CHART_COLORS.length]} strokeWidth={a ? 0 : 1} />
            ))}
            {config.show_values && (
              // eslint-disable-next-line @typescript-eslint/no-explicit-any
              <LabelList dataKey={s.label} position={config.stacked ? "center" : "top"} formatter={fmt as any} style={{ fontSize: 10 }} />
            )}
          </Bar>
        ))}
      </BarChart>
    </ResponsiveContainer>
  );
}

function LineChartRenderer({ data, config, currencySymbol, decimals, onCategoryClick }: { data: CategoryChartData; config: GridChartConfig; currencySymbol: string; decimals?: number; onCategoryClick?: CategoryClick }) {
  const fmt = makeAxisFormatter(config.value_format, currencySymbol, decimals);
  const showDots = data.categories.length <= 24;
  const showLegend = config.show_legend ?? data.series.length > 1;
  // With actual periods marked, each series is two lines: solid over the
  // actuals, dashed over the forecast from the last actual point on, so
  // the two meet (IBCS: actual solid, forecast dashed).
  const actual = data.actual && data.actual.length === data.categories.length && data.actual.some(a => !a) && data.actual.some(a => a)
    ? data.actual : undefined;
  const fcKey = (label: string) => `${label} (forecast)`;
  const [plotWidth, setPlotWidth] = useState(0);
  const every = categoryStep(data.categories.length, plotWidth);
  const ticks = valueTicks(data, false, config.y_axis_from_zero !== false);
  const tickFmt = ticks.length > 1 ? axisTickFormatter(ticks, config.value_format, currencySymbol) : fmt;
  const chartData = data.categories.map((cat, i) => {
    const row: Record<string, unknown> = { name: cat.label };
    data.series.forEach(s => {
      const raw = s.values[i];
      const v = raw === null ? undefined : raw;
      if (!actual) {
        row[s.label] = v;
        return;
      }
      row[s.label] = actual[i] ? v : undefined;
      row[fcKey(s.label)] = !actual[i] || actual[i + 1] === false ? v : undefined;
    });
    return row;
  });
  return (
    <ResponsiveContainer width="100%" height="100%" onResize={(w) => setPlotWidth(w)}>
      {/* A line chart plots its last category ON the right edge (a bar sits inside its slot), so its label, centred
          there, needs half its width beyond the plot: "Dec 2028" was cut to "Dec 202" with 16. */}
      <LineChart data={chartData} margin={{ top: 8, right: 32, left: 8, bottom: 8 }}
        style={{ cursor: onCategoryClick ? "pointer" : undefined }}
        onClick={onCategoryClick ? (state) => { const i = tooltipIndex(state); if (i !== null) onCategoryClick(i); } : undefined}>
        <CartesianGrid strokeDasharray="3 3" stroke="var(--color-border)" />
        <XAxis dataKey="name" tick={{ fontSize: 11 }} interval={every - 1} />
        {ticks.length > 1
          ? <YAxis tickFormatter={tickFmt} tick={{ fontSize: 11 }} ticks={ticks} domain={[ticks[0], ticks[ticks.length - 1]]} interval={0} />
          : <YAxis tickFormatter={fmt} tick={{ fontSize: 11 }}
              domain={config.y_axis_from_zero === false ? ["auto", "auto"] : [0, "auto"]} />}
        <Tooltip formatter={(v: unknown) => formatValue(v as number, config.value_format, currencySymbol, decimals)} />
        {(showLegend || actual) && <Legend content={() => <SeriesLegend series={showLegend ? data.series : []} forecast={actual ? "line" : undefined} />} />}
        {data.series.map((s, i) => (
          <Line
            key={s.metric_id}
            type="linear"
            dataKey={s.label}
            stroke={CHART_COLORS[i % CHART_COLORS.length]}
            dot={showDots}
            connectNulls={false}
          />
        ))}
        {actual && data.series.map((s, i) => (
          <Line
            key={s.metric_id + ":fc"}
            type="linear"
            dataKey={fcKey(s.label)}
            stroke={CHART_COLORS[i % CHART_COLORS.length]}
            strokeDasharray="5 4"
            // A marker's outline drawn whole: the line's dash pattern broke it.
            dot={showDots ? { r: 3, fill: "var(--color-surface)", strokeWidth: 1.5, strokeDasharray: "0" } : false}
            activeDot={{ r: 4, strokeDasharray: "0" }}
            connectNulls={false}
          />
        ))}
      </LineChart>
    </ResponsiveContainer>
  );
}

function PieChartRenderer({ data, config, currencySymbol, decimals, onCategoryClick }: { data: CategoryChartData; config: GridChartConfig; currencySymbol: string; decimals?: number; onCategoryClick?: CategoryClick }) {
  const series = data.series[0];
  if (!series) return <EmptyState message="No data for the selected context." />;

  const hasNegative = data.categories.some((_, i) => (series.values[i] ?? 0) < 0);
  if (hasNegative) {
    return <EmptyState message="Pie charts require non-negative values. Use a bar chart for this metric." />;
  }

  const raw = data.categories
    .map((cat, i) => ({ name: cat.label, value: series.values[i] ?? 0, idx: i as number | undefined }))
    .filter(d => d.value > 0);

  if (raw.length === 0) return <EmptyState message="No data for the selected context." />;

  let slices = raw;
  if (raw.length > 12) {
    const sorted = [...raw].sort((a, b) => b.value - a.value);
    const top11 = sorted.slice(0, 11);
    const otherTotal = sorted.slice(11).reduce((sum, d) => sum + d.value, 0);
    slices = [...top11, { name: "Other", value: otherTotal, idx: undefined }];
  }

  const total = slices.reduce((sum, d) => sum + d.value, 0);
  const showLegend = config.show_legend ?? true;

  return (
    <ResponsiveContainer width="100%" height="100%">
      <PieChart style={{ cursor: onCategoryClick ? "pointer" : undefined }}>
        <Pie
          onClick={onCategoryClick ? (_, i) => { const idx = slices[i]?.idx; if (typeof idx === "number") onCategoryClick(idx); } : undefined}
          data={slices}
          dataKey="value"
          nameKey="name"
          cx="50%"
          cy="50%"
          outerRadius="70%"
        >
          {slices.map((_, i) => (
            <Cell key={i} fill={CHART_COLORS[i % CHART_COLORS.length]} />
          ))}
        </Pie>
        <Tooltip
          formatter={((v: unknown, name: unknown) => {
            const val = v as number;
            return [
              `${formatValue(val, config.value_format, currencySymbol, decimals)} (${total > 0 ? ((val / total) * 100).toFixed(1) : 0}%)`,
              name,
            ];
          // eslint-disable-next-line @typescript-eslint/no-explicit-any
          }) as any}
        />
        {showLegend && <Legend wrapperStyle={{ fontSize: 12 }} />}
      </PieChart>
    </ResponsiveContainer>
  );
}

function ScatterChartRenderer({ data, config, currencySymbol, decimals }: { data: ScatterChartData; config: GridChartConfig; currencySymbol: string; decimals?: number }) {
  const fmt = makeAxisFormatter(config.value_format, currencySymbol, decimals);
  return (
    <ResponsiveContainer width="100%" height="100%">
      <ScatterChart margin={{ top: 8, right: 16, left: 8, bottom: 24 }}>
        <CartesianGrid strokeDasharray="3 3" stroke="var(--color-border)" />
        <XAxis
          dataKey="x"
          name={data.x_metric.label}
          tickFormatter={fmt}
          type="number"
          tick={{ fontSize: 11 }}
          label={{ value: data.x_metric.label, position: "insideBottom", offset: -12, fontSize: 11 }}
        />
        <YAxis
          dataKey="y"
          name={data.y_metric.label}
          tickFormatter={fmt}
          type="number"
          tick={{ fontSize: 11 }}
          label={{ value: data.y_metric.label, angle: -90, position: "insideLeft", fontSize: 11 }}
        />
        <Tooltip
          content={({ payload }) => {
            if (!payload?.length) return null;
            const p = payload[0].payload as { label: string; x: number; y: number };
            return (
              <div style={{ background: "var(--color-surface)", border: "1px solid var(--color-border)", borderRadius: 6, padding: "8px 12px", fontSize: 12 }}>
                <div style={{ fontWeight: 600, marginBottom: 4 }}>{p.label}</div>
                <div>{data.x_metric.label}: {formatValue(p.x, config.value_format, currencySymbol, decimals)}</div>
                <div>{data.y_metric.label}: {formatValue(p.y, config.value_format, currencySymbol, decimals)}</div>
              </div>
            );
          }}
        />
        <Scatter data={data.points} fill={CHART_COLORS[0]} />
      </ScatterChart>
    </ResponsiveContainer>
  );
}

function HistogramRenderer({ data, config, currencySymbol, decimals }: { data: HistogramChartData; config: GridChartConfig; currencySymbol: string; decimals?: number }) {
  const chartData = data.bins.map(b => ({
    range: `${formatValue(b.min, config.value_format, currencySymbol, decimals)}–${formatValue(b.max, config.value_format, currencySymbol, decimals)}`,
    count: b.count,
  }));
  return (
    <div style={{ display: "flex", flexDirection: "column", height: "100%", gap: 4 }}>
      <div style={{ fontSize: 11, color: "var(--color-text-muted)", textAlign: "center" }}>
        {data.observation_count} observations · {data.metric.label}
      </div>
      <div style={{ flex: 1, minHeight: 0 }}>
        <ResponsiveContainer width="100%" height="100%">
          <BarChart data={chartData} barCategoryGap={0} margin={{ top: 4, right: 16, left: 8, bottom: 8 }}>
            <CartesianGrid strokeDasharray="3 3" stroke="var(--color-border)" vertical={false} />
            <XAxis dataKey="range" tick={{ fontSize: 10 }} interval="preserveStartEnd" />
            <YAxis
              allowDecimals={false}
              tick={{ fontSize: 11 }}
              label={{ value: "Count", angle: -90, position: "insideLeft", fontSize: 11 }}
            />
            <Tooltip formatter={(v: unknown) => [v as number, "Count"]} labelFormatter={(l: unknown) => `Range: ${l}`} />
            <Bar dataKey="count" fill={CHART_COLORS[0]} />
          </BarChart>
        </ResponsiveContainer>
      </div>
    </div>
  );
}

function ChartBody({ data, config, currencySymbol, decimals, onCategoryClick }: { data: ChartData; config: GridChartConfig; currencySymbol: string; decimals?: number; onCategoryClick?: CategoryClick }) {
  // A series named in the chart's settings carries that name in the legend
  // and tooltip; the metric's label otherwise.
  const names = config.series_names;
  if (names && (data.chart_type === "bar" || data.chart_type === "line")) {
    const cat = data as CategoryChartData;
    data = { ...cat, series: cat.series.map(s => ({ ...s, label: names[s.metric_id]?.trim() || s.label })) };
  }
  switch (data.chart_type) {
    case "bar":
      return <BarChartRenderer data={data as CategoryChartData} config={config} currencySymbol={currencySymbol} decimals={decimals} onCategoryClick={onCategoryClick} />;
    case "line":
      return <LineChartRenderer data={data as CategoryChartData} config={config} currencySymbol={currencySymbol} decimals={decimals} onCategoryClick={onCategoryClick} />;
    case "pie":
      return <PieChartRenderer data={data as CategoryChartData} config={config} currencySymbol={currencySymbol} decimals={decimals} onCategoryClick={onCategoryClick} />;
    case "scatter":
      return <ScatterChartRenderer data={data as ScatterChartData} config={config} currencySymbol={currencySymbol} decimals={decimals} />;
    case "histogram":
      return <HistogramRenderer data={data as HistogramChartData} config={config} currencySymbol={currencySymbol} decimals={decimals} />;
    default:
      return <EmptyState message="Unknown chart type." />;
  }
}

// format_currency is a literal symbol per metric (e.g. "$", "€"), not a
// single app-wide setting — a chart can plot several metrics at once, so
// there's no one "correct" symbol in general; using the first plotted
// metric's own symbol at least ties the axis/tooltip formatting to a real
// per-metric setting instead of a value picked with no connection to any
// metric in the model.
function firstMetricFormatCurrency(data: ChartData | undefined): string {
  if (!data) return "";
  switch (data.chart_type) {
    case "bar":
    case "line":
    case "pie":
      return data.series[0]?.format_currency ?? "";
    case "scatter":
      return data.x_metric.format_currency;
    case "histogram":
      return data.metric.format_currency;
    default:
      return "";
  }
}

// ── Main ChartWidget ──────────────────────────────────────────────────────────

export function ChartWidget({ widget, ctx }: { widget: DashboardWidget; ctx: DemoContext }) {
  const chartConfig = widget.widget_props?.chart;

  const [context, setContext] = useState<Record<string, string>>(() => withoutAllMembers(chartConfig?.context_defaults));

  // Reset context when the plotted dimension changes
  const configKey = `${widget.id}:${chartConfig?.dimension_id}`;
  const prevConfigKeyRef = React.useRef(configKey);
  useEffect(() => {
    if (prevConfigKeyRef.current !== configKey) {
      prevConfigKeyRef.current = configKey;
      setContext(withoutAllMembers(chartConfig?.context_defaults));
    }
  }, [configKey, chartConfig?.context_defaults]);

  const refreshMs = (chartConfig?.refresh_seconds ?? 2) * 1000;
  // Sync is ON unless the widget explicitly opts out — a dashboard's
  // widgets sharing one context (and one set of selectors) is the norm.
  const syncOn = widget.widget_props?.sync_context !== false;
  const sharedValues = useContext(DashboardContextSyncContext)?.values;
  // The page's selector values go with every request of a synced chart; the
  // server applies those on the chart's dimensions its context does not name.
  // A chart learns its dimensions only from its first answer, so that first
  // request used to go out with none and drew every scenario added together
  // until the second (2026-11-08).
  const pageValues = syncOn && sharedValues && Object.keys(sharedValues).length > 0 ? sharedValues : undefined;
  // The chart's own dimensions (its grid's, the description grids on the page
  // share): only the page values on those apply, so only those go with the
  // request and key it — a value another widget added for a dimension this
  // chart lacks (Global portfolio, beside a chart by region) sent it again,
  // two or three loads of every chart on a dashboard's first opening
  // (2026-11-27). Until the description arrives, the chart waits for it.
  // Only the grid's own description (fields "grid"): the model's dimensions
  // with every member, 1.25 MB on the development-programme model, came with
  // it before each chart could ask for its data (2026-11-29). Its own key
  // ("own"), still under "grid-meta" so it refreshes with the model's data:
  // a grid widget's description of the same grid carries all of them.
  // A business dashboard's answer names them (grid_dimension_ids): then the
  // chart asks for its data straight away, without this read first.
  const knownDims = widget.grid_dimension_ids;
  const { data: gridMeta, isError: gridMetaFailed } = useQuery({
    queryKey: ["grid-meta", ctx.revision_id, widget.ref_id ?? "all", "own"],
    queryFn: () => api.getGrid(ctx.revision_id, widget.ref_id ?? undefined, { metaOnly: true, fields: "grid" }),
    staleTime: 30_000,
    enabled: !!pageValues && !!widget.ref_id && !knownDims,
  });
  const ownDims = React.useMemo(() => {
    if (knownDims) return new Set(knownDims);
    const ds = (gridMeta as { dimensions?: { id: string }[] } | undefined)?.dimensions;
    return ds ? new Set(ds.map(d => d.id)) : null;
  }, [gridMeta, knownDims]);
  const plotted = chartConfig?.dimension_id;
  const shared = React.useMemo(() => {
    if (!pageValues || !ownDims) return pageValues;
    // Not the plotted dimension either: the chart draws each of its members.
    const own = Object.fromEntries(Object.entries(pageValues).filter(([k]) => ownDims.has(k) && k !== plotted));
    return Object.keys(own).length > 0 ? own : undefined;
  }, [pageValues, ownDims, plotted]);
  const pageReady = !pageValues || !widget.ref_id || !!ownDims || gridMetaFailed;
  // The scope the server reads: the chart's own context, and the page's
  // values on the dimensions it does not name. The query is keyed on that, so
  // adopting a page value the request already carried (the chart learns its
  // dimensions from its first answer and copies the bar's member into its
  // context) does not send the same request again: every chart under a
  // selector bar loaded twice (2026-11-21).
  const scopeKey = React.useMemo(() => {
    const merged: Record<string, string> = { ...(shared ?? {}), ...context };
    return JSON.stringify(Object.keys(merged).sort().map(k => [k, merged[k]]));
  }, [shared, context]);

  // Fetch chart data — resolved and rolled up server-side (internal/rollup
  // via chart.go), matching the grid exactly instead of a second client-side
  // computation over raw grid cells.
  const { data: chartData, isPending, isError } = useQuery({
    queryKey: ["chart-data", ctx.revision_id, widget.id, scopeKey],
    queryFn: ({ signal }) => api.getChartData(widget.id, context, shared, signal),
    enabled: !!chartConfig && isChartConfigComplete(chartConfig) && pageReady,
    // An answer younger than the refresh is current: a chart mounted again
    // (its row moved below the selector bar as the widgets around it
    // loaded) used it instead of loading again (2026-11-27).
    staleTime: refreshMs,
    refetchInterval: refreshMs,
    refetchOnWindowFocus: true,
    placeholderData: (prev) => prev,
  });

  const currencySymbol = firstMetricFormatCurrency(chartData) || "$";

  // Must be called unconditionally on every render (rules of hooks), so
  // this sits before the early-return guard below — dims/context/setContext
  // are all already available at this point regardless of chartConfig.
  const dims: ChartContextDim[] = chartData?.context_dims ?? [];
  const setContextValue = useWidgetContextSync(dims, syncOn, context, setContext);
  const ownsSelector = useSelectorOwnership(syncOn);
  // The server resolves for a VISIBLE member when the requested one is hidden
  // from this viewer (a developer's context_defaults pin, say) and reports
  // the context it used. Adopt it — through the sync setter, so the shared
  // selectors and every widget following them show the member the chart
  // really shows instead of the hidden one. Converges in one round trip:
  // the adopted value is visible, so the next response echoes it unchanged.
  // A dimension the dashboard's shared pool already has a value for is left
  // alone: that value is visible by construction and useWidgetContextSync
  // adopts it here in the same render, so pushing the server's pick would
  // only override what every other widget already agreed on.
  const effectiveContext = chartData?.context;
  useEffect(() => {
    if (!effectiveContext) return;
    for (const [dimId, code] of Object.entries(effectiveContext)) {
      if (syncOn && sharedValues?.[dimId] !== undefined) continue;
      if (code && context[dimId] !== undefined && context[dimId] !== code && dims.some(d => d.id === dimId)) {
        setContextValue(dimId, code);
      }
    }
    // Only when a new payload arrives — `context` changes right after (that's
    // the adoption), and re-running then would be a no-op anyway.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [effectiveContext]);
  // Click-to-select: a bar/point/slice pushes its category (a member of the
  // plotted dimension) into the dashboard-wide context, so every synced
  // widget selecting on that dimension follows — click EMEA, see EMEA. This
  // is the user's explicit choice, so it works on any dashboard, even when
  // this chart's OWN selectors do not follow the shared context
  // (sync_context=false) — reported live: "click in region doesn't sync".
  const pushSync = useSyncSetter(true);
  const categories = chartData && "categories" in chartData ? (chartData as CategoryChartData).categories : undefined;
  const plottedDimId = chartConfig?.dimension_id;
  const onCategoryClick: CategoryClick = pushSync && plottedDimId && categories
    ? (i) => { const key = categories[i]?.key; if (key) pushSync(plottedDimId, key); }
    : undefined;
  // Only render selectors this widget owns — another widget on the same
  // dashboard already shows the picker for the rest (values stay synced).
  const selectorDims = dims.filter(d => ownsSelector(d.id));

  if (!chartConfig || !isChartConfigComplete(chartConfig)) {
    return <EmptyState message="Chart configuration is incomplete. Open the dashboard editor and set the dimension and metrics." />;
  }

  const hasData = !!chartData;
  const isEmpty = hasData && (
    (chartData.chart_type === "bar" || chartData.chart_type === "line" || chartData.chart_type === "pie")
      ? (chartData as CategoryChartData).categories.length === 0
      : chartData.chart_type === "scatter"
        ? (chartData as ScatterChartData).points.length === 0
        : (chartData as HistogramChartData).bins.length === 0
  );

  const chartLabel = widget.title || CHART_TYPE_LABELS[chartConfig.chart_type];
  // Developer-chosen selector placement (widget_props.selectors_position).
  const selPos = widget.widget_props?.selectors_position ?? "top";
  const selVertical = selPos === "left" || selPos === "right";

  return (
    <div
      style={{ display: "flex", flexDirection: selPos === "left" ? "row" : selPos === "right" ? "row-reverse" : "column", height: "100%", padding: "8px 12px", gap: selVertical ? 12 : 6 }}
      role="figure"
      aria-label={chartLabel}
    >
      {/* Context selectors — ContextSelectors itself already no-ops when
          there are no non-plotted dims (contextDims.length === 0); gating
          on `context` being non-empty here too was wrong and hid the
          control precisely in the common case that needs it most: no
          `context_defaults` configured, so every non-plotted dim silently
          defaults to whatever `dim.members[0]` happens to be (e.g.
          alphabetically first, not necessarily a member with any data) —
          with no way to change it, since this row never rendered. */}
      {selectorDims.length > 0 && (
        <div style={{ order: selPos === "bottom" ? 2 : 0, flexShrink: 0 }}>
          <ContextSelectors
            dims={selectorDims}
            context={context}
            onChange={setContextValue}
            vertical={selVertical}
          />
        </div>
      )}

      {/* Chart body */}
      <div style={{ flex: 1, minHeight: 0, position: "relative" }}>
        {isPending && !chartData && (
          <ChartSkeleton />
        )}
        {isError && (
          <EmptyState message="Unable to load chart data. Retry." />
        )}
        {!isError && isEmpty && <EmptyState message="No data for the selected context." />}
        {hasData && !isEmpty && !isError && (
          <ChartBody data={chartData} config={chartConfig} currencySymbol={currencySymbol} decimals={widget.widget_props?.decimals ?? undefined} onCategoryClick={onCategoryClick} />
        )}
      </div>

      {/* Accessible data summary */}
      {hasData && (
        <p className="sr-only" aria-live="polite">
          {chartLabel}, {CHART_TYPE_LABELS[chartConfig.chart_type]}.
          Context: {Object.entries(context).map(([k, v]) => `${dims.find(d => d.id === k)?.name ?? k}=${v}`).join(", ")}.
          <Txt>{onCategoryClick && " Click a category to select it in synced widgets."}</Txt>
        </p>
      )}
    </div>
  );
}

