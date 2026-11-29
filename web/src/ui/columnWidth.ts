import { useState } from "react";

/**
 * A column's width, dragged on its right edge and remembered in this browser,
 * as the console's sidebar is (AppShell): `null` is the column's default. Used
 * with ColumnResizeHandle beside the column (owner, 2026-11-29: the AI
 * developer's Sessions column "should also be adjustable").
 */
export function useColumnWidth(storageKey: string, defaultWidth: number, min: number, max: number) {
  const clamp = (w: number) => Math.round(Math.min(max, Math.max(min, w)));
  const [stored, setStored] = useState<number | null>(() => {
    try {
      const v = Number(localStorage.getItem(storageKey));
      return v > 0 ? clamp(v) : null;
    } catch {
      return null;
    }
  });
  const save = (next: number | null) => {
    setStored(next);
    try {
      if (next === null) localStorage.removeItem(storageKey);
      else localStorage.setItem(storageKey, String(next));
    } catch {
      // The width still applies; it just isn't remembered.
    }
  };
  return { width: stored ?? defaultWidth, save, clamp, min, max, defaultWidth };
}
