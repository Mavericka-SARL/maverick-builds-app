import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../../api/client";
import { InlineAlert, LoadingState } from "../../ui";
import { AdvisorKeyForm } from "../AdvisorKeyForm";

/**
 * Admin › AI keys › AI Advisor (stage 6, D2): the tenant's key for the AI Advisor,
 * in every edition. It fills in for applications without their own key, or,
 * enforced, replaces theirs; and the tenant's call limits, the lower of
 * which and an application's count.
 */
export function AdvisorKeyTab() {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["tenant-advisor-key"], queryFn: api.getTenantAdvisorKey });
  const [notice, setNotice] = useState("");
  const set = (d: unknown) => qc.setQueryData(["tenant-advisor-key"], d);
  if (q.isLoading) return <LoadingState />;
  if (q.error) return <InlineAlert tone="danger">{q.error instanceof Error ? q.error.message : String(q.error)}</InlineAlert>;
  return (
    <div className="mvx-admin-stack">
      <span className="mvx-admin-muted" style={{ fontSize: 13 }}>For applications without their own key; enforced, for every application.</span>
      <AdvisorKeyForm key={JSON.stringify(q.data)} notice={notice} onNotice={setNotice} settings={q.data!} tenant
        onSave={b => api.setTenantAdvisorKey(b).then(set)} onRemove={() => api.removeTenantAdvisorKey().then(set)} />
    </div>
  );
}
