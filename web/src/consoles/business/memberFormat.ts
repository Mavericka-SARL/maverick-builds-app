import type { DimMember, Metric } from "../../api/client";

type FormattedDim = { id: string; format_property?: string; members: DimMember[] };

/**
 * The number format a reading pinned to scope (dimension id → member code)
 * is shown in, as the grid shows its cells (format_property, migration 190):
 * a calculated member's own format first (a Variance % is a percentage on
 * every line), then the first other pinned member that carries one; "" when
 * none does — the metric's own format then.
 */
export function memberFormatAt(dims: FormattedDim[], scope: Record<string, string> | undefined): Metric["format"] | "" {
  if (!scope) return "";
  const found: { calc: boolean; format: Metric["format"] }[] = [];
  for (const d of dims) {
    const code = scope[d.id];
    if (!code || !d.format_property) continue;
    const mm = d.members.find(x => x.code === code);
    if (!mm) continue;
    const prop = d.format_property.toLowerCase();
    const props = mm.properties ?? {};
    const k = Object.keys(props).find(x => x.toLowerCase() === prop);
    const v = k ? String(props[k]).trim().toLowerCase() : "";
    if (v === "percentage" || v === "number" || v === "currency") found.push({ calc: !!mm.formula, format: v });
  }
  return (found.find(f => f.calc) ?? found[0])?.format ?? "";
}
