/**
 * A platform admin may hand over a temporary password instead of the
 * invitation e-mail, on a deployment that sends invitations (owner
 * 2026-11-28: a demo account on the Playground): an opt-in checkbox under
 * Users › Invite user and under New tenant › First administrator. Unticked,
 * the request is what it always was. Where every new account gets a password
 * anyway (/api/me temporary_passwords) there is nothing to choose, and a
 * tenant admin never sees the choice. Mocked: CI runs without a gateway.
 */
import { test, expect, type Page, type Request } from "@playwright/test";

const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
const LABEL = "Temporary password instead of an invitation e-mail";
const PASSWORD = "AbCd-EfGh-JkMn-Pq23";

async function open(page: Page, persona: "platform_admin" | "tenant_admin", me: Record<string, unknown> = {}) {
  await page.addInitScript((p) => localStorage.setItem("dev_persona", p), persona);
  const actor = { user_id: "a-1", email: "a@example.com", display_name: "An Admin", roles: [persona], customer_id: persona === "tenant_admin" ? "t1" : undefined, ...me };
  for (const p of ["**/api/me", "**/api/admin/me"]) await page.route(p, (r) => r.fulfill(json(actor)));
  await page.route("**/api/admin/tenants", (r) => r.fulfill(json(
    r.request().method() === "POST" ? { id: "t-new", workspace_id: "ws-new" } : [{ id: "t1", name: "Acme", plan: "enterprise", applications: [] }])));
  await page.route("**/api/developer/applications", (r) => r.fulfill(json([])));
  await page.route("**/api/admin/audit**", (r) => r.fulfill(json([])));
  await page.route("**/api/admin/workspaces", (r) => r.fulfill(json([
    { id: "ws-1", name: "Planning", customer_name: "Acme", customer_id: "t1" },
  ])));
  const created: Request[] = [];
  await page.route("**/api/admin/users", (r) => {
    if (r.request().method() !== "POST") return r.fulfill(json([]));
    created.push(r.request());
    const asked = r.request().postDataJSON().temporary_password === true;
    return r.fulfill(json({ id: "u-new", status: "created", invited: !asked, ...(asked ? { temporary_password: PASSWORD } : {}) }));
  });
  await page.goto("/");
  return created;
}

async function fillInvite(page: Page) {
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Users" }).click();
  await page.getByRole("button", { name: "Invite user" }).click();
  await page.getByLabel("Email").fill("demo@acme.test");
  await page.getByLabel("First name").fill("Demo");
  await page.getByLabel("Last name").fill("Account");
  await page.getByLabel("Initial Role").selectOption("tenant_admin");
  await page.getByLabel("Workspace").selectOption("ws-1");
}

test("a platform admin invites with a temporary password, shown once to copy", async ({ page }) => {
  const created = await open(page, "platform_admin");
  await fillInvite(page);
  await page.getByLabel(LABEL).check();
  await page.getByRole("button", { name: "Create user" }).click();

  await expect.poll(() => created.length).toBe(1);
  expect(created[0].postDataJSON()).toMatchObject({ email: "demo@acme.test", role: "tenant_admin", workspace_id: "ws-1", temporary_password: true });
  await expect(page.getByRole("textbox", { name: "Temporary password" })).toHaveValue(PASSWORD);
  await expect(page.getByText("Give demo@acme.test this temporary password")).toBeVisible();
});

test("unticked, the platform admin's invitation is sent as before", async ({ page }) => {
  const created = await open(page, "platform_admin");
  await fillInvite(page);
  await expect(page.getByLabel(LABEL)).not.toBeChecked();
  await page.getByRole("button", { name: "Create user" }).click();

  await expect.poll(() => created.length).toBe(1);
  expect(created[0].postDataJSON()).toEqual({ email: "demo@acme.test", first_name: "Demo", last_name: "Account", role: "tenant_admin", workspace_id: "ws-1" });
  await expect(page.getByText("Invited demo@acme.test.")).toBeVisible();
});

test("a deployment that gives every account a password offers no choice", async ({ page }) => {
  await open(page, "platform_admin", { temporary_passwords: true });
  await fillInvite(page);
  await expect(page.getByLabel("Initial Role")).toBeVisible();
  await expect(page.getByLabel(LABEL)).toHaveCount(0);
});

test("a tenant admin never gets the choice", async ({ page }) => {
  await open(page, "tenant_admin");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Users" }).click();
  await page.getByRole("button", { name: "Invite user" }).click();
  await expect(page.getByLabel("Initial Role")).toBeVisible();
  await expect(page.getByLabel(LABEL)).toHaveCount(0);
});

test("a new tenant's first administrator gets a temporary password when asked", async ({ page }) => {
  const created = await open(page, "platform_admin");
  await page.getByRole("button", { name: "Applications", exact: true }).first().click();
  await page.getByRole("button", { name: "New tenant" }).first().click();
  await page.getByPlaceholder("Tenant name (e.g. Acme Corp)").fill("Example Development Agency");
  const own = page.getByLabel("Make it my own, with every role");
  if (await own.count()) await own.uncheck();
  await page.getByLabel("First administrator's e-mail").fill("demo@agency.test");
  await page.getByLabel("First administrator's first name").fill("Demo");
  await page.getByLabel("First administrator's last name").fill("Presenter");
  await page.getByLabel(LABEL).check();
  await page.getByRole("button", { name: "Create tenant" }).click();

  await expect.poll(() => created.length).toBe(1);
  expect(created[0].headers()["x-tenant-id"]).toBe("t-new");
  expect(created[0].postDataJSON()).toEqual({ email: "demo@agency.test", first_name: "Demo", last_name: "Presenter",
    role: "tenant_admin", workspace_id: "ws-new", temporary_password: true });
  await expect(page.getByRole("textbox", { name: "Temporary password" })).toHaveValue(PASSWORD);
  await expect(page.getByText("demo@agency.test is the tenant's administrator.")).toBeVisible();
});
