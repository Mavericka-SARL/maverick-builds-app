/**
 * A dashboard to open, asked for from outside the Dashboards view — the
 * sidebar's Shortcuts and the command search (Ctrl/Cmd K). The asker opens
 * the Dashboards page; the view, once mounted (or at once, if it already
 * is), takes the request and opens the dashboard: by id in the model open
 * now, through a dashboard link (dashboardLinks) in another one.
 */
export interface DashboardRequest {
  id: string;
  name: string;
  modelId: string;
  modelName: string;
  /** Members to choose on opening, by dimension id (a notification's finding). */
  filters?: Record<string, string>;
}

let pending: DashboardRequest | null = null;
const listeners = new Set<() => void>();

export function requestDashboard(r: DashboardRequest) {
  pending = r;
  listeners.forEach((fn) => fn());
}

/** The request waiting, which is then forgotten; null when there is none. */
export function takeDashboardRequest(): DashboardRequest | null {
  const r = pending;
  pending = null;
  return r;
}

/** Calls fn whenever a request is made; returns the unsubscribe. */
export function onDashboardRequest(fn: () => void): () => void {
  listeners.add(fn);
  return () => { listeners.delete(fn); };
}
