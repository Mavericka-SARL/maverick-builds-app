/**
 * Admin › Security check: what needs doing first and where to do it, a
 * person's confirmation with its day, and the installation's checks for a
 * platform administrator. Self-contained. SHOTS=<folder> keeps pictures.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs, enterpriseLicense } from "./mocks";

const SHOTS = process.env.SHOTS;
const json = (body: unknown, status = 200) => ({ status, contentType: "application/json", body: JSON.stringify(body) });
type Row = Record<string, unknown>;
const people = Array.from({ length: 8 }, (_, i) => ({ label: `Person ${i + 1} · p${i + 1}@acme.test`, detail: "last visit 2 July 2026" }));
const rows = (): Row[] => [
  { key: "joining", title: "Who can join without an invitation", risk: "high", status: "failed", link: "sso", items: [{ label: "Anyone at gmail.com", detail: "gets the role business user; anybody can have an address here" }],
    found: "Anybody in the world can join: single sign-on makes an account for every address at gmail.com.", fix: "Take the public e-mail domain off the list, or turn off making accounts at the first sign-in." },
  { key: "two_step", title: "Two-step sign-in of administrators", risk: "high", status: "attention", link: "users", items: [{ label: "Dev · dev@acme.test", detail: "password only" }],
    found: "1 person with administrator or developer access signs in with a password alone.", fix: "Ask them to turn it on: the account menu at the top right, then Password and two-step sign-in. It takes an authenticator app on a phone." },
  { key: "inactive_accounts", title: "Inactive accounts", risk: "medium", status: "attention", link: "users", items: people, more: 4, found: "12 accounts were not used for 90 days.", fix: "Remove the access of people who left or never came. They can be added again at any time." },
  { key: "access_review", title: "Access reviewed by a person", risk: "medium", status: "confirm", link: "users", items: [], confirm_days: 90, confirm_text: "I went through the users and their roles, and each one should have the access they have.",
    found: "Nobody has confirmed that the list of people and their roles is right.", fix: "Go through Users and their roles, then confirm. It counts for 90 days." },
  { key: "api_tokens", title: "API tokens", risk: "high", status: "passed", link: "users", items: [], found: "Nobody has an API token." },
];
const page_ = (checks: Row[], more: Row = {}) => ({ scope: "tenant", checked_at: "2026-12-18T19:30:00Z", checks, ...more });

async function open(page: Page, persona: string, answer: () => unknown, overrides: Parameters<typeof mockApi>[1] = {}) {
  await mockApi(page, overrides);
  await page.route((u) => u.pathname === "/api/admin/security-check", (r) => r.fulfill(json(answer())));
  await loadAs(page, persona);
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Security check", exact: true }).click();
  await expect(page.getByTestId("security-check")).toBeVisible({ timeout: 15_000 });
}

test("a tenant administrator sees what to do, and is led to the page that does it", async ({ page }) => {
  await open(page, "tenant_admin", () => page_(rows(), { managed_by: "Northwind Hosting", installation_checked_at: "2026-12-18T06:00:00Z" }));
  await expect(page.getByText("4 things to look at")).toBeVisible();
  await expect(page.getByText(/^1 of 5 checks passed/)).toBeVisible();
  // Without the Enterprise feature the report is named, not offered.
  await expect(page.getByText("The report to hand over is part of the Enterprise Edition")).toBeVisible();
  await expect(page.getByRole("button", { name: "Report (CSV)" })).toHaveCount(0);
  await expect(page.locator("[data-check]").first()).toHaveAttribute("data-check", "joining");
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/security-tenant.png`, fullPage: true });

  const idle = page.getByRole("region", { name: "Inactive accounts" });
  await expect(idle.getByRole("listitem")).toHaveCount(5);
  await idle.getByRole("button", { name: "Show all 12" }).click();
  await expect(idle.getByRole("listitem")).toHaveCount(8);
  await expect(idle.getByText("and 4 more")).toBeVisible();

  // A check that passed asks for nothing.
  await expect(page.getByRole("region", { name: "API tokens" }).getByRole("button")).toHaveCount(0);
  await expect(page.getByText(/Northwind Hosting looks after the servers/)).toBeVisible();

  await page.getByRole("region", { name: "Two-step sign-in of administrators" }).getByRole("button", { name: "Open Users" }).click();
  await expect(page.getByRole("heading", { name: "Users", exact: true })).toBeVisible();
});

test("a person confirms a check with the day and a note; a refusal is shown", async ({ page }) => {
  let sent: unknown = null;
  const done = rows().map((r) => (r.key === "access_review" ? { ...r, status: "passed", fix: undefined, found: "Confirmed by Ann for 2026-12-15.", confirmation: { by: "Ann", on: "2026-12-15", note: "All three went through", expires_at: "2027-03-15T00:00:00Z" } } : r));
  await open(page, "tenant_admin", () => page_(rows()));
  await page.route("**/api/admin/security-check/access_review/confirm", (r) => {
    const first = sent === null;
    sent = r.request().postDataJSON();
    return r.fulfill(first ? json({ error: "the day is in the future" }, 400) : json(page_(done)));
  });
  const review = page.getByRole("region", { name: "Access reviewed by a person" });
  await review.getByRole("button", { name: "Confirm…" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("I went through the users and their roles")).toBeVisible();
  await expect(dialog.getByText("It counts for 90 days")).toBeVisible();
  await dialog.getByLabel("Done on").fill("2026-12-15");
  await dialog.getByLabel("Note").fill("All three went through");
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/security-confirm.png` });
  await dialog.getByRole("button", { name: "Confirm", exact: true }).click();
  await expect(dialog.getByText("the day is in the future")).toBeVisible();
  await dialog.getByRole("button", { name: "Confirm", exact: true }).click();
  await expect(dialog).toBeHidden();
  expect(sent).toEqual({ on: "2026-12-15", note: "All three went through" });
  await expect(review).toHaveAttribute("data-status", "passed");
  await expect(review.getByText("“All three went through”")).toBeVisible();
  await expect(review.getByRole("button", { name: "Confirm again…" })).toBeVisible();
});

test("a platform administrator sees the installation's checks", async ({ page }) => {
  await open(page, "platform_admin", () => ({ scope: "installation", checked_at: "2026-12-18T19:30:00Z", checks: [
    { key: "https", title: "HTTPS and certificates", risk: "high", status: "passed", items: [{ label: "app.acme.test", detail: "certificate valid until 2 March 2027" }], found: "Every address has a valid certificate and keeps browsers on HTTPS." },
  ] }));
  await expect(page.getByText("Nothing to do")).toBeVisible();
  await expect(page.getByRole("combobox", { name: "Settings scope" })).toContainText("This installation");
  await expect(page.getByText("Who looks after what")).toHaveCount(0);
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/security-installation.png`, fullPage: true });
});

test("an alert opens the page; someone who administers nothing has no such page", async ({ page }) => {
  await mockApi(page);
  await page.route((u) => u.pathname === "/api/admin/security-check", (r) => r.fulfill(json(page_(rows()))));
  await page.route((u) => u.pathname === "/api/notifications", (r) => r.fulfill(json([{ id: "n1", template_id: "security_role_added", status: "sent", channel: "in_app", created_at: "2026-12-18T19:00:00Z",
    resource_type: "security_check", resource_id: "security_role_added", template_vars: { subject: "Bob is now an administrator", message: "Bob (bob@acme.test) was given the access of an administrator of this workspace." } }])));
  await loadAs(page, "tenant_admin");
  await page.getByRole("button", { name: /^Notifications/ }).click();
  await page.getByText("Bob is now an administrator").click();
  await expect(page.getByTestId("security-check")).toBeVisible();
  await loadAs(page, "business");
  await expect(page.getByRole("navigation", { name: "Primary" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Security check", exact: true })).toHaveCount(0);
});

test("an Enterprise key brings the report: a CSV, and a page to print in a tab of its own", async ({ page }) => {
  const lic = { ...enterpriseLicense, schedule: "2026-12", features: [...enterpriseLicense.features, "security_report"] };
  await open(page, "tenant_admin", () => page_(rows()), { license: lic });
  await page.route((u) => u.pathname === "/api/admin/security-check/report", (r) => {
    const csv = new URL(r.request().url()).searchParams.get("format") === "csv";
    return r.fulfill({
      status: 200, contentType: csv ? "text/csv; charset=utf-8" : "text/html; charset=utf-8",
      headers: { "Content-Disposition": `attachment; filename="security-check-tenant-2026-12-26.${csv ? "csv" : "html"}"` },
      body: csv ? "Security check,Tenant Acme\n" : "<!DOCTYPE html><html><body><h1>Security check</h1><p>Tenant Acme</p></body></html>",
    });
  });
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Report (CSV)" }).click();
  expect((await download).suggestedFilename()).toBe("security-check-tenant-2026-12-26.csv");

  const tab = page.waitForEvent("popup");
  await page.getByRole("button", { name: "Report to print" }).click();
  const report = await tab;
  await expect(report.getByRole("heading", { name: "Security check" })).toBeVisible();
  await expect(report.getByText("Tenant Acme")).toBeVisible();
  if (SHOTS) await report.screenshot({ path: `${SHOTS}/security-report.png` });
});

test("a release behind the newest leads to what changed", async ({ page }) => {
  await open(page, "platform_admin", () => ({ scope: "installation", checked_at: "2026-12-26T09:00:00Z", checks: [
    { key: "release", title: "Release and updates", risk: "high", status: "attention", items: [{ label: "This installation", detail: "2026.12.20" }],
      found: "Release 2026.12.24 is out; this installation runs 2026.12.20.", fix: "Read what changed, then upgrade: ./setup.sh upgrade.",
      url: "https://github.com/Mavericka-SARL/maverick-builds-app/releases/tag/2026.12.24", url_text: "What changed in 2026.12.24" },
    { key: "odd", title: "A check with an address that is not https", risk: "low", status: "attention", items: [], found: "x", fix: "y", url: "javascript:alert(1)", url_text: "Never shown" },
  ] }));
  const link = page.getByRole("region", { name: "Release and updates" }).getByRole("link", { name: "What changed in 2026.12.24" });
  await expect(link).toHaveAttribute("href", "https://github.com/Mavericka-SARL/maverick-builds-app/releases/tag/2026.12.24");
  await expect(page.getByText("Never shown")).toHaveCount(0);
});

test("an administrator asks for failed checks by e-mail", async ({ page }) => {
  let saved: unknown = null;
  let on = false;
  await mockApi(page, {});
  await page.route((u) => u.pathname === "/api/admin/security-check", (r) => r.fulfill(json(page_(rows()))));
  await page.route((u) => u.pathname === "/api/admin/security-alerts", async (r) => {
    if (r.request().method() === "PUT") {
      saved = r.request().postDataJSON();
      on = (saved as { failed_checks_by_email: boolean }).failed_checks_by_email;
    }
    await r.fulfill(json({ scope: "tenant", failed_checks_by_email: on }));
  });
  await loadAs(page, "tenant_admin");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Security check", exact: true }).click();
  const box = page.getByRole("checkbox", { name: /E-mail the administrators when a check starts to fail/ });
  await expect(box).not.toBeChecked();
  await box.click();
  await expect(box).toBeChecked();
  expect(saved).toEqual({ failed_checks_by_email: true });
});
