/**
 * A text widget's alignment (widget_props.text_align: left, center or right;
 * left when unset): the same on the dashboard and on the design canvas, and
 * sent with the widget by Save. And a dashboard's trigger button refreshes
 * the workflow status widgets on its page as soon as its run starts: they
 * showed the run it replaced until their next 30-second poll (2026-12-18).
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs, acceptLiveEdits } from "./mocks";

const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
const REV = { id: "rev-live", name: "Live", created_at: "2026-08-01T00:00:00Z" };
const text = (id: string, content: string, align: string | undefined, y: number) => ({
  id, widget_type: "text", ref_id: null, content, title: null, show_title: false, sort_order: 0, col_start: 1, col_span: 12,
  pos_x: 0, pos_y: y, size_w: 600, size_h: 60, widget_props: align ? { text_align: align } : null,
});
const dashboard = {
  id: "dash-align", name: "Aligned Dashboard", tags: [], folder_id: null,
  widgets: [text("w-left", "ALIGN-DEFAULT", undefined, 0), text("w-center", "ALIGN-CENTER", "center", 80), text("w-right", "ALIGN-RIGHT", "right", 160)],
};

// The alignment the text is drawn with (inherited from the widget's box).
const alignOf = (page: Page, label: string, scope: string) =>
  page.locator(scope).getByText(label, { exact: true }).first().evaluate(el => getComputedStyle(el).textAlign);

test("a text widget's alignment on the dashboard follows its setting", async ({ page }) => {
  await mockApi(page);
  await page.route("**/api/dashboards", (route) => route.fulfill(json([dashboard])));
  await page.route(`**/api/dashboards/${dashboard.id}`, (route) => route.fulfill(json(dashboard)));
  await loadAs(page, "dept_head");
  await expect(page.getByText("ALIGN-CENTER", { exact: true })).toBeVisible({ timeout: 15_000 });
  expect(await alignOf(page, "ALIGN-CENTER", "body")).toBe("center");
  expect(await alignOf(page, "ALIGN-RIGHT", "body")).toBe("right");
  // Unset is today's look: the browser's own start, left in English.
  expect(["start", "left"]).toContain(await alignOf(page, "ALIGN-DEFAULT", "body"));
});

test("the design canvas draws the alignment, sets it, and Save sends it", async ({ page }) => {
  const sent: { method: string; path: string; body: unknown }[] = [];
  await mockApi(page);
  await page.route("**/api/developer/revisions*", (route) => route.fulfill(json([{ ...REV, is_active: true }])));
  await acceptLiveEdits(page, REV.id);
  await page.route("**/api/developer/folders*", (route) => route.fulfill(json([])));
  await page.route((url) => url.pathname.startsWith("/api/developer/dashboards"), (route) => {
    const req = route.request();
    if (req.method() !== "GET") {
      sent.push({ method: req.method(), path: new URL(req.url()).pathname, body: req.postDataJSON() });
      return route.fulfill(json({ status: "ok" }));
    }
    return route.fulfill(json([dashboard]));
  });
  await loadAs(page, "developer");
  await page.getByRole("button", { name: "Dashboards", exact: true }).click();
  const row = page.getByRole("button", { name: "Aligned Dashboard", exact: true }).locator("xpath=ancestor::div[contains(@class,'mvx-admin-object')][1]");
  await row.getByRole("button", { name: "Design", exact: true }).click();
  const canvas = ".mvx-canvas-widget";
  await expect(page.locator(canvas, { hasText: "ALIGN-CENTER" }).first()).toBeVisible({ timeout: 15_000 });
  expect(await alignOf(page, "ALIGN-CENTER", canvas)).toBe("center");
  expect(await alignOf(page, "ALIGN-RIGHT", canvas)).toBe("right");

  // The unset one reads Left; choosing Right moves it on the canvas at once.
  await page.locator(canvas, { hasText: "ALIGN-DEFAULT" }).first().click();
  const select = page.getByLabel("Alignment");
  await expect(select).toHaveValue("left");
  await select.selectOption("right");
  await expect.poll(() => alignOf(page, "ALIGN-DEFAULT", canvas)).toBe("right");
  expect(sent).toEqual([]);

  await page.getByRole("button", { name: "Save changes", exact: true }).click();
  await expect.poll(() => sent.length).toBeGreaterThan(0);
  expect(sent).toContainEqual(expect.objectContaining({
    method: "PATCH", path: "/api/developer/dashboards/dash-align/widgets/w-left",
    body: expect.objectContaining({ widget_props: expect.objectContaining({ text_align: "right" }) }),
  }));
});

test("a trigger button refreshes the workflow status on its page as soon as its run starts", async ({ page }) => {
  await mockApi(page);
  const rule = { id: "rule-1", application_id: "app-1", name: "Start sign-off", trigger_type: "manual", enabled: true, workflow_name: "Sign-off", created_at: "2026-10-01T00:00:00Z" };
  const board = {
    id: "dash-run", name: "Run Dashboard", tags: [], widgets: [
      { id: "w-button", widget_type: "automation_button", ref_id: "rule-1", content: "Start sign-off", sort_order: 0, pos_x: 0, pos_y: 0, size_w: 200, size_h: 60, widget_props: {} },
      { id: "w-status", widget_type: "workflow_status", ref_id: "Sign-off", content: null, sort_order: 1, pos_x: 0, pos_y: 80, size_w: 400, size_h: 200, widget_props: {} },
    ],
  };
  let started = false;
  await page.route("**/api/dashboards", (route) => route.fulfill(json([board])));
  await page.route(`**/api/dashboards/${board.id}`, (route) => route.fulfill(json(board)));
  await page.route("**/api/automation/rules*", (route) => route.fulfill(json([rule])));
  await page.route("**/api/automation/trigger/rule-1", (route) => {
    started = true;
    return route.fulfill(json({ id: "exec-1", rule_id: "rule-1", status: "running", started_at: "2026-12-18T09:00:00Z" }));
  });
  await page.route("**/api/workflow/status*", (route) => route.fulfill(json({
    workflow: "Sign-off", found: true,
    instance: started ? { status: "running", started_at: "2026-12-18T09:00:00Z" } : null,
    steps: [{ id: "s1", name: "Finance reviews", type: "approval", roles: ["Finance"], state: started ? "current" : "pending" }],
  })));
  await loadAs(page, "dept_head");
  const status = page.getByRole("region", { name: "Sign-off status" });
  await expect(status).toContainText("Not started yet", { timeout: 15_000 });
  await page.locator(".mvx-command-button", { hasText: "Start sign-off" }).click();
  // Well inside the widget's own 30-second poll.
  await expect(status).toContainText("Running since", { timeout: 5_000 });
});
