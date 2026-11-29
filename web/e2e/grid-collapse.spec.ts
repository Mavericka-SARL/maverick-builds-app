/**
 * A grid widget whose context selects a member with members under it ("All
 * projects") asks the server to add that dimension up (collapse=), and reads
 * the server's one cell at the member where it would have added the leaves
 * under it (GridData.collapsed) — the same figures either way (2026-11-29).
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const DASH_ID = "collapse-dash";
const member = (code: string, label: string, parent_code?: string) => ({ id: code, code, label, ...(parent_code ? { parent_code } : {}) });

const base = {
  scenario: "Working", version: "draft",
  metrics: [{ id: "m-rev", name: "revenue", label: "Revenue", is_input: true, agg_rule: "sum", format: "number", format_decimals: 0 }],
  dimensions: [
    { id: "month", name: "Month", members: [member("M1", "Month 1"), member("M2", "Month 2")] },
    { id: "project", name: "Project", members: [member("ALL", "All projects"), member("P1", "Alpha", "ALL"), member("P2", "Bravo", "ALL")] },
  ],
  departments: [], totals: {}, access_rules: { dim_members: {}, metrics: {} },
};
// The leaves, as a read without collapse sends them, and the server's sums at ALL.
const leaves = { "m-rev:M1:P1": 10, "m-rev:M1:P2": 20, "m-rev:M2:P1": 30, "m-rev:M2:P2": 40 };
const added = { "m-rev:M1:ALL": 30, "m-rev:M2:ALL": 70 };

const dashboard = {
  id: DASH_ID, name: "Collapse Dashboard", tags: [],
  widgets: [{
    id: "w-c", widget_type: "grid", ref_id: "c-grid", content: null, sort_order: 0, pos_x: 0, pos_y: 0, size_w: 900, size_h: 300,
    widget_props: { hide_search: true, sync_context: false,
      default_view: { rows: ["month"], cols: ["__metrics__"], context: ["project"], filter_sel: { project: "ALL" } } },
  }],
};

async function mockDashboard(page: Page, collapse: boolean, reads: URLSearchParams[]) {
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/dashboards", (route) => route.fulfill(json([dashboard])));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill(json(dashboard)));
  await page.route("**/api/grid*", (route) => {
    const q = new URL(route.request().url()).searchParams;
    if (q.get("fields") !== "cells") return route.fulfill(json({ ...base, cells: {} }));
    reads.push(q);
    return route.fulfill(json(collapse
      ? { ...base, cells: added, collapsed: { project: { code: "ALL", metric_ids: ["m-rev"] } } }
      : { ...base, cells: leaves }));
  });
}

for (const collapse of [true, false]) {
  test(`a context at "All projects" shows the same figures ${collapse ? "from the server's sums" : "from the leaves"}`, async ({ page }) => {
    const reads: URLSearchParams[] = [];
    await mockApi(page);
    await mockDashboard(page, collapse, reads);
    await loadAs(page, "dept_head");
    const grid = page.locator(".mvx-dash-cell").first();
    await expect(grid.locator("tbody tr")).toHaveText([/Month 1\s*30/, /Month 2\s*70/, /Total\s*100/], { timeout: 15_000 });
    // Under "All projects" a figure is a total, never typed into: clicking it opens no input.
    const cell = grid.locator("tbody tr").first().locator("td").nth(1);
    await expect(cell).toHaveClass(/mvx-cell--agg/);
    await cell.click();
    await expect(grid.locator("tbody input")).toHaveCount(0);
    const asked = reads.find(q => q.get("scope"));
    expect(asked?.get("scope")).toBe(JSON.stringify({ project: "ALL" }));
    expect(asked?.get("collapse")).toBe("project");
  });
}
