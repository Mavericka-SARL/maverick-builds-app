import { useContext } from "react";
import type { GridDef } from "../../api/client";
import { Field, SearchSelect, Txt } from "../../ui";
import { ConsolePageContext } from "../../router/pageLinks";

// The grid a Forecast or Optimisation widget works on, as the first field of
// its settings: chosen here like any other setting, with what it holds and a
// way to the Grids page. Every list below it is that grid's own metrics and
// dimensions (owner, 2026-12-29: the lists "looked like hardcode", and so did
// a paragraph saying they were not).
export function WidgetGridField({ grids, gridId, onChange, metrics, dimensions }: {
  grids: GridDef[];
  gridId: string;
  onChange: (gridId: string) => void;
  metrics: number;
  dimensions: number;
}) {
  return (
    <Field label="Grid">
      <div style={{ display: "flex", flexDirection: "column", gap: 4 }}>
        <SearchSelect ariaLabel="Grid" value={gridId} placeholder="Choose a grid"
          options={grids.map(g => ({ value: g.id, label: g.name }))} onChange={v => v && v !== gridId && onChange(v)} />
        <span style={{ fontSize: 12, color: "var(--color-text-muted)" }}>
          {metrics} metric<Txt>{metrics === 1 ? "" : "s"}</Txt> <Txt>· </Txt>{dimensions} dimension<Txt>{dimensions === 1 ? "" : "s"}</Txt> <Txt>· </Txt><PageLink href="page:Developer › Grids">Open Grids</PageLink>
        </span>
      </div>
    </Field>
  );
}

/** A link to a page of the console's sidebar; plain text where nothing can open it. */
export function PageLink({ href, children }: { href: string; children: string }) {
  const openPage = useContext(ConsolePageContext);
  return openPage
    ? <button type="button" className="mvx-link-button" style={{ fontSize: "inherit" }} onClick={() => openPage(href)}>{children}</button>
    : <span>{children}</span>;
}
