import { test as base, expect, type APIRequestContext, type Page, type TestInfo } from "@playwright/test";
import { readFileSync } from "node:fs";
import type { GridCells } from "./contracts";

const statePath = process.env.UAT_KIT_STATE;
if (!statePath) throw new Error("Set UAT_KIT_STATE to the running review kit's check/state.json (see docs/uat/ADVISOR_FORECASTING.md).");
// The state contains only the demonstration model's identifiers and fixtures.
// No service token, local.env or AI credential is read by this suite.
export const S = JSON.parse(readFileSync(statePath, "utf8"));
export const gateway = process.env.UAT_GATEWAY_URL || "http://localhost:8151";
export const forecastBase = `/api/dashboard-widgets/${S.stage3.widget}/forecast`;
export const optWidgets = S.stage5.optimisation_widgets;
export const optBase = (id = optWidgets.highs) => `/api/dashboard-widgets/${id}/optimisation`;
export const libraryPath = `/api/forecasting/library?model_id=${S.model_id}`;

export class Actor {
  constructor(readonly request: APIRequestContext, readonly handle = "anna.de") {}
  async raw(method: string, path: string, data?: unknown) {
    const response = await this.request.fetch(gateway + path, {
      method, data, timeout: 60_000,
      headers: { "X-Dev-User": S.users[this.handle].persona, "X-App-Id": S.app_id, "X-Model-Id": S.model_id },
    });
    const text = await response.text();
    let body;
    try { body = JSON.parse(text); } catch { body = text; }
    return { status: response.status(), body };
  }
  async call(method: string, path: string, data?: unknown) {
    const r = await this.raw(method, path, data);
    expect(r.status, `${this.handle}: ${method} ${path}: ${JSON.stringify(r.body).slice(0, 800)}`).toBeLessThan(300);
    return r.body;
  }
  async job(basePath: string, input: unknown) {
    const started = await this.call("POST", basePath + "/runs", input);
    let job = started;
    await expect.poll(async () => {
      job = await this.call("GET", `${basePath}/runs/${started.id}`);
      return job.status;
    }, { timeout: 150_000, intervals: [300, 600, 1000, 2000] }).toMatch(/^(succeeded|failed|cancelled)$/);
    expect(job.status, JSON.stringify(job)).toBe("succeeded");
    return job;
  }
  async grid(metricIds: string[], gridId = S.stage3.plan_grid) {
    return this.call("GET", `/api/grid?grid_def_id=${gridId}&fields=cells&metric_ids=${metricIds.join(",")}`);
  }
  async write(cells: unknown[]) {
    return this.call("POST", "/api/cells/batch", { model_id: S.model_id, revision_id: S.revision_id, cells });
  }
}

export function cellValue(grid: GridCells, metric: string, dims: Record<string, string>) {
  const wanted = Object.values(dims);
  const found = Object.entries(grid.cells ?? {}).find(([k]) => {
    const parts = k.split(":");
    return parts[0] === metric && parts.length === wanted.length + 1 && wanted.every(v => parts.slice(1).includes(v));
  });
  return found?.[1] as number | undefined;
}

// Save tests restore precisely the cells they can write, including blanks.
// Keep a recovery attachment before the first write, even on assertion failure.
export async function protectCells(actor: Actor, cells: { metric_id: string; dim_codes: Record<string, string> }[], info: TestInfo) {
  const unique = [...new Map(cells.map(c => [JSON.stringify([c.metric_id, Object.entries(c.dim_codes).sort()]), c])).values()];
  const grid = await actor.grid([...new Set(unique.map(c => c.metric_id))]);
  const restore = unique.map(c => {
    const value = cellValue(grid, c.metric_id, c.dim_codes);
    return value === undefined || value === null ? { ...c, clear: true } : { ...c, value };
  });
  await info.attach("original-cells.json", { body: JSON.stringify(restore, null, 2), contentType: "application/json" });
  return async () => {
    await actor.write(restore);
    const after = await actor.grid([...new Set(unique.map(c => c.metric_id))]);
    for (const c of restore) expect(cellValue(after, c.metric_id, c.dim_codes) ?? null).toBe("value" in c ? c.value : null);
  };
}

export async function login(page: Page, handle = "anna.de", modelId = S.model_id) {
  await page.addInitScript(({ persona, app, model }) => {
    localStorage.setItem("dev_persona", persona);
    localStorage.setItem("selected_app_id", app);
    localStorage.setItem("selected_model_id", model);
  }, { persona: S.users[handle].persona, app: S.app_id, model: modelId });
  await page.goto("/");
  await expect(page.getByRole("navigation", { name: "Primary" })).toBeVisible();
  await expect(page.getByRole("button", { name: `Account: ${S.users[handle].name}`, exact: true })).toBeVisible();
  // The developer console resolves its working revision during startup;
  // navigating before that completes can return to the Models page.
  if (handle === "dana.dev") await expect(page.getByText(/Working in revision:/)).toBeVisible();
}

export async function openDashboard(page: Page, name: string) {
  await page.getByText(name, { exact: true }).filter({ visible: true }).first().click();
}

export async function shot(page: Page, info: TestInfo, name: string) {
  await info.attach(name, { body: await page.screenshot({ fullPage: true }), contentType: "image/png" });
}

export const test = base.extend<{ anna: Actor; dana: Actor }>({
  anna: async ({ request }, run) => { await run(new Actor(request)); },
  dana: async ({ request }, run) => { await run(new Actor(request, "dana.dev")); },
});
const browserErrors = new WeakMap<Page, string[]>();
// Every browser scenario also fails on uncaught client-side exceptions.
test.beforeEach(async ({ page }) => {
  const errors: string[] = [];
  page.on("pageerror", error => errors.push(error.message));
  browserErrors.set(page, errors);
});
test.afterEach(async ({ page }, info) => {
  const errors = browserErrors.get(page) ?? [];
  if (errors.length) await info.attach("browser-errors.json", { body: JSON.stringify(errors), contentType: "application/json" });
  expect(errors, "Uncaught browser exceptions").toEqual([]);
});
export { expect };
