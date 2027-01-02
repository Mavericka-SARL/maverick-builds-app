import { test, expect, S, Actor, forecastBase, optBase, login, openDashboard, shot } from "./fixtures";
import { settled, rawWords, openPage, showDashboard } from "./scans";

// The experience: a planner's tasks done from the screen alone, in plain
// words, with clear answers when something cannot be done.

test("UX-01 A planner forecasts her beverages from the dashboard and sees what to do at each step", async ({ page }, info) => {
  await login(page);
  await openDashboard(page, "Demand forecast");
  const fc = page.locator("[data-forecast-run]").first();
  for (const title of ["Choose what to forecast", "Run the forecast", "Check the forecast", "Save it into the plan"]) {
    await expect(fc.getByText(title, { exact: true })).toBeVisible();
  }
  const previous = await fc.getAttribute("data-forecast-run");
  const started = Date.now();
  await fc.getByRole("button", { name: "Run forecast", exact: true }).click();
  await expect(fc).not.toHaveAttribute("data-forecast-run", previous ?? "", { timeout: 60_000 });
  await expect(fc).toHaveAttribute("data-forecast-status", "succeeded", { timeout: 150_000 });
  const seconds = Math.round((Date.now() - started) / 1000);
  const text = await fc.innerText();
  // The result says how it was made and how good it was, in words.
  expect(text).toMatch(/Tested on the past/);
  expect(text).toMatch(/lower WAPE is better/i);
  await expect(fc.getByRole("button", { name: /^Save [\d,]+ values$/ })).toBeEnabled();
  await info.attach("task.json", { body: JSON.stringify({ seconds_to_result: seconds }), contentType: "application/json" });
  await shot(page, info, "forecast-task");
  expect(seconds, "a planner waits for a forecast").toBeLessThan(120);
});

test("UX-02 A planner plans the capacity and reads what changes by product name", async ({ page }, info) => {
  await login(page);
  await openDashboard(page, "Capacity plan");
  const panel = page.locator("[data-optimisation-run]").first();
  await expect(panel).toHaveAttribute("data-optimisation-status", "succeeded", { timeout: 30_000 });
  const old = await panel.getAttribute("data-optimisation-run");
  await panel.getByRole("button", { name: "Run optimisation", exact: true }).click();
  await expect(panel).not.toHaveAttribute("data-optimisation-run", old ?? "", { timeout: 60_000 });
  await expect(panel).toHaveAttribute("data-optimisation-status", "succeeded", { timeout: 150_000 });
  await expect(panel.getByText("Optimal", { exact: true })).toBeVisible();
  const text = await panel.innerText();
  expect(text, "the objective in euros").toMatch(/€\s?[\d,]+/);
  // Products are read by their names, not their codes.
  expect(text).toMatch(/Cola|Water|Juice|Soda|Tea/);
  await expect(panel.getByRole("button", { name: /^Save [\d,]+ values$/ })).toBeEnabled();
  await shot(page, info, "capacity-task");
});

test("UX-03 A business user reads plain words: no ids, codes or empty placeholders", async ({ page }, info) => {
  const found: string[] = [];
  await login(page);
  for (const d of ["Demand forecast", "Capacity plan"]) {
    await showDashboard(page, d);
    for (const f of await rawWords(page)) found.push(`${d}: ${f}`);
  }
  await openPage(page, "AI Advisor chat");
  const conv = page.locator(".mvx-advisor__conv-open").first();
  if (await conv.count()) {
    await conv.click();
    await settled(page);
    const read = page.getByRole("button", { name: /What it read \(\d+\)/ }).first();
    if (await read.count()) await read.click();
  }
  // What the AI Advisor wrote and read; what people typed is their own,
  // and so is a conversation's title, taken from its first question.
  for (const f of await rawWords(page, ".mvx-advisor__msg--user, .mvx-advisor__conv-title")) found.push(`AI Advisor chat: ${f}`);
  await openPage(page, "My models");
  for (const f of await rawWords(page)) found.push(`My models: ${f}`);
  await info.attach("raw-words.json", { body: JSON.stringify(found, null, 1), contentType: "application/json" });
  expect(found).toEqual([]);
});

test("UX-04 A request that cannot be done is answered in plain words, never with internals", async ({ request, anna, dana }) => {
  const felix = new Actor(request, "felix.fr");
  const setup = await anna.call("GET", forecastBase);
  const ask = {
    metric_id: S.metrics.units, horizon: 3, selection: "auto", methods: ["seasonal_naive"],
    filters: { [S.dims.market]: ["DE"], [S.dims.product]: ["BEV-001"] },
  };
  const cases: [string, Promise<{ status: number; body: unknown }>][] = [
    ["too many periods", anna.raw("POST", forecastBase + "/runs", { ...ask, horizon: setup.horizon.max + 1 })],
    ["a market she may not see", felix.raw("POST", forecastBase + "/runs", ask)],
    ["an algorithm not offered", anna.raw("POST", forecastBase + "/runs", { ...ask, methods: ["no_such_algorithm"] })],
    ["a capacity in words", anna.raw("POST", optBase() + "/runs", { limit_values: { "0": "lots" } })],
    ["a misspelt setting", dana.raw("PATCH", `/api/developer/metrics/${S.metrics.units}`, { blank_as_zeros: true })],
    ["an unknown run", anna.raw("GET", `${forecastBase}/runs/00000000-0000-4000-8000-000000000000`)],
  ];
  const answers: Record<string, unknown> = {};
  for (const [what, call] of cases) {
    const r = await call;
    const message = typeof r.body === "object" && r.body ? String((r.body as { error?: string }).error ?? "") : String(r.body);
    answers[what] = { status: r.status, message };
    expect(r.status, `${what}: ${message}`).toBeGreaterThanOrEqual(400);
    expect(r.status, `${what}: ${message}`).toBeLessThan(500);
    expect(message.length, `${what}: an answer in words`).toBeGreaterThan(10);
    expect(message, `${what}: internals in the answer`).not.toMatch(/SQLSTATE|pq:|ERROR:|json: cannot|panic|goroutine|runtime error|<nil>|\bstruct\b/);
  }
  // A capacity below zero can be meant (a limit on a change may be): the
  // run is taken, and its answer says in words that no plan meets it. Ben
  // asks: a person's widget opens their own latest run, with its limits.
  const negative = await new Actor(request, "ben.de").job(optBase(), { limit_values: { "0": -5 } });
  answers["a negative capacity"] = { status: negative.status, result: negative.result?.status, says: negative.result?.status_text };
  expect(negative.result?.status).toBe("infeasible");
  expect(String(negative.result?.status_text ?? ""), "the infeasible plan says why in words").toMatch(/[a-z]{3,} .*[a-z]{3,}/i);
  test.info().attach("answers.json", { body: JSON.stringify(answers, null, 1), contentType: "application/json" });
});

test("UX-05 The chat says in words what the AI Advisor read and did", async ({ page }, info) => {
  await login(page, "greta.de");
  await openPage(page, "AI Advisor chat");
  const convs = page.locator(".mvx-advisor__conv-open");
  await expect(convs.first()).toBeVisible();
  const raw: string[] = [];
  const n = Math.min(await convs.count(), 4);
  for (let i = 0; i < n; i++) {
    await convs.nth(i).click();
    await settled(page);
    const buttons = page.getByRole("button", { name: /What it read \(\d+\)/ });
    for (let j = 0; j < await buttons.count(); j++) {
      await buttons.nth(j).click();
    }
    const steps = await page.locator(".mvx-advisor__evidence li > span:first-child").allInnerTexts();
    for (const s of steps) if (/^[a-z]+(?:_[a-z]+)*$/.test(s.trim())) raw.push(s.trim());
  }
  await shot(page, info, "chat-evidence");
  expect([...new Set(raw)], "steps shown by their tool's code name").toEqual([]);
});
