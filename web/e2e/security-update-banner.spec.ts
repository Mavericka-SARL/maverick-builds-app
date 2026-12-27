/**
 * The red banner of an installation that lacks security fixes: for platform
 * administrators only, with the releases and where to read what changed.
 * Self-contained. SHOTS=<folder> keeps pictures.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const SHOTS = process.env.SHOTS;
const securityUpdate = { running: "2026.12.24", fixed_in: "2026.12.27", newest: "2026.12.28", url: "https://github.com/Mavericka-SARL/maverick-builds-app/releases/tag/2026.12.28" };

test("a platform administrator sees that security fixes are waiting", async ({ page }) => {
  await mockApi(page, { securityUpdate });
  await loadAs(page, "platform_admin");
  const banner = page.getByTestId("security-update-banner");
  await expect(banner).toBeVisible({ timeout: 15_000 });
  await expect(banner).toContainText("Security fixes are waiting.");
  await expect(banner).toContainText("This installation runs 2026.12.24, and release 2026.12.27 fixes security problems in it (the newest is 2026.12.28).");
  await expect(banner).toContainText("./setup.sh upgrade");
  await expect(banner.getByRole("link", { name: "What changed in 2026.12.27" })).toHaveAttribute("href", securityUpdate.url);
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/security-update-banner.png` });
});

test("nobody else sees it, and nothing shows when the installation is up to date", async ({ page }) => {
  await mockApi(page, { securityUpdate });
  await loadAs(page, "tenant_admin");
  await expect(page.getByRole("navigation", { name: "Primary" })).toBeVisible({ timeout: 15_000 });
  await expect(page.getByTestId("security-update-banner")).toHaveCount(0);
  await mockApi(page);
  await loadAs(page, "platform_admin");
  await expect(page.getByRole("navigation", { name: "Primary" })).toBeVisible({ timeout: 15_000 });
  await expect(page.getByTestId("security-update-banner")).toHaveCount(0);
});
