import type { WorkflowStepDef } from "../../api/client";
import { useDemo } from "../../api/useDemo";
import { ForecastDefinitionEditor } from "./ForecastDefinitionEditor";
import { OptimisationDefinitionEditor } from "./OptimisationDefinitionEditor";
import { StepTypeIcon, Field } from "./WorkflowShared";
import { STEP_TYPE_LABELS, inputStyle } from "./workflowConstants";
import { RolePicker } from "./RolePicker";
import { Txt } from "../../ui";

const CONDITION_OPERATORS = [
  { value: "equals", label: "equals" },
  { value: "not_equals", label: "not equals" },
  { value: "greater_than", label: "greater than" },
  { value: "greater_than_or_equal", label: ">=" },
  { value: "less_than", label: "less than" },
  { value: "less_than_or_equal", label: "<=" },
  { value: "contains", label: "contains" },
  { value: "is_empty", label: "is empty" },
  { value: "is_not_empty", label: "is not empty" },
];

// ── ParallelRoutesEditor ──────────────────────────────────────────────────────
// Used by task and notification steps. Shows a list of outgoing branches;
// adding a second branch enables parallel fan-out.

function getBranches(routes: Record<string, string> | undefined): { key: string; value: string }[] {
  const r = routes ?? {};
  // Collect "next" or "branch-N" keys (not approval/condition keys).
  const special = new Set(["approve", "reject", "true", "false"]);
  return Object.entries(r)
    .filter(([k]) => !special.has(k))
    .map(([k, v]) => ({ key: k, value: v }));
}

function ParallelRoutesEditor({ step, routeOptions, onChange }: {
  step: WorkflowStepDef;
  routeOptions: { value: string; label: string }[];
  onChange: (patch: Partial<WorkflowStepDef>) => void;
}) {
  const branches = getBranches(step.routes);

  const setBranch = (idx: number, target: string) => {
    const updated = [...branches];
    updated[idx] = { ...updated[idx], value: target };
    const newRoutes: Record<string, string> = {};
    for (const b of updated) newRoutes[b.key] = b.value;
    onChange({ routes: newRoutes });
  };

  const addBranch = () => {
    const newRoutes: Record<string, string> = {};
    // If still using the simple "next" key, rename it to "branch-0" first.
    if (branches.length === 1 && branches[0].key === "next") {
      newRoutes["branch-0"] = branches[0].value;
      newRoutes["branch-1"] = "";
    } else {
      for (const b of branches) newRoutes[b.key] = b.value;
      newRoutes[`branch-${branches.length}`] = "";
    }
    onChange({ routes: newRoutes });
  };

  const removeBranch = (key: string) => {
    const remaining = branches.filter(b => b.key !== key);
    const newRoutes: Record<string, string> = {};
    if (remaining.length === 1) {
      // Simplify back to "next".
      newRoutes["next"] = remaining[0].value;
    } else {
      // Renumber to keep keys tidy.
      remaining.forEach((b, i) => { newRoutes[`branch-${i}`] = b.value; });
    }
    onChange({ routes: newRoutes });
  };

  const isParallel = branches.length > 1;

  return (
    <div>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", marginBottom: 6 }}>
        <span style={{ fontSize: 12, fontWeight: 600, color: "var(--color-text-strong)" }}>
          {isParallel ? "Parallel branches" : "Next step"}
        </span>
        <button
          onClick={addBranch}
          style={{ fontSize: 11, color: "var(--color-selected)", background: "none", border: "none", cursor: "pointer", padding: "2px 6px" }}
          title="Add parallel branch"
        >
          + parallel
        </button>
      </div>
      {branches.map((branch, idx) => (
        <div key={branch.key} style={{ display: "flex", gap: 4, alignItems: "center", marginBottom: 6 }}>
          {isParallel && (
            <span style={{ fontSize: 11, color: "var(--color-disabled)", width: 60, flexShrink: 0 }}>
              Branch {idx + 1}
            </span>
          )}
          <select
            value={branch.value}
            onChange={e => setBranch(idx, e.target.value)}
            style={{ ...inputStyle, flex: 1 }}
          >
            {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
          </select>
          {isParallel && (
            <button
              onClick={() => removeBranch(branch.key)}
              style={{ background: "none", border: "none", cursor: "pointer", color: "var(--color-disabled)", fontSize: 14, padding: "0 4px" }}
              title="Remove branch"
            >✕</button>
          )}
        </div>
      ))}
      {branches.length === 0 && (
        <select
          value=""
          onChange={e => onChange({ routes: { next: e.target.value } })}
          style={inputStyle}
        >
          {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
        </select>
      )}
    </div>
  );
}

export function StepPropertiesPanel({ step, allSteps, applicationId, revisionId, onChange, onDelete, onClose }: {
  step: WorkflowStepDef;
  allSteps: WorkflowStepDef[];
  applicationId: string;
  /** The working revision, whose grids a "Run forecast" step reads. */
  revisionId?: string;
  onChange: (patch: Partial<WorkflowStepDef>) => void;
  onDelete: () => void;
  onClose: () => void;
}) {
  const routeOptions = [
    { value: "", label: "— select —" },
    ...allSteps.filter(s => s.id !== step.id).map(s => ({ value: s.id, label: s.name })),
    { value: "end-completed", label: "End: Completed" },
    { value: "end-rejected", label: "End: Rejected" },
    { value: "end-cancelled", label: "End: Cancelled" },
  ];

  const setRoute = (key: string, val: string) => {
    onChange({ routes: { ...step.routes, [key]: val } });
  };

  const setRole = (roles: string[]) => onChange({ assignee_roles: roles });

  return (
    <div style={{ padding: "14px" }}>
      <div style={{ display: "flex", alignItems: "center", gap: 8, marginBottom: 16, paddingBottom: 12, borderBottom: "1px solid var(--color-surface-muted)" }}>
        <StepTypeIcon type={step.type} size={20} />
        <div style={{ flex: 1 }}>
          <div style={{ fontSize: 14, fontWeight: 700, color: "var(--color-text)" }}>{STEP_TYPE_LABELS[step.type]} Step</div>
          <div style={{ fontSize: 11, color: "var(--color-disabled)" }}>Configure this step</div>
        </div>
        <button
          onClick={onDelete}
          title="Delete step"
          style={{ background: "none", border: "1px solid var(--color-danger-border)", borderRadius: 6, cursor: "pointer", color: "var(--color-danger)", fontSize: 12, padding: "4px 8px" }}
        >
          Delete
        </button>
        <button
          onClick={onClose}
          title="Close panel"
          style={{ background: "none", border: "none", cursor: "pointer", color: "var(--color-disabled)", fontSize: 16, padding: "4px 6px", lineHeight: 1 }}
        >
          ✕
        </button>
      </div>

      <div style={{ display: "flex", flexDirection: "column", gap: 14 }}>
        <Field label="Step name">
          <input value={step.name} onChange={e => onChange({ name: e.target.value })} style={inputStyle} />
        </Field>
        <Field label="Instructions">
          <textarea value={step.instructions ?? ""} onChange={e => onChange({ instructions: e.target.value })} rows={3} style={{ ...inputStyle, resize: "vertical" as const }} />
        </Field>

        {(step.type === "task" || step.type === "approval") && (
          <>
            <Field label={step.type === "approval" ? "Approver roles" : "Assignee roles"}>
              <RolePicker applicationId={applicationId} value={step.assignee_roles ?? []} onChange={setRole} />
            </Field>
            <Field label="Only the person in (optional)">
              <input value={step.assignee_field ?? ""} onChange={e => onChange({ assignee_field: e.target.value || undefined })}
                placeholder="project.country.manager" style={inputStyle} aria-label="The run's field naming the step's person" />
              <div style={{ fontSize: 11, color: "var(--color-disabled)", marginTop: 4 }}>
                A path from a start field (or <i>record</i>, the run's record) through the tables' fields to a person field: <i>project.country.manager</i> gives the Senegal plan to Senegal's country manager only. They must hold a role above; otherwise, or when the field is empty, everyone of the roles gets it.
              </div>
            </Field>
            <Field label="SLA hours">
              <input
                type="number"
                value={step.sla_hours ?? ""}
                onChange={e => onChange({ sla_hours: e.target.value ? Number(e.target.value) : undefined })}
                placeholder="48"
                style={inputStyle}
              />
            </Field>
            <label style={{ display: "flex", alignItems: "center", gap: 6, fontSize: 13 }}>
              <input
                type="checkbox"
                checked={step.required_comment ?? false}
                onChange={e => onChange({ required_comment: e.target.checked })}
              />
              Require comment
            </label>
          </>
        )}

        {step.type === "task" && (
          <>
            <Field label="Completion button label">
              <input value={step.completion_label ?? ""} onChange={e => onChange({ completion_label: e.target.value })} placeholder="Complete" style={inputStyle} />
            </Field>
            <ParallelRoutesEditor step={step} routeOptions={routeOptions} onChange={onChange} />
          </>
        )}

        {step.type === "approval" && (
          <>
            <Field label="On approve →">
              <select value={step.routes?.approve ?? ""} onChange={e => setRoute("approve", e.target.value)} style={inputStyle}>
                {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
              </select>
            </Field>
            <Field label="On reject →">
              <select value={step.routes?.reject ?? ""} onChange={e => setRoute("reject", e.target.value)} style={inputStyle}>
                {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
              </select>
            </Field>
          </>
        )}

        {step.type === "condition" && (
          <>
            <div style={{ fontSize: 12, fontWeight: 600, color: "var(--color-text-quiet)", textTransform: "uppercase", letterSpacing: "0.05em" }}>Condition</div>
            <Field label="Tests">
              <select
                aria-label="Condition tests"
                value={step.condition?.formula !== undefined ? "formula" : "context"}
                onChange={e => onChange({ condition: e.target.value === "formula" ? { formula: "" } : { left: "", operator: "equals", right: "" } })}
                style={inputStyle}>
                <option value="context">A context field</option>
                <option value="formula">The model (a formula)</option>
              </select>
            </Field>
            {step.condition?.formula !== undefined ? (
              <Field label="Formula">
                <textarea
                  aria-label="Condition formula"
                  value={step.condition.formula}
                  onChange={e => onChange({ condition: { formula: e.target.value } })}
                  placeholder="e.g. ABS(company_var_pct) > variance_threshold"
                  rows={3}
                  style={{ ...inputStyle, fontFamily: "var(--font-mono, monospace)", resize: "vertical" }}
                />
                <div style={{ fontSize: 11, color: "var(--color-text-quiet)", marginTop: 4 }}>
                  Metrics are read at the workflow's members (its dimension-member fields), every other dimension at its total; context fields by name. True takes the "If true" route.
                </div>
              </Field>
            ) : (
              <>
                <Field label="Context field">
                  <input
                    value={step.condition?.left ?? ""}
                    onChange={e => onChange({ condition: { ...step.condition!, left: e.target.value } })}
                    placeholder="e.g. amount"
                    style={inputStyle}
                  />
                </Field>
                <Field label="Operator">
                  <select
                    value={step.condition?.operator ?? "equals"}
                    onChange={e => onChange({ condition: { ...step.condition!, operator: e.target.value } })}
                    style={inputStyle}>
                    {CONDITION_OPERATORS.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
                  </select>
                </Field>
                <Field label="Value">
                  <input
                    value={String(step.condition?.right ?? "")}
                    onChange={e => onChange({ condition: { ...step.condition!, right: e.target.value } })}
                    placeholder="e.g. 10000"
                    style={inputStyle}
                  />
                </Field>
              </>
            )}
            <Field label="If true →">
              <select value={step.routes?.true ?? ""} onChange={e => setRoute("true", e.target.value)} style={inputStyle}>
                {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
              </select>
            </Field>
            <Field label="If false →">
              <select value={step.routes?.false ?? ""} onChange={e => setRoute("false", e.target.value)} style={inputStyle}>
                {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
              </select>
            </Field>
          </>
        )}

        {step.type === "notification" && (
          <>
            {!step.notification && (
              <div style={{ fontSize: 12, color: "var(--color-draft)", background: "var(--color-surface)eb", border: "1px solid var(--color-warning-border)", borderRadius: 6, padding: "8px 10px" }}>
                Not configured yet — this step will complete without notifying anyone until a recipient is set below.
              </div>
            )}
            <Field label="Recipient">
              <select
                value={step.notification?.recipient_type ?? "requester"}
                onChange={e => onChange({ notification: { ...step.notification, recipient_type: e.target.value as "role" | "requester" } })}
                style={inputStyle}>
                <option value="requester">Requester</option>
                <option value="role">Specific role</option>
              </select>
            </Field>
            {(step.notification?.recipient_type ?? "requester") === "role" && (
              <Field label="Recipient role">
                <input
                  value={step.notification?.recipient_role ?? ""}
                  onChange={e => onChange({ notification: { ...step.notification!, recipient_role: e.target.value } })}
                  placeholder="e.g. finance"
                  style={inputStyle}
                />
              </Field>
            )}
            <Field label="Subject">
              <input
                value={step.notification?.subject ?? ""}
                onChange={e => onChange({ notification: { ...step.notification!, subject: e.target.value } })}
                style={inputStyle}
              />
            </Field>
            <Field label="Message">
              <textarea
                value={step.notification?.message ?? ""}
                onChange={e => onChange({ notification: { ...step.notification!, message: e.target.value } })}
                rows={3}
                style={{ ...inputStyle, resize: "vertical" as const }}
              />
            </Field>
            <ParallelRoutesEditor step={step} routeOptions={routeOptions} onChange={onChange} />
          </>
        )}

        {(step.type === "forecast" || step.type === "optimise") && (
          <ForecastStepFields step={step} revisionId={revisionId} routeOptions={routeOptions} onChange={onChange} />
        )}

        {step.type === "join" && (
          <Field label="Next step">
            <select value={step.routes?.next ?? ""} onChange={e => onChange({ routes: { ...step.routes, next: e.target.value } })} style={inputStyle}>
              {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
            </select>
          </Field>
        )}
      </div>
    </div>
  );
}

// A "Run forecast" step (stage 4 of docs/ADVISOR_FORECASTING_PLAN.md): it
// runs a forecast by itself, saves it where it says, and goes on when it is
// done, or along its failure route. A "Run optimisation" step the same way,
// its plan saved into its cells (owner, 2026-12-30). It runs as the person who started the
// run; a run no person started (a schedule, an import nobody started) runs
// it as the developer who saved the workflow last.
function ForecastStepFields({ step, revisionId, routeOptions, onChange }: {
  step: WorkflowStepDef;
  revisionId?: string;
  routeOptions: { value: string; label: string }[];
  onChange: (patch: Partial<WorkflowStepDef>) => void;
}) {
  const { data: ctx } = useDemo(revisionId, { staleTime: 60_000 });
  const rev = revisionId ?? ctx?.revision_id ?? "";
  return (
    <>
      <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>
        Runs as the person who started this run; a run no person started, as the developer who saved the workflow last. A test run {step.type === "optimise" ? "plans" : "forecasts"} but saves nothing.
        <Txt>{step.type === "optimise" ? " A run with no plan (infeasible, or none in time) goes the failed way." : ""}</Txt>
      </div>
      {step.type === "optimise"
        ? <OptimisationDefinitionEditor revisionId={rev} modelId={ctx?.model_id ?? ""} value={step.optimisation} onChange={optimisation => onChange({ optimisation })} />
        : <ForecastDefinitionEditor revisionId={rev} modelId={ctx?.model_id ?? ""} value={step.forecast} onChange={forecast => onChange({ forecast })} />}
      <Field label="When done →">
        <select value={step.routes?.done ?? ""} onChange={e => onChange({ routes: { ...step.routes, done: e.target.value } })} style={inputStyle}>
          {routeOptions.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
        </select>
      </Field>
      <Field label="If it fails →">
        <select value={step.routes?.failed ?? ""} onChange={e => {
          const routes = { ...step.routes };
          if (e.target.value) routes.failed = e.target.value; else delete routes.failed;
          onChange({ routes });
        }} style={inputStyle}>
          {routeOptions.map(o => <option key={o.value} value={o.value}>{o.value === "" ? "— the run fails, and its starter is told —" : o.label}</option>)}
        </select>
      </Field>
    </>
  );
}
