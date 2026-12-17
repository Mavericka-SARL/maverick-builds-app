import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import type React from "react";
import { createPortal } from "react-dom";
import { Search } from "lucide-react";
import { commandScore, type CommandItem } from "./commandScore";

interface CommandPaletteProps {
  open: boolean;
  onClose: () => void;
  items: CommandItem[];
  onSelect: (item: CommandItem) => void;
  placeholder?: string;
}

/**
 * The command search (Ctrl/Cmd K): an accessible dialog listing the places
 * the person can open, filtered as they type. Arrow keys move through the
 * list, Enter opens the highlighted entry, Escape closes; focus goes back to
 * where it was. Only what it is given is listed: the caller passes the pages
 * and dashboards the person's roles already open to them.
 */
export function CommandPalette({ open, onClose, items, onSelect, placeholder = "Search pages and dashboards…" }: CommandPaletteProps) {
  const [query, setQuery] = useState("");
  const [active, setActive] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const opener = useRef<Element | null>(null);
  const listId = useId();

  const results = useMemo(() => {
    const groupOrder = new Map<string, number>();
    items.forEach((it) => { if (!groupOrder.has(it.group)) groupOrder.set(it.group, groupOrder.size); });
    return items
      .map((it, index) => ({ it, index, score: commandScore(it, query) }))
      .filter((r): r is { it: CommandItem; index: number; score: number } => r.score !== null)
      .sort((a, b) => a.score - b.score || groupOrder.get(a.it.group)! - groupOrder.get(b.it.group)! || a.index - b.index)
      .map((r) => r.it);
  }, [items, query]);

  // Opening remembers what had focus, then moves it to the search before
  // anything typed straight after the shortcut is handled (a layout effect:
  // before the browser paints or dispatches the next key); closing gives
  // focus back.
  useLayoutEffect(() => {
    if (!open) return;
    opener.current = document.activeElement;
    inputRef.current?.focus();
    return () => {
      const el = opener.current;
      if (el instanceof HTMLElement && el.isConnected) el.focus();
    };
  }, [open]);
  useEffect(() => {
    if (!open) return;
    // eslint-disable-next-line react-hooks/set-state-in-effect -- a fresh search each time the dialog opens
    setQuery("");
    setActive(0);
  }, [open]);

  // The highlighted entry stays in view as the arrows move it.
  useEffect(() => {
    listRef.current?.querySelector<HTMLElement>(`[data-index="${active}"]`)?.scrollIntoView({ block: "nearest" });
  }, [active]);

  if (!open) return null;

  const choose = (item: CommandItem | undefined) => {
    if (!item) return;
    onClose();
    onSelect(item);
  };

  const onKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "ArrowDown") {
      e.preventDefault();
      setActive((i) => (results.length ? (i + 1) % results.length : 0));
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      setActive((i) => (results.length ? (i - 1 + results.length) % results.length : 0));
    } else if (e.key === "Home" && results.length) {
      e.preventDefault();
      setActive(0);
    } else if (e.key === "End" && results.length) {
      e.preventDefault();
      setActive(results.length - 1);
    } else if (e.key === "Enter") {
      e.preventDefault();
      choose(results[active]);
    } else if (e.key === "Escape") {
      e.preventDefault();
      onClose();
    } else if (e.key === "Tab") {
      // The dialog holds one control: Tab stays in it rather than leaving
      // the modal for the page behind.
      e.preventDefault();
    }
  };

  const optionId = (i: number) => `${listId}-option-${i}`;

  return createPortal(
    <div className="mvx-command-palette" onMouseDown={(e) => { if (e.target === e.currentTarget) onClose(); }}>
      <div className="mvx-command-palette__panel" role="dialog" aria-modal="true" aria-label="Go to">
        <div className="mvx-command-palette__search">
          <Search size={16} aria-hidden="true" className="mvx-command-palette__search-icon" />
          <input
            ref={inputRef}
            className="mvx-command-palette__input"
            role="combobox"
            aria-expanded="true"
            aria-controls={listId}
            aria-autocomplete="list"
            aria-activedescendant={results.length ? optionId(active) : undefined}
            aria-label="Search pages and dashboards"
            placeholder={placeholder}
            value={query}
            onChange={(e) => { setQuery(e.target.value); setActive(0); }}
            onKeyDown={onKeyDown}
            autoComplete="off"
            spellCheck={false}
          />
          <kbd className="mvx-command-palette__kbd">Esc</kbd>
        </div>
        <div ref={listRef} id={listId} role="listbox" aria-label="Results" className="mvx-command-palette__list">
          {results.length === 0 && (
            <div className="mvx-command-palette__empty" role="status">
              {query.trim() ? <>Nothing matches “{query.trim()}”.</> : "Nothing to open yet."}
            </div>
          )}
          {results.map((item, i) => {
            const heading = i === 0 || results[i - 1].group !== item.group ? item.group : null;
            return (
              <div key={item.id} role="presentation">
                {heading && <div className="mvx-command-palette__group" role="presentation">{heading}</div>}
                <div
                  id={optionId(i)}
                  data-index={i}
                  role="option"
                  aria-selected={i === active}
                  className={["mvx-command-palette__option", i === active ? "mvx-command-palette__option--active" : ""].filter(Boolean).join(" ")}
                  onMouseMove={() => { if (i !== active) setActive(i); }}
                  onClick={() => choose(item)}
                >
                  {item.icon && <span className="mvx-command-palette__icon" aria-hidden="true">{item.icon}</span>}
                  <span className="mvx-command-palette__label">{item.label}</span>
                  {item.hint && <span className="mvx-command-palette__hint">{item.hint}</span>}
                </div>
              </div>
            );
          })}
        </div>
        <div className="mvx-command-palette__footer" aria-hidden="true">
          <span><kbd className="mvx-command-palette__kbd">↑</kbd><kbd className="mvx-command-palette__kbd">↓</kbd> move</span>
          <span><kbd className="mvx-command-palette__kbd">Enter</kbd> open</span>
        </div>
      </div>
    </div>,
    document.body,
  );
}
