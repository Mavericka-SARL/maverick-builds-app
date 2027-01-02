import { useState, Suspense } from "react";
import { useQuery } from "@tanstack/react-query";
import { Boxes, Users, ScrollText, Server, KeyRound, Bell, Sparkles, Fingerprint, UserPlus, BarChart3, Palette, Layers, Link2, MessageSquare, Gauge, ShieldCheck, LogIn } from "lucide-react";
import { api } from "../../api/client";
import { SettingsScopePicker, DEPLOYMENT_SCOPE } from "./SettingsScopePicker";
import { UsersScopePicker } from "./UsersScopePicker";
import { ALL_PEOPLE, peopleIn } from "./people";
import { computeAssignableRoles, canManageResourceAccess } from "../admin/roles";
import { PageLayout, LoadingState, ErrorState } from "../../ui";
import { tabId, localTab, sectionOf, type ConsoleSection, type SectionId, type SectionInput } from "../../router/sections";
import { InfraNodesTab, SecurityCheckTab, SignInsTab, LicenseTab, PlansTab, NotificationSettingsTab, ModelLinksTab, ChatConnectorSettingsTab, AIPolicyCard, ServiceLimitsTab, AdvisorKeyTab, AIKeysTab, TenantAIKeysTab, SsoTab, ScimTab, UsageTab, BrandingTab, ApplicationsView, AuditView, UsersPanel } from "./screens";

/** Tabs whose content is one tenant's (or the deployment's) settings. */
const SCOPED_TABS = new Set<string>(["security", "sign-ins", "notifications", "chat-connector", "job-limits", "ai-keys", "sso", "scim", "branding", "audit"]);
/** Of those, the ones with a deployment-wide row to inherit from. */
const DEPLOYMENT_ROW_TABS = new Set<string>(["security", "sign-ins", "notifications", "ai-keys", "audit"]);

/** Identity and branding are always one tenant's: at platform scope they wait for a choice. */
function tenantChosen(scope: "platform" | "tenant", settingsScope: string): boolean {
  return scope === "tenant" || settingsScope !== DEPLOYMENT_SCOPE;
}

type Tab = "applications" | "users" | "security" | "sign-ins" | "audit" | "usage" | "model-links" | "notifications" | "chat-connector" | "job-limits" | "ai-keys" | "sso" | "scim" | "branding" | "plans" | "infra" | "license";
const TAB_LABELS: Record<Tab, string> = { applications: "Applications", users: "Users", security: "Security check", "sign-ins": "Sign-ins", audit: "Audit Log", usage: "Usage", "model-links": "Model links", notifications: "Notification delivery", "chat-connector": "Chat connector", "job-limits": "Job limits", "ai-keys": "AI keys", sso: "Single sign-on", scim: "Provisioning (SCIM)", branding: "Branding", plans: "Editions", infra: "Infrastructure", license: "License" };

/**
 * The administration section of the console — Applications (models,
 * revisions, model export/import), Users, Audit Log — at one of two scopes:
 * "platform" (platform_admin: every tenant, plus Infrastructure) or "tenant"
 * (tenant_admin: their own tenant, as the server scopes it). The tenant
 * flavour sits in the same console as the business-admin groups, because a
 * tenant admin is almost always also the business admin of their tenant and
 * a separate console put model export/import where they never looked
 * (reported live, 2026-09-10).
 */
export function useAdminSection({ enabled, tab, setTab, scope }: SectionInput & { scope: "platform" | "tenant" }): ConsoleSection | null {
  const section: SectionId = scope === "platform" ? "platform-admin" : "tenant-admin";
  const local = (sectionOf(tab) === section ? localTab(tab) : "") as Tab | "";
  const { data: me } = useQuery({ queryKey: ["admin-me"], queryFn: api.getAdminMe, enabled });
  const { data: tenants, isLoading: tenantsLoading, error: tenantsError } = useQuery({ queryKey: ["admin-tenants"], queryFn: api.getAdminTenants, enabled });
  // The Users tab is one list across every database; each row says which it
  // lives in, and UsersScopePicker narrows the list to one.
  const [usersScope, setUsersScope] = useState(ALL_PEOPLE);
  const { data: allUsers, isLoading: usersLoading, error: usersError } = useQuery({
    queryKey: ["admin-users"],
    queryFn: api.getAdminUsers,
    enabled: enabled && local === "users",
  });
  const users = allUsers && peopleIn(allUsers, usersScope);
  const { data: audit, isLoading: auditLoading, error: auditError } = useQuery({ queryKey: ["admin-audit"], queryFn: api.getAdminAudit, enabled: enabled && local === "audit" });
  // Whose settings the per-tenant tabs show at platform scope: a tenant, or
  // the deployment's own row (SettingsScopePicker).
  const [settingsScope, setSettingsScope] = useState(DEPLOYMENT_SCOPE);
  // The tenants a tenant admin administers, each in its own database: more
  // than one, and the settings tabs ask which (O236).
  const administered = scope === "tenant" ? (tenants ?? []).filter((t) => t.dedicated) : [];

  if (!enabled) return null;
  const t = (id: Tab) => tabId(section, id);
  const roles = me?.roles ?? [];
  const isPlatformAdmin = roles.includes("platform_admin");
  const isTenantAdmin = roles.includes("tenant_admin");

  const items = [
    { id: t("applications"), label: TAB_LABELS.applications, icon: <Boxes size={16} /> },
    { id: t("users"), label: TAB_LABELS.users, icon: <Users size={16} /> },
    // What is open, unused or unconfirmed: the tenant's, and at the platform
    // scope the installation's.
    { id: t("security"), label: TAB_LABELS.security, icon: <ShieldCheck size={16} /> },
    // Who signed in, from where, and the failures.
    { id: t("sign-ins"), label: TAB_LABELS["sign-ins"], icon: <LogIn size={16} /> },
    { id: t("audit"), label: TAB_LABELS.audit, icon: <ScrollText size={16} /> },
    // Usage is per tenant: every tenant at the platform scope, one's own otherwise.
    { id: t("usage"), label: TAB_LABELS.usage, icon: <BarChart3 size={16} /> },
    // Links between a tenant's models: the administrator holds both switches.
    { id: t("model-links"), label: TAB_LABELS["model-links"], icon: <Link2 size={16} /> },
    // Outbound delivery is per tenant, so both scopes get it.
    { id: t("notifications"), label: TAB_LABELS.notifications, icon: <Bell size={16} /> },
    // Whether people may change grid data and records from ChatGPT or Claude: one
    // tenant's call, with no deployment row.
    { id: t("chat-connector"), label: TAB_LABELS["chat-connector"], icon: <MessageSquare size={16} /> },
    // How many forecasts (and Advisor jobs) one person and the tenant may have
    // open at once: one tenant's call, within the installation's.
    { id: t("job-limits"), label: TAB_LABELS["job-limits"], icon: <Gauge size={16} /> },
    // So is the AI key. The tab always shows: on a non-enterprise edition it
    // renders the feature gate, which is how an admin learns the option
    // exists at all.
    { id: t("ai-keys"), label: TAB_LABELS["ai-keys"], icon: <Sparkles size={16} /> },
    // Identity is per tenant too: its own sign-in provider and directory.
    { id: t("sso"), label: TAB_LABELS.sso, icon: <Fingerprint size={16} /> },
    { id: t("scim"), label: TAB_LABELS.scim, icon: <UserPlus size={16} /> },
    { id: t("branding"), label: TAB_LABELS.branding, icon: <Palette size={16} /> },
  ];
  if (scope === "platform") {
    // Plans are the platform's catalog: what each tenant may use.
    items.push({ id: t("plans"), label: TAB_LABELS.plans, icon: <Layers size={16} /> });
    items.push({ id: t("infra"), label: TAB_LABELS.infra, icon: <Server size={16} /> });
    // The license is deployment-wide, so only the platform scope shows it.
    items.push({ id: t("license"), label: TAB_LABELS.license, icon: <KeyRound size={16} /> });
  }

  return {
    id: section,
    navGroups: [{ label: scope === "platform" ? "Platform" : "Tenant admin", items }],
    // No identity item: the sidebar heading already names the console and the
    // account button carries the name and address.
    contextItems: [],
    onNotificationNavigate: (resourceType) => {
      if (resourceType !== "security_check") return false;
      setTab(t("security"));
      return true;
    },
    render: (active) => {
      const cur = localTab(active) as Tab;
      const isLoading = cur === "applications" ? tenantsLoading : cur === "users" ? usersLoading : cur === "audit" ? auditLoading : false;
      const error = cur === "applications" ? tenantsError : cur === "users" ? usersError : cur === "audit" ? auditError : null;
      const meta =
        cur === "users" && users ? `${users.length} users` :
        cur === "audit" && audit ? `${audit.length} events` :
        undefined;
      return (
        <PageLayout title={TAB_LABELS[cur]} meta={meta}>
          {isLoading && <LoadingState />}
          {error && <ErrorState message={(error as Error).message} />}
          <Suspense fallback={<LoadingState />}>
          {!isLoading && !error && cur === "applications" && tenants && <ApplicationsView tenants={tenants} isPlatformAdmin={isPlatformAdmin} canTransferModels={isTenantAdmin || isPlatformAdmin} />}
          {scope === "platform" && cur === "users" && (
            <UsersScopePicker tenants={tenants ?? []} value={usersScope} onChange={setUsersScope} />
          )}
          {!isLoading && !error && cur === "users" && users && (
            <UsersPanel
              users={users}
              tenants={tenants ?? []}
              assignableRoles={computeAssignableRoles(roles)}
              canManageResourceAccess={canManageResourceAccess(roles)}
              currentUserId={me?.user_id}
              rolesLoading={!me}
            />
          )}
          {!isLoading && !error && cur === "audit" && audit && <AuditView events={audit} />}
          {scope === "platform" && SCOPED_TABS.has(cur) && (
            <SettingsScopePicker tenants={tenants ?? []} value={settingsScope} onChange={setSettingsScope} deploymentRow={DEPLOYMENT_ROW_TABS.has(cur)}
              words={cur === "security" ? { label: "Checks of", description: "The installation's own checks, or one tenant's as its administrators see them.", deployment: "This installation" }
                : cur === "sign-ins" ? { label: "Sign-ins of", description: "Every account's on this installation, or one tenant's people's.", deployment: "This installation" } : undefined} />
          )}
          {/* A tenant admin of several tenants, each with its own database,
              chooses whose settings and usage these tabs show (O236, O237);
              they used to follow the oldest membership alone. */}
          {scope === "tenant" && (SCOPED_TABS.has(cur) || cur === "usage") && administered.length > 1 && (
            <SettingsScopePicker tenants={administered} value={settingsScope || administered[0].id} onChange={setSettingsScope} deploymentRow={false} />
          )}
          {cur === "security" && <SecurityCheckTab openTab={(id) => setTab(tabId(section, id))} />}
          {cur === "sign-ins" && <SignInsTab />}
          {cur === "notifications" && <NotificationSettingsTab />}
          {cur === "chat-connector" && tenantChosen(scope, settingsScope) && <ChatConnectorSettingsTab />}
          {cur === "ai-keys" && tenantChosen(scope, settingsScope) && <AIPolicyCard />}
          {cur === "job-limits" && tenantChosen(scope, settingsScope) && <ServiceLimitsTab />}
          {cur === "ai-keys" && <AIKeysTab developer={<TenantAIKeysTab />} advisor={tenantChosen(scope, settingsScope) ? <AdvisorKeyTab /> : null} />}
          {cur === "usage" && <UsageTab scope={scope} />}
          {cur === "model-links" && <ModelLinksTab />}
          {cur === "sso" && tenantChosen(scope, settingsScope) && <SsoTab />}
          {cur === "scim" && tenantChosen(scope, settingsScope) && <ScimTab />}
          {cur === "branding" && tenantChosen(scope, settingsScope) && <BrandingTab />}
          {cur === "plans" && scope === "platform" && <PlansTab />}
          {cur === "infra" && scope === "platform" && <InfraNodesTab />}
          {cur === "license" && scope === "platform" && <LicenseTab />}
          </Suspense>
        </PageLayout>
      );
    },
  };
}
