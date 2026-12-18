/**
 * The new behaviours of the target UI proposal of 2026-12-16: the command
 * search (Ctrl/Cmd K), favorite and recent dashboards in the sidebar, the
 * phone menu, the AI Developer's starters, the metrics catalogue's rows and
 * its side panel, and the revision tree of Developer › Models.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
const searchDialog = (page: Page) => page.getByRole("dialog", { name: "Go to" });
const activeTab = (page: Page, name: string) => page.locator(".mvx-tabs__button--active", { hasText: name });

test("Ctrl K finds a dashboard as one types; Enter opens it", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "dept_head");
  await page.keyboard.press("Control+k");
  await expect(searchDialog(page)).toBeVisible();
  await page.keyboard.type("sales");
  const options = searchDialog(page).getByRole("option");
  await expect(options.first()).toContainText("Sales Pipeline");
  await expect(options.first()).toHaveAttribute("aria-selected", "true");
  await page.keyboard.press("Enter");
  await expect(searchDialog(page)).toHaveCount(0);
  await expect(activeTab(page, "Sales Pipeline")).toBeVisible();
});

test("the search lists pages too, moves with the arrows, and Escape gives focus back", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "dept_head");
  const trigger = page.getByRole("button", { name: /^Open search/ });
  await trigger.click();
  await expect(searchDialog(page)).toBeVisible();
  await expect(page.getByRole("combobox", { name: "Search pages and dashboards" })).toBeFocused();
  // An empty search lists everything; the arrows move the highlight.
  const options = searchDialog(page).getByRole("option");
  await expect(options.first()).toHaveAttribute("aria-selected", "true");
  await page.keyboard.press("ArrowDown");
  await expect(options.nth(1)).toHaveAttribute("aria-selected", "true");
  await page.keyboard.press("Escape");
  await expect(searchDialog(page)).toHaveCount(0);
  await expect(trigger).toBeFocused();

  await trigger.click();
  await page.keyboard.type("workflow");
  await expect(options.first()).toContainText("Workflow");
  await page.keyboard.press("Enter");
  await expect(page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Workflow", exact: true })).toHaveAttribute("aria-current", "page");

  // Nothing found says so.
  await page.keyboard.press("Control+k");
  await expect(searchDialog(page)).toBeVisible();
  await page.keyboard.type("no such page");
  await expect(searchDialog(page).getByRole("status")).toContainText("Nothing matches");
});

test("a favorite dashboard is at the top of the sidebar and opens from any page; the last opened are Recent", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "dept_head");
  await page.locator(".mvx-tabs__button", { hasText: "OPEX Dashboard" }).click();
  await expect(activeTab(page, "OPEX Dashboard")).toBeVisible();
  const star = page.getByRole("button", { name: "Add to favorites" });
  // In a row with the dashboards' tabs (owner, 2026-12-17).
  await expect(page.locator(".mvx-dash-tabs-row").getByRole("button", { name: "Add to favorites" })).toBeVisible();
  await star.click();
  await expect(page.getByRole("button", { name: "In favorites" })).toHaveAttribute("aria-pressed", "true");

  const shortcuts = page.getByRole("navigation", { name: "Shortcuts" });
  await expect(shortcuts.getByRole("link", { name: "OPEX Dashboard" })).toBeVisible();
  // The dashboard opened first is a recent one.
  await expect(shortcuts.getByRole("link")).toHaveCount(2);

  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Workflow", exact: true }).click();
  await shortcuts.getByRole("link", { name: "OPEX Dashboard" }).click();
  await expect(activeTab(page, "OPEX Dashboard")).toBeVisible();

  // Kept in this browser for this person; a reload opens the first dashboard.
  await page.reload();
  await page.getByRole("navigation", { name: "Shortcuts" }).getByRole("link", { name: "OPEX Dashboard" }).click();
  await expect(activeTab(page, "OPEX Dashboard")).toBeVisible();
  await page.getByRole("button", { name: "In favorites" }).click();
  await expect(page.getByRole("button", { name: "Add to favorites" })).toBeVisible();
});

test("on a phone the sidebar is a menu, and the page does not scroll sideways", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await mockApi(page);
  await loadAs(page, "dept_head");
  const nav = page.getByRole("navigation", { name: "Primary" });
  await expect(nav).toBeHidden();
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBeLessThanOrEqual(1);
  await page.getByRole("button", { name: "Open menu" }).click();
  await expect(nav).toBeVisible();
  await nav.getByRole("button", { name: "Workflow", exact: true }).click();
  await expect(nav).toBeHidden();
  await page.getByRole("button", { name: "Open menu" }).click();
  await page.keyboard.press("Escape");
  await expect(nav).toBeHidden();
});

test("an AI Developer starter opens a session with its words in the box, not sent", async ({ page }) => {
  await mockApi(page);
  let sent = false;
  await page.route("**/api/ai/sessions*", (route) => route.request().method() === "POST"
    ? route.fulfill(json({ id: "sess-1", name: "New session", revision_id: "rev-1", created_at: new Date().toISOString() }))
    : route.fulfill(json([])));
  await page.route("**/api/ai/chat*", (route) => { sent = true; return route.fulfill(json({})); });
  await page.route("**/api/ai/settings", (route) => route.fulfill(json({ provider: "openai", model: "gpt-5-mini", has_key: true })));
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "AI Developer" }).click();
  await expect(page.getByRole("button", { name: "Build from description" })).toHaveAttribute("title", /description in the files I attach or the text below/);
  await page.getByRole("button", { name: "Explain this model" }).click();
  const box = page.getByPlaceholder(/Ask a question or say what to build/);
  await expect(box).toHaveValue(/^Explain this model:/);
  await expect(box).toBeFocused();
  expect(sent).toBe(false);
});

test("the metrics catalogue leads with the label, and Add metric is at the top", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Metrics" }).click();
  const table = page.locator("table.mvx-table").first();
  await expect(table.getByRole("columnheader", { name: "Metric" })).toBeVisible();
  const firstCell = table.locator("tbody tr").first().locator("td").first();
  await expect(firstCell.locator(".mvx-metric-cell__label")).not.toBeEmpty();
  const add = page.getByRole("button", { name: "Add metric" });
  const addBox = await add.boundingBox();
  const tableBox = await table.boundingBox();
  expect(addBox && tableBox && addBox.y < tableBox.y).toBe(true);
  await add.click();
  await expect(page.getByRole("button", { name: "Cancel" }).first()).toBeVisible();
});

test("a metric is edited in a side panel beside the list; Escape closes it and focus goes back", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Metrics" }).click();
  const edit = page.getByRole("button", { name: "Edit metric revenue" });
  await edit.click();
  const panel = page.getByRole("complementary", { name: "Edit metric" });
  await expect(panel).toBeVisible();
  await expect(panel.getByRole("textbox", { name: "Display name" })).toBeFocused();
  await expect(panel.getByRole("button", { name: "Save" })).toBeVisible();
  // The list stays in view beside it, the edited row marked.
  await expect(page.locator("tr[aria-current]")).toContainText("revenue");
  await page.keyboard.press("Escape");
  await expect(panel).toHaveCount(0);
  await expect(edit).toBeFocused();
});

test("Developer › Models is a revision tree: Live and Working are separate labels, Open makes a revision the working one", async ({ page }) => {
  await mockApi(page);
  await page.route("**/api/developer/applications*", (route) => route.fulfill(json([{
    id: "t-1", name: "Acme", plan: "test", created_at: "2026-01-01T00:00:00Z",
    applications: [{
      id: "app-1", name: "Planning", mode: "planning", status: "active",
      models: [
        { id: "model-1", name: "Order Planning", storage_type: "oltp", active_revision: "Published", is_default: true,
          revisions: [
            { id: "rev-live", name: "Published", created_at: "2026-12-01T00:00:00Z" },
            { id: "rev-draft", name: "December draft", created_at: "2026-12-10T00:00:00Z" },
          ] },
        { id: "model-2", name: "Expense Planning", storage_type: "oltp", active_revision: "Budget", is_default: false,
          revisions: [{ id: "rev-budget", name: "Budget", created_at: "2026-11-01T00:00:00Z" }] },
      ],
    }],
  }])));
  await loadAs(page, "developer");
  const tree = page.locator("table.mvx-revision-tree");
  await expect(tree.getByRole("columnheader", { name: "Model / revision" })).toBeVisible({ timeout: 15_000 });
  const row = (name: string) => tree.locator(".mvx-admin-revision", { hasText: name });
  // The newest revision opens as the working one; the live one says who works in it.
  await expect(row("December draft").getByText("Working")).toBeVisible();
  await expect(row("Published").getByText(/^live$/i)).toBeVisible();
  await expect(row("Published")).toContainText("Business users work here");
  await expect(row("December draft").getByRole("button", { name: "Open revision December draft" })).toHaveCount(0);

  await row("Published").getByRole("button", { name: "Open revision Published" }).click();
  await expect(row("Published").getByText("Working")).toBeVisible();
  await expect(row("Published")).toContainText("Business users work here, and you edit it");
  await expect(row("December draft").getByText("Working")).toHaveCount(0);

  // The search keeps the models and revisions it names.
  await page.getByLabel("Find a model or revision").fill("budget");
  await expect(tree.locator(".mvx-admin-revision")).toHaveCount(1);
  await expect(row("Budget")).toBeVisible();
  await page.getByLabel("Find a model or revision").fill("nothing like it");
  await expect(page.getByText("No model or revision matches “nothing like it”.")).toBeVisible();
});

test("the AI Developer's Sessions panel folds to a rail, stays folded after a reload, and opens again", async ({ page }) => {
  await mockApi(page);
  await page.route("**/api/ai/sessions*", (route) => route.fulfill(json([])));
  await page.route("**/api/ai/settings", (route) => route.fulfill(json({ provider: "openai", model: "gpt-6.1-terra", has_key: true })));
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "AI Developer" }).click();
  await page.getByRole("button", { name: "Hide the sessions panel" }).click();
  await expect(page.getByText("Sessions", { exact: true })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Show the sessions panel" })).toBeVisible();
  await expect(page.getByRole("button", { name: "New session" })).toBeVisible();
  await page.reload();
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "AI Developer" }).click();
  await expect(page.getByRole("button", { name: "Show the sessions panel" })).toBeVisible();
  await page.getByRole("button", { name: "Show the sessions panel" }).click();
  await expect(page.getByText("Sessions", { exact: true })).toBeVisible();
});

test("the AI Developer's plan folds to a rail beside the chat and opens again; it draws the Model Map", async ({ page }) => {
  await mockApi(page);
  const SESSION_ID = "sess-map";
  const session = { id: SESSION_ID, app_id: "app-1", llm_provider: "openai", llm_model: "gpt-6.1-terra", created_at: "2026-12-17T09:00:00Z", title: "Map build", plan_done: 0, plan_stages: 1 };
  await page.route("**/api/ai/sessions", (route) => route.request().method() === "GET" ? route.fulfill(json([session])) : route.fallback());
  await page.route("**/api/ai/settings", (route) => route.fulfill(json({ provider: "openai", model: "gpt-6.1-terra", has_key: true })));
  await page.route(`**/api/ai/sessions/${SESSION_ID}`, (route) => route.fulfill(json({
    session, messages: [], documents: [],
    task_plan: { goal: "Build the sales model", stages: [{ title: "Accounts", items: ["accounts"], status: "in_progress" }],
      target: { summary: "Sales", dimensions: [{ name: "region" }], sheets: [{ sheet: "Pipeline", role: "inputs", grid: "Pipeline", dimensions: ["region"], metrics: ["Deals"] }], pages: [{ name: "Start here", grids: ["Pipeline"] }] } },
  })));
  await page.route(`**/api/ai/sessions/${SESSION_ID}/proposals`, (route) => route.fulfill(json([])));
  await page.route(`**/api/ai/sessions/${SESSION_ID}/workbook-map`, (route) => route.fulfill(json({ sheets: [], rows: [] })));
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "AI Developer" }).click();
  await page.getByRole("button", { name: /Map build/ }).first().click();
  const plan = page.getByRole("complementary", { name: "Plan" });
  await expect(plan).toBeVisible({ timeout: 10_000 });
  await plan.getByRole("button", { name: "Expand the plan" }).click();
  await expect(plan.getByText("Model Map", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Hide the plan" }).click();
  await expect(plan).toBeHidden();
  await page.getByRole("button", { name: "Show the plan" }).click();
  await expect(plan).toBeVisible();
});

test("Developer › Model Map draws the model's dimensions, grids and dashboards, and the metric dependencies in a tab", async ({ page }) => {
  await mockApi(page);
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Model Map", exact: true }).click();
  await expect(page.getByText(/^Dimensions \(\d+\)$/).first()).toBeVisible({ timeout: 10_000 });
  await expect(page.getByText(/^Grids and metrics \(\d+\)$/).first()).toBeVisible();
  await expect(page.getByText(/^Dashboards \(\d+\)$/).first()).toBeVisible();
  await page.getByRole("button", { name: "Metric dependencies", exact: true }).click();
  await expect(page.getByPlaceholder("Find metric…")).toBeVisible();
});


// Compact now says what it did where it was clicked (owner, 2026-12-17:
// "click does nothing" — its message went to the end of the chat).
test("Compact now says in the memory panel what it compacted", async ({ page }) => {
  await mockApi(page);
  const SESSION_ID = "sess-mem";
  const session = { id: SESSION_ID, app_id: "app-1", llm_provider: "openai", llm_model: "gpt-6.1-terra", created_at: "2026-12-17T09:00:00Z", title: "Memory test" };
  const status = (percent: number) => ({ capacity_tokens: 120000, used_tokens: percent * 1200, percent, conversation_tokens: percent * 1200,
    attachment_tokens: 0, notes_tokens: 0, summary_tokens: 0, attachments: [], reads: 0, notes: [], compactions: percent < 100 ? 1 : 0, compact_at_percent: 85 });
  await page.route("**/api/ai/sessions", (route) => route.request().method() === "GET" ? route.fulfill(json([session])) : route.fallback());
  await page.route("**/api/ai/settings", (route) => route.fulfill(json({ provider: "openai", model: "gpt-6.1-terra", has_key: true })));
  await page.route(`**/api/ai/sessions/${SESSION_ID}`, (route) => route.fulfill(json({ session, messages: [], documents: [], memory: status(152) })));
  await page.route(`**/api/ai/sessions/${SESSION_ID}/memory`, (route) => route.fulfill(json(status(152))));
  await page.route(`**/api/ai/sessions/${SESSION_ID}/memory/compact`, (route) => route.fulfill(json({ memory: status(9), messages: [],
    note: "🧠 Memory compacted, as you asked: it was 152% full. 12 long tool results of the questions answered so far were shortened: I read again what I need. Memory is now 9% full — we go on in this session." })));
  await page.route(`**/api/ai/sessions/${SESSION_ID}/proposals`, (route) => route.fulfill(json([])));
  await page.route(`**/api/ai/sessions/${SESSION_ID}/workbook-map`, (route) => route.fulfill(json({ sheets: [], rows: [] })));
  await loadAs(page, "developer");
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "AI Developer" }).click();
  await page.getByRole("button", { name: /Memory test/ }).first().click();
  await page.getByRole("button", { name: /memory/i }).filter({ hasText: "152%" }).click();
  await page.getByRole("button", { name: "Compact now" }).click();
  await expect(page.getByRole("status").filter({ hasText: "12 long tool results of the questions answered so far were shortened" })).toBeVisible();
  await expect(page.getByText("Memory: 9% full", { exact: false })).toBeVisible();
});

// The Inbox: the tasks waiting for the person come first, the workflows
// they may start after them; the tab counts only what waits (owner,
// 2026-12-17: tasks first, no highlighted 0).
test("the Inbox lists the waiting tasks before Start a workflow, and its tab shows no 0", async ({ page }) => {
  await mockApi(page);
  let tasks: unknown[] = [{ id: "t1", instance_id: "i1", step_def_id: "s1", step_name: "March close review", step_type: "approval", workflow_name: "Monthly close",
    context: {}, status: "in_progress", created_at: "2026-12-14T08:00:00Z", required_comment: false, completion_label: "Complete" }];
  await page.route("**/api/tasks", (route) => route.fulfill(json(tasks)));
  await page.route("**/api/workflow/definitions", (route) => route.fulfill(json([
    { id: "wf-1", name: "Portfolio watch", description: "Every Monday morning", trigger_event: "manual", may_start: true },
  ])));
  await loadAs(page, "dept_head");
  await page.getByRole("button", { name: "Workflow", exact: true }).click();
  const list = page.getByRole("list", { name: "Tasks" });
  await expect(list.getByText("March close review")).toBeVisible({ timeout: 15_000 });
  const start = page.getByText("Start a workflow", { exact: true });
  expect((await list.boundingBox())!.y).toBeLessThan((await start.boundingBox())!.y);
  await expect(page.locator(".mvx-tabs__count")).toHaveText("1");

  tasks = [];
  await page.reload();
  await page.getByRole("button", { name: "Workflow", exact: true }).click();
  await expect(page.getByText("No pending tasks. You're all caught up.")).toBeVisible({ timeout: 15_000 });
  await expect(page.getByRole("button", { name: /^Inbox/ })).toBeVisible();
  await expect(page.locator(".mvx-tabs__count")).toHaveCount(0);
});
