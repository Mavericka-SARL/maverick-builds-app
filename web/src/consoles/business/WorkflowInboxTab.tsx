import { useEffect, useRef, useState } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { BadgeCheck, GitFork, Bell, CheckSquare, AlertTriangle, Play, X } from "lucide-react";
import { api, type Task, type WorkflowDefPublic, type DevDimension } from "../../api/client";
import { LoadingState, EmptyState, StatusBadge, Textarea, TextInput, Button, IconButton, Dialog, Field, InlineAlert, Txt, SearchInput, Toolbar, ToolbarGroup } from "../../ui";
import { HierarchicalMemberSelect } from "../HierarchicalMemberSelect";
import { TaskContextSummary } from "../TaskContextSummary";
import { WorkflowStepActions } from "../WorkflowStepActions";
import { useDateFormat } from "../dateFormat";
import { momentDate } from "../dateSerial";
import { taskSearchText, matchesAllWords, TASK_SEARCH_PLACEHOLDER } from "./taskSearch";
import { isCurrentModel, useSelectModel } from "./modelSelection";

// ── Start a workflow (dialog generated from context_schema) ──────────────────
//
// The workflow's context_schema is the single source of what an instance
// must be scoped by; this dialog renders one control per declared variable —
// a "Dimension member" variable becomes a member picker over /api/dimensions
// (already filtered by the caller's hidden rules, so a user scoped to Canada
// is offered exactly Canada), everything else a plain input. This is how a
// business user DEFINES what they are submitting for approval, instead of
// depending on a per-scope dashboard button frozen at design time. The
// server re-validates everything (ResolveStartContext rejects hidden
// and read-only members), so the picker filtering is UX, not the security boundary.
function StartWorkflowDialog({ def, dims, onClose }: { def: WorkflowDefPublic; dims: DevDimension[]; onClose: () => void }) {
  const qc = useQueryClient();
  // Dimension-member fields hold a LIST of selected codes; other fields a
  // single string. One instance is started per combination, because the
  // lock engine scopes an instance to a single member per context key —
  // and separate instances are the right semantics anyway: the approver
  // decides each country on its own, not all-or-nothing.
  const [values, setValues] = useState<Record<string, string>>({});
  const [multi, setMulti] = useState<Record<string, string[]>>({});
  const schema = def.context_schema ?? [];
  // Variables with a default open filled in with it (people may change it).
  const { data: defaults } = useQuery({
    queryKey: ["wf-start-defaults", def.id],
    queryFn: () => api.getWorkflowStartDefaults(def.id),
    enabled: schema.some(v => v.has_default),
    staleTime: 0,
  });
  const [prefilledFrom, setPrefilledFrom] = useState<typeof defaults>(undefined);
  if (defaults && prefilledFrom === undefined) {
    setPrefilledFrom(defaults);
    const single: Record<string, string> = {};
    const lists: Record<string, string[]> = {};
    for (const v of schema) {
      const d = defaults.values[v.key];
      if (!d) continue;
      if (v.data_type === "Dimension member" || v.data_type === "Metric") lists[v.key] = [d];
      else single[v.key] = d;
    }
    setValues(s => ({ ...single, ...s }));
    setMulti(s => ({ ...lists, ...s }));
  }
  const isMember = (v: { data_type?: string }) => v.data_type === "Dimension member";
  const isMetric = (v: { data_type?: string }) => v.data_type === "Metric";
  // Metric options for "Metric" context vars — an approval can scope the
  // crossing of dimension members AND specific metrics; hidden-filtered
  // server-side. Values are metric NAMES (the identity the lock matches).
  const { data: metricOptions = [] } = useQuery({
    queryKey: ["public-metrics"],
    queryFn: () => api.getMetrics(),
    enabled: schema.some(isMetric),
  });

  const combos = (() => {
    let out: Record<string, string>[] = [{}];
    for (const v of schema) {
      const options = isMember(v) || isMetric(v) ? (multi[v.key] ?? []) : [(values[v.key] ?? "").trim()];
      if (options.length === 0 || options.some(o => o === "")) return [];
      out = out.flatMap(c => options.map(o => ({ ...c, [v.key]: o })));
    }
    return out;
  })();
  const MAX_COMBOS = 20;

  const start = useMutation({
    mutationFn: async () => {
      for (const c of combos) {
        await api.startWorkflow(def.id, c);
      }
      return combos.length;
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["tasks"] });
      qc.invalidateQueries({ queryKey: ["my-wf-history"] });
    },
  });

  const membersFor = (dimensionID?: string) => {
    const dim = dims.find(d => d.id === dimensionID);
    if (!dim) return null;
    const codeByID = new Map(dim.members.map(m => [m.id, m.code]));
    // An instance locks its member and everything under it, so a member is
    // offered only when the caller may write all of that: neither it nor a
    // member under it is read-only for them (hidden ones are not listed at
    // all, and the server refuses both).
    const parentByID = new Map(dim.members.map(m => [m.id, m.parent_member_id]));
    const readOnly = new Set<string>();
    for (const m of dim.members) {
      if (m.access !== "read") continue;
      for (let id: string | null | undefined = m.id; id && !readOnly.has(id); id = parentByID.get(id)) {
        readOnly.add(id);
      }
    }
    return dim.members.map(m => ({
      code: m.code,
      label: m.label,
      parent_code: m.parent_member_id ? codeByID.get(m.parent_member_id) : undefined,
      startable: !readOnly.has(m.id),
    }));
  };
  const labelFor = (dimensionID: string | undefined, code: string) =>
    dims.find(d => d.id === dimensionID)?.members.find(m => m.code === code)?.label ?? code;

  return (
    <Dialog open onClose={onClose} title={`Start: ${def.name}`} width={440}>
      <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
        {def.description && <p className="mvx-admin-muted" style={{ fontSize: 13, margin: 0 }}>{def.description}</p>}
        {schema.length === 0 && (
          <p className="mvx-admin-muted" style={{ fontSize: 13, margin: 0 }}>This workflow needs no additional details.</p>
        )}
        {schema.map(v => {
          const members = isMember(v) ? membersFor(v.dimension_id) : null;
          const chosen = multi[v.key] ?? [];
          return (
            <Field key={v.key} label={v.label || v.key} required>
              {isMetric(v) ? (
                <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
                  <div style={{ display: "flex", gap: 6 }}>
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={metricOptions.length === 0 || chosen.length === metricOptions.length}
                      onClick={() => setMulti(s => ({ ...s, [v.key]: metricOptions.map(m => m.name) }))}
                    >
                      Select all ({metricOptions.length})
                    </Button>
                    {chosen.length > 0 && (
                      <Button size="sm" variant="ghost" onClick={() => setMulti(s => ({ ...s, [v.key]: [] }))}>
                        Clear
                      </Button>
                    )}
                  </div>
                  {chosen.length > 0 && (
                    <div style={{ display: "flex", gap: 6, flexWrap: "wrap" }}>
                      {chosen.map(name => (
                        <StatusBadge key={name} tone="brand">
                          {metricOptions.find(m => m.name === name)?.label || name}
                          <button
                            type="button"
                            aria-label={`Remove ${name}`}
                            onClick={() => setMulti(s => ({ ...s, [v.key]: (s[v.key] ?? []).filter(c => c !== name) }))}
                            style={{ marginLeft: 4, border: "none", background: "none", cursor: "pointer", color: "inherit", padding: 0 }}
                          >
                            ×
                          </button>
                        </StatusBadge>
                      ))}
                    </div>
                  )}
                  {/* Same searchable picker as dimension members — a flat
                      metric list is just a hierarchy with no parents. */}
                  <HierarchicalMemberSelect
                    id={`wf-ctx-${v.key}`}
                    ariaLabel={v.label || v.key}
                    members={metricOptions.map(m => ({ code: m.name, label: m.label || m.name }))}
                    value=""
                    placeholder={chosen.length ? "Add another metric…" : "Select a metric…"}
                    isSelectable={m => !chosen.includes(m.code)}
                    onChange={name => {
                      if (!name) return;
                      setMulti(s => ({ ...s, [v.key]: [...(s[v.key] ?? []), name] }));
                    }}
                  />
                </div>
              ) : isMember(v) ? (
                members ? (
                  <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
                    <div style={{ display: "flex", gap: 6 }}>
                      {(() => {
                        // Leaves only: selecting a parent already covers its
                        // whole subtree via the lock's ancestor cascade, so
                        // "all" means every leaf, without redundant combos.
                        const leaves = members.filter(m => m.startable && !members.some(x => x.parent_code === m.code)).map(m => m.code);
                        return (
                          <Button
                            size="sm"
                            variant="ghost"
                            disabled={leaves.length === 0 || leaves.every(c => chosen.includes(c))}
                            onClick={() => setMulti(s => ({ ...s, [v.key]: leaves }))}
                          >
                            Select all ({leaves.length})
                          </Button>
                        );
                      })()}
                      {chosen.length > 0 && (
                        <Button size="sm" variant="ghost" onClick={() => setMulti(s => ({ ...s, [v.key]: [] }))}>
                          Clear
                        </Button>
                      )}
                    </div>
                    {chosen.length > 0 && (
                      <div style={{ display: "flex", gap: 6, flexWrap: "wrap" }}>
                        {chosen.map(code => (
                          <StatusBadge key={code} tone="brand">
                            {labelFor(v.dimension_id, code)}
                            <button
                              type="button"
                              aria-label={`Remove ${code}`}
                              onClick={() => setMulti(s => ({ ...s, [v.key]: (s[v.key] ?? []).filter(c => c !== code) }))}
                              style={{ marginLeft: 4, border: "none", background: "none", cursor: "pointer", color: "inherit", padding: 0 }}
                            >
                              ×
                            </button>
                          </StatusBadge>
                        ))}
                      </div>
                    )}
                    <HierarchicalMemberSelect
                      id={`wf-ctx-${v.key}`}
                      ariaLabel={v.label || v.key}
                      members={members}
                      value=""
                      placeholder={chosen.length ? "Add another…" : "Select…"}
                      isSelectable={m => m.startable && !chosen.includes(m.code)}
                      onChange={code => {
                        if (!code) return;
                        setMulti(s => ({ ...s, [v.key]: [...(s[v.key] ?? []), code] }));
                      }}
                    />
                  </div>
                ) : (
                  <InlineAlert tone="warning">
                    The dimension this field points at is not in the current revision — ask a developer to update the workflow.
                  </InlineAlert>
                )
              ) : (
                <TextInput
                  type={v.data_type === "Number" ? "number" : "text"}
                  value={values[v.key] ?? ""}
                  onChange={e => setValues(s => ({ ...s, [v.key]: e.target.value }))}
                />
              )}
              {defaults?.errors[v.key] && (
                <span className="mvx-admin-muted" style={{ fontSize: 12 }}>
                  <Txt>Its default could not be worked out:</Txt> {defaults.errors[v.key]}
                </span>
              )}
            </Field>
          );
        })}
        {combos.length > MAX_COMBOS && (
          <InlineAlert tone="warning">
            {combos.length} requests would be started — reduce the selection to at most {MAX_COMBOS}.
          </InlineAlert>
        )}
        {start.isSuccess ? (
          <>
            <InlineAlert tone="success">
              {start.data === 1
                ? "Submitted. Its data is locked while an approval of it is open, and stays locked once approved."
                : `${start.data} requests submitted. Each one's data is locked while an approval of it is open, and stays locked once approved.`}
            </InlineAlert>
            <Button variant="primary" onClick={onClose}>Done</Button>
          </>
        ) : (
          <>
            {start.isError && <div className="mvx-admin-error">{(start.error as Error).message}</div>}
            <div style={{ display: "flex", gap: 8, justifyContent: "flex-end" }}>
              <Button onClick={onClose}>Cancel</Button>
              <Button
                variant="primary"
                disabled={combos.length === 0 || combos.length > MAX_COMBOS || start.isPending}
                loading={start.isPending}
                loadingLabel="Submitting…"
                onClick={() => start.mutate()}
              >
                {combos.length > 1 ? `Submit ${combos.length} requests` : "Submit"}
              </Button>
            </div>
          </>
        )}
      </div>
    </Dialog>
  );
}

export function StartWorkflowSection() {
  const { data: defs = [] } = useQuery({ queryKey: ["wf-defs"], queryFn: api.listWorkflowDefinitions });
  const { data: dims = [] } = useQuery({ queryKey: ["public-dims"], queryFn: api.getDimensions });
  const [active, setActive] = useState<WorkflowDefPublic | null>(null);

  const manual = defs.filter(d => d.trigger_event === "manual" && d.may_start !== false);
  if (manual.length === 0) return null;

  return (
    <div style={{ marginBottom: 16 }}>
      <div style={{ fontSize: 13, fontWeight: 600, marginBottom: 8 }}>Start a workflow</div>
      <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
        {manual.map(d => (
          <div key={d.id} className="mvx-panel" style={{ padding: "10px 14px", display: "flex", alignItems: "center", gap: 12 }}>
            <div style={{ flex: 1 }}>
              <div style={{ fontWeight: 600, fontSize: 13 }}>{d.name}</div>
              {d.description && <div className="mvx-admin-muted" style={{ fontSize: 12 }}>{d.description}</div>}
            </div>
            <Button size="sm" leadingIcon={<Play size={13} />} onClick={() => setActive(d)}>Start</Button>
          </div>
        ))}
      </div>
      {active && <StartWorkflowDialog def={active} dims={dims as DevDimension[]} onClose={() => setActive(null)} />}
    </div>
  );
}

export function StepTypeIcon({ type, size = 16 }: { type: string; size?: number }) {
  const props = { size, "aria-hidden": true as const, style: { flexShrink: 0, color: "var(--color-text-muted)" } };
  switch (type) {
    case "approval": return <BadgeCheck {...props} />;
    case "condition": return <GitFork {...props} />;
    case "notification": return <Bell {...props} />;
    default: return <CheckSquare {...props} />;
  }
}

// The task the inbox showed last: a task of another model switches the
// console to that model, which may draw the inbox anew.
let lastSelectedTask: string | null = null;

const STEP_KIND: Record<string, string> = { approval: "Approval", condition: "Decision", notification: "Notification" };

/** What a decision did, for the confirmation that names it. */
function outcomeWords(t: Task, decision: string): string {
  switch (decision) {
    case "approve": return "approved";
    case "reject": return "rejected";
    case "true": return "continued as true";
    case "false": return "continued as false";
    default: return `done (${t.completion_label || "Complete"})`;
  }
}

/** Below this width the selected task opens as a drawer over the list. */
const NARROW_INBOX = "(max-width: 1199px)";

export function WorkflowInbox() {
  const qc = useQueryClient();
  const selectModel = useSelectModel();
  const dateFormat = useDateFormat();
  const { data: tasks = [], isLoading, isError, error, refetch } = useQuery({
    queryKey: ["tasks"],
    queryFn: api.getTasks,
    refetchInterval: 10_000,
  });

  // The confirmation names the task and the outcome; a failure stays beside
  // the task with its comment kept, until the next attempt.
  const [done, setDone] = useState<string>("");
  const complete = useMutation({
    mutationFn: ({ stepId, decision, comment, tenantId }: { stepId: string; decision: string; comment: string; tenantId?: string; label: string }) =>
      api.completeTask(stepId, decision, comment, tenantId),
    onSuccess: (_, v) => {
      setDone(v.label);
      setComment((c) => { const n = { ...c }; delete n[v.stepId]; return n; });
      qc.invalidateQueries({ queryKey: ["tasks"] });
    },
  });

  const [comment, setComment] = useState<Record<string, string>>({});
  const [query, setQuery] = useState("");
  const [selectedId, setSelectedIdState] = useState<string | null>(() => lastSelectedTask);
  const setSelectedId = (id: string | null) => { lastSelectedTask = id; setSelectedIdState(id); };
  // At narrow widths the task is a drawer, open once a task is chosen.
  const [drawerOpen, setDrawerOpen] = useState(false);
  const detailRef = useRef<HTMLElement>(null);
  const listRef = useRef<HTMLUListElement>(null);

  useEffect(() => {
    if (!drawerOpen) return;
    const onKey = (e: KeyboardEvent) => { if (e.key === "Escape") closeDrawer(); };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [drawerOpen]);

  if (isLoading) return <LoadingState label="Loading tasks…" />;
  if (isError) {
    return (
      <InlineAlert tone="danger">
        Tasks could not be loaded: {(error as Error)?.message ?? "request failed"}.{" "}
        <Button size="sm" onClick={() => { void refetch(); }}>Retry</Button>
      </InlineAlert>
    );
  }
  if (tasks.length === 0) {
    return (
      <div className="mvx-admin-stack">
        {done && <p className="mvx-queue__done" role="status">{done}</p>}
        <EmptyState label="No pending tasks. You're all caught up." />
        <StartWorkflowSection />
      </div>
    );
  }

  const now = new Date();
  const isDueSoon = (dueAt?: string) => {
    if (!dueAt) return false;
    return new Date(dueAt).getTime() - now.getTime() < 24 * 60 * 60 * 1000;
  };

  const shown = tasks.filter((t: Task) => matchesAllWords(taskSearchText(t, (d) => momentDate(d, dateFormat), now), query));
  const selected = shown.find((t) => t.id === selectedId) ?? shown[0];

  function closeDrawer() {
    setDrawerOpen(false);
    window.setTimeout(() => listRef.current?.querySelector<HTMLElement>('[aria-current="true"]')?.focus(), 0);
  }

  // Choosing a task of another model switches the consoles to it, so its
  // history, dashboards and grids are the task's (owner decision
  // 2026-11-09); the application list tells a switch in place from one into
  // another tenant, which reloads.
  const choose = async (t: Task) => {
    setSelectedId(t.id);
    setDone("");
    if (window.matchMedia?.(NARROW_INBOX).matches) {
      setDrawerOpen(true);
      window.setTimeout(() => detailRef.current?.focus(), 0);
    }
    if (t.application_id) {
      await qc.ensureQueryData({ queryKey: ["apps"], queryFn: api.getApps });
      if (!isCurrentModel(qc, t.application_id, t.model_id)) selectModel(t.application_id, t.model_id ?? null);
    }
  };

  const dueBadge = (t: Task) => {
    if (!t.due_at) return null;
    const overdue = new Date(t.due_at) < now;
    return (
      <StatusBadge tone={overdue ? "danger" : isDueSoon(t.due_at) ? "warning" : "neutral"}>
        {overdue && <AlertTriangle size={11} aria-hidden="true" style={{ marginRight: 3, verticalAlign: -1 }} />}
        <Txt>{overdue ? "Overdue" : "Due"}</Txt> {momentDate(t.due_at, dateFormat)}
      </StatusBadge>
    );
  };

  const t = selected;
  const commentVal = t ? comment[t.id] ?? "" : "";
  const canSubmit = !!t && (!t.required_comment || commentVal.trim().length > 0);

  return (
    // The tasks waiting for the person first, the workflows they may start
    // after them (owner, 2026-12-17: tasks first).
    <div className="mvx-admin-stack">
      <Toolbar>
        <ToolbarGroup>
          <SearchInput placeholder={TASK_SEARCH_PLACEHOLDER} value={query} onChange={(e) => setQuery(e.target.value)} width={340} aria-label="Search tasks" />
          <span className="mvx-admin-muted">{shown.length} of {tasks.length}</span>
        </ToolbarGroup>
      </Toolbar>
      {done && <p className="mvx-queue__done" role="status">{done}</p>}
      {shown.length === 0 && <EmptyState label={`No task matches “${query.trim()}”.`} />}
      {shown.length > 0 && (
        <div className={["mvx-queue", drawerOpen ? "mvx-queue--drawer-open" : ""].filter(Boolean).join(" ")}>
          <ul className="mvx-queue__list" aria-label="Tasks" ref={listRef}>
            {shown.map((x: Task) => {
              const other = x.application_id && !isCurrentModel(qc, x.application_id, x.model_id) && x.model_name;
              const isSel = x.id === t?.id;
              return (
                <li key={x.id}>
                  <button
                    type="button"
                    className={["mvx-queue__item", isSel ? "mvx-queue__item--selected" : "", x.due_at && new Date(x.due_at) < now ? "mvx-queue__item--overdue" : ""].filter(Boolean).join(" ")}
                    aria-current={isSel || undefined}
                    title={other ? `Opens ${x.model_name}` : undefined}
                    onClick={() => { void choose(x); }}
                  >
                    <StepTypeIcon type={x.step_type} size={18} />
                    <span className="mvx-queue__item-text">
                      <span className="mvx-queue__item-name">{x.step_name || x.step_def_id}</span>
                      <span className="mvx-queue__item-meta">
                        {x.workflow_name}
                        {x.model_name && <span> · <Txt>Model</Txt>: {x.model_name}</span>}
                        {x.requested_by && <span> · requested by {x.requested_by}</span>}
                        {x.context?.revision && <span> · {x.context.revision}</span>}
                      </span>
                    </span>
                    <span className="mvx-queue__item-side">
                      {dueBadge(x)}
                      <span className="mvx-admin-muted">{momentDate(x.created_at, dateFormat)}</span>
                    </span>
                  </button>
                </li>
              );
            })}
          </ul>

          {t && (
            <section className="mvx-queue__detail" aria-label="Selected task" tabIndex={-1} ref={detailRef}>
              <div className="mvx-queue__detail-head">
                <div style={{ minWidth: 0 }}>
                  <div className="mvx-queue__detail-title">{t.step_name || t.step_def_id}</div>
                  <div className="mvx-queue__detail-subtitle">
                    {STEP_KIND[t.step_type] ?? "Task"} · {t.workflow_name}
                  </div>
                </div>
                <IconButton className="mvx-queue__close" aria-label="Close the task" title="Close" size={28} onClick={closeDrawer}>
                  <X size={16} />
                </IconButton>
              </div>
              <div className="mvx-queue__detail-body">
                {t.rework_count ? (
                  <InlineAlert tone="warning"><strong>Sent back for rework ({t.rework_count})</strong> <Txt>{t.rework_note?.replace(/^Sent back for rework \(\d+\) /, "")}</Txt></InlineAlert>
                ) : null}
                {t.instructions && (
                  <div className="mvx-queue__section">
                    <div className="mvx-queue__section-title">What needs a decision</div>
                    <p className="mvx-queue__instructions">{t.instructions}</p>
                  </div>
                )}
                {/* The server-resolved display names ("Canada (CA)", metric
                    names); the raw context map is the fallback. */}
                <TaskContextSummary contextDisplay={t.context_display} context={t.context} />
                {t.due_at && <div className="mvx-queue__due">{dueBadge(t)}</div>}

                <label className="mvx-queue__section">
                  <span className="mvx-queue__section-title">Comment</span>
                  <Textarea
                    placeholder={t.required_comment ? "Comment required" : "Comment (optional)"}
                    value={commentVal}
                    error={Boolean(t.required_comment && !commentVal.trim())}
                    onChange={(e) => setComment((c) => ({ ...c, [t.id]: e.target.value }))}
                    rows={3}
                    style={{ resize: "vertical" }}
                  />
                </label>
                {t.required_comment && !commentVal.trim() && (
                  <div className="mvx-admin-error">Comment is required.</div>
                )}
              </div>
              <div className="mvx-queue__detail-foot">
                <WorkflowStepActions
                  stepType={t.step_type}
                  completionLabel={t.completion_label}
                  condition={t.condition}
                  disabled={complete.isPending || !canSubmit}
                  onDecide={(decision) => complete.mutate({ stepId: t.id, decision, comment: commentVal, tenantId: t.tenant_id, label: `“${t.step_name || t.step_def_id}” ${outcomeWords(t, decision)}.` })}
                />
                {complete.isError && complete.variables?.stepId === t.id && (
                  <div className="mvx-admin-error" role="alert">Not submitted: {(complete.error as Error)?.message ?? String(complete.error)}. Your comment is kept; try again.</div>
                )}
              </div>
            </section>
          )}
          {drawerOpen && <div className="mvx-queue__backdrop" aria-hidden="true" onClick={closeDrawer} />}
        </div>
      )}
      <StartWorkflowSection />
    </div>
  );
}
