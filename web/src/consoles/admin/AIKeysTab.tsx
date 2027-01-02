import { useState, type ReactNode } from "react";
import { Tabs } from "../../ui";

type Service = "developer" | "advisor";

/**
 * Admin › AI keys: the tenant's AI keys, one per AI service (owner,
 * 2026-12-30: one tab for every key). The AI Developer's key is Enterprise
 * (its section shows the edition gate on other editions); the AI Advisor's
 * is set per tenant in every edition (D2). More services, more sections.
 */
export function AIKeysTab({ developer, advisor }: { developer: ReactNode; advisor: ReactNode | null }) {
  const [service, setService] = useState<Service>("developer");
  return (
    <div className="mvx-admin-stack">
      <Tabs<Service> tabs={[{ id: "developer", label: "AI Developer" }, { id: "advisor", label: "AI Advisor" }]} active={service} onChange={setService} />
      {service === "developer" ? developer : advisor ?? (
        <span className="mvx-admin-muted" style={{ fontSize: 13 }}>The AI Advisor's key is set per tenant: choose one above.</span>
      )}
    </div>
  );
}
