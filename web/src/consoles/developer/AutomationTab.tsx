import React, { useState } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Plus, Pause, Play, Pencil, Trash2 } from "lucide-react";
import { api, type AdvisorRuleSettings, type AutomationRule, type Execution, type ForecastDefinition, type FormDef, type GridDef, type OptimisationAutomationDefinition, type TriggerConfig, type WorkflowDefSummary , type IntegrationDef, type TriggerEventCatalogItem } from "../../api/client";
import { ForecastDefinitionEditor } from "./ForecastDefinitionEditor";
import { OptimisationDefinitionEditor } from "./OptimisationDefinitionEditor";
import { useDemo } from "../../api/useDemo";
import { SectionHeader, Button, EmptyState, StatusBadge, IconButton, Field, TextInput, Textarea, Select, Checkbox, useConfirm, type DesignTone, Txt } from "../../ui";
import { ChipPicks } from "../../ui/ChipPicks";
import { triggerTypeFromWorkflow, ruleTriggerFromWorkflow, useTriggerEvents } from "./workflowConstants";
import { useCancelRun } from "./useCancelRun";

const EXEC_STATUS_TONE: Record<string, DesignTone> = {
  completed: "success", running: "warning", failed: "danger", cancelled: "neutral",
};

type RuleState = { name: string; description: string; trigger_type: string; workflow_name: string; workflow_def_id: string; source_form_id: string; source_grid_id: string; source_integration_id: string; cron_expr: string; timezone: string; misfire_policy: string; fires_on_import: boolean; watch_fields: string[];
  /** What the rule does: start its workflow, run its forecast (stage 4) or run its optimisation (2026-12-30). */
  action: "workflow" | "forecast" | "optimise" | "advisor"; forecast?: ForecastDefinition; optimisation?: OptimisationAutomationDefinition;
  /** An investigation's settings (stage 8). */
  advisor?: AdvisorRuleSettings;
  /** A kpi_threshold's or workflow_event's settings (stage 8, G5). */
  trigger_config?: TriggerConfig };

/** The triggers whose settings are trigger_config. */
const CONFIG_TRIGGERS = new Set(["kpi_threshold", "workflow_event"]);

const WORKFLOW_EVENTS: { id: string; label: string }[] = [
  { id: "submitted", label: "a run starts" }, { id: "step_approved", label: "a step is approved" },
  { id: "step_rejected", label: "a step is rejected" }, { id: "overdue", label: "a step is past its due time" },
  { id: "completed", label: "a run completes" }, { id: "rejected", label: "a run is rejected" },
  { id: "failed", label: "a run fails" }, { id: "cancelled", label: "a run is cancelled" },
];

/** The triggers a finished forecast or optimisation fires: a rule on one starts a workflow, never another job. */
const FINISHED_TRIGGERS = new Set(["forecast_finished", "optimisation_finished"]);

// The schedule fields go to the server only for a schedule rule: a cron
// expression in the body (re)configures scheduling.
const ruleBody = (r: RuleState) => {
  const recordRule = r.trigger_type === "form_submit" || r.trigger_type === "form_approval" || r.trigger_type === "record_updated";
  // Watched fields belong to a record_updated rule only (migration 199).
  const base = { ...r, fires_on_import: recordRule ? r.fires_on_import : undefined, watch_fields: r.trigger_type === "record_updated" ? r.watch_fields : undefined };
  // A forecast rule starts no workflow; a workflow rule runs no forecast.
  const body = r.action === "forecast"
    ? { ...base, workflow_name: "", workflow_def_id: undefined, optimisation: undefined, advisor: undefined }
    : r.action === "optimise"
      ? { ...base, workflow_name: "", workflow_def_id: undefined, forecast: undefined, advisor: undefined }
      : r.action === "advisor"
        ? { ...base, workflow_name: "", workflow_def_id: undefined, forecast: undefined, optimisation: undefined }
        : { ...base, forecast: undefined, optimisation: undefined, advisor: undefined };
  const withConfig = CONFIG_TRIGGERS.has(r.trigger_type) ? body : { ...body, trigger_config: undefined };
  return r.trigger_type === "schedule" ? withConfig : { ...withConfig, cron_expr: undefined, timezone: undefined, misfire_policy: undefined };
};

const ruleReady = (r: RuleState) => !!r.name && (r.action === "forecast" ? !!r.forecast?.grid_id && r.forecast.forecast.metric_ids.length === 1
  : r.action === "optimise" ? !!r.optimisation?.grid_id && !!r.optimisation.definition.decision.metric_id && !!r.optimisation.definition.solver
  : r.action === "advisor" ? (r.advisor?.role_ids.length ?? 0) > 0 && !!r.advisor?.brief.trim()
  : !!r.workflow_name)
  && (r.trigger_type !== "schedule" || !!r.cron_expr);

export function AutomationTab({ revisionId }: { revisionId?: string } = {}) {
  const qc = useQueryClient();
  const empty: RuleState = { name: "", description: "", trigger_type: "manual", workflow_name: "", workflow_def_id: "", source_form_id: "", source_grid_id: "", source_integration_id: "", cron_expr: "", timezone: "UTC", misfire_policy: "skip", fires_on_import: true, watch_fields: [], action: "workflow" };
  const [showCreate, setShowCreate] = useState(false);
  const [newRule, setNewRule] = useState<RuleState>(empty);
  const [editId, setEditId] = useState<string | null>(null);
  const [editRule, setEditRule] = useState<RuleState>(empty);

  const { data: demoCtx } = useDemo(revisionId, { staleTime: 60_000 });
  const appId = demoCtx?.app_id ?? "";
  const modelId = demoCtx?.model_id ?? "";
  const editorRevision = revisionId ?? demoCtx?.revision_id ?? "";

  // Everything here belongs to the working revision, like the other Build
  // tabs: without it the server fell back to the default model's live
  // revision, so rules (and the workflows, forms, grids and integrations a
  // rule can point at) came from a different model than the one being built.
  const { data: rules = [] } = useQuery({ queryKey: ["automation-rules", revisionId], queryFn: () => api.listAutomationRules(revisionId) });
  const { data: workflows = [] } = useQuery({
    queryKey: ["dev-workflows", appId, revisionId],
    queryFn: () => api.listWorkflowDefs(appId, revisionId),
    enabled: !!appId,
  });
  const { data: forms = [] } = useQuery({ queryKey: ["forms", revisionId], queryFn: () => api.listForms(revisionId) });
  const { data: grids = [] } = useQuery({ queryKey: ["dev-grids", revisionId], queryFn: () => api.listGrids(revisionId) });
  const { data: integrations = [] } = useQuery({ queryKey: ["integrations", revisionId], queryFn: () => api.listIntegrations(revisionId) });
  // The business roles an AI Advisor rule investigates for, by name.
  const { data: baRoles = [] } = useQuery({ queryKey: ["ba-roles"], queryFn: api.listBARoles });
  // Names the one form or integration a per-source workflow starts on.
  const { data: triggerCatalog } = useTriggerEvents(appId, revisionId);
  const { data: executions = [] } = useQuery({
    queryKey: ["executions"], queryFn: api.listExecutions, refetchInterval: 8_000,
  });

  const createRule = useMutation({
    mutationFn: () => api.createAutomationRule(ruleBody(newRule), revisionId),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["automation-rules"] });
      setNewRule(empty);
      setShowCreate(false);
    },
  });
  const updateRule = useMutation({
    mutationFn: () => api.updateAutomationRule(editId!, ruleBody(editRule)),
    onSuccess: () => { qc.invalidateQueries({ queryKey: ["automation-rules"] }); setEditId(null); },
  });
  const deleteRule = useMutation({
    mutationFn: (ruleId: string) => api.deleteAutomationRule(ruleId),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["automation-rules"] }),
  });
  const toggleEnabled = useMutation({
    mutationFn: ({ ruleId, enabled }: { ruleId: string; enabled: boolean }) =>
      api.updateAutomationRule(ruleId, { enabled }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["automation-rules"] }),
  });
  const trigger = useMutation({
    mutationFn: (ruleId: string) => api.triggerRule(ruleId),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["executions"] }),
  });
  const { confirm, confirmElement } = useConfirm();
  const cancelRun = useCancelRun();

  const startEdit = (r: AutomationRule) => {
    setEditId(r.id);
    setEditRule({ name: r.name, description: r.description, trigger_type: r.trigger_type, workflow_name: r.workflow_name, workflow_def_id: r.workflow_def_id ?? "", source_form_id: r.source_form_id ?? "", source_grid_id: r.source_grid_id ?? "", source_integration_id: r.source_integration_id ?? "", cron_expr: r.cron_expr ?? "", timezone: r.timezone || "UTC", misfire_policy: r.misfire_policy || "skip", fires_on_import: r.fires_on_import ?? true , watch_fields: r.watch_fields ?? [],
      action: r.action ?? "workflow", forecast: r.forecast, optimisation: r.optimisation, advisor: r.advisor, trigger_config: r.trigger_config });
  };

  // Find workflow summary for a rule, matching by name (legacy) or id
  const workflowFor = (rule: AutomationRule) =>
    workflows.find(w => w.id === rule.workflow_def_id || w.name === rule.workflow_name);

  return (
    <div>
      <div style={{ marginBottom: 32 }}>
        <SectionHeader
          title="Automation Rules"
          actions={
            <Button leadingIcon={showCreate ? undefined : <Plus size={14} />} onClick={() => setShowCreate((v) => !v)}>
              {showCreate ? "Cancel" : "New rule"}
            </Button>
          }
        />

        {showCreate && (
          <div className="mvx-panel" style={{ padding: 20, marginBottom: 16 }}>
            <RuleForm rule={newRule} onChange={setNewRule} workflows={workflows} forms={forms} grids={grids} integrations={integrations} catalog={triggerCatalog} revisionId={editorRevision} modelId={modelId} />
            <Button
              variant="primary"
              style={{ marginTop: 12 }}
              disabled={!ruleReady(newRule)}
              loading={createRule.isPending}
              loadingLabel="Creating…"
              onClick={() => createRule.mutate()}
            >
              Create rule
            </Button>
            {createRule.isError && <p className="mvx-admin-error" style={{ marginTop: 8 }}>{(createRule.error as Error).message}</p>}
          </div>
        )}

        {(rules as AutomationRule[]).length === 0 ? (
          <EmptyState label="No triggers yet." />
        ) : (
          <div style={{ display: "flex", flexDirection: "column", gap: 10 }}>
            {(rules as AutomationRule[]).map((rule) => editId === rule.id ? (
              <div key={rule.id} className="mvx-panel" style={{ padding: 16, borderColor: "var(--color-brand-200)" }}>
                <RuleForm rule={editRule} onChange={setEditRule} workflows={workflows} forms={forms} grids={grids} integrations={integrations} catalog={triggerCatalog} revisionId={editorRevision} modelId={modelId} />
                <div className="mvx-admin-inline-form" style={{ marginTop: 12 }}>
                  <Button variant="primary" disabled={!ruleReady(editRule)} loading={updateRule.isPending} loadingLabel="Saving…" onClick={() => updateRule.mutate()}>
                    Save
                  </Button>
                  <Button onClick={() => setEditId(null)}>Cancel</Button>
                </div>
                {updateRule.isError && <p className="mvx-admin-error" style={{ marginTop: 8 }}>{(updateRule.error as Error).message}</p>}
              </div>
            ) : (
              <div key={rule.id} className="mvx-admin-object" style={{ padding: "12px 16px", display: "flex", alignItems: "center", gap: 16, opacity: rule.enabled ? 1 : 0.7 }}>
                <div style={{ flex: 1 }}>
                  <div style={{ display: "flex", alignItems: "center", gap: 8 }}>
                    <span style={{ fontWeight: 600, fontSize: 13 }}>{rule.name}</span>
                    {!rule.enabled && <StatusBadge>Disabled</StatusBadge>}
                  </div>
                  <div className="mvx-admin-muted" style={{ marginTop: 2, display: "flex", alignItems: "center", gap: 6, flexWrap: "wrap" }}>
                    <StatusBadge>{rule.trigger_type}</StatusBadge>
                    {rule.source_form_id && (() => { const f = forms.find(x => x.id === rule.source_form_id); return f ? <StatusBadge tone="success">table: {f.label || f.name}</StatusBadge> : null; })()}
                    {rule.trigger_type === "schedule" && rule.cron_expr && (
                      <StatusBadge tone="info">{rule.cron_expr} ({rule.timezone || "UTC"})</StatusBadge>
                    )}
                    {rule.trigger_type === "schedule" && rule.next_fire_at && (
                      <span>next {new Date(rule.next_fire_at).toLocaleString()}</span>
                    )}
                    {rule.source_grid_id && (() => { const g = grids.find(x => x.id === rule.source_grid_id); return g ? <StatusBadge tone="info">grid: {g.name}</StatusBadge> : null; })()}
                    <span>→</span>
                    {rule.action === "forecast" ? (() => {
                      const g = grids.find(x => x.id === rule.forecast?.grid_id);
                      const save = rule.forecast?.save;
                      const dest = save ? rule.forecast?.forecast.destinations[save.destination]?.label : undefined;
                      return <span style={{ fontWeight: 500, color: "var(--color-text)" }}>
                        Runs a forecast<Txt>{g ? ` from ${g.name}` : ""}</Txt><Txt>{dest ? `, saved into ${dest}` : ", kept on the run"}</Txt>
                      </span>;
                    })() : rule.action === "optimise" ? (() => {
                      const g = grids.find(x => x.id === rule.optimisation?.grid_id);
                      return <span style={{ fontWeight: 500, color: "var(--color-text)" }}>
                        Runs an optimisation<Txt>{g ? ` on ${g.name}` : ""}</Txt><Txt>{rule.optimisation?.save ? ", the plan saved into its cells" : ", kept on the run"}</Txt>
                      </span>;
                    })() : rule.action === "advisor" ? (() => {
                      // An investigation names no workflow: it showed as
                      // "workflow not found" (found making demo video 13).
                      const names = (rule.advisor?.role_ids ?? []).map(id => baRoles.find(r => r.id === id)?.name ?? "a role");
                      return <span style={{ fontWeight: 500, color: "var(--color-text)" }}>
                        The AI Advisor investigates for {names.length ? names.join(", ") : "nobody yet"}
                        <Txt>{rule.advisor?.research ? ", with web research" : ""}</Txt><Txt>{rule.advisor?.notify ? ", and may tell them" : ""}</Txt>
                      </span>;
                    })() : <span style={{ fontWeight: 500, color: "var(--color-text)" }}>{rule.workflow_name}</span>}
                    {rule.action !== "forecast" && rule.action !== "optimise" && rule.action !== "advisor" && (() => {
                      const wf = workflowFor(rule);
                      if (!wf) return <StatusBadge tone="danger">workflow not found</StatusBadge>;
                      if (wf.status === "archived") return <StatusBadge tone="warning">archived</StatusBadge>;
                      if (wf.status === "draft") return <StatusBadge tone="draft">draft</StatusBadge>;
                      if (wf.status === "published") return <StatusBadge tone="live">published</StatusBadge>;
                      return null;
                    })()}
                    {rule.description && <span>· {rule.description}</span>}
                  </div>
                </div>
                <div style={{ display: "flex", gap: 6, alignItems: "center" }}>
                  {rule.trigger_type === "manual" && (
                    <Button
                      variant="primary"
                      size="sm"
                      disabled={trigger.isPending || !rule.enabled}
                      title={!rule.enabled ? "Enable the trigger first" : "Starts a real, live workflow instance right now — same as a user pressing the button on their dashboard"}
                      onClick={() => confirm({
                        title: "Fire this trigger?",
                        body: rule.action === "forecast"
                          ? "This runs the forecast now, as you, and saves its result where the rule says once it ends, as a dashboard button pressed by you would. This is not a dry run."
                          : rule.action === "optimise"
                          ? "This runs the optimisation now, as you, and saves its plan into its cells once it ends if the rule says so, as a dashboard button pressed by you would. This is not a dry run."
                          : `This starts a real, live instance of "${rule.workflow_name}" immediately — it will appear in the assigned approver's Workflow inbox exactly as if a user had triggered it themselves. This is not a dry run.`,
                        confirmLabel: "Start it",
                        onConfirm: () => trigger.mutate(rule.id),
                      })}
                    >
                      Trigger
                    </Button>
                  )}
                  <IconButton
                    aria-label={rule.enabled ? `Disable rule ${rule.name}` : `Enable rule ${rule.name}`}
                    title={rule.enabled
                      ? "Disable — stops this trigger from firing (manually or on its event) until re-enabled. Does not delete the rule or affect instances already running."
                      : "Enable — lets this trigger fire again"}
                    disabled={toggleEnabled.isPending}
                    onClick={() => {
                      if (!rule.enabled) {
                        toggleEnabled.mutate({ ruleId: rule.id, enabled: true });
                        return;
                      }
                      confirm({
                        title: "Disable this trigger?",
                        body: `"${rule.name}" will stop firing — the "Trigger" button and any event it listens for (e.g. a record submitted) will no longer start "${rule.workflow_name}". The rule itself, the workflow, and any already-running instances are unaffected. You can re-enable it anytime.`,
                        confirmLabel: "Disable",
                        onConfirm: () => toggleEnabled.mutate({ ruleId: rule.id, enabled: false }),
                      });
                    }}
                  >
                    {rule.enabled ? <Pause size={14} /> : <Play size={14} />}
                  </IconButton>
                  <IconButton aria-label={`Edit rule ${rule.name}`} title="Edit" onClick={() => startEdit(rule)}>
                    <Pencil size={14} />
                  </IconButton>
                  <IconButton
                    aria-label={`Delete rule ${rule.name}`}
                    title="Delete"
                    danger
                    onClick={() => confirm({ title: "Delete rule?", body: `This removes "${rule.name}" and stops any future triggers.`, confirmLabel: "Delete rule", onConfirm: () => deleteRule.mutate(rule.id) })}
                  >
                    <Trash2 size={14} />
                  </IconButton>
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      <div>
        <SectionHeader title="Execution Log" />
        {(executions as Execution[]).length === 0 ? (
          <EmptyState label="No executions yet. Trigger a rule above." />
        ) : (
          <div className="mvx-table-wrap">
            <table className="mvx-table mvx-table--compact">
              <thead>
                <tr>
                  <th>ID</th><th>Status</th><th>Instance</th><th>Started</th><th aria-label="Actions" />
                </tr>
              </thead>
              <tbody>
                {(executions as Execution[]).map((e) => (
                  <tr key={e.id}>
                    <td className="mvx-admin-mono mvx-admin-muted">{e.id.slice(0, 8)}</td>
                    <td>
                      <StatusBadge tone={EXEC_STATUS_TONE[e.status] ?? "neutral"}>{e.status}</StatusBadge>
                    </td>
                    <td className="mvx-admin-mono mvx-admin-muted">
                      {e.instance_id ? e.instance_id.slice(0, 8) : e.service_job_id
                        ? `${(rules as AutomationRule[]).find(r => r.id === e.rule_id)?.action === "optimise" ? "optimisation" : "forecast"} ${e.service_job_id.slice(0, 8)}` : "—"}
                      {e.error && <div style={{ fontFamily: "inherit", whiteSpace: "normal" }}>{e.error}</div>}
                    </td>
                    <td className="mvx-admin-muted">{new Date(e.started_at).toLocaleString()}</td>
                    <td style={{ textAlign: "right" }}>
                      {e.status === "running" && e.instance_id && (
                        <Button size="sm" variant="ghost" disabled={cancelRun.pending}
                          aria-label={`Cancel run ${e.id.slice(0, 8)}`} onClick={() => cancelRun.askCancel(e.instance_id!, e.id.slice(0, 8))}>
                          Cancel
                        </Button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {cancelRun.error && <p className="mvx-admin-error">{cancelRun.error}</p>}
      </div>
      {confirmElement}
      {cancelRun.confirmElement}
    </div>
  );
}

function RuleForm({
  rule, onChange, workflows, forms, grids, integrations, catalog, revisionId, modelId }: {
  rule: RuleState;
  onChange: (r: RuleState) => void;
  workflows: WorkflowDefSummary[];
  forms: FormDef[];
  grids: GridDef[];
  integrations: IntegrationDef[];
  catalog?: TriggerEventCatalogItem[];
  revisionId: string;
  modelId: string;
}) {
  // A rule that runs a job of its own (a forecast or an optimisation)
  // starts no workflow.
  const forecasts = rule.action === "forecast" || rule.action === "optimise" || rule.action === "advisor";
  const published = workflows.filter(w => w.status === "published");
  const others = workflows.filter(w => w.status !== "published");
  const needsForm = rule.trigger_type === "form_submit" || rule.trigger_type === "form_approval" || rule.trigger_type === "record_updated";
  const watchForm = rule.trigger_type === "record_updated" ? forms.find(f => f.id === rule.source_form_id) : undefined;
  const needsGrid = rule.trigger_type === "grid_change" || FINISHED_TRIGGERS.has(rule.trigger_type);
  const needsIntegration = rule.trigger_type === "integration_completed" || rule.trigger_type === "integration_failed";
  const isSchedule = rule.trigger_type === "schedule";

  const handleWorkflowSelect = (e: React.ChangeEvent<HTMLSelectElement>) => {
    const wf = workflows.find(w => w.id === e.target.value);
    // A per-form or per-integration workflow also fixes the source it
    // starts on; left empty, the rule would fire for every form or import.
    const derived = wf ? ruleTriggerFromWorkflow(wf.trigger_event, catalog) : undefined;
    onChange({
      ...rule,
      workflow_def_id: e.target.value,
      workflow_name: wf?.name ?? "",
      trigger_type: derived ? derived.trigger_type : rule.trigger_type,
      source_form_id: derived?.source_form_id ?? "",
      source_grid_id: derived?.source_grid_id ?? "",
      source_integration_id: derived?.source_integration_id ?? "",
    });
  };
  // An event workflow fixes the trigger type. A manual workflow can be
  // started by hand or on a schedule, so the choice stays open between those.
  const selectedWorkflow = workflows.find(w => w.id === rule.workflow_def_id);
  const manualWorkflow = !selectedWorkflow || triggerTypeFromWorkflow(selectedWorkflow.trigger_event) === "manual";
  const workflowLocked = !forecasts && !!rule.workflow_def_id && !manualWorkflow;
  const onlyManualOrSchedule = !forecasts && !!rule.workflow_def_id && manualWorkflow;

  return (
    <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
      <Field label="Name">
        <TextInput value={rule.name} placeholder="rule_name"
          onChange={(e) => onChange({ ...rule, name: e.target.value })} />
      </Field>
      <Field label="What it does" description={rule.action === "advisor"
        ? "Each person of the chosen roles gets an investigation of their own, run as them; nobody who cannot see what fired it."
        : forecasts ? "Runs as the person whose action fired it (a button, an import, a change); a schedule's as the developer who saved the rule last." : undefined}>
        <Select value={rule.action} onChange={e => onChange({ ...rule, action: e.target.value as RuleState["action"],
          trigger_type: e.target.value !== "workflow" && FINISHED_TRIGGERS.has(rule.trigger_type) ? "manual" : rule.trigger_type })}>
          <option value="workflow">Start a workflow</option>
          <option value="forecast">Run a forecast</option>
          <option value="optimise">Run an optimisation</option>
          <option value="advisor">Ask the AI Advisor to investigate</option>
        </Select>
      </Field>
      {!forecasts && <Field
        label="Workflow"
        description={workflows.length === 0 ? "No workflows yet — create one in the Workflows tab." : undefined}
      >
        {workflows.length > 0 ? (
          <Select value={rule.workflow_def_id || rule.workflow_name} onChange={handleWorkflowSelect}>
            <option value="">— select workflow —</option>
            {published.length > 0 && (
              <optgroup label="Published">
                {published.map(w => <option key={w.id} value={w.id}>{w.name} ({w.step_count} steps)</option>)}
              </optgroup>
            )}
            {others.length > 0 && (
              <optgroup label="Draft / Other">
                {others.map(w => <option key={w.id} value={w.id}>{w.name} [{w.status}]</option>)}
              </optgroup>
            )}
          </Select>
        ) : (
          <TextInput value={rule.workflow_name} placeholder="Workflow name"
            onChange={(e) => onChange({ ...rule, workflow_name: e.target.value })} />
        )}
      </Field>}
      <Field
        label="Trigger type"
        description={workflowLocked ? "Set by the workflow's trigger event." : onlyManualOrSchedule ? "A manual workflow runs by hand or on a schedule." : undefined}
      >
        <Select value={rule.trigger_type}
          onChange={(e) => onChange({ ...rule, trigger_type: e.target.value, source_form_id: "", source_grid_id: "", source_integration_id: "" })}
          disabled={workflowLocked}
          title={workflowLocked ? "Derived from the workflow's trigger event" : undefined}>
          <option value="manual">manual — trigger manually</option>
          <option value="schedule">schedule — on a cron schedule</option>
          {!onlyManualOrSchedule && <>
            <option value="form_submit">form_submit — a record is submitted (saved, in a table without a status field)</option>
            <option value="form_approval">form_approval — a record is approved</option>
            <option value="record_updated">record_updated — a record changes</option>
            <option value="grid_change">grid_change — on cell writeback</option>
            {!forecasts && <option value="forecast_finished">forecast_finished — a forecast automation started ended</option>}
            {!forecasts && <option value="optimisation_finished">optimisation_finished — an optimisation automation started ended</option>}
            <option value="kpi_threshold">kpi_threshold — a metric crosses a threshold</option>
            <option value="workflow_event">workflow_event — a workflow's run starts, is decided, is late or ends</option>
            <option value="integration_completed">integration_completed — an integration run finished</option>
            <option value="integration_failed">integration_failed — an integration run failed</option>
            <option value="api">api — external HTTP trigger</option>
          </>}
        </Select>
      </Field>
      {isSchedule && <>
        <ScheduleField value={rule.cron_expr} onChange={cron_expr => onChange({ ...rule, cron_expr })} />
        <Field label="Time zone" description="IANA name, e.g. Europe/Paris">
          <TextInput value={rule.timezone} placeholder="UTC"
            onChange={(e) => onChange({ ...rule, timezone: e.target.value })} />
        </Field>
        <Field label="Missed run" description="What happens to a run the scheduler was down for">
          <Select value={rule.misfire_policy} onChange={(e) => onChange({ ...rule, misfire_policy: e.target.value })}>
            <option value="skip">skip it and wait for the next one</option>
            <option value="fire_now">run it once as soon as possible</option>
          </Select>
        </Field>
      </>}
      {rule.trigger_type === "kpi_threshold" && (
        <KPIThresholdFields value={rule.trigger_config} onChange={trigger_config => onChange({ ...rule, trigger_config })} revisionId={revisionId} />
      )}
      {rule.trigger_type === "workflow_event" && (
        <WorkflowEventFields value={rule.trigger_config} workflows={workflows} onChange={trigger_config => onChange({ ...rule, trigger_config })} />
      )}
      {needsForm && (
        <Field label="Source table" description="optional — leave blank for any table">
          <Select value={rule.source_form_id} onChange={(e) => onChange({ ...rule, source_form_id: e.target.value })}>
            <option value="">— any table —</option>
            {forms.map(f => <option key={f.id} value={f.id}>{f.label || f.name}</option>)}
          </Select>
        </Field>
      )}
      {watchForm && (
        <Field label="Only when one of these changes" description="none ticked: any change of the record">
          <div style={{ display: "flex", flexWrap: "wrap", gap: "4px 16px" }}>
            {[{ name: "status", label: "Status" }, ...(watchForm.fields ?? []).map(f => ({ name: f.name, label: f.label || f.name }))].map(f => (
              <Checkbox key={f.name} label={f.label}
                checked={rule.watch_fields.includes(f.name)}
                onChange={(e) => onChange({ ...rule, watch_fields: e.target.checked ? [...rule.watch_fields, f.name] : rule.watch_fields.filter(x => x !== f.name) })} />
            ))}
          </div>
        </Field>
      )}
      {needsForm && (
        <Checkbox
          label="Also for records a file import creates (switch off to load existing records without starting a workflow for each)"
          checked={rule.fires_on_import}
          onChange={(e) => onChange({ ...rule, fires_on_import: e.target.checked })}
        />
      )}
      {needsGrid && (
        <Field label="Source grid" description="optional — leave blank for any grid">
          <Select value={rule.source_grid_id} onChange={(e) => onChange({ ...rule, source_grid_id: e.target.value })}>
            <option value="">— any grid —</option>
            {grids.map(g => <option key={g.id} value={g.id}>{g.name}</option>)}
          </Select>
        </Field>
      )}
      {needsIntegration && (
        <Field label="Source integration" description="optional — leave blank for any integration">
          <Select value={rule.source_integration_id} onChange={(e) => onChange({ ...rule, source_integration_id: e.target.value })}>
            <option value="">— any integration —</option>
            {integrations.map(i => <option key={i.id} value={i.id}>{i.name}</option>)}
          </Select>
        </Field>
      )}
      <Field label="Description" style={{ gridColumn: needsForm || needsGrid || needsIntegration ? "1 / -1" : undefined }}>
        <TextInput value={rule.description} placeholder="What this rule does"
          onChange={(e) => onChange({ ...rule, description: e.target.value })} />
      </Field>
      {rule.action === "forecast" && (
        <div style={{ gridColumn: "1 / -1" }}>
          <div className="mvx-prop-section">The forecast</div>
          <ForecastDefinitionEditor revisionId={revisionId} modelId={modelId} value={rule.forecast} onChange={forecast => onChange({ ...rule, forecast })} />
        </div>
      )}
      {rule.action === "advisor" && (
        <div style={{ gridColumn: "1 / -1" }}>
          <div className="mvx-prop-section">The investigation</div>
          <AdvisorRuleEditor value={rule.advisor} onChange={advisor => onChange({ ...rule, advisor })} modelId={modelId} />
        </div>
      )}
      {rule.action === "optimise" && (
        <div style={{ gridColumn: "1 / -1" }}>
          <div className="mvx-prop-section">The optimisation</div>
          <OptimisationDefinitionEditor revisionId={revisionId} modelId={modelId} value={rule.optimisation} onChange={optimisation => onChange({ ...rule, optimisation })} />
        </div>
      )}
    </div>
  );
}

/** A KPI threshold (stage 8, G5): a metric for a slice against a threshold; fires when the comparison becomes true. */
function KPIThresholdFields({ value, onChange, revisionId }: { value?: TriggerConfig; onChange: (v: TriggerConfig) => void; revisionId: string }) {
  const v: TriggerConfig = { slice: [], comparison: ">", threshold: 0, cooldown_minutes: 60, ...value };
  const metrics = useQuery({ queryKey: ["rule-kpi-metrics", revisionId], queryFn: () => api.getMetrics(revisionId || undefined) });
  const dims = useQuery({ queryKey: ["rule-kpi-dims", revisionId], queryFn: () => api.getDimensions() });
  const slice = v.slice ?? [];
  const setSlice = (next: { dimension_id: string; code: string }[]) => onChange({ ...v, slice: next });
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
      <Field label="Metric">
        <Select value={v.metric_id ?? ""} onChange={e => onChange({ ...v, metric_id: e.target.value })}>
          <option value="">— choose —</option>
          {(metrics.data ?? []).map(m => <option key={m.id} value={m.id}>{m.label || m.name}</option>)}
        </Select>
      </Field>
      <Field label="For" description="members of some dimensions; none: the metric's total">
        <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
          {slice.map((s, i) => {
            const dim = (dims.data ?? []).find(d => d.id === s.dimension_id);
            return (
              <div key={i} style={{ display: "flex", gap: 6, alignItems: "center" }}>
                <Select value={s.dimension_id} style={{ width: 200 }} aria-label="Dimension"
                  onChange={e => setSlice(slice.map((x, j) => j === i ? { dimension_id: e.target.value, code: "" } : x))}>
                  {(dims.data ?? []).map(d => <option key={d.id} value={d.id}>{d.name}</option>)}
                </Select>
                <Select value={s.code} style={{ width: 220 }} aria-label="Member"
                  onChange={e => setSlice(slice.map((x, j) => j === i ? { ...x, code: e.target.value } : x))}>
                  <option value="">— choose —</option>
                  {(dim?.members ?? []).map(m => <option key={m.code} value={m.code}>{m.label || m.code}</option>)}
                </Select>
                <Button size="sm" variant="ghost" onClick={() => setSlice(slice.filter((_, j) => j !== i))}>Remove</Button>
              </div>
            );
          })}
          {(dims.data ?? []).length > 0 && (
            <div><Button size="sm" variant="ghost" onClick={() => setSlice([...slice, { dimension_id: dims.data![0].id, code: "" }])}><Plus size={13} /> Add a member</Button></div>
          )}
        </div>
      </Field>
      <div style={{ display: "flex", gap: 8, alignItems: "flex-end", flexWrap: "wrap" }}>
        <Field label="Is">
          <Select value={v.comparison} style={{ width: 120 }} onChange={e => onChange({ ...v, comparison: e.target.value as TriggerConfig["comparison"] })}>
            <option value=">">above</option><option value=">=">at or above</option>
            <option value="<">below</option><option value="<=">at or below</option>
          </Select>
        </Field>
        <Field label="Threshold">
          <TextInput type="number" value={String(v.threshold ?? 0)} style={{ width: 160 }} onChange={e => onChange({ ...v, threshold: Number(e.target.value) })} />
        </Field>
        <Field label="Not again for (minutes)">
          <TextInput type="number" value={String(v.cooldown_minutes ?? 60)} style={{ width: 120 }} onChange={e => onChange({ ...v, cooldown_minutes: Number(e.target.value) })} />
        </Field>
      </div>
    </div>
  );
}

/** A workflow event (stage 8, G5): which workflow, and which of its events. */
function WorkflowEventFields({ value, workflows, onChange }: { value?: TriggerConfig; workflows: WorkflowDefSummary[]; onChange: (v: TriggerConfig) => void }) {
  const v: TriggerConfig = { events: [], ...value };
  const events = v.events ?? [];
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
      <Field label="Workflow" description="optional — leave blank for any workflow">
        <Select value={v.workflow_def_id ?? ""} onChange={e => onChange({ ...v, workflow_def_id: e.target.value })}>
          <option value="">— any workflow —</option>
          {workflows.map(w => <option key={w.id} value={w.id}>{w.name}</option>)}
        </Select>
      </Field>
      <Field label="When" description="none ticked: any of them">
        <div style={{ display: "flex", flexWrap: "wrap", gap: "4px 16px" }}>
          {WORKFLOW_EVENTS.map(e => (
            <Checkbox key={e.id} label={e.label} checked={events.includes(e.id)}
              onChange={ev => onChange({ ...v, events: ev.target.checked ? [...events, e.id] : events.filter(x => x !== e.id) })} />
          ))}
        </div>
      </Field>
    </div>
  );
}

/** An investigation's settings (stage 8): whom it is for, what to look into, and whether it may research and notify. */
function AdvisorRuleEditor({ value, onChange, modelId }: { value?: AdvisorRuleSettings; onChange: (v: AdvisorRuleSettings) => void; modelId: string }) {
  const v = value ?? { role_ids: [], brief: "", research: false, notify: true };
  const roles = useQuery({ queryKey: ["ba-roles"], queryFn: api.listBARoles });
  const settings = useQuery({ queryKey: ["advisor-settings", modelId], queryFn: () => api.getAdvisorSettings(modelId), enabled: !!modelId });
  const key = useQuery({ queryKey: ["advisor-key", modelId], queryFn: () => api.getDeveloperAdvisorKey(modelId), enabled: !!modelId && v.research });
  const keyProvider = key.data?.in_use?.source && key.data.in_use.source !== "none" ? key.data.in_use.provider : "";
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
      <Field label="For the people of these roles" description="Each gets an investigation of their own, judged for them.">
        <ChipPicks ariaLabel="Roles" searchable
          items={(roles.data ?? []).map(r => ({ id: r.id, label: r.name, text: r.name }))}
          isOn={id => v.role_ids.includes(id)}
          set={(ids, on) => onChange({ ...v, role_ids: on ? [...new Set([...v.role_ids, ...ids])] : v.role_ids.filter(id => !ids.includes(id)) })} />
      </Field>
      <Field label="What to look into">
        <Textarea rows={3} maxLength={2000} aria-label="Brief" value={v.brief} placeholder="For example: tell them if demand for their products moved materially."
          onChange={e => onChange({ ...v, brief: e.target.value })} />
      </Field>
      <Checkbox label="May notify them of what is material" checked={v.notify} onChange={e => onChange({ ...v, notify: e.target.checked })} />
      {v.notify && settings.data && !settings.data.notify_enabled && (
        <span className="mvx-admin-muted" style={{ fontSize: 13 }}>Notifications are off in this model: turn them on in AI Advisor.</span>
      )}
      <Checkbox label="May search the web for market events (research)" checked={v.research} onChange={e => onChange({ ...v, research: e.target.checked })} />
      {v.research && keyProvider && keyProvider !== "openai" && (
        <span className="mvx-admin-muted" style={{ fontSize: 13 }}>Research uses OpenAI's web search; the AI Advisor's key here is {keyProvider}'s, so these investigations will not search.</span>
      )}
      <Checkbox label="Follow-up: only for people with open findings, decisions or follow-ups, and about them" checked={!!v.follow_up}
        onChange={e => onChange({ ...v, follow_up: e.target.checked })} />
    </div>
  );
}

/** A schedule: a cron expression, or the Nth working day of each month at a time ("workday N HH:MM", Monday to Friday). */
function ScheduleField({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  const m = /^workday\s+(\d{1,2})\s+(\d{1,2}):(\d{2})$/i.exec(value.trim());
  const workday = !!m || /^workday/i.test(value.trim());
  const day = m ? Number(m[1]) : 5;
  const time = m ? `${m[2].padStart(2, "0")}:${m[3]}` : "08:00";
  return (
    <>
      <Field label="Runs">
        <Select value={workday ? "workday" : "cron"} onChange={e => onChange(e.target.value === "workday" ? `workday ${day} ${time}` : "")}>
          <option value="cron">On a cron expression</option>
          <option value="workday">On a working day of each month (Monday to Friday)</option>
        </Select>
      </Field>
      {workday ? (
        <div style={{ display: "flex", gap: 8 }}>
          <Field label="Working day" description="1 to 20: the 5th is the fifth working day of the month.">
            <TextInput type="number" min={1} max={20} value={String(day)} onChange={e => onChange(`workday ${Math.max(1, Math.min(20, Number(e.target.value) || 1))} ${time}`)} />
          </Field>
          <Field label="At">
            <TextInput type="time" value={time} onChange={e => onChange(`workday ${day} ${e.target.value || "08:00"}`)} />
          </Field>
        </div>
      ) : (
        <Field label="Cron expression" description="minute hour day-of-month month day-of-week, e.g. 0 6 * * 1 for Mondays at 06:00">
          <TextInput value={value} placeholder="0 6 * * 1" className="mvx-admin-mono" onChange={e => onChange(e.target.value)} />
        </Field>
      )}
    </>
  );
}
