/**
 * A wide consolidation matrix fits its widget (O051): 11 layer columns of an
 * account grid with a 160 px label column in a full-width (1,180 px) widget
 * overflowed by more than 100 px, its header labels on one line; they now wrap
 * at spaces. One-word names such as "Intercompany" set the floor, and fonts
 * differ between machines, so the case keeps some room (CI's fonts are wider). Header labels wrap at their spaces before the columns overflow, so
 * the last column — the one a reader opens the matrix for — is in view.
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const DASH_ID = "matrix-dash";
const member = (code: string, label: string) => ({ id: code, code, label });
const accounts = Array.from({ length: 12 }, (_, i) => member(`A${i + 1}`, `Account ${i + 1} — operating line`));
const layers = ["Parent TB", "Sub A TB", "Sub B TB", "Sub C TB", "Aggregated TB", "Intercompany", "Inventory UP", "Investment elim.", "NCI", "Adjustments", "Consolidated"]
  .map((l, i) => member(`L${i + 1}`, l));
const gridData = {
  scenario: "Working",
  version: "draft",
  metrics: [{ id: "m-amt", name: "amount", label: "Amount", is_input: true, agg_rule: "sum", format: "number", format_decimals: 0 }],
  dimensions: [{ id: "account", name: "Account", members: accounts }, { id: "layer", name: "Layer", members: layers }],
  departments: [],
  cells: Object.fromEntries(accounts.flatMap((a, ai) => layers.map((l, li) => [`m-amt:${a.code}:${l.code}`, 10_000 + ai * 1_234 + li * 56]))),
  totals: {},
  access_rules: { dim_members: {}, metrics: {} },
};
const dashboard = {
  id: DASH_ID, name: "Consolidation", tags: [],
  widgets: [{
    id: "w-matrix", widget_type: "grid", ref_id: "matrix-grid", content: null, sort_order: 0, pos_x: 0, pos_y: 0, size_w: 1180, size_h: 700,
    widget_props: { label_width: 160, default_view: { rows: ["account"], cols: ["layer"], context: ["__metrics__"] } },
  }],
};

async function mockDashboard(page: Page) {
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/dashboards", (route) => route.fulfill(json([dashboard])));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill(json(dashboard)));
  await page.route("**/api/grid*", (route) => route.fulfill(json(gridData)));
}

test("a 12-column matrix in a full-width widget shows its last column", async ({ page }) => {
  await page.setViewportSize({ width: 1600, height: 1000 });
  await mockApi(page);
  await mockDashboard(page);
  await loadAs(page, "dept_head");
  const table = page.locator(".mvx-dash-cell").first().locator("table.mvx-grid-frozen");
  await expect(table.locator("th", { hasText: "Consolidated" })).toHaveCount(1, { timeout: 15_000 });
  const fit = await table.evaluate((t: HTMLTableElement) => {
    let box: HTMLElement | null = t.parentElement;
    while (box && getComputedStyle(box).overflowX === "visible") box = box.parentElement;
    const last = [...t.querySelectorAll("thead th")].pop() as HTMLElement;
    const words = [...t.querySelectorAll("thead th")].every(th => th.getBoundingClientRect().width + 1 >= (th.querySelector("span") ?? th).scrollWidth);
    return { sideways: box ? box.scrollWidth - box.clientWidth : -1, lastRight: last.getBoundingClientRect().right, boxRight: box?.getBoundingClientRect().right ?? 0, words };
  });
  expect(fit.sideways).toBeLessThanOrEqual(1);
  expect(fit.lastRight).toBeLessThanOrEqual(fit.boxRight + 1);
  // Wrapped at spaces, never inside a word.
  expect(fit.words).toBe(true);
  await expect(table.locator("thead th", { hasText: "Aggregated TB" })).toHaveText("Aggregated TB");
});

test("a few columns with room keep their headers on one line", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 });
  await mockApi(page);
  const few = { ...dashboard, widgets: [{ ...dashboard.widgets[0], size_w: 1100 }] };
  const fewData = { ...gridData, dimensions: [gridData.dimensions[0], { ...gridData.dimensions[1], members: layers.slice(0, 4) }] };
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/dashboards", (route) => route.fulfill(json([few])));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill(json(few)));
  await page.route("**/api/grid*", (route) => route.fulfill(json(fewData)));
  await loadAs(page, "dept_head");
  const header = page.locator(".mvx-dash-cell").first().locator("thead th", { hasText: "Sub C TB" });
  await expect(header).toHaveCount(1, { timeout: 15_000 });
  const lines = await header.evaluate((th) => Math.round(th.getBoundingClientRect().height));
  const one = await page.locator(".mvx-dash-cell").first().locator("thead th", { hasText: "Parent TB" }).evaluate((th) => Math.round(th.getBoundingClientRect().height));
  expect(lines).toBe(one);
  expect(lines).toBeLessThan(40);
});
