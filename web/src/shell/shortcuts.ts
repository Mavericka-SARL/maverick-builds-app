import { useCallback, useSyncExternalStore } from "react";

/**
 * Favorite and recently opened dashboards, the sidebar's Shortcuts (target
 * UI proposal, docs/ui-vision: "favorites and recent work sit above the
 * permission-based role groups"). Kept in this browser, one list per person
 * and tenant — the proposal's first release; per-account storage is a later
 * decision. A dashboard is remembered by its id and model, with the names it
 * had when last seen: a shortcut to one since removed or no longer granted
 * opens nothing but a notice, as a dashboard link does.
 */
export interface DashboardShortcut {
  id: string;
  name: string;
  modelId: string;
  modelName: string;
}

interface Stored {
  favorites: DashboardShortcut[];
  recent: DashboardShortcut[];
}

const RECENT_KEPT = 8;
const EMPTY: Stored = { favorites: [], recent: [] };
const listeners = new Set<() => void>();
const cache = new Map<string, Stored>();

const storageKey = (userKey: string) => `mvx.shortcuts.${userKey}`;

function isShortcut(v: unknown): v is DashboardShortcut {
  const s = v as DashboardShortcut;
  return !!s && typeof s.id === "string" && typeof s.name === "string" && typeof s.modelId === "string" && typeof s.modelName === "string";
}

function read(userKey: string): Stored {
  const hit = cache.get(userKey);
  if (hit) return hit;
  let out = EMPTY;
  try {
    const parsed = JSON.parse(localStorage.getItem(storageKey(userKey)) ?? "null") as Partial<Stored> | null;
    if (parsed) {
      out = {
        favorites: Array.isArray(parsed.favorites) ? parsed.favorites.filter(isShortcut) : [],
        recent: Array.isArray(parsed.recent) ? parsed.recent.filter(isShortcut) : [],
      };
    }
  } catch {
    // Unreadable or blocked storage: no shortcuts, nothing breaks.
  }
  cache.set(userKey, out);
  return out;
}

function write(userKey: string, next: Stored) {
  cache.set(userKey, next);
  try {
    localStorage.setItem(storageKey(userKey), JSON.stringify(next));
  } catch {
    // Private-mode storage failures keep the change for this page only.
  }
  listeners.forEach((fn) => fn());
}

const same = (a: DashboardShortcut, b: DashboardShortcut) => a.id === b.id && a.modelId === b.modelId;

function subscribe(fn: () => void) {
  listeners.add(fn);
  // Another tab of this browser changed them.
  const onStorage = (e: StorageEvent) => {
    if (e.key?.startsWith("mvx.shortcuts.")) {
      cache.clear();
      fn();
    }
  };
  window.addEventListener("storage", onStorage);
  return () => {
    listeners.delete(fn);
    window.removeEventListener("storage", onStorage);
  };
}

/** The shortcuts of the person signed in (userKey null: not known yet — none). */
export function useShortcuts(userKey: string | null) {
  const stored = useSyncExternalStore(subscribe, () => (userKey ? read(userKey) : EMPTY), () => EMPTY);

  const isFavorite = useCallback((s: Pick<DashboardShortcut, "id" | "modelId">) =>
    stored.favorites.some((f) => f.id === s.id && f.modelId === s.modelId), [stored]);

  const toggleFavorite = useCallback((s: DashboardShortcut) => {
    if (!userKey) return;
    const cur = read(userKey);
    const on = cur.favorites.some((f) => same(f, s));
    write(userKey, { ...cur, favorites: on ? cur.favorites.filter((f) => !same(f, s)) : [...cur.favorites, s] });
  }, [userKey]);

  /** Records s as opened now; refreshes the names a favorite of it shows. */
  const recordRecent = useCallback((s: DashboardShortcut) => {
    if (!userKey) return;
    const cur = read(userKey);
    if (cur.recent[0] && same(cur.recent[0], s) && cur.recent[0].name === s.name && cur.recent[0].modelName === s.modelName) return;
    write(userKey, {
      favorites: cur.favorites.map((f) => (same(f, s) ? s : f)),
      recent: [s, ...cur.recent.filter((r) => !same(r, s))].slice(0, RECENT_KEPT),
    });
  }, [userKey]);

  return { favorites: stored.favorites, recent: stored.recent, isFavorite, toggleFavorite, recordRecent };
}

/** The key one person's shortcuts are kept under: tenant and user. */
export function shortcutsUserKey(me: { user_id?: string; customer_id?: string } | undefined): string | null {
  return me?.user_id ? `${me.customer_id ?? ""}:${me.user_id}` : null;
}
