import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { api, type AppInfo, type AppModelInfo } from "../../api/client";
import { Button, LoadingState, EmptyState, ErrorState, StatusBadge, Txt } from "../../ui";
import { SELECTED_APP_KEY, SELECTED_MODEL_KEY, useSelectModel } from "./modelSelection";
import { BusinessContext } from "./BusinessContext";
import { firstParagraph } from "../firstParagraph";

/**
 * canDescribe: a business admin's My models, where each model has its
 * Business context (D27): its description and the documents the AI Advisor
 * may read, with who may read each.
 */
export function AppsTab({ canDescribe = false }: { canDescribe?: boolean } = {}) {
  const [contextOf, setContextOf] = useState("");
  const { data: apps = [], isLoading, error, refetch } = useQuery({ queryKey: ["apps"], queryFn: api.getApps });
  const selectModel = useSelectModel();
  const currentId = localStorage.getItem(SELECTED_APP_KEY) ?? "";

  const currentModelId = localStorage.getItem(SELECTED_MODEL_KEY) ?? "";

  // Another application opens at its default model.
  function select(id: string) {
    if (id === currentId) return;
    selectModel(id, null);
  }

  if (isLoading) return <LoadingState label="Loading models…" />;
  if (error) return <ErrorState title="Models could not be loaded" message={(error as Error).message} onRetry={() => { void refetch(); }} />;
  if (apps.length === 0) return <EmptyState label="No models available." />;

  const list = apps as AppInfo[];
  const active = list.find(a => a.id === currentId) ?? list[0];
  // The model the consoles show for an application: the one opened here (in
  // the current application only), else its default — what X-Model-Id and
  // the bar at the top say. The application's own model_name and
  // active_revision are its default's, which named the wrong model once
  // another was opened.
  const workingModel = (app: AppInfo, isCurrent: boolean): AppModelInfo | undefined => {
    const models = app.models ?? [];
    return (isCurrent && currentModelId ? models.find(m => m.id === currentModelId) : undefined)
      ?? models.find(m => m.is_default) ?? models[0];
  };
  const activeModel = workingModel(active, true);

  return (
    <div className="mvx-admin-stack">
      {/* Working banner */}
      <div className="mvx-context-banner">
        Working in: <strong>{active.name}<Txt>{activeModel ? ` · ${activeModel.name}` : ""}</Txt></strong>
        <span style={{ marginLeft: 8, color: "var(--color-text-muted)" }}>
          · revision <strong>{(activeModel ? activeModel.active_revision : active.active_revision) || "—"}</strong>
        </span>
      </div>

      {list.map((app) => {
        const isCurrent = app.id === (currentId || list[0]?.id);
        const shown = workingModel(app, isCurrent);
        const shownRevision = shown ? shown.active_revision : app.active_revision;
        return (
          <div
            key={app.id}
            className="mvx-admin-object"
            onClick={() => select(app.id)}
            style={{ cursor: "pointer", boxShadow: isCurrent ? "0 0 0 2px var(--color-brand-600)" : undefined }}
          >
            {/* App header */}
            <div className="mvx-admin-object__header">
              <div className="mvx-admin-avatar mvx-admin-avatar--app">{app.name[0]}</div>
              <div className="mvx-admin-object__title">
                <div className="mvx-admin-object__name">{app.name}</div>
                {app.description && <div className="mvx-admin-object__meta" style={{ whiteSpace: "normal" }}>{app.description}</div>}
                <div className="mvx-admin-object__meta">
                  {app.tenant_name && new Set(apps.map((a) => a.tenant_id ?? "")).size > 1 ? `${app.tenant_name} · ${app.workspace_name}` : app.workspace_name}
                </div>
              </div>
              {isCurrent && <StatusBadge tone="brand">Active</StatusBadge>}
            </div>

            {/* Models — every model the user may access is switchable; the
                consoles follow the selection via the X-Model-Id header
                (reported live: access to Solo existed but nothing offered
                a way to open it). */}
            <div className="mvx-admin-object__body">
              {(app.models ?? []).length > 1 && (
                <div style={{ display: "flex", flexDirection: "column", gap: 6, marginBottom: 10 }}>
                  {(app.models ?? []).map(m => {
                    const isActiveModel = isCurrent && shown?.id === m.id;
                    return (
                      <div key={m.id} className="mvx-panel" style={{ padding: "8px 12px", display: "flex", alignItems: "center", gap: 8 }}>
                        <span style={{ display: "flex", flexDirection: "column", minWidth: 0 }}>
                          <span style={{ fontWeight: 600, fontSize: 13 }}>{m.name}</span>
                          {m.description && <span className="mvx-admin-muted" style={{ fontSize: 12 }}>{firstParagraph(m.description)}</span>}
                        </span>
                        {m.is_default && <StatusBadge tone="success">default</StatusBadge>}
                        {m.active_revision && <span className="mvx-admin-muted" style={{ fontSize: 11 }}>rev: {m.active_revision}</span>}
                        <span style={{ marginLeft: "auto", display: "flex", gap: 6, alignItems: "center" }}>
                          {canDescribe && (
                            <Button size="sm" variant={contextOf === m.id ? "secondary" : "ghost"}
                              onClick={e => { e.stopPropagation(); setContextOf(contextOf === m.id ? "" : m.id); }}>
                              Business context
                            </Button>
                          )}
                          {isActiveModel ? (
                            <StatusBadge tone="brand">Working here</StatusBadge>
                          ) : (
                            <Button size="sm" onClick={e => { e.stopPropagation(); selectModel(app.id, m.id); }}>
                              Open
                            </Button>
                          )}
                        </span>
                      </div>
                    );
                  }).flatMap((row, i) => {
                    const m = (app.models ?? [])[i];
                    return canDescribe && m && contextOf === m.id
                      ? [row, <div key={`${m.id}-context`} className="mvx-panel" style={{ padding: 12 }}><BusinessContext appId={app.id} modelId={m.id} /></div>]
                      : [row];
                  })}
                </div>
              )}
              <div className="mvx-admin-model">
                <div className="mvx-admin-model__header">
                  <span className="mvx-admin-model__name">{shown?.name || app.model_name || app.name}</span>
                </div>
                {shown?.description && <p className="mvx-admin-muted" style={{ margin: "2px 0 6px", whiteSpace: "pre-wrap" }}>{firstParagraph(shown.description)}</p>}
                {canDescribe && shown && (app.models ?? []).length <= 1 && (
                  <>
                    <Button size="sm" variant={contextOf === shown.id ? "secondary" : "ghost"}
                      onClick={e => { e.stopPropagation(); setContextOf(contextOf === shown.id ? "" : shown.id); }}>
                      Business context
                    </Button>
                    {contextOf === shown.id && <div className="mvx-panel" style={{ padding: 12, margin: "6px 0" }}><BusinessContext appId={app.id} modelId={shown.id} /></div>}
                  </>
                )}
                <div className="mvx-admin-revisions">
                  <div className="mvx-admin-revisions__label">Active Revision</div>
                  {shownRevision ? (
                    <div className="mvx-admin-revision" style={{ alignSelf: "stretch" }}>
                      <div className="mvx-admin-revision__info">
                        <span className="mvx-admin-revision__name">{shownRevision}</span>
                      </div>
                      <StatusBadge tone="live">Live</StatusBadge>
                    </div>
                  ) : (
                    <p className="mvx-admin-muted">No active revision set.</p>
                  )}
                </div>
              </div>
            </div>
          </div>
        );
      })}
    </div>
  );
}
