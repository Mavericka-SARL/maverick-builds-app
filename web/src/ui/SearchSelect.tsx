import { useEffect, useMemo, useRef, useState } from "react";
import { SearchInput } from "./SearchInput";

/**
 * A select whose options can be searched: for long lists (a grid's metrics,
 * a dimension's members) where a native select is hard to use. The button
 * shows the chosen option's label; opening it gives a search box and the
 * options that match, each word of the search in the label or the value.
 * Enter takes the first match, Escape closes.
 */
export function SearchSelect({ value, options, onChange, placeholder = "—", empty, ariaLabel, width, disabled }: {
  value: string;
  options: { value: string; label: string; hint?: string }[];
  onChange: (value: string) => void;
  /** Shown when nothing is chosen. */
  placeholder?: string;
  /** An option for "nothing" at the top, such as "All you may see". */
  empty?: string;
  ariaLabel: string;
  width?: number | string;
  disabled?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => { if (box.current && !box.current.contains(e.target as Node)) setOpen(false); };
    document.addEventListener("mousedown", close);
    return () => document.removeEventListener("mousedown", close);
  }, [open]);
  const shown = useMemo(() => {
    const words = query.toLowerCase().split(/\s+/).filter(Boolean);
    const list = words.length === 0 ? options : options.filter(o => {
      const hay = `${o.label} ${o.value} ${o.hint ?? ""}`.toLowerCase();
      return words.every(w => hay.includes(w));
    });
    return list.slice(0, 300);
  }, [options, query]);
  const current = options.find(o => o.value === value);
  const pick = (v: string) => { onChange(v); setOpen(false); setQuery(""); };
  return (
    <div ref={box} style={{ position: "relative", width: width ?? "100%" }}>
      <button type="button" className="mvx-select" aria-label={ariaLabel} aria-haspopup="listbox" aria-expanded={open} disabled={disabled}
        onClick={() => setOpen(!open)}
        style={{ width: "100%", textAlign: "left", display: "flex", alignItems: "center", justifyContent: "space-between", gap: 6, whiteSpace: "normal" }}>
        <span>{current?.label ?? (value === "" && empty ? empty : value || placeholder)}</span>
      </button>
      {open && (
        <div role="listbox" aria-label={ariaLabel}
          style={{ position: "absolute", zIndex: 50, top: "calc(100% + 4px)", left: 0, minWidth: "100%", maxWidth: 520,
            background: "var(--color-surface)", border: "1px solid var(--color-border)", borderRadius: 8,
            boxShadow: "var(--shadow-md, 0 6px 20px rgba(0,0,0,.15))", padding: 6 }}>
          <SearchInput autoFocus placeholder={`Search ${options.length.toLocaleString()}…`} value={query} aria-label={`Search ${ariaLabel}`}
            onChange={e => setQuery(e.target.value)}
            onKeyDown={e => {
              // Escape closes this list only, not the panel it sits in.
              // Escape closes this list only, not the panel it sits in; the
              // search field's own clearing is not wanted (UAT DES-04).
              if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); setOpen(false); }
              if (e.key === "Enter" && shown[0]) { e.preventDefault(); pick(shown[0].value); }
            }} />
          <div style={{ maxHeight: 280, overflowY: "auto", marginTop: 6 }}>
            {empty !== undefined && !query && (
              <div role="option" aria-selected={value === ""} onClick={() => pick("")} className="mvx-searchselect__option"
                style={{ padding: "6px 8px", cursor: "pointer", borderRadius: 4, fontStyle: "italic" }}>{empty}</div>
            )}
            {shown.map(o => (
              <div key={o.value} role="option" aria-selected={o.value === value} onClick={() => pick(o.value)} className="mvx-searchselect__option"
                style={{ padding: "6px 8px", cursor: "pointer", borderRadius: 4, whiteSpace: "normal",
                  background: o.value === value ? "var(--color-selected-subtle, rgba(79,70,229,.08))" : undefined }}>
                {o.label}{o.hint && <span style={{ fontSize: 11, color: "var(--color-text-muted)" }}> · {o.hint}</span>}
              </div>
            ))}
            {shown.length === 0 && <div style={{ padding: 8, fontSize: 12, color: "var(--color-text-muted)" }}>Nothing matches.</div>}
            {options.length > shown.length && query === "" && (
              <div style={{ padding: 8, fontSize: 11, color: "var(--color-text-muted)" }}>The first 300 of {options.length.toLocaleString()}: search for the rest.</div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
