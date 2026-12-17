/**
 * A board's look is set in the designer (2026-12-17): the cards' colour, the
 * columns' background and their width, saved with the widget's board
 * settings; cleared, a setting goes back to the theme's.
 *
 * Mocked API (CI runs the e2e job without a gateway).
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs, acceptLiveEdits } from "./mocks";

const REV = { id: "rev-live", name: "Live", created_at: "2026-08-01T00:00:00Z" };
const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });

test("the designer sets a board's card colour, column background and column width", async ({ page }) => {
  const sent: { method: string; body: unknown }[] = [];
  await mockApi(page);
  await page.route("**/api/developer/revisions*", (route) => route.fulfill(json([{ ...REV, is_active: true }])));
  await acceptLiveEdits(page, REV.id);
  await page.route("**/api/developer/folders*", (route) => route.fulfill(json([])));
  const dashboards = [{
    id: "dash-b", name: "Board Dash", tags: [], folder_id: null,
    widgets: [{ id: "w-b", widget_type: "board", ref_id: "form-1", content: null, title: "Requests", show_title: true,
      widget_props: { board: { column_field: "category" } }, sort_order: 0, col_start: 1, col_span: 12, pos_x: 0, pos_y: 0, size_w: 900, size_h: 400 }],
  }];
  await page.route((url) => url.pathname.startsWith("/api/developer/dashboards"), (route) => {
    const req = route.request();
    if (req.method() !== "GET") { sent.push({ method: req.method(), body: req.postDataJSON() }); return route.fulfill(json({ status: "ok" })); }
    return route.fulfill(json(dashboards));
  });
  await loadAs(page, "developer");
  await page.getByRole("button", { name: "Dashboards", exact: true }).click();
  const row = page.getByRole("button", { name: "Board Dash", exact: true }).locator("xpath=ancestor::div[contains(@class,'mvx-admin-object')][1]");
  await row.getByRole("button", { name: "Design", exact: true }).click();
  await page.locator(".mvx-canvas-widget").first().click({ timeout: 15_000 });

  const panel = page.locator(".mvx-property-panel");
  await panel.getByRole("textbox", { name: "Card colour", exact: true }).fill("teal");
  await panel.getByRole("textbox", { name: "Column background", exact: true }).fill("#f0f9ff");
  await panel.getByRole("spinbutton", { name: "Column width in pixels" }).fill("280");
  await page.getByRole("button", { name: /^Save( changes)?$/ }).click();
  await expect.poll(() => sent.length).toBe(1);
  expect(sent[0]).toMatchObject({ method: "PATCH", body: { widget_props: { board: { column_field: "category", card_color: "teal", column_background: "#f0f9ff", column_width: 280 } } } });
});
