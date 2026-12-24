import { test, expect, type Locator, type Page } from "@playwright/test";

const API = "http://127.0.0.1:8019";
const BOARD = "/w/board-fixture/p/contenthub";
const TITLE = "Mesh — объединить фильтры исполнителей и упорядочить навбар проекта";
const LAST = "Wally with a very long project member name";
const target = '[data-testid="task-card"][data-task-id="fixture-task-315"]';
const cards = '[data-testid="task-card"]';

// External boundary: HTTP fixture data, with a production-sized member list and
// a legacy saved search. The real board, filtering, popover and toolbar render.
async function prepare(page: Page, locale: string) {
  await page.request.post(`${API}/__fixture`, { data: { resetTheme: true, resetTasks: true } });
  await page.route("**/api/v1/auth/me", async (route) => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...await response.json(), locale } });
  });
  await page.route("**/projects/pagination-project/members", async (route) => {
    const members = Array.from({ length: 35 }, (_, i) => ({
      id: `member-${i}`, project_id: "pagination-project", role: "member",
      agent_id: `agent-${i}`, agent_name: i === 34 ? LAST : `Agent ${String(i).padStart(2, "0")}`,
    }));
    await route.fulfill({ json: { members, count: members.length } });
  });
  await page.route("**/projects/pagination-project/tasks?*", async (route) => {
    const response = await route.fetch();
    const data = await response.json();
    for (const task of data.items) {
      if (task.id === "fixture-task-315") Object.assign(task, {
        title: TITLE, assignee_id: "agent-34", assignee_type: "agent", assignee_name: LAST,
      });
    }
    await route.fulfill({ response, json: data });
  });
  await page.route("**/projects/pagination-project/views", async (route) => {
    await route.fulfill({ json: { views: [{
      id: "long-search", project_id: "pagination-project", name: "Long saved search",
      view_type: "board", filters: { search: TITLE }, is_shared: false,
    }], count: 1 } });
  });
  await page.goto(BOARD);
  await expect(page.locator(target)).toBeVisible({ timeout: 60_000 });
  await expect(page.locator(cards)).toHaveCount(39);
}

async function insideViewport(locator: Locator) {
  const box = (await locator.boundingBox())!;
  const { width, height } = locator.page().viewportSize()!;
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.y).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(width);
  expect(box.y + box.height).toBeLessThanOrEqual(height);
}

async function scrollToLast(page: Page, panel: Locator) {
  const scroll = panel.locator(".overflow-y-auto");
  await scroll.hover();
  await page.mouse.wheel(0, 5000);
  await expect.poll(() => scroll.evaluate((e) => e.scrollTop + e.clientHeight >= e.scrollHeight - 1)).toBe(true);
  const last = panel.getByRole("checkbox", { name: LAST });
  // Assert before clicking: Playwright must not rescue a clipped row by scrolling the page.
  expect((await panel.boundingBox())!.y).toBeGreaterThanOrEqual((await page.locator("main").boundingBox())!.y);
  await insideViewport(last.locator(".."));
  const row = (await last.locator("..").boundingBox())!;
  const viewport = (await scroll.boundingBox())!;
  expect(row.y).toBeGreaterThanOrEqual(viewport.y - 1);
  expect(row.y + row.height).toBeLessThanOrEqual(viewport.y + viewport.height + 1);
  await expect.poll(() => last.evaluate((e) => {
    const r = e.getBoundingClientRect();
    return e.parentElement!.contains(document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2));
  })).toBe(true);
  await expect.poll(() => page.evaluate(() => window.scrollY)).toBe(0);
  await expect.poll(() => page.locator("main").evaluate((e) => e.scrollTop)).toBe(0);
  return last;
}

for (const locale of ["en", "ru"]) for (const width of [393, 1440]) {
  test.describe(`board toolbar ${locale} ${width}`, () => {
    test.beforeEach(async ({ page }) => {
      await page.setViewportSize({ width, height: width === 393 ? 852 : 900 });
      await prepare(page, locale);
    });

    test("last assignee is selectable without scrolling the page, including viewport resize", async ({ page }, info) => {
      if (width === 393) await page.getByRole("button", { name: /^(Filters|Фильтры)$/ }).click();
      const trigger = page.getByRole("button", { name: /^(Assignees|Исполнители)/ }).filter({ visible: true });
      await trigger.click();
      const panel = page.getByRole("dialog").filter({ has: page.getByRole("radiogroup") });
      await expect(panel.getByRole("checkbox")).toHaveCount(35);
      const last = await scrollToLast(page, panel);
      await info.attach("last-assignee", { body: await page.screenshot(), contentType: "image/png" });
      await last.check();
      await expect(last).toBeChecked();
      await expect(page.locator(cards)).toHaveCount(1);
      await expect(page.locator(target)).toBeVisible();
      expect(await page.evaluate(() => window.scrollY)).toBe(0);
      expect(await page.locator("main").evaluate((e) => e.scrollTop)).toBe(0);

      // Short mobile window: the open popover must reposition above its trigger.
      if (width === 393) {
        await page.setViewportSize({ width, height: 600 });
        await expect.poll(async () => (await panel.boundingBox())!.y + (await panel.boundingBox())!.height).toBeLessThanOrEqual(600);
        const resizedLast = await scrollToLast(page, panel);
        await info.attach("resized-assignees", { body: await page.screenshot(), contentType: "image/png" });
        await resizedLast.uncheck();
        await expect(page.locator(cards)).toHaveCount(39);
        await page.setViewportSize({ width, height: 852 });
      }
      await page.keyboard.press("Escape");
      await expect(panel).toHaveCount(0);
      await expect(trigger).toBeFocused();
    });

    test("label text keeps the popover open for multiple assignees and type selection", async ({ page }, info) => {
      const idsBefore = await page.locator(cards).evaluateAll((els) => els.map((e) => e.getAttribute("data-task-id")).sort());
      if (width === 393) await page.getByRole("button", { name: /^(Filters|Фильтры)$/ }).click();
      const trigger = page.getByRole("button", { name: /^(Assignees|Исполнители)/ }).filter({ visible: true });
      await trigger.click();
      const panel = page.getByRole("dialog").filter({ has: page.getByRole("radiogroup") });
      const last = await scrollToLast(page, panel);
      // Click the visible name, not the input: native label activation blurs
      // the currently focused radio before it focuses/toggles the checkbox.
      await panel.getByText(LAST, { exact: true }).click();
      await expect(panel).toBeVisible();
      await expect(last).toBeChecked();
      await expect(page.locator(cards)).toHaveCount(1);
      await expect(page.locator(target)).toBeVisible();
      await info.attach("name-selected", { body: await page.screenshot(), contentType: "image/png" });
      const scroll = panel.locator(".overflow-y-auto");
      await scroll.hover();
      await page.mouse.wheel(0, -5000);
      await expect.poll(() => scroll.evaluate((e) => e.scrollTop)).toBe(0);
      const first = panel.getByRole("checkbox", { name: "Agent 00", exact: true });
      await panel.getByText("Agent 00", { exact: true }).click();
      await expect(first).toBeChecked();
      await expect(last).toBeChecked();
      await expect(page.locator(cards)).toHaveCount(1);
      await scrollToLast(page, panel);
      await panel.getByText(LAST, { exact: true }).click();
      await expect(last).not.toBeChecked();
      await expect(first).toBeChecked();
      await expect(page.locator(cards)).toHaveCount(0);
      // Positive control: the input itself still toggles the same task set.
      await last.check();
      await expect(page.locator(cards)).toHaveCount(1);
      await panel.getByRole("button", { name: /^(Clear|Сбросить)$/ }).click();
      await expect.poll(() => page.locator(cards).evaluateAll((els) => els.map((e) => e.getAttribute("data-task-id")).sort())).toEqual(idsBefore);
      const users = panel.getByRole("radio", { name: /^(Users|Пользователи)$/ });
      await users.locator("..").locator("span").click();
      await expect(users).toBeChecked();
      await expect(panel).toBeVisible();
      await expect(page.locator(cards)).toHaveCount(0);
      await panel.getByRole("button", { name: /^(Clear|Сбросить)$/ }).click();
      await expect(page.locator(cards)).toHaveCount(39);
      await page.keyboard.press("Tab");
      await expect(first).toBeFocused();
      await page.keyboard.press("Space");
      await expect(first).toBeChecked();
      await expect(panel).toBeVisible();
      await expect(page.locator(cards)).toHaveCount(0);
      await last.focus();
      await page.keyboard.press("Tab");
      await expect(panel).toHaveCount(0);
      await trigger.click();
      await page.locator("main").click({ position: { x: 1, y: 1 } });
      await expect(panel).toHaveCount(0);
    });

    test("long saved search stays inside the toolbar and its clear icon restores the exact set", async ({ page }, info) => {
      const idsBefore = await page.locator(cards).evaluateAll((els) => els.map((e) => e.getAttribute("data-task-id")).sort());
      await page.locator('.mesh-project-tabs button[aria-haspopup="menu"]').click();
      await page.getByRole("button", { name: "Long saved search", exact: true }).click();
      await page.keyboard.press("Escape");
      await expect(page.locator(cards)).toHaveCount(1);
      await expect(page.locator(target)).toBeVisible();
      const chip = page.getByRole("button", { name: `${locale === "en" ? "Clear search filter:" : "Сбросить текстовый фильтр:"} ${TITLE}` });
      await expect(chip).toHaveAttribute("title", new RegExp(TITLE));
      await insideViewport(chip);
      await insideViewport(chip.locator("svg"));
      await insideViewport(page.getByRole("button", { name: /^(New Task|Новая задача)$/ }));
      expect(await page.locator("main").evaluate((e) => e.scrollWidth)).toBeLessThanOrEqual(await page.locator("main").evaluate((e) => e.clientWidth));
      await info.attach("long-saved-search", { body: await page.screenshot(), contentType: "image/png" });
      await chip.locator("svg").click();
      await expect(chip).toHaveCount(0);
      await expect.poll(() => page.locator(cards).evaluateAll((els) => els.map((e) => e.getAttribute("data-task-id")).sort())).toEqual(idsBefore);
      await page.getByRole("button", { name: /^(New Task|Новая задача)$/ }).click();
      await expect(page.getByRole("dialog")).toBeVisible();
    });
  });
}
