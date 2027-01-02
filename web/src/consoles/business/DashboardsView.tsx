import { useState, useMemo, useEffect, useContext } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type AppInfo, type DemoContext, type DashboardDef, type DashboardFolder } from "../../api/client";
import { Star } from "lucide-react";
import { LoadingState, EmptyState, ErrorState, Toolbar, ToolbarGroup, SearchInput, FilterChip, Button, Select, Tabs, SectionHeader, InlineAlert, InConsoleLinkContext } from "../../ui";
import { onDashboardRequest, takeDashboardRequest, type DashboardRequest } from "./dashboardRequest";
import { shortcutsUserKey, useShortcuts } from "../../shell/shortcuts";
import { flattenFolders, UNFILED_LABEL } from "../developer/folderTree";
import { DashboardWidgetGrid } from "./DashboardWidgets";
import { ApprovalChangesBanner } from "./ApprovalChangesBanner";
import { ModelSwitcher } from "./ModelSwitcher";
import { useSelectModel } from "./modelSelection";
import { clearPendingDashboard, dashboardLinkHref, findModel, parseDashboardLink, peekPendingDashboard, peekPendingFilters, sameName, setPendingDashboard } from "./dashboardLinks";
import { ConsolePageContext, PAGE_SCHEME, pageLinkName } from "../../router/pageLinks";

// Matches the Developer Console's folder controls: "" filters nothing,
// this sentinel narrows to dashboards that aren't in any folder.
const UNFILED_OPTION = "__root__";

export function DashboardsView({ ctx, onOpenInstance }: { ctx: DemoContext; onOpenInstance?: (instanceId: string) => void }) {
  const [search, setSearch] = useState("");
  const [filterTag, setFilterTag] = useState<string | null>(null);
  const [filterFolder, setFilterFolder] = useState("");
  const [activeDashId, setActiveDashId] = useState<string | null>(null);
  // A dashboard: link into this model from another one (dashboardLinks):
  // the console switched to this model, and the dashboard it named opens
  // first. Read once, then forgotten, so a later reload opens as usual.
  const [linkedName, setLinkedName] = useState<string | null>(() => peekPendingDashboard(ctx.model_id));
  // Members chosen on opening a dashboard, as a notification's finding asks.
  const [seed, setSeed] = useState<{ dashId: string | null; filters: Record<string, string> } | null>(() => {
    const filters = peekPendingFilters(ctx.model_id);
    return filters ? { dashId: null, filters } : null;
  });
  useEffect(() => { clearPendingDashboard(); }, []);
  const [linkNotice, setLinkNotice] = useState<string | null>(null);
  const queryClient = useQueryClient();
  const selectModel = useSelectModel();
  const openPage = useContext(ConsolePageContext);

  const { data: dashboardsRaw = [], isLoading, error: dashboardsError, refetch: refetchDashboards } = useQuery({
    queryKey: ["user-dashboards"],
    queryFn: api.listUserDashboards,
  });
  const allDashboards = dashboardsRaw as DashboardDef[];
  // A dashboard asked for by the sidebar's Shortcuts or the command search
  // (dashboardRequest): one waiting when the view opens, or made while it is.
  const [requested, setRequested] = useState<DashboardRequest | null>(() => takeDashboardRequest());
  useEffect(() => onDashboardRequest(() => setRequested(takeDashboardRequest())), []);
  // Favorites and the recent dashboards, kept in this browser per person.
  const { data: me } = useQuery({ queryKey: ["me"], queryFn: api.getMe });
  const { data: apps } = useQuery({ queryKey: ["apps"], queryFn: api.getApps });
  const modelName = (apps as AppInfo[] | undefined)?.flatMap(a => a.models ?? []).find(m => m.id === ctx.model_id)?.name ?? "";
  const shortcuts = useShortcuts(shortcutsUserKey(me));

  const { data: foldersRaw = [] } = useQuery({
    queryKey: ["user-folders"],
    queryFn: api.listUserFolders,
  });
  // Only folders that actually hold a dashboard this user can see — the
  // endpoint already filters by the same role grants, and an empty folder is
  // noise on a read-only view (unlike the Developer Console, where an empty
  // folder is a place to move things into).
  const folders = useMemo(() => {
    const populated = new Set(allDashboards.map(d => d.folder_id).filter(Boolean) as string[]);
    return flattenFolders(foldersRaw as DashboardFolder[]).filter(f => populated.has(f.id));
  }, [foldersRaw, allDashboards]);
  const hasUnfiled = useMemo(() => allDashboards.some(d => !d.folder_id), [allDashboards]);

  const allTags = useMemo(() => {
    const set = new Set<string>();
    allDashboards.forEach(d => (d.tags ?? []).forEach(t => set.add(t)));
    return [...set].sort();
  }, [allDashboards]);

  const visible = useMemo(() => {
    return allDashboards.filter(d => {
      if (search.trim() && !d.name.toLowerCase().includes(search.trim().toLowerCase())) return false;
      if (filterTag && !(d.tags ?? []).includes(filterTag)) return false;
      if (filterFolder === UNFILED_OPTION && d.folder_id) return false;
      if (filterFolder && filterFolder !== UNFILED_OPTION && d.folder_id !== filterFolder) return false;
      return true;
    });
  }, [allDashboards, search, filterTag, filterFolder]);

  // Reset active when filter changes
  useEffect(() => {
    // eslint-disable-next-line react-hooks/set-state-in-effect -- keep selection valid when filter changes
    setActiveDashId(prev => visible.some(d => d.id === prev) ? prev : (visible[0]?.id ?? null));
  }, [filterTag, search, filterFolder]); // eslint-disable-line react-hooks/exhaustive-deps

  const linked = linkedName ? allDashboards.find(d => sameName(d.name, linkedName)) : undefined;
  const linkedMissing = !!linkedName && !isLoading && !linked;
  const activeId = activeDashId ?? linked?.id ?? visible[0]?.id ?? null;

  /** Opens a dashboard of this model by name (null: the first), clearing filters that would hide it. */
  function openHere(name: string | null) {
    const d = name ? allDashboards.find(x => sameName(x.name, name)) : allDashboards[0];
    if (!d) {
      setLinkNotice(`No dashboard named “${name}” is open to you in this model.`);
      return;
    }
    setLinkNotice(null);
    setSearch("");
    setFilterTag(null);
    setFilterFolder("");
    setActiveDashId(d.id);
    window.scrollTo({ top: 0 });
  }

  /** Follows a text widget's dashboard: or page: link; filters are members to choose on opening. */
  async function followLink(href: string, filters?: Record<string, string>) {
    if (href.startsWith(PAGE_SCHEME)) {
      if (openPage?.(href)) setLinkNotice(null);
      else setLinkNotice(`“${pageLinkName(href)}” is not a page in your console.`);
      return;
    }
    const target = parseDashboardLink(href);
    if (!target) return;
    if (!target.model) return openHere(target.dashboard);
    const apps = await queryClient.ensureQueryData({ queryKey: ["apps"], queryFn: api.getApps });
    if (filters) {
      const here = findModel(apps as AppInfo[], target.model, ctx.app_id);
      if (here?.model.id === ctx.model_id) {
        const d = target.dashboard ? allDashboards.find(x => sameName(x.name, target.dashboard!)) : allDashboards[0];
        if (d) setSeed({ dashId: d.id, filters });
      }
    }
    const hit = findModel(apps as AppInfo[], target.model, ctx.app_id);
    if (!hit) {
      setLinkNotice(`No model named “${target.model}” is open to you.`);
      return;
    }
    if (hit.model.id === ctx.model_id) return openHere(target.dashboard);
    setPendingDashboard(hit.model.id, target.dashboard, filters);
    selectModel(hit.app.id, hit.model.id);
  }

  // A request: in this model by id (a renamed dashboard still opens), in
  // another one through a dashboard link, as a text widget's link opens it.
  useEffect(() => {
    if (!requested || isLoading) return;
    const r = requested;
    // eslint-disable-next-line react-hooks/set-state-in-effect -- a request is taken once, when the dashboards it may name are known
    setRequested(null);
    if (r.modelId === ctx.model_id) {
      const d = allDashboards.find(x => x.id === r.id) ?? allDashboards.find(x => sameName(x.name, r.name));
      if (!d) { setLinkNotice(`“${r.name}” is no longer a dashboard open to you in this model.`); return; }
      setLinkNotice(null);
      setSearch("");
      setFilterTag(null);
      setFilterFolder("");
      setActiveDashId(d.id);
      if (r.filters) setSeed({ dashId: d.id, filters: r.filters });
      window.scrollTo({ top: 0 });
      return;
    }
    // Another model: opened by its name, as a dashboard link opens it.
    if (r.modelName) void followLink(dashboardLinkHref(r.modelName, r.name), r.filters);
    else setLinkNotice(`“${r.name}” is a dashboard of another model: open that model first.`);
  }, [requested, isLoading]); // eslint-disable-line react-hooks/exhaustive-deps

  const { data: detail, isLoading: detailLoading } = useQuery({
    queryKey: ["user-dashboard-detail", activeId],
    queryFn: () => api.getUserDashboard(activeId!),
    enabled: !!activeId,
    staleTime: 5_000,
  });

  const active = allDashboards.find(d => d.id === activeId) ?? null;
  // The dashboard shown is the most recent one (the sidebar's Recent).
  const { recordRecent } = shortcuts;
  useEffect(() => {
    if (active) recordRecent({ id: active.id, name: active.name, modelId: ctx.model_id, modelName });
  }, [active?.id, active?.name, modelName, ctx.model_id, recordRecent]); // eslint-disable-line react-hooks/exhaustive-deps

  if (isLoading) return <LoadingState label="Loading dashboards…" />;
  if (dashboardsError) return <ErrorState title="Dashboards could not be loaded" message={(dashboardsError as Error).message} onRetry={() => { void refetchDashboards(); }} />;

  if (allDashboards.length === 0) {
    // Still offer the model switch: another model may have dashboards.
    return (
      <div>
        <Toolbar className="mvx-toolbar--spaced">
          <ToolbarGroup><ModelSwitcher ctx={ctx} /></ToolbarGroup>
        </Toolbar>
        <EmptyState label="No dashboards are available to you yet. A developer builds them under Developer › Dashboards, and a business admin decides which roles see them." />
      </div>
    );
  }

  const notice = linkNotice ?? (linkedMissing ? `No dashboard named “${linkedName}” is open to you in this model.` : null);

  // The open dashboard in the person's favorites, or not: beside the tabs.
  const favoriteOn = !!active && shortcuts.isFavorite({ id: active.id, modelId: ctx.model_id });
  const favoriteButton = active ? (
    <Button size="sm" variant="ghost" aria-pressed={favoriteOn} className="mvx-dash-tabs-row__favorite"
      leadingIcon={<Star size={14} fill={favoriteOn ? "currentColor" : "none"} aria-hidden="true" />}
      title={favoriteOn ? `Remove “${active.name}” from your favorites` : `Add “${active.name}” to your favorites, at the top of the sidebar`}
      onClick={() => shortcuts.toggleFavorite({ id: active.id, name: active.name, modelId: ctx.model_id, modelName })}>
      {favoriteOn ? "In favorites" : "Add to favorites"}
    </Button>
  ) : null;

  return (
    <InConsoleLinkContext.Provider value={followLink}>
    <div>
      {/* ── Model + search + tag filter bar ── */}
      <Toolbar className="mvx-toolbar--spaced">
        <ToolbarGroup>
          <ModelSwitcher ctx={ctx} />
          <SearchInput
            value={search}
            onChange={e => setSearch(e.target.value)}
            placeholder="Search dashboards…"
            width={200}
          />
          {folders.length > 0 && (
            <Select
              value={filterFolder}
              onChange={e => setFilterFolder(e.target.value)}
              aria-label="Filter by folder"
              style={{ width: 180 }}
            >
              <option value="">All folders</option>
              {folders.map(f => (
                <option key={f.id} value={f.id}>{`${"  ".repeat(f.depth)}${f.name}`}</option>
              ))}
              {hasUnfiled && <option value={UNFILED_OPTION}>{UNFILED_LABEL}</option>}
            </Select>
          )}
          {allTags.map(t => (
            <FilterChip
              key={t}
              active={filterTag === t}
              onClick={() => setFilterTag(filterTag === t ? null : t)}
            >
              {t}
            </FilterChip>
          ))}
          {(filterTag || search || filterFolder) && (
            <Button size="sm" variant="ghost" onClick={() => { setFilterTag(null); setSearch(""); setFilterFolder(""); }}>
              Clear
            </Button>
          )}
        </ToolbarGroup>
      </Toolbar>

      {notice && (
        <div style={{ display: "flex", gap: 8, alignItems: "center", marginBottom: 16 }}>
          <InlineAlert tone="warning">{notice}</InlineAlert>
          <Button size="sm" variant="ghost" onClick={() => { setLinkNotice(null); setLinkedName(null); }}>Dismiss</Button>
        </div>
      )}

      {visible.length === 0 && (
        <EmptyState label="No dashboards match your search." />
      )}

      {/* ── Dashboard tab bar, the open dashboard's favorite toggle at its end
          (owner, 2026-12-17: in a row with the dashboards list) ── */}
      {visible.length > 1 && (
        <div className="mvx-dash-tabs-row">
          <div className="mvx-dash-tabs-row__tabs">
            <Tabs
              tabs={visible.map(d => ({ id: d.id, label: d.name }))}
              active={activeId ?? visible[0].id}
              onChange={(id) => setActiveDashId(id)}
              style={{ marginBottom: 0 }}
              scroll
            />
          </div>
          {favoriteButton}
        </div>
      )}

      {visible.length === 1 && (
        <SectionHeader title={visible[0].name} actions={favoriteButton} />
      )}

      {detailLoading && <LoadingState />}

      {detail && (
        <div>
          <ApprovalChangesBanner modelId={ctx.model_id} />
          {(detail.widgets ?? []).length === 0 ? (
            <p style={{ color: "var(--color-disabled)" }}>This dashboard has no widgets yet.</p>
          ) : (
            <DashboardWidgetGrid widgets={detail.widgets ?? []} ctx={ctx} dashboardId={activeId ?? undefined} selectorBar={detail.selector_bar} onOpenInstance={onOpenInstance}
              seed={seed && (seed.dashId ?? linked?.id) === activeId ? seed.filters : undefined} />
          )}
        </div>
      )}
    </div>
    </InConsoleLinkContext.Provider>
  );
}
