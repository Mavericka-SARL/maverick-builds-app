import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { api, withTenant, type PercentConversion } from "../api/client";
import { Button } from "../ui";

/**
 * How a model holds its percentages (owner decision 2026-12-13, migration
 * 208), and for one holding percent units (25 for 25%) the move to fractions
 * (0.25 for 25%, as Excel holds them): first what would change — the typed
 * values, the formulas rewritten, the rule thresholds — and what is left for
 * the developer to check, then, confirmed, the conversion.
 */
export function PercentConversionPanel({ modelId, tenantId, mode }: { modelId: string; tenantId: string; mode: "units" | "fractions" }) {
  const qc = useQueryClient();
  const [plan, setPlan] = useState<PercentConversion | null>(null);
  const [done, setDone] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const inTenant = <T,>(call: () => Promise<T>) => (tenantId ? withTenant(tenantId, call) : call());
  const run = async (dryRun: boolean) => {
    setBusy(true);
    setError("");
    try {
      const res = await inTenant(() => api.percentConversion(modelId, dryRun));
      setPlan(res.conversion);
      if (!dryRun) {
        setDone(true);
        for (const key of ["dev-applications", "admin-tenants", "apps", "demo", "dev-model", "grid", "grid-meta"]) qc.invalidateQueries({ queryKey: [key] });
      }
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  if (mode === "fractions" || done) {
    return (
      <div>
        <p className="mvx-admin-muted" style={{ margin: "0 0 6px" }}>Percentages are held as fractions: 0.25 is 25%, as in Excel.</p>
        {done && plan && <ReviewList plan={plan} />}
      </div>
    );
  }
  const cells = plan?.values.reduce((n, v) => n + v.cells, 0) ?? 0;
  return (
    <div>
      <p className="mvx-admin-muted" style={{ margin: "0 0 6px" }}>
        Percentages are held as percent units: 25 is 25%. New models hold them as fractions (0.25 is 25%, as in Excel).
      </p>
      {!plan && <Button size="sm" loading={busy} loadingLabel="Checking…" onClick={() => run(true)}>Convert to fractions…</Button>}
      {plan && (
        <div data-testid="percent-conversion-plan">
          <p style={{ margin: "4px 0" }}>
            {`Converting divides ${counted(cells, "typed value")} of ${counted(plan.values.length, "percentage input")} by 100, ` +
              `rewrites ${counted(plan.formulas.length, "formula")} and converts the thresholds of ${counted(plan.rules.length, "rule")}. ` +
              "Every revision is recalculated."}
          </p>
          {plan.formulas.length > 0 && (
            <details>
              <summary>Formulas rewritten</summary>
              <ul>{plan.formulas.map((f, i) => <li key={i}><b>{f.metric}</b> ({f.revision}): <code>{f.before}</code> → <code>{f.after}</code></li>)}</ul>
            </details>
          )}
          <ReviewList plan={plan} />
          <div style={{ display: "flex", gap: 8, marginTop: 6 }}>
            <Button variant="primary" size="sm" loading={busy} loadingLabel="Converting…" onClick={() => run(false)}>Convert</Button>
            <Button size="sm" onClick={() => setPlan(null)}>Cancel</Button>
          </div>
        </div>
      )}
      {error && <p className="mvx-admin-error" role="alert">{error}</p>}
    </div>
  );
}

function ReviewList({ plan }: { plan: PercentConversion }) {
  if (plan.review.length === 0) return null;
  return (
    <div>
      <p style={{ margin: "6px 0 2px" }}><b>Left as they are — check after converting ({plan.review.length}):</b></p>
      <ul>
        {plan.review.map((r, i) => (
          <li key={i}>
            {r.metric || r.revision ? <b>{[r.metric, r.revision ? `(${r.revision})` : ""].filter(Boolean).join(" ")}</b> : null}
            <span>{r.metric || r.revision ? `: ${r.reason}` : r.reason}</span>
            {r.formula ? <code style={{ marginLeft: 6 }}>{r.formula}</code> : null}
          </li>
        ))}
      </ul>
    </div>
  );
}

/** "1 rule", "3 rules": a count and its noun as one string, so a page translator keeps them together. */
function counted(n: number, noun: string): string {
  return `${n} ${noun}${n === 1 ? "" : "s"}`;
}
