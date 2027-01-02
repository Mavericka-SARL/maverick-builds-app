import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { Maximize2, X as XIcon } from "lucide-react";
import type { AITargetModel, AITaskPlan } from "../../api/client";
import { Button, Txt } from "../../ui";
import { GraphToolbar, type GraphFindItem } from "./GraphToolbar";
import { clampZoom, useWheelZoom } from "./graphZoom";

// The plan for approval and its architecture (owner, 2026-11-13): the
// developer approves the whole plan — its stages and the model it builds:
// dimensions → grids (with their dimensions and metrics) → dashboards (with
// the grids they show). Simple and plain: neutral boxes, thin lines, one
// accent for what the pointed-at box is joined to; every link is written in
// the boxes too, so the scheme reads without following lines.

type Dim = { key: string; name: string; members?: string; used: boolean };
type Grid = { key: string; name: string; role: string; dims: string[]; metrics: string[] };
type Page = { key: string; name: string; audience?: string; grids: string[]; saves: string[]; guide: boolean };
type Line = { id: string; from: string; to: string; d: string; saves?: boolean };

const k = (s: string) => s.trim().toLowerCase();

function readArchitecture(t: AITargetModel) {
  const grids = new Map<string, Grid>();
  for (const s of t.sheets ?? []) {
    if (!s.grid || s.role === "guide" || s.role === "skip") continue;
    const g = grids.get(k(s.grid)) ?? { key: k(s.grid), name: s.grid, role: s.role, dims: [], metrics: [] };
    for (const d of s.dimensions ?? []) if (!g.dims.includes(k(d))) g.dims.push(k(d));
    for (const m of s.metrics ?? []) if (!g.metrics.includes(m)) g.metrics.push(m);
    grids.set(g.key, g);
  }
  // Dimensions in the order the grids first use them (fewer crossing
  // lines), then those no grid uses yet.
  const listed = new Map((t.dimensions ?? []).map(d => [k(d.name), d] as const));
  const order: string[] = [];
  for (const g of grids.values()) for (const d of g.dims) if (!order.includes(d)) order.push(d);
  for (const d of listed.keys()) if (!order.includes(d)) order.push(d);
  const dims: Dim[] = order.map(key => {
    const d = listed.get(key);
    const name = d?.name ?? [...grids.values()].flatMap(g => g.dims).find(x => x === key) ?? key;
    return { key, name, members: d?.members, used: [...grids.values()].some(g => g.dims.includes(key)) };
  });
  const pages: Page[] = (t.pages ?? []).map(p =>
    typeof p === "string"
      ? { key: k(p), name: p, grids: [], saves: [], guide: false }
      : { key: k(p.name), name: p.name, audience: p.audience, grids: [...new Set((p.grids ?? []).map(k))],
          saves: [...new Set((p.saves ?? []).map(k))], guide: !!p.guide });
  return { dims, grids: [...grids.values()], pages };
}

type Arch = ReturnType<typeof readArchitecture>;

const sidebarEdge = () => document.querySelector(".mvx-app-shell__sidebar")?.getBoundingClientRect().right ?? 0;

/** The architecture drawn: dimensions → grids → dashboards. A click holds a
 *  box's links lit (owner, 2026-11-16: following a line took the pointer off
 *  the box, and its links went dark), and Full screen opens the scheme beside
 *  the left panel, as a dashboard widget does; the held box stays held.
 *  `tools` adds the metric graph's toolbar — find, centre, zoom, only what the
 *  held box is joined to — on Developer › Model Map (owner, 2026-12-18); the
 *  AI Developer's plan draws the scheme without it. */
export function ArchitectureScheme({ target, tools = false }: { target: AITargetModel; tools?: boolean }) {
  const arch = useMemo(() => readArchitecture(target), [target]);
  const [held, setHeld] = useState<string | null>(null);
  const [full, setFull] = useState<{ left: number } | null>(null);
  const [focus, setFocus] = useState(false);
  const bar = useRef<HTMLDivElement>(null);
  const close = useRef<HTMLButtonElement>(null);
  const isFull = full !== null;
  useEffect(() => {
    if (!isFull) return;
    const toolbar = bar.current;
    close.current?.focus();
    const onResize = () => setFull({ left: sidebarEdge() });
    window.addEventListener("resize", onResize);
    return () => {
      window.removeEventListener("resize", onResize);
      toolbar?.querySelector<HTMLButtonElement>("[data-scheme-expand]")?.focus();
    };
  }, [isFull]);
  // A box the plan no longer has lets go by itself.
  const ids = useMemo(() => new Set([
    ...arch.dims.map(d => `dim:${d.key}`), ...arch.grids.map(g => `grid:${g.key}`), ...arch.pages.map(p => `page:${p.key}`),
  ]), [arch]);
  const hold = held && ids.has(held) ? held : null;
  const focused = tools && focus && hold !== null;
  const onHold = (id: string | null) => { setHeld(id); if (!id) setFocus(false); };
  // Escape first shows the whole map again, then closes the full screen.
  useEffect(() => {
    if (!isFull && !focused) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      if (focused) setFocus(false); else setFull(null);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [isFull, focused]);

  if (arch.grids.length === 0 && arch.pages.length === 0) {
    return <div className="mvx-admin-muted"><Txt>{"No model map recorded yet."}</Txt></div>;
  }
  const hint = focused
    ? "Only the selected box and what it is joined to. Esc shows the whole map."
    : hold
    ? "Its links stay lit: click the box again, or an empty space, to let go."
    : "Click a box to keep its links lit while you follow them.";
  // The key to the dashed lines, when the map has any.
  const savesKey = arch.pages.some(p => p.saves.length > 0) ? " A dashed arrow: the dashboard saves into that grid (forecasts, optimised plans)." : "";
  const lead = <span className="mvx-admin-muted" style={{ flex: 1, fontSize: 11 }}><Txt>{hint + savesKey}</Txt></span>;
  const trail = (
    <Button size="sm" variant="ghost" data-scheme-expand icon={<Maximize2 size={13} />}
      onClick={() => setFull({ left: sidebarEdge() })}>Full screen</Button>
  );
  return (
    <>
      <div ref={bar}>
        {tools ? (
          <SchemeBody arch={arch} held={hold} onHold={onHold} tools={{ focused, onFocus: setFocus, full: false, lead, trail }} />
        ) : (
          <>
            <div style={{ display: "flex", alignItems: "center", gap: 8, margin: "0 0 6px" }}>{lead}{trail}</div>
            <SchemeBody arch={arch} held={hold} onHold={onHold} />
          </>
        )}
      </div>
      {full && createPortal(
        <div className="mvx-dash-full" style={{ left: full.left }} role="dialog" aria-modal aria-label="Model Map">
          <div className="mvx-dash-full__head">
            <span className="mvx-dash-full__title"><Txt>{"Model Map"}</Txt></span>
            <span className="mvx-admin-muted" style={{ fontSize: 12 }}><Txt>{hint + savesKey}</Txt></span>
            <button ref={close} type="button" className="mvx-dash-full__close" aria-label="Close full screen" title="Close (Esc)"
              onClick={() => setFull(null)}>
              <XIcon size={16} />
            </button>
          </div>
          <div className="mvx-dash-full__body">
            <SchemeBody arch={arch} held={hold} onHold={onHold} tools={tools ? { focused, onFocus: setFocus, full: true } : undefined} />
          </div>
        </div>,
        document.body,
      )}
    </>
  );
}

type SchemeTools = {
  /** Only the held box and what it is joined to are drawn. */
  focused: boolean;
  onFocus: (on: boolean) => void;
  full: boolean;
  lead?: ReactNode;
  trail?: ReactNode;
};
type SchemeFind = GraphFindItem & { id: string; metric?: string };

/** The three columns and their lines. The pointed-at box lights what it is
 *  joined to; a held box keeps that lit wherever the pointer goes. With
 *  `tools`, under the toolbar and in a frame of its own that scrolls and zooms. */
function SchemeBody({ arch, held, onHold, tools }: {
  arch: Arch; held: string | null; onHold: (id: string | null) => void; tools?: SchemeTools;
}) {
  const [hover, setHover] = useState<string | null>(null);
  const [allMetrics, setAllMetrics] = useState<Record<string, boolean>>({});
  const box = useRef<HTMLDivElement>(null);
  const els = useRef(new Map<string, HTMLElement>());
  const [lines, setLines] = useState<Line[]>([]);
  const [size, setSize] = useState({ w: 0, h: 0 });
  const [narrow, setNarrow] = useState(false);
  const scroll = useRef<HTMLDivElement>(null);
  const [found, setFound] = useState<{ id: string; metric: string } | null>(null);
  const focused = !!tools?.focused;
  const inFull = !!tools?.full;
  const shownFor = focused ? held : null;
  // The zoom belongs to what is shown — the whole map, or one box and what it
  // is joined to: another view starts at 100%.
  const [view, setView] = useState<{ of: string | null; zoom: number }>({ of: null, zoom: 1 });
  const zoom = view.of === shownFor ? view.zoom : 1;
  const setZoom = (z: number) => setView({ of: shownFor, zoom: z });
  const zoomBy = (factor: number) => setView(v => ({ of: shownFor, zoom: clampZoom((v.of === shownFor ? v.zoom : 1) * factor) }));
  useWheelZoom(scroll, zoomBy);

  useLayoutEffect(() => {
    const root = box.current;
    if (!root) return;
    const measure = () => {
      const r = root.getBoundingClientRect();
      // Boxes are measured as drawn; the lines are in the scheme's own size.
      const scale = r.width / root.offsetWidth || 1;
      setNarrow(root.offsetWidth < 720);
      const at = (id: string, side: "l" | "r") => {
        const e = els.current.get(id);
        if (!e) return null;
        const b = e.getBoundingClientRect();
        return { x: ((side === "r" ? b.right : b.left) - r.left) / scale, y: (b.top - r.top) / scale + Math.min(b.height / scale / 2, 18) };
      };
      const out: Line[] = [];
      const join = (from: string, to: string, saves?: boolean) => {
        const a = at(from, "r"), b = at(to, "l");
        if (!a || !b) return;
        // A save's line leaves the box a little lower, so it is not hidden
        // under the line of a grid the dashboard also shows.
        const dy = saves ? 8 : 0;
        const mid = (a.x + b.x) / 2;
        out.push({ id: `${from}>${to}${saves ? ":saves" : ""}`, from, to, saves,
          d: `M${a.x},${a.y + dy} C${mid},${a.y + dy} ${mid},${b.y + dy} ${b.x},${b.y + dy}` });
      };
      for (const g of arch.grids) for (const d of g.dims) join(`dim:${d}`, `grid:${g.key}`);
      for (const p of arch.pages) for (const g of p.grids) join(`grid:${g}`, `page:${p.key}`);
      for (const p of arch.pages) for (const g of p.saves) join(`grid:${g}`, `page:${p.key}`, true);
      setLines(out);
      setSize({ w: root.offsetWidth, h: root.offsetHeight });
    };
    const frame = requestAnimationFrame(measure);
    const ro = new ResizeObserver(() => requestAnimationFrame(measure));
    ro.observe(root);
    return () => { cancelAnimationFrame(frame); ro.disconnect(); };
  }, [arch, allMetrics, shownFor]);

  // Into the focus view from its top, small enough to see at once but never
  // too small to read.
  useLayoutEffect(() => {
    const el = scroll.current, root = box.current;
    if (!el || !root || !shownFor) return;
    const room = inFull ? el.clientHeight : parseFloat(getComputedStyle(el).maxHeight) || el.clientHeight;
    setView({ of: shownFor, zoom: Math.min(1, Math.max(0.5, room / root.offsetHeight)) });
    el.scrollTo({ left: 0, top: 0 });
  }, [shownFor, inFull]);

  // What the held, else the pointed-at, box is joined to.
  const focus = held ?? hover;
  const related = useMemo(() => {
    if (!focus) return null;
    const set = new Set<string>([focus]);
    const [kind, key] = [focus.slice(0, focus.indexOf(":")), focus.slice(focus.indexOf(":") + 1)];
    const gridsOf = (g: string) => { set.add(`grid:${g}`); for (const d of arch.grids.find(x => x.key === g)?.dims ?? []) set.add(`dim:${d}`); };
    if (kind === "dim") {
      for (const g of arch.grids) if (g.dims.includes(key)) {
        set.add(`grid:${g.key}`);
        for (const p of arch.pages) if (p.grids.includes(g.key) || p.saves.includes(g.key)) set.add(`page:${p.key}`);
      }
    } else if (kind === "grid") {
      gridsOf(key);
      for (const p of arch.pages) if (p.grids.includes(key) || p.saves.includes(key)) set.add(`page:${p.key}`);
    } else {
      const page = arch.pages.find(x => x.key === key);
      for (const g of [...(page?.grids ?? []), ...(page?.saves ?? [])]) gridsOf(g);
    }
    return set;
  }, [focus, arch]);

  const faded = (id: string) => (related && !related.has(id) ? 0.35 : 1);
  const reg = (id: string) => (e: HTMLElement | null) => { if (e) els.current.set(id, e); else els.current.delete(id); };
  // In the focus view a click moves the focus to that box.
  const toggle = (id: string) => onHold(held === id && !focused ? null : id);
  const shown = (id: string) => !focused || !!related?.has(id);
  const count = (all: string[]) => (focused ? `${all.filter(shown).length} of ${all.length}` : `${all.length}`);

  // The box in the middle of the frame; one taller than the frame, from its top.
  const centerOn = (id: string, atZoom: number) => {
    const el = scroll.current, root = box.current, e = els.current.get(id);
    if (!el || !root || !e) return;
    const r = root.getBoundingClientRect(), b = e.getBoundingClientRect();
    const by = atZoom / (r.width / root.offsetWidth || 1);
    const [x, y, w, h] = [(b.left - r.left) * by, (b.top - r.top) * by, b.width * by, b.height * by];
    el.scrollTo({
      left: x + w / 2 - el.clientWidth / 2,
      top: h > el.clientHeight ? y - 8 : y + h / 2 - el.clientHeight / 2,
      behavior: "smooth",
    });
  };
  const jumpTo = (id: string) => {
    if (held !== id) onHold(id);
    if (focused) return;
    const z = Math.max(zoom, 1);
    setZoom(z);
    // A frame later the zoom and an opened metric list are laid out.
    requestAnimationFrame(() => centerOn(id, z));
  };
  const findable = useMemo<SchemeFind[]>(() => [
    ...arch.dims.map(d => ({ key: `dim:${d.key}`, id: `dim:${d.key}`, label: d.name, kind: "dimension" })),
    ...arch.grids.map(g => ({ key: `grid:${g.key}`, id: `grid:${g.key}`, label: g.name, kind: "grid" })),
    ...arch.pages.map(p => ({ key: `page:${p.key}`, id: `page:${p.key}`, label: p.name, kind: "dashboard" })),
    ...arch.grids.flatMap(g => g.metrics.map(m => ({ key: `metric:${g.key}:${m}`, id: `grid:${g.key}`, label: m, kind: `metric on ${g.name}`, metric: m }))),
  ], [arch]);
  const onFind = (item: SchemeFind) => {
    setFound(item.metric ? { id: item.id, metric: item.metric } : null);
    if (item.metric) setAllMetrics(s => ({ ...s, [item.id.slice("grid:".length)]: true }));
    jumpTo(item.id);
  };
  const point = (id: string) => ({
    ref: reg(id), role: "button", tabIndex: 0, "aria-pressed": held === id, "data-scheme-box": id,
    onMouseEnter: () => setHover(id), onMouseLeave: () => setHover(null),
    onClick: (e: React.MouseEvent) => { e.stopPropagation(); toggle(id); },
    onKeyDown: (e: React.KeyboardEvent) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); toggle(id); } },
  });
  const boxStyle = (id: string) => ({
    border: `1px solid ${related?.has(id) ? "var(--color-brand-500)" : "var(--color-border)"}`, borderRadius: 6, background: "var(--color-surface)",
    padding: "6px 9px", fontSize: 12, opacity: faded(id), cursor: "pointer",
    boxShadow: held === id ? "0 0 0 1px var(--color-brand-500)" : undefined,
  });
  const head = { fontSize: 11, fontWeight: 600, color: "var(--color-text-muted)", margin: "0 0 6px" };
  const gridName = (key: string) => arch.grids.find(g => g.key === key)?.name ?? key;
  const dimName = (key: string) => arch.dims.find(d => d.key === key)?.name ?? key;

  const scheme = (
    // A click on an empty space lets the held box go.
    <div ref={box} onClick={() => onHold(null)} style={{ position: "relative", display: "grid", gap: narrow ? 16 : "0 56px",
      gridTemplateColumns: narrow ? "1fr" : "minmax(140px, 1fr) minmax(240px, 1.8fr) minmax(160px, 1fr)",
      // Zoomed, the scheme keeps the frame's width as its own and is scaled
      // whole, so nothing in it wraps differently.
      ...(zoom === 1 ? null : { width: `${100 / zoom}%`, transform: `scale(${zoom})`, transformOrigin: "0 0" }) }}>
      {!narrow && (
        <svg aria-hidden width={size.w} height={size.h} style={{ position: "absolute", inset: 0, pointerEvents: "none" }}>
          {/* A dashed line with an arrow into the grid: the dashboard saves into it. */}
          <defs>
            <marker id="mvx-arch-saves" viewBox="0 0 10 10" refX="1" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
              <path d="M0,0 L10,5 L0,10 z" fill="var(--color-text-muted)" />
            </marker>
          </defs>
          {lines.map(l => {
            const on = !!related && related.has(l.from) && related.has(l.to);
            return <path key={l.id} d={l.d} fill="none" strokeWidth={on ? 1.6 : 1}
              stroke={on ? "var(--color-brand-500)" : l.saves ? "var(--color-text-muted)" : "var(--color-border)"} opacity={related && !on ? 0.3 : 1}
              strokeDasharray={l.saves ? "5 4" : undefined} markerStart={l.saves ? "url(#mvx-arch-saves)" : undefined} />;
          })}
        </svg>
      )}
      <div>
        <p style={head}><Txt>{`Dimensions (${count(arch.dims.map(d => `dim:${d.key}`))})`}</Txt></p>
        <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
          {arch.dims.filter(d => shown(`dim:${d.key}`)).map(d => (
            <div key={d.key} {...point(`dim:${d.key}`)} style={boxStyle(`dim:${d.key}`)}>
              <strong><Txt>{d.name}</Txt></strong>
              {d.members && <div className="mvx-admin-muted" style={{ fontSize: 11 }}><Txt>{d.members}</Txt></div>}
              {!d.used && <div className="mvx-admin-muted" style={{ fontSize: 11 }}><Txt>{"on no grid yet"}</Txt></div>}
            </div>
          ))}
        </div>
      </div>
      <div>
        <p style={head}><Txt>{`Grids and metrics (${count(arch.grids.map(g => `grid:${g.key}`))})`}</Txt></p>
        <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
          {arch.grids.filter(g => shown(`grid:${g.key}`)).map(g => {
            const all = !!allMetrics[g.key];
            const hit = held === `grid:${g.key}` && found?.id === held ? found.metric : null;
            return (
              <div key={g.key} {...point(`grid:${g.key}`)} style={boxStyle(`grid:${g.key}`)}>
                <div style={{ display: "flex", gap: 8 }}>
                  <strong style={{ flex: 1 }}><Txt>{g.name}</Txt></strong>
                  <span className="mvx-admin-muted" style={{ fontSize: 11 }}><Txt>{g.role}</Txt></span>
                </div>
                <div className="mvx-admin-muted" style={{ fontSize: 11 }}>
                  <Txt>{g.dims.length > 0 ? `by ${g.dims.map(dimName).join(" × ")}` : "single values, no dimensions"}</Txt>
                </div>
                {g.metrics.length > 0 && (
                  <div style={{ fontSize: 11, marginTop: 2 }}>
                    {hit && all
                      ? g.metrics.map((m, i) => (
                        <span key={m}>
                          {i > 0 && <Txt>{", "}</Txt>}
                          {m === hit
                            ? <strong data-scheme-found style={{ color: "var(--color-brand-600)" }}><Txt>{m}</Txt></strong>
                            : <Txt>{m}</Txt>}
                        </span>
                      ))
                      : <Txt>{(all ? g.metrics : g.metrics.slice(0, 6)).join(", ")}</Txt>}
                    {g.metrics.length > 6 && (
                      <button type="button" className="mvx-link-button" style={{ marginLeft: 6, fontSize: 11 }}
                        onClick={e => { e.stopPropagation(); setAllMetrics(s => ({ ...s, [g.key]: !all })); }}
                        onKeyDown={e => e.stopPropagation()}>
                        <Txt>{all ? "fewer" : `+${g.metrics.length - 6} more`}</Txt>
                      </button>
                    )}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>
      <div>
        <p style={head}><Txt>{`Dashboards (${count(arch.pages.map(p => `page:${p.key}`))})`}</Txt></p>
        <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
          {arch.pages.filter(p => shown(`page:${p.key}`)).map(p => (
            <div key={p.key} {...point(`page:${p.key}`)} style={boxStyle(`page:${p.key}`)}>
              <strong><Txt>{p.name}</Txt></strong>
              {p.audience && <span className="mvx-admin-muted" style={{ fontSize: 11 }}><Txt>{` · ${p.audience}`}</Txt></span>}
              <div className="mvx-admin-muted" style={{ fontSize: 11 }}>
                <Txt>{p.grids.length > 0 ? `shows ${p.grids.map(gridName).join(", ")}` : p.guide ? "guide, text only" : "grids not named yet"}</Txt>
              </div>
              {p.saves.length > 0 && (
                <div className="mvx-admin-muted" style={{ fontSize: 11 }}><Txt>{`saves into ${p.saves.map(gridName).join(", ")}`}</Txt></div>
              )}
            </div>
          ))}
        </div>
      </div>
    </div>
  );
  if (!tools) return scheme;
  return (
    <div style={inFull ? { display: "flex", flexDirection: "column", height: "100%" } : undefined}>
      <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", justifyContent: "flex-end", gap: 8, margin: "0 0 8px" }}>
        {tools.lead}
        <GraphToolbar<SchemeFind>
          placeholder="Find on the map…"
          items={findable}
          onFind={onFind}
          zoom={zoom}
          onZoomBy={zoomBy}
          center={{ title: held ? "Center the selected box" : "Select a box first", run: held ? () => jumpTo(held) : null }}
          expand={{
            label: held ? (focused ? "Show the whole map" : "Show only what the selected box is joined to") : "Reset zoom",
            title: held ? (focused ? "Back to the whole map (Esc)" : "Only this box and what it is joined to") : "Reset zoom",
            pressed: focused,
            run: () => (held ? tools.onFocus(!focused) : setZoom(1)),
          }}
        />
        {tools.trail}
      </div>
      <div ref={scroll} data-scheme-frame onClick={() => onHold(null)}
        style={{ overflow: "auto", padding: 3, ...(inFull ? { flex: "1 1 auto", minHeight: 0 } : { maxHeight: "calc(100vh - 290px)" }) }}>
        <div style={zoom === 1 ? undefined : { width: `${zoom * 100}%`, height: size.h * zoom }}>{scheme}</div>
      </div>
    </div>
  );
}

/** The plan for approval, in the conversation: the goal, every stage, the
 *  architecture, and Approve plan / Change. */
export function PlanReviewCard({ plan, approving, onApprove, onChange }: {
  plan: AITaskPlan; approving: boolean; onApprove?: () => void; onChange: () => void;
}) {
  const t = plan.target;
  const open = (t?.decisions ?? []).filter(d => !d.choice);
  const section = { fontSize: 12, fontWeight: 600, margin: "14px 0 6px" };
  return (
    <div data-plan-review className="mvx-admin-object" style={{ margin: "12px 0", fontSize: 13 }}>
      <div className="mvx-admin-object__header"><strong><Txt>{"Plan for your approval"}</Txt></strong></div>
      <div style={{ padding: "12px 16px" }}>
        <div><Txt>{plan.goal}</Txt></div>
        {t?.summary && <div className="mvx-admin-muted" style={{ marginTop: 4 }}><Txt>{t.summary}</Txt></div>}
        <p style={section}><Txt>{`Stages (${plan.stages.length})`}</Txt></p>
        <ol style={{ margin: 0, padding: 0, listStyle: "none" }}>
          {plan.stages.map((s, i) => (
            <li key={i} style={{ marginBottom: 4 }}>
              <Txt>{`${i + 1}. ${s.title}`}</Txt>
              {(s.items?.length ?? 0) > 0 && <div className="mvx-admin-muted" style={{ fontSize: 12, paddingLeft: 16 }}><Txt>{s.items.join("; ")}</Txt></div>}
            </li>
          ))}
        </ol>
        <p style={section}><Txt>{"Model Map"}</Txt></p>
        {t ? <ArchitectureScheme target={t} /> : <div className="mvx-admin-muted"><Txt>{"No model map recorded yet."}</Txt></div>}
        {open.length > 0 && (
          <p style={{ margin: "12px 0 0" }}><Txt>{`Waiting for your decision: ${open.map(d => d.question).join("; ")}`}</Txt></p>
        )}
      </div>
      <div style={{ display: "flex", gap: 8, padding: "10px 16px", borderTop: "1px solid var(--color-border)" }}>
        <Button size="sm" variant="primary" loading={approving} loadingLabel="Approving…" disabled={!onApprove} onClick={onApprove}>Approve plan</Button>
        <Button size="sm" onClick={onChange}>Change…</Button>
        <span className="mvx-admin-muted" style={{ alignSelf: "center", fontSize: 12 }}><Txt>{"Nothing is built until you approve."}</Txt></span>
      </div>
    </div>
  );
}
