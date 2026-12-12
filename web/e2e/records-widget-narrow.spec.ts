/**
 * A narrow records widget fits its columns (observation 2026-11-30: a
 * programmes list at 500 px beside its projects ran past its edge): four
 * columns at 500 px fit. Under
 * 720 px a header wraps between its words instead of widening its column,
 * a column of codes is only as wide as its codes and stays on one line, and
 * the list does not scroll sideways. A wider list with room keeps one-line
 * headers (a header wraps only where the list has no room for it whole) and
 * free text at least 140 px.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

test.use({ viewport: { width: 1440, height: 900 } });

const DIMS = [{
  id: "dim-country", name: "Country", members: [
    { id: "m-bj", code: "BJ", label: "BJ", parent_member_id: null },
    { id: "m-cr", code: "CR", label: "CR", parent_member_id: null },
  ],
}];

const FORM = {
  id: "form-1", model_id: "model-1", name: "programme", label: "Programmes", created_at: "2026-05-01T09:00:00Z",
  fields: [
    { name: "code", label: "Programme ID", type: "text", required: true },
    { name: "name", label: "Programme name", type: "text", required: true },
    { name: "country", label: "Country (or multi-country)", type: "dimension", required: true, dimension_id: "dim-country" },
    { name: "end_date", label: "End", type: "date", required: false },
  ],
  permissions: { sync: false, create: true, create_statuses: [] },
};

const NAMES = ["Benin Agriculture and Food Systems Programme", "Costa Rica Governance Programme", "Regional Climate Resilience Initiative"];
const RECORDS = NAMES.map((name, i) => ({
  id: `r${i}`, form_id: "form-1", data: { code: `PRG-BJ${i + 1}`, name, country: i === 1 ? "CR" : "BJ", end_date: "2029-10-31" },
  status: "", created_by: "u-1", created_at: "2026-09-20T09:00:00Z", updated_at: "2026-09-20T09:00:00Z",
  permissions: { edit: true, delete: true, set_status: [] },
}));

const widget = (id: string, title: string, pos_y: number, size_w: number, widget_props: Record<string, unknown> | null = null) => ({
  id, widget_type: "form", ref_id: "form-1", title, show_title: true, content: null, sort_order: pos_y,
  pos_x: 0, pos_y, size_w, size_h: 400, col_start: 1, col_span: 12, widget_props,
});

async function serve(page: Page) {
  await page.route((url) => url.pathname === "/api/forms", (route) => route.fulfill({ json: [FORM] }));
  await page.route((url) => url.pathname === "/api/dimensions", (route) => route.fulfill({ json: DIMS }));
  await page.route((url) => url.pathname === "/api/forms/form-1/records/query", (route) => route.fulfill({
    json: { kind: "records", table: { id: "form-1", name: "programme", label: "Programmes" }, columns: [], records: RECORDS, total: RECORDS.length },
  }));
  const dashboard = { id: "dash-3", name: "OPEX form 2", tags: [], folder_id: null,
    widgets: [widget("w-narrow", "Narrow list", 0, 500, { record_columns: ["code", "name", "country", "end_date"] }), widget("w-wide", "Wide list", 420, 1100)] };
  await page.route((url) => url.pathname === "/api/dashboards/dash-3", (route) => route.fulfill({ json: dashboard }));
}

/** How a list lays out: its sideways overflow, and per column its header's white-space, height and the first cell. */
function measure(page: Page, title: string) {
  const cell = page.locator(".mvx-dash-cell").filter({ has: page.getByText(title, { exact: true }) });
  return cell.locator(".mvx-table-wrap").evaluate((wrap) => {
    // The lines an element's text takes: its boxes' distinct tops.
    const lines = (el: Element) => { const r = document.createRange(); r.selectNodeContents(el); return new Set([...r.getClientRects()].map((b) => Math.round(b.top))).size; };
    // The fields' columns: the selection column (Delete selected) comes before them.
    const ths = [...wrap.querySelectorAll("thead th:not(.mvx-cell--select)")] as HTMLElement[];
    const tds = [...wrap.querySelectorAll("tbody tr:first-child td:not(.mvx-cell--select)")] as HTMLElement[];
    return {
      sideways: wrap.scrollWidth - wrap.clientWidth,
      headers: ths.slice(0, 4).map((th) => ({ ws: getComputedStyle(th).whiteSpace, h: th.getBoundingClientRect().height })),
      codeCell: { ws: getComputedStyle(tds[0]).whiteSpace, minWidth: getComputedStyle(tds[0]).minWidth, lines: lines(tds[0]) },
    };
  });
}

test("a narrow records widget fits its columns; a wide one with room keeps one-line headers", async ({ page }) => {
  await mockApi(page);
  await serve(page);
  await loadAs(page, "dept_head");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Dashboards" }).click();
  await page.getByRole("button", { name: "OPEX form 2" }).first().click();
  await expect(page.getByRole("row").filter({ hasText: "PRG-BJ1" })).toHaveCount(2, { timeout: 15_000 });

  const narrow = await measure(page, "Narrow list");
  // Nothing runs past the widget's edge.
  expect(narrow.sideways).toBeLessThanOrEqual(1);
  // The long header wraps instead of widening its column; the codes stay on one line and give up the 140 px.
  expect(narrow.headers[2].ws).toBe("normal");
  expect(narrow.headers[2].h).toBeGreaterThan(36);
  expect(narrow.codeCell.ws).toBe("nowrap");
  expect(narrow.codeCell.minWidth).toBe("0px");
  expect(narrow.codeCell.lines).toBe(1);

  const wide = await measure(page, "Wide list");
  expect(wide.sideways).toBeLessThanOrEqual(1);
  // With room: one-line headers 36 px high, as before, and free text (the codes too) at least 140 px.
  expect(wide.headers.every((h) => Math.round(h.h) === 36)).toBe(true);
  expect(wide.codeCell.minWidth).toBe("140px");
});
