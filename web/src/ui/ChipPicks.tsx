import type React from "react";
import { useEffect, useRef, useState } from "react";
import { FilterChip } from "./Toolbar";
import { SearchInput } from "./SearchInput";
import { pasteHint, useCellPaste } from "./cellPaste";
import { Txt } from "./Txt";

/**
 * Chips that are on or off (members, metrics to take), with one chip's state
 * copied and pasted onto any chips chosen, as in a spreadsheet (owner,
 * 2026-11-29): a click turns a chip on or off and makes it the one to copy;
 * Shift-click chooses a range, ⌘/Ctrl-click one more, neither changing them;
 * ⌘/Ctrl+C, ⌘/Ctrl+V. With searchable and more than eight chips, a search box
 * narrows the chips shown (the chosen ones always show). With searchable and
 * more than LONG_LIST items (a model's hundred metrics), the chips are only
 * the chosen ones, and the search opens a list to tick the others in: a
 * wall of a hundred chips was 3,200 px tall (owner, 2026-12-29).
 */
export function ChipPicks({ items, isOn, set, ariaLabel, style, searchable }: {
  items: { id: string; label: React.ReactNode; text?: string }[];
  isOn: (id: string) => boolean;
  set: (ids: string[], on: boolean) => void;
  ariaLabel: string;
  style?: React.CSSProperties;
  /** A search box over the chips, when there are more than eight. */
  searchable?: boolean;
}) {
  const [query, setQuery] = useState("");
  if (searchable && items.length > LONG_LIST) {
    return <LongPicks items={items} isOn={isOn} set={set} ariaLabel={ariaLabel} />;
  }
  return <ShortPicks items={items} isOn={isOn} set={set} ariaLabel={ariaLabel} style={style} searchable={searchable} query={query} setQuery={setQuery} />;
}

/** More items than this, in a searchable picker: the long-list form. */
const LONG_LIST = 20;

function textOf(i: { id: string; label: React.ReactNode; text?: string }) {
  return `${i.text ?? (typeof i.label === "string" ? i.label : "")} ${i.id}`.toLowerCase();
}

function ShortPicks({ items, isOn, set, ariaLabel, style, searchable, query, setQuery }: {
  items: { id: string; label: React.ReactNode; text?: string }[];
  isOn: (id: string) => boolean;
  set: (ids: string[], on: boolean) => void;
  ariaLabel: string;
  style?: React.CSSProperties;
  searchable?: boolean;
  query: string;
  setQuery: (q: string) => void;
}) {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  const shown = !searchable || words.length === 0 ? items : items.filter(i => {
    if (isOn(i.id)) return true;
    const hay = textOf(i);
    return words.every(w => hay.includes(w));
  });
  const { scope: pasteRef, ...cells } = useCellPaste(shown.map(i => i.id), isOn, set);
  return (
    <div ref={pasteRef} tabIndex={-1} onKeyDown={cells.onKeyDown} style={{ outline: "none" }}>
      {searchable && items.length > 8 && (
        <SearchInput placeholder={`Search ${items.length.toLocaleString()}…`} value={query} aria-label={`Search ${ariaLabel}`}
          onChange={e => setQuery(e.target.value)} style={{ marginBottom: 6, maxWidth: 360 }} />
      )}
      <div role="group" aria-label={ariaLabel} style={{ display: "flex", flexWrap: "wrap", gap: 4, ...style }}>
        {shown.map(item => {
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

/**
 * The long-list form: the chosen items as chips (× takes one off), how many
 * of how many are chosen, and a search box that opens a list of the matches
 * with tick boxes; Enter ticks the first match, Escape closes the list.
 */
function LongPicks({ items, isOn, set, ariaLabel }: {
  items: { id: string; label: React.ReactNode; text?: string }[];
  isOn: (id: string) => boolean;
  set: (ids: string[], on: boolean) => void;
  ariaLabel: string;
}) {
  const [query, setQuery] = useState("");
  const [open, setOpen] = useState(false);
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => { if (box.current && !box.current.contains(e.target as Node)) setOpen(false); };
    document.addEventListener("mousedown", close);
    return () => document.removeEventListener("mousedown", close);
  }, [open]);
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  const matches = words.length ? items.filter(i => words.every(w => textOf(i).includes(w))) : items;
  const chosen = items.filter(i => isOn(i.id));
  const LIMIT = 200;
  const listed = matches.slice(0, LIMIT);
  const allOn = listed.length > 0 && listed.every(i => isOn(i.id));
  return (
    <div ref={box} style={{ display: "flex", flexDirection: "column", gap: 6, position: "relative" }}
      onKeyDown={e => {
        // Escape closes this list only, from anywhere in it, not the panel
        // it sits in (the designer's property panel closed with it), and
        // keeps the search: a search field clears itself on Escape, and
        // that change opened the list again (UAT DES-04, 2026-12-30).
        if (e.key === "Escape" && open) { e.preventDefault(); e.stopPropagation(); setOpen(false); }
      }}>
      <div role="group" aria-label={`${ariaLabel}: chosen`} style={{ display: "flex", flexWrap: "wrap", gap: 4, alignItems: "center" }}>
        {chosen.map(i => (
          <FilterChip key={i.id} active aria-label={`Remove ${typeof i.label === "string" ? i.label : i.id}`} onClick={() => set([i.id], false)}>
            {i.label} <span aria-hidden style={{ marginLeft: 2 }}>×</span>
          </FilterChip>
        ))}
      </div>
      <div style={{ display: "flex", gap: 8, alignItems: "center", fontSize: 12, color: "var(--color-text-muted)" }}>
        <span>{chosen.length ? `${chosen.length.toLocaleString()} of ${items.length.toLocaleString()} chosen` : `None chosen yet, of ${items.length.toLocaleString()}`}</span>
        {chosen.length > 0 && (
          <button type="button" className="mvx-link-button" style={{ fontSize: 12 }} onClick={() => set(chosen.map(i => i.id), false)}>Clear</button>
        )}
      </div>
      <SearchInput placeholder={`Search ${items.length.toLocaleString()} to add or remove…`} value={query} aria-label={`Search ${ariaLabel}`}
        onFocus={() => setOpen(true)} onClick={() => setOpen(true)}
        onChange={e => { setQuery(e.target.value); setOpen(true); }}
        onKeyDown={e => {
          if (e.key === "Enter" && listed[0]) { e.preventDefault(); set([listed[0].id], !isOn(listed[0].id)); }
        }} />
      {open && (
        <div style={{ position: "absolute", top: "100%", left: 0, right: 0, zIndex: 30, marginTop: 4, background: "var(--color-surface)",
          border: "1px solid var(--color-border)", borderRadius: 8, boxShadow: "var(--shadow-md, 0 6px 20px rgba(0,0,0,.12))" }}>
          <div style={{ display: "flex", gap: 8, alignItems: "center", padding: "6px 10px", borderBottom: "1px solid var(--color-border)", fontSize: 12 }}>
            <span style={{ color: "var(--color-text-muted)", flex: 1 }}>
              {matches.length.toLocaleString()} {words.length ? "match" : "in all"}<Txt>{matches.length > LIMIT ? `; the first ${LIMIT} listed, search to narrow` : ""}</Txt>
            </span>
            {listed.length > 0 && (
              <button type="button" className="mvx-link-button" style={{ fontSize: 12 }} onClick={() => set(listed.map(i => i.id), !allOn)}>
                {allOn ? "Untick these" : `Tick all ${listed.length.toLocaleString()}`}
              </button>
            )}
            <button type="button" className="mvx-link-button" style={{ fontSize: 12 }} onClick={() => setOpen(false)}>Done</button>
          </div>
          <div role="listbox" aria-multiselectable aria-label={ariaLabel} style={{ maxHeight: 260, overflowY: "auto", padding: 4 }}>
            {listed.length === 0 && <div style={{ padding: "6px 8px", fontSize: 12, color: "var(--color-text-muted)" }}>Nothing matches.</div>}
            {listed.map(i => {
              const on = isOn(i.id);
              return (
                <div key={i.id} role="option" aria-selected={on} tabIndex={-1} onClick={() => set([i.id], !on)}
                  className="mvx-searchselect__option"
                  style={{ display: "flex", gap: 8, alignItems: "center", padding: "5px 8px", borderRadius: 6, cursor: "pointer", fontSize: 13 }}>
                  <input type="checkbox" readOnly checked={on} tabIndex={-1} aria-hidden style={{ pointerEvents: "none" }} />
                  <span style={{ overflowWrap: "anywhere" }}>{i.label}</span>
                </div>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );
}
