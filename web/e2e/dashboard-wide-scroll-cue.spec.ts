/**
 * A dashboard keeps its design width (owner, 2026-12-14) and shows when it
 * runs past the space beside the sidebar (O127, O138): a 1,180 px widget in a
 * 1,440 px window lost its right edge with no sign of it. A "More to the
 * right" button and a fade mark the edge; the button scrolls on, and with
 * room the cue is not there.
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const DASH_ID = "wide-dash";
const text = "This line runs the whole width of a widget designed at 1,180 pixels and ends with the words AT THE RIGHT EDGE.";
const dashboard = {
  id: DASH_ID, name: "Wide page", tags: [],
  widgets: [{ id: "w-text", widget_type: "text", ref_id: null, content: text, sort_order: 0, pos_x: 0, pos_y: 0, size_w: 1180, size_h: 120, widget_props: {} }],
};

async function mockDashboard(page: Page) {
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/dashboards", (route) => route.fulfill(json([dashboard])));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill(json(dashboard)));
}

test("a dashboard wider than a 1,440 px window says there is more to the right, and scrolls on", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await mockApi(page);
  await mockDashboard(page);
  await loadAs(page, "dept_head");
  await expect(page.getByText("AT THE RIGHT EDGE", { exact: false })).toHaveCount(1, { timeout: 15_000 });

  const more = page.getByTestId("dashboard-more-right");
  await expect(more).toBeVisible();
  await expect(more).toHaveText("More to the right");
  await expect(page.locator(".mvx-dash-scroll__fade--right")).toHaveCount(1);

  const segment = page.locator(".mvx-dash-segment").first();
  await more.click();
  await expect.poll(() => segment.evaluate((el) => el.scrollLeft + el.clientWidth >= el.scrollWidth - 1)).toBe(true);
  await expect(more).toHaveCount(0);
  await expect(page.locator(".mvx-dash-scroll__fade--left")).toHaveCount(1);
});

test("with room for the whole dashboard there is no cue", async ({ page }) => {
  await page.setViewportSize({ width: 1800, height: 900 });
  await mockApi(page);
  await mockDashboard(page);
  await loadAs(page, "dept_head");
  await expect(page.getByText("AT THE RIGHT EDGE", { exact: false })).toHaveCount(1, { timeout: 15_000 });
  await expect(page.getByTestId("dashboard-more-right")).toHaveCount(0);
  await expect(page.locator(".mvx-dash-scroll__fade")).toHaveCount(0);
});

// Nothing past the edge, no cue (owner, 2026-12-17: "i dont like move to the
// right sign if there is no anything there"): a dashboard whose widgets fit
// said "More to the right" at 1,440 px, the design canvas's empty 1,200 px
// minimum running past the space beside the sidebar.
test("widgets that fit beside the sidebar show no cue, however wide the design canvas", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await mockApi(page);
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  const fits = { ...dashboard, widgets: [{ ...dashboard.widgets[0], size_w: 900 }] };
  await page.route("**/api/dashboards", (route) => route.fulfill(json([fits])));
  await page.route(`**/api/dashboards/${DASH_ID}`, (route) => route.fulfill(json(fits)));
  await loadAs(page, "dept_head");
  await expect(page.getByText("AT THE RIGHT EDGE", { exact: false })).toHaveCount(1, { timeout: 15_000 });
  await expect(page.getByTestId("dashboard-more-right")).toHaveCount(0);
  await expect(page.locator(".mvx-dash-scroll__fade")).toHaveCount(0);
});
