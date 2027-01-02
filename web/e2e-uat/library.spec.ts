import type { Method, Registration } from "./contracts";
import { test, expect, S, Actor, forecastBase, libraryPath, login, shot } from "./fixtures";

test("LIB-01 Developer finds all Library tabs, method metadata and searchable lists", async ({ page }, info) => {
  await login(page, "dana.dev");
  await page.getByRole("button", { name: "Library", exact: true }).click();
  for (const name of ["Algorithms", "Remote algorithms", "Custom algorithms", "Recent runs"]) {
    await expect(page.getByRole("button", { name, exact: true })).toBeVisible();
  }
  for (const name of ["Name", "Kind", "Description", "Version", "Licence", "What it can do", "Runs on", "On", "Pinned version"]) {
    await expect(page.getByRole("columnheader", { name, exact: true }).first()).toBeVisible();
  }
  const rows = page.locator("table").first().locator("tbody tr");
  const search = page.getByPlaceholder(/Search algorithms/);
  await expect(rows).not.toHaveCount(0);
  const count = await rows.count();
  await search.fill("CHRONOS pretrained");
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText("Chronos");
  await search.fill("no-such-method-uat");
  await expect(rows).toHaveCount(0);
  await search.fill("");
  await expect(rows).toHaveCount(count);
  await shot(page, info, "library-metadata");
});

test("LIB-02 Developer switches a method off/on and pins it; changes persist and are audited", async ({ page, dana }, info) => {
  const lib = await dana.call("GET", libraryPath);
  const method = lib.methods.find((m: Method) => m.id === "auto_theta");
  const endpoint = `/api/forecasting/library/${method.id}?model_id=${S.model_id}`;
  const original = { enabled: method.setting.enabled, pinned_version: method.setting.pinned_version || "" };
  try {
    await login(page, "dana.dev");
    await page.getByRole("button", { name: "Library", exact: true }).click();
    await page.getByPlaceholder(/Search algorithms/).fill("AutoTheta");
    const row = page.locator("table tbody tr").filter({ hasText: method.name }).first();
    const toggle = row.getByRole("switch");
    await expect(toggle).toBeVisible();
    if (!original.enabled) await toggle.click();
    await expect(toggle).toBeChecked();
    await toggle.click();
    await expect.poll(async () => (await dana.call("GET", libraryPath)).methods.find((m: Method) => m.id === method.id).setting.enabled).toBe(false);
    const setup = await new Actor(dana.request).call("GET", forecastBase);
    expect(setup.methods.map((m: Method) => m.id)).not.toContain(method.id);
    await toggle.click();
    await expect.poll(async () => (await dana.call("GET", libraryPath)).methods.find((m: Method) => m.id === method.id).setting.enabled).toBe(true);
    const pin = row.getByRole("checkbox");
    if (await pin.isChecked()) { await pin.click(); await expect(pin).not.toBeChecked(); }
    await pin.click();
    await expect(pin).toBeChecked();
    const changed = await dana.call("GET", libraryPath);
    expect(changed.methods.find((m: Method) => m.id === method.id).setting.pinned_version).toBe(method.version);
    expect(changed.changes.some((c: { change: { method: string }; revision_id: string; by: string }) => c.change.method === method.id && c.revision_id === S.revision_id && c.by)).toBe(true);
    await shot(page, info, "method-pinned");
  } finally { await dana.call("PUT", endpoint, original); }
});

test("LIB-03 Remote registration keeps credentials private and reports tested version and call evidence", async ({ page, dana }, info) => {
  const remote = await dana.call("GET", `/api/forecasting/remote-methods?model_id=${S.model_id}`);
  expect(remote.protocol).toBe("mvx-forecast/1");
  expect(remote.remote_methods.length).toBeGreaterThan(0);
  const registered = remote.remote_methods[0];
  expect(registered.credential_set).toBe(true);
  for (const m of remote.remote_methods) {
    expect(m.secret).toBeUndefined();
    expect(m.credential).toBeUndefined();
    expect(m.tested_at).toBeTruthy();
    expect(m.tested_version).toBe(m.version);
  }
  await login(page, "dana.dev");
  await page.getByRole("button", { name: "Library", exact: true }).click();
  await page.getByRole("button", { name: "Remote algorithms", exact: true }).click();
  await expect(page.getByText(registered.name, { exact: true }).first()).toBeVisible();
  await shot(page, info, "remote-methods");
});

test("LIB-04 Custom methods show passing and rejected sandbox tests with reasons", async ({ page, dana }, info) => {
  const data = await dana.call("GET", `/api/forecasting/custom-methods?model_id=${S.model_id}`);
  expect(data.allowed).toBe(true);
  expect(data.custom_methods.some((m: Registration) => m.tested_version === m.version)).toBe(true);
  const rejected = data.custom_methods.filter((m: Registration) => m.test_result?.passed === false);
  expect(rejected.length).toBeGreaterThan(0);
  expect(rejected.every((m: Registration) => m.test_result || m.test_error)).toBe(true);
  await login(page, "dana.dev");
  await page.getByRole("button", { name: "Library", exact: true }).click();
  await page.getByRole("button", { name: "Custom algorithms", exact: true }).click();
  await expect(page.getByText(/Seasonal mean/).first()).toBeVisible();
  await shot(page, info, "custom-methods");
});

test("LIB-05 Recent runs can be searched and show revision and execution times", async ({ page }, info) => {
  await login(page, "dana.dev");
  await page.getByRole("button", { name: "Library", exact: true }).click();
  await page.getByRole("button", { name: "Recent runs", exact: true }).click();
  const search = page.getByPlaceholder(/Search runs/);
  await search.fill("optimise succeeded");
  const rows = page.locator("table").filter({ has: page.getByRole("columnheader", { name: "Queued", exact: true }) }).locator("tbody tr");
  await expect(rows.first()).toContainText("Optimisation");
  for (const row of await rows.all()) { await expect(row).toContainText("succeeded"); }
  await expect(page.getByRole("columnheader", { name: /Revision/ }).first()).toBeVisible();
  await shot(page, info, "recent-runs");
  await search.fill("no-such-run-uat");
  await expect(rows).toHaveCount(0);
});

test("LIB-06 Business user cannot change model methods or register code", async ({ anna }) => {
  expect((await anna.raw("PUT", `/api/forecasting/library/auto_theta?model_id=${S.model_id}`, { enabled: false })).status).toBe(403);
  expect((await anna.raw("POST", "/api/forecasting/custom-methods", { model_id: S.model_id, name: "UAT forbidden" })).status).toBe(403);
  expect((await anna.raw("POST", "/api/forecasting/remote-methods", { model_id: S.model_id, name: "UAT forbidden" })).status).toBe(403);
});

test("LIB-07 Remote method runs its protocol test and logs status without returning a credential", async ({ dana }, info) => {
  const remote = (await dana.call("GET", `/api/forecasting/remote-methods?model_id=${S.model_id}`)).remote_methods[0];
  const base = `/api/forecasting/remote-methods/${remote.id}`;
  const result = await dana.call("POST", `${base}/test?model_id=${S.model_id}`, {});
  expect(result.passed, JSON.stringify(result)).toBe(true);
  const calls = await dana.call("GET", `${base}/calls?model_id=${S.model_id}`);
  expect(calls.calls.length).toBeGreaterThan(0);
  const latest = calls.calls[0];
  expect(latest).not.toHaveProperty("secret");
  expect(latest).not.toHaveProperty("credential");
  await info.attach("remote-test.json", { body: JSON.stringify(result), contentType: "application/json" });
});

test("LIB-08 Custom method is retested by the actual sandbox worker", async ({ dana }, info) => {
  const path = `/api/forecasting/custom-methods?model_id=${S.model_id}`;
  // The sandbox's own: a method that runs at the AI provider (stage 7) is not
  // what this case checks.
  const method = (await dana.call("GET", path)).custom_methods.find((m: Registration) => m.tested_version === m.version && (m.runs_in ?? "sandbox") === "sandbox");
  expect(method).toBeTruthy();
  await dana.call("POST", `/api/forecasting/custom-methods/${method.id}/test?model_id=${S.model_id}`, {});
  let tested = method;
  await expect.poll(async () => {
    tested = (await dana.call("GET", path)).custom_methods.find((m: Registration) => m.id === method.id);
    return !!tested.test_job_id;
  }, { timeout: 90_000, intervals: [500, 1000, 1500] }).toBe(false);
  expect(tested.tested_version, JSON.stringify(tested.test_result)).toBe(tested.version);
  expect(tested.test_result.passed).toBe(true);
  await info.attach("sandbox-test.json", { body: JSON.stringify(tested.test_result), contentType: "application/json" });
});
