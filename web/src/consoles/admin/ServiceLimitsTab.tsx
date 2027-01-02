import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type ServiceJobLimits } from "../../api/client";
import { Button, Card, Field, InlineAlert, LoadingState, TextInput } from "../../ui";

type Limits = ServiceJobLimits["services"][number];

/**
 * Admin › Job limits: how many forecasts (and, later, Advisor jobs) one
 * person and the whole tenant may have waiting or running at once. Each one
 * holds a share of the engine while it runs, so a limit keeps one person, or
 * one rule that misfires, from making everyone else wait. Empty is the
 * installation's; the tenant's limit can go up to the installation's, one
 * person's up to the tenant's.
 */
export function ServiceLimitsTab() {
  const { data, isLoading, error } = useQuery({ queryKey: ["service-limits"], queryFn: api.getServiceJobLimits });
  if (isLoading) return <LoadingState label="Loading job limits…" />;
  if (error) return <InlineAlert tone="danger">{(error as Error).message}</InlineAlert>;
  if (!data) return null;
  const installed = data.services.filter((s) => s.installed);
  return (
    <div className="mvx-admin-stack" data-testid="service-limits">
      {installed.length === 0 && (
        <InlineAlert tone="info">Neither forecasting nor the AI Advisor is installed on this server, so there is nothing to limit.</InlineAlert>
      )}
      {installed.map((s) => (
        <ServiceLimitsCard key={s.service} limits={s} installation={data.installation} />
      ))}
    </div>
  );
}

function ServiceLimitsCard({ limits, installation }: { limits: Limits; installation: ServiceJobLimits["installation"] }) {
  const qc = useQueryClient();
  const [perUser, setPerUser] = useState(limits.own.max_open_per_user?.toString() ?? "");
  const [perTenant, setPerTenant] = useState(limits.own.max_open_per_tenant?.toString() ?? "");
  const save = useMutation({
    mutationFn: (body: { max_open_per_user: number | null; max_open_per_tenant: number | null }) =>
      api.updateServiceJobLimits({ service: limits.service, ...body }),
    onSuccess: (next) => {
      qc.setQueryData(["service-limits"], next);
      const mine = next.services.find((x) => x.service === limits.service);
      setPerUser(mine?.own.max_open_per_user?.toString() ?? "");
      setPerTenant(mine?.own.max_open_per_tenant?.toString() ?? "");
    },
  });
  const num = (v: string) => (v.trim() === "" ? null : Number(v));
  const what = limits.service === "forecasting" ? "forecasts and optimisations" : "AI Advisor jobs";
  return (
    <Card>
      <div style={{ fontWeight: 700, marginBottom: 4 }}>{limits.service === "forecasting" ? "Forecasts and optimisations" : limits.name}</div>
      <p className="mvx-admin-muted" style={{ marginTop: 0 }}>
        How many {what} may be waiting or running at once; one more is refused, not queued. Schedules, rules and workflows count
        toward the tenant's limit only. Empty: this server's {installation.max_open_per_user} per person and {installation.max_open_per_tenant} for the tenant.
      </p>
      <div style={{ display: "flex", gap: 16, flexWrap: "wrap", alignItems: "flex-end" }}>
        <Field label="One person at most" description={`Now ${limits.max_open_per_user}. From 1 to the tenant's limit.`}>
          <TextInput type="number" min={1} value={perUser} placeholder={String(installation.max_open_per_user)}
            onChange={(e) => setPerUser(e.target.value)} style={{ width: 140 }} />
        </Field>
        <Field label="The whole tenant at most" description={`Now ${limits.max_open_per_tenant}. From 1 to ${installation.max_open_per_tenant}.`}>
          <TextInput type="number" min={1} max={installation.max_open_per_tenant} value={perTenant}
            placeholder={String(installation.max_open_per_tenant)} onChange={(e) => setPerTenant(e.target.value)} style={{ width: 140 }} />
        </Field>
        <Button disabled={save.isPending} onClick={() => save.mutate({ max_open_per_user: num(perUser), max_open_per_tenant: num(perTenant) })}>
          Save
        </Button>
        <Button variant="ghost" disabled={save.isPending || (limits.own.max_open_per_user == null && limits.own.max_open_per_tenant == null)}
          onClick={() => save.mutate({ max_open_per_user: null, max_open_per_tenant: null })}>
          Use this server's
        </Button>
      </div>
      <p className="mvx-admin-muted" style={{ marginBottom: 0 }}>Waiting or running now: {limits.open_now}.</p>
      {save.error && <InlineAlert tone="danger">{(save.error as Error).message}</InlineAlert>}
      {save.isSuccess && !save.isPending && <InlineAlert tone="success">Saved.</InlineAlert>}
    </Card>
  );
}
