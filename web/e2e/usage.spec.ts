/**
 * Admin › Usage: a platform admin sees a row per tenant, with the period
 * selectable; other editions see the gate. Numbers come straight from the
 * API — the tab formats, it never computes.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs, enterpriseLicense } from "./mocks";

test("community: the Usage tab shows the gate", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "platform_admin");
  await page.getByRole("button", { name: "Usage", exact: true }).click();
  await expect(page.locator(".mvx-feature-gate")).toContainText("Usage analytics");
  await expect(page.getByTestId("usage")).toHaveCount(0);
});

test("enterprise: one row per tenant with the period selector", async ({ page }) => {
  await mockApi(page, { license: enterpriseLicense });
  let lastPeriod = "";
  await page.route("**/api/admin/usage*", async (route) => {
    lastPeriod = new URL(route.request().url()).searchParams.get("period") ?? "";
    await route.fallback();
  });
  await loadAs(page, "platform_admin");
  await page.getByRole("button", { name: "Usage", exact: true }).click();
  const view = page.getByTestId("usage");
  await expect(view).toBeVisible();
  const acme = view.getByRole("row", { name: /Acme Corp/ });
  await expect(acme).toContainText("7 / 12");
  await expect(acme).toContainText("2 / 3 / 9");
  await expect(acme).toContainText("10,119 / 31,168");
  await expect(acme).toContainText("94 / 4 / 0");
  await expect(acme).toContainText("40.0 MB");
  await expect(view.getByRole("row", { name: /Meridian/ })).toContainText("never");
  await expect.poll(() => lastPeriod).toBe("30d");
  await view.getByRole("button", { name: "90 days" }).click();
  await expect.poll(() => lastPeriod).toBe("90d");
});

test("a tenant admin of two tenants with their own databases chooses whose usage and settings (O236, O237)", async ({ page }) => {
  await mockApi(page, { license: enterpriseLicense });
  const asked: string[] = [];
  await page.route("**/api/admin/tenants", (route) => route.fulfill({ json: [
    { id: "t-first", name: "First Co", plan: "enterprise", created_at: "2026-01-01T00:00:00Z", applications: [], dedicated: true },
    { id: "t-second", name: "Second Co", plan: "enterprise", created_at: "2026-02-01T00:00:00Z", applications: [], dedicated: true },
  ] }));
  await page.route("**/api/admin/usage*", async (route) => {
    asked.push(route.request().headers()["x-tenant-id"] ?? "");
    await route.fallback();
  });
  await loadAs(page, "tenant_admin");
  await page.getByRole("button", { name: "Usage", exact: true }).click();
  const picker = page.getByLabel("Settings scope");
  await expect(picker).toHaveValue("t-first");
  await picker.selectOption("t-second");
  await expect.poll(() => asked.at(-1)).toBe("t-second");
});
