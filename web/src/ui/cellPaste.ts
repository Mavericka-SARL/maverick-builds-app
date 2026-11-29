import { useCallback, useRef, useState } from "react";
import type React from "react";
import { rangeIds } from "./rangeTicks";

/** The modifier keys of a click. */
export type ClickKeys = { shiftKey?: boolean; metaKey?: boolean; ctrlKey?: boolean };

/**
 * One item's value pasted onto any items chosen, as in a spreadsheet (owner,
 * 2026-11-29: "simple paste one cell to any chosen cells — a selected area or
 * clicked"). A plain click on an item makes it the one to copy (and changes it
 * as before: a box ticks); a shift-click chooses the range from it to the
 * item clicked, a Ctrl/⌘-click adds or drops one item, neither changing them;
 * Ctrl/⌘+C copies the value of the item clicked last, Ctrl/⌘+V gives that
 * value to every chosen item. Escape clears the choice. `ordered` is the
 * items as shown, which a range follows.
 */
export function useCellPaste<V>(ordered: readonly string[], valueOf: (id: string) => V, paste: (ids: string[], value: V) => void) {
  const [chosen, setChosen] = useState<ReadonlySet<string>>(() => new Set());
  const [copied, setCopied] = useState<{ value: V; from: string } | null>(null);
  const anchor = useRef<string | null>(null);
  // The element around the items (ref, with tabIndex -1 and onKeyDown): a
  // click that re-draws its item elsewhere (ticked into another section)
  // leaves the focus on the page, where the keys never reach the list — it
  // comes back here then.
  const scopeEl = useRef<HTMLDivElement | null>(null);
  const scope = useCallback((el: HTMLDivElement | null) => { scopeEl.current = el; }, []);
  const keepFocus = () => requestAnimationFrame(() => {
    const el = scopeEl.current;
    if (el && !el.contains(document.activeElement)) el.focus({ preventScroll: true });
  });

  /** A click on id. True when it only chose (shift, Ctrl/⌘): the caller then leaves the item as it is. */
  function click(id: string, e: ClickKeys): boolean {
    keepFocus();
    if (e.shiftKey && anchor.current) {
      setChosen(new Set(rangeIds(ordered, anchor.current, id, true)));
      return true;
    }
    if (e.metaKey || e.ctrlKey) {
      setChosen(prev => {
        const next = new Set(prev);
        if (next.has(id)) next.delete(id); else next.add(id);
        return next;
      });
      anchor.current = id;
      return true;
    }
    anchor.current = id;
    setChosen(new Set([id]));
    return false;
  }

  /** The keys, on the element holding the items (or any element around them). */
  function onKeyDown(e: React.KeyboardEvent) {
    if (e.key === "Escape") {
      setChosen(new Set());
      return;
    }
    if (!(e.metaKey || e.ctrlKey)) return;
    const k = e.key.toLowerCase();
    if (k === "c" && anchor.current) {
      setCopied({ value: valueOf(anchor.current), from: anchor.current });
      e.preventDefault();
    } else if (k === "v" && copied && chosen.size > 0) {
      paste([...chosen], copied.value);
      e.preventDefault();
    }
  }

  return { chosen, copied, click, onKeyDown, scope, isChosen: (id: string) => chosen.has(id) };
}

/** The reader's own keys for the hint under a list: ⌘ on a Mac, Ctrl elsewhere. */
export const PASTE_KEYS = (() => {
  const nav = typeof navigator === "undefined" ? undefined : navigator as Navigator & { userAgentData?: { platform?: string } };
  const platform = nav?.userAgentData?.platform || nav?.platform || nav?.userAgent || "";
  const mac = /mac|iphone|ipad/i.test(platform);
  return { copy: mac ? "⌘C" : "Ctrl+C", paste: mac ? "⌘V" : "Ctrl+V", add: mac ? "⌘-click" : "Ctrl-click" };
})();

/** The hint under a list that pastes. */
export function pasteHint(what: string): string {
  return `Click one ${what}, ${PASTE_KEYS.copy}; choose others (Shift-click a range, ${PASTE_KEYS.add} one by one), ${PASTE_KEYS.paste}.`;
}
