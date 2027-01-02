import { defineConfig, devices } from "@playwright/test";

// Live UAT only: deliberately separate from the mocked e2e suite. The review
// kit must already be running. Never start, reset or stop somebody else's kit.
export default defineConfig({
  testDir: "./e2e-uat",
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 180_000,
  expect: { timeout: 15_000 },
  outputDir: "./test-results/uat",
  reporter: [
    ["list"],
    ["html", { outputFolder: "playwright-report/uat", open: "never" }],
    ["json", { outputFile: "test-results/uat-results.json" }],
  ],
  use: {
    ...devices["Desktop Chrome"],
    baseURL: process.env.UAT_WEB_URL || "http://localhost:5191",
    viewport: { width: 1500, height: 1100 },
    locale: "en-GB",
    actionTimeout: 15_000,
    navigationTimeout: 30_000,
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
  },
});
