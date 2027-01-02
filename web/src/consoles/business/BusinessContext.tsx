import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type AdvisorDocument, type AdvisorDocuments } from "../../api/client";
import { Button, EmptyState, Field, InlineAlert, LoadingState, SearchSelect, SectionHeader, Table, Td, TextInput, Th, Tr, useConfirm, Txt } from "../../ui";
import { ChipPicks } from "../../ui/ChipPicks";
import { DescriptionEditor } from "../DescriptionEditor";

function errorText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

type Named = { id: string; name: string };

/**
 * A model's Business context, under My models (owner, 2026-12-30, D27): what
 * people write for the AI Advisor about this model - its description, and
 * the internal documents it may read, each with who may read it. The model's
 * structure is not here: the Advisor reads it from the model itself.
 */
export function BusinessContext({ appId, modelId }: { appId: string; modelId: string }) {
  const qc = useQueryClient();
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 10 }} onClick={e => e.stopPropagation()}>
      <SectionHeader title="Description" />
      <DescriptionEditor queryKey={["model-description", modelId]} load={() => api.getModelDescription(modelId, appId)}
        save={text => api.setModelDescription(modelId, text, appId).then(d => { void qc.invalidateQueries({ queryKey: ["apps"] }); return d; })}
        placeholder="What the model is for, how the business plans with it, what its scenarios mean."
        suggest={async () => {
          const { job_id } = await api.suggestModelDescription(modelId, appId);
          for (let i = 0; i < 150; i++) {
            await new Promise(res => setTimeout(res, 2000));
            const s = await api.getModelDescriptionSuggestion(modelId, job_id, appId);
            if (s.status === "succeeded" || s.status === "failed" || s.status === "cancelled") return s;
          }
          return { note: "The AI Advisor took too long. Ask again." };
        }} />
      <SectionHeader title="Documents" />
      <Documents appId={appId} modelId={modelId} />
    </div>
  );
}

function Documents({ appId, modelId }: { appId: string; modelId: string }) {
  const qc = useQueryClient();
  const key = ["advisor-documents", modelId];
  const docsQ = useQuery({ queryKey: key, queryFn: () => api.listAdvisorDocuments(modelId, appId) });
  const rolesQ = useQuery({ queryKey: ["ba-roles"], queryFn: api.listBARoles });
  const usersQ = useQuery({ queryKey: ["ba-users"], queryFn: api.listBAUsers });
  const { confirm, confirmElement } = useConfirm();
  const [error, setError] = useState("");
  const [editing, setEditing] = useState("");
  const [linking, setLinking] = useState("");
  const roles: Named[] = (rolesQ.data ?? []).map(r => ({ id: r.id, name: r.name }));
  const people: Named[] = (usersQ.data ?? []).map(u => ({ id: u.id, name: u.display_name || u.email }));
  const done = (d: AdvisorDocuments) => { qc.setQueryData(key, d); setError(""); };
  const remove = useMutation({ mutationFn: (id: string) => api.removeAdvisorDocument(id, modelId, appId), onSuccess: done, onError: e => setError(errorText(e)) });
  const link = useMutation({
    mutationFn: async (id: string) => {
      // The document's other models stay: it is linked here too, one copy.
      const all = await api.listAdvisorDocuments("", appId);
      const doc = all.documents.find(d => d.id === id);
      return api.updateAdvisorDocument(id, { model_ids: [...new Set([...(doc?.model_ids ?? []), modelId])] }, modelId, appId);
    },
    onSuccess: d => { done(d); setLinking(""); },
    onError: e => setError(errorText(e)),
  });
  const download = async (d: AdvisorDocument, v: number) => {
    const { blob, filename } = await api.downloadAdvisorDocument(d.id, v);
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = filename || d.versions.find(x => x.version === v)?.filename || d.title;
    a.click();
    URL.revokeObjectURL(url);
  };
  const readers = (d: AdvisorDocument) => {
    if (!d.role_ids.length && !d.user_ids.length) return "Everyone who can open the model";
    const names = [...d.role_ids.map(id => roles.find(r => r.id === id)?.name ?? "a role"), ...d.user_ids.map(id => people.find(p => p.id === id)?.name ?? "a person")];
    return `Only ${names.join(", ")}`;
  };
  const docs = docsQ.data?.documents ?? [];
  const others = docsQ.data?.others ?? [];
  return (
    <>
      {confirmElement}
      <UploadForm appId={appId} modelId={modelId} roles={roles} people={people} onDone={done} />
      {others.length > 0 && (
        <div style={{ display: "flex", gap: 8, alignItems: "end", flexWrap: "wrap" }}>
          <Field label="Or use a document of another model">
            <SearchSelect ariaLabel="A document of another model" value={linking} width={320} empty="Choose a document"
              options={others.map(o => ({ value: o.id, label: o.title }))} onChange={setLinking} />
          </Field>
          <Button variant="secondary" disabled={!linking || link.isPending} onClick={() => link.mutate(linking)}>Use it here too</Button>
        </div>
      )}
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
      {docsQ.isLoading ? <LoadingState /> : docs.length === 0 ? <EmptyState label="No document for this model yet." /> : (
        <Table>
          <thead><Tr><Th>Document</Th><Th>In effect</Th><Th>Who may read it</Th><Th /></Tr></thead>
          <tbody>
            {docs.map(d => {
              const now = d.versions.find(v => v.version === d.in_effect);
              return (
                <Tr key={d.id}>
                  <Td style={{ whiteSpace: "normal" }}>
                    <strong>{d.title}</strong>
                    <div className="mvx-admin-muted" style={{ fontSize: 12 }}>
                      {d.owner}<Txt>{d.model_ids.length > 1 ? ` · also used by ${d.model_ids.length - 1} other model${d.model_ids.length > 2 ? "s" : ""}` : ""}</Txt>
                    </div>
                    <details>
                      <summary style={{ cursor: "pointer", fontSize: 12 }}>Versions ({d.versions.length})</summary>
                      {d.versions.map(v => (
                        <div key={v.version} style={{ fontSize: 12 }}>
                          v{v.version} · {v.filename} · from {v.effective_from} · {Math.max(1, Math.round(v.size_bytes / 1024))} KB · {v.created_by}
                          <Txt>{v.truncated ? " · its text was cut to the first 60,000 characters" : ""}</Txt>
                          <Txt>{" "}</Txt><Button size="sm" variant="ghost" onClick={() => void download(d, v.version)}>Download</Button>
                        </div>
                      ))}
                    </details>
                  </Td>
                  <Td>{now ? `v${now.version}, from ${now.effective_from}` : `none yet (v${d.versions[0]?.version} from ${d.versions[0]?.effective_from})`}</Td>
                  <Td style={{ whiteSpace: "normal" }}>{readers(d)}</Td>
                  <Td style={{ whiteSpace: "nowrap" }}>
                    <Button size="sm" variant="ghost" onClick={() => setEditing(editing === d.id ? "" : d.id)}>{editing === d.id ? "Close" : "Edit"}</Button>
                    <Button size="sm" variant="ghost" onClick={() => confirm({
                      title: d.model_ids.length > 1 ? "Stop using this document here?" : "Remove this document?",
                      body: d.model_ids.length > 1 ? `"${d.title}" stays with its other models; the Advisor stops reading it for this one.`
                        : `"${d.title}" and all its versions are removed; the Advisor stops reading it.`,
                      confirmLabel: d.model_ids.length > 1 ? "Stop using it here" : "Remove",
                      onConfirm: () => d.model_ids.length > 1
                        ? api.updateAdvisorDocument(d.id, { model_ids: d.model_ids.filter(m => m !== modelId) }, modelId, appId).then(done, e => setError(errorText(e)))
                        : remove.mutate(d.id),
                    })}>Remove</Button>
                  </Td>
                </Tr>
              );
            })}
          </tbody>
        </Table>
      )}
      {editing && (() => {
        const d = docs.find(x => x.id === editing);
        return d ? <EditDocument key={d.id} appId={appId} modelId={modelId} doc={d} roles={roles} people={people} onDone={done} /> : null;
      })()}
    </>
  );
}

/** Who may read a document: everyone who can open its models, or only the roles and people chosen. */
function Readers({ roles, people, roleIds, userIds, setRoleIds, setUserIds }: {
  roles: Named[]; people: Named[]; roleIds: string[]; userIds: string[];
  setRoleIds: (v: string[]) => void; setUserIds: (v: string[]) => void;
}) {
  const tick = (list: string[], set: (v: string[]) => void) => (ids: string[], on: boolean) =>
    set(on ? [...new Set([...list, ...ids])] : list.filter(x => !ids.includes(x)));
  const everyone = !roleIds.length && !userIds.length;
  return (
    <Field label="Who may read it" description={everyone ? "Everyone who can open the model; choose roles or people to narrow it" : "Only the roles and people chosen"}>
      <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
        <ChipPicks ariaLabel="Roles who may read it" searchable items={roles.map(r => ({ id: r.id, label: r.name }))} isOn={id => roleIds.includes(id)} set={tick(roleIds, setRoleIds)} />
        <ChipPicks ariaLabel="People who may read it" searchable items={people.map(p => ({ id: p.id, label: p.name }))} isOn={id => userIds.includes(id)} set={tick(userIds, setUserIds)} />
      </div>
    </Field>
  );
}

function UploadForm({ appId, modelId, roles, people, onDone }: {
  appId: string; modelId: string; roles: Named[]; people: Named[]; onDone: (d: AdvisorDocuments) => void;
}) {
  const [file, setFile] = useState<File | null>(null);
  const [title, setTitle] = useState("");
  const [from, setFrom] = useState("");
  const [roleIds, setRoleIds] = useState<string[]>([]);
  const [userIds, setUserIds] = useState<string[]>([]);
  const [error, setError] = useState("");
  const [inputKey, setInputKey] = useState(0);
  const upload = useMutation({
    mutationFn: () => {
      const f = new FormData();
      f.append("file", file!);
      if (title.trim()) f.append("title", title.trim());
      if (from) f.append("effective_from", from);
      f.append("model_ids", modelId);
      f.append("role_ids", roleIds.join(","));
      f.append("user_ids", userIds.join(","));
      return api.uploadAdvisorDocument("/api/business-admin/documents", f, modelId, appId);
    },
    onSuccess: d => { onDone(d); setFile(null); setTitle(""); setFrom(""); setRoleIds([]); setUserIds([]); setError(""); setInputKey(k => k + 1); },
    onError: e => setError(errorText(e)),
  });
  return (
    <div className="mvx-panel" style={{ padding: 12, display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(220px, 1fr))", gap: 12, alignItems: "start" }}>
      <Field label="File" description="pdf, docx, xlsx, csv, txt or md; at most 10 MB">
        <input key={inputKey} type="file" aria-label="File" accept=".pdf,.docx,.xlsx,.csv,.txt,.md" onChange={e => setFile(e.target.files?.[0] ?? null)} />
      </Field>
      <Field label="Title" description="The file's name when left empty">
        <TextInput value={title} onChange={e => setTitle(e.target.value)} />
      </Field>
      <Field label="In effect from" description="Today when left empty">
        <TextInput type="date" value={from} onChange={e => setFrom(e.target.value)} />
      </Field>
      <div style={{ gridColumn: "1 / -1" }}>
        <Readers roles={roles} people={people} roleIds={roleIds} userIds={userIds} setRoleIds={setRoleIds} setUserIds={setUserIds} />
      </div>
      <div style={{ gridColumn: "1 / -1", display: "flex", gap: 8, alignItems: "center" }}>
        <Button variant="primary" disabled={!file || upload.isPending} onClick={() => upload.mutate()}>{upload.isPending ? "Uploading…" : "Add document"}</Button>
        {error && <span style={{ color: "var(--color-danger)", fontSize: 12 }}>{error}</span>}
      </div>
    </div>
  );
}

function EditDocument({ appId, modelId, doc, roles, people, onDone }: {
  appId: string; modelId: string; doc: AdvisorDocument; roles: Named[]; people: Named[]; onDone: (d: AdvisorDocuments) => void;
}) {
  const [title, setTitle] = useState(doc.title);
  const [roleIds, setRoleIds] = useState(doc.role_ids);
  const [userIds, setUserIds] = useState(doc.user_ids);
  const [file, setFile] = useState<File | null>(null);
  const [from, setFrom] = useState("");
  const [error, setError] = useState("");
  const save = useMutation({
    mutationFn: () => api.updateAdvisorDocument(doc.id, { title, role_ids: roleIds, user_ids: userIds }, modelId, appId),
    onSuccess: d => { onDone(d); setError(""); },
    onError: e => setError(errorText(e)),
  });
  const version = useMutation({
    mutationFn: () => {
      const f = new FormData();
      f.append("file", file!);
      if (from) f.append("effective_from", from);
      return api.uploadAdvisorDocument(`/api/business-admin/documents/${doc.id}/versions`, f, modelId, appId);
    },
    onSuccess: d => { onDone(d); setFile(null); setError(""); },
    onError: e => setError(errorText(e)),
  });
  return (
    <div className="mvx-panel" style={{ padding: 12, display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(220px, 1fr))", gap: 12, alignItems: "start" }}>
      <Field label="Title"><TextInput value={title} onChange={e => setTitle(e.target.value)} /></Field>
      <div style={{ gridColumn: "1 / -1" }}>
        <Readers roles={roles} people={people} roleIds={roleIds} userIds={userIds} setRoleIds={setRoleIds} setUserIds={setUserIds} />
      </div>
      <div style={{ gridColumn: "1 / -1" }}>
        <Button variant="primary" disabled={save.isPending} onClick={() => save.mutate()}>Save</Button>
      </div>
      <Field label="New version" description="pdf, docx, xlsx, csv, txt or md">
        <input type="file" aria-label="New version" accept=".pdf,.docx,.xlsx,.csv,.txt,.md" onChange={e => setFile(e.target.files?.[0] ?? null)} />
      </Field>
      <Field label="In effect from" description="Today when left empty">
        <TextInput type="date" value={from} onChange={e => setFrom(e.target.value)} />
      </Field>
      <div style={{ gridColumn: "1 / -1", display: "flex", gap: 8, alignItems: "center" }}>
        <Button variant="secondary" disabled={!file || version.isPending} onClick={() => version.mutate()}>Add the version</Button>
        {error && <span style={{ color: "var(--color-danger)", fontSize: 12 }}>{error}</span>}
      </div>
    </div>
  );
}
