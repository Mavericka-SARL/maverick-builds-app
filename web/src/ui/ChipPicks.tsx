import type React from "react";
import { FilterChip } from "./Toolbar";
import { pasteHint, useCellPaste } from "./cellPaste";

/**
 * Chips that are on or off (members, metrics to take), with one chip's state
 * copied and pasted onto any chips chosen, as in a spreadsheet (owner,
 * 2026-11-29): a click turns a chip on or off and makes it the one to copy;
 * Shift-click chooses a range, ⌘/Ctrl-click one more, neither changing them;
 * ⌘/Ctrl+C, ⌘/Ctrl+V.
 */
export function ChipPicks({ items, isOn, set, ariaLabel, style }: {
  items: { id: string; label: React.ReactNode }[];
  isOn: (id: string) => boolean;
  set: (ids: string[], on: boolean) => void;
  ariaLabel: string;
  style?: React.CSSProperties;
}) {
  const { scope: pasteRef, ...cells } = useCellPaste(items.map(i => i.id), isOn, set);
  return (
    <div ref={pasteRef} tabIndex={-1} onKeyDown={cells.onKeyDown} style={{ outline: "none" }}>
      <div role="group" aria-label={ariaLabel} style={{ display: "flex", flexWrap: "wrap", gap: 4, ...style }}>
        {items.map(item => {
          const chosen = cells.isChosen(item.id) && cells.chosen.size > 1;
          return (
            <FilterChip key={item.id} active={isOn(item.id)} aria-pressed={isOn(item.id)} data-chosen={chosen || undefined}
              style={chosen ? { outline: "2px solid var(--color-selected)", outlineOffset: 1 } : undefined}
              onClick={e => {
                if (cells.click(item.id, e)) return;
                set([item.id], !isOn(item.id));
              }}>{item.label}</FilterChip>
          );
        })}
      </div>
      {items.length > 4 && <p style={{ fontSize: 11, color: "var(--color-text-quiet)", margin: "4px 0 0" }}>{pasteHint("chip")}</p>}
    </div>
  );
}
