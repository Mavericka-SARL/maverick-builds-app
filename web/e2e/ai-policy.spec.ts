/**
 * Admin › AI keys: a workspace's AI switch — on, off, or only through chosen
 * providers — set by its administrator. Self-contained.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const catalog = [
  { key: "openai", name: "OpenAI" }, { key: "anthropic", name: "Anthropic" }, { key: "google", name: "Google" },
  { key: "mistral", name: "Mistral" }, { key: "deepseek", name: "DeepSeek" },
];

test("an administrator allows AI only through a chosen provider", async ({ page }) => {
  let sent: unknown = null;
  await mockApi(page);
  await page.route((u) => u.pathname === "/api/admin/ai-policy", (r) => {
    if (r.request().method() === "PUT") {
      sent = r.request().postDataJSON();
      return r.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ mode: "only", providers: ["anthropic"], updated_at: "2026-12-26T10:00:00Z", catalog }) });
    }
    return r.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ mode: "on", providers: null, catalog }) });
  });
  await loadAs(page, "tenant_admin");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "AI keys", exact: true }).click();
  const card = page.getByTestId("ai-policy");
  await expect(card).toBeVisible({ timeout: 15_000 });
  await expect(card.getByRole("radio", { name: /^On Every/ })).toBeChecked();
  await expect(card.getByRole("button", { name: "Save" })).toBeDisabled();

  await card.getByRole("radio", { name: /^Only these providers/ }).check();
  // Nothing ticked yet: nothing to save.
  await expect(card.getByRole("button", { name: "Save" })).toBeDisabled();
  await card.getByRole("checkbox", { name: "Anthropic" }).check();
  await card.getByRole("button", { name: "Save" }).click();
  await expect(card.getByRole("checkbox", { name: "Anthropic" })).toBeChecked();
  await expect(card.getByRole("button", { name: "Save" })).toBeDisabled();
  expect(sent).toEqual({ mode: "only", providers: ["anthropic"] });
});
