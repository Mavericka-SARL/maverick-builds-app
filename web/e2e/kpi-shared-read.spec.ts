/**
 * A dashboard's figure cards over one selection share one read.
 *
 * Each KPI tile used to read its own metric's total: twelve cards over one
 * selection were twelve reads, each working out the selection alone — on the
 * Playground a page filling card by card (2026-11-28). Tiles asking at the
 * same moment for the same revision and selection now share one read naming
 * all their metrics (api.getGridTotals); a tile on another selection reads
 * apart. Each still shows its own figure, and the polls that follow are one
 * read too.
 *
 * Self-contained route mocks, like grid-read-revalidation.spec.ts.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const DASH_ID = "shared-read-dash";
const ids = ["m-a", "m-b", "m-c", "m-d"];
const metrics = [
  ...ids.map((id, i) => ({ id, name: id, label: `Figure ${i + 1}`, is_input: true, agg_rule: "sum", format: "number", format_decimals: 0, dimension_ids: ["d-region"] })),
];
const meta = {
  scenario: "Working", version: "draft", metrics, departments: [], cells: {}, totals: {},
  dimensions: [{ id: "d-region", name: "region", label: "Region", members: [{ code: "ALL", label: "All" }, { code: "EU", label: "Europe", parent_code: "ALL" }, { code: "US", label: "Americas", parent_code: "ALL" }] }],
  access_rules: { dim_members: {}, metrics: {} },
};
const tile = (id: string, metric: string, i: number, props: Record<string, unknown>) => ({
  id, widget_type: "metric_kpi", ref_id: metric, content: null, sort_order: i, pos_x: (i % 3) * 320, pos_y: Math.floor(i / 3) * 160,
  size_w: 300, size_h: 140, widget_props: props,
});
const dashboard = {
  id: DASH_ID, name: "Shared read dashboard", tags: [],
  widgets: [
    ...ids.map((m, i) => tile(`w-${m}`, m, i, { kpi_context_mode: "pin", kpi_scope: { dimension_id: "d-region", member_code: "EU" } })),
    tile("w-us", "m-a", 4, { kpi_context_mode: "pin", kpi_scope: { dimension_id: "d-region", member_code: "US" } }),
  ],
};
const valueOf = (metric: string, region: string) => (ids.indexOf(metric) + 1) * 1000 + (region === "US" ? 5 : 0);

test("figure cards over one selection share one read, each showing its own figure", async ({ page }) => {
  const totalsReads: { metrics: string[]; region: string }[] = [];
  await mockApi(page);
  await page.route("**/api/dashboards", (route) => route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify([dashboard]) }));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(dashboard) }));
  await page.route("**/api/grid*", (route) => {
    const url = new URL(route.request().url());
    if (url.searchParams.get("totals_only") !== "1") {
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(meta) });
    }
    const asked = (url.searchParams.get("metric_ids") ?? "").split(",").filter(Boolean);
    const region = (JSON.parse(url.searchParams.get("scope") ?? "{}") as Record<string, string>)["d-region"] ?? "";
    totalsReads.push({ metrics: asked, region });
    const totals = Object.fromEntries(asked.map((m) => [m, valueOf(m, region)]));
    return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ ...meta, metrics: [], dimensions: [], totals }) });
  });
  await loadAs(page, "dept_head");
  await expect(page.getByText("Shared read dashboard")).toBeVisible({ timeout: 15_000 });

  // Each card its own figure: Figure 1..4 on Europe, Figure 1 on the Americas.
  const values = page.locator(".mvx-kpi__value");
  await expect(values).toHaveCount(5);
  await expect(values.nth(0)).toHaveText("1,000");
  await expect(values.nth(1)).toHaveText("2,000");
  await expect(values.nth(2)).toHaveText("3,000");
  await expect(values.nth(3)).toHaveText("4,000");
  await expect(values.nth(4)).toHaveText("1,005");

  // The first reads: one for Europe naming all four, one for the Americas.
  const europe = totalsReads.filter((r) => r.region === "EU");
  const americas = totalsReads.filter((r) => r.region === "US");
  expect(europe[0].metrics).toEqual([...ids].sort());
  expect(americas[0].metrics).toEqual(["m-a"]);
  expect(europe.every((r) => r.metrics.length === 4)).toBe(true);

  // The polls that follow stay one read per selection: after two more
  // cycles, Europe's reads match the Americas', not four times them.
  const seen = totalsReads.length;
  await expect.poll(() => totalsReads.length, { timeout: 10_000 }).toBeGreaterThanOrEqual(seen + 4);
  const eu = totalsReads.filter((r) => r.region === "EU").length;
  const us = totalsReads.filter((r) => r.region === "US").length;
  expect(eu).toBeLessThanOrEqual(us + 1);
});
