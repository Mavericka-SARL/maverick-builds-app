// A finding to open once its dashboard shows it: a notification names it,
// the console opens its dashboard, and the dashboard's Insights widget opens
// the finding and brings it into view (owner's demo, 2027-01-01: the
// notification "opens the finding", not only its dashboard).
export const FOCUS_INSIGHT_EVENT = "mvx:focus-insight";

// Kept for a while rather than taken once: opening a dashboard makes its
// widgets more than once, and the one that stays must still find it.
const KEPT_MS = 15_000;
let pending: { id: string; until: number } | null = null;

/** The finding the next Insights widget to show it should open. */
export function focusInsightLater(id: string) {
  pending = { id, until: Date.now() + KEPT_MS };
  window.dispatchEvent(new CustomEvent(FOCUS_INSIGHT_EVENT, { detail: id }));
}

/** The finding asked for, if any, within its while. */
export function peekInsightFocus(): string | null {
  return pending && pending.until > Date.now() ? pending.id : null;
}
