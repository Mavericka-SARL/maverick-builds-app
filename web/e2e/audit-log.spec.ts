/**
 * Admin › Audit Log keeps to one line for each event; its role, ids and data
 * open beneath it, in full. SHOTS=<folder> keeps pictures.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const SHOTS = process.env.SHOTS;
const id = (n: number) => `${n}0d1fa0fb-1111-4222-8333-444455556666`.slice(-36);
const events = [
  { category: "ai_session", event_type: "ai_session.deleted", actor_name: "Anna Berg", actor_role: "developer,business_admin,business_user", resource_type: "ai_session", metadata: {} },
  { category: "model_change", event_type: "revision.deleted", actor_name: "system", actor_role: "platform(starter sync)", resource_type: "revision", application_name: "Getting started",
    metadata: { kept_revision_id: "d0ddbf38-096c-408d-86b1-3262f4b09983", revision_name: "First revision", source: "starter", starter: "tenant_admin_guide", counts: { grids: 3 } } },
  { category: "policy_change", event_type: "security_check.confirmed", actor_name: "Anna Berg", actor_role: "tenant_admin", resource_type: "security_check", metadata: { note: "Went through the list" } },
].map((e, n) => ({ id: `e${n}`, resource_id: id(n), application_id: "", application_name: "", revision_id: "", revision_name: "", occurred_at: "2026-12-19T09:00:00Z", ...e }));

test("every event takes one line, and its details open beneath it", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await mockApi(page);
  await page.route((u) => u.pathname === "/api/admin/audit", (r) => r.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(events) }));
  await loadAs(page, "platform_admin");
  await page.getByRole("button", { name: "Audit Log", exact: true }).click();

  const table = page.getByRole("table");
  const rows = table.locator("tbody > tr");
  await expect(rows).toHaveCount(3);
  for (const height of await rows.evaluateAll((all) => all.map((r) => r.getBoundingClientRect().height))) expect(height).toBeLessThan(44);
  // The whole table is on the screen: nothing to scroll sideways for.
  expect(await page.locator(".mvx-table-wrap").evaluate((w) => w.scrollWidth - w.clientWidth)).toBeLessThanOrEqual(0);
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/audit-closed.png` });

  const revision = rows.filter({ hasText: "revision.deleted" });
  await revision.getByRole("button", { name: "Show" }).click();
  await expect(rows).toHaveCount(4);
  const details = rows.nth(2);
  for (const text of ["platform(starter sync)", id(1), "kept_revision_id", "d0ddbf38-096c-408d-86b1-3262f4b09983", "First revision", "tenant_admin_guide", '{"grids":3}']) {
    await expect(details).toContainText(text);
  }
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/audit-open.png` });
  await revision.getByRole("button", { name: "Hide" }).click();
  await expect(rows).toHaveCount(3);
});
