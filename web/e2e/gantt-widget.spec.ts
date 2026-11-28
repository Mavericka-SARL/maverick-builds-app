/**
 * The Gantt widget (GanttPanel.tsx): a table's records as bars on a
 * timeline, grouped, their baseline under them, a record without an end a
 * milestone, and an arrow from the record each follows — red when it starts
 * before that one ends (2026-11-27: the timeline used to be a grid of glyphs
 * and the dependencies were only checked).
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const ACTIVITIES = {
  id: "acts", model_id: "m", name: "activities", label: "Activities", own_records_only: false, edit_access: "everyone",
  fields: [
    { name: "code", label: "Activity", type: "text", code: true },
    { name: "title", label: "Title", type: "text" },
    { name: "project", label: "Project", type: "text" },
    { name: "start", label: "Start", type: "date" },
    { name: "finish", label: "Finish", type: "date" },
    { name: "base_start", label: "Baseline start", type: "date" },
    { name: "base_finish", label: "Baseline finish", type: "date" },
    { name: "after", label: "Follows", type: "text" },
  ],
};
const rec = (id: string, data: Record<string, unknown>) => ({ id, form_id: "acts", data, status: "", created_by: null, created_at: "2027-01-01", updated_at: "2027-01-01" });
const records = [
  rec("r1", { code: "A1", title: "Design the clinic", project: "Clinic", start: "2027-01-10", finish: "2027-03-31", base_start: "2027-01-10", base_finish: "2027-02-28" }),
  rec("r2", { code: "A2", title: "Build the clinic", project: "Clinic", start: "2027-03-01", finish: "2027-08-31", after: "A1" }),
  rec("r3", { code: "M1", title: "Clinic opens", project: "Clinic", start: "2027-09-15" }),
  rec("r4", { code: "B1", title: "Train teachers", project: "School", start: "2027-04-01", finish: "2027-06-30" }),
];

async function serve(page: Page) {
  const dashboard = { id: "dash-gantt", name: "Timeline", tags: [], widgets: [{ id: "wg", widget_type: "gantt", ref_id: "acts", content: null, title: "Activity plan", show_title: true,
    sort_order: 0, col_start: 1, col_span: 12, pos_x: 0, pos_y: 0, size_w: 1100, size_h: 420,
    widget_props: { gantt: { start_field: "start", end_field: "finish", label_field: "title", group_field: "project",
      baseline_start_field: "base_start", baseline_end_field: "base_finish", predecessor_field: "after" } } }] };
  await page.route((url) => url.pathname === "/api/dashboards" || url.pathname.startsWith("/api/dashboards/"), (route) =>
    route.fulfill({ json: new URL(route.request().url()).pathname === "/api/dashboards" ? [dashboard] : dashboard }));
  await page.route((url) => url.pathname === "/api/forms", (route) => route.fulfill({ json: [ACTIVITIES] }));
  await page.route((url) => url.pathname === "/api/dimensions", (route) => route.fulfill({ json: [] }));
  await page.route((url) => url.pathname === "/api/forms/acts/records/query", (route) =>
    route.fulfill({ json: { kind: "records", table: { id: "acts" }, columns: [], records, total: records.length } }));
}

test("records drawn as bars, grouped, with a milestone and a late dependency in red", async ({ page }) => {
  await mockApi(page);
  await serve(page);
  await loadAs(page, "dept_head");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Dashboards" }).click();
  const gantt = page.getByTestId("gantt");
  await expect(gantt).toBeVisible({ timeout: 15_000 });
  await expect(gantt.locator("[data-gantt-bar]")).toHaveCount(4);
  // Its title once: the Gantt draws it, the dashboard adds no band above it.
  await expect(page.getByText("Activity plan", { exact: true })).toHaveCount(1);
  // Until a person zooms, the whole span fits the box: nothing runs past its
  // right edge (a 2026–2029 plan was cut at the Years scale). And the box
  // takes its rows' height, not the 420 px designed: no blank under them.
  await expect.poll(() => gantt.evaluate(el => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
  const frame = page.locator('.mvx-dash-cell[data-widget-id="wg"] .mvx-dash-cell__frame');
  await expect.poll(async () => (await frame.boundingBox())?.height ?? 0).toBeLessThan(330);
  // Grouped by project, every label shown whole.
  for (const label of ["Clinic", "School", "Design the clinic", "Build the clinic", "Clinic opens", "Train teachers"]) {
    await expect(gantt.getByText(label, { exact: true })).toBeVisible();
  }
  // The milestone is a diamond (a path), the others bars (rects).
  await expect(gantt.locator('[data-gantt-bar="M1"] path')).toHaveCount(1);
  await expect(gantt.locator('[data-gantt-bar="A1"] rect')).toHaveCount(2); // bar + baseline
  // A2 starts on 1 March, before A1 ends on 31 March: its arrow is red, and says so.
  const late = gantt.locator('path[stroke="var(--color-danger)"]', { has: page.locator("title") });
  await expect(late).toHaveCount(1);
  await expect(late.locator("title")).toHaveText(/Build the clinic follows Design the clinic — but starts 2027-03-01, before it ends 2027-03-31/);
  // Zooming out keeps every bar.
  await page.getByLabel("Timeline zoom").selectOption("year");
  await expect(gantt.locator("[data-gantt-bar]")).toHaveCount(4);
});

// Owner 2026-11-28: read and move about the plan as in the planning tools people know.
async function openTimeline(page: Page) {
  await mockApi(page);
  await serve(page);
  await loadAs(page, "dept_head");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Dashboards" }).click();
  const gantt = page.getByTestId("gantt");
  await expect(gantt.locator("[data-gantt-bar]")).toHaveCount(4, { timeout: 15_000 });
  return gantt;
}

test("a bar clicked opens its details; a linked bar is one click away; Escape closes", async ({ page }) => {
  const gantt = await openTimeline(page);
  // The finish moved 31 days past its baseline: said on the timeline.
  await expect(gantt.locator('[data-gantt-bar="A1"] text')).toHaveText("+31 d");

  await gantt.locator('[data-gantt-bar="A1"] rect').first().click();
  const card = page.getByRole("dialog", { name: "Design the clinic — details" });
  await expect(card).toBeVisible();
  await expect(card).toContainText("Duration");
  await expect(card).toContainText("81 days");
  await expect(card).toContainText("31 days late");
  await expect(card).toContainText("Followed by");
  // The bars it is not linked to dim.
  await expect(gantt.locator('[data-gantt-bar="B1"]')).toHaveAttribute("opacity", "0.35");
  await expect(gantt.locator('[data-gantt-bar="A2"]')).toHaveAttribute("opacity", "1");

  await card.getByRole("button", { name: "Build the clinic" }).click();
  const next = page.getByRole("dialog", { name: "Build the clinic — details" });
  await expect(next).toContainText("Design the clinic");
  await expect(next.locator(".mvx-gantt__warn")).toContainText("before Design the clinic ends");

  await page.keyboard.press("Escape");
  await expect(page.locator(".mvx-gantt__card")).toHaveCount(0);
});

test("from the keyboard: Enter opens the card on Open, Escape gives the focus back", async ({ page }) => {
  const gantt = await openTimeline(page);
  await gantt.locator('[data-gantt-bar="B1"]').focus();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("dialog", { name: "Train teachers — details" }).getByRole("button", { name: "Open" })).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(gantt.locator('[data-gantt-bar="B1"]')).toBeFocused();
});

test("Ctrl + wheel zooms about the pointer, drag pans, Fit fits again", async ({ page }) => {
  const gantt = await openTimeline(page);
  const scale = page.getByLabel("Timeline zoom");
  const fitted = await scale.inputValue();
  const box = (await gantt.boundingBox())!;
  const px = box.x + 240 + (box.width - 240) * 0.6, py = box.y + 80;
  // The date under the pointer, read from the scale before and after.
  const dateUnder = () => gantt.evaluate((el, at) => {
    const svg = el.querySelectorAll("svg")[1] as SVGSVGElement;
    return (at - svg.getBoundingClientRect().left) / svg.getBoundingClientRect().width;
  }, px);
  const before = await dateUnder();
  const widthBefore = await gantt.evaluate(el => el.scrollWidth);
  await page.mouse.move(px, py);
  await page.keyboard.down("Control");
  await page.mouse.wheel(0, -400);
  await page.keyboard.up("Control");
  await expect.poll(() => gantt.evaluate(el => el.scrollWidth)).toBeGreaterThan(widthBefore * 1.5);
  await expect(scale).not.toHaveValue(fitted);
  // The page did not zoom, and the plan still sits under the pointer about where it was.
  expect(await page.evaluate(() => window.visualViewport?.scale ?? 1)).toBe(1);
  const after = await dateUnder();
  const days = 273; // Jan – Sep 2027
  expect(Math.abs(after - before) * days).toBeLessThan(31);

  const left = await gantt.evaluate(el => el.scrollLeft);
  await page.mouse.move(px, box.y + 40 + 4 * 30 + 15); // the School group row
  await page.mouse.down();
  await page.mouse.move(px + 200, box.y + 40 + 4 * 30 + 15, { steps: 6 });
  await page.mouse.up();
  await expect.poll(() => gantt.evaluate(el => el.scrollLeft)).toBeLessThan(left - 150);

  await page.getByRole("button", { name: "Fit" }).click();
  await expect.poll(() => gantt.evaluate(el => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
  await expect(scale).toHaveValue(fitted);
  // Zoom in and out by the buttons.
  await page.getByRole("button", { name: "Zoom in" }).click();
  await expect.poll(() => gantt.evaluate(el => el.scrollWidth - el.clientWidth)).toBeGreaterThan(100);
  await page.getByRole("button", { name: "Zoom out" }).click();
  await expect.poll(() => gantt.evaluate(el => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
});

test("a group folds to its summary bar and opens again", async ({ page }) => {
  const gantt = await openTimeline(page);
  const clinic = gantt.locator(".mvx-gantt__group", { hasText: "Clinic" });
  await expect(clinic).toHaveAttribute("aria-expanded", "true");
  await clinic.click();
  await expect(clinic).toHaveAttribute("aria-expanded", "false");
  await expect(gantt.locator("[data-gantt-bar]")).toHaveCount(1);
  await expect(clinic).toContainText("3");
  await clinic.click();
  await expect(gantt.locator("[data-gantt-bar]")).toHaveCount(4);
});

// Owner 2026-11-28: with drag_dates on, moving a bar or stretching an end changes the record's dates.
async function serveDraggable(page: Page, opts: { edit?: boolean; refuse?: boolean } = {}) {
  await mockApi(page);
  const edit = opts.edit ?? true;
  const own = records.map(r => ({ ...r, data: { ...r.data }, permissions: { edit, delete: false, set_status: [] } }));
  const dashboard = { id: "dash-gantt", name: "Timeline", tags: [], widgets: [{ id: "wg", widget_type: "gantt", ref_id: "acts", content: null, title: "Activity plan", show_title: true,
    sort_order: 0, col_start: 1, col_span: 12, pos_x: 0, pos_y: 0, size_w: 1100, size_h: 420,
    widget_props: { gantt: { start_field: "start", end_field: "finish", label_field: "title", group_field: "project",
      baseline_start_field: "base_start", baseline_end_field: "base_finish", predecessor_field: "after", drag_dates: true } } }] };
  await page.route((url) => url.pathname === "/api/dashboards" || url.pathname.startsWith("/api/dashboards/"), (route) =>
    route.fulfill({ json: new URL(route.request().url()).pathname === "/api/dashboards" ? [dashboard] : dashboard }));
  await page.route((url) => url.pathname === "/api/forms", (route) => route.fulfill({ json: [ACTIVITIES] }));
  await page.route((url) => url.pathname === "/api/dimensions", (route) => route.fulfill({ json: [] }));
  await page.route((url) => url.pathname === "/api/forms/acts/records/query", (route) =>
    route.fulfill({ json: { kind: "records", table: { id: "acts" }, columns: [], records: own, total: own.length } }));
  const saved: { id: string; data: Record<string, unknown> }[] = [];
  await page.route((url) => url.pathname.startsWith("/api/records/"), (route) => {
    if (route.request().method() !== "PUT") return route.fallback();
    const id = new URL(route.request().url()).pathname.split("/").pop()!;
    const body = route.request().postDataJSON() as { data: Record<string, unknown> };
    saved.push({ id, data: body.data });
    if (opts.refuse) return route.fulfill({ status: 409, json: { error: "the project plan is approved: its activities are locked" } });
    const r = own.find(x => x.id === id)!;
    r.data = body.data;
    r.updated_at = new Date().toISOString();
    return route.fulfill({ json: { status: "ok", record: r } });
  });
  await loadAs(page, "dept_head");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Dashboards" }).click();
  const gantt = page.getByTestId("gantt");
  await expect(gantt.locator("[data-gantt-bar]")).toHaveCount(4, { timeout: 15_000 });
  return { gantt, saved };
}
const dayNo = (v: unknown) => Date.parse(String(v) + "T00:00:00Z") / 86_400_000;

test("dragging a bar moves both dates, its end only the finish; Undo puts them back", async ({ page }) => {
  const { gantt, saved } = await serveDraggable(page);
  const bar = gantt.locator('[data-gantt-bar="B1"]');
  await expect(bar.locator("[data-gantt-handle]")).toHaveCount(2);
  const body = (await bar.locator("rect").nth(0).boundingBox())!;
  await page.mouse.move(body.x + body.width / 2, body.y + body.height / 2);
  await page.mouse.down();
  await page.mouse.move(body.x + body.width / 2 + 60, body.y + body.height / 2, { steps: 6 });
  await expect(page.locator(".mvx-gantt__tip").filter({ hasText: "Train teachers" })).toContainText("Finish");
  await page.mouse.up();
  await expect.poll(() => saved.length).toBe(1);
  const moved = dayNo(saved[0].data.start) - dayNo("2027-04-01");
  expect(saved[0].id).toBe("r4");
  expect(moved).toBeGreaterThan(0);
  expect(dayNo(saved[0].data.finish) - dayNo("2027-06-30")).toBe(moved); // the duration kept
  await expect(page.getByRole("status").filter({ hasText: "Train teachers:" })).toContainText("was");
  // A drag is not a click: no card opened.
  await expect(page.locator(".mvx-gantt__card")).toHaveCount(0);

  await page.getByRole("button", { name: "Undo" }).click();
  await expect.poll(() => saved.length).toBe(2);
  expect(saved[1].data).toMatchObject({ start: "2027-04-01", finish: "2027-06-30" });
  await expect(page.getByRole("status").filter({ hasText: "is back on" })).toBeVisible();

  // Its end stretched: the finish moves, the start stays.
  const end = (await bar.locator('[data-gantt-handle="end"]').boundingBox())!;
  await page.mouse.move(end.x + end.width / 2, end.y + end.height / 2);
  await page.mouse.down();
  await page.mouse.move(end.x + end.width / 2 + 50, end.y + end.height / 2, { steps: 5 });
  await page.mouse.up();
  await expect.poll(() => saved.length).toBe(3);
  expect(saved[2].data.start).toBe("2027-04-01");
  expect(dayNo(saved[2].data.finish)).toBeGreaterThan(dayNo("2027-06-30"));
});

test("a refused move puts the bar back and says why", async ({ page }) => {
  const { gantt, saved } = await serveDraggable(page, { refuse: true });
  const bar = gantt.locator('[data-gantt-bar="B1"] rect').nth(0);
  const before = (await bar.boundingBox())!;
  await page.mouse.move(before.x + before.width / 2, before.y + before.height / 2);
  await page.mouse.down();
  await page.mouse.move(before.x + before.width / 2 + 60, before.y + before.height / 2, { steps: 6 });
  await page.mouse.up();
  await expect.poll(() => saved.length).toBe(1);
  await expect(page.getByRole("alert").filter({ hasText: "Train teachers was not moved" })).toContainText("the project plan is approved");
  await expect.poll(async () => Math.round((await bar.boundingBox())!.x)).toBe(Math.round(before.x));
});

test("no dragging for a reader who may not edit the record", async ({ page }) => {
  const { gantt, saved } = await serveDraggable(page, { edit: false });
  const bar = gantt.locator('[data-gantt-bar="B1"]');
  await expect(bar.locator("[data-gantt-handle]")).toHaveCount(0);
  const body = (await bar.locator("rect").nth(0).boundingBox())!;
  await page.mouse.move(body.x + body.width / 2, body.y + body.height / 2);
  await page.mouse.down();
  await page.mouse.move(body.x + body.width / 2 + 60, body.y + body.height / 2, { steps: 6 });
  await page.mouse.up();
  await page.waitForTimeout(300);
  expect(saved).toHaveLength(0);
});
