/**
 * A grid by a grouping of a grouping (priorities ← objectives.priority ←
 * outputs.objective) showing a metric entered on outputs: each priority's
 * row adds up its own outputs, as the engine's rollup relates the chain
 * (2026-12-12). Only a direct grouping related before, so each row showed
 * no value of its own.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const DASH_ID = "chain-dash";
const out = { id: "out", name: "Outputs", display_level: null, members: [
  { id: "o1", code: "O1", label: "Output 1", properties: { objective: "OB1" } },
  { id: "o2", code: "O2", label: "Output 2", properties: { objective: "OB1" } },
  { id: "o3", code: "O3", label: "Output 3", properties: { Objective: "OB2" } },
  { id: "o4", code: "O4", label: "Output 4", properties: { objective: "OB3" } },
] };
const obj = { id: "obj", name: "Objectives", display_level: null, source_dimension_id: "out", source_property: "objective", members: [
  { id: "ob1", code: "OB1", label: "Objective 1", properties: { priority: "P1" } },
  { id: "ob2", code: "OB2", label: "Objective 2", properties: { priority: "P1" } },
  { id: "ob3", code: "OB3", label: "Objective 3", properties: { priority: "P2" } },
] };
const pri = { id: "pri", name: "Priorities", display_level: null, source_dimension_id: "obj", source_property: "priority", members: [
  { id: "p1", code: "P1", label: "First priority" },
  { id: "p2", code: "P2", label: "Second priority" },
] };
const metric = { id: "m-eff", name: "effort", label: "Effort", is_input: true, agg_rule: "sum", format: "number", format_decimals: 0, dimension_ids: ["out"] };
const grid = {
  scenario: "Working", version: "draft", metrics: [metric], all_metrics: [metric], dimensions: [pri], all_dimensions: [out, obj, pri],
  departments: [], cells: { "m-eff:O1": 10, "m-eff:O2": 20, "m-eff:O3": 300, "m-eff:O4": 4000 }, totals: {},
  access_rules: { dim_members: {}, metrics: {} },
};
const dashboard = { id: DASH_ID, name: "Priorities", tags: [], widgets: [
  { id: "w-pri", widget_type: "grid", ref_id: "grid-pri", content: null, sort_order: 0, pos_x: 0, pos_y: 0, size_w: 600, size_h: 260,
    widget_props: { default_view: { rows: ["pri"], cols: ["__metrics__"], context: [] } } },
] };

test("a grid by a grouping of a grouping adds up each group's own members", async ({ page }) => {
  await mockApi(page);
  await page.route("**/api/dashboards", (route) => route.fulfill({ json: [dashboard] }));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill({ json: dashboard }));
  await page.route("**/api/grid*", (route) => route.fulfill({ json: grid }));
  await loadAs(page, "dept_head");
  const body = page.locator("table").first().locator("tbody");
  await expect(body.locator("tr", { hasText: "First priority" }).getByRole("textbox")).toHaveValue("330", { timeout: 15_000 });
  await expect(body.locator("tr", { hasText: "Second priority" }).getByRole("textbox")).toHaveValue(/^4,?000$/);
});
