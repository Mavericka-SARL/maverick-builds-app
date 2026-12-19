import { createContext, useContext, useRef, useState } from "react";
import { tenancyMatches } from "./tenancySearch";
import { AuditExportPanel } from "../../ee/auditexport/AuditExportPanel";
import { useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { Plus, Pencil, Trash2, Download, Upload, Braces } from "lucide-react";
import { api, withTenant, CONTROL_PLANE, type AccessRemovalResult, type AdminTenant, type AdminModel, type AdminApp, type AdminAuditEvent, type AdminRevision, type ModelExportPackage } from "../../api/client";
import { downloadJSON } from "../../api/download";
import { accessRemovalNotice } from "../admin/accessRemoval";
import { forgetOpenTab } from "../../router/sections";
import { DetailsEditor } from "../DetailsEditor";
import { AuditDetails } from "./AuditDetails";
import { CopyField } from "../../shell/ChatConnectorDialog";
import {
  Button,
  IconButton,
  TextInput,
  Select,
  DataTable,
  type DataTableColumn,
  StatusBadge,
  KindTag,
  kindHint,
  EmptyState,
  SearchInput,
  Toolbar,
  ToolbarGroup,
  useConfirm,
  useCollapsed,
  CollapseToggle,
  InlineAlert,
  Checkbox,
  Dialog,
  type DesignTone,
  Txt,
} from "../../ui";

/**
 * Deleting an application or model also removes the access grants it was
 * named in. When that would have left a developer with no tenant narrowed to
 * nothing — a builder of every tenant — the server revokes that developer
 * grant in the same step and says so in its reply (accessRemovalNotice).
 * Users are refetched either way: their access lists named what was deleted.
 */
// Developer › Models lists the same applications, models and revisions under its
// own key; a change made here shows there at once, not when its cache ages.
// What the search on Applications shows (see tenancyMatches); null shows everything.
const SearchMatches = createContext<Set<string> | null>(null);

function invalidateTenancy(qc: QueryClient) {
  qc.invalidateQueries({ queryKey: ["admin-tenants"] });
  qc.invalidateQueries({ queryKey: ["dev-applications"] });
  // The developer section's working revision is read again: one whose model
  // (or application) was deleted here is refused (404) and Build opens on the
  // default, rather than the deleted revision staying on with no data.
  qc.invalidateQueries({ queryKey: ["dev-model"] });
  qc.invalidateQueries({ queryKey: ["dev-revisions-auto"] });
}

function RemovalNotice({ result }: { result?: AccessRemovalResult }) {
  const message = accessRemovalNotice(result);
  if (!message) return null;
  return (
    <div role="status" style={{ margin: "8px 0" }}>
      <InlineAlert tone="warning">{message}</InlineAlert>
    </div>
  );
}

// ── Model Revisions Section ────────────────────────────────────────────────────

function ModelRevisionsSection({ model, tenantId, canTransferModels }: { model: AdminModel; tenantId: string; canTransferModels: boolean }) {
  const qc = useQueryClient();
  const [addRevision, setAddRevision] = useState(false);
  const [revisionName, setRevisionName] = useState("");
  const matches = useContext(SearchMatches);

  const inv = () => invalidateTenancy(qc);
  // Export of ONE specific revision (the model-level button exports the
  // active one). The server accepts ?revision_id= for exactly this; without
  // a per-revision button here a tenant admin had no way to export a
  // scenario that isn't the active revision.
  // Two flavours: with data (entered values + form records) or definitions
  // only — the structure without the numbers, for handing a model to
  // another tenant.
  const exportRevision = useMutation({
    mutationFn: async ({ s, includeData }: { s: AdminRevision; includeData: boolean }) => {
      const pkg = await withTenant(tenantId, () => api.exportModel(model.id, s.id, includeData));
      downloadJSON(`${model.name}-${pkg.revision_name || s.name}${includeData ? "" : "-definitions"}.mavericks-model.json`, pkg);
    },
  });

  const createRevision = useMutation({
    mutationFn: () => withTenant(tenantId, () => api.createAdminRevision({ model_id: model.id, name: revisionName })),
    onSuccess: () => { inv(); setAddRevision(false); setRevisionName(""); },
  });
  const deleteRevision = useMutation({
    mutationFn: (id: string) => withTenant(tenantId, () => api.deleteAdminRevision(id)),
    onSuccess: inv,
  });
  const { confirm, confirmElement } = useConfirm();
  const setActive = useMutation({
    mutationFn: (revisionName: string) => withTenant(tenantId, () => api.setActiveRevision(model.id, {
      revision_name: revisionName,
    })),
    onSuccess: inv,
  });

  return (
    <div className="mvx-admin-revisions">
      <div className="mvx-admin-revisions__label" title={kindHint("revision")}>Revisions</div>
      {(model.revisions ?? []).length === 0 && (
        <p className="mvx-admin-muted">No revisions yet.</p>
      )}
      <div className="mvx-admin-revisions__list">
        {(model.revisions ?? []).filter((s) => !matches || matches.has(`revision:${s.id}`)).map((s: AdminRevision) => {
          const isActive = s.name === model.active_revision;
          return (
            <div key={s.id} className={["mvx-admin-revision", isActive ? "mvx-admin-revision--active" : ""].filter(Boolean).join(" ")}>
              <div className="mvx-admin-revision__info">
                <div className="mvx-admin-revision__name">{s.name}</div>
                <div className="mvx-admin-revision__meta">
                  {s.id.slice(0, 8)} · <Txt>{s.created_at ? s.created_at.slice(0, 16).replace("T", " ") : ""}</Txt>
                </div>
              </div>
              {canTransferModels && (
                <>
                  <IconButton
                    aria-label={`Export revision ${s.name} of ${model.name} with data`}
                    title={`Export this revision with data (${s.name}: values and records)`}
                    size={26}
                    onClick={() => exportRevision.mutate({ s, includeData: true })}
                    disabled={exportRevision.isPending}
                  >
                    <Download size={13} />
                  </IconButton>
                  <IconButton
                    aria-label={`Export revision ${s.name} of ${model.name} definitions only`}
                    title={`Export this revision, definitions only (${s.name}: no values, no records)`}
                    size={26}
                    onClick={() => exportRevision.mutate({ s, includeData: false })}
                    disabled={exportRevision.isPending}
                  >
                    <Braces size={13} />
                  </IconButton>
                </>
              )}
              {isActive ? (
                <StatusBadge tone="live">Active</StatusBadge>
              ) : (
                <>
                  <Button
                    size="sm"
                    onClick={() => setActive.mutate(s.name)}
                    disabled={setActive.isPending}
                  >
                    Set active
                  </Button>
                  <IconButton
                    aria-label={`Delete revision ${s.name}`}
                    title="Delete revision"
                    danger
                    size={26}
                    onClick={() => confirm({ title: "Delete revision?", body: `This permanently removes "${s.name}". This cannot be undone.`, confirmLabel: "Delete revision", onConfirm: () => deleteRevision.mutate(s.id) })}
                  >
                    <Trash2 size={13} />
                  </IconButton>
                </>
              )}
            </div>
          );
        })}
      </div>
      {exportRevision.isError && <p className="mvx-admin-error" role="alert">Export failed: {(exportRevision.error as Error).message}</p>}
      {createRevision.isError && <p className="mvx-admin-error" role="alert">{(createRevision.error as Error).message}</p>}
      {deleteRevision.isError && <p className="mvx-admin-error" role="alert">{(deleteRevision.error as Error).message}</p>}
      {setActive.isError && <p className="mvx-admin-error" role="alert">{(setActive.error as Error).message}</p>}
      {addRevision ? (
        <div className="mvx-admin-inline-form">
          <TextInput
            value={revisionName}
            onChange={e => setRevisionName(e.target.value)}
            placeholder="Revision name (e.g. FY2027 Budget)"
            style={{ width: 240 }}
            autoFocus
          />
          <Button
            variant="primary"
            size="sm"
            onClick={() => createRevision.mutate()}
            disabled={!revisionName}
            loading={createRevision.isPending}
            loadingLabel="Adding…"
          >
            Add
          </Button>
          <Button size="sm" onClick={() => setAddRevision(false)}>Cancel</Button>
        </div>
      ) : (
        <Button size="sm" variant="ghost" leadingIcon={<Plus size={13} />} onClick={() => setAddRevision(true)}>
          New revision
        </Button>
      )}
      {confirmElement}
    </div>
  );
}

// ── App Section ────────────────────────────────────────────────────────────────

function AppSection({ app, tenantId, onDelete, canTransferModels }: { app: AdminApp; tenantId: string; onDelete: () => void; canTransferModels: boolean }) {
  const qc = useQueryClient();
  const [addModel, setAddModel] = useState(false);
  const [modelName, setModelName] = useState("");
  const [importError, setImportError] = useState<string | null>(null);
  // What the last import left out of its package (a link to a row the
  // package does not hold, a key the console does not read …), as the
  // server names it.
  const [importNotes, setImportNotes] = useState<string[]>([]);
  const importFileRef = useRef<HTMLInputElement>(null);

  const inv = () => invalidateTenancy(qc);

  const createModel = useMutation({
    mutationFn: () => withTenant(tenantId, () => api.createAdminModel({ application_id: app.id, name: modelName, storage_type: "oltp" })),
    onSuccess: () => { inv(); setAddModel(false); setModelName(""); },
  });
  const deleteModel = useMutation({
    mutationFn: (id: string): Promise<AccessRemovalResult> => withTenant(tenantId, () => api.deleteAdminModel(id)),
    onSuccess: () => { inv(); qc.invalidateQueries({ queryKey: ["admin-users"] }); },
  });
  // Export/import is tenant_admin only — the server rejects everyone else,
  // the buttons are simply hidden for other roles. A model with no revisions
  // has nothing to export, so its button is hidden too.
  const exportModel = useMutation({
    mutationFn: async (m: AdminModel) => {
      const pkg = await withTenant(tenantId, () => api.exportModel(m.id));
      downloadJSON(`${m.name}-${pkg.revision_name || "export"}.mavericks-model.json`, pkg);
    },
  });
  const importModel = useMutation({
    mutationFn: async (file: File) => {
      const pkg = JSON.parse(await file.text()) as ModelExportPackage;
      if (pkg.format !== "mavericks-model-export") throw new Error("Not a Mavericks model export file");
      return withTenant(tenantId, () => api.importModel({ application_id: app.id, package: pkg }));
    },
    onSuccess: (res) => { setImportError(null); setImportNotes(res.notes ?? []); inv(); },
    onError: (e) => { setImportNotes([]); setImportError((e as Error).message); },
  });
  const { confirm, confirmElement } = useConfirm();
  const { isCollapsed, toggle } = useCollapsed();
  // The row being renamed or described: "app:<id>" or "model:<id>".
  const [editing, setEditing] = useState("");
  const matches = useContext(SearchMatches);
  const appOpen = !!matches?.has(`open:app:${app.id}`) || !isCollapsed(`app:${app.id}`);

  return (
    <div className="mvx-admin-object">
      <div className="mvx-admin-object__header">
        <CollapseToggle expanded={appOpen} onToggle={() => toggle(`app:${app.id}`)} label={`application ${app.name}`} />
        <div className="mvx-admin-avatar mvx-admin-avatar--app">{app.name[0]}</div>
        <div className="mvx-admin-object__title">
          <div className="mvx-admin-object__name"><KindTag kind="application" />{app.name}</div>
          {app.description && <div className="mvx-admin-object__meta" style={{ whiteSpace: "normal" }}>{app.description}</div>}
          <div className="mvx-admin-object__meta">{app.models.length} model<Txt>{app.models.length !== 1 ? "s" : ""}</Txt></div>
        </div>
        <IconButton aria-label={`Edit application ${app.name}`} title="Rename or describe" onClick={() => setEditing(`app:${app.id}`)}>
          <Pencil size={14} />
        </IconButton>
        <IconButton
          aria-label={`Delete application ${app.name}`}
          title="Delete application"
          danger
          onClick={() => confirm({ title: "Delete application?", body: `This removes "${app.name}" and all its models. This cannot be undone.`, confirmLabel: "Delete application", onConfirm: onDelete })}
        >
          <Trash2 size={14} />
        </IconButton>
      </div>
      {editing === `app:${app.id}` && (
        <DetailsEditor kind="application" id={app.id} tenantId={tenantId} name={app.name} description={app.description ?? ""} onClose={() => setEditing("")} />
      )}

      {appOpen && <div className="mvx-admin-object__body">
        {addModel ? (
          <div className="mvx-admin-inline-form">
            <TextInput
              value={modelName}
              onChange={e => setModelName(e.target.value)}
              placeholder="Model name"
              style={{ width: 220 }}
              autoFocus
            />
            <Button
              variant="primary"
              size="sm"
              onClick={() => createModel.mutate()}
              disabled={!modelName}
              loading={createModel.isPending}
              loadingLabel="Adding…"
            >
              Add model
            </Button>
            <Button size="sm" onClick={() => setAddModel(false)}>Cancel</Button>
            {createModel.isError && <span className="mvx-admin-error">{(createModel.error as Error).message}</span>}
          </div>
        ) : (
          <div style={{ display: "flex", gap: 8, alignSelf: "flex-start", alignItems: "center" }}>
            <Button size="sm" variant="ghost" leadingIcon={<Plus size={13} />} onClick={() => { setAddModel(true); setModelName(""); }}>
              Add model
            </Button>
            {canTransferModels && (
              <>
                <Button
                  size="sm"
                  variant="ghost"
                  leadingIcon={<Upload size={13} />}
                  onClick={() => importFileRef.current?.click()}
                  loading={importModel.isPending}
                  loadingLabel="Importing…"
                >
                  Import model
                </Button>
                <input
                  ref={importFileRef}
                  type="file"
                  accept="application/json,.json"
                  style={{ display: "none" }}
                  onChange={e => {
                    const file = e.target.files?.[0];
                    e.target.value = "";
                    if (file) importModel.mutate(file);
                  }}
                />
              </>
            )}
          </div>
        )}
        {importError && <p className="mvx-admin-muted" role="alert">Import failed: {importError}</p>}
        {importNotes.length > 0 && (
          <div className="mvx-admin-muted" role="status" aria-label="What the import left out">
            <p>Imported. Left out of the package:</p>
            <ul>{importNotes.map((n, i) => <li key={i}>{n}</li>)}</ul>
            <Button size="sm" variant="ghost" onClick={() => setImportNotes([])}>Dismiss</Button>
          </div>
        )}
        {app.models.length === 0 && <p className="mvx-admin-muted">No models yet.</p>}
        {app.models.filter(m => !matches || matches.has(`model:${m.id}`)).map(m => {
          const modelOpen = !!matches?.has(`open:model:${m.id}`) || !isCollapsed(`model:${m.id}`);
          const revisions = (m.revisions ?? []).length;
          return (
          <div key={m.id} className="mvx-admin-model">
            <div className="mvx-admin-model__header">
              <CollapseToggle expanded={modelOpen} onToggle={() => toggle(`model:${m.id}`)} label={`model ${m.name}`} />
              <span className="mvx-admin-model__name"><KindTag kind="model" />{m.name}</span>
              {m.storage_bytes != null && (
                <span className="mvx-admin-muted" data-testid={`model-storage-${m.id}`} title="This model's share of the tenant's storage, as last measured">
                  {formatMB(m.storage_bytes / MB)}
                </span>
              )}
              {!modelOpen && <span className="mvx-admin-muted">{revisions} revision<Txt>{revisions !== 1 ? "s" : ""}</Txt><Txt>{m.active_revision ? ` · active: ${m.active_revision}` : ""}</Txt></span>}
              {canTransferModels && revisions > 0 && (
                <IconButton
                  aria-label={`Export model ${m.name}`}
                  title="Export model (active revision)"
                  size={26}
                  onClick={() => exportModel.mutate(m)}
                  disabled={exportModel.isPending}
                >
                  <Download size={13} />
                </IconButton>
              )}
              <IconButton aria-label={`Edit model ${m.name}`} title="Rename or describe" size={26} onClick={() => setEditing(`model:${m.id}`)}>
                <Pencil size={13} />
              </IconButton>
              <IconButton
                aria-label={`Delete model ${m.name}`}
                title="Delete model"
                danger
                size={26}
                onClick={() => confirm({ title: "Delete model?", body: `This removes "${m.name}" and all its revisions.`, confirmLabel: "Delete model", onConfirm: () => deleteModel.mutate(m.id) })}
              >
                <Trash2 size={13} />
              </IconButton>
            </div>
            {m.description && <p className="mvx-admin-muted" style={{ margin: "2px 0 6px" }}>{m.description}</p>}
            {editing === `model:${m.id}` && (
              <DetailsEditor kind="model" id={m.id} tenantId={tenantId} name={m.name} description={m.description ?? ""} onClose={() => setEditing("")} />
            )}
            {modelOpen && <ModelRevisionsSection model={m} tenantId={tenantId} canTransferModels={canTransferModels} />}
          </div>
          );
        })}
        {exportModel.isError && <p className="mvx-admin-error" role="alert">Export failed: {(exportModel.error as Error).message}</p>}
        {deleteModel.isError && <p className="mvx-admin-error" role="alert">{(deleteModel.error as Error).message}</p>}
        {deleteModel.isSuccess && <RemovalNotice result={deleteModel.data} />}

      </div>}
      {confirmElement}
    </div>
  );
}

// ── Tenant Section ─────────────────────────────────────────────────────────────

// planLabel is the tenant's plan as the card's meta line says it: the plan's
// name, and whether the tenant is read-only.
function planLabel(tenant: AdminTenant): string {
  // A dedicated tenant whose database could not be read says why.
  if (tenant.status) return `${tenant.plan} · database ${tenant.status}${tenant.error ? `: ${tenant.error}` : ""}`;
  const st = tenant.plan_state;
  if (!st) return tenant.plan;
  const parts = [st.plan_known ? st.plan.name : `${tenant.plan} (no such edition)`];
  if (st.read_only) parts.push("read-only");
  return parts.join(" · ");
}

const MB = 1 << 20;

function formatMB(mb: number): string {
  return mb < 10 ? `${mb.toFixed(1)} MB` : `${Math.round(mb)} MB`;
}

/**
 * The tenant's storage as the last usage sweep measured it, against its
 * plan's limit: what a tenant admin needs to make room before the workspace
 * turns read-only, not after. Megabytes are the enforcer's (2^20 bytes).
 */
function StorageMeter({ tenant }: { tenant: AdminTenant }) {
  const st = tenant.plan_state;
  if (!st || st.storage_bytes == null) return null;
  const used = st.storage_bytes / MB;
  const limit = st.plan_known ? st.plan.limits.max_storage_mb : 0;
  const measured = st.usage_checked_at ? `Measured ${new Date(st.usage_checked_at).toLocaleString()}` : undefined;
  if (!limit) {
    return <div className="mvx-admin-object__meta" data-testid={`tenant-storage-${tenant.id}`} title={measured}>Storage: {formatMB(used)} used</div>;
  }
  const over = used > limit;
  const tone = over ? "over" : used >= limit * 0.8 ? "near" : "ok";
  const text = `${formatMB(used)} of ${limit} MB used · ${over ? `${formatMB(used - limit)} over the limit` : `${formatMB(limit - used)} free`}`;
  return (
    <div className="mvx-storage" data-testid={`tenant-storage-${tenant.id}`} title={measured}>
      <div
        className={`mvx-storage__bar mvx-storage__bar--${tone}`}
        role="meter"
        aria-label="Storage used"
        aria-valuemin={0}
        aria-valuemax={limit}
        aria-valuenow={Math.min(used, limit)}
        aria-valuetext={text}
      >
        <span style={{ width: `${Math.min(100, (used / limit) * 100)}%` }} />
      </div>
      <span className="mvx-storage__text">{text}</span>
    </div>
  );
}

/**
 * A tenant made without the Getting started application (the tour and a
 * guide for each role) gets it here, from its administrator or a platform
 * administrator (O141); it used to have no way to.
 */
function AddGettingStarted({ tenant }: { tenant: AdminTenant }) {
  const qc = useQueryClient();
  const add = useMutation({
    mutationFn: () => api.addTenantGettingStarted(tenant.id),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["admin-tenants"] }),
  });
  return (
    <div style={{ display: "flex", alignItems: "center", gap: 8, marginTop: 4 }}>
      <Button size="sm" variant="ghost" onClick={() => add.mutate()} loading={add.isPending} loadingLabel="Adding…"
        aria-label={`Add the Getting started application to ${tenant.name}`}>
        Add the Getting started application
      </Button>
      {add.isError && <span className="mvx-admin-error">{(add.error as Error).message}</span>}
    </div>
  );
}

/**
 * The platform admin's plan control on a tenant card: move the tenant to
 * another plan. The next usage sweep judges it by the new limits.
 */
function TenantPlanControls({ tenant }: { tenant: AdminTenant }) {
  const qc = useQueryClient();
  const { data: plans } = useQuery({ queryKey: ["admin-plans"], queryFn: api.getPlans });
  const [open, setOpen] = useState(false);
  const [plan, setPlan] = useState(tenant.plan);
  // Change edition is there only when there is a choice: in the Playground,
  // or under a licence key. Without a key a deployment offers Community
  // alone, and the gateway refuses the change (owner, 2026-11-22).
  const noChoice = !plans || plans.length < 2;
  const save = useMutation({
    mutationFn: () => api.updateAdminTenant(tenant.id, plan !== tenant.plan ? { plan } : {}),
    onSuccess: () => { void qc.invalidateQueries({ queryKey: ["admin-tenants"] }); setOpen(false); },
  });
  if (noChoice) return null;
  if (!open) {
    return (
      <Button size="sm" variant="ghost" onClick={() => setOpen(true)} style={{ alignSelf: "flex-start" }} aria-label={`Change edition of ${tenant.name}`}>
        Change edition
      </Button>
    );
  }
  return (
    <div className="mvx-admin-inline-form mvx-admin-inline-form--boxed" data-testid={`tenant-plan-${tenant.id}`}>
      <Select value={plan} onChange={(e) => setPlan(e.target.value)} style={{ width: 160 }} aria-label="Edition">
        {(plans ?? []).map((p) => <option key={p.key} value={p.key}>{p.name}</option>)}
        {plans && !plans.some((p) => p.key === tenant.plan) && <option value={tenant.plan}>{tenant.plan}</option>}
      </Select>
      <Button variant="primary" size="sm" loading={save.isPending} loadingLabel="Saving…" onClick={() => save.mutate()}>Save</Button>
      <Button size="sm" onClick={() => setOpen(false)}>Cancel</Button>
      {save.isError && <span className="mvx-admin-error">{(save.error as Error).message}</span>}
    </div>
  );
}

/**
 * When a dedicated tenant was last used, and when its plan will retire it if
 * nobody uses it (internal/dormancy). Moving it to a plan that keeps unused
 * workspaces stops that. Nothing for a tenant in the shared database.
 */
function TenantUse({ tenantId }: { tenantId: string }) {
  const { data } = useQuery({ queryKey: ["admin-dormancy"], queryFn: api.adminDormancy });
  const row = data?.find((d) => d.customer_id === tenantId);
  if (!row) return null;
  const day = (iso: string) => new Date(iso).toLocaleDateString(undefined, { day: "numeric", month: "short", year: "numeric" });
  return (
    <div className="mvx-admin-muted" data-testid={`tenant-use-${tenantId}`} style={{ fontSize: 13 }}>
      Last used {day(row.last_used_at)}
      {row.delete_on && <> · <strong>deleted on {day(row.delete_on)}</strong> unless used (administrators told {day(row.warned_at!)})</>}
      {!row.delete_on && row.warn_on && <> · administrators told on {day(row.warn_on)} if unused until then</>}
    </div>
  );
}

// A platform admin's tenants start collapsed: every tenant of the platform
// opened in full, its edition, use and applications, a long page to find one
// tenant in (owner, 2026-11-29). A tenant admin's own tenant starts open.
const tenantStartsCollapsed = (key: string) => key.startsWith("tenant:");

function TenantSection({ tenant, onDelete, isPlatformAdmin, canTransferModels }: { tenant: AdminTenant; onDelete: () => void; isPlatformAdmin: boolean; canTransferModels: boolean }) {
  const qc = useQueryClient();
  const { isCollapsed, toggle } = useCollapsed(isPlatformAdmin ? tenantStartsCollapsed : undefined);
  const [addApp, setAddApp] = useState(false);
  const [appName, setAppName] = useState("");
  const [editing, setEditing] = useState(false);
  const [editName, setEditName] = useState(tenant.name);
  const matches = useContext(SearchMatches);
  const tenantOpen = !!matches?.has(`open:tenant:${tenant.id}`) || !isCollapsed(`tenant:${tenant.id}`);

  const inv = () => invalidateTenancy(qc);

  const createApp = useMutation({
    mutationFn: () => api.createAdminApplication({ customer_id: tenant.id, name: appName, mode: "planning" }),
    onSuccess: () => { inv(); setAddApp(false); setAppName(""); },
  });
  const deleteApp = useMutation({
    // Addressed to the tenant: a dedicated tenant's application is in its
    // own database.
    mutationFn: (id: string): Promise<AccessRemovalResult> => withTenant(tenant.id, () => api.deleteAdminApplication(id)),
    onSuccess: () => { inv(); qc.invalidateQueries({ queryKey: ["admin-users"] }); },
  });
  const renameTenant = useMutation({
    mutationFn: () => api.updateAdminTenant(tenant.id, { name: editName }),
    onSuccess: () => { inv(); setEditing(false); },
  });
  const { confirm, confirmElement } = useConfirm();

  return (
    <div className="mvx-admin-object mvx-admin-object--tenant">
      <div className="mvx-admin-object__header mvx-admin-object__header--tenant">
        <CollapseToggle expanded={tenantOpen} onToggle={() => toggle(`tenant:${tenant.id}`)} label={`tenant ${tenant.name}`} />
        <div className="mvx-admin-avatar mvx-admin-avatar--tenant">{tenant.name[0].toUpperCase()}</div>
        {editing ? (
          <div className="mvx-admin-inline-form" style={{ flex: 1 }}>
            <TextInput
              value={editName}
              onChange={e => setEditName(e.target.value)}
              style={{ width: 240 }}
              autoFocus
              onKeyDown={e => { if (e.key === "Enter") renameTenant.mutate(); if (e.key === "Escape") setEditing(false); }}
            />
            <Button
              variant="primary"
              size="sm"
              onClick={() => renameTenant.mutate()}
              disabled={!editName}
              loading={renameTenant.isPending}
              loadingLabel="Saving…"
            >
              Save
            </Button>
            <Button size="sm" onClick={() => setEditing(false)}>Cancel</Button>
            {renameTenant.isError && <span className="mvx-admin-error">{(renameTenant.error as Error).message}</span>}
          </div>
        ) : (
          <div className="mvx-admin-object__title">
            <div className="mvx-admin-object__name"><KindTag kind="tenant" />{tenant.name}</div>
            <div className="mvx-admin-object__meta" data-testid={`tenant-meta-${tenant.id}`}>
              {planLabel(tenant)} · {(tenant.applications ?? []).length} app<Txt>{(tenant.applications ?? []).length !== 1 ? "s" : ""}</Txt>
            </div>
            <StorageMeter tenant={tenant} />
            {tenant.getting_started === false && <AddGettingStarted tenant={tenant} />}
          </div>
        )}
        {!editing && (
          <>
            <IconButton
              aria-label={`Rename tenant ${tenant.name}`}
              title="Rename tenant"
              onClick={() => { setEditing(true); setEditName(tenant.name); }}
            >
              <Pencil size={14} />
            </IconButton>
            {isPlatformAdmin && (
              <IconButton
                aria-label={`Delete tenant ${tenant.name}`}
                title="Delete tenant"
                danger
                onClick={() => confirm({ title: "Delete tenant?", body: `This removes "${tenant.name}" and all its applications. This cannot be undone.`, confirmLabel: "Delete tenant", onConfirm: onDelete })}
              >
                <Trash2 size={14} />
              </IconButton>
            )}
          </>
        )}
      </div>

      {tenantOpen && <div className="mvx-admin-object__body">
        {isPlatformAdmin && <TenantPlanControls key={tenant.plan} tenant={tenant} />}
        {isPlatformAdmin && <TenantUse tenantId={tenant.id} />}
        {addApp ? (
          <div className="mvx-admin-inline-form mvx-admin-inline-form--boxed">
            <TextInput
              value={appName}
              onChange={e => setAppName(e.target.value)}
              placeholder="Application name"
              style={{ width: 240 }}
              autoFocus
            />
            <Button
              variant="primary"
              size="sm"
              onClick={() => createApp.mutate()}
              disabled={!appName}
              loading={createApp.isPending}
              loadingLabel="Creating…"
            >
              Create
            </Button>
            <Button size="sm" onClick={() => setAddApp(false)}>Cancel</Button>
            {createApp.isError && <span className="mvx-admin-error">{(createApp.error as Error).message}</span>}
          </div>
        ) : (
          <Button size="sm" variant="ghost" leadingIcon={<Plus size={13} />} onClick={() => { setAddApp(true); setAppName(""); }} style={{ alignSelf: "flex-start" }}>
            New application
          </Button>
        )}
        {(tenant.applications ?? []).length === 0 && (
          <p className="mvx-admin-muted">No applications yet.</p>
        )}
        {(tenant.applications ?? []).filter(app => !matches || matches.has(`app:${app.id}`)).map(app => (
          <AppSection key={app.id} app={app} tenantId={tenant.id} onDelete={() => deleteApp.mutate(app.id)} canTransferModels={canTransferModels} />
        ))}
        {deleteApp.isError && <p className="mvx-admin-error">{(deleteApp.error as Error).message}</p>}
        {deleteApp.isSuccess && <RemovalNotice result={deleteApp.data} />}

      </div>}
      {confirmElement}
    </div>
  );
}

// ── Applications View ─────────────────────────────────────────────────────────

export function ApplicationsView({ tenants, isPlatformAdmin, canTransferModels }: { tenants: AdminTenant[]; isPlatformAdmin: boolean; canTransferModels: boolean }) {
  const qc = useQueryClient();
  const [addTenant, setAddTenant] = useState(false);
  const [tenantName, setTenantName] = useState("");
  // "" leaves the edition to the gateway: Community in the Playground, else
  // the deployment's own edition (plan.DefaultKey), which the list marks.
  const [tenantPlan, setTenantPlan] = useState("");
  // The "Getting started" application (the tour and one guide per role), as
  // every sign-up gets it.
  const [gettingStarted, setGettingStarted] = useState(true);
  // A platform administrator with no tenant of their own (a self-hosted
  // deployment's first) can take the new one as theirs, holding every role
  // in it as a sign-up does; on by default when offered.
  const { data: me } = useQuery({ queryKey: ["me"], queryFn: api.getMe, enabled: isPlatformAdmin });
  const canJoin = !!me?.join_new_tenant;
  const [joinChoice, setJoinChoice] = useState<boolean | null>(null);
  const join = canJoin && (joinChoice ?? true);
  // The tenant's first administrator, invited into it as it is created: with
  // a database per tenant a platform administrator never holds a tenant's
  // roles, so this is how such a tenant starts (owner decision 2026-11-09).
  const [firstAdmin, setFirstAdmin] = useState({ email: "", first_name: "", last_name: "" });
  const [firstAdminNote, setFirstAdminNote] = useState("");
  // A password instead of the invitation e-mail, for a first administrator
  // who cannot receive e-mail (a demo tenant), kept by them; offered where
  // new accounts do not all get a temporary one anyway.
  const offerFirstAdminPassword = !!me && !me.temporary_passwords;
  const [firstAdminPassword, setFirstAdminPassword] = useState(false);
  const [firstAdminHandover, setFirstAdminHandover] = useState<{ email: string; password: string } | null>(null);
  const [query, setQuery] = useState("");
  const matches = tenancyMatches(tenants, query);
  const shownTenants = matches ? tenants.filter(t => matches.has(`tenant:${t.id}`)) : tenants;
  // The editions a new tenant can start on: those the deployment offers
  // (GET /api/admin/plans). A deployment without a licence key offers the
  // Community Edition only, so there is nothing to choose.
  const { data: plans } = useQuery({ queryKey: ["admin-plans"], queryFn: api.getPlans, enabled: isPlatformAdmin });
  const choosePlan = (plans?.length ?? 0) > 1;
  const defaultPlan = plans?.find(p => p.default)?.key ?? plans?.[0]?.key ?? "";

  const inv = () => invalidateTenancy(qc);

  const createTenant = useMutation({
    mutationFn: async () => {
      const tenant = await api.createAdminTenant({ name: tenantName, plan: tenantPlan, getting_started: gettingStarted, join });
      const email = firstAdmin.email.trim();
      if (join || !email) return { tenant, admin: null };
      try {
        const admin = await api.createAdminUser({ email, first_name: firstAdmin.first_name.trim(), last_name: firstAdmin.last_name.trim(),
          role: "tenant_admin", workspace_id: tenant.workspace_id,
          ...(offerFirstAdminPassword && firstAdminPassword ? { temporary_password: true } : {}) }, tenant.id);
        return { tenant, admin, email };
      } catch (e) {
        // The tenant stands; the invitation can be sent again from Users.
        return { tenant, admin: null, email, adminError: (e as Error).message };
      }
    },
    onSuccess: (res) => {
      // Roles are read once, at sign-in: start the console again so it is
      // composed from every role just taken, and opens on the tour.
      if (join) { forgetOpenTab(); window.location.assign("/"); return; }
      setFirstAdminHandover(res.admin?.temporary_password && res.email ? { email: res.email, password: res.admin.temporary_password } : null);
      setFirstAdminNote(res.adminError
        ? `The tenant was created, but ${res.email} could not be made its administrator: ${res.adminError}. Add them under Users.`
        : res.admin?.temporary_password ? ""
          : res.admin ? `${res.email} is the tenant's administrator and was sent an invitation.` : "");
      setFirstAdminPassword(false);
      inv(); setAddTenant(false); setTenantName(""); setTenantPlan(""); setGettingStarted(true);
      setFirstAdmin({ email: "", first_name: "", last_name: "" });
    },
  });
  const deleteTenant = useMutation({
    mutationFn: (id: string) => api.deleteAdminTenant(id),
    onSuccess: inv,
  });

  return (
    <div className="mvx-admin-stack">
      {tenants.length > 0 && (
        <SearchInput
          value={query}
          onChange={e => setQuery(e.target.value)}
          placeholder="Search tenants, applications, models and revisions…"
          aria-label="Search tenants, applications, models and revisions"
          width={420}
          style={{ maxWidth: "100%" }}
        />
      )}
      {tenants.length === 0 && !addTenant && (
        <EmptyState
          label={canJoin
            ? "No tenants yet. Create your organisation's tenant: it gets the Getting started application, and you every role in it."
            : "No tenants yet. Create the first one."}
          action={isPlatformAdmin ? "New tenant" : undefined}
          onAction={isPlatformAdmin ? () => { setAddTenant(true); setTenantName(""); } : undefined}
        />
      )}

      {isPlatformAdmin && addTenant ? (
        <div className="mvx-admin-inline-form mvx-admin-inline-form--boxed">
          <TextInput
            value={tenantName}
            onChange={e => setTenantName(e.target.value)}
            placeholder="Tenant name (e.g. Acme Corp)"
            style={{ width: 280 }}
            autoFocus
            onKeyDown={e => { if (e.key === "Enter" && tenantName) createTenant.mutate(); }}
          />
          {choosePlan && (
            <Select value={tenantPlan || defaultPlan} onChange={e => setTenantPlan(e.target.value)} style={{ width: 160 }} aria-label="Edition of the new tenant">
              {plans!.map(p => <option key={p.key} value={p.key}>{p.name}</option>)}
            </Select>
          )}
          <Button
            variant="primary"
            onClick={() => createTenant.mutate()}
            disabled={!tenantName}
            loading={createTenant.isPending}
            loadingLabel="Creating…"
          >
            Create tenant
          </Button>
          <Button onClick={() => setAddTenant(false)}>Cancel</Button>
          <div style={{ flexBasis: "100%", display: "flex", flexWrap: "wrap", gap: "8px 24px" }}>
            <Checkbox
              label="Getting started application"
              title="The tour and one guide per role, as every sign-up gets them"
              checked={gettingStarted}
              onChange={e => setGettingStarted(e.target.checked)}
            />
            {canJoin && (
              <Checkbox
                label="Make it my own, with every role"
                title="You become this tenant's administrator, developer, business administrator and user, beside platform administrator"
                checked={join}
                onChange={e => setJoinChoice(e.target.checked)}
              />
            )}
          </div>
          {!join && (
            <div style={{ flexBasis: "100%", display: "flex", flexWrap: "wrap", gap: 8, alignItems: "center" }}>
              <span className="mvx-admin-muted" title="Invited into the tenant as its administrator. With a database per tenant this is how the tenant starts: a platform administrator does not hold its roles. Leave empty to add people later under Users.">
                First administrator (optional)
              </span>
              <TextInput type="email" value={firstAdmin.email} onChange={e => setFirstAdmin(a => ({ ...a, email: e.target.value }))}
                placeholder="E-mail" aria-label="First administrator's e-mail" style={{ width: 220 }} />
              <TextInput value={firstAdmin.first_name} onChange={e => setFirstAdmin(a => ({ ...a, first_name: e.target.value }))}
                placeholder="First name" aria-label="First administrator's first name" style={{ width: 140 }} />
              <TextInput value={firstAdmin.last_name} onChange={e => setFirstAdmin(a => ({ ...a, last_name: e.target.value }))}
                placeholder="Last name" aria-label="First administrator's last name" style={{ width: 140 }} />
              {offerFirstAdminPassword && (
                <Checkbox
                  label="Password instead of an invitation e-mail"
                  title="For an administrator who cannot receive e-mail, such as a demo account: no e-mail is sent and the address is not confirmed. The password is shown once; they keep signing in with it, and the key on their row under Users sets a new one."
                  checked={firstAdminPassword}
                  onChange={e => setFirstAdminPassword(e.target.checked)}
                />
              )}
            </div>
          )}
          {createTenant.isError && <span className="mvx-admin-error">{(createTenant.error as Error).message}</span>}
        </div>
      ) : isPlatformAdmin && tenants.length > 0 ? (
        <Button leadingIcon={<Plus size={14} />} onClick={() => { setAddTenant(true); setTenantName(""); }} style={{ alignSelf: "flex-start" }}>
          New tenant
        </Button>
      ) : null}

      {firstAdminNote && <InlineAlert tone="info">{firstAdminNote}</InlineAlert>}
      {/* A dialog, as under Users: the password is shown only once, so it
          opens in view and only Done or the close button ends it. */}
      <Dialog open={!!firstAdminHandover} onClose={() => setFirstAdminHandover(null)} title="Password" locked>
        {firstAdminHandover && (
          <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
            <span>
              {firstAdminHandover.email} is the tenant's administrator. Their password is shown only now: they sign
              in with their e-mail address and this password, as often as they need. If it is lost, the key on their
              row under Users sets a new one.
            </span>
            <CopyField label="Password" value={firstAdminHandover.password} />
            <div style={{ display: "flex", justifyContent: "flex-end" }}>
              <Button variant="primary" onClick={() => setFirstAdminHandover(null)}>Done</Button>
            </div>
          </div>
        )}
      </Dialog>
      {matches && shownTenants.length === 0 && (
        <EmptyState label={`No tenant, application, model or revision matches "${query.trim()}".`} />
      )}
      <SearchMatches.Provider value={matches}>
        {shownTenants.map(tenant => (
          <TenantSection key={tenant.id} tenant={tenant} onDelete={() => deleteTenant.mutate(tenant.id)} isPlatformAdmin={isPlatformAdmin} canTransferModels={canTransferModels} />
        ))}
      </SearchMatches.Provider>
      {deleteTenant.isError && <p className="mvx-admin-error" role="alert">{(deleteTenant.error as Error).message}</p>}

    </div>
  );
}

// ── Audit Log ─────────────────────────────────────────────────────────────────

const CATEGORY_TONE: Record<string, DesignTone> = {
  data_change:   "info",
  model_change:  "success",
  admin:         "brand",
  auth:          "warning",
  policy_change: "danger",
  ai_assistant:  "info",
};

const AUDIT_COLUMNS: DataTableColumn<AdminAuditEvent>[] = [
  {
    // A platform admin's log spans every database; each event names its own.
    id: "tenant",
    header: "Where",
    cell: (e) => (
      <span className="mvx-admin-muted">{e.tenant_id === CONTROL_PLANE ? "Control plane" : e.tenant_name || "—"}</span>
    ),
  },
  {
    id: "time",
    header: "Time",
    cell: (e) => (
      <span className="mvx-admin-mono mvx-admin-muted" style={{ whiteSpace: "nowrap" }}>
        {e.occurred_at.slice(0, 19).replace("T", " ")}
      </span>
    ),
  },
  {
    id: "category",
    header: "Category",
    cell: (e) => (
      <StatusBadge tone={CATEGORY_TONE[e.category] ?? "neutral"}>{e.category.replace("_", " ")}</StatusBadge>
    ),
  },
  { id: "event", header: "Event", cell: (e) => <span className="mvx-admin-mono">{e.event_type}</span> },
  {
    id: "actor",
    header: "Actor",
    cell: (e) => <span style={{ fontWeight: 500 }}>{e.actor_name}</span>,
  },
  {
    id: "resource",
    header: "Resource",
    cell: (e) => e.resource_type ? (
      <span style={{ whiteSpace: "nowrap" }}>
        {e.resource_type} <span className="mvx-admin-mono mvx-admin-muted">{e.resource_id.slice(0, 8)}</span>
      </span>
    ) : "—",
  },
  {
    id: "application",
    header: "Application",
    cell: (e) => e.application_name ? <StatusBadge tone="neutral">{e.application_name}</StatusBadge> : "—",
  },
  {
    id: "revision",
    header: "Revision",
    cell: (e) => e.revision_name ? <StatusBadge tone="draft">{e.revision_name}</StatusBadge> : "—",
  },
];

export function AuditView({ events }: { events: AdminAuditEvent[] }) {
  const [filter, setFilter] = useState("");
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const toggle = (id: string) => setOpen((was) => {
    const now = new Set(was);
    if (!now.delete(id)) now.add(id);
    return now;
  });
  // One line for each event; its role, ids and data open beneath it.
  const details: DataTableColumn<AdminAuditEvent> = {
    id: "details",
    header: "Details",
    cell: (e) => (
      <button type="button" className="mvx-link-button" aria-expanded={open.has(e.id)} onClick={() => toggle(e.id)}>
        <Txt>{open.has(e.id) ? "Hide" : "Show"}</Txt>
      </button>
    ),
  };
  const columns = new Set(events.map((e) => e.tenant_id ?? "")).size > 1 ? AUDIT_COLUMNS : AUDIT_COLUMNS.filter((c) => c.id !== "tenant");
  const filtered = filter
    ? events.filter((e) =>
        e.event_type.includes(filter) || e.category.includes(filter) ||
        e.actor_name.toLowerCase().includes(filter.toLowerCase()) || e.resource_type.includes(filter) ||
        (e.application_name ?? "").toLowerCase().includes(filter.toLowerCase()) ||
        (e.revision_name ?? "").toLowerCase().includes(filter.toLowerCase()) ||
        (e.revision_id ?? "").startsWith(filter)
      )
    : events;

  return (
    <div>
      <AuditExportPanel />
      <Toolbar>
        <ToolbarGroup>
          <SearchInput
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            placeholder="Filter by event, actor, or resource…"
            width={360}
          />
          {filter && <span className="mvx-admin-muted">{filtered.length} of {events.length} events</span>}
        </ToolbarGroup>
      </Toolbar>
      <DataTable
        columns={[...columns, details]}
        rows={filtered}
        getRowKey={(e) => e.id}
        expanded={(e) => open.has(e.id) && <AuditDetails event={e} />}
        density="compact"
        emptyTitle="No events match the filter."
      />
    </div>
  );
}

// ── Main Console ───────────────────────────────────────────────────────────────
