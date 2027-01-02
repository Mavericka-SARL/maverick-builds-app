import { useState, Suspense } from "react";
import { Workflow, Shield, KeyRound, Boxes, SlidersHorizontal } from "lucide-react";
import { useDemo } from "../../api/useDemo";
import { AppsTab } from "../business/AppsTab";
import { NoRevisionNotice } from "../business/NoRevisionNotice";
import { useModelLabel } from "../business/modelLabel";
import { PageLayout, LoadingState } from "../../ui";
import { tabId, localTab, pageTab, tabView, viewTab, type ConsoleSection, type SectionId, type SectionInput } from "../../router/sections";
import { WorkflowViews, type WorkflowView } from "../WorkflowViews";
import { ManageValues, type ValuesView } from "./ManageValues";
import { WorkflowInbox, WorkflowHistory, RolesTab, AccessRulesTab } from "./screens";

type Tab = "workflow" | "roles" | "access" | "values" | "models";

const TAB_LABELS: Record<Tab, string> = {
  workflow: "Workflow",
  roles: "Roles",
  access: "Access Rules",
  values: "Manage values",
  models: "My models",
};

const SECTION: SectionId = "business-admin";

/**
 * The business_admin section of the console: Business Admin › Workflow (the
 * Inbox of approvals it decides, and the History of every run it
 * administers), Roles, Access Rules, Manage values (Copy values and Freeze
 * values), Models — the Inbox and
 * Models only for someone without the user role, whose User group already
 * has them. Dashboards come from the user role alone. A tenant
 * admin's own group (Applications with model export/import, Users, Audit
 * Log) comes from the platform-admin module and appears right after these.
 */
export function useBusinessAdminSection({ enabled, setTab, roles }: SectionInput): ConsoleSection | null {
  const [focusInstanceId, setFocusInstanceId] = useState<string | undefined>();
  const { data: ctx } = useDemo(undefined, { enabled });
  const modelLabel = useModelLabel(ctx, enabled);

  if (!enabled) return null;
  const t = (id: Tab) => tabId(SECTION, id);
  // Dashboards come from the user role only. The inbox (the approvals a
  // business admin decides) and the model list are here for someone without
  // it; with it, the User group already has both.
  const isUser = roles.includes("business_user");
  const workflowView = (view: WorkflowView) => viewTab(t("workflow"), view === "inbox" || isUser ? "" : view);
  const valuesView = (view: ValuesView) => viewTab(t("values"), view === "copy" ? "" : view);
  return {
    id: SECTION,
    navGroups: [
      {
        label: "Business Admin",
        items: [
          {
            id: t("workflow"), label: "Workflow", icon: <Workflow size={16} />,
            // The two pages it replaced: a dashboard's link to one opens its
            // view (the Inbox is User › Workflow's for someone with that role).
            views: [
              ...(isUser ? [] : [{ label: "Workflow Inbox", id: workflowView("inbox") }]),
              { label: "Workflow History", id: workflowView("history") },
            ],
          },
          { id: t("roles"), label: "Roles", icon: <Shield size={16} /> },
          { id: t("access"), label: "Access Rules", icon: <KeyRound size={16} /> },
          {
            id: t("values"), label: "Manage values", icon: <SlidersHorizontal size={16} />,
            // The two pages it replaced: a dashboard's link to one opens its view.
            views: [
              { label: "Copy values", id: valuesView("copy") },
              { label: "Freeze values", id: valuesView("freeze") },
            ],
          },
          ...(isUser ? [] : [{ id: t("models"), label: TAB_LABELS.models, aliases: ["Models"], icon: <Boxes size={16} /> }]),
        ],
      },
    ],
    contextItems: ctx ? [
      ...(modelLabel ? [{ id: "model", label: "Model", value: modelLabel }] : []),
      ...(ctx.no_revision ? [] : [{ id: "revision", label: "Revision", value: ctx.revision, tone: "live" as const }]),
    ] : [],
    onNotificationNavigate: (resourceType, resourceId) => {
      if (resourceType !== "workflow_instance") return false;
      setTab(workflowView("history"));
      setFocusInstanceId(resourceId);
      return true;
    },
    render: (active) => {
      const cur = localTab(pageTab(active)) as Tab;
      const view: WorkflowView = isUser || tabView(active) === "history" ? "history" : "inbox";
      return (
        <PageLayout title={TAB_LABELS[cur]}>
          <Suspense fallback={<LoadingState />}>
          {ctx?.no_revision && cur !== "models" && cur !== "workflow" && <NoRevisionNotice onModels={() => setTab(t("models"))} />}
          {cur === "workflow" && (
            <WorkflowViews
              view={view}
              onView={(v) => setTab(workflowView(v))}
              inbox={isUser ? undefined : <WorkflowInbox />}
              history={<WorkflowHistory focusInstanceId={focusInstanceId} />}
            />
          )}
          {cur === "roles" && !ctx?.no_revision && <RolesTab builds={roles.includes("developer")} />}
          {cur === "access" && !ctx?.no_revision && <AccessRulesTab />}
          {cur === "values" && !ctx?.no_revision && (
            <ManageValues view={tabView(active) === "freeze" ? "freeze" : "copy"} onView={(v) => setTab(valuesView(v))} />
          )}
          {cur === "models" && <AppsTab canDescribe />}
          </Suspense>
        </PageLayout>
      );
    },
  };
}
