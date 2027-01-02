import type { Method, PlanCell } from "./contracts";
import { test, expect, S, Actor, optBase, optWidgets, libraryPath, cellValue, protectCells, login, openDashboard, shot } from "./fixtures";

// Independent oracle for this demonstration's bounded, equal-unit-capacity
// allocation: rank each month's products by their live margin, fill each up
// to its live maximum. This does not call either optimisation solver.
async function expectedObjective(anna: Actor, capacity: number) {
  const metrics = S.stage5.metrics;
  const grid = await anna.grid([metrics.unit_margin, metrics.max_units]);
  let total = 0;
  for (const month of Object.keys(S.stage5.capacity)) {
    let left = capacity;
    const products: { margin: number; max: number }[] = S.stage5.products.map((p: string) => {
      const dims = { [S.dims.market]: "DE", [S.dims.product]: p, [S.dims.month]: month, [S.stage3.scenario]: "OPTIMISED" };
      return { margin: cellValue(grid, metrics.unit_margin, dims)!, max: cellValue(grid, metrics.max_units, dims)! };
    }).sort((a: { margin: number }, b: { margin: number }) => b.margin - a.margin);
    for (const p of products) {
      expect(Number.isFinite(p.margin) && Number.isFinite(p.max)).toBe(true);
      const take = Math.min(left, p.max);
      total += take * p.margin;
      left -= take;
    }
  }
  return total;
}

for (const solver of ["highs", "cp_sat"] as const) {
  test(`OPT-01-${solver} Real solver returns the independently calculated optimum and respects every bound`, async ({ anna }, info) => {
    const base = optBase(optWidgets[solver]);
    const setup = await anna.call("GET", base);
    const capacity = setup.limits[0].bound.value;
    const expected = await expectedObjective(anna, capacity);
    const job = await anna.job(base, {});
    const r = job.result;
    expect(r.status).toBe("optimal");
    expect(r.proven_optimal).toBe(true);
    expect(r.objective.value).toBeCloseTo(expected, 5);
    expect(r.solver.id).toBe(solver);
    expect(r.solver.version).toBeTruthy();
    expect(r.decisions.cells).toHaveLength(150);
    for (const c of r.decisions.cells) {
      expect(c.key[S.dims.market]).toBe("DE");
      expect(c.after).toBeGreaterThanOrEqual(c.lower - 1e-7);
      expect(c.after).toBeLessThanOrEqual(c.upper + 1e-7);
      if (solver === "cp_sat") expect(c.after).toBe(Math.round(c.after));
    }
    for (const l of r.limits) for (const g of l.groups) expect(g.after).toBeLessThanOrEqual(g.bound + 1e-7);
    await info.attach("independent-optimum.json", { body: JSON.stringify({ solver, capacity, expected, actual: r.objective.value, job_id: job.id }), contentType: "application/json" });
  });
}

test("OPT-02 Planner changes capacity for one run and cannot change the definition", async ({ anna }) => {
  const base = optBase();
  const before = await anna.call("GET", base);
  const capacity = Math.floor(before.limits[0].bound.value * 0.8);
  const job = await anna.job(base, { limit_values: { "0": capacity } });
  expect(job.result.objective.value).toBeCloseTo(await expectedObjective(anna, capacity), 5);
  expect((await anna.call("GET", base)).limits[0].bound.value).toBe(before.limits[0].bound.value);
  for (const body of [
    { solver: "cp_sat" }, { limit_values: { "99": 1 } }, { filters: { [S.dims.month]: ["2027-02"] } },
  ]) expect((await anna.raw("POST", base + "/runs", body)).status).toBe(400);
  expect((await anna.raw("POST", optBase(optWidgets.cp_sat) + "/runs", { limit_values: { "0": 1 } })).status).toBe(400);
});

test("OPT-03 Impossible minimum reports infeasible, identifies a limit and cannot be saved", async ({ anna }, info) => {
  const base = optBase(optWidgets.infeasible);
  const job = await anna.job(base, {});
  expect(job.result.status).toBe("infeasible");
  expect(job.result.proven_optimal).toBe(false);
  expect(job.result.limits.some((l: { groups: { cannot_be_met: boolean }[] }) => l.groups.some((g: { cannot_be_met: boolean }) => g.cannot_be_met))).toBe(true);
  const before = await anna.grid([S.stage3.planned_units]);
  expect((await anna.raw("POST", `${base}/runs/${job.id}/save`, {})).status).toBe(409);
  expect((await anna.grid([S.stage3.planned_units])).cells).toEqual(before.cells);
  await info.attach("infeasible-result.json", { body: JSON.stringify(job.result, null, 2), contentType: "application/json" });
});

test("OPT-04 Restricted market and other users/widgets cannot run, read or save another plan", async ({ anna, request }) => {
  const job = await anna.job(optBase(), {});
  const foreign = new Actor(request, "felix.fr");
  const denied = await foreign.raw("POST", optBase() + "/runs", {});
  expect([400, 403], JSON.stringify(denied)).toContain(denied.status);
  for (const actor of [new Actor(request, "ben.de"), foreign]) {
    for (const [method, suffix] of [["GET", ""], ["POST", "/save"]]) {
      const r = await actor.raw(method, `${optBase()}/runs/${job.id}${suffix}`, method === "POST" ? {} : undefined);
      expect([403, 404], JSON.stringify(r)).toContain(r.status);
    }
  }
  const crossWidget = await anna.raw("GET", `${optBase(optWidgets.cp_sat)}/runs/${job.id}`);
  expect([403, 404], JSON.stringify(crossWidget)).toContain(crossWidget.status);
});

test("OPT-05 Off or mismatched pinned solver refuses a new run", async ({ dana, anna }) => {
  const lib = await dana.call("GET", libraryPath);
  const solver = lib.optimisation.find((m: Method) => m.id === "highs");
  const path = `/api/forecasting/library/highs?model_id=${S.model_id}`;
  const original = { enabled: solver.setting.enabled, pinned_version: solver.setting.pinned_version || "" };
  try {
    for (const setting of [{ enabled: false }, { enabled: true, pinned_version: "highspy==uat-nonexistent+adapter.1" }]) {
      await dana.call("PUT", path, setting);
      const r = await anna.raw("POST", optBase() + "/runs", {});
      expect([400, 409], JSON.stringify(r)).toContain(r.status);
      expect(r.body.error).toBeTruthy();
    }
  } finally { await dana.call("PUT", path, original); }
});

test("OPT-06 Preview is read-only; save writes exact plan values as the planner, then restores", async ({ anna }, info) => {
  const job = await anna.job(optBase(), {});
  const refs = job.result.decisions.cells.map((c: PlanCell) => ({ metric_id: S.stage3.planned_units,
    dim_codes: { ...c.key, [S.dims.month]: c.period } }));
  const restore = await protectCells(anna, refs, info);
  try {
    const before = await anna.grid([S.stage3.planned_units]);
    const pv = await anna.call("POST", `${optBase()}/runs/${job.id}/preview`, {});
    expect(pv.can_save).toBe(true);
    expect(pv.cells).toBe(150);
    expect((await anna.grid([S.stage3.planned_units])).cells).toEqual(before.cells);
    const answer = await anna.call("POST", `${optBase()}/runs/${job.id}/save`, {});
    expect(answer.cells).toBe(150);
    const grid = await anna.grid([S.stage3.planned_units]);
    for (const c of job.result.decisions.cells) {
      expect(cellValue(grid, S.stage3.planned_units, { ...c.key, [S.dims.month]: c.period })).toBeCloseTo(c.after, 7);
    }
    const reread = await anna.call("GET", `${optBase()}/runs/${job.id}`);
    expect(reread.applications.length).toBeGreaterThan(0);
    expect(reread.requested_by).toBe(S.users["anna.de"].id);
    await info.attach("optimisation-save.json", { body: JSON.stringify(answer), contentType: "application/json" });
  } finally { await restore(); }
});

test("OPT-07 Planner runs from the dashboard, reads visual explanations and searches plan values", async ({ page }, info) => {
  await login(page);
  await openDashboard(page, "Capacity plan");
  const panel = page.locator("[data-optimisation-run]").first();
  for (const title of ["What it plans", "Your choices", "Run the optimisation", "Check the plan"]) {
    await expect(panel.getByText(title, { exact: true })).toBeVisible();
  }
  // The run shown has loaded (its choices set the form) before anything is changed.
  await expect(panel).toHaveAttribute("data-optimisation-status", "succeeded", { timeout: 30_000 });
  await expect(panel.getByText(/You changed your choices/)).toHaveCount(0);
  await panel.getByLabel("Monthly capacity: bound").fill("4700");
  await expect(panel.getByText(/You changed your choices since this plan was made/)).toBeVisible();
  const old = await panel.getAttribute("data-optimisation-run");
  await panel.getByRole("button", { name: "Run optimisation", exact: true }).click();
  await expect(panel).not.toHaveAttribute("data-optimisation-run", old!);
  await expect(panel).toHaveAttribute("data-optimisation-status", "succeeded", { timeout: 150_000 });
  await expect(panel.getByText("Optimal", { exact: true })).toBeVisible();
  await expect(panel.getByText(/You changed your choices/)).toHaveCount(0);
  for (const text of ["Objective (higher is better)", "Values that change", "Limits at their limit", "Units (planned) by period", "The plan by product and period"]) {
    await expect(panel.getByText(text, { exact: true }).first()).toBeVisible();
  }
  await expect(panel.locator(".recharts-bar-rectangle").first()).toBeVisible();
  await panel.locator("summary").filter({ hasText: /^Each value/ }).click();
  await panel.getByRole("searchbox", { name: "Search the values", exact: true }).fill("BEV-001");
  const table = panel.locator("table").filter({ has: page.getByRole("columnheader", { name: "This plan", exact: true }) });
  await expect(table.locator("tbody tr").first()).toContainText("Cola Classic 1.5 l");
  await expect(panel.getByRole("button", { name: /^Save [\d,]+ values$/ })).toBeEnabled();
  await shot(page, info, "optimisation-plan-and-search");
});
