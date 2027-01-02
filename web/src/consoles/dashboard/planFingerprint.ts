import type { WidgetPlanValues } from "../../api/client";

// A short fingerprint of a plan's values: the widgets key their save preview
// on it, so the preview is asked again when the plan's values change, not on
// every look at the plan (every 5 s it ran a dry-run write of every cell, and
// the chart was drawn again for nothing; UAT FCT-08, 2026-12-30).
export function planFingerprint(plan: WidgetPlanValues | undefined): string {
  if (!plan) return "";
  let h = 5381;
  for (const v of plan.values) {
    const s = `${Object.values(v.key).join("|")}@${v.period}=${v.value ?? ""};`;
    for (let i = 0; i < s.length; i++) h = ((h << 5) + h + s.charCodeAt(i)) | 0;
  }
  return `${plan.values.length}:${(h >>> 0).toString(36)}`;
}
