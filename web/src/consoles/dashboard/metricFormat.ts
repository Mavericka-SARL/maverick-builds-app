import type { ValueFormat } from "../../api/client";
import { amountDecimals } from "../shownDecimals";

// How a metric's values are written (its format, decimals, currency symbol,
// and a percentage held as a fraction), served with a widget's setup: the
// Forecast and Optimisation widgets write values as grids and KPI tiles do
// (PlanningGrid's fmtMetric), not as plain numbers (owner, 2026-12-30).
/** v as the metric of f writes it; with no format, a plain number (whole from 1,000). */
export function formatValue(v: number | null | undefined, f?: ValueFormat | null): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "—";
  if (!f?.format) {
    // No metric to go by (a count, a gap): up to 2 decimals, whole from 1,000.
    return v.toLocaleString("en-US", { maximumFractionDigits: amountDecimals(v, 2) });
  }
  let n = v;
  if (f.format === "percentage" && f.percent_fraction) n = n * 100;
  const d = f.format_decimals ?? 0;
  // Float noise below the shown precision is 0, not "-$0.00".
  if (Math.abs(n) < 0.5 * Math.pow(10, -d)) n = 0;
  switch (f.format) {
    case "percentage":
      return `${n.toLocaleString("en-US", { minimumFractionDigits: d, maximumFractionDigits: d })}%`;
    case "currency": {
      const cd = amountDecimals(n, d);
      return `${n < 0 ? "-" : ""}${f.format_currency || "$"}${Math.abs(n).toLocaleString("en-US", { minimumFractionDigits: cd, maximumFractionDigits: cd })}`;
    }
    default: {
      const nd = amountDecimals(n, d);
      return n.toLocaleString("en-US", { minimumFractionDigits: nd, maximumFractionDigits: nd });
    }
  }
}

/** A change (+/-) in f's format: "+$1,200", "-3.5%". */
export function formatChange(v: number | null | undefined, f?: ValueFormat | null): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "—";
  const s = formatValue(v, f);
  return v > 0 ? `+${s}` : s;
}
