import type { Page } from "@playwright/test";
import type { Method } from "./contracts";
import { test, expect, S, login, shot } from "./fixtures";

async function designer(page: Page, name: string) {
  await page.getByRole("button", { name: "Dashboards", exact: true }).click();
  const title = page.getByRole("button", { name, exact: true });
  const row = title.locator("xpath=ancestor::div[contains(@class,'mvx-admin-object')][1]");
  await row.getByRole("button", { name: "Design", exact: true }).click();
  await expect(page.getByLabel("Dashboard design canvas")).toBeVisible();
}

test("DES-01 Forecast and Optimisation are separate searchable widget types", async ({ page }, info) => {
  await login(page, "dana.dev");
  await designer(page, "Demand forecast");
  const insert = page.getByRole("button", { name: "Insert widget", exact: true });
  await insert.click();
  const dialog = page.getByRole("dialog", { name: "Insert widget", exact: true });
  await expect(dialog.getByRole("option", { name: /^Forecast / })).toBeVisible();
  await expect(dialog.getByRole("option", { name: /^Optimisation / })).toBeVisible();
  await shot(page, info, "separate-widget-types");
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(insert).toBeFocused();
});

test("DES-02 Forecast settings search model grids and existing metrics; Escape keeps the property panel", async ({ page }, info) => {
  await login(page, "dana.dev");
  await designer(page, "Demand forecast");
  await page.locator('.mvx-canvas-widget[aria-label^="Forecast widget:"]').first().click();
  const panel = page.locator(".mvx-property-panel");
  await expect(panel.getByRole("button", { name: "Grid", exact: true })).toBeVisible();
  await expect(panel.getByText("Accuracy saved with a forecast", { exact: true })).toBeVisible();
  await expect(panel.getByRole("combobox", { name: "Learn up to", exact: true })).toBeVisible();
  await panel.getByRole("button", { name: "Saved into", exact: true }).click();
  const list = panel.getByRole("listbox", { name: "Saved into", exact: true });
  await list.getByRole("searchbox").fill("Units (planned)");
  await expect(list.getByRole("option")).toHaveCount(1);
  await page.keyboard.press("Escape");
  await expect(list).toHaveCount(0);
  await expect(panel).toBeVisible();
  await expect(panel.getByRole("button", { name: "Accuracy saved into", exact: true })).toHaveCount(2);
  await expect(panel.getByRole("checkbox", { name: /People may drag forecast points/ })).toBeChecked();
  await shot(page, info, "forecast-designer-settings");
});

test("DES-03 Optimisation settings use model inputs, Library solvers and developer-controlled limits", async ({ page, dana }, info) => {
  const library = await dana.call("GET", `/api/forecasting/library?model_id=${S.model_id}`);
  await login(page, "dana.dev");
  await designer(page, "Capacity plan");
  await page.locator('.mvx-canvas-widget[aria-label^="Optimisation widget:"]').first().click();
  const panel = page.locator(".mvx-property-panel");
  for (const text of ["The cells to decide", "The objective", "Limits", "People may narrow the slice by"]) {
    await expect(panel.getByText(text, { exact: true })).toBeVisible();
  }
  await panel.getByRole("button", { name: "Metric decided", exact: true }).click();
  const list = panel.getByRole("listbox", { name: "Metric decided", exact: true });
  await list.getByRole("searchbox").fill("Units (planned)");
  await expect(list.getByRole("option")).toHaveCount(1);
  await page.keyboard.press("Escape");
  const solver = panel.locator("select").filter({ has: page.locator('option[value="highs"]') });
  for (const m of library.optimisation.filter((m: Method) => m.usable)) await expect(solver.locator(`option[value="${m.id}"]`)).toHaveText(m.name);
  await shot(page, info, "optimisation-designer-settings");
});

test("DES-04 Large model lists are searchable and compact; Escape does not close settings", async ({ page }, info) => {
  expect(S.wide_model?.model_id, "Build the kit's wide_model.py fixture first").toBeTruthy();
  await login(page, "dana.dev", S.wide_model.model_id);
  await designer(page, "Wide test");
  await page.getByText(/Not set up: choose what it offers/).first().click();
  const panel = page.locator(".mvx-property-panel");
  await expect(panel.getByText(/100 metrics · 30 dimensions/)).toBeVisible();
  await panel.getByRole("searchbox", { name: "Search Metrics people may forecast", exact: true }).fill("revenue");
  await expect(panel.getByText("20 match", { exact: true })).toBeVisible();
  await expect(panel.getByRole("listbox").getByRole("option")).toHaveCount(20);
  await shot(page, info, "wide-model-before-escape");
  await page.keyboard.press("Escape");
  await expect(panel.getByRole("listbox")).toHaveCount(0);
  await expect(panel).toBeVisible();
  await shot(page, info, "wide-model-search");
});
