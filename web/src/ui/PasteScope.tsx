import type React from "react";
import { pasteHint, useCellPaste } from "./cellPaste";

/**
 * useCellPaste for a list drawn where a hook cannot be called (inside a loop
 * or an inline function): the copy and paste keys work within it, and the
 * render function gets what each item's click needs. `hint` names the items
 * in the line under the list ("box", "row").
 */
export function PasteScope<V>({ ids, valueOf, paste, hint, children }: {
  ids: readonly string[];
  valueOf: (id: string) => V;
  paste: (ids: string[], value: V) => void;
  hint?: string;
  children: (cells: Omit<ReturnType<typeof useCellPaste<V>>, "scope">) => React.ReactNode;
}) {
  const { scope: pasteRef, ...cells } = useCellPaste(ids, valueOf, paste);
  return (
    <div ref={pasteRef} tabIndex={-1} onKeyDown={cells.onKeyDown} style={{ outline: "none" }}>
      {children(cells)}
      {hint && ids.length > 4 && <p style={{ fontSize: 11, color: "var(--color-text-quiet)", margin: "4px 0 0" }}>{pasteHint(hint)}</p>}
    </div>
  );
}
