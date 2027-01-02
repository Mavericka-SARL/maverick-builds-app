import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import type { DescriptionWithHistory } from "../api/client";
import { Button, InlineAlert, LoadingState, Textarea } from "../ui";

/**
 * A description the AI Advisor reads (a model's, a business role's): free
 * text, no fields (ROL-01), with every text saved before it, so what an
 * administrator wrote is never lost (CTX-03). Used on the role card and on
 * the Models tab.
 */
export function DescriptionEditor({ queryKey, load, save, placeholder, canEdit = true, suggest }: {
  queryKey: unknown[];
  load: () => Promise<DescriptionWithHistory>;
  save: (text: string) => Promise<DescriptionWithHistory>;
  placeholder: string;
  canEdit?: boolean;
  /** Drafts a description with the AI Advisor (CTX-03): a suggestion put in the box, saved only if the person saves it. */
  suggest?: () => Promise<{ draft?: string; note?: string }>;
}) {
  const [suggesting, setSuggesting] = useState(false);
  const [suggestNote, setSuggestNote] = useState("");
  const qc = useQueryClient();
  const q = useQuery({ queryKey, queryFn: load });
  const [draft, setDraft] = useState<string | null>(null);
  const [error, setError] = useState("");
  const saved = q.data?.description ?? "";
  const text = draft ?? saved;
  const doSave = useMutation({
    mutationFn: () => save(text),
    onSuccess: d => { qc.setQueryData(queryKey, d); setDraft(null); setError(""); },
    onError: e => setError(e instanceof Error ? e.message : String(e)),
  });
  if (q.isLoading) return <LoadingState />;
  const max = q.data?.max_length ?? 20000;
  const history = q.data?.history ?? [];
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
      <Textarea aria-label="Description" rows={6} value={text} maxLength={max} placeholder={placeholder} disabled={!canEdit}
        onChange={e => setDraft(e.target.value)} />
      {canEdit && (
        <div style={{ display: "flex", gap: 8, alignItems: "center" }}>
          <Button size="sm" variant="primary" disabled={draft === null || draft === saved || doSave.isPending} onClick={() => doSave.mutate()}>
            {doSave.isPending ? "Saving…" : "Save description"}
          </Button>
          {draft !== null && draft !== saved && <Button size="sm" variant="ghost" onClick={() => { setDraft(null); setSuggestNote(""); }}>Undo</Button>}
          {suggest && (
            <Button size="sm" variant="ghost" disabled={suggesting} onClick={() => {
              setSuggesting(true);
              setSuggestNote("The AI Advisor is reading the model…");
              suggest().then(r => {
                if (r.draft) {
                  setDraft(r.draft);
                  setSuggestNote("Drafted by the AI Advisor from the model: check it, then save it, or Undo.");
                } else setSuggestNote(r.note ?? "No draft came back. Ask again.");
              }).catch(e => setSuggestNote(e instanceof Error ? e.message : String(e))).finally(() => setSuggesting(false));
            }}>{suggesting ? "Drafting…" : "Suggest with AI"}</Button>
          )}
          <span className="mvx-admin-muted" style={{ fontSize: 12, marginLeft: "auto" }}>{text.length.toLocaleString()} of {max.toLocaleString()}</span>
        </div>
      )}
      {error && <InlineAlert tone="danger">{error}</InlineAlert>}
      {suggestNote && <span className="mvx-admin-muted" style={{ fontSize: 12 }} aria-live="polite">{suggestNote}</span>}
      {history.length > 0 && (
        <details>
          <summary style={{ cursor: "pointer", fontSize: 12 }}>Earlier texts ({history.length})</summary>
          <ul style={{ listStyle: "none", padding: 0, margin: "6px 0 0", display: "flex", flexDirection: "column", gap: 8 }}>
            {history.map((h, i) => (
              <li key={i} style={{ fontSize: 12 }}>
                <div className="mvx-admin-muted">
                  {new Date(h.changed_at).toLocaleString()} · {h.changed_by || "someone"}
                  {canEdit && i > 0 && <Button size="sm" variant="ghost" onClick={() => setDraft(h.description)}>Use this text</Button>}
                </div>
                <div style={{ whiteSpace: "pre-wrap" }}>{h.description || "(empty)"}</div>
              </li>
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}

