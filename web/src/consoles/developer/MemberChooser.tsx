import { TickList } from "../../ui/TickList";

/**
 * Which members of a dimension a selector offers or a chart plots, by code,
 * in the dimension's order: none ticked means all of them (2026-11-07; a
 * Data view selector offering seven misleading views, a scenario chart that
 * must show only the two "vs Base" bars).
 */
export function MemberChooser({ label, members, value, onChange }: {
  label: string;
  members: { code: string; label?: string }[];
  value: string[];
  onChange: (codes: string[]) => void;
}) {
  const chosen = new Set(value);
  return (
    <details className="mvx-member-chooser" style={{ fontSize: 12 }}>
      <summary aria-label={label} style={{ cursor: "pointer" }}>
        {value.length === 0 ? "all members" : `${value.length} of ${members.length} members`}
      </summary>
      {/* One box's tick copied onto chosen ones (TickList), as in a spreadsheet. */}
      <TickList ariaLabel={label} style={{ maxHeight: 200, overflowY: "auto", padding: "6px 0" }}
        items={members.map(m => ({ id: m.code, label: m.label || m.code }))}
        isTicked={code => chosen.has(code)}
        set={(codes, on) => {
          const next = new Set(chosen);
          for (const c of codes) { if (on) next.add(c); else next.delete(c); }
          onChange(members.map(x => x.code).filter(c => next.has(c)));
        }} />
    </details>
  );
}
