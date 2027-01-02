import type { Page, TestInfo } from "@playwright/test";
import { test, expect, S, login, shot } from "./fixtures";
import { sidebarPages, cutText, spillsOver, unnamedControls, openPage, toggleSidebar, showDashboard } from "./scans";

// The interface: every page opens, nothing is cut off or spills over, every
// control can be named, the keyboard works, and the console says what it did.

const roles = ["dana.dev", "anna.de", "bea.admin", "tom.admin"] as const;
type Role = typeof roles[number];

// The pages this work added or changed, by role: a dashboard by its name.
const pagesOf: Record<Role, string[]> = {
  "dana.dev": ["Library", "Metrics", "AI Advisor", "Model Map", "Dashboards"],
  "anna.de": ["dashboard:Demand forecast", "dashboard:Capacity plan", "AI Advisor chat", "My models"],
  "bea.admin": ["Roles", "My models"],
  "tom.admin": ["Job limits", "AI keys"],
};

async function visit(page: Page, target: string) {
  if (target.startsWith("dashboard:")) {
    await showDashboard(page, target.slice("dashboard:".length));
  } else {
    await openPage(page, target);
  }
}

async function errorShown(page: Page) {
  const main = page.locator("main");
  if ((await main.count()) !== 1) return `the page has ${await main.count()} main regions, not one`;
  if (await main.locator(".mvx-error-state").count()) return (await main.locator(".mvx-error-state").first().innerText()).slice(0, 120);
  const text = await main.innerText();
  const m = text.match(/(Something went wrong|could not be loaded|This page could not)[^\n]*/i);
  return m ? m[0] : "";
}

test("UI-01 Every sidebar page opens for every role, with no error, no server failure and no endless loading", async ({ page }, info) => {
  const failures: string[] = [];
  const serverErrors: string[] = [];
  page.on("response", r => {
    if (r.url().includes("/api/") && r.status() >= 500) serverErrors.push(`${r.status()} ${r.request().method()} ${new URL(r.url()).pathname}`);
  });
  const opened: Record<string, string[]> = {};
  for (const role of roles) {
    await login(page, role);
    opened[role] = [];
    for (const name of await sidebarPages(page)) {
      try {
        await openPage(page, name);
        const err = await errorShown(page);
        if (err) failures.push(`${role} › ${name}: ${err}`);
        opened[role].push(name);
      } catch (e) {
        failures.push(`${role} › ${name}: ${(e as Error).message.split("\n")[0]}`);
      }
    }
  }
  await info.attach("pages-opened.json", { body: JSON.stringify(opened, null, 1), contentType: "application/json" });
  expect(failures).toEqual([]);
  expect([...new Set(serverErrors)]).toEqual([]);
});

async function scanPages(page: Page, info: TestInfo, check: (page: Page) => Promise<string[]>, collapsed: boolean[]) {
  const found: string[] = [];
  for (const role of roles) {
    await login(page, role);
    for (const fold of collapsed) {
      if (fold) await toggleSidebar(page, true);
      for (const target of pagesOf[role]) {
        await visit(page, target);
        for (const f of await check(page)) found.push(`${role} › ${target}${fold ? " (sidebar collapsed)" : ""}: ${f}`);
      }
      if (fold) await toggleSidebar(page, false);
    }
  }
  await info.attach("findings.json", { body: JSON.stringify(found, null, 1), contentType: "application/json" });
  return found;
}

test("UI-02 Nothing is cut off or runs wider than the window, with the sidebar open or collapsed", async ({ page }, info) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  const found = await scanPages(page, info, async p => {
    const out = await cutText(p);
    const wide = await spillsOver(p);
    return wide ? [...out, wide] : out;
  }, [false, true]);
  expect(found).toEqual([]);
});

test("UI-03 Every control on these pages has a name a screen reader can read", async ({ page }, info) => {
  const found = await scanPages(page, info, unnamedControls, [false]);
  expect(found).toEqual([]);
});

test("UI-04 Escape closes the live-revision question and saves nothing", async ({ page, dana }) => {
  const read = async () => {
    const list = await dana.call("GET", `/api/metrics?revision_id=${S.revision_id}`);
    return ((Array.isArray(list) ? list : list.metrics) as { id: string; blank_as_zero?: boolean }[]).find(m => m.id === S.metrics.promo)?.blank_as_zero === true;
  };
  const before = await read();
  await login(page, "dana.dev");
  await openPage(page, "Metrics");
  await page.getByRole("button", { name: "Edit metric promo", exact: true }).click();
  const box = page.getByRole("checkbox", { name: "A blank cell counts as 0", exact: true });
  await box.click();
  await page.getByRole("complementary", { name: "Edit metric" }).getByRole("button", { name: "Save", exact: true }).click();
  // A question that needs an answer is an alert dialog (WAI-ARIA).
  const question = page.getByRole("alertdialog");
  await expect(question).toContainText("Edit the live revision?");
  await page.keyboard.press("Escape");
  await expect(question).toHaveCount(0);
  expect(await read()).toBe(before);
  await page.getByRole("complementary", { name: "Edit metric" }).getByRole("button", { name: "Cancel", exact: true }).click();
});

test("UI-05 When the application or model a person had open is gone, the console says which it opened", async ({ page }, info) => {
  await page.addInitScript(({ persona, app }) => {
    if (sessionStorage.getItem("uat-seeded")) return;
    sessionStorage.setItem("uat-seeded", "1");
    localStorage.setItem("dev_persona", persona);
    localStorage.setItem("selected_app_id", app);
    localStorage.setItem("selected_model_id", "22222222-2222-4222-8222-222222222222");
  }, { persona: S.users["dana.dev"].persona, app: S.app_id });
  await page.goto("/");
  const notice = page.getByTestId("selection-replaced-banner");
  await expect(notice).toContainText("The model you had open is not available");
  await expect(notice).toContainText(/This is .+ in Demand Planning/);
  await shot(page, info, "model-replaced-notice");
  await notice.getByRole("button", { name: "OK", exact: true }).click();
  await expect(notice).toHaveCount(0);
  // Not a word when nothing was replaced.
  await login(page, "anna.de");
  await expect(page.getByTestId("selection-replaced-banner")).toHaveCount(0);
});
