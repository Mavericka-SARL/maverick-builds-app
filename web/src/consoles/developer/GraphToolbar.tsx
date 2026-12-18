import { useState } from "react";
import { Crosshair, ZoomIn, ZoomOut, Maximize } from "lucide-react";
import { IconButton, SearchInput } from "../../ui";
import { ZOOM_STEP } from "./graphZoom";

/** Something the toolbar finds: `kind` is shown after the label, `also` is matched with it. */
export type GraphFindItem = { key: string; label: string; kind: string; also?: string };

/** Find, centre, zoom and "only what connects", above the Model Map and the
 *  metric graph (Developer › Model Map), the same on both tabs. */
export function GraphToolbar<T extends GraphFindItem>({ placeholder, items, onFind, zoom, onZoomBy, center, expand }: {
  placeholder: string;
  items: T[];
  onFind: (item: T) => void;
  zoom: number;
  onZoomBy: (factor: number) => void;
  center: { title: string; run: (() => void) | null };
  expand: { label: string; title: string; pressed: boolean; run: () => void };
}) {
  const [search, setSearch] = useState("");
  const q = search.trim().toLowerCase();
  const matches = q ? items.filter(i => i.label.toLowerCase().includes(q) || i.also?.toLowerCase().includes(q)) : [];
  const pick = (item: T) => { onFind(item); setSearch(""); };
  return (
    <div style={{ position: "relative", zIndex: 5, width: "fit-content", display: "flex", gap: 4, alignItems: "center", background: "var(--color-surface)", border: "1px solid var(--color-border)", borderRadius: "var(--radius-button)", padding: 3 }}>
      <div style={{ position: "relative" }}>
        <SearchInput
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          placeholder={placeholder}
          width={170}
          onKeyDown={(e) => {
            if (e.key === "Enter" && matches.length > 0) pick(matches[0]);
            // Escape clears what was typed first; the next one leaves the view.
            if (e.key === "Escape" && search) { e.stopPropagation(); setSearch(""); }
          }}
        />
        {matches.length > 0 && (
          <div style={{ position: "absolute", top: "100%", left: 0, marginTop: 4, minWidth: 220, maxHeight: 240, overflowY: "auto", background: "var(--color-surface)", border: "1px solid var(--color-border)", borderRadius: "var(--radius-button)", boxShadow: "var(--shadow-popover)", zIndex: 6 }}>
            {matches.slice(0, 50).map(m => (
              <button
                key={m.key}
                type="button"
                style={{ display: "block", width: "100%", textAlign: "left", padding: "6px 10px", border: "none", background: "transparent", cursor: "pointer", fontSize: 12, fontFamily: "inherit" }}
                onClick={() => pick(m)}
              >
                {m.label} <span className="mvx-admin-muted">({m.kind})</span>
              </button>
            ))}
          </div>
        )}
      </div>
      <IconButton aria-label="Zoom to selection" title={center.title} disabled={!center.run} onClick={() => center.run?.()}>
        <Crosshair size={15} />
      </IconButton>
      <IconButton aria-label="Zoom out" title="Zoom out" onClick={() => onZoomBy(1 / ZOOM_STEP)}><ZoomOut size={15} /></IconButton>
      <span style={{ alignSelf: "center", fontSize: 11, minWidth: 38, textAlign: "center", color: "var(--color-text-muted)", fontVariantNumeric: "tabular-nums" }}>
        {Math.round(zoom * 100)}%
      </span>
      <IconButton aria-label="Zoom in" title="Zoom in" onClick={() => onZoomBy(ZOOM_STEP)}><ZoomIn size={15} /></IconButton>
      <IconButton aria-label={expand.label} title={expand.title} aria-pressed={expand.pressed || undefined} onClick={expand.run}>
        <Maximize size={15} />
      </IconButton>
    </div>
  );
}
