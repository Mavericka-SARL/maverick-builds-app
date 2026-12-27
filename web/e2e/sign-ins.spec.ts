/**
 * Admin › Sign-ins: a tenant's people's sign-ins with the failures and why,
 * one person's or failures only, older pages, and the warning when the
 * gateway may not read the events. Self-contained. SHOTS=<folder> keeps pictures.
 */
import { test, expect, type Page } from "@playwright/test";
import { mockApi, loadAs } from "./mocks";

const SHOTS = process.env.SHOTS;
const json = (body: unknown, status = 200) => ({ status, contentType: "application/json", body: JSON.stringify(body) });
const people = [
  { id: "u-anna", name: "Anna Berg", email: "anna@northwind.test" },
  { id: "u-tom", name: "Tom Lind", email: "tom@northwind.test" },
];
const rec = (id: string, at: string, type: string, who: (typeof people)[number], error = "") => ({
  id, at, type, person_id: who.id, name: who.name, email: who.email, username: who.email, client: "mavericks-web", ip_address: "203.0.113.7", ...(error ? { error } : {}),
});
const first = [
  rec("e5", "2026-12-27T09:14:00Z", "LOGIN_ERROR", people[1], "invalid_user_credentials"),
  rec("e4", "2026-12-27T09:13:00Z", "LOGIN_ERROR", people[1], "user_temporarily_disabled"),
  rec("e3", "2026-12-27T08:00:00Z", "UPDATE_TOTP", people[0]),
];
const older = [rec("e2", "2026-12-26T17:30:00Z", "LOGOUT", people[0]), rec("e1", "2026-12-26T08:02:00Z", "LOGIN", people[0])];

type Policy = { scope: string; require_two_step: boolean; installation_requires?: boolean; without_two_step: typeof people };
const policyOf = (more: Partial<Policy> = {}): Policy => ({ scope: "tenant", require_two_step: false, without_two_step: [people[1]], ...more });

async function open(page: Page, persona: string, answer: (u: URL) => unknown, policy: (method: string, body: unknown) => { status: number; body: unknown } = () => ({ status: 200, body: policyOf() })) {
  await mockApi(page);
  await page.route((u) => u.pathname === "/api/admin/sign-ins", (r) => r.fulfill(json(answer(new URL(r.request().url())))));
  await page.route((u) => u.pathname === "/api/admin/sign-in-policy", (r) => {
    const a = policy(r.request().method(), r.request().postDataJSON());
    return r.fulfill(json(a.body, a.status));
  });
  await loadAs(page, persona);
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "Sign-ins", exact: true }).click();
  await expect(page.getByTestId("sign-ins")).toBeVisible({ timeout: 15_000 });
}

test("a tenant administrator sees who signed in, the failures and why, and older ones", async ({ page }) => {
  const asked: string[] = [];
  await open(page, "tenant_admin", (u) => {
    asked.push(u.search);
    const base = { scope: "tenant", people, kept_days: 90, read_at: "2026-12-27T09:15:00Z" };
    if (u.searchParams.get("person") === "u-anna") return { ...base, records: [...first, ...older].filter(r => r.person_id === "u-anna") };
    if (u.searchParams.get("failed") === "1") return { ...base, records: first.slice(0, 2) };
    if (u.searchParams.get("before") === "c1") return { ...base, records: older };
    return { ...base, records: first, next: "c1" };
  });
  const table = page.getByRole("table");
  await expect(table.getByRole("row")).toHaveCount(4);
  const newest = table.getByRole("row").nth(1);
  await expect(newest).toContainText("Sign-in failed");
  await expect(newest).toContainText("wrong password or code");
  await expect(newest).toContainText("Tom Lind");
  await expect(newest).toContainText("203.0.113.7");
  await expect(newest).toContainText("Console");
  await expect(table.getByRole("row").nth(2)).toContainText("made to wait after too many failures");
  await expect(table.getByRole("row").nth(3)).toContainText("Two-step sign-in set up");
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/sign-ins.png`, fullPage: true });

  await page.getByRole("button", { name: "Show older" }).click();
  await expect(table.getByRole("row")).toHaveCount(6);
  await expect(table.getByRole("row").nth(5)).toContainText("Signed in");
  await expect(page.getByRole("button", { name: "Show older" })).toHaveCount(0);

  await page.getByRole("checkbox", { name: "Failures only" }).check();
  await expect(table.getByRole("row")).toHaveCount(3);
  await page.getByRole("checkbox", { name: "Failures only" }).uncheck();
  await page.getByLabel("Whose sign-ins").selectOption("u-anna");
  await expect(table.getByRole("row")).toHaveCount(4);
  await expect(table).not.toContainText("Tom Lind");
  expect(asked).toContain("?person=u-anna");
  expect(asked).toContain("?failed=1");
});

test("the page says so when the gateway may not read the sign-in events", async ({ page }) => {
  await open(page, "tenant_admin", () => ({ scope: "tenant", people, kept_days: 90, records: [],
    read_error: "read the realm's sign-in events: GET /events: 403 Forbidden" }));
  await expect(page.getByText(/The sign-in events are not being read/)).toBeVisible();
  await expect(page.getByText(/view-events right/)).toBeVisible();
  await expect(page.getByText("No sign-ins yet")).toBeVisible();
});

test("an administrator requires two-step sign-in, and sees who it stops", async ({ page }) => {
  let saved = false;
  let mine = false; // the administrator's own two-step sign-in
  await open(page, "tenant_admin", () => ({ scope: "tenant", people, kept_days: 90, records: first }), (method, body) => {
    if (method === "PUT") {
      if (!mine) return { status: 409, body: { error: "set up your own two-step sign-in first (your account menu, Password and two-step sign-in), then require it of others" } };
      saved = (body as { require_two_step: boolean }).require_two_step;
    }
    return { status: 200, body: policyOf({ require_two_step: saved }) };
  });
  const card = page.getByTestId("two-step-policy");
  await expect(card).toContainText("Not required");
  await expect(card).toContainText("1 person signs in with a password alone: Tom Lind.");
  await card.getByRole("button", { name: "Require two-step sign-in" }).click();
  await expect(card).toContainText("set up your own two-step sign-in first");
  mine = true;
  await card.getByRole("button", { name: "Require two-step sign-in" }).click();
  await expect(card).toContainText("Required");
  await expect(card).toContainText("must set it up at their next visit: Tom Lind.");
  if (SHOTS) await card.screenshot({ path: `${SHOTS}/two-step-policy.png` });
  await card.getByRole("button", { name: "Stop requiring it" }).click();
  await expect(card).toContainText("Not required");
});
