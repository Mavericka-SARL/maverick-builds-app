/**
 * A model with no revision yet (/api/demo's no_revision, O238): the business
 * consoles say so and offer the Models tab, instead of "Cannot reach
 * gateway" with no way back to another model.
 */
import { test, expect } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

test("a business user who picked a model with no revision is told so and can switch", async ({ page }) => {
  await mockApi(page);
  await page.route("**/api/demo**", (route) => route.fulfill({
    status: 200, contentType: "application/json",
    body: JSON.stringify({ app_id: "app-1", model_id: "model-new", revision_id: "", revision: "", no_revision: true,
      actor: { user_id: "u1", email: "dh@test", display_name: "Dee", roles: ["business_user"] } }),
  }));
  await loadAs(page, "dept_head");
  await expect(page.getByText("This model has no revision yet: a developer starts it. Until then, choose another model.")).toBeVisible({ timeout: 15_000 });
  await expect(page.getByText(/Cannot reach gateway/)).toHaveCount(0);
  await page.getByRole("button", { name: "Choose another model" }).click();
  await expect(page.getByText("This model has no revision yet", { exact: false })).toHaveCount(0);
});
