import { useCallback, useEffect, useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Clock, LayoutDashboard, Search, Star } from "lucide-react";
import { useAuth } from "../auth/useAuth";
import { useBrandRefresh } from "../branding/brand";
import { BrandMark } from "../branding/BrandMark";
import { AppShell, CommandPalette, NotificationCenter, PageErrorBoundary, type CommandItem, type NavGroup, type NavItem } from "../ui";
import { api, type DashboardDef } from "../api/client";
import { requestDashboard } from "../consoles/business/dashboardRequest";
import { shortcutsUserKey, useShortcuts, type DashboardShortcut } from "../shell/shortcuts";
import { PersonaSwitcher } from "../shell/PersonaSwitcher";
import { PlanBanner } from "../shell/PlanBanner";
import { SecurityUpdateBanner } from "../shell/SecurityUpdateBanner";
import { SelectionReplacedBanner } from "../shell/SelectionReplacedBanner";
import { UserMenu } from "../shell/UserMenu";
import { useBusinessSection } from "../consoles/business/BusinessConsole";
import { useModelSwitches } from "../consoles/business/modelSelection";
import { useBusinessAdminSection } from "../consoles/business-admin/section";
import { useDeveloperSection } from "../consoles/developer/DeveloperConsole";
import { useAdminSection } from "../consoles/platform-admin/section";
import { LINKED_RESOURCES, OPEN_TAB_KEY, enabledSections, linkedTab, pageTab, resolveTab, sectionOf, tabId, type ConsoleSection, type SectionId } from "./sections";
import { ConsolePageContext, parsePageLink, resolvePageLink } from "./pageLinks";
import { useDemo } from "../api/useDemo";
import { DateFormatContext } from "../consoles/dateFormat";
import { momentDateTime } from "../consoles/dateSerial";
import { requestLeave } from "../shell/leaveGuard";
import { LeaveDialog } from "../ui/LeaveDialog";

/**
 * The one console. Every role the signed-in user holds contributes its
 * sidebar group(s) and screens (see router/sections.ts for the rule and the
 * order); holding several roles adds groups to this sidebar, it never opens
 * a second console. The section hooks all run on every render — React needs
 * a stable hook order — and each returns null, having fetched nothing, when
 * the user's roles do not grant it.
 */

export default function UnifiedConsole() {
  const { userRoles, persona } = useAuth();
  // The brand by tenant, now that the caller is known (and again when the
  // dev persona changes tenant).
  useBrandRefresh(persona);
  const ids = useMemo(() => enabledSections(userRoles), [userRoles]);
  // The open screen is remembered for this browser tab: any reload — a
  // deploy, an application that was removed, the developer's own F5 — used to
  // land on the first section's landing tab, the user Dashboards (owner,
  // 2026-11-13: "from the AI developer chat the app reloads to the user
  // dashboard screen").
  const [chosen, setChosen] = useState<string>(() => {
    try { return sessionStorage.getItem(OPEN_TAB_KEY) ?? ""; } catch { return ""; }
  });
  // Changing page asks first when the page holds unsaved work (leaveGuard).
  const setChosenTab = useCallback((t: string) => {
    setChosen(t);
    try { sessionStorage.setItem(OPEN_TAB_KEY, t); } catch { /* storage unavailable: the tab is not remembered */ }
  }, []);
  const setTab = useCallback((t: string) => { requestLeave(() => setChosenTab(t)); }, [setChosenTab]);
  // A link that names a page — a notification e-mail's "Open …: …/?open=workflow"
  // — opens it once the reader's sections are known, then leaves the address.
  useEffect(() => {
    if (ids.length === 0) return;
    const url = new URL(window.location.href);
    if (!url.searchParams.has("open")) return;
    const linked = linkedTab(url.search, ids);
    if (linked) setTab(linked);
    url.searchParams.delete("open");
    window.history.replaceState(window.history.state, "", url.pathname + url.search + url.hash);
  }, [ids, setTab]);
  const switches = useModelSwitches();
  // A remembered choice from a section the user (no longer) holds falls
  // back to the landing tab of their first section.
  const tab = resolveTab(chosen, ids);
  const input = (id: SectionId) => ({ enabled: ids.includes(id), tab, setTab, roles: userRoles });

  const candidates: (ConsoleSection | null)[] = [
    useBusinessSection(input("business")),
    useBusinessAdminSection(input("business-admin")),
    useDeveloperSection(input("developer")),
    useAdminSection({ ...input("tenant-admin"), scope: "tenant" }),
    useAdminSection({ ...input("platform-admin"), scope: "platform" }),
  ];
  const sections = candidates.filter((s): s is ConsoleSection => s !== null);
  // A link that names a resource — an AI Advisor notification's e-mail,
  // "…/?resource=advisor_insight&id=…" — opens it as clicking the
  // notification does, once a section can; the address keeps no trace of it.
  const [linkedResource, setLinkedResource] = useState<{ type: string; id: string } | null>(() => {
    const url = new URL(window.location.href);
    const type = url.searchParams.get("resource") ?? "";
    const id = url.searchParams.get("id") ?? "";
    if (url.searchParams.has("resource")) {
      url.searchParams.delete("resource");
      url.searchParams.delete("id");
      window.history.replaceState(window.history.state, "", url.pathname + url.search + url.hash);
    }
    return LINKED_RESOURCES.includes(type) && id ? { type, id } : null;
  });
  useEffect(() => {
    if (!linkedResource) return;
    // eslint-disable-next-line react-hooks/set-state-in-effect -- a link is followed once, as soon as a section can open it
    if (sections.some((s) => s.onNotificationNavigate?.(linkedResource.type, linkedResource.id))) setLinkedResource(null);
  }, [linkedResource, sections]);
  // The open model's date format, for every page — the inbox and history
  // too, not only dashboards (which provide their own model's).
  const { data: demo } = useDemo(undefined, { enabled: ids.some((id) => id === "business" || id === "business-admin" || id === "developer") });
  const owner = sections.find((s) => s.id === sectionOf(tab));
  const navGroups = sections.flatMap((s) => s.navGroups);

  // Shortcuts and the command search (target UI proposal of 2026-12-16):
  // the dashboards of the business section — the ones its roles open to the
  // person, as its Dashboards page lists them.
  const business = ids.includes("business");
  const dashboardsTab = tabId("business", "dashboards");
  const { data: me } = useQuery({ queryKey: ["me"], queryFn: api.getMe });
  const shortcuts = useShortcuts(business ? shortcutsUserKey(me) : null);
  const [searchOpen, setSearchOpen] = useState(false);
  // Read while the search is open only (the Dashboards page's own copy
  // serves it when cached): a query kept outside the page would outlive a
  // model switch, which reopens the page alone (modelSelection).
  const { data: dashboards = [] } = useQuery({ queryKey: ["user-dashboards"], queryFn: api.listUserDashboards, enabled: business && searchOpen });
  // Asked first, as any page change: the request waits for the answer.
  const openDashboard = (d: DashboardShortcut) => {
    requestLeave(() => {
      requestDashboard(d);
      setChosenTab(dashboardsTab);
    });
  };
  const shortcutGroups: NavGroup[] = [];
  if (business && shortcuts.favorites.length > 0) {
    shortcutGroups.push({ id: "shortcuts-favorites", label: "Favorites", items: shortcuts.favorites.map((d) => ({
      id: `favorite:${d.modelId}:${d.id}`, label: d.name, href: "#", icon: <Star size={16} />,
    })) });
  }
  // On the Dashboards page the first recent one is the one on screen
  // (DashboardsView records it): not listed again beside it.
  const onDashboards = pageTab(tab) === dashboardsTab;
  const recent = shortcuts.recent.slice(onDashboards ? 1 : 0).filter((d) => !shortcuts.isFavorite(d)).slice(0, 5);
  if (business && recent.length > 0) {
    shortcutGroups.push({ id: "shortcuts-recent", label: "Recent", items: recent.map((d) => ({
      id: `recent:${d.modelId}:${d.id}`, label: d.name, href: "#", icon: <Clock size={16} />,
    })) });
  }
  const onShortcutSelect = (item: NavItem) => {
    const [, modelId, id] = item.id.split(":");
    const d = [...shortcuts.favorites, ...shortcuts.recent].find((x) => x.modelId === modelId && x.id === id);
    if (d) openDashboard(d);
  };

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setSearchOpen((open) => !open);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);
  const commandItems: CommandItem[] = [
    ...(business ? (dashboards as DashboardDef[]).map((d) => ({
      id: `dashboard:${d.id}`, label: d.name, group: "Dashboards", keywords: (d.tags ?? []).join(" "),
      hint: shortcuts.favorites.some((f) => f.id === d.id) ? "Favorite" : undefined,
      icon: <LayoutDashboard size={15} />,
    })) : []),
    ...navGroups.flatMap((g) => g.items.filter((it) => !it.disabled).map((it) => ({
      id: `page:${it.id}`, label: it.label, group: g.label ?? "Pages", keywords: (it.aliases ?? []).join(" "), icon: it.icon,
    }))),
  ];
  const onCommand = (item: CommandItem) => {
    if (item.id.startsWith("page:")) {
      setTab(item.id.slice("page:".length));
      window.scrollTo({ top: 0 });
      return;
    }
    const d = (dashboards as DashboardDef[]).find((x) => `dashboard:${x.id}` === item.id);
    if (d && demo) openDashboard({ id: d.id, name: d.name, modelId: demo.model_id, modelName: "" });
  };
  const isMac = typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform);

  // A text widget's "page:" link opens a page of this sidebar, as clicking
  // it here would; one the reader's roles do not give them opens nothing.
  const openPage = (href: string) => {
    const target = parsePageLink(href);
    const id = target && resolvePageLink(target, navGroups);
    if (!id) return false;
    setTab(id);
    window.scrollTo({ top: 0 });
    return true;
  };

  return (
    <ConsolePageContext.Provider value={openPage}>
    <AppShell
      brand={<BrandMark markClassName="mvx-app-shell__mark" logoClassName="mvx-app-shell__brand-img" />}
      navGroups={navGroups}
      activeNavId={pageTab(tab)}
      onNavSelect={(item) => setTab(item.id)}
      shortcutGroups={shortcutGroups}
      onShortcutSelect={onShortcutSelect}
      sidebarTop={
        <button type="button" className="mvx-sidebar-search" onClick={() => setSearchOpen(true)}
          aria-label={isMac ? "Open search (⌘K)" : "Open search (Ctrl K)"} aria-keyshortcuts={isMac ? "Meta+K" : "Control+K"}
          title={isMac ? "Search anything (⌘K)" : "Search anything (Ctrl K)"}>
          <Search size={16} aria-hidden="true" />
          <span className="mvx-sidebar-search__label">Search anything</span>
          <kbd className="mvx-command-palette__kbd" aria-hidden="true">{isMac ? "⌘K" : "Ctrl K"}</kbd>
        </button>
      }
      utility={
        <>
          <NotificationCenter
            formatTime={(ts) => momentDateTime(ts, demo?.date_format ?? "")}
            onNavigate={(resourceType, resourceId) => {
              for (const s of sections) {
                if (s.onNotificationNavigate?.(resourceType, resourceId)) return;
              }
            }}
          />
          <UserMenu />
        </>
      }
      contextItems={owner?.contextItems ?? []}
      sidebarFooter={<PersonaSwitcher />}
    >
      <SecurityUpdateBanner />
      <PlanBanner />
      <SelectionReplacedBanner appId={demo?.app_id} modelId={demo?.model_id} />
      {/* A model switch opens the page again in the new model; the sidebar
          and header stay (consoles/business/modelSelection). */}
      <DateFormatContext.Provider value={demo?.date_format ?? ""}>
        <PageErrorBoundary key={`${tab}#${switches}`}>{owner?.render(tab)}</PageErrorBoundary>
      </DateFormatContext.Provider>
      <CommandPalette open={searchOpen} onClose={() => setSearchOpen(false)} items={commandItems} onSelect={onCommand} />
      <LeaveDialog />
    </AppShell>
    </ConsolePageContext.Provider>
  );
}
