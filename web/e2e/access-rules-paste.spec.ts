/**
 * Access rules: one row's level pasted onto chosen rows, as in a spreadsheet
 * (owner, 2026-11-29): set a level (or click a name), ⌘/Ctrl+C, choose others
 * — Shift-click a range of names, ⌘/Ctrl-click one by one — and ⌘/Ctrl+V.
 * Choosing changes nothing; the paste is a draft, saved by Save rules.
 *
 * Self-contained: CI runs without a gateway.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

test("access rules: one row's level pasted onto a range and a ⌘/Ctrl-clicked row", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "finance");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Access Rules", exact: true }).click();
  await page.getByLabel("Select user").selectOption("u-1");
  await page.getByRole("button", { name: "Expand all", exact: true }).click();
  const rows = page.locator("tbody tr").filter({ has: page.getByLabel("Access level") });
  await expect(rows.nth(3)).toBeVisible();
  const level = (i: number) => rows.nth(i).getByLabel("Access level");
  const name = (i: number) => rows.nth(i).locator("td").first();

  await level(0).selectOption("read");
  await name(0).click(); // the row to copy (choosing a level with the mouse focuses the table the same way)
  await page.keyboard.press("ControlOrMeta+c");
  await name(2).click({ modifiers: ["Shift"] });
  await name(3).click({ modifiers: ["ControlOrMeta"] });
  await expect(level(1)).toHaveValue("write"); // chosen, not changed
  await page.keyboard.press("ControlOrMeta+v");
  for (const i of [0, 1, 2, 3]) await expect(level(i)).toHaveValue("read");
  await expect(level(4)).toHaveValue("write");

  const saved = page.waitForRequest((r) => r.method() === "PUT" && r.url().includes("/access-rules"));
  await page.getByRole("button", { name: "Save rules" }).click();
  const body = (await saved).postDataJSON();
  const rules = body.rules as { rule_type: string; ref_id: string; access: string }[];
  // The four rows pasted (the mock person already reads metric m2).
  expect(rules.filter((r) => r.rule_type === "dimension_member" && r.access === "read").map((r) => r.ref_id).sort())
    .toEqual(["dm-mkt", "dm-ops", "dm-root", "dm-sales"]);
});
