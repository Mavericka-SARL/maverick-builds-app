/**
 * The AI Developer's Sessions column is resized like the console's sidebar
 * (owner, 2026-11-29: "this column should also be adjustable"): dragged on its
 * right edge, remembered after a reload, stepped with ← and →, and put back
 * to its default by a double-click.
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

async function openAi(page: Page) {
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/ai/sessions*", (route) => route.fulfill(json([])));
  await page.route("**/api/ai/settings", (route) => route.fulfill(json({ provider: "openai", model: "gpt-5-mini", has_key: true })));
  await page.getByRole("button", { name: "AI Developer" }).click();
}

test("the Sessions column is dragged wider, kept after a reload, stepped by keys and reset by a double-click", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "developer");
  await openAi(page);
  const handle = page.getByRole("separator", { name: "Resize the sessions column" });
  await expect(handle).toBeVisible({ timeout: 15_000 });
  const column = page.getByText("Sessions", { exact: true }).locator("xpath=ancestor::div[contains(@style,'border-right')][1]");
  const width = async () => Math.round((await column.boundingBox())!.width);
  expect(await width()).toBe(200);

  const box = (await handle.boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + 200);
  await page.mouse.down();
  await page.mouse.move(box.x + box.width / 2 + 120, box.y + 200, { steps: 6 });
  await page.mouse.up();
  await expect.poll(width).toBe(320);
  await expect(handle).toHaveAttribute("aria-valuenow", "320");

  await page.reload();
  await page.waitForLoadState("networkidle");
  await openAi(page);
  await expect.poll(width).toBe(320);

  await handle.focus();
  await page.keyboard.press("ArrowLeft");
  await expect.poll(width).toBe(304);

  await handle.dblclick();
  await expect.poll(width).toBe(200);
});
