import type { ChartContextMember } from "../../api/client";

/** A chart context member naming all of a dimension's members: their total
 *  (query.AllMembers on the server, O243). */
export const ALL_MEMBERS = "*";

/**
 * A chart context dimension's members as its selectors offer them: a flat
 * dimension (no member under another), which has no total member to pick,
 * gets "All <dimension>" first, so a chart can show every member's total
 * rather than one member's (O243). A hierarchy keeps its own total members.
 */
export function withAllMembers(dimLabel: string, members: ChartContextMember[]): ChartContextMember[] {
  if (members.length < 2 || members.some((m) => m.parent_code)) return members;
  return [{ code: ALL_MEMBERS, label: `All ${dimLabel}` }, ...members];
}
