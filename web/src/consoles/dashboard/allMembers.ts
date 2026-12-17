/** A chart context member naming all of a dimension's members: their total
 *  (query.AllMembers on the server). Selectors no longer offer it (owner,
 *  2026-12-17: "All Manager" is not one of the dimension's members, nor its
 *  total); a total across a flat dimension is a member the developer adds
 *  in Dimensions, the members under it. */
export const ALL_MEMBERS = "*";

/**
 * A chart's saved context without "all members": a chart saved on it before
 * 2026-12-17 opens on the dimension's first member, as its selector shows.
 */
export function withoutAllMembers(context: Record<string, string> | undefined): Record<string, string> {
  if (!context) return {};
  return Object.fromEntries(Object.entries(context).filter(([, code]) => code !== ALL_MEMBERS));
}
