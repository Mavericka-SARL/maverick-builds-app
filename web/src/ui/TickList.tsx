import type React from "react";
import { Checkbox } from "./FormControls";
import { pasteHint, useCellPaste } from "./cellPaste";

export interface TickItem {
  id: string;
  label: React.ReactNode;
  disabled?: boolean;
  /** Steps of indentation (a member under its parent). */
  indent?: number;
  /** A tooltip. */
  title?: string;
  /** Controls after the box on its line (move up and down). */
  after?: React.ReactNode;
}

/**
 * A list of ticks where one box's tick is copied and pasted onto any boxes
 * chosen, as in a spreadsheet (owner, 2026-11-29): a click ticks a box as
 * always and makes it the one to copy; Shift-click chooses a range, ⌘/Ctrl-
 * click one more, neither changing them; ⌘/Ctrl+C, ⌘/Ctrl+V. `set` applies
 * one state to several ids at once. The hint under the list says so when it
 * holds more than a few items.
 */
export function TickList({ items, isTicked, set, style, hint = items.length > 4, ariaLabel }: {
  items: TickItem[];
  isTicked: (id: string) => boolean;
  set: (ids: string[], on: boolean) => void;
  style?: React.CSSProperties;
  hint?: boolean;
  ariaLabel?: string;
}) {
  const enabled = items.filter(i => !i.disabled);
  const { scope: pasteRef, ...cells } = useCellPaste(enabled.map(i => i.id), isTicked, (ids, on) => set(ids, on));
  return (
    <div role="group" aria-label={ariaLabel} ref={pasteRef} tabIndex={-1} onKeyDown={cells.onKeyDown} style={{ outline: "none" }}>
      <div style={{ display: "flex", flexDirection: "column", gap: 2, ...style }}>
        {items.map(item => {
          const chosen = cells.isChosen(item.id) && cells.chosen.size > 1;
          return (
            <div key={item.id} data-chosen={chosen || undefined} title={item.title}
              style={{ display: "flex", alignItems: "center", gap: 4, paddingLeft: (item.indent ?? 0) * 14, borderRadius: 4, background: chosen ? "var(--color-selected-bg)" : undefined }}>
              <div style={{ flex: 1, minWidth: 0 }}>
                <Checkbox label={item.label} checked={isTicked(item.id)} disabled={item.disabled}
                  onClick={e => {
                    if (item.disabled) return;
                    if (cells.click(item.id, e)) { e.preventDefault(); return; }
                    set([item.id], !isTicked(item.id));
                  }}
                  onChange={() => {}} />
              </div>
              {item.after}
            </div>
          );
        })}
      </div>
      {hint && <p style={{ fontSize: 11, color: "var(--color-text-quiet)", margin: "4px 0 0" }}>{pasteHint("box")}</p>}
    </div>
  );
}
