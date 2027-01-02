import { expect, type Page } from "@playwright/test";

// Page scans shared by the interface and experience cases: what a person
// would notice on any page, measured the same way everywhere.

/** The sidebar's pages, its group headers left out. */
export async function sidebarPages(page: Page): Promise<string[]> {
  return page.getByRole("navigation", { name: "Primary" }).evaluate(nav =>
    [...nav.querySelectorAll("button, a")]
      .filter(el => el.getAttribute("aria-expanded") === null)
      .map(el => (el.getAttribute("aria-label") || el.textContent || "").trim().replace(/\s+/g, " "))
      .filter(Boolean));
}

/** Waits until nothing in the page body says it is still loading. */
export async function settled(page: Page, timeout = 25_000) {
  await expect(page.locator("main").getByText(/^Loading/)).toHaveCount(0, { timeout });
}

/** Text cut off where it stands: clipped or ellipsed sideways, or clamped. */
export async function cutText(page: Page): Promise<string[]> {
  return page.evaluate(() => {
    const out: string[] = [];
    const root = document.querySelector("main") ?? document.body;
    for (const el of root.querySelectorAll<HTMLElement>("*")) {
      if (el.offsetParent === null) continue;
      const own = [...el.childNodes].some(n => n.nodeType === Node.TEXT_NODE && (n.textContent ?? "").trim() !== "");
      if (!own) continue;
      const cs = getComputedStyle(el);
      // Text kept for screen readers only (clipped to a pixel on purpose).
      const srOnly = (cs.position === "absolute" && el.clientWidth <= 1 && el.clientHeight <= 1)
        || /rect\(0(px)?,? 0(px)?,? 0(px)?,? 0(px)?\)/.test(cs.clip) || cs.clipPath === "inset(50%)";
      if (srOnly) continue;
      const sideways = (cs.overflowX === "hidden" || cs.overflowX === "clip" || cs.textOverflow === "ellipsis") && el.scrollWidth > el.clientWidth + 1;
      const clamped = cs.getPropertyValue("-webkit-line-clamp") !== "none" && cs.getPropertyValue("-webkit-line-clamp") !== "" && el.scrollHeight > el.clientHeight + 1;
      if (sideways || clamped) {
        const cls = typeof el.className === "string" && el.className ? "." + el.className.split(" ")[0] : "";
        out.push(`${el.tagName.toLowerCase()}${cls}: "${(el.textContent ?? "").trim().slice(0, 60)}"`);
      }
    }
    return [...new Set(out)];
  });
}

/** Whether the page, or its main area, runs wider than the window. */
export async function spillsOver(page: Page): Promise<string> {
  return page.evaluate(() => {
    const doc = document.scrollingElement as HTMLElement;
    const main = document.querySelector("main") as HTMLElement | null;
    if (doc.scrollWidth > window.innerWidth + 1) return `the page is ${doc.scrollWidth}px wide in a ${window.innerWidth}px window`;
    if (main && main.scrollWidth > main.clientWidth + 1) return `the main area is ${main.scrollWidth}px wide in ${main.clientWidth}px`;
    return "";
  });
}

/** Controls a screen reader would announce without a name. */
export async function unnamedControls(page: Page): Promise<string[]> {
  return page.evaluate(() => {
    const out: string[] = [];
    const root = document.querySelector("main") ?? document.body;
    const named = (el: Element) => {
      const by = (el.getAttribute("aria-labelledby") ?? "").split(" ").filter(Boolean)
        .map(id => document.getElementById(id)?.textContent ?? "").join(" ");
      const id = el.getAttribute("id");
      const forLabel = id ? document.querySelector(`label[for="${CSS.escape(id)}"]`)?.textContent ?? "" : "";
      // textContent, not innerText: a part drawn later (content-visibility)
      // has no innerText yet, though a screen reader reads its text.
      const parts = [el.getAttribute("aria-label"), by, el.getAttribute("title"), el.textContent,
        forLabel, el.closest("label")?.textContent, el.getAttribute("placeholder"), (el as HTMLInputElement).value && el.tagName === "INPUT" && ["submit", "button"].includes((el as HTMLInputElement).type) ? (el as HTMLInputElement).value : ""];
      return parts.some(p => (p ?? "").trim() !== "");
    };
    const sel = "button, [role=button], input:not([type=hidden]), select, textarea, [role=switch], [role=checkbox], a[href]";
    for (const el of root.querySelectorAll(sel)) {
      if ((el as HTMLElement).offsetParent === null) continue;
      if (!named(el)) out.push((el as HTMLElement).outerHTML.replace(/\s+/g, " ").slice(0, 140));
    }
    return out;
  });
}

/** What a business user should never read: ids, codes, empty placeholders.
 * leaveOut names parts not to read, such as what people typed themselves. */
export async function rawWords(page: Page, leaveOut?: string): Promise<string[]> {
  const hide = leaveOut ? await page.addStyleTag({ content: `${leaveOut} { display: none !important; }` }) : null;
  const text = await page.locator("main").innerText();
  if (hide) await hide.evaluate(el => (el as Element).remove());
  const out: string[] = [];
  for (const id of text.match(/\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b/g) ?? []) out.push(`an id: ${id}`);
  for (const code of text.match(/\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b/g) ?? []) out.push(`a code: ${code}`);
  for (const word of ["undefined", "NaN", "[object Object]", "null"]) {
    if (new RegExp(`(^|[^\\w])${word.replace(/[[\]]/g, "\\$&")}([^\\w]|$)`).test(text)) out.push(`shows "${word}"`);
  }
  return [...new Set(out)];
}

/** Opens a sidebar page by its name and waits for it to settle. */
export async function openPage(page: Page, name: string) {
  await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name, exact: true }).click();
  await settled(page);
}

/** Opens a dashboard by its name from the Dashboards page's own list, which
 * works with the sidebar open or collapsed. */
export async function showDashboard(page: Page, name: string) {
  const own = page.locator("main").getByRole("button", { name, exact: true });
  if (!(await own.count())) await openPage(page, "Dashboards");
  await own.first().click();
  await expect(own.first()).toHaveAttribute("aria-pressed", "true");
  await settled(page);
}

/** Collapses the sidebar, or expands it again. */
export async function toggleSidebar(page: Page, collapse: boolean) {
  await page.getByRole("button", { name: collapse ? "Collapse sidebar" : "Expand sidebar", exact: true }).click();
}
