import type { CSSProperties } from "react";
import type { BoardSettings } from "../../api/client";

/**
 * A board's look as its developer set it (BoardSettings.card_color,
 * column_background, column_width): styles for its columns, their heads and
 * its cards. Unset, each is the theme's. On a colour the developer chose, the
 * text takes a colour readable on it, in either theme.
 */

const cache = new Map<string, [number, number, number, number] | null>();

/** The colour as red, green, blue (0–255) and alpha (0–1), or null. */
function rgba(color: string): [number, number, number, number] | null {
  if (cache.has(color)) return cache.get(color)!;
  let out: [number, number, number, number] | null = null;
  try {
    const ctx = document.createElement("canvas").getContext("2d");
    if (ctx) {
      // An invalid colour leaves fillStyle as it was: set a marker first.
      ctx.fillStyle = "rgba(1, 2, 3, 0.5)";
      const marker = String(ctx.fillStyle);
      ctx.fillStyle = color;
      const v = String(ctx.fillStyle);
      if (v !== marker) {
        const hex = /^#([0-9a-f]{2})([0-9a-f]{2})([0-9a-f]{2})$/i.exec(v);
        const fn = /^rgba?\(([\d.]+),\s*([\d.]+),\s*([\d.]+)(?:,\s*([\d.]+))?\)$/i.exec(v);
        if (hex) out = [parseInt(hex[1], 16), parseInt(hex[2], 16), parseInt(hex[3], 16), 1];
        else if (fn) out = [Number(fn[1]), Number(fn[2]), Number(fn[3]), fn[4] === undefined ? 1 : Number(fn[4])];
      }
    }
  } catch { /* no canvas: the theme's text */ }
  cache.set(color, out);
  return out;
}

/** Text colours readable on bg; none for a colour mostly see-through. */
export function readableText(bg?: string): CSSProperties {
  if (!bg) return {};
  const c = rgba(bg);
  if (!c || c[3] < 0.5) return {};
  const lin = (v: number) => { const s = v / 255; return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4; };
  const lum = 0.2126 * lin(c[0]) + 0.7152 * lin(c[1]) + 0.0722 * lin(c[2]);
  const dark = lum < 0.4;
  // The on-light / on-dark text tokens hold in both themes (design-system.css).
  const on = dark ? "dark" : "light";
  return {
    "--color-text": `var(--color-on-${on}-text)`,
    "--color-text-strong": `var(--color-on-${on}-strong)`,
    "--color-text-muted": `var(--color-on-${on}-muted)`,
    "--color-text-quiet": `var(--color-on-${on}-muted)`,
    color: "var(--color-text)",
  } as CSSProperties;
}

/** A column: its background and width. */
export function columnStyle(b: BoardSettings | undefined): CSSProperties {
  const s: CSSProperties = {};
  if (b?.column_background) s.background = b.column_background;
  if (b?.column_width) {
    s.flex = `0 0 ${b.column_width}px`;
    s.minWidth = b.column_width;
    s.maxWidth = b.column_width;
  }
  return s;
}

/** A card: its background, and text readable on it. */
export function cardStyle(b: BoardSettings | undefined): CSSProperties {
  return b?.card_color ? { background: b.card_color, ...readableText(b.card_color) } : {};
}
