import { Maximize2, Minus, Plus } from "lucide-react";
import type { useCanvasZoom } from "./canvasZoom";

/** Zoom out, the zoom (a click: back to 100%), zoom in, fit to width — over a diagram's top right corner. */
export function ZoomControls({ z }: { z: ReturnType<typeof useCanvasZoom> }) {
  const btn: React.CSSProperties = { display: "inline-flex", alignItems: "center", justifyContent: "center", minWidth: 28, height: 28,
    border: "none", background: "transparent", color: "var(--color-text-strong)", cursor: "pointer", fontSize: 12, padding: "0 6px" };
  return (
    // A layer of no height that stays at the top while the diagram scrolls, so it takes no room from it.
    <div style={{ position: "sticky", top: 0, left: 0, height: 0, zIndex: 3 }}>
    <div role="toolbar" aria-label="Zoom" style={{ position: "absolute", top: 8, right: 8, display: "inline-flex",
      alignItems: "center", background: "var(--color-surface)", border: "1px solid var(--color-border)", borderRadius: 6, boxShadow: "var(--shadow-sm, 0 1px 2px rgba(0,0,0,.06))" }}>
      <button type="button" style={btn} aria-label="Zoom out" title="Zoom out (⌘/Ctrl + scroll)" disabled={z.zoom <= z.min} onClick={z.zoomOut}><Minus size={14} /></button>
      <button type="button" style={{ ...btn, minWidth: 48 }} aria-label="Reset zoom to 100%" title="Back to 100%" onClick={() => z.setZoom(1)}>{Math.round(z.zoom * 100)}%</button>
      <button type="button" style={btn} aria-label="Zoom in" title="Zoom in (⌘/Ctrl + scroll)" disabled={z.zoom >= z.max} onClick={z.zoomIn}><Plus size={14} /></button>
      <button type="button" style={{ ...btn, borderLeft: "1px solid var(--color-border)" }} aria-label="Fit to width" title="Fit to width" onClick={z.fit}><Maximize2 size={13} /></button>
    </div>
    </div>
  );
}
