/**
 * A record's dimension field posts its member into a pick-list metric of
 * that dimension (2026-12-12): the posting editor offers, for a pick-list
 * target, the table's fields of the pick-list's own dimension — not its
 * numbers, which a pick-list cannot hold — and saves it as the latest
 * record's (aggregation last). Into a text metric any field posts its text.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const json = (body: unknown, status = 200) => ({ status, contentType: "application/json", body: JSON.stringify(body) });

const updates = {
  id: "form-u", model_id: "model-1", name: "updates", label: "Updates", created_at: "2026-12-01T09:00:00Z",
  fields: [
    { name: "output", label: "Output", type: "dimension", dimension_id: "d-out", required: true },
    { name: "dstatus", label: "Delivery status", type: "dimension", dimension_id: "d-status", required: true },
    { name: "region", label: "Region", type: "dimension", dimension_id: "d-region", required: false },
    { name: "spent", label: "Spent", type: "number", required: false },
    { name: "note", label: "Note", type: "text", required: false },
  ],
};
const metrics = [
  { id: "m-status", name: "u_status", label: "Status", is_input: true, agg_rule: "none", format: "picklist", picklist_dimension_id: "d-status", value: null, depends_on: [], depended_by: [] },
  { id: "m-spent", name: "u_spent", label: "Spent", is_input: true, agg_rule: "sum", format: "number", value: null, depends_on: [], depended_by: [] },
  { id: "m-note", name: "u_note", label: "Note", is_input: true, agg_rule: "none", format: "text", value: null, depends_on: [], depended_by: [] },
];

test("a pick-list target takes a dimension field of its own dimension, the latest record's", async ({ page }) => {
  await mockApi(page);
  await page.route("**/api/forms", (route) => route.fulfill(json([updates])));
  await page.route("**/api/developer/model**", (route) =>
    route.fulfill(json({ app_name: "Planning", model_name: "CRU", model_id: "model-1", metrics })));
  const created: Record<string, unknown>[] = [];
  await page.route("**/api/developer/form-integrations**", async (route) => {
    const req = route.request();
    if (req.method() === "POST") {
      created.push(req.postDataJSON());
      return route.fulfill(json({ id: "map-new" }));
    }
    return route.fulfill(json([]));
  });
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Integrations" }).click();
  await page.locator(".mvx-source-tile", { hasText: "Post the records of a table" }).click();
  await page.getByRole("button", { name: "New integration" }).click();

  await page.getByLabel("Integration name").fill("Status by output");
  await page.getByLabel("Source table").selectOption("form-u");
  const source = page.getByLabel("Source value field");
  // A number target: the number field only.
  await page.getByLabel("Target input metric").selectOption("m-spent");
  await expect(source.locator("option")).toHaveText(["Select field…", "Spent"]);
  // A text target: any field.
  await page.getByLabel("Target input metric").selectOption("m-note");
  await expect(source.locator("option", { hasText: "Note" })).toHaveCount(1);
  await expect(source.locator("option", { hasText: "Delivery status" })).toHaveCount(1);
  // A pick-list: the field of its own dimension, not Output or Region.
  await page.getByLabel("Target input metric").selectOption("m-status");
  await expect(source.locator("option")).toHaveText(["Select field…", "Delivery status"]);
  await expect(page.getByLabel("Aggregation")).toHaveValue("last");
  await source.selectOption("dstatus");
  await page.getByRole("button", { name: "Save", exact: true }).click();

  await expect.poll(() => created.length).toBe(1);
  expect(created[0]).toMatchObject({ form_id: "form-u", source_field: "dstatus", target_metric_id: "m-status", aggregation: "last" });
});
