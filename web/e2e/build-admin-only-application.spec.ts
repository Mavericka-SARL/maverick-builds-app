/**
 * An application the developer only administers is never built (O201).
 *
 * A developer of one tenant who is tenant admin of another opens the other's
 * applications, but every Build route answers 403 there. Each application in
 * the lists now says whether the person builds in it (can_build):
 *
 *  - Developer Models lists such an application without its revisions, and
 *    its newest-revision fallback never lands in it;
 *  - with it selected, the Developer group offers Developer Models only, to
 *    choose an application to build.
 *
 * Mocked API (CI runs the e2e job without a gateway).
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });

const OWN_REV = { id: "rev-own", name: "Planning live", created_at: "2026-09-01T00:00:00Z" };
// Newer: the fallback used to pick it.
const OTHER_REV = { id: "rev-other", name: "Operations live", created_at: "2026-12-01T00:00:00Z" };

async function mockCrossTenant(page: Page) {
  await mockApi(page);
  // Later registrations win over mockApi's catch-all.
  await page.route("**/api/developer/applications*", (route) => route.fulfill(json([
    {
      id: "t-a", name: "Tenant A", plan: "test", created_at: "2026-01-01T00:00:00Z",
      applications: [{
        id: "app-a", name: "Planning", mode: "planning", status: "active", can_build: true, can_admin: false,
        models: [{ id: "model-a", name: "Budget", storage_type: "oltp", active_revision: OWN_REV.name, is_default: true, revisions: [OWN_REV] }],
      }],
    },
    {
      id: "t-b", name: "Tenant B", plan: "test", created_at: "2026-01-01T00:00:00Z",
      applications: [{
        id: "app-b", name: "Operations", mode: "planning", status: "active", can_build: false, can_admin: true,
        models: [{ id: "model-b", name: "Ops", storage_type: "oltp", active_revision: OTHER_REV.name, is_default: true, revisions: [OTHER_REV] }],
      }],
    },
  ])));
  await page.route("**/api/apps", (route) => route.fulfill(json([
    { id: "app-a", name: "Planning", mode: "planning", workspace_name: "A", model_name: "Budget", active_revision: OWN_REV.name, models: [], tenant_id: "t-a", can_build: true, can_admin: false },
    { id: "app-b", name: "Operations", mode: "planning", workspace_name: "B", model_name: "Ops", active_revision: OTHER_REV.name, models: [], tenant_id: "t-b", can_build: false, can_admin: true },
  ])));
  // No default revision answers: Developer Models falls back to the newest.
  await page.route("**/api/developer/revisions*", (route) => route.fulfill(json([])));
}

test("Developer Models never falls back to, nor opens the revisions of, an application it only administers", async ({ page }) => {
  await mockCrossTenant(page);
  await page.addInitScript(() => localStorage.setItem("selected_app_id", "app-a"));
  await loadAs(page, "dev_admin");
  await page.getByRole("button", { name: "Developer Models", exact: true }).click();

  await expect(page.getByText("Working in revision:")).toContainText(OWN_REV.name);
  expect(await page.evaluate(() => localStorage.getItem("selected_app_id"))).toBe("app-a");
  await expect(page.getByTestId("admin-only-app-b")).toBeVisible();
  await expect(page.getByText(OTHER_REV.name)).toHaveCount(0);
});

test("With an application it only administers selected, the Developer group offers Developer Models only", async ({ page }) => {
  await mockCrossTenant(page);
  // Chosen there before (a stale choice, or one made in the business
  // application picker): no fallback moves the person elsewhere.
  await page.addInitScript((rev) => {
    localStorage.setItem("selected_app_id", "app-b");
    localStorage.setItem("working_revision:app-b", JSON.stringify({ id: rev.id, name: rev.name }));
  }, OTHER_REV);
  await loadAs(page, "dev_admin");

  await expect(page.getByRole("button", { name: "Developer Models", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Metrics", exact: true })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "AI Developer", exact: true })).toHaveCount(0);
  await page.getByRole("button", { name: "Developer Models", exact: true }).click();
  await expect(page.getByTestId("not-built-here")).toContainText("You administer Operations but are not a developer in its tenant");
});
