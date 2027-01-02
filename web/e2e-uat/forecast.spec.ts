import type { ForecastSeries, Method } from "./contracts";
import { test, expect, S, Actor, forecastBase, cellValue, protectCells, login, openDashboard, shot } from "./fixtures";

const requestBody = () => ({
  metric_id: S.metrics.units, horizon: 6, selection: "auto", methods: ["seasonal_naive", "auto_ets"],
  filters: { [S.dims.market]: ["DE"], [S.dims.product]: ["BEV-001", "BEV-002"] },
});

test("FCT-01 Restricted planner sees only authorised members and existing forecast destinations", async ({ anna, dana }) => {
  const setup = await anna.call("GET", forecastBase);
  expect(setup.configured).toBe(true);
  expect(setup.service_status.state).toBe("running");
  const market = setup.filters.find((f: { dimension_id: string; members: { code: string }[] }) => f.dimension_id === S.dims.market);
  expect(market.members.map((m: { code: string }) => m.code)).toContain("DE");
  expect(market.members.map((m: { code: string }) => m.code)).not.toContain("FR");
  const metrics = await dana.call("GET", `/api/metrics?revision_id=${S.revision_id}`);
  for (const d of setup.destinations) expect(metrics.find((m: { id: string; is_input: boolean }) => m.id === d.metric_id)?.is_input).toBe(true);
  expect(setup.accuracy[S.metrics.units]).toBe(2);
});

test("FCT-02 Forecast rejects hidden slices, excessive horizons, foreign metrics and unoffered methods", async ({ anna }) => {
  const setup = await anna.call("GET", forecastBase);
  const cases = [
    { ...requestBody(), filters: { [S.dims.market]: ["FR"] } },
    { ...requestBody(), horizon: setup.horizon.max + 1 },
    { ...requestBody(), metric_id: S.stage3.planned_units },
    { ...requestBody(), methods: ["not-a-method"] },
  ];
  for (const input of cases) {
    const r = await anna.raw("POST", forecastBase + "/runs", input);
    expect([400, 403], JSON.stringify(r)).toContain(r.status);
    expect(r.body.error).toBeTruthy();
  }
});

test("FCT-03 Real forecast compares baseline, chooses by backtest, returns intervals and traceable provenance", async ({ anna }, info) => {
  const job = await anna.job(forecastBase, requestBody());
  const r = job.result;
  expect(job.requested_by).toBe(S.users["anna.de"].id);
  for (const k of ["created_at", "started_at", "data_read_at", "finished_at"]) expect(Date.parse(job[k])).toBeGreaterThan(0);
  expect(job.revision_id).toBe(S.revision_id);
  expect(r.series).toHaveLength(2);
  expect(r.time.periods).toHaveLength(6);
  expect(r.methods.map((m: Method) => m.id)).toContain("seasonal_naive");
  expect(r.provenance.engine_version).toBeTruthy();
  expect(r.provenance.read_etag).toBeTruthy();
  for (const s of r.series) {
    expect(s.key[S.dims.market]).toBe("DE");
    const scores = Object.values(s.scores as ForecastSeries["scores"]).map(score => score.wape).filter(v => v !== null);
    expect(s.scores[s.selected].wape).toBeCloseTo(Math.min(...scores), 9);
    const baseline = s.forecasts.seasonal_naive;
    for (let i = 0; i < 6; i++) expect(baseline.mean[i]).toBe(s.history[s.history.length - 12 + i]);
    for (const m of r.methods.filter((m: Method) => !m.failed)) {
      expect(m.version).toBeTruthy();
      const forecast = s.forecasts[m.id];
      expect(forecast.mean).toHaveLength(6);
      expect(forecast.mean.every(Number.isFinite)).toBe(true);
      for (const level of ["80", "95"]) for (let i = 0; i < 6; i++) {
        expect(forecast.lo[level][i]).toBeLessThanOrEqual(forecast.mean[i]);
        expect(forecast.hi[level][i]).toBeGreaterThanOrEqual(forecast.mean[i]);
      }
    }
  }
  await info.attach("forecast-result.json", { body: JSON.stringify(job, null, 2), contentType: "application/json" });
});

test("FCT-04 Preview writes nothing and refuses adjustments outside the forecast", async ({ anna }) => {
  const job = await anna.job(forecastBase, requestBody());
  const before = await anna.grid([S.stage3.planned_units]);
  const base = `${forecastBase}/runs/${job.id}`;
  const preview = await anna.call("POST", base + "/preview", { destination: 0, method: "selected" });
  expect(preview.can_save).toBe(true);
  expect(preview.cells).toBe(12);
  expect(preview.accuracy_values).toBe(4);
  expect((await anna.grid([S.stage3.planned_units])).cells).toEqual(before.cells);
  for (const adj of [
    { key: job.result.series[0].key, period: "1999-01", value: 123 },
    { key: { ...job.result.series[0].key, [S.dims.market]: "FR" }, period: job.result.time.periods[0].code, value: 123 },
  ]) expect((await anna.raw("POST", base + "/preview", { destination: 0, adjustments: [adj] })).status).toBe(400);
});

test("FCT-05 Save adjusted forecast and accuracy into existing metrics, read back exact values, then restore", async ({ anna }, info) => {
  const job = await anna.job(forecastBase, requestBody());
  const r = job.result;
  const refs = r.series.flatMap((s: ForecastSeries) => [
    ...r.time.periods.map((p: { id: string; name: string; code: string }) => ({ metric_id: S.stage3.planned_units,
      dim_codes: { ...s.key, [S.dims.month]: p.code, [S.stage3.scenario]: "FORECAST" } })),
    ...Object.values(S.review_a.accuracy_metrics).map(metric_id => ({ metric_id,
      dim_codes: { ...s.key, [S.dims.month]: r.time.cutoff, [S.stage3.scenario]: "FORECAST" } })),
  ]);
  const restore = await protectCells(anna, refs, info);
  const first = r.series[0];
  const value = Math.round((first.forecasts[first.selected].mean[0] + 123.45) * 100) / 100;
  const body = { destination: 0, method: "selected", adjustments: [{ key: first.key, period: r.time.periods[0].code, value }] };
  try {
    const base = `${forecastBase}/runs/${job.id}`;
    const pv = await anna.call("POST", base + "/preview", body);
    expect(pv.adjusted_by_hand).toBe(1);
    expect(pv.accuracy_values).toBe(4);
    const saved = await anna.call("POST", base + "/save", body);
    expect(saved.cells).toBe(16); // twelve forecasts and four accuracy figures
    const grid = await anna.grid([S.stage3.planned_units, ...Object.values(S.review_a.accuracy_metrics)] as string[]);
    for (const s of r.series) {
      for (let i = 0; i < r.time.periods.length; i++) {
        const coords = { ...s.key, [S.dims.month]: r.time.periods[i].code, [S.stage3.scenario]: "FORECAST" };
        expect(cellValue(grid, S.stage3.planned_units, coords)).toBeCloseTo(s === first && i === 0 ? value : s.forecasts[s.selected].mean[i], 7);
      }
      for (const [name, metric] of Object.entries(S.review_a.accuracy_metrics)) {
        expect(cellValue(grid, metric as string, { ...s.key, [S.dims.month]: r.time.cutoff, [S.stage3.scenario]: "FORECAST" }))
          .toBeCloseTo(s.scores[s.selected][name.replace("units_", "")], 9);
      }
    }
    const reread = await anna.call("GET", base);
    expect(reread.applications.length).toBeGreaterThan(0);
    expect(Number(reread.applications.at(-1).adjusted_by_hand)).toBe(1);
    await info.attach("save-answer.json", { body: JSON.stringify(saved), contentType: "application/json" });
  } finally { await restore(); }
});

test("FCT-06 Other users cannot open or save this planner's run", async ({ anna, request }) => {
  const job = await anna.job(forecastBase, requestBody());
  const other = new Actor(request, "ben.de");
  for (const [method, suffix, body] of [
    ["GET", "", undefined], ["POST", "/preview", { destination: 0 }], ["POST", "/save", { destination: 0 }],
  ] as const) {
    const r = await other.raw(method, `${forecastBase}/runs/${job.id}${suffix}`, body);
    expect([403, 404], JSON.stringify(r)).toContain(r.status);
  }
});

test("FCT-07 Saved settings belong to their user and can be removed", async ({ anna, request }) => {
  const name = `UAT ${Date.now()}`;
  const preset = await anna.call("POST", forecastBase + "/presets", { name, settings: requestBody() });
  try {
    expect((await anna.call("GET", forecastBase + "/presets")).presets.some((p: { id: string; name: string; code: string }) => p.id === preset.id && p.name === name)).toBe(true);
    expect((await new Actor(request, "ben.de").call("GET", forecastBase + "/presets")).presets.some((p: { id: string; name: string; code: string }) => p.id === preset.id)).toBe(false);
  } finally { await anna.call("DELETE", `${forecastBase}/presets/${preset.id}`); }
});

test("FCT-08 Planner can run, zoom, switch methods and drag points; preview follows without saving", async ({ page, anna }, info) => {
  await login(page);
  await openDashboard(page, "Demand forecast");
  const fc = page.locator("[data-forecast-run]").first();
  for (const title of ["Choose what to forecast", "Run the forecast", "Check the forecast", "Save it into the plan"]) {
    await expect(fc.getByText(title, { exact: true })).toBeVisible();
  }
  // The dashboard's configured selector bar may offer product groups only;
  // retain its permitted slice and change the horizon in the widget.
  const horizon = fc.getByRole("spinbutton", { name: /Periods ahead/ });
  const previousHorizon = Number(await horizon.inputValue());
  await horizon.fill(String(previousHorizon === 3 ? 4 : 3));
  await expect(fc.getByText(/Your choices changed since this forecast ran/)).toBeVisible();
  const previous = await fc.getAttribute("data-forecast-run");
  await fc.getByRole("button", { name: "Run forecast", exact: true }).click();
  await expect(fc).not.toHaveAttribute("data-forecast-run", previous!);
  await expect(fc).toHaveAttribute("data-forecast-status", "succeeded", { timeout: 150_000 });
  await expect(fc.getByText(/Your choices changed since this forecast ran/)).toHaveCount(0);
  await fc.getByRole("button", { name: "1 year + forecast", exact: true }).click();
  await expect(fc.getByRole("button", { name: "Show from", exact: true })).toBeVisible();
  await expect(fc.getByText(/Forecast scenario now/).first()).toBeVisible();
  const values = fc.locator("select").filter({ has: page.locator('option[value="selected"]') }).first();
  await values.selectOption("seasonal_naive");
  await expect(values).toHaveValue("seasonal_naive");
  const dot = fc.locator("circle:has(title)").first();
  await dot.scrollIntoViewIfNeeded();
  const box = (await dot.boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2 - 35, { steps: 8 });
  await page.mouse.up();
  const run = await anna.call("GET", `${forecastBase}/runs/${await fc.getAttribute("data-forecast-run")}`);
  const count = run.result.series.length;
  await expect(fc.getByText(new RegExp(`${count} values? changed by hand`))).toBeVisible();
  await expect(fc.getByRole("button", { name: /^Save [\d,]+ values$/ })).toBeEnabled();
  await shot(page, info, "forecast-preview-and-drag");
  await fc.getByRole("button", { name: "Undo the changes", exact: true }).click();
  await expect(fc.getByText(/\d+ values? changed by hand/)).toHaveCount(0);
});

test("FCT-09 History changed after the read is warned about; the original forecast saves without rerunning", async ({ anna }, info) => {
  const job = await anna.job(forecastBase, { ...requestBody(), filters: { [S.dims.market]: ["DE"], [S.dims.product]: ["BEV-001"] } });
  const r = job.result, s = r.series[0];
  const sourceDims = { ...s.key, [S.dims.month]: r.time.cutoff };
  const old = cellValue(await anna.grid([S.metrics.units], S.grid_id), S.metrics.units, sourceDims)!;
  expect(Number.isFinite(old)).toBe(true);
  const cells = [
    ...r.time.periods.map((p: { id: string; name: string; code: string }) => ({ metric_id: S.stage3.planned_units, dim_codes: { ...s.key, [S.dims.month]: p.code, [S.stage3.scenario]: "FORECAST" } })),
    ...Object.values(S.review_a.accuracy_metrics).map(metric_id => ({ metric_id, dim_codes: { ...s.key, [S.dims.month]: r.time.cutoff, [S.stage3.scenario]: "FORECAST" } })),
  ];
  const restore = await protectCells(anna, cells, info);
  await info.attach("original-history-cell.json", { body: JSON.stringify({ metric_id: S.metrics.units, dim_codes: sourceDims, value: old }), contentType: "application/json" });
  try {
    await anna.write([{ metric_id: S.metrics.units, dim_codes: sourceDims, value: old + 1 }]);
    const base = `${forecastBase}/runs/${job.id}`;
    const pv = await anna.call("POST", base + "/preview", { destination: 0, method: "selected" });
    expect(pv.data_changed_warning).toBeTruthy();
    expect(pv.can_save).toBe(true);
    await anna.call("POST", base + "/save", { destination: 0, method: "selected" });
    const reread = await anna.call("GET", base);
    expect(reread.attempt_count).toBe(job.attempt_count);
    expect(reread.result).toEqual(job.result);
    expect(reread.applications.at(-1).data_changed_since_read).toBe("yes");
  } finally {
    await anna.write([{ metric_id: S.metrics.units, dim_codes: sourceDims, value: old }]);
    await restore();
  }
});

test("FCT-10 The chart's plan and save preview follow values changed elsewhere", async ({ anna, page }, info) => {
  // For the members the dashboard's selector bar chooses (product Bev): the
  // widget shows only a run made for the members chosen.
  const job = await anna.job(forecastBase, { ...requestBody(), filters: { [S.dims.market]: ["DE"], [S.dims.product]: ["BEV"] } });
  const one = job.result.series.find((x: { key: Record<string, string> }) => x.key[S.dims.product] === "BEV-001") ?? job.result.series[0];
  const dims = { ...one.key, [S.dims.month]: job.result.time.periods[0].code, [S.stage3.scenario]: "FORECAST" };
  const metric = S.stage3.planned_units;
  const restore = await protectCells(anna, [{ metric_id: metric, dim_codes: dims }], info);
  try {
    await login(page);
    await openDashboard(page, "Demand forecast");
    const fc = page.locator("[data-forecast-run]").first();
    await expect(fc).toHaveAttribute("data-forecast-run", job.id);
    const holds = fc.getByText(/where the plan holds [\d,.]+ now/);
    await expect(holds).toBeVisible();
    const before = await holds.innerText();
    const old = cellValue(await anna.grid([metric]), metric, dims) ?? 0;
    await anna.write([{ metric_id: metric, dim_codes: dims, value: old + 1234 }]);
    await expect(holds).not.toHaveText(before, { timeout: 15_000 });
    const plan = await anna.call("GET", `${forecastBase}/runs/${job.id}/plan?destination=0`);
    const changed = plan.values.find((v: { period: string; key: Record<string, string> }) => v.period === dims[S.dims.month] && v.key[S.dims.product] === "BEV-001");
    expect(changed.value).toBeCloseTo(old + 1234, 7);
    await shot(page, info, "forecast-live-plan-update");
  } finally { await restore(); }
});
