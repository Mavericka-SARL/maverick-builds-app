import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import type React from "react";
import { ChevronDown, Plus } from "lucide-react";
import { Button } from "../../ui";

export interface InsertWidgetType {
  type: string;
  label: string;
  /** What the widget shows, in a line. */
  hint: string;
}

/**
 * The builder's one way in for a new widget (target UI proposal,
 * docs/ui-vision: "replace the long row of widget-type pills with Insert
 * widget and a searchable palette"): a button opening a list of every widget
 * type with what it shows, filtered as one types. Arrow keys move through
 * it, Enter picks, Escape closes and gives focus back to the button. Picking
 * a type opens the same form the type's pill opened.
 */
export function InsertWidgetMenu({ types, active, onPick }: {
  types: InsertWidgetType[];
  /** The type whose form is open, if any. */
  active: string | null;
  onPick: (type: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [index, setIndex] = useState(0);
  const [pos, setPos] = useState<{ top: number; left: number }>({ top: 0, left: 0 });
  const anchorRef = useRef<HTMLSpanElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const listId = useId();

  const q = query.trim().toLowerCase();
  const shown = types.filter(t => !q || t.label.toLowerCase().includes(q) || t.hint.toLowerCase().includes(q) || t.type.includes(q));

  const close = (refocus: boolean) => {
    setOpen(false);
    if (refocus) anchorRef.current?.querySelector("button")?.focus();
  };

  // Focus moves to the search as the list mounts, before the next key is
  // handled: what is typed straight after opening lands in it.
  useLayoutEffect(() => {
    if (open) inputRef.current?.focus();
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      const target = e.target as Node;
      if (!panelRef.current?.contains(target) && !anchorRef.current?.contains(target)) setOpen(false);
    };
    document.addEventListener("mousedown", onDown);
    return () => document.removeEventListener("mousedown", onDown);
  }, [open]);

  const pick = (type: string | undefined) => {
    if (!type) return;
    close(false);
    onPick(type);
  };

  const toggle = () => {
    if (open) { close(false); return; }
    const r = anchorRef.current?.getBoundingClientRect();
    if (r) setPos({ top: r.bottom + 4, left: Math.min(r.left, window.innerWidth - 336) });
    setQuery("");
    setIndex(0);
    setOpen(true);
  };

  const onKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "ArrowDown") { e.preventDefault(); setIndex(i => (shown.length ? (i + 1) % shown.length : 0)); }
    else if (e.key === "ArrowUp") { e.preventDefault(); setIndex(i => (shown.length ? (i - 1 + shown.length) % shown.length : 0)); }
    else if (e.key === "Enter") { e.preventDefault(); pick(shown[index]?.type); }
    else if (e.key === "Escape") { e.preventDefault(); close(true); }
  };

  const activeLabel = active ? types.find(t => t.type === active)?.label : null;

  return (
    <>
      <span ref={anchorRef} className="mvx-insert-menu__anchor">
      <Button
        size="sm"
        variant={activeLabel ? "secondary" : "primary"}
        leadingIcon={<Plus size={14} />}
        trailingIcon={<ChevronDown size={13} />}
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={toggle}
      >
        {activeLabel ? `Insert ${activeLabel}` : "Insert widget"}
      </Button>
      </span>
      {open && (
        <div ref={panelRef} className="mvx-insert-menu" style={{ top: pos.top, left: Math.max(8, pos.left) }} role="dialog" aria-label="Insert widget">
          <input
            ref={inputRef}
            className="mvx-insert-menu__search"
            placeholder="Find a widget type…"
            aria-label="Find a widget type"
            role="combobox"
            aria-expanded="true"
            aria-controls={listId}
            aria-activedescendant={shown.length ? `${listId}-${index}` : undefined}
            value={query}
            onChange={e => { setQuery(e.target.value); setIndex(0); }}
            onKeyDown={onKeyDown}
          />
          <div id={listId} role="listbox" aria-label="Widget types" className="mvx-insert-menu__list">
            {shown.length === 0 && <div className="mvx-insert-menu__empty">No widget type matches “{query.trim()}”.</div>}
            {shown.map((t, i) => (
              <div
                key={t.type}
                id={`${listId}-${i}`}
                role="option"
                aria-selected={i === index}
                className={["mvx-insert-menu__option", i === index ? "mvx-insert-menu__option--active" : ""].filter(Boolean).join(" ")}
                onMouseMove={() => { if (i !== index) setIndex(i); }}
                onClick={() => pick(t.type)}
              >
                <span className="mvx-insert-menu__label">{t.label}</span>
                <span className="mvx-insert-menu__hint">{t.hint}</span>
              </div>
            ))}
          </div>
        </div>
      )}
    </>
  );
}
