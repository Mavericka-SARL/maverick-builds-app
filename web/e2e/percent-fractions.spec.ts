/**
 * A model holding percentages as fractions (0.25 is 25%; owner decision
 * 2026-12-13, migration 208): what people see and type stays in percent —
 * a grid cell shows 25% and a typed 30 is saved as 0.3, and a developer's
 * rule thresholds (accepted values, highlights, closed cells) read and take
 * percents while they are stored as the cells are.
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const json = (body: unknown, status = 200) => ({ status, contentType: "application/json", body: JSON.stringify(body) });

const growth = {
  id: "m-g", name: "growth", label: "Growth", is_input: true, agg_rule: "average", format: "percentage", format_decimals: 0,
  format_currency: "", percent_fraction: true, depends_on: [], depended_by: [],
  input_rules: { min: 0, max: 1 },
  highlight_rules: [{ op: ">", value: 0.5, tone: "negative" }],
  closed_when: [{ metric: "share_pct", op: ">=", value: 0.9 }],
};
const share = {
  id: "m-s", name: "share_pct", label: "Share", is_input: false, formula: "growth", agg_rule: "formula", format: "percentage",
  format_decimals: 0, format_currency: "", percent_fraction: true, depends_on: ["growth"], depended_by: [],
};

test("a developer's thresholds on a fraction percentage read and take percents", async ({ page }) => {
  const patches: Record<string, unknown>[] = [];
  await mockApi(page);
  await page.route("**/api/developer/model*", (route) =>
    route.fulfill(json({ app_name: "Planning", model_name: "Fractions", model_id: "model-1", percent_mode: "fractions", metrics: [growth, share] })));
  await page.route("**/api/developer/metrics/m-g*", (route) => {
    if (route.request().method() !== "PATCH") return route.fallback();
    patches.push(route.request().postDataJSON());
    return route.fulfill(json({ status: "ok" }));
  });
  await loadAs(page, "developer");
  await page.getByRole("button", { name: "Metrics", exact: true }).click();
  await page.getByRole("button", { name: "Edit metric growth" }).click();

  await expect(page.getByLabel("Lowest accepted value")).toHaveValue("0");
  await expect(page.getByLabel("Highest accepted value")).toHaveValue("100");
  await expect(page.getByLabel("Value", { exact: true })).toHaveValue("50");
  await expect(page.getByLabel("Closed rule 1 value")).toHaveValue("90");

  await page.getByLabel("Highest accepted value").fill("80");
  await page.getByLabel("Value", { exact: true }).fill("40");
  await page.getByLabel("Closed rule 1 value").fill("95");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => patches.length).toBe(1);
  expect(patches[0].input_rules).toEqual({ min: 0, max: 0.8 });
  expect((patches[0].highlight_rules as { value: number }[])[0].value).toBeCloseTo(0.4, 10);
  expect((patches[0].closed_when as { value: number }[])[0].value).toBeCloseTo(0.95, 10);
});

const DASH_ID = "pct-dash";
const gridData = {
  scenario: "Working", version: "draft", percent_fractions: true,
  metrics: [{ ...growth, highlight_rules: [], closed_when: [], input_rules: undefined }],
  dimensions: [{ id: "product", name: "Product", members: [{ id: "SNACKS", code: "SNACKS", label: "Snacks" }] }],
  departments: [],
  cells: { "m-g:SNACKS": 0.25 },
  totals: { "m-g": 0.25 },
  access_rules: { dim_members: {}, metrics: {} },
};
const dashboard = {
  id: DASH_ID, name: "Growth", tags: [],
  widgets: [{
    id: "w-grid", widget_type: "grid", ref_id: "pct-grid", content: null, sort_order: 0, pos_x: 0, pos_y: 0, size_w: 600, size_h: 300,
    widget_props: { default_view: { rows: ["product"], cols: ["__metrics__"], context: [] } },
  }],
};

test("a grid shows a fraction as a percent and saves a typed percent as a fraction", async ({ page }) => {
  const writes: Record<string, unknown>[] = [];
  await mockApi(page);
  await page.route("**/api/dashboards", (route) => route.fulfill(json([dashboard])));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill(json(dashboard)));
  await page.route("**/api/grid*", (route) => route.fulfill(json(gridData)));
  await page.route("**/api/cells", (route) => {
    writes.push(route.request().postDataJSON());
    return route.fulfill(json({ status: "ok" }));
  });
  await loadAs(page, "dept_head");

  const input = page.locator("table").first().locator("tbody tr", { has: page.locator("td", { hasText: /^Snacks$/ }) }).locator("input").first();
  await expect(input).toHaveValue("25%", { timeout: 15_000 });
  await input.fill("30");
  await input.press("Enter");
  await expect.poll(() => writes.length).toBe(1);
  expect(writes[0].value).toBeCloseTo(0.3, 10);
});

const KPI_DASH = "pct-kpi-dash";
const kpiDashboard = {
  id: KPI_DASH, name: "Growth board", tags: [],
  widgets: [
    { id: "w-kpi", widget_type: "metric_kpi", ref_id: "m-g", content: null, sort_order: 0, pos_x: 0, pos_y: 0, size_w: 300, size_h: 140,
      widget_props: { kpi_context_mode: "total" } },
    { id: "w-chart", widget_type: "chart", ref_id: "pct-grid", content: null, sort_order: 1, pos_x: 0, pos_y: 160, size_w: 600, size_h: 360,
      widget_props: { chart: { chart_type: "bar", dimension_id: "product", metric_ids: ["m-g"], value_format: "percent" } } },
  ],
};
const chartPayload = {
  chart_type: "bar", as_of: "2026-12-13T00:00:00Z",
  categories: [{ key: "SNACKS", label: "Snacks" }, { key: "DRINKS", label: "Drinks" }],
  series: [{ metric_id: "m-g", label: "Growth", values: [0.25, 0.5], format: "percentage", format_decimals: 0, format_currency: "", percent_fraction: true }],
  context_dims: [], context: {},
};

test("a KPI tile and a chart show a fraction as a percent", async ({ page }) => {
  await mockApi(page);
  await page.route("**/api/dashboards", (route) => route.fulfill(json([kpiDashboard])));
  await page.route(`**/api/dashboards/${KPI_DASH}`, (route) => route.fulfill(json(kpiDashboard)));
  await page.route("**/api/grid*", (route) => route.fulfill(json(gridData)));
  await page.route("**/api/dashboard-widgets/w-chart/chart-data", (route) => route.fulfill(json(chartPayload)));
  await loadAs(page, "dept_head");

  await expect(page.locator(".mvx-kpi__value")).toHaveText("25%", { timeout: 15_000 });
  const chart = page.locator(".recharts-wrapper").first();
  await expect(chart).toBeVisible({ timeout: 15_000 });
  const ticks = chart.locator(".recharts-cartesian-axis-tick-value");
  await expect(ticks.filter({ hasText: /^50%$/ }).first()).toBeVisible();
  await expect(ticks.filter({ hasText: /^0\.5%$/ })).toHaveCount(0);
});
