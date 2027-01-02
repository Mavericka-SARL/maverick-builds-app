import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type ApiError, type CustomMethod, type CustomMethodFields } from "../../api/client";
import { Badge, Button, Checkbox, Dialog, EmptyState, Field, InlineAlert, Select, Table, Td, TextInput, Th, Tr, Txt } from "../../ui";

// Custom methods (stage 5d of docs/ADVISOR_FORECASTING_PLAN.md): the tenant's
// own forecasting code, run in the sandbox container (no network, no files,
// its own time and memory), only on a self-hosted server whose operator
// allowed it; never on the Playground. A version runs once its test in the
// sandbox passed, and only in a model where a developer turned it on.

const EXAMPLE = `import numpy as np

def forecast(series, horizon, season_length, levels):
    """series: a list of histories (oldest first); answer one dict per series."""
    out = []
    for y in series:
        y = np.array(y, dtype=float)
        last = y[-season_length:] if len(y) >= season_length else y
        mean = [float(last[k % len(last)]) for k in range(horizon)]
        out.append({"mean": mean})
    return out
`;

const EMPTY: CustomMethodFields = { name: "", description: "", code: EXAMPLE, timeout_seconds: 30, memory_mb: 512, max_horizon: 24,
  min_history: 12, levels: [], backtest: true };

export function CustomMethodsSection({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const listQ = useQuery({
    queryKey: ["custom-methods", modelId], queryFn: () => api.listCustomMethods(modelId), enabled: !!modelId,
    refetchInterval: q => ((q.state.data?.custom_methods ?? []).some(m => m.test_job_id) ? 1500 : false),
  });
  const [editing, setEditing] = useState<CustomMethod | "new" | null>(null);
  const [error, setError] = useState("");
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["custom-methods", modelId] });
    void qc.invalidateQueries({ queryKey: ["forecast-library", modelId] });
  };
  const act = useMutation({
    mutationFn: (v: { id: string; action: "test" | "retire" | "restore" }) => api.customMethodAction(modelId, v.id, v.action),
    onSuccess: () => { setError(""); refresh(); },
    onError: (e: ApiError) => setError(e.message),
  });
  const data = listQ.data;
  if (!data) return null;
  if (!data.allowed) {
    return (
      <>
          <InlineAlert tone="info">Your own forecasting code cannot run here: {data.reason}.</InlineAlert>
      </>
    );
  }
  const list = data.custom_methods;
  return (
    <>
      <p className="mvx-admin-muted" style={{ margin: 0, fontSize: 13 }}>
        Your own Python function, forecast(series, horizon, season_length, levels), registered once for the tenant. It runs
        <Txt>{data.sandbox_allowed ? " in a sealed sandbox here (no network, no files)" : ""}</Txt><Txt>{data.sandbox_allowed && data.provider_allowed ? " or" : ""}</Txt>
        <Txt>{data.provider_allowed ? " in the AI provider's sandbox" : ""}</Txt> <Txt>after its version passed a test, in a model where a developer turned it on under Algorithms.</Txt>
      </p>
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
      <div><Button onClick={() => setEditing("new")}>Add a custom algorithm</Button></div>
      {list.length === 0 ? <EmptyState label="No custom algorithm in this tenant." /> : (
        <Table>
          <thead><Tr><Th>Algorithm</Th><Th>Version</Th><Th>Tested</Th><Th /></Tr></thead>
          <tbody>
            {list.map(m => {
              const ok = m.tested_version === m.version;
              return (
                <Tr key={m.id}>
                  <Td style={{ whiteSpace: "normal" }}>
                    <div style={{ fontWeight: 600 }}>{m.name} {m.status === "retired" && <Badge color="neutral">retired</Badge>}</div>
                    <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{m.method_id}<Txt>{m.description ? ` · ${m.description}` : ""}</Txt></div>
                    {m.runs_in === "provider" && (
                      <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>Runs in the AI provider's sandbox: data leaves this server; not reproducible</div>
                    )}
                  </Td>
                  <Td>{m.version}</Td>
                  <Td style={{ whiteSpace: "normal" }}>
                    {m.test_job_id ? <Badge color="info">testing in the sandbox…</Badge>
                      : <Badge color={ok ? "success" : m.test_result?.passed === false ? "danger" : "warning"}>
                        {ok ? "passed" : m.test_result?.passed === false ? "failed" : m.tested_at ? "changed since its test" : "not tested"}
                      </Badge>}
                    {!m.test_job_id && m.test_result?.error && <div style={{ fontSize: 12, color: "var(--color-danger)" }}>{m.test_result.error}</div>}
                  </Td>
                  <Td style={{ whiteSpace: "nowrap" }}>
                    <Button size="sm" variant="ghost" disabled={act.isPending || !!m.test_job_id} onClick={() => act.mutate({ id: m.id, action: "test" })}>Test</Button>
                    <Button size="sm" variant="ghost" onClick={() => setEditing(m)}>Edit</Button>
                    <Button size="sm" variant="ghost" disabled={act.isPending}
                      onClick={() => act.mutate({ id: m.id, action: m.status === "retired" ? "restore" : "retire" })}>
                      {m.status === "retired" ? "Restore" : "Retire"}
                    </Button>
                  </Td>
                </Tr>
              );
            })}
          </tbody>
        </Table>
      )}
      {editing && (
        <CustomMethodEditor modelId={modelId} value={editing === "new" ? null : editing} onClose={() => setEditing(null)}
          sandboxAllowed={data.sandbox_allowed} providerAllowed={data.provider_allowed}
          onSaved={() => { setEditing(null); refresh(); }} />
      )}
    </>
  );
}

function CustomMethodEditor({ modelId, value, onClose, onSaved, sandboxAllowed, providerAllowed }: {
  modelId: string; value: CustomMethod | null; onClose: () => void; onSaved: () => void; sandboxAllowed?: boolean; providerAllowed?: boolean;
}) {
  const [f, setF] = useState<CustomMethodFields>(value ? { ...EMPTY, ...value } : { ...EMPTY, runs_in: sandboxAllowed === false && providerAllowed ? "provider" : "sandbox" });
  const [error, setError] = useState("");
  const save = useMutation({
    mutationFn: () => (value ? api.updateCustomMethod(modelId, value.id, f) : api.registerCustomMethod(modelId, f)),
    onSuccess: onSaved,
    onError: (e: ApiError) => setError(e.message),
  });
  const set = (patch: Partial<CustomMethodFields>) => setF({ ...f, ...patch });
  const n = (v: string) => Number(v) || 0;
  return (
    <Dialog open onClose={onClose} title={value ? `Edit ${value.name}` : "Add a custom algorithm"} width={820}>
      <div style={{ display: "flex", flexDirection: "column", gap: 10, maxHeight: "75vh", overflowY: "auto" }}>
        <Field label="Name"><TextInput value={f.name} onChange={e => set({ name: e.target.value })} /></Field>
        {value ? (
          <Field label="Runs in"><span>{value.runs_in === "provider" ? "The AI provider's sandbox" : "This server's sandbox"}</span></Field>
        ) : (sandboxAllowed && providerAllowed) ? (
          <Field label="Runs in" description="Chosen once. In the AI provider's sandbox, the series' history goes to OpenAI with the AI Advisor's key, and the result is not reproducible.">
            <Select aria-label="Runs in" value={f.runs_in ?? "sandbox"} onChange={e => set({ runs_in: e.target.value as "sandbox" | "provider" })}>
              <option value="sandbox">This server's sandbox</option>
              <option value="provider">The AI provider's sandbox (data leaves this server)</option>
            </Select>
          </Field>
        ) : providerAllowed ? (
          <Field label="Runs in"><span>The AI provider's sandbox: the series' history goes to OpenAI with the AI Advisor's key; the result is not reproducible.</span></Field>
        ) : null}
        <Field label="What it does"><TextInput value={f.description} onChange={e => set({ description: e.target.value })} /></Field>
        <Field label="Code" description="Changing it makes a new version, to test again in the sandbox.">
          <textarea aria-label="Code" value={f.code} onChange={e => set({ code: e.target.value })} spellCheck={false} rows={18}
            style={{ width: "100%", fontFamily: "var(--font-mono, monospace)", fontSize: 13, padding: 8, borderRadius: 6,
              border: "1px solid var(--color-border)", background: "var(--color-surface)", color: "var(--color-text)" }} />
        </Field>
        <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(150px, 1fr))", gap: 8 }}>
          <Field label="Seconds a call"><TextInput type="number" value={String(f.timeout_seconds)} onChange={e => set({ timeout_seconds: n(e.target.value) })} /></Field>
          <Field label="Memory (MB)" description="What the code may use, on top of the libraries' own."><TextInput type="number" value={String(f.memory_mb)} onChange={e => set({ memory_mb: n(e.target.value) })} /></Field>
          <Field label="Periods ahead, at most"><TextInput type="number" value={String(f.max_horizon)} onChange={e => set({ max_horizon: n(e.target.value) })} /></Field>
          <Field label="History, at least"><TextInput type="number" value={String(f.min_history)} onChange={e => set({ min_history: n(e.target.value) })} /></Field>
          <Field label="Interval levels" description="Comma-separated; empty: none.">
            <TextInput value={f.levels.join(", ")} onChange={e => set({ levels: e.target.value.split(",").map(x => Number(x.trim())).filter(x => x > 0 && x < 100) })} />
          </Field>
        </div>
        <Checkbox label="Backtest its forecasts too (its past forecasts are compared with the others')" checked={f.backtest} onChange={e => set({ backtest: e.target.checked })} />
        {error && <InlineAlert tone="danger">{error}</InlineAlert>}
        <div style={{ display: "flex", gap: 8, justifyContent: "flex-end" }}>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button disabled={save.isPending || !f.name.trim() || !f.code.trim()} onClick={() => { setError(""); save.mutate(); }}>Save</Button>
        </div>
      </div>
    </Dialog>
  );
}
