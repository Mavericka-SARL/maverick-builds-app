import { firstParagraph } from "../firstParagraph";
import React, { useState } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2, Plus, Pencil, RefreshCw, ArrowRight } from "lucide-react";
import { api, withTenant, type AdminModel, type AdminTenant, type ApiError } from "../../api/client";
import { DetailsEditor } from "../DetailsEditor";
import { ModelCheckSection } from "./ModelCheckTab";
import { formatIsoDate } from "../dateSerial";
import { Button, IconButton, TextInput, Select, Field, Toolbar, ToolbarGroup, LoadingState, EmptyState, StatusBadge, RevisionBadge, KindTag, kindHint, useConfirm, useCollapsed, CollapseToggle, Txt, SearchInput, SELECTED_APP_KEY } from "../../ui";

function DevModelRevisions({
  model,
  appId,
  tenantId,
  revisionId,
  match = "",
  onSelect,
}: {
  model: AdminModel;
  appId: string;
  /** The tenant the model belongs to: the list spans databases, and each
   *  revision action is addressed to the model's own (X-Tenant-Id). */
  tenantId: string;
  revisionId: string;
  /** A search (lower case) the revisions shown must contain: empty shows all. */
  match?: string;
  onSelect: (id: string, name: string) => void;
}) {
  const qc = useQueryClient();
  const at = <T,>(call: () => Promise<T>): Promise<T> => (tenantId ? withTenant(tenantId, call) : call());
  const [showNew, setShowNew] = useState(false);
  const [newName, setNewName] = useState("");

  // Source revision for copying: prefer the global working revision if it belongs to THIS model,
  // otherwise fall back to the model's active revision, then the latest revision in the list.
  const localRevs = model.revisions ?? [];
  const globalRevInThisModel = localRevs.find((r) => r.id === revisionId);
  const activeRev = localRevs.find((r) => r.name === model.active_revision);
  const sourceRevId = (globalRevInThisModel ?? activeRev ?? localRevs[localRevs.length - 1])?.id ?? "";

  const inv = () => {
    qc.invalidateQueries({ queryKey: ["dev-applications"] });
    // Tenant admin › Applications lists the same revisions.
    qc.invalidateQueries({ queryKey: ["admin-tenants"] });
    qc.invalidateQueries({ queryKey: ["dev-model"] });
    qc.invalidateQueries({ queryKey: ["dev-dimensions"] });
    // The live revision the User and Business Admin groups work in, and
    // the Models list naming it: after Set active (or a rename or delete)
    // User › Dashboards kept the old live revision until a reload, so an
    // AI draft no longer live went on showing, without the access rules
    // Set active had moved to the new one (2026-11-17).
    qc.invalidateQueries({ queryKey: ["demo"] });
    qc.invalidateQueries({ queryKey: ["apps"] });
  };

  const create = useMutation({
    mutationFn: () => {
      localStorage.setItem("selected_app_id", appId);
      // This row's model, not whichever model the server would resolve.
      return at(() => api.createDevRevision(model.id, newName.trim(), sourceRevId || undefined));
    },
    onSuccess: (data) => {
      inv();
      setShowNew(false);
      setNewName("");
      onSelect(data.id, newName.trim());
    },
  });

  const activate = useMutation({
    mutationFn: (id: string) => at(() => api.activateDevRevision(id)),
    onSuccess: () => inv(),
  });

  // Recalculates every calculated metric of a revision, for values a
  // recalculation cut short (a restart) left stale: passes otherwise start
  // only from writes and edits.
  const recalc = useMutation({
    mutationFn: (id: string) => at(() => api.recalculateDevRevision(id)),
  });

  // A revision someone or something removed since the list was read (a
  // discarded AI draft, another tab) answers 404: it is gone, as asked, so
  // the list is read again rather than keeping the row beside "Not
  // deleted: revision not found" (reported 2026-10-29).
  const del = useMutation({
    mutationFn: (id: string) => at(() => api.deleteDevRevision(id)).catch((e: Partial<ApiError>) => {
      if (e.status === 404) return { status: "deleted" };
      throw e;
    }),
    onSuccess: (_, id) => {
      inv();
      if (revisionId === id) onSelect("", "");
    },
  });
  // A revision is renamed in its row — the live one too, whose name the
  // header shows every business user (an AI draft came in named by its
  // time, 2026-11-08).
  const [renaming, setRenaming] = useState<{ id: string; name: string } | null>(null);
  const rename = useMutation({
    mutationFn: (v: { id: string; name: string }) => at(() => api.renameDevRevision(v.id, v.name.trim())),
    onSuccess: (data) => {
      inv();
      setRenaming(null);
      if (revisionId === data.id) onSelect(data.id, data.name);
    },
  });
  const { confirm, confirmElement } = useConfirm();

  // The revisions this row shows: all of them, or those a search names.
  const shown = match ? localRevs.filter((r) => r.name.toLowerCase().includes(match)) : localRevs;
  const created = (iso?: string) => (iso ? formatIsoDate(iso.slice(0, 10), model.date_format ?? "") : "");

  // Rows of the revision tree under the model's row: one per revision, then
  // the messages and New revision at the end of the branch.
  return (
    <>
      {localRevs.length === 0 && (
        <tr className="mvx-revision-tree__note-row"><td colSpan={4}><p className="mvx-admin-muted mvx-revision-tree__branch mvx-revision-tree__branch--last">No revisions yet.</p></td></tr>
      )}

      {shown.map((s) => {
        const isWorking = s.id === revisionId;
        const isLive = s.name === model.active_revision;
        // A large revision takes a while to delete: the row says so and
        // takes no further clicks until the server answers.
        const isDeleting = del.isPending && del.variables === s.id;
        const select = () => { if (isDeleting) return; localStorage.setItem("selected_app_id", appId); onSelect(s.id, s.name); };
        return (
          <tr
            key={s.id}
            className={["mvx-admin-revision", isWorking ? "mvx-admin-revision--working" : "", isLive ? "mvx-revision-tree__live" : ""].filter(Boolean).join(" ")}
            style={{ cursor: isDeleting ? "progress" : "pointer", opacity: isDeleting ? 0.6 : undefined }}
            aria-busy={isDeleting || undefined}
            aria-current={isWorking || undefined}
            onClick={select}
          >
            <td>
              <div className="mvx-revision-tree__branch">
                {renaming?.id === s.id ? (
                  <div className="mvx-admin-inline-form" onClick={(e) => e.stopPropagation()}>
                    <TextInput
                      aria-label={`New name of revision ${s.name}`}
                      value={renaming.name}
                      onChange={(e) => setRenaming({ id: s.id, name: e.target.value })}
                      onKeyDown={(e) => {
                        if (e.key === "Enter" && renaming.name.trim()) rename.mutate(renaming);
                        if (e.key === "Escape") setRenaming(null);
                      }}
                      autoFocus
                      style={{ width: 220, maxWidth: "100%" }}
                    />
                    <Button size="sm" variant="primary" disabled={!renaming.name.trim()} loading={rename.isPending} loadingLabel="Saving…" onClick={() => rename.mutate(renaming)}>
                      Save
                    </Button>
                    <Button size="sm" onClick={() => setRenaming(null)}>Cancel</Button>
                  </div>
                ) : (
                  <div className="mvx-admin-revision__name">{s.name}</div>
                )}
                {/* What the revision is to whom: business users work in the
                    live one, the developer edits the one they selected. */}
                {(isLive || isWorking) && (
                  <div className="mvx-revision-tree__role">
                    {isLive && isWorking ? "Business users work here, and you edit it" : isLive ? "Business users work here" : "Your editing revision"}
                  </div>
                )}
                <div className="mvx-admin-revision__meta">{isDeleting ? "Deleting…" : s.id.slice(0, 8)}</div>
              </div>
            </td>
            <td>
              <div className="mvx-revision-tree__status">
                {isLive && <RevisionBadge status="live" label="Live" />}
                {isWorking && <StatusBadge tone="brand">Working</StatusBadge>}
                {!isLive && !isWorking && <RevisionBadge status="inactive" label="Not live" />}
              </div>
            </td>
            <td className="mvx-revision-tree__date"><Txt>{created(s.created_at)}</Txt></td>
            <td>
              <div className="mvx-revision-tree__actions">
                <span className="mvx-revision-tree__action-group">
                {!isWorking && (
                  <Button
                    size="sm"
                    variant="ghost"
                    aria-label={`Open revision ${s.name}`}
                    title="Make it your editing revision"
                    trailingIcon={<ArrowRight size={13} />}
                    disabled={isDeleting}
                    onClick={(e) => { e.stopPropagation(); select(); }}
                  >
                    Open
                  </Button>
                )}
                {/* Set active + Delete — not offered on the live revision */}
                {!isLive && (
                  <Button
                    size="sm"
                    title="Set as active revision"
                    disabled={activate.isPending || isDeleting}
                    onClick={async (e) => {
                      e.stopPropagation();
                      // The model check's summary of what goes live with it
                      // (advice: without it, the confirmation stands alone).
                      let summary = "";
                      try {
                        const rep = await api.getModelCheck(s.id);
                        const errors = rep.counts.error ?? 0, warnings = rep.counts.warning ?? 0;
                        if (errors + warnings > 0) {
                          const titles = [...new Set(rep.findings.filter(f => !f.ignored && f.severity !== "info").map(f => f.title))].slice(0, 3);
                          summary = ` The model check finds ${errors} error${errors === 1 ? "" : "s"} and ${warnings} warning${warnings === 1 ? "" : "s"} in it (${titles.join("; ")}) — see Model check on Developer › Models.`;
                        }
                      } catch { /* no summary */ }
                      confirm({ title: "Set as active revision?", body: `"${s.name}" becomes the live revision everyone sees.${summary} This can be changed again later.`, confirmLabel: "Set active", destructive: false, onConfirm: () => activate.mutate(s.id) });
                    }}
                  >
                    Set active
                  </Button>
                )}
                </span>
                <span className="mvx-revision-tree__action-group">
                <IconButton
                  aria-label={`Rename revision ${s.name}`}
                  title="Rename revision"
                  size={28}
                  disabled={isDeleting || rename.isPending}
                  onClick={(e) => { e.stopPropagation(); rename.reset(); setRenaming({ id: s.id, name: s.name }); }}
                >
                  <Pencil size={14} />
                </IconButton>
                <IconButton
                  aria-label={`Recalculate revision ${s.name}`}
                  title="Recalculate every calculated metric of this revision"
                  size={28}
                  disabled={recalc.isPending || isDeleting}
                  onClick={(e) => { e.stopPropagation(); recalc.mutate(s.id); }}
                >
                  <RefreshCw size={14} />
                </IconButton>
                {!isLive && (
                  <IconButton
                    aria-label={`Delete revision ${s.name}`}
                    title="Delete revision"
                    danger
                    size={28}
                    disabled={del.isPending}
                    onClick={(e) => {
                      e.stopPropagation();
                      confirm({ title: "Delete revision?", body: `This permanently removes "${s.name}". This cannot be undone.`, confirmLabel: "Delete revision", onConfirm: () => del.mutate(s.id) });
                    }}
                  >
                    <Trash2 size={14} />
                  </IconButton>
                )}
                {/* The live revision is not deleted: its slot stays, so the
                    icons line up from row to row. */}
                {isLive && <span className="mvx-revision-tree__slot" aria-hidden="true" />}
                </span>
              </div>
            </td>
          </tr>
        );
      })}
      {match && shown.length === 0 && localRevs.length > 0 && (
        <tr className="mvx-revision-tree__note-row"><td colSpan={4}><p className="mvx-admin-muted mvx-revision-tree__branch">No revision of this model matches.</p></td></tr>
      )}

      <tr className="mvx-revision-tree__note-row mvx-revision-tree__new">
        <td colSpan={4}>
          <div className="mvx-revision-tree__branch mvx-revision-tree__branch--last">
            {rename.isError && <p className="mvx-admin-error" role="alert">Not renamed: {(rename.error as Error).message}</p>}
            {del.isError && <p className="mvx-admin-error" role="alert">Not deleted: {(del.error as Error).message}</p>}
            {activate.isError && <p className="mvx-admin-error" role="alert">Not activated: {(activate.error as Error).message}</p>}
            {recalc.isError && <p className="mvx-admin-error" role="alert">Not recalculated: {(recalc.error as Error).message}</p>}
            {recalc.isSuccess && (
              <p className="mvx-admin-muted" role="status">
                {recalc.data.metrics > 0
                  ? `Recalculating ${recalc.data.metrics} calculated metric${recalc.data.metrics === 1 ? "" : "s"} — grids show them as pending until it lands.`
                  : "This revision has no calculated metric to recalculate."}
              </p>
            )}
            {/* New revision */}
            {showNew ? (
              <div className="mvx-admin-inline-form">
                <TextInput
                  value={newName}
                  onChange={(e) => setNewName(e.target.value)}
                  onKeyDown={(e) => { if (e.key === "Enter" && newName.trim()) create.mutate(); if (e.key === "Escape") setShowNew(false); }}
                  placeholder="Revision name…"
                  autoFocus
                  style={{ width: 220, maxWidth: "100%" }}
                />
                <Button
                  variant="primary"
                  size="sm"
                  disabled={!newName.trim()}
                  loading={create.isPending}
                  loadingLabel="Saving…"
                  onClick={() => create.mutate()}
                >
                  Save
                </Button>
                <Button size="sm" onClick={() => setShowNew(false)}>Cancel</Button>
              </div>
            ) : (
              <Button size="sm" variant="ghost" leadingIcon={<Plus size={13} />} onClick={() => { setShowNew(true); setNewName(""); }}>
                New revision
              </Button>
            )}
            {confirmElement}
          </div>
        </td>
      </tr>
    </>
  );
}

/**
 * New application and New model, at the top of Developer › Models. Creating them
 * belongs to the tenant admin (and platform admin): the bar offers only the
 * tenants of this list that the person administers, and is absent for a
 * developer alone, whose guide sends them to their tenant admin.
 */
function CreateBar({ tenants, start }: { tenants: AdminTenant[]; start?: React.ReactNode }) {
  const qc = useQueryClient();
  const { data: adminTenants = [] } = useQuery({ queryKey: ["admin-tenants"], queryFn: api.getAdminTenants });
  const administered = new Set(adminTenants.map((t) => t.id));
  const own = tenants.filter((t) => administered.has(t.id));
  const apps = own.flatMap((t) => (t.applications ?? []).map((a) => ({ id: a.id, name: a.name, tenantId: t.id, tenantName: t.name })));

  const [open, setOpen] = useState<"" | "app" | "model">("");
  const [name, setName] = useState("");
  const [tenantId, setTenantId] = useState("");
  const [appId, setAppId] = useState("");

  const inv = () => {
    qc.invalidateQueries({ queryKey: ["dev-applications"] });
    qc.invalidateQueries({ queryKey: ["admin-tenants"] });
  };
  const show = (which: "app" | "model", app = "") => {
    setOpen((cur) => (cur === which && !app ? "" : which));
    setName("");
    setTenantId(own[0]?.id ?? "");
    setAppId(app || apps[0]?.id || "");
  };
  const createApp = useMutation({
    mutationFn: () => api.createAdminApplication({ customer_id: tenantId || own[0].id, name: name.trim(), mode: "planning" }),
    // A new application is empty: go straight on to its first model.
    onSuccess: (data) => { inv(); show("model", data.id); },
  });
  const createModel = useMutation({
    mutationFn: () => {
      const app = apps.find((a) => a.id === appId);
      return withTenant(app?.tenantId ?? "", () => api.createAdminModel({ application_id: appId, name: name.trim(), storage_type: "oltp" }));
    },
    onSuccess: () => { inv(); setOpen(""); setName(""); },
  });

  if (own.length === 0) return start ? <Toolbar><ToolbarGroup>{start}</ToolbarGroup></Toolbar> : null;
  const pending = open === "app" ? createApp : createModel;
  const submit = () => { if (name.trim() && (open === "app" || appId)) pending.mutate(); };
  const multiTenant = own.length > 1;

  return (
    <>
      <Toolbar>
        {start && <ToolbarGroup>{start}</ToolbarGroup>}
        <ToolbarGroup align="end">
          <Button leadingIcon={open === "app" ? undefined : <Plus size={14} />} onClick={() => show("app")}>
            {open === "app" ? "Cancel" : "New application"}
          </Button>
          <Button leadingIcon={open === "model" ? undefined : <Plus size={14} />} disabled={apps.length === 0 && open !== "model"} onClick={() => show("model")}>
            {open === "model" ? "Cancel" : "New model"}
          </Button>
        </ToolbarGroup>
      </Toolbar>
      {open && (
        <div className="mvx-panel" style={{ padding: 16 }}>
          <div style={{ display: "flex", gap: 12, flexWrap: "wrap", alignItems: "flex-end" }}>
            {open === "app" && multiTenant && (
              <Field label="Tenant">
                <Select value={tenantId} onChange={(e) => setTenantId(e.target.value)} style={{ width: 200 }}>
                  {own.map((t) => <option key={t.id} value={t.id}>{t.name}</option>)}
                </Select>
              </Field>
            )}
            {open === "model" && (
              <Field label="Application">
                <Select value={appId} onChange={(e) => setAppId(e.target.value)} style={{ width: 220 }}>
                  {apps.map((a) => <option key={a.id} value={a.id}>{multiTenant ? `${a.tenantName} · ${a.name}` : a.name}</option>)}
                </Select>
              </Field>
            )}
            <Field label={open === "app" ? "Application name" : "Model name"}>
              <TextInput
                value={name}
                onChange={(e) => setName(e.target.value)}
                onKeyDown={(e) => { if (e.key === "Enter") submit(); if (e.key === "Escape") setOpen(""); }}
                placeholder={open === "app" ? "e.g. Finance" : "e.g. Budget 2027"}
                style={{ width: 220 }}
                autoFocus
              />
            </Field>
            <Button variant="primary" disabled={!name.trim() || (open === "model" && !appId)} loading={pending.isPending} loadingLabel="Creating…" onClick={submit}>
              {open === "app" ? "Create application" : "Create model"}
            </Button>
          </div>
          {open === "model" && <p className="mvx-admin-muted" style={{ margin: "10px 0 0" }}>A new model comes with one empty revision, <strong>Revision 1</strong>. Click it under the model to start building.</p>}
          {pending.isError && <p className="mvx-admin-error" role="alert">{(pending.error as Error).message}</p>}
        </div>
      )}
    </>
  );
}

export function DevApplicationsTab({
  revisionId,
  revisionName,
  defaultRevisionPending = false,
  canCreate = false,
  onSelect,
}: {
  revisionId: string;
  revisionName: string;
  /** The console is still asking for the default model's revisions; until it
      answers, revisionId is "" only because the answer has not arrived. */
  defaultRevisionPending?: boolean;
  /** The person holds tenant or platform admin, so may create applications
      and models (in the tenants they administer). */
  canCreate?: boolean;
  onSelect: (id: string, name: string) => void;
}) {
  const { data: tenants = [], isLoading } = useQuery({
    queryKey: ["dev-applications"],
    queryFn: api.getDevApplications,
  });
  const qc = useQueryClient();
  const { isCollapsed, toggle } = useCollapsed();
  // Renaming and describing an application or model belongs to whoever may
  // create them: the administrator of that row's tenant.
  const { data: adminTenants = [] } = useQuery({ queryKey: ["admin-tenants"], queryFn: api.getAdminTenants, enabled: canCreate });
  const administered = new Set(adminTenants.map((t) => t.id));
  const canEdit = (tenantId: string) => canCreate && administered.has(tenantId);
  // The row being edited: "app:<id>" or "model:<id>".
  const [editing, setEditing] = useState("");
  // Find a model or revision: a model named by the search shows every
  // revision, otherwise only the revisions it names; it opens collapsed rows.
  const [search, setSearch] = useState("");
  const q = search.trim().toLowerCase();
  const setDefault = useMutation({
    mutationFn: ({ modelId, tenantId }: { modelId: string; tenantId: string }) =>
      withTenant(tenantId, () => api.setDefaultModel(modelId)),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["dev-applications"] });
      // The default drives what /api/demo and every business list resolve.
      qc.invalidateQueries({ queryKey: ["demo"] });
    },
  });

  const apps = tenants.flatMap((t) => t.applications ?? []);
  // The list spans every database the caller reaches; an action on a row is
  // addressed to the row's tenant.
  const tenantOfApp = new Map(tenants.flatMap((t) => (t.applications ?? []).map((a) => [a.id, t.id] as const)));

  // With no working revision and none in the default model, fall back to the
  // most recently created revision. It waits for the default model's answer:
  // deciding before it arrived picked the newest revision of ANY model, so
  // which model Build (and Triggers) opened in depended on request timing.
  // An application of a tenant the person administers but is no developer
  // of opens here, and builds nowhere: it is never the fallback (O201).
  React.useEffect(() => {
    if (revisionId || isLoading || defaultRevisionPending || apps.length === 0) return;
    const allScenarios = apps.filter((a) => a.can_build !== false).flatMap((a) => a.models.flatMap((m) =>
      (m.revisions ?? []).map((s) => ({ ...s, modelId: m.id, appId: a.id }))
    ));
    if (allScenarios.length === 0) return;
    const last = allScenarios.sort((a, b) =>
      (b.created_at ?? "").localeCompare(a.created_at ?? "")
    )[0];
    localStorage.setItem("selected_app_id", last.appId);
    onSelect(last.id, last.name);
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isLoading, defaultRevisionPending]);

  if (isLoading) return <LoadingState />;
  const searchBox = apps.length > 0 ? (
    <SearchInput value={search} onChange={(e) => setSearch(e.target.value)} placeholder="Find a model or revision…" aria-label="Find a model or revision" width={280} />
  ) : null;
  const createBar = canCreate ? <CreateBar tenants={tenants} start={searchBox} /> : searchBox && <Toolbar><ToolbarGroup>{searchBox}</ToolbarGroup></Toolbar>;
  const modelNamed = (appName: string, m: AdminModel) => !q || m.name.toLowerCase().includes(q) || appName.toLowerCase().includes(q);
  const modelShown = (appName: string, m: AdminModel) => modelNamed(appName, m) || (m.revisions ?? []).some((r) => r.name.toLowerCase().includes(q));
  const shownApps = q ? apps.filter((a) => a.models.some((m) => modelShown(a.name, m))) : apps;
  // The application the console works in, when the person cannot build it.
  const selectedApp = (() => { try { return localStorage.getItem(SELECTED_APP_KEY) ?? ""; } catch { return ""; } })();
  const notBuiltHere = apps.find((a) => a.id === selectedApp && a.can_build === false);
  if (apps.length === 0) return <div className="mvx-admin-stack">{createBar}<EmptyState label="No applications found." /></div>;

  return (
    <div className="mvx-admin-stack">
      {createBar}

      {/* Current working revision banner */}
      {revisionId ? (
        <div className="mvx-context-banner">
          Working in revision: <strong>{revisionName}</strong>
          <span className="mvx-admin-mono mvx-admin-muted" style={{ marginLeft: 8 }}>
            {revisionId.slice(0, 8)}
          </span>
        </div>
      ) : (
        <div className="mvx-context-banner mvx-context-banner--warning">
          No revision selected — select a revision below to start working
        </div>
      )}
      {notBuiltHere && (
        <div className="mvx-context-banner mvx-context-banner--warning" data-testid="not-built-here">
          {`You administer ${notBuiltHere.name} but are not a developer in its tenant, so it cannot be built here. Choose a revision of another application below to build.`}
        </div>
      )}
      {revisionId && <ModelCheckSection revisionId={revisionId} revisionName={revisionName} />}

      {q && shownApps.length === 0 && <EmptyState label={`No model or revision matches “${search.trim()}”.`} />}
      {shownApps.map((app) => {
        const appOpen = !!q || !isCollapsed(`app:${app.id}`);
        return (
        <div key={app.id} className="mvx-admin-object">
          {/* App header */}
          <div className="mvx-admin-object__header">
            <CollapseToggle expanded={appOpen} onToggle={() => toggle(`app:${app.id}`)} label={`application ${app.name}`} />
            <div className="mvx-admin-avatar mvx-admin-avatar--app">{app.name[0]}</div>
            <div className="mvx-admin-object__title">
              <div className="mvx-admin-object__name"><KindTag kind="application" />{app.name}</div>
              {app.description && <div className="mvx-admin-object__meta" style={{ whiteSpace: "normal" }}>{app.description}</div>}
              <div className="mvx-admin-object__meta">{app.models.length} model<Txt>{app.models.length !== 1 ? "s" : ""}</Txt></div>
            </div>
            {canEdit(tenantOfApp.get(app.id) ?? "") && editing !== `app:${app.id}` && (
              <Button size="sm" variant="ghost" leadingIcon={<Pencil size={13} />} aria-label={`Edit application ${app.name}`} onClick={() => setEditing(`app:${app.id}`)}>
                Edit
              </Button>
            )}
          </div>
          {editing === `app:${app.id}` && (
            <DetailsEditor kind="application" id={app.id} tenantId={tenantOfApp.get(app.id) ?? ""} name={app.name} description={app.description ?? ""} onClose={() => setEditing("")} />
          )}

          {/* Models */}
          {appOpen && app.can_build === false && (
            <div className="mvx-admin-object__body">
              <p className="mvx-admin-muted" data-testid={`admin-only-${app.id}`}>
                You administer this application but are not a developer in its tenant: its models and revisions are built by its developers.
              </p>
            </div>
          )}
          {appOpen && app.can_build !== false && <div className="mvx-admin-object__body">
            {app.models.length === 0 && <p className="mvx-admin-muted">No models.</p>}
            {app.models.length > 0 && (
            <div className="mvx-table-wrap">
            <table className="mvx-table mvx-revision-tree">
              <thead>
                <tr>
                  <th><span className="mvx-admin-revisions__label" title={kindHint("revision")}>Model / revision</span></th>
                  <th className="mvx-revision-tree__status-col">Status</th>
                  <th className="mvx-revision-tree__date-col">Created</th>
                  <th className="mvx-revision-tree__actions-col">Actions</th>
                </tr>
              </thead>
            {app.models.filter((m) => modelShown(app.name, m)).map((m) => {
              const modelOpen = !!q || !isCollapsed(`model:${m.id}`);
              const revisions = (m.revisions ?? []).length;
              return (
              <tbody key={m.id} className="mvx-admin-model">
                <tr className="mvx-revision-tree__model">
                  <td colSpan={4}>
                <div className="mvx-admin-model__header">
                  <CollapseToggle expanded={modelOpen} onToggle={() => toggle(`model:${m.id}`)} label={`model ${m.name}`} />
                  <span className="mvx-admin-model__name"><KindTag kind="model" />{m.name}</span>
                  {!modelOpen && <span className="mvx-admin-muted">{revisions} revision<Txt>{revisions !== 1 ? "s" : ""}</Txt><Txt>{m.active_revision ? ` · active: ${m.active_revision}` : ""}</Txt></span>}
                  {m.is_default ? (
                    <StatusBadge tone="success">business default</StatusBadge>
                  ) : (
                    <Button
                      size="sm"
                      variant="ghost"
                      title="Business consoles (dashboards, workflows, grids) show the default model. Developers pin other models via the revision selector."
                      onClick={() => setDefault.mutate({ modelId: m.id, tenantId: tenantOfApp.get(app.id) ?? "" })}
                    >
                      Set as business default
                    </Button>
                  )}
                  {m.date_format && (
                    <span className="mvx-admin-muted" title="The model's date format (Edit changes it)">
                      Dates: {m.date_format} ({formatIsoDate("2026-12-31", m.date_format)})
                    </span>
                  )}
                  {/* A developer edits the model's date format; its tenant's
                      administrator its name and description too. */}
                  {editing !== `model:${m.id}` && (
                    <Button size="sm" variant="ghost" leadingIcon={<Pencil size={13} />} aria-label={`Edit model ${m.name}`} onClick={() => setEditing(`model:${m.id}`)}>
                      Edit
                    </Button>
                  )}
                </div>
                {m.description && <p className="mvx-admin-muted mvx-revision-tree__description">{firstParagraph(m.description)}</p>}
                {editing === `model:${m.id}` && (
                  <DetailsEditor kind="model" id={m.id} tenantId={tenantOfApp.get(app.id) ?? ""} name={m.name} description={m.description ?? ""}
                    dateFormat={m.date_format ?? ""} percentMode={m.percent_mode ?? "units"} canRename={canEdit(tenantOfApp.get(app.id) ?? "")}
                    canDescribe appId={app.id} onClose={() => setEditing("")} />
                )}
                  </td>
                </tr>
                {modelOpen && <DevModelRevisions model={m} appId={app.id} tenantId={tenantOfApp.get(app.id) ?? ""} revisionId={revisionId} match={modelNamed(app.name, m) ? "" : q} onSelect={onSelect} />}
              </tbody>
              );
            })}
            </table>
            </div>
            )}
          </div>}
        </div>
        );
      })}
    </div>
  );
}
