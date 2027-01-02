import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type ApiError, type RemoteMethod, type RemoteMethodFields } from "../../api/client";
import { Badge, Button, Checkbox, Dialog, EmptyState, Field, InlineAlert, Table, Td, TextInput, Th, Tr, Txt } from "../../ui";

// Remote methods (stage 5c of docs/ADVISOR_FORECASTING_PLAN.md): forecasting
// services outside this server that the tenant's developers register. The
// gateway alone calls them, with the credential it keeps sealed, and logs
// each call. A registration runs once its current version passed a test, and
// only in a model where a developer turned it on in the library above.

const EMPTY: RemoteMethodFields = {
  name: "", description: "", provider: "", retention: "", licence: "", endpoint: "", auth_header: "Authorization",
  timeout_seconds: 30, max_series_per_call: 500, max_horizon: 24, min_history: 12, levels: [], backtest: true,
};

function bytes(n: number) {
  return n >= 1 << 20 ? `${(n / (1 << 20)).toFixed(1)} MB` : n >= 1024 ? `${Math.round(n / 1024)} KB` : `${n} B`;
}

export function RemoteMethodsSection({ modelId }: { modelId: string }) {
  const qc = useQueryClient();
  const listQ = useQuery({ queryKey: ["remote-methods", modelId], queryFn: () => api.listRemoteMethods(modelId), enabled: !!modelId });
  const [editing, setEditing] = useState<RemoteMethod | "new" | null>(null);
  const [log, setLog] = useState("");
  const [note, setNote] = useState<{ tone: "success" | "danger"; text: string } | null>(null);
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["remote-methods", modelId] });
    void qc.invalidateQueries({ queryKey: ["forecast-library", modelId] });
  };
  const act = useMutation({
    mutationFn: (v: { id: string; action: "test" | "retire" | "restore" }) => api.remoteMethodAction(modelId, v.id, v.action),
    onSuccess: (a, v) => {
      if (v.action === "test") {
        setNote(a.passed ? { tone: "success", text: `The test passed (${a.result?.ms ?? "?"} ms): this version can run.` }
          : { tone: "danger", text: `The test failed: ${a.result?.error ?? "no answer"}` });
      }
      refresh();
    },
    onError: (e: ApiError) => setNote({ tone: "danger", text: e.message }),
  });
  const list = listQ.data?.remote_methods ?? [];
  return (
    <>
      <p className="mvx-admin-muted" style={{ margin: 0, fontSize: 13 }}>
        Forecasting services outside this server, registered once for the tenant. A model uses one after its version passed a test
        and a developer of that model turned it on under Algorithms. Only opaque ids and histories are sent; each call is logged.
      </p>
      {note && <InlineAlert tone={note.tone}>{note.text}</InlineAlert>}
      <div><Button onClick={() => setEditing("new")}>Register a remote algorithm</Button></div>
      {list.length === 0 ? <EmptyState label="No remote algorithm in this tenant." /> : (
        <Table>
          <thead><Tr><Th>Algorithm</Th><Th>Provider</Th><Th>Version</Th><Th>Tested</Th><Th /></Tr></thead>
          <tbody>
            {list.map(m => {
              const ok = m.tested_version === m.version;
              return (
                <Tr key={m.id}>
                  <Td style={{ whiteSpace: "normal" }}>
                    <div style={{ fontWeight: 600 }}>{m.name} {m.status === "retired" && <Badge color="neutral">retired</Badge>}</div>
                    <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{m.method_id} · {m.endpoint}</div>
                  </Td>
                  <Td style={{ whiteSpace: "normal" }}>{m.provider}{m.retention && <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{m.retention}</div>}</Td>
                  <Td>{m.version}</Td>
                  <Td style={{ whiteSpace: "normal" }}>
                    <Badge color={ok ? "success" : m.test_result?.error ? "danger" : "warning"}>
                      {ok ? "passed" : m.test_result?.error ? "failed" : m.tested_at ? "changed since its test" : "not tested"}
                    </Badge>
                    {m.tested_at && <div style={{ fontSize: 12, color: "var(--color-text-muted)" }}>{new Date(m.tested_at).toLocaleString()}<Txt>{m.test_result?.error ? `: ${m.test_result.error}` : ""}</Txt></div>}
                  </Td>
                  <Td style={{ whiteSpace: "nowrap" }}>
                    <Button size="sm" variant="ghost" disabled={act.isPending} onClick={() => act.mutate({ id: m.id, action: "test" })}>Test</Button>
                    <Button size="sm" variant="ghost" onClick={() => setEditing(m)}>Edit</Button>
                    <Button size="sm" variant="ghost" onClick={() => setLog(log === m.id ? "" : m.id)}>{log === m.id ? "Hide calls" : "Calls"}</Button>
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
      {log && <RemoteCalls modelId={modelId} id={log} />}
      {editing && (
        <RemoteMethodEditor modelId={modelId} value={editing === "new" ? null : editing} onClose={() => setEditing(null)}
          onSaved={() => { setEditing(null); setNote(null); refresh(); }} />
      )}
    </>
  );
}

function RemoteCalls({ modelId, id }: { modelId: string; id: string }) {
  const q = useQuery({ queryKey: ["remote-calls", id], queryFn: () => api.remoteMethodCalls(modelId, id), refetchInterval: 10_000 });
  const calls = q.data?.calls ?? [];
  if (calls.length === 0) return <EmptyState label="No call yet." />;
  return (
    <Table>
      <thead><Tr><Th>When</Th><Th>For</Th><Th>Version</Th><Th>Answer</Th><Th>Series</Th><Th>Sent</Th><Th>Received</Th><Th>Took</Th></Tr></thead>
      <tbody>
        {calls.map((c, i) => (
          <Tr key={i}>
            <Td>{new Date(c.at).toLocaleString()}</Td>
            <Td>{c.job_id ? `run ${c.job_id.slice(0, 8)}` : "a test"}</Td>
            <Td>{c.version}</Td>
            <Td style={{ whiteSpace: "normal" }}>{c.status || "none"}<Txt>{c.error ? `: ${c.error}` : ""}</Txt></Td>
            <Td>{c.series}</Td>
            <Td>{bytes(c.bytes_out)}</Td>
            <Td>{bytes(c.bytes_in)}</Td>
            <Td>{c.ms} ms</Td>
          </Tr>
        ))}
      </tbody>
    </Table>
  );
}

function RemoteMethodEditor({ modelId, value, onClose, onSaved }: { modelId: string; value: RemoteMethod | null; onClose: () => void; onSaved: () => void }) {
  const [f, setF] = useState<RemoteMethodFields>(value ? { ...EMPTY, ...value } : EMPTY);
  const [secret, setSecret] = useState("");
  const [clear, setClear] = useState(false);
  const [error, setError] = useState("");
  const save = useMutation({
    mutationFn: () => value
      ? api.updateRemoteMethod(modelId, value.id, { ...f, secret: secret || undefined, clear_secret: clear || undefined })
      : api.registerRemoteMethod(modelId, { ...f, secret: secret || undefined }),
    onSuccess: onSaved,
    onError: (e: ApiError) => setError(e.message),
  });
  const set = (patch: Partial<RemoteMethodFields>) => setF({ ...f, ...patch });
  const n = (v: string) => Number(v) || 0;
  return (
    <Dialog open onClose={onClose} title={value ? `Edit ${value.name}` : "Register a remote algorithm"} width={720}>
      <div style={{ display: "flex", flexDirection: "column", gap: 10, maxHeight: "70vh", overflowY: "auto" }}>
        <Field label="Name"><TextInput value={f.name} onChange={e => set({ name: e.target.value })} /></Field>
        <Field label="What it does"><TextInput value={f.description} onChange={e => set({ description: e.target.value })} /></Field>
        <Field label="Provider" description="Who receives and processes the data: shown wherever the algorithm can be chosen.">
          <TextInput value={f.provider} onChange={e => set({ provider: e.target.value })} />
        </Field>
        <Field label="What the provider keeps" description="For example: nothing after the answer; 30 days for support.">
          <TextInput value={f.retention} onChange={e => set({ retention: e.target.value })} />
        </Field>
        <Field label="Licence or terms"><TextInput value={f.licence} onChange={e => set({ licence: e.target.value })} /></Field>
        <Field label="Endpoint" description="An HTTPS address that answers the protocol mvx-forecast/1. Changing it makes a new version, to test again.">
          <TextInput value={f.endpoint} onChange={e => set({ endpoint: e.target.value })} placeholder="https://forecast.example.com/v1/forecast" />
        </Field>
        <div style={{ display: "grid", gridTemplateColumns: "200px 1fr", gap: 8 }}>
          <Field label="Header for the credential"><TextInput value={f.auth_header} onChange={e => set({ auth_header: e.target.value })} /></Field>
          <Field label="Credential" description={value?.credential_set ? "One is kept; leave this empty to keep it." : "Sent as that header's value, on this server's calls only."}>
            <TextInput type="password" autoComplete="new-password" value={secret} onChange={e => setSecret(e.target.value)} />
          </Field>
        </div>
        {value?.credential_set && <Checkbox label="Remove the kept credential" checked={clear} onChange={e => setClear(e.target.checked)} />}
        <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(150px, 1fr))", gap: 8 }}>
          <Field label="Seconds a call"><TextInput type="number" value={String(f.timeout_seconds)} onChange={e => set({ timeout_seconds: n(e.target.value) })} /></Field>
          <Field label="Series a call"><TextInput type="number" value={String(f.max_series_per_call)} onChange={e => set({ max_series_per_call: n(e.target.value) })} /></Field>
          <Field label="Periods ahead, at most"><TextInput type="number" value={String(f.max_horizon)} onChange={e => set({ max_horizon: n(e.target.value) })} /></Field>
          <Field label="History, at least"><TextInput type="number" value={String(f.min_history)} onChange={e => set({ min_history: n(e.target.value) })} /></Field>
          <Field label="Interval levels" description="Comma-separated, e.g. 80, 95; empty: none.">
            <TextInput value={f.levels.join(", ")} onChange={e => set({ levels: e.target.value.split(",").map(x => Number(x.trim())).filter(x => x > 0 && x < 100) })} />
          </Field>
        </div>
        <Checkbox label="Backtest its forecasts too (more calls; its past forecasts are compared with the others')" checked={f.backtest}
          onChange={e => set({ backtest: e.target.checked })} />
        {error && <InlineAlert tone="danger">{error}</InlineAlert>}
        <div style={{ display: "flex", gap: 8, justifyContent: "flex-end" }}>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button disabled={save.isPending || !f.name.trim() || !f.provider.trim() || !f.endpoint.trim()} onClick={() => { setError(""); save.mutate(); }}>Save</Button>
        </div>
      </div>
    </Dialog>
  );
}
