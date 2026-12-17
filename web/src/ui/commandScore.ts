import type React from "react";

/** One destination the command search can open. */
export interface CommandItem {
  /** Unique among the items. */
  id: string;
  label: string;
  /** The heading the item is listed under ("Dashboards", "Developer"). */
  group: string;
  /** Muted text after the label (a folder, a model). */
  hint?: string;
  /** Other words the item is found by (a former name, a tag). */
  keywords?: string;
  icon?: React.ReactNode;
}

/**
 * How well an item matches the typed text: 0 the label starts with it, 1 a
 * word of the label does, 2 the label holds it, 3 only its group, hint or
 * keywords do; null no match. Every typed word must be found somewhere.
 */
export function commandScore(item: CommandItem, query: string): number | null {
  const q = query.trim().toLowerCase();
  if (!q) return 0;
  const label = item.label.toLowerCase();
  const rest = `${item.group} ${item.hint ?? ""} ${item.keywords ?? ""}`.toLowerCase();
  const words = q.split(/\s+/);
  if (!words.every((w) => label.includes(w) || rest.includes(w))) return null;
  if (label.startsWith(q)) return 0;
  if (label.split(/[^\p{L}\p{N}]+/u).some((part) => part.startsWith(words[0]))) return 1;
  if (label.includes(q)) return 2;
  return 3;
}
