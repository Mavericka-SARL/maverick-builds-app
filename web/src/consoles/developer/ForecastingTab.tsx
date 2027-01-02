import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type ApiError, type ForecastAccuracySums, type ForecastLibraryEntry, type ServiceJob } from "../../api/client";
import { useDemo } from "../../api/useDemo";
import { versionText } from "../dashboard/forecastFormat";
import { RemoteMethodsSection } from "./RemoteMethodsSection";
import { CustomMethodsSection } from "./CustomMethodsSection";
import { Badge, Checkbox, EmptyState, InlineAlert, LoadingState, SearchInput, SectionHeader, Switch, Table, Tabs, Td, Th, Tr, Txt } from "../../ui";

// The developer's Library page (LIB-01, LIB-02, MAN-03, QAL-01; "Forecasting"
// until the owner's review of 2026-12-29), in subtabs as on the Model Map:
// the Forecasting Engine's methods and solvers as they run now, each on or off
// for this model or pinned to its version, with the log of those changes; the
// tenant's remote and custom methods; and the model's recent runs, whoever
// started them, with its saved forecasts against the actuals that came in
// since. People reach forecasting through the Forecast and Optimisation
// widgets the developer places; automation through rules, schedules and
// workflow steps.

type View = "engine" | "remote" | "custom" | "runs";

/** Whether item's text holds every word of query, case aside. */
function matches(query: string, ...texts: (string | undefined)[]) {
  const hay = texts.filter(Boolean).join(" ").toLowerCase();
  return query.toLowerCase().split(/\s+/).filter(Boolean).every(w => hay.includes(w));
}

const CALLERS: Record<string, string> = {
  manual: "A button or Run now", schedule: "A schedule", event: "An event",
  workflow: "A workflow step", api: "The developers' API", developer: "A developer's test", advisor: "The AI Advisor",
};

/** What a job is, in words: its kind as people read it. */
const KINDS: Record<string, string> = { forecast: "Forecast", optimise: "Optimisation", custom_test: "Custom algorithm test", probe: "Engine check" };

function kindText(j: ServiceJob): string {
  return KINDS[j.kind] ?? j.kind;
}

function callerText(j: ServiceJob): string {
  // A widget's run names the widget it came from: a Forecast or an
  // Optimisation widget (an optimisation's runs read "A Forecast widget").
  const base = j.trigger_type === "widget" ? (j.kind === "optimise" ? "An Optimisation widget" : "A Forecast widget")
    : CALLERS[j.trigger_type] ?? j.trigger_type;
  const where = j.follow_up?.rule_name ?? j.follow_up?.step_name;
  return where ? `${base}: ${where}` : base;
}

const pct = (v: number | null | undefined) => (v === null || v === undefined ? "—" : `${(v * 100).toFixed(1)}%`);

function AccuracyCells({ a }: { a?: ForecastAccuracySums }) {
  if (!a) return <><Td>—</Td><Td>—</Td><Td>—</Td></>;
  const cover = Object.entries(a.coverage ?? {}).map(([lv, v]) => `${lv}%: ${pct(v)}`).join(", ");
  return <><Td>{pct(a.wape)}</Td><Td>{pct(a.bias)}</Td><Td style={{ fontSize: 12 }}>{a.values}<Txt>{cover ? ` · inside ${cover}` : ""}</Txt></Td></>;
}

const METHOD_NAMES: Record<string, string> = { selected: "As selected per series", reconciled: "Reconciled" };

function errorText(e: unknown): string {
  const msg = (e as ApiError)?.body?.error;
  return typeof msg === "string" ? msg : String((e as Error)?.message ?? e);
}

/** A run's time as the reader's locale writes it ("—" when it has none yet). */
function when(t?: string) {
  return t ? new Date(t).toLocaleString() : "—";
}

export function ForecastingTab({ revisionId }: { revisionId?: string }) {
  const demo = useDemo(revisionId, { staleTime: 60_000 });
  const ctx = demo.data;
  const modelId = ctx?.model_id ?? "";
  const [view, setView] = useState<View>("engine");
  const [methodQuery, setMethodQuery] = useState("");
  const [runQuery, setRunQuery] = useState("");
  const qc = useQueryClient();
  const [failure, setFailure] = useState("");
  const libQ = useQuery({ queryKey: ["forecast-library", modelId], queryFn: () => api.forecastLibrary(modelId), enabled: !!modelId, refetchInterval: 30_000 });
  const jobsQ = useQuery({ queryKey: ["forecast-jobs", modelId], queryFn: () => api.forecastJobs(modelId), enabled: !!modelId, refetchInterval: 10_000 });
  const accQ = useQuery({ queryKey: ["forecast-accuracy", modelId], queryFn: () => api.forecastAccuracy(modelId), enabled: !!modelId, staleTime: 60_000 });
  const [busy, setBusy] = useState("");
  const setMethod = useMutation({
    mutationFn: (v: { id: string; enabled: boolean; pinned_version?: string }) => {
      setBusy(v.id);
      return api.setForecastMethod(modelId, v.id, { enabled: v.enabled, pinned_version: v.pinned_version });
    },
    onSettled: () => { setBusy(""); void qc.invalidateQueries({ queryKey: ["forecast-library", modelId] }); },
    onError: e => setFailure(errorText(e)),
    onSuccess: () => setFailure(""),
  });

  if (!modelId) return demo.isPending ? <LoadingState /> : <EmptyState label="No model is open. Choose one under Models." />;
  if (libQ.isLoading) return <LoadingState />;
  if (libQ.error) return <InlineAlert tone="danger">{errorText(libQ.error)}</InlineAlert>;
  const lib = libQ.data;
  if (!lib) return null;
  const st = lib.service_status;

  const kindOf = (m: ForecastLibraryEntry, group: string) => (group === "method" ? m.category.replace("_", " ") : group);
  const rows = (entries: ForecastLibraryEntry[], group: string) => entries
    .filter(m => matches(methodQuery, m.name, m.id, kindOf(m, group), m.description, m.licence, m.provider))
    .map(m => {
      const pinned = !!m.setting.pinned_version;
      const c = m.capabilities;
      const runsOn = m.requires_engine === "pretrained" ? "the pretrained engine"
        : m.data_leaves ? `${m.provider}, outside this server${m.retention ? ` (${m.retention})` : ""}${m.reproducible === false ? "; not reproducible" : ""}`
        : m.requires_engine === "sandbox" ? "the sandbox (the tenant's own code)" : "the engine";
      return (
        <Tr key={m.id}>
          {/* Widths that fit a laptop with the sidebar open and use the room
              when it is collapsed (owner, 2026-12-30): long version names and
              licences wrap anywhere; no column holds the others to a minimum. */}
          <Td style={{ fontWeight: 600, whiteSpace: "normal", minWidth: 130 }}>{m.name}</Td>
          <Td style={{ whiteSpace: "nowrap" }}>{kindOf(m, group)}</Td>
          <Td style={{ fontSize: 12, whiteSpace: "normal", minWidth: 180, width: "30%" }}>{m.description}</Td>
          <Td style={{ fontSize: 12, whiteSpace: "normal", overflowWrap: "anywhere", minWidth: 110 }}>{versionText(m.version)}</Td>
          <Td style={{ fontSize: 12, whiteSpace: "normal", overflowWrap: "break-word", minWidth: 90 }}>{m.licence}</Td>
          <Td style={{ fontSize: 12, whiteSpace: "normal", minWidth: 120 }}>
            {m.abilities ?? (c ? [
              c.intervals && c.intervals !== "none" ? `intervals${c.interval_levels?.length ? ` (${c.interval_levels.join("%, ")}%)` : ""}` : "no intervals",
              c.covariates ? "uses features" : "",
              c.min_history ? `needs ${c.min_history}` : "",
            ].filter(Boolean).join("; ") : "")}
          </Td>
          <Td style={{ fontSize: 12, whiteSpace: "normal", minWidth: 110 }}>{runsOn}<Txt>{m.resources?.cost ? `; ${m.resources.cost}` : ""}</Txt></Td>
          <Td>
            <Switch aria-label={`${m.name} on`} checked={m.setting.enabled} disabled={busy === m.id}
              onChange={on => setMethod.mutate({ id: m.id, enabled: on, pinned_version: m.setting.pinned_version })} />
          </Td>
          <Td style={{ whiteSpace: "normal", overflowWrap: "anywhere", minWidth: 120 }}>
            <Checkbox label={pinned ? versionText(m.setting.pinned_version ?? "") : "Pin this version"} checked={pinned} disabled={busy === m.id}
              onChange={e => setMethod.mutate({ id: m.id, enabled: m.setting.enabled, pinned_version: e.target.checked ? m.version : "" })} />
            {!m.usable && m.setting.enabled && <div style={{ fontSize: 12, color: "var(--color-danger)" }}>The engine offers another version: refused until it offers this one.</div>}
          </Td>
        </Tr>
      );
    });

  const jobs = (jobsQ.data?.jobs ?? []).filter(j => matches(runQuery, j.kind, kindText(j), j.status, j.revision_name, callerText(j), j.error,
    j.follow_up_note, j.id, (j.requires ?? []).join(" ")));
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 16 }}>
      <Tabs<View>
        tabs={[{ id: "engine", label: "Algorithms" }, { id: "remote", label: "Remote algorithms" },
          { id: "custom", label: "Custom algorithms" }, { id: "runs", label: "Recent runs" }]}
        active={view}
        onChange={setView}
      />
      {failure && <InlineAlert tone="danger">{failure}</InlineAlert>}
      {view === "engine" && <>
      <div style={{ display: "flex", gap: 8, alignItems: "center", flexWrap: "wrap" }}>
        <Badge color={st.state === "running" ? "success" : st.state === "stopped" ? "warning" : "neutral"}>{st.state.replace("_", " ")}</Badge>
        <span style={{ color: "var(--color-text-muted)" }}>
          {st.state === "running" ? `${st.workers ?? 1} worker${(st.workers ?? 1) === 1 ? "" : "s"}${lib.engine?.version ? `, engine ${lib.engine.version}` : ""}${(lib.engine_versions ?? 1) > 1 ? ` (${lib.engine_versions} engines running)` : ""}` : st.message}
        </span>
      </div>
      <p className="mvx-admin-muted" style={{ margin: 0, fontSize: 13 }}>
        What this server's engines offer. <b>On</b> and <b>Pinned version</b> are this model's own: an algorithm off is offered by no
        widget here; a pinned one runs only at that exact version. Remote and custom algorithms are registered once for the tenant.
      </p>
      <SearchInput placeholder="Search algorithms: name, kind, description, licence…" value={methodQuery}
        onChange={e => setMethodQuery(e.target.value)} width={420} aria-label="Search algorithms" />
      {lib.methods.length === 0 ? (
        <EmptyState label={st.state === "running" ? "The engine has not reported its library yet." : "Forecasting is not running on this server, so what it offers cannot be shown."} />
      ) : (
        <Table>
          <thead><Tr><Th>Name</Th><Th>Kind</Th><Th>Description</Th><Th>Version</Th><Th>Licence</Th><Th>What it can do</Th><Th>Runs on</Th><Th>On</Th><Th>Pinned version</Th></Tr></thead>
          <tbody>
            {rows(lib.methods, "method")}
            {rows(lib.reconciliation, "reconciliation")}
            {rows(lib.optimisation ?? [], "optimisation")}
          </tbody>
        </Table>
      )}
      <SectionHeader title="Changes to these settings" />
      <p style={{ margin: 0, maxWidth: 820, color: "var(--color-text-muted)" }}>
        The settings belong to the model, whichever revision is live; every change is logged with the revision live then.
      </p>
      {(lib.changes ?? []).length === 0 ? <EmptyState label="No setting has been changed in this model." /> : (
        <Table>
          <thead><Tr><Th>When</Th><Th>Who</Th><Th>Revision live</Th><Th>Change</Th></Tr></thead>
          <tbody>
            {(lib.changes ?? []).map((c, i) => {
              const was = c.change.enabled_before === "true", now = c.change.enabled === "true";
              const parts = [
                was !== now ? (now ? "turned on" : "turned off") : "",
                (c.change.pinned_before ?? "") !== (c.change.pinned ?? "") ? (c.change.pinned ? `pinned to ${versionText(c.change.pinned)}` : "unpinned") : "",
              ].filter(Boolean);
              const method = [...lib.methods, ...lib.reconciliation, ...(lib.optimisation ?? [])].find(m => m.id === c.change.method)?.name ?? c.change.method;
              return (
                <Tr key={i}>
                  <Td>{new Date(c.at).toLocaleString()}</Td>
                  <Td>{c.by}</Td>
                  <Td>{c.revision_name || "—"}</Td>
                  <Td style={{ whiteSpace: "normal" }}>{method} {parts.join(", ")}</Td>
                </Tr>
              );
            })}
          </tbody>
        </Table>
      )}
      </>}
      {view === "remote" && <RemoteMethodsSection modelId={modelId} />}
      {view === "custom" && <CustomMethodsSection modelId={modelId} />}
      {view === "runs" && <>
      <SearchInput placeholder="Search runs: who started them, kind, status, revision, note…" value={runQuery}
        onChange={e => setRunQuery(e.target.value)} width={420} aria-label="Search runs" />
      {jobs.length === 0 ? <EmptyState label={runQuery ? "No run matches." : "Nothing has run in this model yet."} /> : (
        <Table>
          <thead><Tr><Th>Queued</Th><Th>Started</Th><Th>Data as of</Th><Th>Finished</Th><Th>Revision</Th><Th>From</Th><Th>Kind</Th><Th>Status</Th><Th>Attempts</Th><Th>Note</Th></Tr></thead>
          <tbody>
            {jobs.map(j => (
              <Tr key={j.id}>
                <Td>{when(j.created_at)}</Td>
                <Td>{when(j.started_at)}</Td>
                <Td>{when(j.data_read_at)}</Td>
                <Td>{when(j.finished_at)}</Td>
                <Td style={{ whiteSpace: "normal" }}>{j.revision_name || "—"}</Td>
                <Td style={{ whiteSpace: "normal" }}>{callerText(j)}</Td>
                <Td>{kindText(j)}</Td>
                <Td><Badge color={j.status === "succeeded" ? "success" : j.status === "failed" ? "danger" : "info"}>{j.status}</Badge></Td>
                <Td>{j.attempt_count}</Td>
                <Td style={{ whiteSpace: "normal", fontSize: 12 }}>{[j.error, j.follow_up_note].filter(Boolean).join(" ")}</Td>
              </Tr>
            ))}
          </tbody>
        </Table>
      )}
      <SectionHeader title="Saved forecasts against actuals" />
      <p style={{ margin: 0, maxWidth: 820, color: "var(--color-text-muted)" }}>
        Once periods a saved forecast covered have actual values, each run is compared with them as the person it ran for.
        WAPE is the absolute errors over the actual total; bias, the errors over the same total (above zero: forecasts too high).
        Comparisons are not proof that one algorithm will keep doing better.
      </p>
      {accQ.isLoading ? <LoadingState /> : accQ.error ? <InlineAlert tone="danger">{errorText(accQ.error)}</InlineAlert> :
        (accQ.data?.runs ?? []).length === 0 ? <EmptyState label="No forecast has been saved in this model yet." /> : (
          <>
            <Table>
              <thead><Tr><Th>Algorithm</Th><Th>WAPE</Th><Th>Bias</Th><Th>Values compared</Th></Tr></thead>
              <tbody>
                {(accQ.data?.methods ?? []).map(m => (
                  <Tr key={m.method}>
                    <Td>{METHOD_NAMES[m.method] ?? [...lib.methods].find(x => x.id === m.method)?.name ?? m.method}</Td>
                    <AccuracyCells a={m.accuracy} />
                  </Tr>
                ))}
              </tbody>
            </Table>
            <Table>
              <thead><Tr><Th>Saved forecast</Th><Th>From</Th><Th>Periods with actuals</Th><Th>WAPE</Th><Th>Bias</Th><Th>Values compared</Th></Tr></thead>
              <tbody>
                {(accQ.data?.runs ?? []).map(r => (
                  <Tr key={r.job_id}>
                    <Td style={{ whiteSpace: "normal" }}>{new Date(r.created_at).toLocaleString()} → {(r.applications ?? []).map(a => a.destination).join(", ")}</Td>
                    <Td>{CALLERS[r.trigger_type] ?? r.trigger_type}</Td>
                    <Td style={{ whiteSpace: "normal" }}>{r.error ?? (r.measurement?.periods.length ? `${r.measurement.periods.join(", ")} of ${r.measurement.of}` : r.measurement?.note ?? "")}</Td>
                    {r.error ? <><Td>—</Td><Td>—</Td><Td>—</Td></> : <AccuracyCells a={r.measurement?.methods.selected} />}
                  </Tr>
                ))}
              </tbody>
            </Table>
          </>
        )}
      </>}
    </div>
  );
}
