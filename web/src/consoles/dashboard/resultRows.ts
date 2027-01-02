import { useState } from "react";

/** The rows whose text holds every word of search, case aside. */
export function matching<T>(rows: T[], search: string, text: (row: T) => string): T[] {
  const words = search.toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return rows;
  return rows.filter(r => { const t = text(r).toLowerCase(); return words.every(w => t.includes(w)); });
}

/** How many rows are drawn: a page, then a page more at a time, back to one
 *  page when what is shown changes. */
export function usePaged(key: string, page = 100): [number, () => void] {
  const [state, setState] = useState({ key, n: page });
  const n = state.key === key ? state.n : page;
  return [n, () => setState({ key, n: n + page })];
}
