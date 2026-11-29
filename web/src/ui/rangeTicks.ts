/** The ids a tick on `id` reaches: with shift held after an earlier tick in
    the same list, every id from that one to this one; otherwise this one. */
export function rangeIds(ordered: readonly string[], anchor: string | null | undefined, id: string, shift: boolean): string[] {
  const from = anchor ? ordered.indexOf(anchor) : -1;
  const to = ordered.indexOf(id);
  if (!shift || from < 0 || to < 0) return [id];
  return ordered.slice(Math.min(from, to), Math.max(from, to) + 1) as string[];
}

/** A group heading's tick for the ids under it: all, some (half-ticked) or none. */
export function groupTick(ids: readonly string[], isTicked: (id: string) => boolean): { checked: boolean; indeterminate: boolean } {
  const n = ids.filter(isTicked).length;
  return { checked: ids.length > 0 && n === ids.length, indeterminate: n > 0 && n < ids.length };
}
