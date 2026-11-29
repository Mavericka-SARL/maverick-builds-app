import { useState } from "react";
import type React from "react";
import type { useColumnWidth } from "./columnWidth";

const KEYBOARD_STEP = 16;

/**
 * The drag handle on a column's right edge: place it right after the column,
 * in the same row. While dragging, the width goes straight onto the column's
 * style (nothing re-renders on each move) and is saved on release; ← and →
 * step it, Home and End go to the narrowest and widest, a double-click back to
 * the default.
 */
export function ColumnResizeHandle({ label, column, size, columnAfter }: {
  label: string;
  column: React.RefObject<HTMLElement | null>;
  size: ReturnType<typeof useColumnWidth>;
  /** The column is after the handle (a panel on the right): dragging left widens it, and ← steps it wider. */
  columnAfter?: boolean;
}) {
  const sign = columnAfter ? -1 : 1;
  const [dragging, setDragging] = useState(false);
  const start = (event: React.PointerEvent<HTMLDivElement>) => {
    const el = column.current;
    if (event.button !== 0 || !el) return;
    event.preventDefault();
    const handle = event.currentTarget;
    handle.setPointerCapture(event.pointerId);
    const startX = event.clientX;
    const startWidth = el.getBoundingClientRect().width;
    let current = startWidth;
    setDragging(true);
    const move = (e: PointerEvent) => {
      current = size.clamp(startWidth + sign * (e.clientX - startX));
      el.style.width = `${current}px`;
    };
    const end = () => {
      handle.removeEventListener("pointermove", move);
      handle.removeEventListener("pointerup", end);
      handle.removeEventListener("pointercancel", end);
      setDragging(false);
      if (current !== startWidth) size.save(current);
    };
    handle.addEventListener("pointermove", move);
    handle.addEventListener("pointerup", end);
    handle.addEventListener("pointercancel", end);
  };
  const byKey = (event: React.KeyboardEvent<HTMLDivElement>) => {
    const next =
      event.key === "ArrowLeft" ? size.width - sign * KEYBOARD_STEP
      : event.key === "ArrowRight" ? size.width + sign * KEYBOARD_STEP
      : event.key === "Home" ? size.min
      : event.key === "End" ? size.max
      : null;
    if (next === null) return;
    event.preventDefault();
    size.save(size.clamp(next));
  };
  return (
    <div style={{ position: "relative", width: 0, flexShrink: 0 }}>
      <div
        className="mvx-col-resize"
        data-dragging={dragging || undefined}
        role="separator"
        aria-orientation="vertical"
        aria-label={label}
        aria-valuemin={size.min}
        aria-valuemax={size.max}
        aria-valuenow={size.width}
        tabIndex={0}
        title="Drag to resize · double-click to reset"
        onPointerDown={start}
        onKeyDown={byKey}
        onDoubleClick={() => size.save(null)}
      />
    </div>
  );
}
