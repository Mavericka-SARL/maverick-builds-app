import { test, expect, type Page } from "@playwright/test";

// The way from the console to a person's own password and two-step sign-in,
// against the real sign-in service: the page it opens is Keycloak's, so only
// Keycloak can tell that the address is right and that an ordinary person is
// let in (its account console answers 200 and then loads for ever otherwise).

const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });

async function signIn(page: Page) {
  await page.goto("/");
  await page.waitForURL(/\/realms\/mavericks\/protocol\/openid-connect\/auth/);
  await page.fill("#username", "alex");
  await page.fill("#password", "mavericks");
  await page.click("#kc-login");
  await expect(page.getByRole("button", { name: /^Account/ })).toBeVisible({ timeout: 20_000 });
}

test("the account menu opens the page where two-step sign-in is set up", async ({ page }) => {
  await signIn(page);
  await page.getByRole("button", { name: /^Account/ }).click();
  const opened = page.waitForEvent("popup");
  await page.getByRole("menuitem", { name: "Password and two-step sign-in" }).click();
  const settings = await opened;
  // Signed in already: no second login, and the choice is there to make.
  await expect(settings.getByText(/set up authenticator application/i)).toBeVisible({ timeout: 20_000 });
  await expect(settings.getByText("My password")).toBeVisible();
  // In the sign-in page's look: our title, our mark, the dark ground.
  await expect(settings).toHaveTitle("Your account");
  await expect.poll(() => settings.locator("header img").first().evaluate((i: HTMLImageElement) => i.naturalWidth)).toBeGreaterThan(0);
  await expect(settings.locator("body")).toHaveCSS("background-color", "rgb(10, 10, 10)");
  // It leads back, and the console's own tab stayed where it was.
  await expect(settings.getByRole("link", { name: "Back to maverickbuilds.app" })).toHaveAttribute("href", new URL("/", page.url()).href);
  await expect(page.getByRole("button", { name: /^Account/ })).toBeVisible();
});

test("the Security check leads administrators to their own two-step sign-in", async ({ page }) => {
  await page.route((u) => u.pathname === "/api/me", async (r) => {
    const res = await r.fetch();
    await r.fulfill(json({ ...(await res.json()), roles: ["tenant_admin"] }));
  });
  const row = { key: "two_step", title: "Two-step sign-in of administrators", risk: "high", link: "users", items: [], found: "", fix: "" };
  let status = "attention";
  await page.route((u) => u.pathname === "/api/admin/security-check", (r) =>
    r.fulfill(json({ scope: "tenant", checked_at: "2026-12-19T09:00:00Z", checks: [{ ...row, status }] })));
  await signIn(page);
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Security check", exact: true }).click();
  const check = page.getByRole("region", { name: "Two-step sign-in of administrators" });
  const link = check.getByRole("link", { name: "Your two-step sign-in" });
  await expect(link).toHaveAttribute("href", /\/realms\/mavericks\/account\?.*#\/account-security\/signing-in$/);
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/security-check-own.png` });
    await page.getByRole("button", { name: /^Account/ }).click();
    await page.screenshot({ path: `${process.env.SHOTS}/account-menu.png` });
    await page.keyboard.press("Escape");
  }
  // Nothing to do, nothing offered.
  status = "passed";
  await page.getByRole("button", { name: "Check again" }).click();
  await expect(check).toHaveAttribute("data-status", "passed");
  await expect(link).toHaveCount(0);
});
