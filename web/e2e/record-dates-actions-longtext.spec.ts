/**
 * Three things a CRM user met on 2026-12-30 (UAT):
 *
 * - A date is typed in the format it is shown in. With no model date format
 *   the cards wrote the browser language's (12/25/2026) while the form used
 *   the browser's own date field, which follows the operating system's region
 *   (14/01/2027). Now the field is a text box in the shown format, with a
 *   calendar button.
 * - A widget's actions sit beside its title and filters: a dashboard wider
 *   than the screen scrolls sideways, and "New deal" at the board's right
 *   edge was out of sight.
 * - Long text takes Enter and Shift+Enter as a new line, its box grows with
 *   it, and its lines show on a card.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const perms = { edit: true, delete: true, set_status: [] };
const DEALS = {
  id: "deals", model_id: "model-1", name: "deals", label: "Deals", edit_access: "everyone",
  fields: [
    { name: "deal_name", label: "Deal Name", type: "text", required: true },
    { name: "stage", label: "Deal Stage", type: "dimension", dimension_id: "dim-stage", required: true },
    { name: "next_action", label: "Next Action Description", type: "longtext", required: false },
    { name: "next_date", label: "Next Action Date", type: "date", required: false },
  ],
  created_at: "2026-10-01T09:00:00Z",
  permissions: { sync: false, create: true, create_statuses: [] },
};
const DIMENSIONS = [
  { id: "dim-stage", name: "Deal Stage", agg_rule: "sum", members: [{ id: "m1", code: "QUAL", label: "Qualification" }, { id: "m2", code: "MEET", label: "1st Meeting" }] },
];
const STAGES = [{ key: "QUAL", label: "Qualification" }, { key: "MEET", label: "1st Meeting" }];
const RECORD = {
  id: "d-1", form_id: "deals", status: "", created_by: "u-1", created_at: "2026-10-01T09:00:00Z", updated_at: "2026-10-01T09:00:00Z", permissions: perms,
  data: { deal_name: "Big", stage: "QUAL", next_action: "Call the buyer\nSend the revised scope", next_date: "2027-01-14" },
};

async function serveBoard(page: Page, sizeW = 1000) {
  const created: Record<string, unknown>[] = [];
  const dashboard = { id: "dash-board", name: "Pipeline", tags: [], widgets: [{ id: "wb", widget_type: "board", ref_id: "deals", content: null, title: "Pipeline",
    sort_order: 0, col_start: 1, col_span: 12, pos_x: 0, pos_y: 0, size_w: sizeW, size_h: 520,
    widget_props: { board: { column_field: "stage", card_fields: ["next_action", "next_date"] }, new_record_button: true } }] };
  await page.route((url) => url.pathname === "/api/dashboards" || url.pathname.startsWith("/api/dashboards/"), (route) =>
    route.fulfill({ json: new URL(route.request().url()).pathname === "/api/dashboards" ? [dashboard] : dashboard }));
  await page.route((url) => url.pathname === "/api/forms", (route) => route.fulfill({ json: [DEALS] }));
  await page.route((url) => url.pathname === "/api/dimensions", (route) => route.fulfill({ json: DIMENSIONS }));
  await page.route((url) => url.pathname === "/api/forms/deals/board-columns", (route) => route.fulfill({ json: { columns: STAGES } }));
  await page.route((url) => url.pathname === "/api/forms/deals/records/query", (route) => {
    const q = route.request().postDataJSON() as { group_by?: unknown[] };
    if (q.group_by) return route.fulfill({ json: { kind: "totals", table: { id: "deals" }, columns: [], rows: [{ stage: "QUAL", count: 1 }], total_groups: 1 } });
    return route.fulfill({ json: { kind: "records", table: { id: "deals" }, columns: [], records: [RECORD], total: 1 } });
  });
  await page.route((url) => url.pathname === "/api/forms/deals/records", (route) => {
    created.push(route.request().postDataJSON());
    return route.fulfill({ json: { ...RECORD, id: "d-2" } });
  });
  await page.route((url) => url.pathname.startsWith("/api/records/"), (route) => {
    const u = route.request().url();
    if (u.includes("/history")) return route.fulfill({ json: { history: [] } });
    if (u.includes("/related")) return route.fulfill({ json: { related: [] } });
    return route.fulfill({ json: RECORD });
  });
  return created;
}

async function openBoard(page: Page) {
  await loadAs(page, "dept_head");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Dashboards" }).click();
  await expect(page.getByRole("listitem", { name: "Qualification" })).toBeVisible();
}

test.describe("dates are typed as they are shown", () => {
  test.beforeEach(async ({ page }) => { await mockApi(page); });

  test.describe("in British English", () => {
    test.use({ locale: "en-GB" });
    test("the card and the form both write day/month/year; a typed date is saved", async ({ page }) => {
      const created = await serveBoard(page);
      await openBoard(page);
      await expect(page.getByRole("article", { name: "Big" })).toContainText("14/01/2027");
      await page.getByRole("button", { name: "New deal" }).click();
      const dialog = page.getByRole("dialog");
      const date = dialog.getByLabel("Next Action Date");
      // A text box in the shown format, not the browser's own date field.
      await expect(date).toHaveAttribute("type", "text");
      await expect(date).toHaveAttribute("placeholder", "DD/MM/YYYY");
      await expect(dialog.getByRole("button", { name: "Choose a date" })).toBeVisible();
      await dialog.getByLabel("Deal Name").fill("Next");
      await date.fill("25/12/2026");
      await date.press("Tab");
      await expect(date).toHaveValue("25/12/2026");
      await dialog.getByRole("button", { name: /^(Save|Create|Add)/ }).first().click();
      await expect.poll(() => created.length).toBe(1);
      expect(created[0]).toMatchObject({ data: { next_date: "2026-12-25" } });
    });
  });

  test.describe("in US English", () => {
    test.use({ locale: "en-US" });
    test("the card and the record's own form both write month/day/year", async ({ page }) => {
      await serveBoard(page);
      await openBoard(page);
      await expect(page.getByRole("article", { name: "Big" })).toContainText("01/14/2027");
      await page.getByRole("article", { name: "Big" }).click();
      const dialog = page.getByRole("dialog");
      await expect(dialog).toContainText("01/14/2027");
      await dialog.getByRole("button", { name: "Edit" }).click();
      await expect(dialog.getByLabel("Next Action Date")).toHaveValue("01/14/2027");
      await expect(dialog.getByLabel("Next Action Date")).toHaveAttribute("placeholder", "MM/DD/YYYY");
    });
  });
});

test.describe("a widget's actions stay in sight", () => {
  test.beforeEach(async ({ page }) => { await mockApi(page); });

  test("on a board wider than the screen, New deal and the card count sit at its left", async ({ page }) => {
    await serveBoard(page, 2600);
    await openBoard(page);
    const viewport = page.viewportSize()!;
    // The board runs past the screen's right edge, as on the user's dashboard.
    const board = (await page.locator(".mvx-board-wrap").boundingBox())!;
    expect(board.x + board.width).toBeGreaterThan(viewport.width);
    const button = page.getByRole("button", { name: "New deal" });
    const count = page.getByText("1 card", { exact: true });
    for (const el of [button, count]) {
      const box = (await el.boundingBox())!;
      expect(box.x + box.width).toBeLessThan(viewport.width);
    }
    // Beside the title, not at the far edge.
    const title = (await page.locator(".mvx-panel-head__title", { hasText: "Pipeline" }).boundingBox())!;
    expect((await button.boundingBox())!.x - (title.x + title.width)).toBeLessThan(40);
  });
});

test.describe("long text", () => {
  test.beforeEach(async ({ page }) => { await mockApi(page); });

  test("a card shows its lines; in the form Shift+Enter and Enter start a new line and the box grows", async ({ page }) => {
    const created = await serveBoard(page);
    await openBoard(page);
    const shown = page.getByRole("article", { name: "Big" }).locator(".mvx-longtext");
    await expect(shown).toHaveCSS("white-space", "pre-wrap");
    expect(await shown.evaluate(el => (el as HTMLElement).innerText)).toBe("Call the buyer\nSend the revised scope");

    await page.getByRole("button", { name: "New deal" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByLabel("Deal Name").fill("Next");
    const box = dialog.getByLabel("Next Action Description");
    const before = (await box.boundingBox())!.height;
    await box.pressSequentially("one");
    await box.press("Shift+Enter");
    await box.pressSequentially("two");
    await box.press("Enter");
    for (const line of ["three", "four", "five", "six"]) {
      await box.pressSequentially(line);
      await box.press("Shift+Enter");
    }
    await box.pressSequentially("seven");
    await expect(box).toHaveValue("one\ntwo\nthree\nfour\nfive\nsix\nseven");
    // Every line in sight: the box grew, nothing scrolls inside it.
    expect((await box.boundingBox())!.height).toBeGreaterThan(before);
    expect(await box.evaluate(el => el.scrollHeight - el.clientHeight)).toBeLessThanOrEqual(1);
    await dialog.getByRole("button", { name: /^(Save|Create|Add)/ }).first().click();
    await expect.poll(() => created.length).toBe(1);
    expect(created[0]).toMatchObject({ data: { next_action: "one\ntwo\nthree\nfour\nfive\nsix\nseven" } });
  });
});
