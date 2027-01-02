import { useState, useEffect } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { invalidateModelData } from "../modelDataQueries";
import { useDemo } from "../../api/useDemo";
import { LayoutDashboard, Workflow, Boxes, Sparkles } from "lucide-react";
import { PageLayout, LoadingState, ErrorState } from "../../ui";
import { tabId, localTab, pageTab, tabView, viewTab, type ConsoleSection, type SectionId, type SectionInput } from "../../router/sections";
import { WorkflowViews, type WorkflowView } from "../WorkflowViews";
import { WorkflowInbox } from "./WorkflowInboxTab";
import { WorkflowMyHistory } from "./WorkflowHistoryTab";
import { DashboardsView } from "./DashboardsView";
import { AppsTab } from "./AppsTab";
import { SELECTED_APP_KEY, useSelectModel } from "./modelSelection";
import { api, type AdvisorAskContext, type AppInfo } from "../../api/client";
import { AdvisorChat, type FindingsRequest } from "./AdvisorChat";
import { focusInsightLater } from "./insightFocus";
import { requestDashboard } from "./dashboardRequest";
import { ASK_ADVISOR_EVENT } from "./askAdvisor";
import { useModelLabel } from "./modelLabel";
import { NotifiedRecord } from "./NotifiedRecord";
import { NoRevisionNotice } from "./NoRevisionNotice";

// ── Section ───────────────────────────────────────────────────────────────────

const SECTION: SectionId = "business";

/**
 * The user role's section of the console (key business_user): User ›
 * Dashboards, Workflow (its Inbox and History), Models — whatever other roles
 * the person holds (see router/sections.ts).
 */
export function useBusinessSection({ enabled, setTab, roles }: SectionInput): ConsoleSection | null {
  const [focusInstanceId, setFocusInstanceId] = useState<string | undefined>();
  // A record a notification names, opened over the page showing.
  const [notifiedRecordId, setNotifiedRecordId] = useState<string | null>(null);
  const qc = useQueryClient();
  const { data: ctx, isLoading, error } = useDemo(undefined, { enabled });
  const modelLabel = useModelLabel(ctx, enabled);
  const selectModel = useSelectModel();
  // The AI Advisor's chat is a page of its own where the service is installed
  // (D10); a widget's "Ask the AI Advisor" opens it with the widget's context.
  const services = useQuery({ queryKey: ["services-status"], queryFn: api.servicesStatus, enabled, staleTime: 60_000 });
  const advisorInstalled = !!services.data?.advisor && services.data.advisor.state !== "not_installed";
  const [askAdvisor, setAskAdvisor] = useState<AdvisorAskContext | null>(null);
  // The AI Advisor's notifications (stage 8): a finding opens the dashboard
  // that shows it, with its members chosen, once the gateway has checked
  // again that the person may see it; one it cannot open any more, or a
  // digest, opens the person's findings on the AI Advisor page.
  const [findings, setFindings] = useState<FindingsRequest | null>(null);
  const openFindings = (modelId: string | undefined, request: FindingsRequest) => {
    const app = (qc.getQueryData<AppInfo[]>(["apps"]) ?? []).find((a) => a.models?.some((m) => m.id === modelId));
    if (app && modelId && ctx && modelId !== ctx.model_id) selectModel(app.id, modelId);
    setFindings(request);
    setTab(tabId(SECTION, "advisor"));
  };
  const openFinding = async (id: string) => {
    const link = await api.getAdvisorInsightLink(id).catch(() => null);
    if (!link) return openFindings(undefined, { notice: "This finding could not be opened; try again." });
    if (link.stale) return openFindings(link.model_id || undefined, { notice: link.stale });
    if (!link.dashboard) return openFindings(link.model_id, { notice: "No dashboard open to you shows this finding.", focus: id });
    void api.actOnAdvisorInsight(id, "read").catch(() => undefined);
    focusInsightLater(id);
    requestDashboard({ id: link.dashboard.id, name: link.dashboard.name, modelId: link.model_id, modelName: link.model_name ?? "", filters: link.filters });
    setTab(tabId(SECTION, "dashboards"));
  };
  useEffect(() => {
    if (!enabled) return;
    const onAsk = (e: Event) => {
      setAskAdvisor((e as CustomEvent<AdvisorAskContext>).detail ?? null);
      setTab(tabId(SECTION, "advisor"));
    };
    window.addEventListener(ASK_ADVISOR_EVENT, onAsk);
    return () => window.removeEventListener(ASK_ADVISOR_EVENT, onAsk);
  }, [enabled, setTab]);

  // Sync the user's primary app into localStorage so X-App-Id is always sent.
  // Without this, the first load has no selected_app_id and the backend falls back
  // to the globally "largest" model instead of the user's own app.
  useEffect(() => {
    if (!enabled || !ctx?.app_id) return;
    const stored = localStorage.getItem(SELECTED_APP_KEY);
    if (stored !== ctx.app_id) {
      localStorage.setItem(SELECTED_APP_KEY, ctx.app_id);
      qc.invalidateQueries({ queryKey: ["user-dashboards"] });
      invalidateModelData(qc);
    }
  }, [enabled, ctx?.app_id, qc]);

  if (!enabled) return null;
  const t = (id: string) => tabId(SECTION, id);
  const workflowView = (view: WorkflowView) => viewTab(t("workflow"), view === "inbox" ? "" : view);
  const openInstance = (instanceId: string) => {
    setTab(workflowView("history"));
    setFocusInstanceId(instanceId);
    // Workflow History lists the selected application's runs; a notification
    // may name another application's run: switch there to show it.
    void api.findMyWorkflowRun(instanceId).then((runs) => {
      const appId = runs[0]?.application_id;
      if (appId && appId !== localStorage.getItem(SELECTED_APP_KEY)) selectModel(appId, null);
    }).catch(() => { /* the run stays unfocused: nothing to switch to */ });
  };
  return {
    id: SECTION,
    navGroups: [{
      label: "User",
      items: [
        // "My models" first, "Models" until 2026-12-17 (owner).
        { id: t("models"), label: "My models", aliases: ["Models"], icon: <Boxes size={16} /> },
        { id: t("dashboards"), label: "Dashboards", icon: <LayoutDashboard size={16} /> },
        ...(advisorInstalled ? [{ id: t("advisor"), label: "AI Advisor chat", icon: <Sparkles size={16} /> }] : []),
        {
          id: t("workflow"), label: "Workflow", icon: <Workflow size={16} />,
          // The two pages it replaced: a dashboard's link to one opens its view.
          views: [
            { label: "Workflow Inbox", id: workflowView("inbox") },
            { label: "Workflow History", id: workflowView("history") },
          ],
        },
      ],
    }],
    contextItems: ctx ? [
      ...(modelLabel ? [{ id: "model", label: "Model", value: modelLabel }] : []),
      ...(ctx.no_revision ? [] : [{ id: "revision", label: "Revision", value: ctx.revision, tone: "live" as const }]),
    ] : [],
    onNotificationNavigate: (resourceType, resourceId) => {
      if (resourceType === "advisor_insight" && advisorInstalled) {
        void openFinding(resourceId);
        return true;
      }
      if (resourceType === "advisor_digest" && advisorInstalled) {
        openFindings(resourceId, {});
        return true;
      }
      if (resourceType === "form_record") {
        setNotifiedRecordId(resourceId);
        return true;
      }
      if (resourceType !== "workflow_instance") return false;
      openInstance(resourceId);
      return true;
    },
    render: (active) => {
      const local = localTab(pageTab(active));
      const view: WorkflowView = tabView(active) === "history" ? "history" : "inbox";
      return (
        // A dashboard scrolls sideways by itself; without a scroll box of
        // the page's own its selector bar stays in view as the window scrolls.
        <PageLayout className={local === "dashboards" ? "mvx-page--flow" : undefined}>
          {isLoading && <LoadingState label="Connecting…" />}
          {error && <ErrorState message={`Cannot reach gateway: ${(error as Error).message}`} />}
          {ctx?.no_revision && local !== "models" && <NoRevisionNotice onModels={() => setTab(t("models"))} />}
          {ctx && !ctx.no_revision && local === "dashboards" && (
            <DashboardsView
              ctx={ctx}
              // Same jump the notification centre uses, so a run started from a
              // dashboard button can be followed to its progress.
              onOpenInstance={openInstance}
            />
          )}
          {local === "workflow" && (
            <WorkflowViews
              view={view}
              onView={(v) => setTab(workflowView(v))}
              inbox={<>{ctx && !ctx.no_revision && <WorkflowInbox />}</>}
              history={<WorkflowMyHistory focusInstanceId={focusInstanceId} />}
            />
          )}
          {local === "models" && <AppsTab canDescribe={roles.includes("business_admin")} />}
          {local === "advisor" && ctx && !ctx.no_revision && (
            <AdvisorChat ctx={ctx} ask={askAdvisor} onAskUsed={() => setAskAdvisor(null)}
              findings={findings} onFindingsUsed={() => setFindings(null)} onOpenFinding={(id) => void openFinding(id)} />
          )}
          {notifiedRecordId && ctx && !ctx.no_revision && (
            <NotifiedRecord recordId={notifiedRecordId} revisionId={ctx.revision_id} onClose={() => setNotifiedRecordId(null)} />
          )}
        </PageLayout>
      );
    },
  };
}
