/**
 * Developer › Model Map has the metric graph's toolbar (owner, 2026-12-18):
 * find, centre the selected box, zoom, and only what that box is joined to —
 * in the page and in full screen.
 *
 * Self-contained: CI runs without a gateway. SHOTS=<folder> keeps pictures.
 */
import { test, expect, type Locator, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const SHOTS = process.env.SHOTS;
const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });

const metricOf = (i: number, name: string) => ({ id: `m${i}`, name: name.toLowerCase().replace(/ /g, "_"), label: name, is_input: i % 2 === 0, agg_rule: "sum", value: null, depends_on: [], depended_by: [] });
const SALES = ["Price", "Volume", "Discount", "Revenue", "Returns", "Freight", "Margin", "Late fee"];
const metrics = [...SALES.map((n, i) => metricOf(i, n)), metricOf(100, "Headcount")];
const dims = [
  { id: "d-region", name: "region", label: "Region", members: [{ code: "n", label: "North" }, { code: "s", label: "South" }] },
  { id: "d-month", name: "month", label: "Month", members: [] },
  { id: "d-team", name: "team", label: "Team", members: [] },
];
const grid = (id: string, name: string, metric_ids: string[], dimension_ids: string[]) => ({ id, name, revision_id: "rev-1", metric_ids, dimension_ids });
const grids = [
  grid("g-sales", "Sales plan", SALES.map((_, i) => `m${i}`), ["d-region", "d-month"]),
  ...Array.from({ length: 28 }, (_, i) => grid(`g-${i}`, `Team sheet ${i + 1}`, ["m100"], ["d-team"])),
];
const dashboards = [
  { id: "p-sales", name: "Sales review", widgets: [{ id: "w1", widget_type: "grid", ref_id: "g-sales" }] },
  { id: "p-team", name: "Team review", widgets: [{ id: "w2", widget_type: "grid", ref_id: "g-27" }] },
];

async function openMap(page: Page) {
  await mockApi(page);
  const serve = (path: string, body: unknown) => page.route((u) => u.pathname === path, (r) => (r.request().method() === "GET" ? r.fulfill(json(body)) : r.fallback()));
  await serve("/api/developer/model", { app_name: "Planning", model_name: "Finance Model", model_id: "model-1", metrics });
  await serve("/api/developer/dimensions", dims);
  await serve("/api/developer/grids", grids);
  await serve("/api/developer/dashboards", dashboards);
  await serve("/api/dashboards", dashboards);
  await page.setViewportSize({ width: 1280, height: 800 });
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Model Map", exact: true }).click();
  await expect(page.getByText("Grids and metrics (29)")).toBeVisible({ timeout: 15_000 });
}
const box = (scope: Page | Locator, id: string) => scope.locator(`[data-scheme-box="${id}"]`);
const inside = async (inner: Locator, frame: Locator) => {
  const [i, f] = [await inner.boundingBox(), await frame.boundingBox()];
  return !!i && !!f && i.y >= f.y - 1 && i.y + i.height <= f.y + f.height + 1;
};
/** How far the line between two boxes starts and ends from them, in screen pixels. */
const lineGap = (page: Page, from: string, to: string) => page.evaluate(([a, b]) => {
  const root = document.querySelector("[data-scheme-frame]")!;
  const rect = (id: string) => root.querySelector(`[data-scheme-box="${id}"]`)!.getBoundingClientRect();
  const [ra, rb] = [rect(a), rect(b)];
  return Math.min(...[...root.querySelectorAll<SVGPathElement>("svg path")].filter((p) => p.closest("svg")!.parentElement!.contains(root.querySelector("[data-scheme-box]"))).map((p) => {
    const m = p.getScreenCTM()!, at = (l: number) => p.getPointAtLength(l).matrixTransform(m);
    const [s, e] = [at(0), at(p.getTotalLength())];
    const off = (y: number, r: DOMRect) => Math.max(0, r.top - y, y - r.bottom);
    return Math.abs(s.x - ra.right) + Math.abs(e.x - rb.left) + off(s.y, ra) + off(e.y, rb);
  }));
}, [from, to]);

test("the map finds a grid, a dashboard and a metric, selects it and brings it into view", async ({ page }) => {
  await openMap(page);
  const frame = page.locator("[data-scheme-frame]");
  const find = page.getByPlaceholder("Find on the map…");
  const last = box(page, "grid:team sheet 28");
  expect(await inside(last, frame)).toBe(false);
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/map.png` });

  await find.fill("sheet 28");
  await page.keyboard.press("Enter");
  await expect(last).toHaveAttribute("aria-pressed", "true");
  await expect.poll(() => inside(last, frame)).toBe(true);
  await expect(find).toHaveValue("");
  // The frame ends inside the window, so the last box is not cut off.
  const seen = (await last.boundingBox())!;
  expect(seen.y + seen.height).toBeLessThanOrEqual(800);

  // A metric is found in its grid, whose list opens to show it.
  await find.fill("late");
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/map-find.png` });
  await page.getByRole("button", { name: "Late fee (metric on Sales plan)" }).click();
  const sales = box(page, "grid:sales plan");
  await expect(sales).toHaveAttribute("aria-pressed", "true");
  await expect(sales.locator("[data-scheme-found]")).toHaveText("Late fee");
  await expect.poll(() => inside(sales, frame)).toBe(true);

  // Scrolled away, the selected box comes back with the centre button.
  await frame.evaluate((el) => el.scrollTo(0, el.scrollHeight));
  await expect.poll(() => inside(sales, frame)).toBe(false);
  await page.getByRole("button", { name: "Zoom to selection" }).click();
  await expect.poll(() => inside(sales, frame)).toBe(true);

  // Escape clears the search and leaves the selection.
  await find.fill("team");
  await page.keyboard.press("Escape");
  await expect(find).toHaveValue("");
  await expect(sales).toHaveAttribute("aria-pressed", "true");
});

test("the map zooms whole, its lines stay on their boxes, and it goes back to 100%", async ({ page }) => {
  await openMap(page);
  const sales = box(page, "grid:sales plan");
  await expect(page.getByRole("button", { name: "Zoom to selection" })).toBeDisabled();
  await expect.poll(() => lineGap(page, "dim:region", "grid:sales plan")).toBeLessThan(2);
  const at100 = (await sales.boundingBox())!;

  await page.getByRole("button", { name: "Zoom in" }).click();
  await expect(page.getByText("120%", { exact: true })).toBeVisible();
  const at120 = (await sales.boundingBox())!;
  expect(at120.width / at100.width).toBeCloseTo(1.2, 1);
  expect(at120.height / at100.height).toBeCloseTo(1.2, 1);
  expect(await lineGap(page, "dim:region", "grid:sales plan")).toBeLessThan(2.5);

  for (let i = 0; i < 4; i++) await page.getByRole("button", { name: "Zoom out" }).click();
  await expect(page.getByText("58%", { exact: true })).toBeVisible();
  expect((await sales.boundingBox())!.width / at100.width).toBeCloseTo(0.58, 1);
  expect(await lineGap(page, "dim:region", "grid:sales plan")).toBeLessThan(2);
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/map-58.png` });

  // Ctrl and the wheel zoom too; with nothing selected the last button resets.
  await page.locator("[data-scheme-frame]").hover();
  await page.keyboard.down("Control");
  await page.mouse.wheel(0, -100);
  await page.keyboard.up("Control");
  await expect(page.getByText("69%", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Reset zoom" }).click();
  await expect(page.getByText("100%", { exact: true })).toBeVisible();
  expect((await sales.boundingBox())!.width).toBeCloseTo(at100.width, 0);
});

test("only what the selected box is joined to is shown, in the page and in full screen", async ({ page }) => {
  await openMap(page);
  await box(page, "grid:sales plan").click();
  await page.getByRole("button", { name: "Show only what the selected box is joined to" }).click();
  await expect(page.getByText("Dimensions (2 of 3)")).toBeVisible();
  await expect(page.getByText("Grids and metrics (1 of 29)")).toBeVisible();
  await expect(page.getByText("Dashboards (1 of 2)")).toBeVisible();
  await expect(box(page, "grid:team sheet 1")).toHaveCount(0);
  await expect.poll(() => lineGap(page, "grid:sales plan", "page:sales review")).toBeLessThan(2);
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/map-focus.png` });

  // A click moves the focus; Escape shows the whole map, the box still selected.
  await box(page, "dim:region").click();
  await expect(page.getByText("Dimensions (1 of 3)")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByText("Dimensions (3)")).toBeVisible();
  await expect(box(page, "dim:region")).toHaveAttribute("aria-pressed", "true");

  // Full screen has the toolbar; Escape leaves the focus first, then the screen.
  await page.getByRole("button", { name: "Full screen" }).click();
  const full = page.getByRole("dialog", { name: "Model Map" });
  await full.getByPlaceholder("Find on the map…").fill("sheet 28");
  await page.keyboard.press("Enter");
  const last = box(full, "grid:team sheet 28");
  await expect.poll(() => inside(last, full.locator("[data-scheme-frame]"))).toBe(true);
  await full.getByRole("button", { name: "Show only what the selected box is joined to" }).click();
  await expect(full.getByText("Grids and metrics (1 of 29)")).toBeVisible();
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/map-full-focus.png` });
  await page.keyboard.press("Escape");
  await expect(full.getByText("Grids and metrics (29)")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(full).toBeHidden();
});

test("the metric graph keeps its toolbar", async ({ page }) => {
  await openMap(page);
  await page.getByRole("button", { name: "Metric dependencies", exact: true }).click();
  await page.getByPlaceholder("Find metric…").fill("late");
  await page.keyboard.press("Enter");
  await expect(page.getByRole("button", { name: "Zoom to selection" })).toBeEnabled();
  await page.getByRole("button", { name: "Show only what connects to the selected metric" }).click();
  await expect(page.getByRole("button", { name: "Show the whole graph" })).toBeVisible();
  await page.keyboard.press("Escape");
  await page.getByRole("button", { name: "Zoom in" }).click();
  await expect(page.getByText("120%", { exact: true })).toBeVisible();
});
