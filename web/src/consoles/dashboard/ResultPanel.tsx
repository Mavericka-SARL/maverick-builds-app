import { useEffect, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { Maximize2, X as XIcon } from "lucide-react";
import { Button, SearchInput, Txt } from "../../ui";

const sidebarEdge = () => document.querySelector(".mvx-app-shell__sidebar")?.getBoundingClientRect().right ?? 0;

/** One view inside a Forecast or Optimisation widget (a chart, a map, a
 *  table), ready for many members (owner, 2027-01-01: "must be ready for
 *  large number of members, so need search and scroll, and full screen"):
 *  its title, a search when it has rows, its own tools, a Full screen
 *  button, and a body that scrolls under a header that stays in view.
 *  children is drawn with full true in the full screen, false in the widget
 *  (and not at all in the widget while the full screen shows it). Escape
 *  closes this full screen only, not a whole widget's around it. */
export function ResultPanel({ title, count, search, onSearch, searchLabel, tools, note, height = 420, children }: {
  title: ReactNode;
  /** Beside the title: how many rows it shows, of how many. */
  count?: ReactNode;
  search?: string;
  onSearch?: (text: string) => void;
  searchLabel?: string;
  tools?: ReactNode;
  note?: ReactNode;
  /** The body's height at most in the widget, in pixels; 0: as tall as it is. */
  height?: number;
  children: (full: boolean) => ReactNode;
}) {
  const [full, setFull] = useState<{ left: number } | null>(null);
  const close = useRef<HTMLButtonElement>(null);
  const opener = useRef<HTMLSpanElement>(null);
  const isFull = full !== null;
  useEffect(() => {
    if (!isFull) return;
    const back = opener.current?.querySelector("button");
    close.current?.focus();
    // Caught first, at the window's capture: a dashboard's own full screen
    // around this widget stays open.
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.stopPropagation();
      setFull(null);
    };
    const onResize = () => setFull({ left: sidebarEdge() });
    window.addEventListener("keydown", onKey, true);
    window.addEventListener("resize", onResize);
    return () => {
      window.removeEventListener("keydown", onKey, true);
      window.removeEventListener("resize", onResize);
      back?.focus();
    };
  }, [isFull]);
  const label = typeof title === "string" ? title : undefined;
  const searchBox = onSearch && (
    <SearchInput aria-label={searchLabel ?? (label ? `Search ${label.toLowerCase()}` : "Search")} placeholder={searchLabel ?? "Search"}
      value={search ?? ""} onChange={e => onSearch(e.target.value)} style={{ width: 220 }} />
  );
  const head = (
    <>
      <strong style={{ fontSize: 13 }}>{title}</strong>
      {count != null && <span className="mvx-result__count">{count}</span>}
      <span className="mvx-result__tools">{searchBox}{tools}</span>
    </>
  );
  return (
    <section className="mvx-result">
      <div className="mvx-result__head">
        {head}
        <span ref={opener}>
          <Button size="sm" variant="ghost" icon={<Maximize2 size={13} />} aria-label={label ? `Full screen: ${label}` : "Full screen"}
            onClick={() => setFull({ left: sidebarEdge() })}>Full screen</Button>
        </span>
      </div>
      {isFull ? (
        <span className="mvx-result__note">Shown in full screen.</span>
      ) : (
        <div className="mvx-result__body" style={height ? { maxHeight: height } : undefined}>{children(false)}</div>
      )}
      <Txt>{note && !isFull && <span className="mvx-result__note">{note}</span>}</Txt>
      {full && createPortal(
        <div className="mvx-dash-full" style={{ left: full.left }} role="dialog" aria-modal aria-label={label ?? "Full screen"}>
          <div className="mvx-dash-full__head">
            {head}
            <button ref={close} type="button" className="mvx-dash-full__close" aria-label="Close full screen" title="Close (Esc)" onClick={() => setFull(null)}>
              <XIcon size={16} />
            </button>
          </div>
          <div className="mvx-dash-full__body mvx-result__body">
            {children(true)}
            {note && <span className="mvx-result__note" style={{ display: "block", marginTop: 6 }}>{note}</span>}
          </div>
        </div>,
        document.body,
      )}
    </section>
  );
}

/** "Show 100 more" under a paged list, while more are left. */
export function MoreRows({ shown, total, onMore, page = 100 }: { shown: number; total: number; onMore: () => void; page?: number }) {
  if (total <= shown) return null;
  return (
    <div style={{ display: "flex", gap: 8, alignItems: "center", fontSize: 12, marginTop: 6 }}>
      <span className="mvx-result__count">{shown.toLocaleString()} of {total.toLocaleString()} shown</span>
      <Button size="sm" variant="ghost" onClick={onMore}>Show {Math.min(page, total - shown).toLocaleString()} more</Button>
    </div>
  );
}
