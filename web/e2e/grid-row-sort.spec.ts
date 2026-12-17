/**
 * A grid widget's rows in the order of one metric's figure (owner request,
 * 2026-11-29: "Top 10 projects requiring attention" listed Rank 9, 5, 3, 1 …
 * in member order). widget_props.row_sort = {metric_id, desc}:
 *  - smallest first, a row with no figure last;
 *  - by a metric the widget does not show, which is then read too;
 *  - largest first, rows under a parent among themselves, the parents by
 *    their own totals;
 *  - a text metric alphabetically.
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect, type Page, type Locator } from "@playwright/test";
import { mockApi, loadAs, acceptLiveEdits } from "./mocks";

const DASH_ID = "sort-dash";

const member = (code: string, label: string, parent_code?: string) => ({ id: code, code, label, ...(parent_code ? { parent_code } : {}) });
const metric = (id: string, label: string, format = "number") =>
  ({ id, name: label.toLowerCase(), label, is_input: true, agg_rule: "sum", format, format_decimals: 0 });

// Five projects: Rank 3, 1, (none), 2, 4 in member order.
const projects = [member("P1", "Alpha"), member("P2", "Bravo"), member("P3", "Charlie"), member("P4", "Delta"), member("P5", "Echo")];
const rank: Record<string, number> = { P1: 3, P2: 1, P4: 2, P5: 4 };
const eac: Record<string, number> = { P1: 500, P2: 900, P3: 100, P4: 300, P5: 700 };
const why: Record<string, string> = { P1: "Overspend", P2: "Late", P3: "Funding gap", P4: "Risks", P5: "Approved" };
const flatData = {
  scenario: "Working", version: "draft",
  metrics: [metric("m-rank", "Rank"), metric("m-eac", "EAC"), metric("m-why", "Why", "text")],
  dimensions: [{ id: "project", name: "Project", members: projects }],
  departments: [],
  cells: Object.fromEntries([
    ...Object.entries(rank).map(([p, v]) => [`m-rank:${p}`, v]),
    ...Object.entries(eac).map(([p, v]) => [`m-eac:${p}`, v]),
  ]),
  texts: Object.fromEntries(Object.entries(why).map(([p, t]) => [`m-why:${p}`, t])),
  totals: {},
  access_rules: { dim_members: {}, metrics: {} },
};

// Two regions over the projects: North (Alpha 500, Bravo 900) = 1,400;
// South (Charlie 100, Delta 300, Echo 700) = 1,100.
const regional = [
  member("N", "North"), member("P1", "Alpha", "N"), member("P2", "Bravo", "N"),
  member("S", "South"), member("P3", "Charlie", "S"), member("P4", "Delta", "S"), member("P5", "Echo", "S"),
];
const treeData = { ...flatData, metrics: [metric("m-eac", "EAC")], dimensions: [{ id: "project", name: "Project", members: regional }],
  cells: Object.fromEntries(Object.entries(eac).map(([p, v]) => [`m-eac:${p}`, v])), texts: {} };

const view = { rows: ["project"], cols: ["__metrics__"], context: [] };
const widget = (id: string, ref: string, pos_y: number, props: Record<string, unknown>) => ({
  id, widget_type: "grid", ref_id: ref, content: null, sort_order: pos_y, pos_x: 0, pos_y, size_w: 900, size_h: 280,
  widget_props: { hide_search: true, default_view: view, ...props },
});
const dashboard = {
  id: DASH_ID, name: "Sorted Dashboard", tags: [],
  widgets: [
    widget("w-rank", "flat-grid", 0, { metric_ids: ["m-rank", "m-eac"], row_sort: { metric_id: "m-rank" } }),
    widget("w-hidden", "flat-grid", 300, { metric_ids: ["m-rank"], row_sort: { metric_id: "m-eac", desc: true } }),
    widget("w-tree", "tree-grid", 600, { row_sort: { metric_id: "m-eac", desc: true } }),
    widget("w-text", "flat-grid", 900, { metric_ids: ["m-why"], row_sort: { metric_id: "m-why" } }),
  ],
};

async function mockDashboard(page: Page, reads: string[]) {
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/dashboards", (route) => route.fulfill(json([dashboard])));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill(json(dashboard)));
  await page.route("**/api/grid*", (route) => {
    const url = new URL(route.request().url());
    reads.push(url.search);
    return route.fulfill(json(url.searchParams.get("grid_def_id") === "tree-grid" ? treeData : flatData));
  });
}

const rowLabels = (cell: Locator) => cell.locator("tbody tr td:first-child");

test("a grid widget's rows follow one metric's figure, either way, blanks last", async ({ page }) => {
  const reads: string[] = [];
  await mockApi(page);
  await mockDashboard(page, reads);
  await loadAs(page, "dept_head");
  await expect(page.getByText("Sorted Dashboard")).toBeVisible({ timeout: 15_000 });
  const cells = page.locator(".mvx-dash-cell");

  // Rank, smallest first; Charlie has none and comes last (the Total row after it).
  await expect(rowLabels(cells.nth(0))).toHaveText(["Bravo", "Delta", "Alpha", "Echo", "Charlie", "Total"]);

  // By EAC, largest first, though the widget shows only Rank — EAC is read too.
  await expect(rowLabels(cells.nth(1))).toHaveText(["Bravo", "Echo", "Alpha", "Delta", "Charlie", "Total"]);
  expect(reads.some(q => /metric_ids=[^&]*m-eac/.test(decodeURIComponent(q)) && q.includes("fields=cells"))).toBe(true);

  // Under parents: North (1,400) above South (1,100); each region's projects by EAC, largest first.
  await expect(rowLabels(cells.nth(2))).toHaveText(["North", "└Bravo", "└Alpha", "South", "└Echo", "└Delta", "└Charlie"]);

  // A text metric: alphabetically.
  await expect(rowLabels(cells.nth(3))).toHaveText(["Echo", "Charlie", "Bravo", "Alpha", "Delta", "Total"]);
});

// The developer sets it in the dashboard designer: Sort rows by and the
// direction, saved with the widget's other settings.
test("the designer sets a grid widget's row order and saves it", async ({ page }) => {
  const REV = { id: "rev-live", name: "Live", created_at: "2026-08-01T00:00:00Z" };
  const design = [{ id: "dash-1", name: "Sort Design", tags: [], folder_id: null, widgets: [{
    ...widget("w-g", "flat-grid", 0, { metric_ids: ["m-rank", "m-eac"] }), title: "Attention", show_title: true, col_start: 1, col_span: 12,
  }] }];
  const sent: { method: string; path: string; body: unknown }[] = [];
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await mockApi(page);
  await page.route("**/api/developer/revisions*", (route) => route.fulfill(json([{ ...REV, is_active: true }])));
  await acceptLiveEdits(page, REV.id);
  await page.route("**/api/developer/folders*", (route) => route.fulfill(json([])));
  await page.route("**/api/grid*", (route) => route.fulfill(json(flatData)));
  await page.route((url) => url.pathname.startsWith("/api/developer/dashboards"), (route) => {
    const req = route.request();
    if (req.method() !== "GET") {
      sent.push({ method: req.method(), path: new URL(req.url()).pathname, body: req.postDataJSON() });
      return route.fulfill(json({ status: "ok" }));
    }
    return route.fulfill(json(design));
  });
  await loadAs(page, "developer");
  await page.getByRole("button", { name: "Dashboards", exact: true }).click();
  const row = page.getByRole("button", { name: "Sort Design", exact: true }).locator("xpath=ancestor::div[contains(@class,'mvx-admin-object')][1]");
  await row.getByRole("button", { name: "Design", exact: true }).click();
  await page.locator(".mvx-canvas-widget").first().click({ timeout: 15_000 });

  await page.getByLabel("Sort rows by").selectOption({ label: "Rank" });
  await page.getByLabel("Sort direction").selectOption("desc");
  await page.getByRole("button", { name: "Save changes", exact: true }).click();
  await expect.poll(() => sent.length).toBe(1);
  expect(sent[0]).toMatchObject({ method: "PATCH", path: "/api/developer/dashboards/dash-1/widgets/w-g",
    body: { widget_props: { metric_ids: ["m-rank", "m-eac"], row_sort: { metric_id: "m-rank", desc: true } } } });
});
