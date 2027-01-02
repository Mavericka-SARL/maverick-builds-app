import type { ReactNode } from "react";

// A numbered step of a widget that walks a person through a task (the
// Forecast and Optimisation widgets): what this part is for, in a line, so
// it is plain what they see and what to do next.
export function Step({ n, title, hint, children, muted }: {
  n: number;
  title: string;
  hint?: ReactNode;
  children?: ReactNode;
  /** Not reachable yet (nothing has run): shown, quieter. */
  muted?: boolean;
}) {
  return (
    <section style={{ display: "flex", flexDirection: "column", gap: 8, opacity: muted ? 0.6 : 1 }} aria-label={`Step ${n}: ${title}`}>
      <div style={{ display: "flex", alignItems: "baseline", gap: 8 }}>
        <span aria-hidden style={{
          display: "inline-flex", alignItems: "center", justifyContent: "center", width: 22, height: 22, borderRadius: 11,
          background: "var(--color-brand-solid)", color: "var(--color-text-inverse)", fontSize: 12, fontWeight: 600, flex: "none",
        }}>{n}</span>
        <div style={{ display: "flex", flexDirection: "column", gap: 2 }}>
          <strong style={{ fontSize: 14 }}>{title}</strong>
          {hint && <span style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{hint}</span>}
        </div>
      </div>
      {children && <div style={{ display: "flex", flexDirection: "column", gap: 10, paddingLeft: 30 }}>{children}</div>}
    </section>
  );
}
