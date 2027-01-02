import { DescriptionEditor } from "../DescriptionEditor";
import React, { useState, useEffect, useMemo } from "react";
import { groupTick } from "../../ui/rangeTicks";
import { useCellPaste, pasteHint } from "../../ui/cellPaste";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, Plus, Pencil, Trash2, X } from "lucide-react";
import { api, type Task, type HistoryInstance, type BARole, type BARoleModelUse, type BARoleRenamedIn, type BAUser, type BAAvailableItem, type UserAccessRule } from "../../api/client";
import { TaskContextSummary } from "../TaskContextSummary";
import { invalidateModelData } from "../modelDataQueries";
import { WorkflowStepActions } from "../WorkflowStepActions";
import { useReopenRun } from "../useReopenRun";
import { useWorkflowHistory } from "../useWorkflowHistory";
import { HistoryRunMeta } from "../HistoryRunMeta";
import { useDateFormat } from "../dateFormat";
import { momentDate, momentDateTime } from "../dateSerial";
import {
  Button,
  Field,
  IconButton,
  TextInput,
  Select,
  Checkbox,
  StatusBadge,
  LoadingState,
  EmptyState,
  Toolbar,
  ToolbarGroup,
  SearchInput,
  UnsavedChangesBar,
  CollapseToggle,
  useExpanded,
  useUnsavedGuard,
  useConfirm,
  type DesignTone,
  Txt,
} from "../../ui";
import { taskSearchText, matchesAllWords, TASK_SEARCH_PLACEHOLDER } from "../business/taskSearch";

// ── Workflow Inbox ─────────────────────────────────────────────────────────────

export function WorkflowInbox() {
  const qc = useQueryClient();
  const dateFormat = useDateFormat();
  const { data: tasks = [], isLoading } = useQuery({
    queryKey: ["tasks"],
    queryFn: api.getTasks,
    refetchInterval: 10_000,
  });

  const complete = useMutation({
    mutationFn: ({ stepId, decision, comment, tenantId }: { stepId: string; decision: string; comment: string; tenantId?: string }) =>
      api.completeTask(stepId, decision, comment, tenantId),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["tasks"] });
      qc.invalidateQueries({ queryKey: ["wf-history"] });
    },
  });

  const [comment, setComment] = useState<Record<string, string>>({});
  const [query, setQuery] = useState("");

  if (isLoading) return <LoadingState label="Loading tasks…" />;
  const shown = tasks.filter((t: Task) => matchesAllWords(taskSearchText(t, (d) => momentDateTime(d, dateFormat)), query));

  // No Start section here — separation of duties (owner-decided,
  // 2026-08-30, reversing 08-29): business USERS submit approval requests,
  // business ADMINS decide them. The server enforces the same rule.
  return (
    <div className="mvx-admin-stack">
      {tasks.length > 0 && (
        <Toolbar>
          <ToolbarGroup>
            <SearchInput placeholder={TASK_SEARCH_PLACEHOLDER} value={query} onChange={(e) => setQuery(e.target.value)} width={340} aria-label="Search tasks" />
            <span className="mvx-admin-muted">{shown.length} of {tasks.length}</span>
          </ToolbarGroup>
        </Toolbar>
      )}
      {tasks.length === 0 && <EmptyState label="No pending approval tasks." />}
      {tasks.length > 0 && shown.length === 0 && <EmptyState label={`No task matches “${query.trim()}”.`} />}
      {shown.map((t: Task) => (
        <div key={t.id} className="mvx-admin-object">
          <div className="mvx-admin-object__header">
            <div className="mvx-admin-object__title">
              <div className="mvx-admin-object__name">{t.workflow_name}</div>
              <div className="mvx-admin-object__meta">
                Step: <strong>{t.step_name || t.step_def_id}</strong>
                {t.model_name && <span> · <Txt>Model</Txt>: {t.model_name}</span>}
                {t.context?.revision && <span> · {t.context.revision}</span>}
              </div>
            </div>
            <StatusBadge tone="warning">Pending</StatusBadge>
          </div>

          <div className="mvx-admin-object__body">
            {t.rework_count ? (
              <p className="mvx-admin-muted" style={{ fontSize: 13, margin: 0 }}>{t.rework_note}</p>
            ) : null}
            {t.instructions && (
              <p style={{ fontSize: 13, margin: 0, lineHeight: 1.5 }}>{t.instructions}</p>
            )}
            {/* What is being approved: the instance's scope with names, not
                codes — "country · geography: Canada (CA)" — an approver
                deciding on a bare code is still deciding half-blind. */}
            <TaskContextSummary contextDisplay={t.context_display} context={t.context} />
            <div className="mvx-admin-muted">
              {t.requested_by && <span>Requested by <strong>{t.requested_by}</strong> · </span>}
              <Txt>Instance: </Txt>{t.instance_id.slice(0, 8)} · {momentDateTime(t.created_at, dateFormat)}
            </div>

            <TextInput
              placeholder={t.required_comment ? "Add a comment (required)" : "Add a comment (optional)"}
              value={comment[t.id] ?? ""}
              onChange={(e) => setComment((c) => ({ ...c, [t.id]: e.target.value }))}
            />

            <WorkflowStepActions
              stepType={t.step_type}
              completionLabel={t.completion_label}
              condition={t.condition}
              disabled={complete.isPending || (t.required_comment && !comment[t.id]?.trim())}
              onDecide={decision => complete.mutate({ stepId: t.id, decision, comment: comment[t.id] ?? "", tenantId: t.tenant_id })}
            />

            {complete.isError && (
              <p className="mvx-admin-error">{(complete.error as Error).message}</p>
            )}
          </div>
        </div>
      ))}
    </div>
  );
}

// ── History ────────────────────────────────────────────────────────────────────

const WF_STATUS_TONE: Record<string, DesignTone> = {
  completed: "success",
  running: "warning",
  cancelled: "neutral",
  reopened: "warning",
  failed: "danger",
};

const DECISION_TONE: Record<string, DesignTone> = {
  approve: "success",
  reject: "danger",
  sent: "brand",
};

export function WorkflowHistory({ focusInstanceId }: { focusInstanceId?: string } = {}) {
  const qc = useQueryClient();
  const dateFormat = useDateFormat();
  const { instances, shown: filtered, isLoading, toolbar, more, noMatch } = useWorkflowHistory("wf-history", api.getWorkflowHistory);

  useEffect(() => {
    if (!focusInstanceId) return;
    document.getElementById(`wf-history-${focusInstanceId}`)?.scrollIntoView({ behavior: "smooth", block: "center" });
  }, [focusInstanceId, instances]);

  const [stepComments, setStepComments] = useState<Record<string, string>>({});
  const [instanceStatus, setInstanceStatus] = useState<Record<string, string>>({});

  const complete = useMutation({
    mutationFn: ({ stepId, decision, comment }: { stepId: string; decision: string; comment: string }) =>
      api.completeTask(stepId, decision, comment),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["wf-history"] });
      qc.invalidateQueries({ queryKey: ["tasks"] });
    },
  });

  const changeStatus = useMutation({
    mutationFn: ({ id, status }: { id: string; status: string }) =>
      api.updateWorkflowInstance(id, status),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["wf-history"] });
      qc.invalidateQueries({ queryKey: ["tasks"] });
    },
  });

  const reopenRun = useReopenRun();

  if (isLoading) return <LoadingState label="Loading history…" />;

  return (
    <div className="mvx-admin-stack">
      {toolbar}

      {filtered.length === 0 && (
        <EmptyState label={instances.length === 0 ? "No workflow has run yet." : noMatch} />
      )}

      {filtered.map((inst: HistoryInstance) => {
        const pendingSteps = (inst.steps ?? []).filter(s => s.status === "in_progress");
        return (
          <div
            key={inst.id}
            id={`wf-history-${inst.id}`}
            className="mvx-admin-object"
            style={inst.id === focusInstanceId ? { boxShadow: "0 0 0 2px var(--color-brand-600)" } : undefined}
          >
            <div className="mvx-admin-object__header">
              <div className="mvx-admin-object__title">
                <span className="mvx-admin-object__name">{inst.workflow_name}</span>
                {inst.context?.revision && (
                  <span className="mvx-admin-muted" style={{ marginLeft: 8 }}>
                    {inst.context.revision}
                  </span>
                )}
                <HistoryRunMeta inst={inst} />
              </div>
              <span className="mvx-admin-muted" style={{ whiteSpace: "nowrap" }}>{momentDate(inst.started_at, dateFormat)}</span>
              <StatusBadge tone={WF_STATUS_TONE[inst.status] ?? "neutral"}>{inst.status}</StatusBadge>
              {inst.reopenable ? (
                <Button size="sm" variant="ghost" disabled={reopenRun.pending}
                  aria-label={`Reopen ${inst.workflow_name}`} onClick={() => reopenRun.askReopen(inst.id, `"${inst.workflow_name}"`)}>
                  Reopen
                </Button>
              ) : (<>
              <Select
                value={instanceStatus[inst.id] ?? inst.status}
                onChange={e => setInstanceStatus(m => ({ ...m, [inst.id]: e.target.value }))}
                aria-label="Change instance status"
                // Bounded: the shared .mvx-select is width:100%, which in this
                // flex header would grab every free pixel and crush the title.
                style={{ width: 150, flex: "0 0 auto" }}
              >
                <option value="running">Running</option>
                <option value="completed">Completed</option>
                <option value="cancelled">Cancelled</option>
                <option value="failed">Failed</option>
              </Select>
              <Button
                size="sm"
                disabled={changeStatus.isPending || (instanceStatus[inst.id] ?? inst.status) === inst.status}
                onClick={() => changeStatus.mutate({ id: inst.id, status: instanceStatus[inst.id] ?? inst.status })}
              >
                Apply
              </Button>
              </>)}
            </div>

            {/* Steps */}
            <div className="mvx-admin-object__body" style={{ gap: 6 }}>
              <TaskContextSummary contextDisplay={inst.context_display} context={inst.context} />
              {(inst.steps ?? []).map((s, i) => (
                <div key={s.id} className="mvx-wf-step">
                  <span className="mvx-wf-step__index">{i + 1}</span>
                  <span className="mvx-wf-step__name">{s.step_name || s.step_def_id}</span>
                  {s.decision && (
                    <StatusBadge tone={DECISION_TONE[s.decision] ?? "neutral"}>{s.decision}</StatusBadge>
                  )}
                  {s.comment && s.comment !== "Auto-dispatched" && (
                    <span className="mvx-wf-step__comment">"{s.comment}"</span>
                  )}
                  <StatusBadge tone={s.status === "completed" ? "success" : s.status === "in_progress" ? "warning" : "neutral"}>
                    {s.status}
                  </StatusBadge>
                </div>
              ))}
            </div>

            {/* Action area for pending steps */}
            {pendingSteps.length > 0 && (
              <div className="mvx-wf-pending">
                <div className="mvx-wf-pending__label">Pending Actions</div>
                {pendingSteps.map(s => (
                  <div key={s.id} className="mvx-wf-pending__step">
                    <div>Step: <strong>{s.step_name || s.step_def_id}</strong></div>
                    <TextInput
                      placeholder="Add a comment (optional)"
                      value={stepComments[s.id] ?? ""}
                      onChange={e => setStepComments(c => ({ ...c, [s.id]: e.target.value }))}
                    />
                    <WorkflowStepActions
                      stepType={s.step_type}
                      size="sm"
                      disabled={complete.isPending}
                      onDecide={decision => complete.mutate({ stepId: s.id, decision, comment: stepComments[s.id] ?? "" })}
                    />
                  </div>
                ))}
                {complete.isError && (
                  <p className="mvx-admin-error">{(complete.error as Error).message}</p>
                )}
              </div>
            )}
          </div>
        );
      })}
      {more}
      {reopenRun.error && <p className="mvx-admin-error">{reopenRun.error}</p>}
      {reopenRun.confirmElement}
    </div>
  );
}

// ── Roles Tab ──────────────────────────────────────────────────────────────────

/**
 * Business roles: create, rename, delete, the dashboards each may open and,
 * who is in it. The developer console shows the same screen
 * (`variant="developer"`): a developer creates the roles their workflow steps
 * are assigned to and may fill them too (decided 2026-10-06; until then
 * members were left to a business admin, though the API allowed it). The
 * developer's dashboard list is its working revision's; a role's grants on
 * dashboards not listed are sent back unchanged.
 */
export function RolesTab({ variant = "business-admin", revisionId, builds = false }: { variant?: "business-admin" | "developer"; revisionId?: string; builds?: boolean } = {}) {
  const developer = variant === "developer";
  // A business admin who also builds the model grants a working revision's
  // dashboards too, before it goes live (decided 2026-10-06): Developer ›
  // Roles is hidden from them, and a dashboard new in the working revision
  // reached no business role until after Set active. "" is the live one.
  const { data: revisions = [] } = useQuery({
    queryKey: ["dev-revisions-auto"],
    queryFn: () => api.getDevRevisions(),
    enabled: !developer && builds,
  });
  const [grantRevision, setGrantRevision] = useState("");
  const editRevision = developer ? revisionId : (grantRevision || undefined);
  const qc = useQueryClient();
  const [newName, setNewName] = useState("");
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editName, setEditName] = useState("");
  const [expandedId, setExpandedId] = useState<string | null>(null);
  // The role whose description for the AI Advisor is being written.
  const [describingId, setDescribingId] = useState<string | null>(null);
  const [addingUser, setAddingUser] = useState<string | null>(null);
  const [selectedUserId, setSelectedUserId] = useState<string>("");

  const { data: roles = [] } = useQuery<BARole[]>({ queryKey: ["ba-roles"], queryFn: api.listBARoles });
  // Roles belong to the workspace, so every model of its applications shares
  // them. A model lists the ones it uses and the ones no model uses yet; the
  // ones only other models use are those models' business, never shown here
  // (owner, 2026-11-17: "as business admin of one model I do not want to see
  // roles of other model").
  const shownRoles = roles.filter(r => r.used_here || r.other_models.length === 0);
  // Who may be added: the workspace's users. A developer reads them from the
  // tenant's users list (Developer › Users) — a tenant has one workspace —
  // and the server refuses anyone outside the role's workspace.
  const { data: allUsers = [] } = useQuery<BAUser[]>({
    queryKey: developer ? ["dev-role-candidates"] : ["ba-users"],
    queryFn: developer
      ? () => api.getAdminUsers().then(us => us
        .filter(u => u.assignments.length > 0 && !u.disabled_at)
        .map(u => ({ id: u.id, display_name: u.display_name, email: u.email, role: "" })))
      : api.listBAUsers,
  });
  const { data: allDashboards = [] } = useQuery<BAAvailableItem[]>({
    queryKey: editRevision ? ["dev-role-dashboards", editRevision] : ["ba-available-dashboards"],
    queryFn: editRevision
      ? async () => (await api.listDashboards(editRevision)).map(d => ({ id: d.id, name: d.name }))
      : () => api.getBAAvailable("dashboards"),
  });

  const createRole = useMutation({
    mutationFn: (name: string) => api.createBARole(name),
    onSuccess: () => { qc.invalidateQueries({ queryKey: ["ba-roles"] }); setNewName(""); },
  });
  const [renameNote, setRenameNote] = useState("");
  const updateRole = useMutation({
    mutationFn: ({ id, name, confirmOtherModels }: { id: string; name: string; confirmOtherModels?: boolean }) =>
      api.updateBARole(id, name, confirmOtherModels),
    onSuccess: (res, { name }) => {
      // Workflows, tables of records and dimensions changed with the name:
      // refetch everything, so an open editor cannot save the old name back.
      qc.invalidateQueries();
      setEditingId(null);
      const reached = res.renamed_in ? renamedSummary(res.renamed_in) : "";
      setRenameNote(reached ? `Renamed to "${name}". The new name was carried into ${reached}.` : "");
    },
  });
  const deleteRole = useMutation({
    mutationFn: ({ id, confirmOtherModels }: { id: string; confirmOtherModels?: boolean }) =>
      api.deleteBARole(id, confirmOtherModels),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["ba-roles"] }),
  });

  // A rename reaches the other models' workflows, records tables and
  // dimensions, which name roles; asked first, as the server requires.
  function renameRole(role: BARole) {
    const name = editName.trim();
    if (!name || name === role.name) { setEditingId(null); return; }
    if (role.other_models.length === 0) { updateRole.mutate({ id: role.id, name }); return; }
    confirm({
      title: "Rename a role other models use?",
      body: `"${role.name}" is ${role.used_here ? "also " : ""}used by ${modelLabels(role.other_models)}. The rename reaches them too: their workflows, tables of records and dimensions will name it "${name}".`,
      confirmLabel: "Rename role",
      onConfirm: () => updateRole.mutate({ id: role.id, name, confirmOtherModels: true }),
    });
  }
  const setDashboards = useMutation({
    // Developer › Roles edits the working revision's grants; Business Admin ›
    // Roles sends no revision (the live one of the selected model), unless a
    // builder picked another.
    mutationFn: ({ id, ids }: { id: string; ids: string[] }) =>
      api.setRoleDashboards(id, ids, editRevision),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["ba-roles"] }),
  });
  const addMember = useMutation({
    mutationFn: ({ roleId, userId }: { roleId: string; userId: string }) => api.addRoleMember(roleId, userId),
    onSuccess: (_, { roleId }) => {
      qc.invalidateQueries({ queryKey: ["ba-roles"] });
      qc.invalidateQueries({ queryKey: ["ba-role-members", roleId] });
      setAddingUser(null);
    },
  });
  const removeMember = useMutation({
    mutationFn: ({ roleId, userId }: { roleId: string; userId: string }) => api.removeRoleMember(roleId, userId),
    onSuccess: (_, { roleId }) => {
      qc.invalidateQueries({ queryKey: ["ba-roles"] });
      qc.invalidateQueries({ queryKey: ["ba-role-members", roleId] });
    },
  });
  const [dashboardDraft, setDashboardDraft] = useState<Record<string, string[]>>({});
  const dashboardsDirty = Object.keys(dashboardDraft).length > 0;
  const { guard: guardDashboards, guardElement: dashboardGuardElement } = useUnsavedGuard(dashboardsDirty);
  const { confirm, confirmElement } = useConfirm();

  async function saveDashboardAssignments() {
    for (const [roleID, ids] of Object.entries(dashboardDraft)) {
      await setDashboards.mutateAsync({ id: roleID, ids });
    }
    setDashboardDraft({});
  }

  // Dashboard assignment is edited as a draft and applied by one Save, the
  // same way the access-rules panel in this console already works. Every
  // checkbox used to PUT the whole list immediately, so a mis-click was live
  // for every member of the role before it could be undone, and a
  // half-finished set of changes was indistinguishable from a finished one.
  // Keyed by role id; absent means "no pending edits for that role".
  function assignedDashboards(role: BARole): string[] {
    return dashboardDraft[role.id] ?? role.dashboard_ids;
  }

  // Several at once (2026-11-29): see RoleDashboardChecklist.
  function tickDashboards(role: BARole, ids: string[], on: boolean) {
    const next = new Set(assignedDashboards(role));
    for (const id of ids) {
      if (on) next.add(id); else next.delete(id);
    }
    setDashboardDraft(prev => ({ ...prev, [role.id]: [...next] }));
  }

  return (
    <div className="mvx-admin-stack">
      {dashboardGuardElement}
      {dashboardsDirty && (
        <UnsavedChangesBar
          onSave={() => { void saveDashboardAssignments(); }}
          onCancel={() => setDashboardDraft({})}
          saveLabel="Save dashboard access"
          saving={setDashboards.isPending}
          error={setDashboards.isError ? (setDashboards.error as Error).message : undefined}
        />
      )}
      {!developer && builds && revisions.length > 1 && (
        <Field label="Dashboard access for">
          <Select
            aria-label="Dashboard access for"
            value={grantRevision}
            onChange={e => { setGrantRevision(e.target.value); setDashboardDraft({}); }}
            style={{ maxWidth: 360 }}
          >
            <option value="">{(revisions.find(r => r.is_active)?.name ?? "The live revision") + " (live)"}</option>
            {revisions.filter(r => !r.is_active).map(r => <option key={r.id} value={r.id}>{r.name}</option>)}
          </Select>
        </Field>
      )}
      {/* Create */}
      <Toolbar>
        <ToolbarGroup>
          <TextInput
            value={newName} onChange={e => setNewName(e.target.value)}
            onKeyDown={e => e.key === "Enter" && newName.trim() && createRole.mutate(newName.trim())}
            placeholder="New role name…"
            style={{ width: 220 }}
          />
          <Button
            variant="primary"
            leadingIcon={<Plus size={14} />}
            disabled={!newName.trim()}
            loading={createRole.isPending}
            loadingLabel="Adding…"
            onClick={() => createRole.mutate(newName.trim())}
          >
            Add role
          </Button>
        </ToolbarGroup>
      </Toolbar>
      {createRole.isError && (
        <p className="mvx-admin-error">{(createRole.error as Error).message}</p>
      )}
      {updateRole.isError && (
        <p className="mvx-admin-error">{(updateRole.error as Error).message}</p>
      )}
      {renameNote && !updateRole.isError && <p className="mvx-admin-muted">{renameNote}</p>}
      {deleteRole.isError && (
        <p className="mvx-admin-error">{(deleteRole.error as Error).message}</p>
      )}
      {shownRoles.length === 0 && (
        <EmptyState label={roles.length === 0 ? "No roles yet. Create one above; its description tells the AI Advisor what people in it do."
          : "This model uses no role yet. Create one above; its description tells the AI Advisor what people in it do."} />
      )}

      {shownRoles.map(role => {
        const expanded = expandedId === role.id;
        return (
          <div key={role.id} className="mvx-admin-object">
            {/* Header */}
            <div className="mvx-admin-object__header">
              {editingId === role.id ? (
                <div className="mvx-admin-inline-form" style={{ flex: 1 }}>
                  <TextInput value={editName} onChange={e => setEditName(e.target.value)}
                    onKeyDown={e => e.key === "Enter" && renameRole(role)}
                    style={{ maxWidth: 240 }} autoFocus />
                  <Button variant="primary" size="sm" onClick={() => renameRole(role)}>Save</Button>
                  <Button size="sm" onClick={() => setEditingId(null)}>Cancel</Button>
                </div>
              ) : (
                <>
                  <div className="mvx-admin-object__title">
                    <span className="mvx-admin-object__name">{role.name}</span>
                    <div className="mvx-admin-object__meta">
                      {role.member_count} user<Txt>{role.member_count !== 1 ? "s" : ""}</Txt>
                      {role.other_models.length > 0 && (
                        <Txt>{` · ${role.used_here ? "Also used by" : "Used by"} ${modelLabels(role.other_models)}`}</Txt>
                      )}
                    </div>
                  </div>
                  <Button size="sm" variant="ghost" leadingIcon={<Pencil size={13} />} onClick={() => { setEditingId(role.id); setEditName(role.name); }}>
                    Rename
                  </Button>
                  <Button
                    size="sm"
                    onClick={() => guardDashboards(() => {
                      setExpandedId(expanded ? null : role.id);
                      setSelectedUserId("");
                      setAddingUser(null);
                      setDashboardDraft({});
                    })}
                  >
                    {expanded ? "Collapse" : "Configure"}
                  </Button>
                  <IconButton
                    aria-label={`Delete role ${role.name}`}
                    title="Delete role"
                    danger
                    onClick={() => confirm({
                      title: role.other_models.length > 0 ? "Delete a role other models use?" : "Delete role?",
                      body: role.other_models.length > 0
                        ? `This removes "${role.name}" and unassigns all its members and dashboards. It is ${role.used_here ? "also " : ""}used by ${modelLabels(role.other_models)}: their dashboards, access rules and workflows lose this role too.`
                        : role.used_here
                          ? `This removes "${role.name}" and unassigns all its members and dashboards. Workflow steps, tables of records and dimensions of this model that name it will name a role that no longer exists.`
                          : `This removes "${role.name}" and unassigns all its members and dashboards.`,
                      confirmLabel: "Delete role",
                      onConfirm: () => deleteRole.mutate({ id: role.id, confirmOtherModels: role.other_models.length > 0 }),
                    })}
                  >
                    <Trash2 size={14} />
                  </IconButton>
                </>
              )}
            </div>

            {/* The role's description for the AI Advisor, on the card itself
                (owner, 2026-12-30): what people in it do, aim at and decide. */}
            <div className="mvx-admin-object__body" style={{ flexDirection: "column", gap: 6, borderBottom: expanded ? "1px solid var(--color-border)" : "none" }}>
              {describingId === role.id ? (
                <>
                  <DescriptionEditor queryKey={["role-description", role.id]} load={() => api.getRoleDescription(role.id)}
                    save={text => api.setRoleDescription(role.id, text).then(d => { qc.invalidateQueries({ queryKey: ["ba-roles"] }); return d; })}
                    placeholder="What people in this role are responsible for, their goals and KPIs, how they decide. It grants no access." />
                  <div><Button size="sm" variant="ghost" onClick={() => setDescribingId(null)}>Close</Button></div>
                </>
              ) : (
                <div style={{ display: "flex", gap: 8, alignItems: "flex-start" }}>
                  <span className={role.description ? undefined : "mvx-admin-muted"} style={{ flex: 1, fontSize: 13, whiteSpace: "pre-wrap" }}>
                    {role.description || "No description for the AI Advisor yet."}
                  </span>
                  <Button size="sm" variant="ghost" leadingIcon={<Pencil size={13} />} onClick={() => setDescribingId(role.id)}>
                    {role.description ? "Edit description" : "Add a description"}
                  </Button>
                </div>
              )}
            </div>
            {expanded && (
              <div className="mvx-admin-object__body" style={{ flexDirection: "row", gap: 32 }}>
                {/* Dashboards */}
                <div style={{ flex: 1 }}>
                  <div className="mvx-admin-revisions__label" style={{ marginBottom: 10 }}>
                    Visible Dashboards
                  </div>
                  {allDashboards.length === 0 && <p className="mvx-admin-muted">No dashboards yet</p>}
                  <RoleDashboardChecklist role={role} dashboards={allDashboards} assigned={assignedDashboards(role)}
                    tick={(ids, on) => tickDashboards(role, ids, on)}
                    others={shownRoles.filter(r => r.id !== role.id).map(r => ({ id: r.id, name: r.name, dashboardIds: assignedDashboards(r) }))}
                    copyFrom={ids => setDashboardDraft(prev => ({ ...prev, [role.id]: [...ids] }))} />
                </div>

                {/* Members */}
                <div style={{ flex: 1 }}>
                  <div className="mvx-admin-revisions__label" style={{ marginBottom: 10 }}>
                    Members
                  </div>
                  <MemberList role={role} onRemove={userId => removeMember.mutate({ roleId: role.id, userId })} />
                  {addingUser === role.id ? (
                    <div className="mvx-admin-inline-form" style={{ marginTop: 10 }}>
                      <Select value={selectedUserId} onChange={e => setSelectedUserId(e.target.value)} style={{ flex: 1 }}>
                        <option value="">— select user —</option>
                        {allUsers.map(u => (
                          <option key={u.id} value={u.id}>{u.display_name}</option>
                        ))}
                      </Select>
                      <Button variant="primary" size="sm" disabled={!selectedUserId}
                        onClick={() => { if (selectedUserId) addMember.mutate({ roleId: role.id, userId: selectedUserId }); }}>
                        Add
                      </Button>
                      <IconButton aria-label="Cancel adding member" size={28} onClick={() => { setAddingUser(null); setSelectedUserId(""); }}>
                        <X size={14} />
                      </IconButton>
                    </div>
                  ) : (
                    <Button size="sm" variant="ghost" leadingIcon={<Plus size={13} />} style={{ marginTop: 8 }} onClick={() => { setAddingUser(role.id); setSelectedUserId(""); }}>
                      Add member
                    </Button>
                  )}
                </div>
              </div>
            )}
          </div>
        );
      })}
      {confirmElement}
    </div>
  );
}

// renamedSummary names what a rename reached: "workflow Budget Approval;
// 2 runs; table of records Requests".
function renamedSummary(r: BARoleRenamedIn): string {
  const parts: string[] = [];
  const n = (k: number, one: string, many: string) => (k === 1 ? one : many);
  if (r.workflows.length) parts.push(`${n(r.workflows.length, "workflow", "workflows")} ${joinAnd(r.workflows)}`);
  if (r.runs) parts.push(`${r.runs} ${n(r.runs, "run", "runs")}`);
  if (r.tables.length) parts.push(`${n(r.tables.length, "table of records", "tables of records")} ${joinAnd(r.tables)}`);
  if (r.dimensions.length) parts.push(`${n(r.dimensions.length, "dimension", "dimensions")} ${joinAnd(r.dimensions)}`);
  return parts.join("; ");
}

function joinAnd(items: string[]): string {
  if (items.length <= 1) return items.join("");
  return `${items.slice(0, -1).join(", ")} and ${items[items.length - 1]}`;
}

// modelLabels names models for a sentence: "T&Q", "A and B", "A, B and C";
// a model's application is added when its name differs.
function modelLabels(models: BARoleModelUse[]): string {
  const labels = models.map(m =>
    !m.application_name || m.application_name.toLowerCase() === m.model_name.toLowerCase()
      ? m.model_name
      : `${m.model_name} (${m.application_name})`);
  return joinAnd(labels);
}

function MemberList({ role, onRemove }: { role: BARole; onRemove: (id: string) => void }) {
  const { data: members = [] } = useQuery({
    queryKey: ["ba-role-members", role.id],
    queryFn: () => api.listRoleMembers(role.id),
  });
  if (members.length === 0) return <p className="mvx-admin-muted">No members yet</p>;
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
      {members.map(m => (
        <div key={m.user_id} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 13 }}>
          <span style={{ flex: 1 }}>{m.display_name}</span>
          <span className="mvx-admin-muted">{m.email}</span>
          <IconButton aria-label={`Remove ${m.display_name} from role`} danger size={26} onClick={() => onRemove(m.user_id)}>
            <X size={13} />
          </IconButton>
        </div>
      ))}
    </div>
  );
}

// ── Access Rules Tab ────────────────────────────────────────────────────────────

// "only" / "only_read": the member is on the person's allow-list for its
// dimension — every other member is hidden from them, members added later
// included, while the allowed members' totals above and members below stay
// (migration 168). The member itself is writable, or read-only.
type AccessLevel = "write" | "read" | "hidden" | "only" | "only_read";

const ACCESS_COLOR: Record<AccessLevel, string> = {
  write: "var(--color-success)",
  read: "var(--color-info)",
  hidden: "var(--color-text-muted)",
  only: "var(--color-brand)",
  only_read: "var(--color-brand)",
};

const ACCESS_LABEL: Record<AccessLevel, string> = {
  write: "Write",
  read: "Read",
  hidden: "Hidden",
  only: "Only these",
  only_read: "Only these, read-only",
};

// How strict an access is, for a role's rule beside a person's.
const accessRank = (a: AccessLevel) => (a === "hidden" ? 0 : a === "read" || a === "only_read" ? 1 : 2);

export function AccessRulesTab() {
  const qc = useQueryClient();

  const { data: users = [] } = useQuery<BAUser[]>({ queryKey: ["ba-users"], queryFn: api.listBAUsers });
  // A role's rules apply to every member of the role (migration 156): the
  // picker offers roles beside people, "role:<id>".
  const { data: roles = [] } = useQuery<BARole[]>({ queryKey: ["ba-roles"], queryFn: api.listBARoles });
  const { data: dimMembers = [] } = useQuery<BAAvailableItem[]>({
    queryKey: ["ba-available-dimension-members"],
    queryFn: () => api.getBAAvailable("dimension_members"),
  });
  const { data: metrics = [] } = useQuery<BAAvailableItem[]>({
    queryKey: ["ba-available-metrics"],
    queryFn: () => api.getBAAvailable("metrics"),
  });

  const dimGroups = useMemo(() => {
    const groups: Record<string, BAAvailableItem[]> = {};
    dimMembers.forEach(m => {
      const g = m.group ?? "Dimension";
      if (!groups[g]) groups[g] = [];
      groups[g].push(m);
    });
    return groups;
  }, [dimMembers]);

  // A dimension can have hundreds of members: its group starts collapsed,
  // a search opens every group with a match.
  const [search, setSearch] = useState("");
  const groupsOpen = useExpanded("mvx-access-rules-open");
  const query = search.trim().toLowerCase();
  const groups = useMemo(() => {
    const all = [
      ...Object.entries(dimGroups).map(([name, items]) => ({ key: `dim:${name}`, name, type: "dimension_member", typeLabel: "dimension member", items })),
      ...(metrics.length > 0 ? [{ key: "metrics", name: "Metrics", type: "metric", typeLabel: "metric", items: metrics }] : []),
    ];
    if (!query) return all;
    return all
      .map(g => (g.name.toLowerCase().includes(query) ? g : { ...g, items: g.items.filter(m => m.name.toLowerCase().includes(query)) }))
      .filter(g => g.items.length > 0);
  }, [dimGroups, metrics, query]);

  const [selectedUser, setSelectedUser] = useState<string>("");
  const [draft, setDraft] = useState<Record<string, AccessLevel>>({});
  const [dirty, setDirty] = useState(false);
  // Switching user used to reset the draft outright, so unsaved rule edits
  // disappeared with no prompt; the same edits were also lost on reload or
  // Back, since nothing registered a beforeunload handler.
  const { guard, guardElement } = useUnsavedGuard(dirty);

  const selectedRole = selectedUser.startsWith("role:") ? selectedUser.slice(5) : "";
  const { data: existingRules = [] } = useQuery<UserAccessRule[]>({
    queryKey: ["ba-access-rules", selectedUser],
    queryFn: () => (selectedRole ? api.getRoleAccessRules(selectedRole) : api.getUserAccessRules(selectedUser)),
    enabled: !!selectedUser,
  });
  // A person's rules from their roles, shown beside their own: the stricter wins.
  const { data: roleRules = [] } = useQuery({
    queryKey: ["ba-role-access-rules", selectedUser],
    queryFn: () => api.getUserRoleAccessRules(selectedUser),
    enabled: !!selectedUser && !selectedRole,
  });
  const fromRoles = useMemo(() => {
    const m: Record<string, { access: AccessLevel; roles: string[] }> = {};
    for (const r of selectedRole ? [] : roleRules) {
      const key = `${r.rule_type}:${r.ref_id}`;
      const cur = m[key];
      const access = r.access as AccessLevel;
      m[key] = { access: !cur || accessRank(access) < accessRank(cur.access) ? access : cur.access, roles: [...(cur?.roles ?? []), r.role_name] };
    }
    return m;
  }, [roleRules, selectedRole]);

  // Clear draft immediately when user changes
  useEffect(() => {
    // eslint-disable-next-line react-hooks/set-state-in-effect -- intentional reset when selection changes
    setDraft({});
    setDirty(false);
  }, [selectedUser]);

  // Populate draft once query data arrives for the selected user
  useEffect(() => {
    if (!selectedUser) return;
    const map: Record<string, AccessLevel> = {};
    existingRules.forEach(r => { map[`${r.rule_type}:${r.ref_id}`] = r.access as AccessLevel; });
    // eslint-disable-next-line react-hooks/set-state-in-effect -- initialize draft from server data
    setDraft(map);
    setDirty(false);
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [existingRules]); // intentionally omit selectedUser — only fire when data changes

  const saveRules = useMutation({
    mutationFn: (rules: UserAccessRule[]) => (selectedRole ? api.putRoleAccessRules(selectedRole, rules) : api.putUserAccessRules(selectedUser, rules)),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["ba-access-rules", selectedUser] });
      qc.invalidateQueries({ queryKey: ["ba-role-access-rules"] });
      // What a grid, KPI or chart shows depends on the viewer's rules: an
      // admin who changed their own saw the old ones for up to the 30 s
      // refresh. (Other people's consoles keep that refresh.)
      void invalidateModelData(qc);
      setDirty(false);
    },
  });

  function getAccess(type: string, id: string): AccessLevel {
    return (draft[`${type}:${id}`] ?? "write") as AccessLevel;
  }

  function setAccess(type: string, id: string, level: AccessLevel) {
    setDraft(d => ({ ...d, [`${type}:${id}`]: level }));
    setDirty(true);
  }

  function resetDraft() {
    const map: Record<string, AccessLevel> = {};
    existingRules.forEach(r => { map[`${r.rule_type}:${r.ref_id}`] = r.access as AccessLevel; });
    setDraft(map);
    setDirty(false);
  }

  function handleSave() {
    // Only persist non-default (non-write) rules; PUT replaces the full set
    const rules: UserAccessRule[] = Object.entries(draft)
      .filter(([, access]) => access !== "write")
      .map(([key, access]) => {
        const sep = key.indexOf(":");
        return {
          rule_type: key.slice(0, sep) as UserAccessRule["rule_type"],
          ref_id: key.slice(sep + 1),
          ref_name: "",
          access,
        };
      });
    saveRules.mutate(rules);
  }

  // One row's level pasted onto any rows chosen, as in a spreadsheet
  // (useCellPaste, 2026-11-29): click a row's name or change its level,
  // ⌘/Ctrl+C; choose others — Shift-click a range of names, ⌘/Ctrl-click one
  // by one — and ⌘/Ctrl+V. A draft like any change, applied by Save.
  const rowKeys = groups.flatMap(g => (query || groupsOpen.isExpanded(g.key)) ? g.items.map(m => `${g.type}:${m.id}`) : []);
  const levelOf = (key: string) => getAccess(key.slice(0, key.indexOf(":")), key.slice(key.indexOf(":") + 1));
  const { scope: pasteRef, ...cells } = useCellPaste(rowKeys, levelOf, (keys, level: AccessLevel) => {
    setDraft(d => {
      const next = { ...d };
      for (const k of keys) next[k] = level;
      return next;
    });
    setDirty(true);
  });

  function accessSelect(type: string, id: string) {
    const val = getAccess(type, id);
    const role = fromRoles[`${type}:${id}`];
    return (
      <span style={{ display: "inline-flex", alignItems: "center", gap: 8 }}>
        <Select
          value={val}
          onChange={e => { setAccess(type, id, e.target.value as AccessLevel); cells.click(`${type}:${id}`, {}); }}
          style={{ color: ACCESS_COLOR[val] }}
          aria-label="Access level"
        >
          <option value="write">Write</option>
          <option value="read">Read</option>
          <option value="hidden">Hidden</option>
          {type === "dimension_member" && <option value="only">Only these</option>}
          {type === "dimension_member" && <option value="only_read">Only these, read-only</option>}
        </Select>
        {role && role.access !== "write" && (
          <span className="mvx-admin-muted" style={{ fontSize: 12 }} title="A role's rule applies too; the stricter wins">
            {ACCESS_LABEL[role.access]} by {role.roles.join(", ")}
          </span>
        )}
      </span>
    );
  }

  return (
    <div className="mvx-admin-stack">
      {guardElement}
      {dirty && (
        <UnsavedChangesBar
          onSave={handleSave}
          onCancel={resetDraft}
          saveLabel="Save rules"
          saving={saveRules.isPending}
        />
      )}

      <Toolbar>
        <ToolbarGroup>
          <span style={{ fontSize: 13, fontWeight: 500 }}>For:</span>
          <Select
            value={selectedUser}
            onChange={e => { const next = e.target.value; guard(() => setSelectedUser(next)); }}
            style={{ minWidth: 220 }}
            aria-label="Select user"
          >
            <option value="">— select a person or a role —</option>
            {/* Roles belong to the workspace: this model's and unused ones;
                the ones only other models use are not offered. */}
            {roles.some(r => r.used_here || r.other_models.length === 0) && (
              <optgroup label="Roles (every member holds these)">
                {roles.filter(r => r.used_here || r.other_models.length === 0)
                  .map(r => <option key={r.id} value={`role:${r.id}`}>{r.name}</option>)}
              </optgroup>
            )}
            <optgroup label="People">
              {users.map(u => (
                <option key={u.id} value={u.id}>{u.display_name}</option>
              ))}
            </optgroup>
          </Select>
          {saveRules.isSuccess && !dirty && (
            <span style={{ fontSize: 13, color: "var(--color-success)", display: "inline-flex", alignItems: "center", gap: 4 }}>
              <CheckCircle2 size={14} /> Saved
            </span>
          )}
        </ToolbarGroup>
        {selectedUser && (
          <ToolbarGroup>
            <SearchInput value={search} onChange={e => setSearch(e.target.value)}
              placeholder="Search dimensions, members, metrics…" width={280} aria-label="Search access rules" />
            <Button size="sm" variant="ghost" onClick={() => groupsOpen.setAll(groups.map(g => g.key), true)}>Expand all</Button>
            <Button size="sm" variant="ghost" onClick={() => groupsOpen.setAll(groups.map(g => g.key), false)}>Collapse all</Button>
          </ToolbarGroup>
        )}
      </Toolbar>

      {!selectedUser && (
        <EmptyState label="Select a person or a role. A role's rules apply to everyone in it; where a role's rule and a person's own meet, the stricter wins." />
      )}

      {selectedUser && (
        <div className="mvx-table-wrap" ref={pasteRef} tabIndex={-1} onKeyDown={cells.onKeyDown} style={{ outline: "none" }}>
          <p className="mvx-admin-muted" style={{ fontSize: 11, margin: "0 0 6px" }}>{pasteHint("name or level")}</p>
          <table className="mvx-table mvx-table--compact">
            <thead>
              <tr>
                <th>Resource</th>
                <th>Type</th>
                <th>Access</th>
              </tr>
            </thead>
            <tbody>
              {groups.length === 0 && (
                <tr><td colSpan={3} className="mvx-admin-muted">Nothing matches "{search.trim()}".</td></tr>
              )}
              {groups.map(g => {
                const open = !!query || groupsOpen.isExpanded(g.key);
                const restricted = g.items.filter(m => getAccess(g.type, m.id) !== "write").length;
                const onlyThese = g.items.some(m => getAccess(g.type, m.id).startsWith("only"));
                return (
                  <React.Fragment key={g.key}>
                    <tr>
                      <td colSpan={3} className="mvx-table__group-row">
                        <span style={{ display: "inline-flex", alignItems: "center", gap: 6 }}>
                          <CollapseToggle expanded={open} onToggle={() => groupsOpen.toggle(g.key)} label={g.name} />
                          {g.name}
                          <span className="mvx-admin-muted" style={{ textTransform: "none", letterSpacing: "normal", fontWeight: 400 }}>
                            {g.items.length}<Txt>{restricted > 0 ? ` · ${restricted} restricted` : ""}</Txt>
                          </span>
                          {onlyThese && (
                            <span className="mvx-admin-muted" style={{ textTransform: "none", letterSpacing: "normal", fontWeight: 400 }}>
                              Only the members marked “Only these” are seen; the others are hidden, new ones too.
                            </span>
                          )}
                        </span>
                      </td>
                    </tr>
                    {open && g.items.map(m => {
                      const key = `${g.type}:${m.id}`;
                      const chosen = cells.isChosen(key) && cells.chosen.size > 1;
                      return (
                      <tr key={m.id} data-chosen={chosen || undefined} style={chosen ? { background: "var(--color-selected-bg)" } : undefined}>
                        <td style={{ paddingLeft: 24, cursor: "pointer", userSelect: "none" }}
                          onClick={e => cells.click(key, e)}>{m.name}</td>
                        <td className="mvx-admin-muted">{g.typeLabel}</td>
                        <td>{accessSelect(g.type, m.id)}</td>
                      </tr>
                      );
                    })}
                  </React.Fragment>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

// A role's Visible Dashboards, ticked several at once (2026-11-29): a heading's
// box ticks or clears its whole area (half-ticked while only some are), and,
// as in a spreadsheet, one box's tick is copied and pasted onto any chosen
// boxes — Shift-click a range, ⌘/Ctrl-click one by one (useCellPaste);
// "Copy from role…" starts from another role's. Every change is a draft,
// applied by the panel's one Save.
function RoleDashboardChecklist({ role, dashboards, assigned, tick, others, copyFrom }: {
  role: BARole;
  dashboards: BAAvailableItem[];
  assigned: string[];
  tick: (ids: string[], on: boolean) => void;
  others: { id: string; name: string; dashboardIds: string[] }[];
  copyFrom: (ids: string[]) => void;
}) {
  const ticked = (id: string) => assigned.includes(id);
  const hasGroups = dashboards.some(d => d.group);
  const groups = new Map<string, BAAvailableItem[]>();
  dashboards.forEach(d => {
    const key = hasGroups ? (d.group ?? "") : "";
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key)!.push(d);
  });
  const keys = [...groups.keys()].sort((a, b) => (a === "" ? 1 : b === "" ? -1 : a.localeCompare(b)));
  const ordered = keys.flatMap(k => (groups.get(k) ?? []).map(d => d.id));
  const { scope: pasteRef, ...cells } = useCellPaste(ordered, ticked, tick);
  // One dashboard per line: inline, a label ran into the next box
  // ("☑ Budget entry☐ Budget vs actual").
  const oneEach: React.CSSProperties = { display: "flex", flexDirection: "column", alignItems: "flex-start", gap: 6 };
  if (dashboards.length === 0) return null;
  return (
    <div ref={pasteRef} tabIndex={-1} onKeyDown={cells.onKeyDown} style={{ outline: "none" }}>
      {dashboards.length > 1 && (
        <div style={{ display: "flex", alignItems: "center", gap: 16, flexWrap: "wrap", marginBottom: 8 }}>
          <Checkbox label="All dashboards" {...groupTick(ordered, ticked)} onChange={e => tick(ordered, e.target.checked)} />
          {others.length > 0 && (
            <Select aria-label={`Copy dashboards from a role to ${role.name}`} value=""
              onChange={e => { const from = others.find(r => r.id === e.target.value); if (from) copyFrom(from.dashboardIds); }}
              style={{ maxWidth: 220 }}>
              <option value="">Copy from role…</option>
              {others.map(r => <option key={r.id} value={r.id}>{r.name} ({r.dashboardIds.length})</option>)}
            </Select>
          )}
        </div>
      )}
      {keys.map(cat => {
        const ids = (groups.get(cat) ?? []).map(d => d.id);
        return (
          <div key={cat} style={{ marginBottom: 12 }}>
            {cat && (
              <div className="mvx-admin-revisions__label" style={{ marginBottom: 6 }}>
                <Checkbox label={cat} {...groupTick(ids, ticked)} aria-label={`All of ${cat}`} onChange={e => tick(ids, e.target.checked)} />
              </div>
            )}
            <div style={{ ...oneEach, paddingLeft: cat ? 8 : 0 }}>
              {(groups.get(cat) ?? []).map(d => (
                <div key={d.id} data-chosen={cells.isChosen(d.id) || undefined}
                  style={{ borderRadius: 4, padding: "0 4px", background: cells.isChosen(d.id) && cells.chosen.size > 1 ? "var(--color-selected-bg)" : undefined }}>
                  <Checkbox
                    label={d.name}
                    checked={ticked(d.id)}
                    onClick={e => {
                      if (cells.click(d.id, e)) { e.preventDefault(); return; }
                      tick([d.id], !ticked(d.id));
                    }}
                    onChange={() => {}}
                  />
                </div>
              ))}
            </div>
          </div>
        );
      })}
      {dashboards.length > 2 && <p className="mvx-admin-muted" style={{ fontSize: 11, margin: "4px 0 0" }}>{pasteHint("box")}</p>}
    </div>
  );
}

// ── Main Console ───────────────────────────────────────────────────────────────
