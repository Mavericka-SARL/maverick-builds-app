import { test, expect, S, Actor, forecastBase, optBase, cellValue, protectCells } from "./fixtures";

// Connections: forecasting, optimisation and the AI Advisor with each other
// and with the model's other structures — workflows and their locks, rules
// and triggers, members, revisions, job limits, the tenant's AI switch,
// findings' links and model export. Every case puts back what it changes.

const { market, product, month } = S.dims as Record<string, string>;
const units = S.metrics.units as string;
const planned = S.stage3.planned_units as string;
const scenario = S.stage3.scenario as string;
const Q = `?model_id=${S.model_id}`;
type Rule = { id: string; name: string; trigger_type: string; enabled: boolean; forecast?: Record<string, unknown>; optimisation?: Record<string, unknown> };
type Instance = { id: string; status?: string };

const workflowPath = `/api/developer/workflows?application_id=${S.app_id}&revision_id=${S.revision_id}`;

async function newWorkflow(dana: Actor, name: string, steps: unknown[], context: unknown[] = []) {
  // A workflow that ran is archived, not deleted, and keeps its name: each
  // run of the suite names its own.
  const wf = await dana.call("POST", workflowPath, { name: `${name} ${Date.now().toString(36)}`, description: "UAT: made and removed by the connections suite", trigger_event: "manual" });
  try {
    await dana.call("PATCH", `/api/developer/workflows/${wf.id}`, { steps, context_schema: context });
    await dana.call("POST", `/api/developer/workflows/${wf.id}/publish`);
  } catch (e) {
    await dana.raw("DELETE", `/api/developer/workflows/${wf.id}`);
    throw e;
  }
  return wf.id as string;
}

async function instances(dana: Actor, wf: string): Promise<Instance[]> {
  const out = await dana.call("GET", `/api/developer/workflows/${wf}/instances`);
  return (Array.isArray(out) ? out : out.instances ?? []) as Instance[];
}

async function removeWorkflow(dana: Actor, wf: string) {
  for (const i of await instances(dana, wf)) {
    if (i.status === "running") await dana.raw("POST", `/api/workflow/instances/${i.id}/cancel`, {});
  }
  if ((await dana.raw("DELETE", `/api/developer/workflows/${wf}`)).status >= 300) await dana.raw("POST", `/api/developer/workflows/${wf}/archive`, {});
}

async function rules(dana: Actor) {
  return (await dana.call("GET", "/api/automation/rules" + Q)) as Rule[];
}

/** Turns the kit's own "finished" rules off for a case, so no planner is told. */
async function quietFinishedRules(dana: Actor) {
  const on = (await rules(dana)).filter(r => (r.trigger_type === "forecast_finished" || r.trigger_type === "optimisation_finished") && r.enabled);
  for (const r of on) await dana.call("PATCH", `/api/automation/rules/${r.id}`, { enabled: false });
  return async () => { for (const r of on) await dana.call("PATCH", `/api/automation/rules/${r.id}`, { enabled: true }); };
}

test("LNK-01 A sign-off waiting for approval keeps Germany's cells from typing, forecasts and plans", async ({ anna, dana }, info) => {
  const wf = await newWorkflow(dana, "UAT Germany sign-off",
    [{ id: "approve", name: "Approve the market", type: "approval", assignee_roles: ["Demand Planner"], routes: { approve: "end-completed", reject: "end-rejected" } }],
    [{ key: "market", label: "Market", data_type: "Dimension member", dimension_id: market }]);
  const cell = { metric_id: planned, dim_codes: { [market]: "DE", [product]: "BEV-001", [month]: "2027-02", [scenario]: "FORECAST" } };
  const fjob = await anna.job(forecastBase, { metric_id: units, horizon: 3, selection: "auto", methods: ["seasonal_naive"], filters: { [market]: ["DE"], [product]: ["BEV-001"] } });
  const ojob = await anna.job(optBase(), {});
  const frefs = fjob.result.time.periods.map((p: { code: string }) => ({ metric_id: planned, dim_codes: { ...fjob.result.series[0].key, [month]: p.code, [scenario]: "FORECAST" } }));
  const orefs = ojob.result.decisions.cells.map((c: { key: Record<string, string>; period: string }) => ({ metric_id: planned, dim_codes: { ...c.key, [month]: c.period } }));
  const restore = await protectCells(anna, [cell, ...frefs, ...orefs], info);
  let run = "";
  try {
    run = (await anna.call("POST", "/api/workflow/instances", { workflow_def_id: wf, context: { market: "DE" } })).id;
    const before = await anna.grid([planned]);
    const typed = await anna.raw("POST", "/api/cells/batch", { model_id: S.model_id, revision_id: S.revision_id, cells: [{ ...cell, value: 4242 }] });
    const fsave = await anna.raw("POST", `${forecastBase}/runs/${fjob.id}/save`, { destination: 0, method: "selected" });
    const osave = await anna.raw("POST", `${optBase()}/runs/${ojob.id}/save`, {});
    await info.attach("answers.json", { body: JSON.stringify({ typed, fsave, osave }, null, 1), contentType: "application/json" });
    const after = await anna.grid([planned]);
    // Nothing in Germany changed, whatever each answered.
    for (const ref of [cell, ...frefs, ...orefs]) {
      expect(cellValue(after, ref.metric_id, ref.dim_codes) ?? null, `${JSON.stringify(ref.dim_codes)}`).toBe(cellValue(before, ref.metric_id, ref.dim_codes) ?? null);
    }
    // And each said so rather than claiming a save.
    expect(typed.status, JSON.stringify(typed.body)).toBeGreaterThanOrEqual(400);
    for (const [what, r] of [["forecast", fsave], ["plan", osave]] as const) {
      const body = r.body as { cells?: number; withheld?: number; error?: string };
      expect(r.status >= 400 || (body.cells ?? 0) === 0 || (body.withheld ?? 0) > 0, `${what} save: ${JSON.stringify(body)}`).toBe(true);
    }
  } finally {
    if (run) await dana.raw("POST", `/api/workflow/instances/${run}/cancel`, {});
    await removeWorkflow(dana, wf);
    await restore();
  }
});

for (const kind of ["forecast", "optimise"] as const) {
  const id = kind === "forecast" ? "LNK-02" : "LNK-03";
  const what = kind === "forecast" ? "A forecast" : "A plan";
  test(`${id} ${what} a rule makes starts the workflow its finish rule names`, async ({ dana }) => {
    const all = await rules(dana);
    const source = all.find(r => r.trigger_type === "manual" && (kind === "forecast" ? r.forecast : r.optimisation));
    expect(source, `the kit's manual ${kind} rule`).toBeTruthy();
    const unquiet = await quietFinishedRules(dana);
    const wf = await newWorkflow(dana, `UAT ${kind} done`, [{ id: "look", name: "Look at it", type: "task", assignee_roles: ["Demand Planner"] }]);
    const made: string[] = [];
    try {
      // A copy of the kit's rule that keeps its result unsaved.
      const def = JSON.parse(JSON.stringify(kind === "forecast" ? source!.forecast : source!.optimisation));
      if (kind === "forecast") delete def.save; else def.save = false;
      const runRule = await dana.call("POST", "/api/automation/rules", { name: `UAT ${kind}, kept`, description: "", trigger_type: "manual", action: kind, [kind === "forecast" ? "forecast" : "optimisation"]: def });
      made.push(runRule.id);
      const finish = await dana.call("POST", "/api/automation/rules", { name: `UAT when the ${kind} finishes`, description: "",
        trigger_type: kind === "forecast" ? "forecast_finished" : "optimisation_finished", action: "workflow", workflow_def_id: wf, workflow_name: `UAT ${kind} done` });
      made.push(finish.id);
      expect(await instances(dana, wf)).toHaveLength(0);
      await dana.call("POST", `/api/automation/trigger/${runRule.id}`, {});
      await expect.poll(async () => (await instances(dana, wf)).length, { timeout: 180_000, intervals: [2000, 3000, 5000] }).toBeGreaterThan(0);
    } finally {
      for (const r of made) await dana.raw("DELETE", `/api/automation/rules/${r}`);
      await removeWorkflow(dana, wf);
      await unquiet();
    }
  });
}

test("LNK-04 A product added to the model reaches charts and forecasting at once, and leaves cleanly", async ({ anna, dana }, info) => {
  const dims = await dana.call("GET", `/api/developer/dimensions?revision_id=${S.revision_id}`);
  const productDim = (dims as { id: string; members: { id: string; code: string }[] }[]).find(d => d.id === product)!;
  const bev = productDim.members.find(m => m.code === "BEV")!;
  const member = await dana.call("POST", `/api/developer/dimensions/${product}/members?revision_id=${S.revision_id}`,
    { code: "BEV-UAT", label: "UAT Test Drink 1 l", parent_member_id: bev.id });
  try {
    const q = new URLSearchParams({ grid_def_id: S.grid_id, revision_id: S.revision_id, chart_type: "bar", dimension_id: product, metric_ids: units,
      context: JSON.stringify({ [market]: "DE", [month]: "Y2026" }), hide_rollup_members: "1" });
    const chart = await anna.call("GET", `/api/grid/series?${q}`);
    expect(chart.categories.map((c: { key: string }) => c.key)).toContain("BEV-UAT");
    // A product with no history: forecasting says so, it does not fail.
    const r = await anna.raw("POST", forecastBase + "/runs", { metric_id: units, horizon: 3, selection: "auto", methods: ["seasonal_naive"],
      filters: { [market]: ["DE"], [product]: ["BEV-UAT"] } });
    await info.attach("new-product-forecast.json", { body: JSON.stringify(r, null, 1), contentType: "application/json" });
    expect(r.status, JSON.stringify(r.body)).toBeLessThan(500);
    if (r.status < 300) {
      let job = r.body as { id: string; status?: string; error?: string; result?: unknown };
      await expect.poll(async () => { job = await anna.call("GET", `${forecastBase}/runs/${job.id}`); return job.status; },
        { timeout: 120_000 }).toMatch(/^(succeeded|failed)$/);
      expect(JSON.stringify(job), "the forecast of a product with no history says why").toMatch(/histor|no data|nothing to learn|too short|left out/i);
    } else {
      expect(String((r.body as { error?: string }).error)).toMatch(/histor|no data|nothing to learn|too short/i);
    }
  } finally {
    await dana.call("DELETE", `/api/developer/dimensions/${product}/members/${member.id}?revision_id=${S.revision_id}`);
  }
  const check = await dana.call("GET", `/api/developer/model-check?revision_id=${S.revision_id}`);
  expect(check.counts.error, JSON.stringify(check.findings)).toBe(0);
});

test("LNK-05 A new revision's widgets and rules point at its own grids and metrics", async ({ dana }, info) => {
  const live = await dana.call("GET", `/api/metrics?revision_id=${S.revision_id}`);
  const liveIds = new Set([...(Array.isArray(live) ? live : live.metrics).map((m: { id: string }) => m.id), S.grid_id, S.stage3.plan_grid]);
  const rev = await dana.call("POST", `/api/developer/revisions${Q}`, { name: "UAT copy", source_revision_id: S.revision_id });
  try {
    const dashboards = await dana.call("GET", `/api/developer/dashboards?revision_id=${rev.id}`);
    const list = (Array.isArray(dashboards) ? dashboards : dashboards.dashboards ?? []) as { id: string }[];
    const stale: string[] = [];
    let widgets = 0;
    for (const d of list as { id: string; widgets?: unknown[] }[]) {
      for (const w of (d.widgets ?? []) as { widget_type: string; widget_props?: unknown; title?: string }[]) {
        if (!["forecast", "optimisation"].includes(w.widget_type)) continue;
        widgets++;
        for (const id of JSON.stringify(w.widget_props ?? {}).match(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/g) ?? []) {
          if (liveIds.has(id)) stale.push(`${w.widget_type} widget "${w.title ?? ""}": ${id}`);
        }
      }
    }
    const revRules = await dana.call("GET", `/api/automation/rules${Q}&revision_id=${rev.id}`) as Rule[];
    for (const r of revRules) {
      for (const id of JSON.stringify([r.forecast ?? null, r.optimisation ?? null]).match(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/g) ?? []) {
        if (liveIds.has(id)) stale.push(`rule "${r.name}": ${id}`);
      }
    }
    await info.attach("copy.json", { body: JSON.stringify({ widgets, rules: revRules.length, stale }, null, 1), contentType: "application/json" });
    expect(widgets).toBeGreaterThan(0);
    expect(stale, "the copy points at the live revision").toEqual([]);
  } finally {
    await dana.raw("DELETE", `/api/developer/revisions/${rev.id}`);
  }
});

test("LNK-06 One person's job limit counts forecasts and plans together", async ({ anna, request }) => {
  const tom = new Actor(request, "tom.admin");
  const limits = await tom.call("GET", "/api/admin/service-limits");
  const own = limits.services.find((s: { service: string }) => s.service === "forecasting").own;
  await tom.call("PUT", "/api/admin/service-limits", { service: "forecasting", max_open_per_user: 1, max_open_per_tenant: own.max_open_per_tenant });
  try {
    const first = await anna.call("POST", forecastBase + "/runs", { metric_id: units, horizon: 6, selection: "auto",
      methods: ["seasonal_naive", "auto_ets", "auto_theta"], filters: { [market]: ["DE"], [product]: ["BEV"] } });
    const second = await anna.raw("POST", optBase() + "/runs", {});
    const firstNow = await anna.call("GET", `${forecastBase}/runs/${first.id}`);
    if (!/^(succeeded|failed|cancelled)$/.test(firstNow.status)) {
      expect(second.status, `a plan while a forecast is open: ${JSON.stringify(second.body)}`).toBeGreaterThanOrEqual(400);
      const said = String((second.body as { error?: string }).error);
      expect(said).toMatch(/the most one person may have/);
      expect(said, "one open job counted in the singular").toMatch(/\b1 forecast or optimisation\b.*when it ends/);
    }
    await expect.poll(async () => (await anna.call("GET", `${forecastBase}/runs/${first.id}`)).status, { timeout: 150_000 }).toMatch(/^(succeeded|failed|cancelled)$/);
  } finally {
    await tom.call("PUT", "/api/admin/service-limits", { service: "forecasting", max_open_per_user: own.max_open_per_user, max_open_per_tenant: own.max_open_per_tenant });
  }
});

test("LNK-07 The tenant's AI switch stops the AI Advisor before it calls anyone", async ({ anna, request }) => {
  const tom = new Actor(request, "tom.admin");
  const policy = await tom.call("GET", "/api/admin/ai-policy");
  await tom.call("PUT", "/api/admin/ai-policy", { mode: "off", providers: policy.providers ?? null });
  try {
    const conv = await anna.call("POST", "/api/advisor/conversations", { model_id: S.model_id });
    const sent = await anna.raw("POST", `/api/advisor/conversations/${conv.id}/messages`, { text: "How many units did Germany sell in 2026?" });
    let answer = "";
    if (sent.status < 300) {
      let last: { status: string; content?: string } = { status: "pending" };
      await expect.poll(async () => {
        const c = await anna.call("GET", `/api/advisor/conversations/${conv.id}`);
        last = c.messages[c.messages.length - 1];
        return last.status;
      }, { timeout: 60_000 }).not.toBe("pending");
      expect(last.status, JSON.stringify(last)).not.toBe("done");
      answer = last.content ?? "";
    } else {
      answer = String((sent.body as { error?: string }).error);
    }
    expect(answer, "the refusal says the AI is switched off").toMatch(/switched off|turned off|AI is off|not allowed|disabled/i);
    await anna.raw("DELETE", `/api/advisor/conversations/${conv.id}`);
  } finally {
    await tom.call("PUT", "/api/admin/ai-policy", { mode: policy.mode, providers: policy.providers ?? null });
  }
});

test("LNK-08 A finding's link opens a dashboard its reader can open, at members they can see", async ({ request }, info) => {
  const checked: string[] = [];
  for (const handle of ["felix.fr", "ben.de", "anna.de"]) {
    const who = new Actor(request, handle);
    const found = ((await who.call("GET", `/api/advisor/insights${Q}`)).insights ?? []).slice(0, 4) as { id: string; title: string }[];
    const dashboards = await who.call("GET", "/api/dashboards");
    const ids = new Set(((Array.isArray(dashboards) ? dashboards : dashboards.dashboards ?? []) as { id: string }[]).map(d => d.id));
    for (const f of found) {
      const r = await who.raw("GET", `/api/advisor/insights/${f.id}/link`);
      checked.push(`${handle}: ${f.title} → ${r.status} ${JSON.stringify(r.body).slice(0, 160)}`);
      expect(r.status, `${handle}: ${f.title}`).toBeLessThan(500);
      const link = r.body as { dashboard?: { id: string; name: string } | null; filters?: Record<string, string>; stale?: unknown };
      const dash = link.dashboard?.id;
      if (r.status < 300 && dash && !link.stale) {
        expect(ids.has(dash), `${handle}'s finding opens a dashboard they cannot open`).toBe(true);
        if (handle === "felix.fr") expect(JSON.stringify(link.filters ?? {})).not.toMatch(/"DE"/);
      }
    }
  }
  await info.attach("links.json", { body: JSON.stringify(checked, null, 1), contentType: "application/json" });
});

test("LNK-09 A model's export carries its forecasting and optimisation, and leaves the AI Advisor's switches and policy behind", async ({ request }) => {
  const tom = new Actor(request, "tom.admin");
  const pkg = await tom.call("GET", `/api/admin/models/${S.model_id}/export`);
  const widgetTypes = (pkg.dashboards as { widgets?: { widget_type: string }[] }[]).flatMap(d => (d.widgets ?? []).map(w => w.widget_type));
  expect(widgetTypes).toEqual(expect.arrayContaining(["forecast", "optimisation"]));
  const actions = (pkg.automation_rules as { action?: string }[]).map(r => r.action);
  expect(actions).toEqual(expect.arrayContaining(["forecast", "optimise"]));
  const promoMetric = (pkg.metrics as { name: string; blank_as_zero?: boolean }[]).find(m => m.name === "promo");
  expect(promoMetric?.blank_as_zero, "the promotion flag's blank means none").toBe(true);
  for (const key of ["advisor_settings", "chat_enabled", "notify_enabled", "advisor_destinations", "advisor_policy"]) {
    expect(JSON.stringify(Object.keys(pkg)), `the package carries ${key}`).not.toContain(key);
  }
});

