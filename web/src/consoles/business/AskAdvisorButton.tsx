import { useContext } from "react";
import { useQuery } from "@tanstack/react-query";
import { Sparkles } from "lucide-react";
import { api, type DashboardWidget, type DemoContext } from "../../api/client";
import { DashboardContextSyncContext } from "../dashboardContextSync";
import { askAdvisor } from "./askAdvisor";

// The widgets "Ask the AI Advisor" opens the chat from: those that show the
// model's figures.
const ASKABLE = new Set(["grid", "chart", "metric_kpi", "forecast", "optimisation"]);

/** "Ask the AI Advisor" on a widget's top edge, beside full screen: opens the
 * chat page with the widget and the dashboard's current choices (D10). Shown
 * only where the chat can answer the person in this model. */
export function AskAdvisorButton({ widget, ctx }: { widget: DashboardWidget; ctx: DemoContext }) {
  const sync = useContext(DashboardContextSyncContext);
  const services = useQuery({ queryKey: ["services-status"], queryFn: api.servicesStatus, staleTime: 60_000 });
  const installed = services.data?.advisor?.state === "running";
  const chat = useQuery({
    queryKey: ["advisor-chat", ctx.model_id],
    queryFn: () => api.getAdvisorChat(ctx.model_id),
    enabled: installed && ASKABLE.has(widget.widget_type),
    staleTime: 60_000,
  });
  if (!ASKABLE.has(widget.widget_type) || !chat.data?.ready) return null;
  const label = widget.title || widget.widget_type.replace(/_/g, " ");
  return (
    <button type="button" className="mvx-dash-cell__expand mvx-dash-cell__ask" title="Ask the AI Advisor"
      aria-label={`Ask the AI Advisor about ${label}`}
      onClick={() => askAdvisor({
        widget_id: widget.id, widget: label, widget_type: widget.widget_type,
        ...(widget.widget_type === "grid" && widget.ref_id ? { grid_id: widget.ref_id } : {}),
        ...(sync && Object.keys(sync.values).length > 0 ? { filters: { ...sync.values } } : {}),
      })}>
      <Sparkles size={13} />
    </button>
  );
}
