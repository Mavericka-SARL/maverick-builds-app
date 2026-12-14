/**
 * Plans in the console: a read-only workspace says why (in the server's
 * words); the platform admin sees each tenant's plan on its card, changes it
 * there, and edits the catalog under Platform › Plans. Nothing speaks of a
 * trial: a plan bounds how much, never for how long.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs, smallPlanState, overStoragePlanState, adminPlans, adminTenants } from "./mocks";

test("a Community workspace that has filled its space is read-only and told where to go, not to change edition", async ({ page }) => {
  await mockApi(page, { plan: overStoragePlanState() });
  await loadAs(page, "developer");
  const banner = page.getByTestId("plan-banner");
  await expect(banner).toHaveAttribute("data-state", "over_limit");
  await expect(banner).toContainText("100 MB of storage; this tenant uses 104 MB");
  await expect(banner).toContainText("run the platform on your own infrastructure");
  await expect(banner).not.toContainText("Change edition");
  await expect(banner.getByRole("link", { name: "Learn more" })).toHaveAttribute("href", "https://example.test/pricing");
});

test("a read-only tenant on an edition without a note is told why and offered the edition change", async ({ page }) => {
  await mockApi(page, { plan: smallPlanState({ read_only: true, code: "over_limit", limit_state: "over", reason: "This tenant is over its edition's limits (The Small Edition allows 3 models; this tenant has 4. Change the plan to add more.). The workspace is read-only, except for deleting, until it is back within them." }) });
  await loadAs(page, "developer");
  const banner = page.getByTestId("plan-banner");
  await expect(banner).toHaveAttribute("data-state", "over_limit");
  await expect(banner).toContainText("The Small Edition allows 3 models");
  await expect(banner.getByRole("link", { name: "Change edition" })).toHaveAttribute("href", "https://example.test/pricing");
});

test("a tenant within its limits has no banner", async ({ page }) => {
  await mockApi(page, { plan: smallPlanState() });
  await loadAs(page, "developer");
  await expect(page.getByTestId("plan-banner")).toHaveCount(0);
});

test("no banner without an edition worth mentioning", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "developer");
  await expect(page.getByTestId("plan-banner")).toHaveCount(0);
});

test("platform admin: the tenant card shows the edition and changes it", async ({ page }) => {
  await mockApi(page, { plan: smallPlanState() });
  await loadAs(page, "platform_admin");
  await expect(page.getByTestId("tenant-meta-tenant-1")).toContainText("Small");
  await expect(page.getByTestId("tenant-meta-tenant-1")).not.toContainText(/trial/i);
  await page.getByRole("button", { name: "Expand tenant Acme Corp" }).click();
  await page.getByRole("button", { name: "Change edition of Acme Corp" }).click();
  const controls = page.getByTestId("tenant-plan-tenant-1");
  await controls.getByLabel("Edition").selectOption("enterprise");
  const patched = page.waitForRequest((r) => r.method() === "PATCH" && r.url().endsWith("/api/admin/tenants/tenant-1"));
  await controls.getByRole("button", { name: "Save" }).click();
  expect((await patched).postDataJSON()).toEqual({ plan: "enterprise" });
});

// A platform admin's tenants start collapsed, their edition and size in the
// header; a search that finds something inside one opens it; a tenant opened
// stays open in this browser (owner, 2026-11-29).
test("platform admin: tenants start collapsed, open on a search match and stay as left", async ({ page }) => {
  await mockApi(page, { plan: smallPlanState() });
  await loadAs(page, "platform_admin");
  await expect(page.getByTestId("tenant-meta-tenant-1")).toContainText("Small");
  await expect(page.getByRole("button", { name: "Change edition of Acme Corp" })).toHaveCount(0);
  await expect(page.getByText("Planning", { exact: true })).toHaveCount(0);

  const search = page.getByPlaceholder("Search tenants, applications, models and revisions…");
  await search.fill("Finance Model");
  await expect(page.getByText("Finance Model").first()).toBeVisible();
  await search.fill("");
  await expect(page.getByRole("button", { name: "Change edition of Acme Corp" })).toHaveCount(0);

  await page.getByRole("button", { name: "Expand tenant Acme Corp" }).click();
  await expect(page.getByRole("button", { name: "Change edition of Acme Corp" })).toBeVisible();
  await page.reload();
  await expect(page.getByRole("button", { name: "Change edition of Acme Corp" })).toBeVisible();
  await page.getByRole("button", { name: "Collapse tenant Acme Corp" }).click();
  await expect(page.getByRole("button", { name: "Change edition of Acme Corp" })).toHaveCount(0);
});

test("platform admin: Editions lists the catalog and saves a changed limit", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "platform_admin");
  await page.getByRole("button", { name: "Editions", exact: true }).click();
  const tab = page.getByTestId("plans-tab");
  await expect(tab.getByTestId("plan-community")).toContainText("Community");
  await expect(tab.getByLabel("Storage (MB) limit of community")).toHaveValue("100");
  await expect(tab.getByLabel("Limit note of community")).toHaveValue(/own infrastructure/);
  await expect(tab.getByTestId("plan-small")).toContainText("Small");
  await expect(tab.getByTestId("plan-enterprise")).toContainText("Enterprise");
  await expect(tab).not.toContainText(/trial/i);
  // The catalog is Community, Commercial and Enterprise: nothing adds a plan.
  await expect(tab.getByRole("button", { name: "New edition" })).toHaveCount(0);
  const models = tab.getByLabel("Models limit of small");
  await expect(models).toHaveValue("3");
  await models.fill("5");
  const put = page.waitForRequest((r) => r.method() === "PUT" && r.url().endsWith("/api/admin/plans/small"));
  await tab.getByTestId("plan-small").getByRole("button", { name: "Save edition" }).click();
  const body = (await put).postDataJSON() as { limits: { max_models: number }; self_service: boolean } & Record<string, unknown>;
  expect(body.limits.max_models).toBe(5);
  expect(body.self_service).toBe(false);
  expect(body).not.toHaveProperty("trial_days");
});

test("a developer has no Editions tab", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "developer");
  await expect(page.getByRole("button", { name: "Editions", exact: true })).toHaveCount(0);
});

test("tenant admin: the tenant card shows the space used and the space left", async ({ page }) => {
  const MB = 1 << 20;
  await mockApi(page, { plan: { plan: adminPlans[0], plan_known: true, read_only: false, limit_state: "ok", storage_bytes: 40 * MB, usage_checked_at: "2026-10-02T19:00:00Z" } });
  await loadAs(page, "tenant_admin");
  const storage = page.getByTestId("tenant-storage-tenant-1");
  await expect(storage).toContainText("40 MB of 100 MB used · 60 MB free");
  await expect(storage.getByRole("meter", { name: "Storage used" })).toHaveAttribute("aria-valuenow", "40");
});

test("tenant admin: each model shows its share of the storage, to know what to delete", async ({ page }) => {
  await mockApi(page, { plan: { ...overStoragePlanState(), storage_bytes: 104 * (1 << 20) } });
  await loadAs(page, "tenant_admin");
  await expect(page.getByTestId("model-storage-model-1")).toHaveText("48 MB");
});

test("tenant admin: a tenant over its storage limit sees by how much", async ({ page }) => {
  const MB = 1 << 20;
  await mockApi(page, { plan: { ...overStoragePlanState(), storage_bytes: 104 * MB } });
  await loadAs(page, "tenant_admin");
  await expect(page.getByTestId("tenant-storage-tenant-1")).toContainText("104 MB of 100 MB used · 4.0 MB over the limit");
});

test("an edition without a storage limit shows the space used only", async ({ page }) => {
  await mockApi(page, { plan: smallPlanState({ plan: adminPlans[3], storage_bytes: 3 * (1 << 20) }) });
  await loadAs(page, "tenant_admin");
  await expect(page.getByTestId("tenant-storage-tenant-1")).toHaveText("Storage: 3.0 MB used");
});

// A deployment without a licence key runs the Community Edition and offers
// its tenants nothing else (GET /api/admin/plans lists Community only): New
// tenant has no edition to pick and leaves it to the gateway, and no tenant
// has "Change edition" — it needs a key (owner, 2026-11-21 and 11-22).
test("platform admin: a deployment offering Community only has no edition to choose", async ({ page }) => {
  await mockApi(page, { plans: [adminPlans[0]] });
  let created: Record<string, unknown> | undefined;
  await page.route((url) => url.pathname === "/api/admin/tenants", async (route) => {
    if (route.request().method() === "POST") {
      created = route.request().postDataJSON();
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ id: "t-new", workspace_id: "ws-new" }) });
    }
    // Acme Corp is still on Enterprise; Self Co is on Community.
    return route.fulfill({ status: 200, contentType: "application/json",
      body: JSON.stringify([...adminTenants, { ...adminTenants[0], id: "tenant-2", name: "Self Co", plan: "community", applications: [] }]) });
  });
  await loadAs(page, "platform_admin");
  await page.getByRole("button", { name: "Applications", exact: true }).first().click();

  await expect(page.getByText("Self Co")).toBeVisible();
  await expect(page.getByRole("button", { name: /^Change edition of / })).toHaveCount(0);

  await page.getByRole("button", { name: "New tenant" }).first().click();
  await page.getByPlaceholder("Tenant name (e.g. Acme Corp)").fill("Northwind");
  await expect(page.getByLabel("Edition of the new tenant")).toHaveCount(0);
  const own = page.getByLabel("Make it my own, with every role");
  if (await own.count()) await own.uncheck();
  await page.getByRole("button", { name: "Create tenant" }).click();
  await expect.poll(() => created?.plan).toBe("");
});

// With a key the list offers that edition and those below; the one the
// gateway marks default (the key's own) is preselected.
test("platform admin: with more than one edition offered, New tenant preselects the default and can pick another", async ({ page }) => {
  await mockApi(page, { plans: adminPlans.map((p) => (p.key === "enterprise" ? { ...p, default: true } : p)) });
  let created: Record<string, unknown> | undefined;
  await page.route((url) => url.pathname === "/api/admin/tenants", (route) => {
    if (route.request().method() !== "POST") return route.fallback();
    created = route.request().postDataJSON();
    return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ id: "t-new", workspace_id: "ws-new" }) });
  });
  await loadAs(page, "platform_admin");
  await page.getByRole("button", { name: "Applications", exact: true }).first().click();
  await page.getByRole("button", { name: "New tenant" }).first().click();
  await page.getByPlaceholder("Tenant name (e.g. Acme Corp)").fill("Northwind");
  const edition = page.getByLabel("Edition of the new tenant");
  await expect(edition).toHaveValue("enterprise");
  await edition.selectOption("commercial");
  const own = page.getByLabel("Make it my own, with every role");
  if (await own.count()) await own.uncheck();
  await page.getByRole("button", { name: "Create tenant" }).click();
  await expect.poll(() => created?.plan).toBe("commercial");
});

test("tenant admin: a tenant without the Getting started application adds it from its card (O141)", async ({ page }) => {
  await mockApi(page);
  let added = false;
  await page.route("**/api/admin/tenants", (route) =>
    route.fulfill({ json: adminTenants.map((t, i) => ({ ...t, getting_started: i === 0 ? added : true })) }));
  await page.route("**/api/admin/tenants/*/getting-started", (route) => {
    added = true;
    return route.fulfill({ json: { application_id: "app-gs", model_id: "model-gs" } });
  });
  await loadAs(page, "tenant_admin");
  const add = page.getByRole("button", { name: /^Add the Getting started application to / });
  await expect(add).toHaveCount(1, { timeout: 15_000 });
  await add.click();
  await expect.poll(() => added).toBe(true);
  await expect(add).toHaveCount(0);
});
