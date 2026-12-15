/**
 * A records table on a dashboard asks for its records every two seconds,
 * sending back the tag of the answer it holds (records_change_scope.go): an
 * unchanged table comes back as a 304 and the rows stay; a record another
 * person saves comes through within seconds. A table used to be read once,
 * and showed another person's record only after a reload.
 *
 * Self-contained route mocks, like records-widget-selection.spec.ts.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const perms = { sync: false, create: true, create_statuses: [] };
const NOTES = {
  id: "form-n", model_id: "model-1", name: "note", label: "Notes", created_at: "2026-05-01T09:00:00Z",
  fields: [{ name: "text", label: "Text", type: "text", required: true }],
  permissions: perms,
};
const rec = (id: string, text: string) => ({ id, form_id: "form-n", data: { text }, status: "", created_by: "u-1",
  created_at: "2026-09-20T09:00:00Z", updated_at: "2026-09-20T09:00:00Z", permissions: { edit: true, delete: true, set_status: [] } });

test("a records table polls with its tag: 304s while unchanged, another person's record within seconds", async ({ page }) => {
  let generation = 1;
  const records: Record<number, ReturnType<typeof rec>[]> = {
    1: [rec("n1", "first note")],
    2: [rec("n1", "first note"), rec("n2", "a colleague's note")],
  };
  let notModified = 0;
  const tagsSent: string[] = [];

  await mockApi(page);
  await page.route((url) => url.pathname === "/api/forms", (route) => route.fulfill({ json: [NOTES] }));
  await page.route((url) => url.pathname === "/api/forms/form-n/records/query", (route) => {
    const sent = route.request().headers()["if-none-match"];
    if (sent) tagsSent.push(sent);
    const tag = `W/"r${generation}~${tagsSent.length}:${tagsSent.length}:"`;
    if (sent && sent.startsWith(`W/"r${generation}~`)) {
      notModified++;
      return route.fulfill({ status: 304, headers: { ETag: tag } });
    }
    const rows = records[generation];
    return route.fulfill({
      status: 200,
      headers: { ETag: tag, "Cache-Control": "private, no-store" },
      json: { kind: "records", table: { id: "form-n", name: "note", label: "Notes" }, columns: [], records: rows, total: rows.length },
    });
  });
  const dashboard = { id: "dash-n", name: "Notes board", tags: [], folder_id: null, widgets: [
    { id: "w-n", widget_type: "form", ref_id: "form-n", content: null, sort_order: 0, col_start: 1, col_span: 12, widget_props: {} },
  ] };
  await page.route((url) => url.pathname === "/api/dashboards", (route) => route.fulfill({ json: [dashboard] }));
  await page.route((url) => url.pathname === "/api/dashboards/dash-n", (route) => route.fulfill({ json: dashboard }));
  await loadAs(page, "dept_head");

  // The model's one dashboard opens as Dashboards does.
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Dashboards" }).click();
  const rows = page.locator(".mvx-records-fill").getByRole("row");
  await expect(rows.filter({ hasText: "first note" })).toBeVisible({ timeout: 15_000 });

  // Unchanged: the polls are 304s, each sending the tag the one before named.
  await expect.poll(() => notModified, { timeout: 10_000 }).toBeGreaterThanOrEqual(2);
  expect(new Set(tagsSent).size).toBe(tagsSent.length);
  await expect(rows.filter({ hasText: "a colleague's note" })).toHaveCount(0);

  // Another person saves a note: it shows within a few seconds.
  generation = 2;
  await expect(rows.filter({ hasText: "a colleague's note" })).toBeVisible({ timeout: 6_000 });
});
