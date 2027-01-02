import { test, expect, S, Actor, forecastBase, libraryPath, login, shot } from "./fixtures";
import { settled, showDashboard } from "./scans";

// Consistency: one figure, one right, one word, the same on every surface.

const units = S.metrics.units as string;
const promo = S.metrics.promo as string;
const { market, product, month } = S.dims as Record<string, string>;
const demand = S.grid_id as string;

type Cells = { cells?: Record<string, number | null> };
type Series = { categories: { key: string; label: string }[]; series: { metric_id: string; values: (number | null)[] }[] };

function series(actor: Actor, metric: string, by: string, context: Record<string, string>, leaves = true) {
  const q = new URLSearchParams({ grid_def_id: demand, revision_id: S.revision_id, chart_type: "bar", dimension_id: by, metric_ids: metric, context: JSON.stringify(context) });
  if (leaves) q.set("hide_rollup_members", "1");
  return actor.call("GET", `/api/grid/series?${q}`) as Promise<Series>;
}

test("CON-01 One figure reads the same from the grid's cells, its chart and its total", async ({ anna }, info) => {
  // Germany's beverages in 2026: the leaf cells added up, the chart's twelve
  // months added up, and the one total a KPI tile or the AI Advisor reads.
  const grid = await anna.call("GET", `/api/grid?grid_def_id=${demand}&revision_id=${S.revision_id}&fields=cells&metric_ids=${units}`) as Cells;
  // The beverages are the products filed under BEV (codes BEV-001 …).
  const bev = (p: string) => /^BEV-\d+$/.test(p);
  let cells = 0;
  for (const [key, v] of Object.entries(grid.cells ?? {})) {
    const parts = key.split(":");
    if (parts[0] === units && parts.includes("DE") && parts.some(bev) && parts.some(p => /^2026-\d\d$/.test(p)) && typeof v === "number") cells += v;
  }
  const chart = await series(anna, units, month, { [market]: "DE", [product]: "BEV" });
  const months = chart.categories.map((c, i) => [c.key, chart.series[0].values[i]] as const).filter(([k]) => /^2026-\d\d$/.test(k));
  expect(months).toHaveLength(12);
  const fromChart = months.reduce((a, [, v]) => a + (v ?? 0), 0);
  const scope = JSON.stringify({ [market]: "DE", [product]: "BEV", [month]: "Y2026" });
  const totals = await anna.call("GET", `/api/grid?grid_def_id=${demand}&revision_id=${S.revision_id}&totals_only=1&scope=${encodeURIComponent(scope)}`);
  const total = totals.totals[units] as number;
  await info.attach("three-reads.json", { body: JSON.stringify({ cells, fromChart, total }), contentType: "application/json" });
  expect(cells).toBeGreaterThan(0);
  expect(Math.abs(fromChart - cells)).toBeLessThan(0.5);
  expect(Math.abs(total - cells)).toBeLessThan(0.5);
});

test("CON-02 A France-only planner sees France on every surface", async ({ page, request }, info) => {
  const felix = new Actor(request, "felix.fr");
  const grid = await felix.call("GET", `/api/grid?grid_def_id=${demand}&revision_id=${S.revision_id}&fields=cells&metric_ids=${units}`) as Cells;
  const keys = Object.keys(grid.cells ?? {});
  expect(keys.length).toBeGreaterThan(0);
  expect(keys.filter(k => k.split(":").includes("DE")), "grid cells of Germany").toEqual([]);
  const byMarket = await series(felix, units, market, {}, true);
  expect(byMarket.categories.map(c => c.key)).toEqual(["FR"]);
  const setup = await felix.call("GET", forecastBase);
  const offered = JSON.stringify(setup.filters ?? setup.dimensions ?? setup);
  expect(offered, "the Forecast widget offers Germany").not.toMatch(/"DE"/);
  const insights = await felix.call("GET", `/api/advisor/insights?model_id=${S.model_id}`);
  for (const i of insights.insights ?? []) expect(JSON.stringify(i.members ?? {}), `finding "${i.title}"`).not.toMatch(/"DE"/);
  // In the console: the dashboard's market choice offers France only.
  await login(page, "felix.fr");
  await showDashboard(page, "Demand forecast");
  await settled(page);
  await expect(page.locator("main")).not.toContainText("Germany");
  await shot(page, info, "felix-demand-forecast");
});

test("CON-03 A flag whose blank means none reads as 0 wherever it is read, and stays blank in the grid", async ({ dana, anna }) => {
  const metrics = await dana.call("GET", `/api/metrics?revision_id=${S.revision_id}`);
  const list = (Array.isArray(metrics) ? metrics : metrics.metrics) as { id: string; blank_as_zero?: boolean }[];
  expect(list.find(m => m.id === promo)?.blank_as_zero, "the promotion flag's setting").toBe(true);
  // Germany's Cola Classic: twelve months of 2026, a few with a promotion.
  const chart = await series(anna, promo, month, { [market]: "DE", [product]: "BEV-001" });
  const months = chart.categories.map((c, i) => [c.key, chart.series[0].values[i]] as const).filter(([k]) => /^2026-\d\d$/.test(k));
  expect(months).toHaveLength(12);
  expect(months.filter(([, v]) => v === null), "months the chart leaves blank").toEqual([]);
  const zeros = months.filter(([, v]) => v === 0).map(([k]) => k);
  expect(zeros.length).toBeGreaterThan(0);
  const grid = await anna.call("GET", `/api/grid?grid_def_id=${demand}&revision_id=${S.revision_id}&fields=cells&metric_ids=${promo}`) as Cells;
  for (const m of zeros) {
    const stored = Object.entries(grid.cells ?? {}).find(([k]) => { const p = k.split(":"); return p[0] === promo && p.includes("DE") && p.includes("BEV-001") && p.includes(m); });
    expect(stored?.[1] ?? null, `the grid cell of ${m}`).toBeNull();
  }
  const setup = await anna.call("GET", forecastBase);
  const feature = (setup.features ?? []).find((f: { metric_id: string }) => f.metric_id === promo);
  if (feature) expect([feature.blank, feature.blank_by_metric]).toEqual(["zero", true]);
});

test("CON-04 One word for one thing: algorithms, revisions, and no engine's name", async ({ page }, info) => {
  const seen: Record<string, string> = {};
  await login(page, "dana.dev");
  await page.getByRole("button", { name: "Library", exact: true }).click();
  await settled(page);
  seen.library = await page.locator("main").innerText();
  await page.getByRole("button", { name: "AI Advisor", exact: true }).click();
  await settled(page);
  seen.advisor = await page.locator("main").innerText();
  await page.getByRole("button", { name: "Models", exact: true }).click();
  await settled(page);
  seen.models = await page.locator("main").innerText();
  await login(page, "anna.de");
  for (const d of ["Demand forecast", "Capacity plan"]) {
    await showDashboard(page, d);
    await settled(page);
    seen[d] = await page.locator("main").innerText();
  }
  await info.attach("texts.json", { body: JSON.stringify(seen, null, 1), contentType: "application/json" });
  for (const [where, text] of Object.entries(seen)) {
    expect(text, `${where}: the engine's name`).not.toMatch(/Forecasting Engine/i);
  }
  for (const where of ["library", "Demand forecast", "Capacity plan"]) {
    // "The theta method" is that algorithm's own name, not a word for an algorithm.
    const text = seen[where].replace(/\btheta method\b/gi, "");
    expect(text, `${where}: "method" where it means an algorithm`).not.toMatch(/\bmethods?\b/i);
  }
  expect(seen.models, "Models: a model's revisions called versions").not.toMatch(/\bversions?\b/i);
});

test("CON-05 Numbers are written alike: whole from 1,000 up, euros with their sign", async ({ page }, info) => {
  await login(page, "anna.de");
  for (const d of ["Demand forecast", "Capacity plan"]) {
    await showDashboard(page, d);
    await settled(page);
    const text = await page.locator("main").innerText();
    expect(text.match(/\b\d{1,3}(?:,\d{3})+\.\d+\b/g) ?? [], `${d}: a figure of 1,000 or more with decimals`).toEqual([]);
    if (d === "Capacity plan") {
      // The plan's figures show once a plan exists for the dashboard's choices.
      const check = page.getByRole("region", { name: "Step 4: Check the plan" }).first();
      if (await check.getByText(/No plan for these choices yet/).isVisible()) {
        await page.getByRole("button", { name: "Run optimisation" }).first().click();
      }
      await expect(check, "the plan's margin in euros").toContainText(/€\s?\d/, { timeout: 120_000 });
      const shown = await check.innerText();
      expect(shown.match(/\b\d{1,3}(?:,\d{3})+\.\d+\b/g) ?? [], "the plan: a figure of 1,000 or more with decimals").toEqual([]);
    }
    await shot(page, info, d);
  }
});

test("CON-06 The widgets offer only what the Library has switched on", async ({ anna, dana }) => {
  const lib = await dana.call("GET", libraryPath);
  const on = new Set((lib.methods as { id: string; setting?: { enabled?: boolean } }[]).filter(m => m.setting?.enabled !== false).map(m => m.id));
  const setup = await anna.call("GET", forecastBase);
  const offered = ((setup.methods ?? setup.algorithms ?? []) as ({ id: string } | string)[]).map(m => typeof m === "string" ? m : m.id);
  expect(offered.length).toBeGreaterThan(0);
  expect(offered.filter(id => !on.has(id)), "algorithms offered but switched off in the Library").toEqual([]);
});
