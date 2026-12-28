import { useEffect, useMemo, useRef, useState } from "react";
import { pasteHint, useCellPaste } from "../../ui/cellPaste";
import { roleLabel } from "../../ui/roleLabel";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, KeySquare, Mail, Pencil, Plus, Smartphone, Trash2, UserCheck, UserMinus, UserX, X } from "lucide-react";
import {
  api,
  type AccessRemovalResult,
  type AdminTenant,
  type AdminUser,
  type AdminUserPermissions,
  type AdminWorkspace,
  type UserAssignment,
  CONTROL_PLANE,
  withTenant,
} from "../../api/client";
import {
  Badge,
  Button,
  Checkbox,
  Dialog,
  Field,
  IconButton,
  InlineAlert,
  RoleBadge,
  SearchInput,
  Select,
  StatusBadge,
  TextInput,
  useConfirm,
  type DesignTone,
  Txt,
} from "../../ui";
import { CopyField } from "../../shell/ChatConnectorDialog";
import { accessRemovalNotice } from "./accessRemoval";
import { UserApiTokensDialog } from "./UserApiTokensDialog";

const ROLE_TONE: Record<string, DesignTone> = {
  platform_admin: "danger",
  tenant_admin: "info",
  developer: "brand",
  business_admin: "warning",
  business_user: "success",
};

/**
 * The platform role: held above every tenant, it runs the whole deployment.
 * Every other role is a tenant role, held inside one tenant.
 */
const PLATFORM_ROLE = "platform_admin";

/**
 * The tenant roles that may be held with no workspace, across the account's
 * own tenant. The business roles are tenant roles too, but given in a
 * workspace (BUSINESS_ROLES).
 */
const TENANT_WIDE_ROLES = ["tenant_admin", "developer"] as const;
const WORKSPACE_ROLES = ["tenant_admin", "developer", "business_admin", "business_user"] as const;

/**
 * The roles that gate the user-administration screens — mirrors the userAdm
 * route gate in internal/gateway/handler.go. Losing your last one of these is
 * what makes self-service role removal a one-way door.
 */
const ADMIN_ROLES: string[] = ["platform_admin", "tenant_admin", "developer"];

/**
 * Roles that are inert unless scoped to a workspace: actorCanAccessApp
 * resolves a business user's reach by joining role_assignment.workspace_id to
 * the application's workspace, so a NULL-workspace grant matches nothing.
 */
const BUSINESS_ROLES: string[] = ["business_admin", "business_user"];

/**
 * Roles that reach a whole tenant when granted with no workspace. Given to an
 * address that already has an account, they are only ever given inside a
 * workspace, so the invite form lets whoever may scope them pick one.
 */
const BUILDER_ROLES: string[] = ["developer", "tenant_admin"];

const NO_PERMISSIONS: AdminUserPermissions = {
  rename: false, delete: false, disable: false, reinvite: false, remove_from_tenant: false,
};

/**
 * What the signed-in administrator may do to this account as a whole, as the
 * server computed it with the function its mutations check. A server that
 * sends no permissions predates them, so none are offered rather than ones
 * it might refuse.
 */
function permissionsOf(u: AdminUser): AdminUserPermissions {
  return u.permissions ?? NO_PERMISSIONS;
}

/**
 * An account of another organisation, or of none, that this administrator
 * may not change — only take back what it holds in their own tenant.
 */
function isForeignAccount(u: AdminUser) {
  const p = u.permissions;
  return !!p && (u.home_tenant === "other" || u.home_tenant === "none") && !p.rename && !p.delete
    && !(u.assignments ?? []).some(a => a.role === "platform_admin");
}

/**
 * Says whose account a foreign one is — another organisation's, or none's,
 * as the server words its refusals — and, only when this administrator is
 * offered "Remove from this tenant", that this is what they can do with it.
 */
function foreignAccountNote(u: AdminUser) {
  const whose = u.home_tenant === "none" ? "Not a member of any organisation" : "Member of another organisation";
  return u.permissions?.remove_from_tenant ? `${whose} — you can only remove their access here` : whose;
}

/**
 * A developer grant with no workspace on an account with no organisation is
 * narrowed only by application and model grants; removing the last of them
 * also revokes it (revokeUnnarrowed in internal/gateway), so it never reaches
 * every tenant.
 */
function hasNarrowedDeveloperGrant(u: AdminUser) {
  return u.home_tenant === "none" && (u.assignments ?? []).some(a => a.role === "developer" && a.workspace_id === "");
}

/** The roles the account holds with no workspace: the platform role, and tenant roles across its own tenant. */
function unscopedOf(u: AdminUser) {
  return (u.assignments ?? []).filter(a => a.workspace_id === "");
}

function assignmentKey(a: UserAssignment) {
  return `${a.role}::${a.workspace_id}`;
}

/**
 * Whether removing this grant would leave the signed-in admin unable to reach
 * user administration at all — in which case nothing in the product can give
 * it back, and another administrator has to. The server refuses these anyway
 * (see the roles DELETE branch in internal/gateway/handler.go); this is so the
 * control explains itself instead of failing on click.
 */
function isLastOwnAdminGrant(u: AdminUser, a: UserAssignment, currentUserId?: string) {
  if (!currentUserId || u.id !== currentUserId) return false;
  if (!ADMIN_ROLES.includes(a.role)) return false;
  const key = assignmentKey(a);
  return !(u.assignments ?? []).some(other => ADMIN_ROLES.includes(other.role) && assignmentKey(other) !== key);
}

function RemovableRoleChip({
  role,
  label,
  onRemove,
  removing,
  blockedReason,
}: {
  role: string;
  label: string;
  onRemove?: () => void;
  removing?: boolean;
  /** Shown on a disabled ✕ instead of hiding it, when the reason is worth stating. */
  blockedReason?: string;
}) {
  return (
    <Badge color={ROLE_TONE[role] ?? "neutral"}>
      {label}
      {onRemove && (
        <button
          type="button"
          className="mvx-badge__remove"
          onClick={blockedReason ? undefined : onRemove}
          disabled={removing || !!blockedReason}
          title={blockedReason ?? `Remove ${roleLabel(role)}`}
          aria-label={blockedReason ?? `Remove ${roleLabel(role)}`}
        >
          <X size={12} aria-hidden="true" />
        </button>
      )}
    </Badge>
  );
}

/**
 * Whether a tenant lives in the database a user row does, so that a role in
 * its workspaces can be granted to that row: the row's own dedicated tenant,
 * or — for a control-plane row — any tenant without a database of its own.
 */
function inRowDatabase(tenant: AdminTenant, u: AdminUser): boolean {
  const db = u.tenant_id ?? "";
  if (!db) return true;
  if (db === CONTROL_PLANE) return !tenant.dedicated;
  return tenant.id === db;
}

export function UsersPanel({
  users,
  tenants,
  assignableRoles = [],
  canManageResourceAccess = false,
  currentUserId,
  tenantId = "",
  rolesLoading = false,
}: {
  users: AdminUser[];
  tenants: AdminTenant[];
  /** Role values this actor may grant/revoke — see computeAssignableRoles(). */
  assignableRoles?: string[];
  /**
   * Whether this actor may grant application/model access and
   * workspace-scoped roles. Developers may administer users but not decide
   * who reaches which application or model. Mirrors canManageResourceAccess()
   * in internal/gateway/handler.go, which is the actual boundary — this only
   * avoids showing controls whose every request would be refused.
   */
  canManageResourceAccess?: boolean;
  /**
   * The signed-in admin's own user id, so their own row can refuse the two
   * controls that would end their own access — see isLastOwnAdminGrant().
   */
  currentUserId?: string;
  /**
   * The caller's own roles have not arrived yet (/api/me): assignableRoles is
   * empty only for now, and the invite form says so instead of hiding its
   * role field and leaving Create user disabled without a reason.
   */
  rolesLoading?: boolean;
  /**
   * The dedicated tenant whose people these are, for a platform admin: every
   * call the panel makes is addressed to its database (X-Tenant-Id). Empty
   * for the control plane, and for everyone else, whom the server routes.
   */
  tenantId?: string;
}) {
  const qc = useQueryClient();
  // The list spans more than one database (a platform admin's, or a person
  // in several tenants): each row says which.
  const manyDatabases = new Set(users.map((u) => u.tenant_id ?? "")).size > 1;
  // Each row lives in one database (AdminUser.tenant_id): what is done to it
  // is addressed there, and an invitation is addressed to the chosen
  // workspace's. tenantId addresses what has neither.
  const address = <T,>(tid: string | undefined, call: () => Promise<T>): Promise<T> => {
    const target = tid || tenantId;
    return target ? withTenant(target, call) : call();
  };
  const tenantOfUser = useMemo(() => new Map(users.map((u) => [u.id, u.tenant_id ?? ""])), [users]);
  const atUser = <T,>(userId: string, call: () => Promise<T>): Promise<T> => address(tenantOfUser.get(userId), call);
  const [showCreate, setShowCreate] = useState(false);
  const [newUser, setNewUser] = useState({ email: "", first_name: "", last_name: "", role: "", workspace_id: "", temporary_password: false });
  const [editId, setEditId] = useState<string | null>(null);
  const [tokensOf, setTokensOf] = useState<AdminUser | null>(null);
  // An account a revoke or a removal takes out of the list stops being
  // edited: its row used to reopen in edit mode if it was listed again later.
  const listedIds = users.map(u => u.id).join(",");
  const [seenIds, setSeenIds] = useState(listedIds);
  if (listedIds !== seenIds) {
    setSeenIds(listedIds);
    if (editId && !users.some(u => u.id === editId)) setEditId(null);
  }
  const [editUser, setEditUser] = useState({ email: "", display_name: "" });
  const [search, setSearch] = useState("");
  const [addRoleChoice, setAddRoleChoice] = useState("");
  const [addRoleWsId, setAddRoleWsId] = useState("");
  const [addWsRole, setAddWsRole] = useState("business_user");
  const [addWsId, setAddWsId] = useState("");
  const [addWsCustomerId, setAddWsCustomerId] = useState<string | null>(null);

  const { data: workspaces = [] } = useQuery<AdminWorkspace[]>({
    queryKey: ["admin-workspaces", tenantId],
    queryFn: () => address("", api.getAdminWorkspaces),
  });

  const modelNames = useMemo(() => {
    const map = new Map<string, string>();
    for (const t of tenants) for (const app of t.applications) for (const m of app.models) map.set(m.id, m.name);
    return map;
  }, [tenants]);
  const appNames = useMemo(() => {
    const map = new Map<string, string>();
    for (const t of tenants) for (const app of t.applications) map.set(app.id, app.name);
    return map;
  }, [tenants]);
  // The search's application and model choices; with several tenants
  // listed, an application's name says whose it is.
  const appOfModel = useMemo(() => {
    const map = new Map<string, string>();
    for (const t of tenants) for (const app of t.applications) for (const m of app.models) map.set(m.id, app.id);
    return map;
  }, [tenants]);
  const [appFilter, setAppFilter] = useState("");
  const [modelFilter, setModelFilter] = useState("");
  const appChoices = tenants.flatMap(t => t.applications.map(app => ({
    id: app.id, label: tenants.length > 1 ? `${t.name} › ${app.name}` : app.name, models: app.models,
  })));
  const modelChoices = appChoices.filter(a => !appFilter || a.id === appFilter)
    .flatMap(a => a.models.map(m => ({ id: m.id, label: appFilter ? m.name : `${a.label} › ${m.name}` })));

  const inv = () => {
    qc.invalidateQueries({ queryKey: ["admin-users"] });
    qc.invalidateQueries({ queryKey: ["admin-workspaces"] });
    // New/changed users must show up in the dev persona switcher right away.
    qc.invalidateQueries({ queryKey: ["dev-personas"] });
  };

  // The outcome of the last account-level action, shown above the list: the
  // row it was about may have left the list (removed from this tenant, or a
  // revoke that took the grant it was listed by), and the invite form has
  // closed.
  const [notice, setNotice] = useState<{ tone: "success" | "warning" | "danger"; text: string } | null>(null);
  const failed = (e: unknown) => setNotice({ tone: "danger", text: (e as Error).message });
  // The message sits above the table, and the action that set it may be on a
  // row far down the list: bring it into view (no scroll when it already is).
  const noticeRef = useRef<HTMLDivElement>(null);
  useEffect(() => { if (notice) noticeRef.current?.scrollIntoView({ block: "nearest", behavior: "smooth" }); }, [notice]);
  // A temporary password to hand over, on a deployment with no e-mail: the
  // server returns it once, so it stays until dismissed.
  const [handover, setHandover] = useState<{ email: string; password: string } | null>(null);

  const createUser = useMutation({
    mutationFn: (body: Parameters<typeof api.createAdminUser>[0]) =>
      address(workspaces.find((w) => w.id === body.workspace_id)?.tenant_id, () => api.createAdminUser(body)),
    onMutate: () => { setNotice(null); setHandover(null); },
    // Worded from what was asked, never from the reply: an address that
    // already had an account is only given the role, and the confirmation
    // does not tell the two apart. (The refreshed list still shows such an
    // account as it is — its own name and joined date.) The one exception is
    // a temporary password, which only a new account gets.
    onSuccess: (res, body) => {
      inv();
      setShowCreate(false);
      setNewUser({ email: "", first_name: "", last_name: "", role: "", workspace_id: "", temporary_password: false });
      if (res.temporary_password) {
        setHandover({ email: body.email.trim(), password: res.temporary_password });
        return;
      }
      setNotice({ tone: "success", text: `Invited ${body.email.trim()}. They will be notified of their access.` });
    },
  });
  const updateUser = useMutation({
    mutationFn: () => atUser(editId!, () => api.updateAdminUser(editId!, editUser)),
    onSuccess: () => { inv(); setEditId(null); },
  });
  const reinviteUser = useMutation({
    mutationFn: (u: AdminUser) => atUser(u.id, () => api.resendAdminUserInvite(u.id)),
    onMutate: () => setNotice(null),
    onSuccess: (res, u) => setNotice({ tone: "success", text: `Invitation sent to ${res.email || u.email}.` }),
    onError: failed,
  });
  const reissuePassword = useMutation({
    mutationFn: (u: AdminUser) => atUser(u.id, () => api.issueAdminUserTemporaryPassword(u.id)),
    onMutate: () => { setNotice(null); setHandover(null); },
    onSuccess: (res, u) => setHandover({ email: res.email || u.email, password: res.temporary_password }),
    onError: failed,
  });
  const setEnabled = useMutation({
    mutationFn: ({ u, enabled }: { u: AdminUser; enabled: boolean }) => atUser(u.id, () => api.setAdminUserEnabled(u.id, enabled)),
    onMutate: () => setNotice(null),
    onSuccess: (_res, { u, enabled }) => {
      inv();
      setNotice({ tone: "success", text: enabled ? `${u.display_name} can sign in again.` : `${u.display_name} can no longer sign in.` });
    },
    onError: failed,
  });
  const resetTwoStep = useMutation({
    mutationFn: (u: AdminUser) => atUser(u.id, () => api.resetAdminUserTwoStep(u.id)),
    onMutate: () => setNotice(null),
    onSuccess: (res, u) => setNotice(res.removed > 0
      ? { tone: "success", text: `${u.display_name}'s authenticator app or passkey is removed. At their next sign-in they set up a new one where two-step sign-in is required.` }
      : { tone: "success", text: `${u.display_name} had no authenticator app or passkey to remove.` }),
    onError: failed,
  });
  const removeFromTenant = useMutation({
    mutationFn: (u: AdminUser) => atUser(u.id, () => api.removeAdminUserFromTenant(u.id)),
    onMutate: () => setNotice(null),
    // A developer with no organisation whose grants here were the last to
    // narrow it also loses that developer role; the reply lists it.
    onSuccess: (res, u) => {
      inv();
      if (editId === u.id) setEditId(null);
      const alsoRevoked = accessRemovalNotice(res);
      const removed = `Removed ${u.display_name || u.email} from this tenant.`;
      setNotice(alsoRevoked
        ? { tone: "warning", text: `${removed} ${alsoRevoked}` }
        : { tone: "success", text: removed });
    },
    onError: failed,
  });
  const addRole = useMutation({
    mutationFn: ({ userId, role, workspaceId }: { userId: string; role: string; workspaceId?: string }) =>
      atUser(userId, () => api.addAdminUserRole(userId, role, workspaceId)),
    onSuccess: () => { inv(); setAddRoleChoice(""); setAddRoleWsId(""); setAddWsId(""); setAddWsCustomerId(null); },
  });
  const removeRole = useMutation({
    mutationFn: ({ userId, role, workspaceId }: { userId: string; role: string; workspaceId?: string }) =>
      atUser(userId, () => api.removeAdminUserRole(userId, role, workspaceId)),
    onSuccess: inv,
  });
  const deleteUser = useMutation({
    mutationFn: (id: string) => atUser(id, () => api.deleteAdminUser(id)),
    onMutate: () => setNotice(null),
    onSuccess: inv,
    onError: failed,
  });
  const grantAppAccess = useMutation({
    mutationFn: ({ userId, appId }: { userId: string; appId: string }) => atUser(userId, () => api.grantUserAppAccess(userId, appId)),
    onSuccess: inv,
  });
  // A revoke that goes ahead can take more with it: removing the last
  // application or model that narrows a developer with no tenant also revokes
  // that developer grant, so the account never becomes a builder of every
  // tenant. The reply says what it removed, and it is said above the list —
  // the account may no longer be listed once that grant is gone.
  const revokeNoticed = (res: AccessRemovalResult) => {
    inv();
    const alsoRevoked = accessRemovalNotice(res);
    if (alsoRevoked) setNotice({ tone: "warning", text: alsoRevoked });
  };
  const revokeAppAccess = useMutation({
    mutationFn: ({ userId, appId }: { userId: string; appId: string }) => atUser(userId, () => api.revokeUserAppAccess(userId, appId)),
    onMutate: () => setNotice(null),
    onSuccess: revokeNoticed,
  });
  const grantModelAccess = useMutation({
    mutationFn: ({ userId, modelId }: { userId: string; modelId: string }) => atUser(userId, () => api.grantUserModelAccess(userId, modelId)),
    onSuccess: inv,
  });
  const revokeModelAccess = useMutation({
    mutationFn: ({ userId, modelId }: { userId: string; modelId: string }) => atUser(userId, () => api.revokeUserModelAccess(userId, modelId)),
    onMutate: () => setNotice(null),
    onSuccess: revokeNoticed,
  });
  const { confirm, confirmElement } = useConfirm();

  // A developer may place people into workspaces with a business role, though
  // not decide which applications or models they reach. Derived from the
  // assignable set rather than passed in: whoever can grant a business role at
  // all is exactly who should be able to scope one.
  const canGrantWorkspaceRoles = canManageResourceAccess || assignableRoles.some(r => BUSINESS_ROLES.includes(r));
  // Only a platform admin may assign platform_admin (computeAssignableRoles),
  // so this is exactly "the caller is a platform admin".
  const callerIsPlatformAdmin = assignableRoles.includes("platform_admin");
  // A platform admin may hand over a temporary password instead of the
  // invitation e-mail (an account it sets up itself, such as a demo
  // account), except where every new account gets one anyway.
  const { data: me } = useQuery({ queryKey: ["me"], queryFn: api.getMe, enabled: callerIsPlatformAdmin });
  const offerTemporaryPassword = callerIsPlatformAdmin && !!me && !me.temporary_passwords;
  // That password is kept: the person signs in with it as often as they
  // need, and the key on their row sets a new one (owner 2026-11-28). Where
  // every new account gets one, it is replaced at the first sign-in.
  const passwordsKept = offerTemporaryPassword;
  // A platform admin's account has its roles changed only by a platform admin
  // (platformAccountRolesAllowed in the gateway), so nobody else is offered to.
  // The server says so (platform_account), for platform-wide builders and
  // for platform reach held in the control plane too; one older than the
  // field is read from the account's own platform_admin grant.
  const rolesArePlatformAdmins = (u: AdminUser) => u.platform_account ??
    (!callerIsPlatformAdmin && u.id !== currentUserId && (u.assignments ?? []).some(a => a.role === "platform_admin"));
  // tenant_admin in a workspace is not given to another organisation's
  // account (tenantAdminGrantErr in the gateway): its own tenant could no
  // longer delete or disable it.
  const workspaceRolesFor = (u: AdminUser) => WORKSPACE_ROLES.filter(r =>
    assignableRoles.includes(r) && !(r === "tenant_admin" && u.home_tenant === "other" && !callerIsPlatformAdmin));
  // The workspaces this administrator may give the account role in: of a
  // tenant in the account's database, where the server says the role is
  // grantable (AdminWorkspace.grantable_roles), and not held there already.
  const roleWorkspaces = (u: AdminUser, role: string) => workspaces.filter(w =>
    tenants.some(t => t.id === w.customer_id && inRowDatabase(t, u)) &&
    (w.grantable_roles ? w.grantable_roles.includes(role) : assignableRoles.includes(role)) &&
    !(u.assignments ?? []).some(a => a.role === role && a.workspace_id === w.id));
  // A workspace is named with its tenant when the list spans several.
  const manyTenants = new Set(workspaces.map(w => w.customer_id)).size > 1;
  const workspaceLabel = (w: AdminWorkspace) => manyTenants ? `${w.customer_name} · ${w.name}` : w.name;
  // Anyone else always adds a person with a role inside a workspace: the
  // gateway refuses POST /api/admin/users from them without both, and refuses
  // it the same way whether or not the address already has an account, so
  // the answer never tells the two apart. The form asks for both up front.
  const inviteNeedsRoleAndWorkspace = !callerIsPlatformAdmin;
  // Whether the invite form asks for a workspace for this role — always when
  // it needs one, and for a platform admin always for a business role and
  // optionally for developer and tenant_admin.
  const inviteNeedsWorkspace = (role: string) =>
    inviteNeedsRoleAndWorkspace || BUSINESS_ROLES.includes(role);
  const inviteTakesWorkspace = (role: string) =>
    inviteNeedsWorkspace(role) || (canManageResourceAccess && BUILDER_ROLES.includes(role));

  // A person matches by name, e-mail, a role they hold, the workspace or
  // tenant a role is held in, or an application or model their access names;
  // the one being edited stays in view.
  const q = search.trim().toLowerCase();
  // Who reaches an application or model, as the engine decides it: any
  // application grant limits a person to the applications granted, any
  // model grant to the models granted ("All apps/models": neither).
  const reachesApp = (u: AdminUser, appId: string) =>
    (!(u.app_ids ?? []).length || u.app_ids!.includes(appId))
    && (!(u.model_ids ?? []).length || u.model_ids!.some(m => appOfModel.get(m) === appId));
  const reachesModel = (u: AdminUser, modelId: string) =>
    reachesApp(u, appOfModel.get(modelId) ?? "")
    && (!(u.model_ids ?? []).length || u.model_ids!.includes(modelId));
  const filtering = !!(q || appFilter || modelFilter);
  const shownUsers = users.filter(u => u.id === editId || (
    (!q || [u.display_name, u.email, ...(u.assignments ?? []).flatMap(a => [a.role, roleLabel(a.role), a.workspace_name, a.customer_name]),
      ...(u.app_ids ?? []).map(id => appNames.get(id)), ...(u.model_ids ?? []).map(id => modelNames.get(id))]
      .some(v => v?.toLowerCase().includes(q)))
    && (!appFilter || reachesApp(u, appFilter))
    && (!modelFilter || reachesModel(u, modelFilter))));

  return (
    <div>
      <div style={{ marginBottom: 16 }}>
        <div style={{ display: "flex", gap: 12, alignItems: "center", flexWrap: "wrap", marginBottom: showCreate ? 16 : 0 }}>
          <Button
            leadingIcon={showCreate ? undefined : <Plus size={14} />}
            onClick={() => setShowCreate((v) => !v)}
          >
            {showCreate ? "Cancel" : "Invite user"}
          </Button>
          <SearchInput value={search} onChange={(e) => setSearch(e.target.value)}
            placeholder="Search name, e-mail, role, workspace, app, model…" width={320} />
          {appChoices.length > 0 && (
            <Select value={appFilter} aria-label="Filter by application" style={{ width: 200, flex: "0 0 auto" }}
              onChange={(e) => { setAppFilter(e.target.value); setModelFilter(""); }}>
              <option value="">Any application</option>
              {appChoices.map(a => <option key={a.id} value={a.id}>{a.label}</option>)}
            </Select>
          )}
          {modelChoices.length > 0 && (
            <Select value={modelFilter} aria-label="Filter by model" style={{ width: 200, flex: "0 0 auto" }}
              onChange={(e) => setModelFilter(e.target.value)}>
              <option value="">Any model</option>
              {modelChoices.map(m => <option key={m.id} value={m.id}>{m.label}</option>)}
            </Select>
          )}
          {filtering && <span className="mvx-admin-muted">{shownUsers.length} of {users.length} users</span>}
        </div>
        {showCreate && (
          <div className="mvx-panel" style={{ padding: 16, maxWidth: 640 }}>
            <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 10, marginBottom: 12 }}>
              <Field label="Email">
                <TextInput value={newUser.email} onChange={e => setNewUser(u => ({ ...u, email: e.target.value }))}
                  placeholder="user@acme.com" />
              </Field>
              {/* Both names, not one "display name": Keycloak's realm marks
                  first and last mandatory, so an account missing either meets
                  the invited user with an "Update Account Information" form
                  before they can finish signing in — asking them for something
                  whoever invited them already knew. */}
              <Field label="First name">
                <TextInput value={newUser.first_name} onChange={e => setNewUser(u => ({ ...u, first_name: e.target.value }))}
                  placeholder="Jane" />
              </Field>
              <Field label="Last name">
                <TextInput value={newUser.last_name} onChange={e => setNewUser(u => ({ ...u, last_name: e.target.value }))}
                  placeholder="Smith" />
              </Field>
              {rolesLoading && (
                <Field label="Initial Role">
                  <span role="status" className="mvx-admin-muted" style={{ fontSize: 13 }}>Loading the roles you can give…</span>
                </Field>
              )}
              {!rolesLoading && assignableRoles.length > 0 && (
                <Field label="Initial Role" required={inviteNeedsRoleAndWorkspace}
                  // An address that already belongs to another organisation
                  // is not added as tenant admin (tenantAdminGrantErr), and
                  // the reply cannot say so without telling the address apart.
                  description={newUser.role === "tenant_admin" && !callerIsPlatformAdmin
                    ? "an address that already belongs to another organisation is not added as tenant admin: invite it with another role, or ask a platform admin"
                    : undefined}>
                  <Select
                    value={newUser.role}
                    required={inviteNeedsRoleAndWorkspace}
                    onChange={e => setNewUser(u => ({
                      ...u,
                      role: e.target.value,
                      workspace_id: inviteTakesWorkspace(e.target.value) ? u.workspace_id : "",
                    }))}
                  >
                    {inviteNeedsRoleAndWorkspace
                      ? <option value="" disabled>Select a role…</option>
                      : <option value="">None</option>}
                    {/* Every role this actor may assign, not just the platform
                        tiers. A developer's whole assignable set is the
                        business roles, so filtering to the whole-tenant roles left
                        them an empty dropdown and no way to give an invited
                        user any role at all. */}
                    {assignableRoles.map((role) => <option key={role} value={role}>{roleLabel(role)}</option>)}
                  </Select>
                </Field>
              )}
              {inviteTakesWorkspace(newUser.role) && (
                <Field
                  label="Workspace"
                  required={inviteNeedsRoleAndWorkspace}
                  description={inviteNeedsRoleAndWorkspace
                    ? "People are always added to a workspace"
                    : BUSINESS_ROLES.includes(newUser.role)
                      ? "a business role grants nothing until it is scoped to a workspace"
                      : "optional — limits the role to one workspace"}
                >
                  {/* The native required (no <form> here, so no browser
                      popup) is what tells assistive tech the field is
                      required; Field's asterisk is visual only. */}
                  <Select value={newUser.workspace_id} required={inviteNeedsRoleAndWorkspace}
                    onChange={e => setNewUser(u => ({ ...u, workspace_id: e.target.value }))}>
                    {inviteNeedsWorkspace(newUser.role)
                      ? <option value="" disabled={inviteNeedsRoleAndWorkspace}>Select a workspace…</option>
                      : <option value="">No specific workspace</option>}
                    {workspaces.map(w => (
                      <option key={w.id} value={w.id}>{w.customer_name} — {w.name}</option>
                    ))}
                  </Select>
                </Field>
              )}
            </div>
            {offerTemporaryPassword && (
              <div style={{ marginBottom: 12 }}>
                <Checkbox
                  label="Password instead of an invitation e-mail"
                  checked={newUser.temporary_password}
                  onChange={e => setNewUser(u => ({ ...u, temporary_password: e.target.checked }))}
                />
                <div className="mvx-admin-muted" style={{ fontSize: 13, marginTop: 4 }}>
                  For someone who cannot receive e-mail, such as a demo account: no e-mail is sent and the address
                  is not confirmed. The password is shown once; they keep signing in with it, and the key on their
                  row sets a new one.
                </div>
              </div>
            )}
            <Button
              variant="primary"
              onClick={() => {
                // Asked for only when ticked: unticked, the request is what it always was.
                const { temporary_password, ...invite } = newUser;
                createUser.mutate(offerTemporaryPassword && temporary_password ? { ...invite, temporary_password: true } : invite);
              }}
              disabled={rolesLoading || !newUser.email || !newUser.first_name || !newUser.last_name ||
                (inviteNeedsRoleAndWorkspace && !newUser.role) ||
                (inviteNeedsWorkspace(newUser.role) && !newUser.workspace_id)}
              loading={createUser.isPending}
              loadingLabel="Creating…"
            >
              Create user
            </Button>
            {createUser.isError && <p className="mvx-admin-error" style={{ marginTop: 8 }}>{(createUser.error as Error).message}</p>}
          </div>
        )}
      </div>

      {notice && (
        <div ref={noticeRef} role={notice.tone === "danger" ? "alert" : "status"} style={{ marginBottom: 12, scrollMarginTop: 16 }}>
          <InlineAlert tone={notice.tone}>{notice.text}</InlineAlert>
        </div>
      )}

      {/* A dialog, not a box above the table: the key icon sits on a row
          that may be far down the list, and the password is shown only
          once. Locked, so a stray click beside it or Esc cannot lose it;
          Done or the close button ends it. */}
      <Dialog open={!!handover} onClose={() => setHandover(null)} title={passwordsKept ? "Password" : "Temporary password"} locked>
        {handover && (
          <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
            {passwordsKept ? (
              <span>
                Give {handover.email} this password; it is shown only now. They sign in with their e-mail address
                and this password, as often as they need. If it is lost, the key on their row sets a new one.
              </span>
            ) : (
              <span>
                Give {handover.email} this temporary password; it is shown only now. They sign in with their
                e-mail address and choose their own password at their first sign-in.
              </span>
            )}
            <CopyField label={passwordsKept ? "Password" : "Temporary password"} value={handover.password} />
            <div style={{ display: "flex", justifyContent: "flex-end" }}>
              <Button variant="primary" onClick={() => setHandover(null)}>Done</Button>
            </div>
          </div>
        )}
      </Dialog>

      <div className="mvx-table-wrap">
        <table className="mvx-table">
          <thead>
            <tr>
              <th>Name</th>
              <th>Email</th>
              <th>Role</th>
              <th>Access</th>
              <th>Joined</th>
              <th style={{ width: 132 }}>Actions</th>
            </tr>
          </thead>
          <tbody>
            {filtering && shownUsers.length === 0 && (
              <tr><td colSpan={6} style={{ padding: 20, textAlign: "center" }} className="mvx-admin-muted">
                {q ? `No users match "${search.trim()}"` : "No users"}
                <Txt>{appFilter || modelFilter ? ` with access to ${modelFilter ? modelChoices.find(m => m.id === modelFilter)?.label : appChoices.find(a => a.id === appFilter)?.label}` : ""}</Txt>
              </td></tr>
            )}
            {shownUsers.map((u) => editId === u.id ? (
              <tr key={`${u.tenant_id ?? ""}:${u.id}`}>
                <td colSpan={6} style={{ padding: "16px 20px", background: "var(--color-surface-subtle)" }}>
                  <div className="mvx-admin-inline-form" style={{ marginBottom: isForeignAccount(u) || updateUser.isError ? 8 : 16 }}>
                    {permissionsOf(u).rename ? (
                      <>
                        {/* Read-only: the address is also the sign-in identity in
                            the identity provider, and editing it here would change
                            only this side. The account would keep signing in under
                            the old address while the app displayed the new one,
                            and invitations would go to whichever the provider
                            still holds. Changing someone's address means
                            re-inviting them. */}
                        <TextInput value={editUser.email} readOnly disabled
                          aria-label="Email (cannot be changed)"
                          title="Email is the sign-in identity and cannot be changed here"
                          style={{ width: 220 }} />
                        <TextInput value={editUser.display_name} onChange={e => setEditUser(x => ({ ...x, display_name: e.target.value }))}
                          placeholder="display name" style={{ width: 180 }} />
                        <Button variant="primary" onClick={() => updateUser.mutate()} loading={updateUser.isPending} loadingLabel="Saving…">Save</Button>
                        <Button onClick={() => setEditId(null)}>Cancel</Button>
                      </>
                    ) : (
                      <>
                        {/* The name is not this administrator's to change —
                            the account is another organisation's, or the
                            server says no — so it is shown, not offered. */}
                        <span style={{ fontWeight: 600 }}>{u.display_name}</span>
                        <span className="mvx-admin-mono mvx-admin-muted">{u.email}</span>
                        <Button onClick={() => setEditId(null)}>Close</Button>
                      </>
                    )}
                  </div>
                  {isForeignAccount(u) && (
                    <p className="mvx-admin-muted" style={{ margin: "0 0 16px" }}>{foreignAccountNote(u)}</p>
                  )}
                  {updateUser.isError && (
                    <p className="mvx-admin-error" role="alert" style={{ margin: "0 0 16px" }}>{(updateUser.error as Error).message}</p>
                  )}

                  {/* A platform role is held above every tenant; tenant
                      roles inside one. Stated on the screen, because one
                      "Platform roles" list used to hold tenant admin and
                      developer too. */}
                  {(callerIsPlatformAdmin || unscopedOf(u).some(a => a.role === PLATFORM_ROLE)) && (
                    <div style={{ marginBottom: 14 }}>
                      <div className="mvx-admin-revisions__label" style={{ marginBottom: 2 }}>Platform role</div>
                      <p className="mvx-admin-muted" style={{ margin: "0 0 6px", fontSize: 12 }}>
                        Platform admin runs the whole deployment: every tenant, its people and its settings.
                      </p>
                      <div style={{ display: "flex", gap: 6, flexWrap: "wrap", alignItems: "center" }}>
                        {unscopedOf(u).filter(a => a.role === PLATFORM_ROLE).map(a => (
                          <RemovableRoleChip
                            key={assignmentKey(a)}
                            role={a.role}
                            label={roleLabel(a.role)}
                            onRemove={assignableRoles.includes(a.role) ? () => removeRole.mutate({ userId: u.id, role: a.role }) : undefined}
                            blockedReason={isLastOwnAdminGrant(u, a, currentUserId)
                              ? "This is what grants you user administration — another administrator has to remove it"
                              : undefined}
                            removing={removeRole.isPending}
                          />
                        ))}
                        {!unscopedOf(u).some(a => a.role === PLATFORM_ROLE) && <span className="mvx-admin-muted">None</span>}
                        {!unscopedOf(u).some(a => a.role === PLATFORM_ROLE) && assignableRoles.includes(PLATFORM_ROLE) && !isForeignAccount(u) &&
                          (u.grantable_roles ? u.grantable_roles.includes(PLATFORM_ROLE) : true) && (
                          <Button size="sm" aria-label="Add platform role" disabled={addRole.isPending}
                            onClick={() => confirm({
                              title: "Make platform admin?",
                              body: `"${u.display_name}" will run the whole deployment: every tenant, its people and its settings.`,
                              confirmLabel: "Make platform admin",
                              onConfirm: () => addRole.mutate({ userId: u.id, role: PLATFORM_ROLE }),
                            })}>
                            Make platform admin
                          </Button>
                        )}
                      </div>
                    </div>
                  )}

                  <div style={{ marginBottom: 14 }}>
                    <div className="mvx-admin-revisions__label" style={{ marginBottom: 2 }}>Tenant roles</div>
                    <p className="mvx-admin-muted" style={{ margin: "0 0 6px", fontSize: 12 }}>
                      {/* Without a workspace, these roles apply to the
                          account's own tenant — and, on an account of none,
                          beyond any one tenant (platformWideGrantErr). */}
                      {u.home_tenant === "none"
                        ? "This account belongs to no tenant: developer without a workspace builds in every tenant, and tenant admin administers every tenant it holds a role in. User and business admin are given in a workspace, and listed under it below."
                        : "Tenant admin and developer cover the account's own tenant. User and business admin are given in a workspace, and listed under it below."}
                    </p>
                    <div style={{ display: "flex", gap: 6, flexWrap: "wrap", alignItems: "center" }}>
                      {unscopedOf(u).filter(a => a.role !== PLATFORM_ROLE).map(a => (
                        <RemovableRoleChip
                          key={assignmentKey(a)}
                          role={a.role}
                          label={roleLabel(a.role)}
                          // A role with no workspace belongs to the account's
                          // own organisation; on another's it is not this
                          // administrator's to take away.
                          onRemove={assignableRoles.includes(a.role) && !isForeignAccount(u) && !rolesArePlatformAdmins(u)
                            ? () => removeRole.mutate({ userId: u.id, role: a.role }) : undefined}
                          blockedReason={isLastOwnAdminGrant(u, a, currentUserId)
                            ? "This is what grants you user administration — another administrator has to remove it"
                            : undefined}
                          removing={removeRole.isPending}
                        />
                      ))}
                      {!unscopedOf(u).some(a => a.role !== PLATFORM_ROLE) && (
                        <span className="mvx-admin-muted">
                          {(u.assignments ?? []).some(a => a.workspace_id !== "") ? "Only in workspaces" : "None"}
                        </span>
                      )}
                      {(() => {
                        // One list for every tenant role this administrator
                        // may give: tenant admin and developer for the whole
                        // tenant, and the business roles, which grant nothing
                        // outside a workspace and so are given in one (they
                        // used to be reachable only through Add workspace
                        // below, and looked missing).
                        const existing = unscopedOf(u).map(a => a.role);
                        const wholeTenant = isForeignAccount(u) || rolesArePlatformAdmins(u) ? [] : TENANT_WIDE_ROLES.filter(r =>
                          !existing.includes(r) && assignableRoles.includes(r) && (u.grantable_roles ? u.grantable_roles.includes(r) : true));
                        const inWorkspace = canGrantWorkspaceRoles && !rolesArePlatformAdmins(u)
                          ? BUSINESS_ROLES.filter(r => roleWorkspaces(u, r).length > 0) : [];
                        if (!wholeTenant.length && !inWorkspace.length) return null;
                        const needsWorkspace = BUSINESS_ROLES.includes(addRoleChoice);
                        const choices = needsWorkspace ? roleWorkspaces(u, addRoleChoice) : [];
                        const wsId = addRoleWsId || (choices.length === 1 ? choices[0].id : "");
                        return (
                          <div className="mvx-admin-inline-form">
                            <Select value={addRoleChoice} onChange={e => { setAddRoleChoice(e.target.value); setAddRoleWsId(""); }}
                              style={{ width: 230 }} aria-label="Add tenant role">
                              <option value="">+ Add tenant role…</option>
                              {wholeTenant.map(r => <option key={r} value={r}>{roleLabel(r)} — {u.home_tenant === "none" ? "without a workspace" : "whole tenant"}</option>)}
                              {inWorkspace.map(r => <option key={r} value={r}>{roleLabel(r)} — in a workspace</option>)}
                            </Select>
                            {needsWorkspace && (
                              <Select value={wsId} onChange={e => setAddRoleWsId(e.target.value)}
                                style={{ width: 220 }} aria-label="Workspace for the role">
                                <option value="" disabled>Select a workspace…</option>
                                {choices.map(w => <option key={w.id} value={w.id}>{workspaceLabel(w)}</option>)}
                              </Select>
                            )}
                            {addRoleChoice && (
                              <Button variant="primary" size="sm" disabled={addRole.isPending || (needsWorkspace && !wsId)}
                                onClick={() => addRole.mutate({ userId: u.id, role: addRoleChoice, workspaceId: needsWorkspace ? wsId : undefined })}>
                                Add
                              </Button>
                            )}
                          </div>
                        );
                      })()}
                    </div>
                    {/* The server has the last word — it refuses, say, the
                        tenant's last tenant admin — and its reason is shown
                        under the account it was about. */}
                    {[...(addWsCustomerId === null ? [addRole] : []), removeRole]
                      .filter(m => m.isError && m.variables?.userId === u.id)
                      .map((m, i) => <p key={i} className="mvx-admin-error" role="alert" style={{ marginTop: 6 }}>{(m.error as Error).message}</p>)}
                  </div>

                  {/* Two different permissions share this block. Placing
                      someone in a workspace with a business role is open to
                      developers; deciding which application or model they
                      reach is not, and stays behind canManageResourceAccess
                      below. Mirrors canGrantWorkspaceRole in the gateway. */}
                  {(canManageResourceAccess || canGrantWorkspaceRoles) && (
                  <div>
                    <div className="mvx-admin-revisions__label" style={{ marginBottom: 8 }}>
                      {canManageResourceAccess ? "Resource access" : "Workspace roles"}
                    </div>
                    {tenants.filter(tenant => inRowDatabase(tenant, u)).map(tenant => {
                      const wsAssignments = (u.assignments ?? []).filter(a => a.workspace_id !== "" && a.customer_name === tenant.name);
                      const custWorkspaces = workspaces.filter(w => w.customer_id === tenant.id);
                      const appIds = u.app_ids ?? [];
                      const modelIds = u.model_ids ?? [];
                      const isGrantingHere = addWsCustomerId === tenant.id;

                      return (
                        <div key={tenant.id} className="mvx-admin-object" style={{ marginBottom: 10 }}>
                          <div className="mvx-admin-object__header" style={{ flexWrap: "wrap" }}>
                            <span style={{ fontSize: 12, fontWeight: 700, color: "var(--color-info)", marginRight: 4 }}>{tenant.name}</span>
                            {wsAssignments.map(a => (
                              <RemovableRoleChip
                                key={assignmentKey(a)}
                                role={a.role}
                                label={`${a.workspace_name} · ${roleLabel(a.role)}`}
                                onRemove={assignableRoles.includes(a.role) && !rolesArePlatformAdmins(u)
                                  ? () => removeRole.mutate({ userId: u.id, role: a.role, workspaceId: a.workspace_id }) : undefined}
                                blockedReason={isLastOwnAdminGrant(u, a, currentUserId)
                                  ? "This is what grants you user administration — another administrator has to remove it"
                                  : undefined}
                                removing={removeRole.isPending}
                              />
                            ))}
                            {wsAssignments.length === 0 && <span className="mvx-admin-muted">No workspace access</span>}
                            {!rolesArePlatformAdmins(u) && <Button
                              size="sm"
                              variant="ghost"
                              style={{ marginLeft: "auto" }}
                              leadingIcon={isGrantingHere ? undefined : <Plus size={13} />}
                              onClick={() => { setAddWsCustomerId(isGrantingHere ? null : tenant.id); setAddWsId(""); setAddWsRole("business_user"); }}
                            >
                              {isGrantingHere ? "Cancel" : "Add workspace"}
                            </Button>}
                          </div>

                          {isGrantingHere && (
                            <div className="mvx-admin-inline-form" style={{ padding: "8px 12px", borderBottom: "1px solid var(--color-border)", background: "var(--color-warning-bg)" }}>
                              <Select value={addWsId} onChange={e => setAddWsId(e.target.value)}
                                style={{ flex: 2 }} aria-label="Select workspace">
                                <option value="">Select workspace...</option>
                                {custWorkspaces.map(w => <option key={w.id} value={w.id}>{w.name}</option>)}
                              </Select>
                              <Select value={addWsRole} onChange={e => setAddWsRole(e.target.value)}
                                style={{ flex: 1 }} aria-label="Select role">
                                {workspaceRolesFor(u).map(r => <option key={r} value={r}>{roleLabel(r)}</option>)}
                              </Select>
                              <Button
                                variant="primary"
                                size="sm"
                                disabled={!addWsId || addRole.isPending}
                                onClick={() => addRole.mutate({ userId: u.id, role: addWsRole, workspaceId: addWsId })}
                              >
                                Grant
                              </Button>
                            </div>
                          )}
                          {/* A grant refused here is said here, by the form that asked. */}
                          {isGrantingHere && addRole.isError && addRole.variables?.userId === u.id && (
                            <p className="mvx-admin-error" role="alert" style={{ margin: 0, padding: "6px 12px" }}>{(addRole.error as Error).message}</p>
                          )}

                          {canManageResourceAccess && tenant.applications.length === 0 && (
                            <div className="mvx-admin-muted" style={{ padding: "8px 12px" }}>No applications.</div>
                          )}
                          {/* Apps and models: one box's tick copied onto chosen ones, as in a spreadsheet (2026-11-29). */}
                          {canManageResourceAccess && (
                            <UserResourceTicks applications={tenant.applications} appIds={appIds} modelIds={modelIds}
                              setApp={(appId, on) => (on ? grantAppAccess : revokeAppAccess).mutate({ userId: u.id, appId })}
                              setModel={(modelId, on) => (on ? grantModelAccess : revokeModelAccess).mutate({ userId: u.id, modelId })} />
                          )}
                        </div>
                      );
                    })}
                    {/* The server may refuse a grant or revoke (the last application
                        or model narrowing a developer with no tenant, say); its
                        reason is shown under the account it was about, as sent. */}
                    {[grantAppAccess, revokeAppAccess, grantModelAccess, revokeModelAccess]
                      .filter(m => m.isError && m.variables?.userId === u.id)
                      .map((m, i) => <p key={i} className="mvx-admin-error" role="alert" style={{ marginTop: 4 }}>{(m.error as Error).message}</p>)}
                  </div>
                  )}
                </td>
              </tr>
            ) : (
              <tr key={`${u.tenant_id ?? ""}:${u.id}`}>
                <td style={{ fontWeight: 500 }}>
                  {u.display_name}
                  {u.disabled_at && <> <StatusBadge tone="warning">Disabled</StatusBadge></>}
                  {isForeignAccount(u) && (
                    <div className="mvx-admin-muted" style={{ fontSize: 11, fontWeight: 400 }}>{foreignAccountNote(u)}</div>
                  )}
                  {manyDatabases && (
                    <div className="mvx-admin-muted" style={{ fontSize: 11, fontWeight: 400 }} data-testid="user-database">
                      {u.tenant_id === CONTROL_PLANE ? "Control plane" : u.tenant_name || "This tenant"}
                    </div>
                  )}
                </td>
                <td className="mvx-admin-mono mvx-admin-muted">{u.email}</td>
                <td>
                  <div style={{ display: "flex", gap: 4, flexWrap: "wrap" }}>
                    {(() => {
                      const unique = [...new Set((u.assignments ?? []).map(a => a.role))];
                      if (unique.length === 0) return <span className="mvx-admin-muted">-</span>;
                      return unique.map(role => <RoleBadge key={role} role={role} />);
                    })()}
                  </div>
                </td>
                <td>
                  <div style={{ display: "flex", gap: 4, flexWrap: "wrap" }}>
                    {(() => {
                      const appIds = u.app_ids ?? [];
                      const modelIds = u.model_ids ?? [];
                      if (appIds.length === 0 && modelIds.length === 0) {
                        return <span className="mvx-admin-muted">All apps/models</span>;
                      }
                      return (
                        <>
                          {appIds.map(aid => (
                            <StatusBadge key={aid} tone="brand">App: {appNames.get(aid) ?? aid.slice(0, 8)}</StatusBadge>
                          ))}
                          {modelIds.map(mid => (
                            <StatusBadge key={mid} tone="info">Model: {modelNames.get(mid) ?? mid.slice(0, 8)}</StatusBadge>
                          ))}
                        </>
                      );
                    })()}
                  </div>
                </td>
                <td className="mvx-admin-muted">{u.created_at.slice(0, 10)}</td>
                <td>
                  {/* A platform admin can only be modified by another platform
                      admin — the server enforces this; hide the controls too. */}
                  {(assignableRoles.includes("platform_admin") || !u.assignments.some(a => a.role === "platform_admin")) && (
                    <div style={{ display: "flex", gap: 4 }}>
                      <IconButton
                        aria-label={`Edit ${u.display_name}`}
                        title="Edit"
                        size={28}
                        onClick={() => { setEditId(u.id); updateUser.reset(); setEditUser({ email: u.email, display_name: u.display_name }); setAddRoleChoice(""); setAddRoleWsId(""); addRole.reset(); removeRole.reset(); setAddWsId(""); setAddWsRole("business_user"); setAddWsCustomerId(null); }}
                      >
                        <Pencil size={14} aria-hidden="true" />
                      </IconButton>
                      {/* Account-level actions are offered as the server's
                          permissions say, never guessed: a tenant admin
                          changes only its own tenant's accounts. */}
                      {permissionsOf(u).reinvite && (
                        <IconButton
                          aria-label={`Resend invitation to ${u.display_name}`}
                          title="Resend invitation"
                          size={28}
                          disabled={reinviteUser.isPending}
                          onClick={() => reinviteUser.mutate(u)}
                        >
                          <Mail size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                      {permissionsOf(u).temporary_password && (
                        <IconButton
                          aria-label={passwordsKept ? `New password for ${u.display_name}` : `New temporary password for ${u.display_name}`}
                          title={passwordsKept
                            ? "New password: shown once, it replaces the one a platform admin set"
                            : "New temporary password: for someone who has not signed in yet"}
                          size={28}
                          disabled={reissuePassword.isPending}
                          onClick={() => reissuePassword.mutate(u)}
                        >
                          <KeyRound size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                      {permissionsOf(u).disable && (
                        <IconButton
                          aria-label={`API tokens of ${u.display_name}`}
                          title="API tokens: what reaches your data as this person"
                          size={28}
                          onClick={() => setTokensOf(u)}
                        >
                          <KeySquare size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                      {permissionsOf(u).disable && (u.disabled_at ? (
                        <IconButton
                          aria-label={`Enable ${u.display_name}`}
                          title="Enable: let them sign in again"
                          size={28}
                          disabled={setEnabled.isPending}
                          onClick={() => setEnabled.mutate({ u, enabled: true })}
                        >
                          <UserCheck size={14} aria-hidden="true" />
                        </IconButton>
                      ) : (
                        <IconButton
                          aria-label={`Disable ${u.display_name}`}
                          title="Disable: they cannot sign in until enabled"
                          size={28}
                          disabled={setEnabled.isPending}
                          onClick={() => confirm({
                            title: "Disable this account?",
                            body: `"${u.display_name}" will not be able to sign in. Their roles, access and data stay, and you can enable the account again at any time.`,
                            confirmLabel: "Disable account",
                            onConfirm: () => setEnabled.mutate({ u, enabled: false }),
                          })}
                        >
                          <UserX size={14} aria-hidden="true" />
                        </IconButton>
                      ))}
                      {permissionsOf(u).reset_two_step && (
                        <IconButton
                          aria-label={`Reset two-step sign-in of ${u.display_name}`}
                          title="Reset two-step sign-in: for a lost phone"
                          size={28}
                          disabled={resetTwoStep.isPending}
                          onClick={() => confirm({
                            title: "Reset two-step sign-in?",
                            body: `"${u.display_name}"'s authenticator app and passkeys are removed: use it when they lost their phone, after making sure it is really them who asks. Their password stays; they are signed out everywhere. They and the other administrators are told.`,
                            confirmLabel: "Reset two-step sign-in",
                            onConfirm: () => resetTwoStep.mutate(u),
                          })}
                        >
                          <Smartphone size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                      {/* Another organisation's account (or one with none)
                          is not this administrator's to delete — only what
                          it holds here is theirs to take back. */}
                      {permissionsOf(u).remove_from_tenant && u.home_tenant !== "own" && (
                        <IconButton
                          aria-label={`Remove ${u.display_name} from this tenant`}
                          title="Remove from this tenant"
                          danger
                          size={28}
                          disabled={removeFromTenant.isPending}
                          onClick={() => confirm({
                            title: "Remove from this tenant?",
                            body: `This removes every role and access grant "${u.display_name}" holds in your tenant's workspaces, applications and models. `
                              + (hasNarrowedDeveloperGrant(u)
                                ? "Their developer role belongs to no organisation and is limited to the applications or models it was given: "
                                  + "if yours are the last of them, that developer role is revoked too, so it never reaches every tenant. "
                                  + "Nothing else about their account changes."
                                : "Their account itself is not changed."),
                            confirmLabel: "Remove from this tenant",
                            onConfirm: () => removeFromTenant.mutate(u),
                          })}
                        >
                          <UserMinus size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                      {/* Deleting your own account takes the row and the
                          identity-provider login with it, so there is no way
                          back through the console — least of all for the sole
                          platform admin. Left visible but inert, because a
                          missing button just reads as a bug. */}
                      {u.id === currentUserId ? (
                        u.permissions && (
                          <IconButton
                            aria-label="You cannot delete your own account"
                            title="You cannot delete your own account — ask another administrator"
                            danger
                            size={28}
                            disabled
                          >
                            <Trash2 size={14} aria-hidden="true" />
                          </IconButton>
                        )
                      ) : permissionsOf(u).delete && (
                        <IconButton
                          aria-label={`Delete ${u.display_name}`}
                          title="Delete"
                          danger
                          size={28}
                          onClick={() => confirm({ title: "Delete user?", body: `This removes "${u.display_name}" and revokes all their access.`, confirmLabel: "Delete user", onConfirm: () => deleteUser.mutate(u.id) })}
                        >
                          <Trash2 size={14} aria-hidden="true" />
                        </IconButton>
                      )}
                    </div>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {confirmElement}
      <UserApiTokensDialog user={tokensOf} at={atUser} onClose={() => setTokensOf(null)} />
    </div>
  );
}

// A person's applications and models (Tenant admin › Users): each tick saves
// at once, as before; one box's tick is also copied and pasted onto any boxes
// chosen, as in a spreadsheet (useCellPaste, 2026-11-29) — Shift-click a range,
// ⌘/Ctrl-click one by one — each box whose state differs granted or revoked.
function UserResourceTicks({ applications, appIds, modelIds, setApp, setModel }: {
  applications: { id: string; name: string; models: { id: string; name: string }[] }[];
  appIds: string[];
  modelIds: string[];
  setApp: (appId: string, on: boolean) => void;
  setModel: (modelId: string, on: boolean) => void;
}) {
  const appUnrestricted = appIds.length === 0;
  const modelUnrestricted = modelIds.length === 0;
  const visible = (appId: string) => appIds.includes(appId) || appUnrestricted;
  const keys = applications.flatMap(app => [`app:${app.id}`, ...(visible(app.id) ? app.models.map(m => `model:${m.id}`) : [])]);
  const isOn = (key: string) => key.startsWith("app:") ? appIds.includes(key.slice(4)) : modelIds.includes(key.slice(6));
  const apply = (key: string, on: boolean) => {
    if (isOn(key) === on) return;
    if (key.startsWith("app:")) setApp(key.slice(4), on); else setModel(key.slice(6), on);
  };
  const { scope: pasteRef, ...cells } = useCellPaste(keys, isOn, (ks, on) => ks.forEach(k => apply(k, on)));
  const tick = (key: string) => (e: React.MouseEvent<HTMLInputElement>) => {
    if (cells.click(key, e)) { e.preventDefault(); return; }
    apply(key, !isOn(key));
  };
  const chosenStyle = (key: string): React.CSSProperties | undefined =>
    cells.isChosen(key) && cells.chosen.size > 1 ? { background: "var(--color-selected-bg)", borderRadius: 4 } : undefined;
  if (applications.length === 0) return null; // said above ("No applications.")
  return (
    <div ref={pasteRef} tabIndex={-1} onKeyDown={cells.onKeyDown} style={{ outline: "none" }}>
      {applications.map((app, ai) => {
        const appChecked = appIds.includes(app.id);
        return (
          <div key={app.id} style={{ borderBottom: ai < applications.length - 1 ? "1px solid var(--color-border)" : "none" }}>
            <div style={{ padding: "7px 12px 7px 16px", ...chosenStyle(`app:${app.id}`) }}>
              <Checkbox
                checked={appChecked}
                title={appUnrestricted && !appChecked ? "Currently unrestricted - check to restrict to specific apps" : undefined}
                onClick={tick(`app:${app.id}`)}
                onChange={() => {}}
                label={
                  <>
                    <span style={{ fontSize: 12, fontWeight: 600 }}>{app.name}</span>
                    {appUnrestricted && <span className="mvx-admin-muted" style={{ fontStyle: "italic", marginLeft: 6 }}>unrestricted</span>}
                  </>
                }
              />
            </div>
            {visible(app.id) && app.models.length > 0 && (
              <div style={{ paddingLeft: 44, paddingBottom: 6 }}>
                {app.models.map(model => {
                  const modelChecked = modelIds.includes(model.id);
                  return (
                    <div key={model.id} style={{ padding: "3px 0", ...chosenStyle(`model:${model.id}`) }}>
                      <Checkbox
                        checked={modelChecked}
                        title={modelUnrestricted && !modelChecked ? "Currently unrestricted - check to restrict to specific models" : undefined}
                        onClick={tick(`model:${model.id}`)}
                        onChange={() => {}}
                        label={
                          <>
                            <span style={{ fontSize: 11 }}>{model.name}</span>
                            {modelUnrestricted && <span className="mvx-admin-muted" style={{ fontStyle: "italic", marginLeft: 6 }}>unrestricted</span>}
                          </>
                        }
                      />
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        );
      })}
      {keys.length > 4 && <p className="mvx-admin-muted" style={{ fontSize: 11, margin: "4px 12px 6px" }}>{pasteHint("box")}</p>}
    </div>
  );
}
