import {
  test,
  expect,
  type APIRequestContext,
  type BrowserContext,
  type Page,
} from "@playwright/test";
import { loginWithRetry, pinUiLocale } from "./auth-helper";
import { rateLimitAware } from "./api-retry";

/**
 * E2E scenario: board-drag-filter
 * Scenario doc: web/e2e-scenarios/board-drag-filter.md
 *
 * What this suite proves:
 *   1. dragging a card to another column changes its status SERVER-SIDE, not
 *      just its position in the DOM (§1n — a repaint is not a move);
 *   2. a legacy saved text filter narrows the visible card set to the matching
 *      task, stays visible, and restores the board when cleared.
 *
 * Own login, own browser context — not shared with authed-app.spec.ts or any
 * other spec file. Mesh rotates refresh tokens one-shot; replaying a session
 * across contexts trips theft detection and revokes every session for the
 * user (internal/auth/service.go, ErrTokenReused). See task-board-load.md.
 */

test.describe.configure({ mode: "serial" });

const SANDBOX_WS_SLUG = "e2e-ci-sandbox";
const SANDBOX_PROJECT_SLUG = "e2e-fixtures";
const SCRATCH_PREFIX = "[e2e-board]";

let context: BrowserContext;
let page: Page;
let api: APIRequestContext;
let accessToken = "";
let projectId = "";
let wsSlug = "";
let projectSlug = "";

let dragTaskId = "";
let controlTaskId = "";
let savedViewId = "";
const createdTaskIds: string[] = [];
let sourceStatusId = "";
let targetStatusId = "";

const consoleErrors: string[] = [];
const pageErrors: string[] = [];
const failedApiCalls: string[] = [];

function authHeaders(): Record<string, string> {
  return { Authorization: `Bearer ${accessToken}` };
}

// Unique per run so concurrent CI runs (two PRs, or a GitLab + GitHub mirror
// run in flight at once) never share a title or a search hit.
const runTag = process.env.CI_JOB_ID
  ? `gl-${process.env.CI_JOB_ID}`
  : process.env.GITHUB_RUN_ID
    ? `gh-${process.env.GITHUB_RUN_ID}-${process.env.GITHUB_RUN_ATTEMPT ?? "1"}`
    : `local-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
const dragTaskTitle = `${SCRATCH_PREFIX} drag+filter ${runTag}`;
// Deliberately excludes runTag: this owned card must disappear during search.
const controlTaskTitle = `${SCRATCH_PREFIX} nonmatching control`;

const boardUrl = () => `/w/${wsSlug}/p/${projectSlug}`;

function taskCard(taskId: string) {
  return page.locator(`[data-testid="task-card"][data-task-id="${taskId}"]`);
}

function columnTaskLocator(columnStatusId: string, taskId: string) {
  return page.locator(
    `[data-testid="board-column"][data-status-id="${columnStatusId}"] [data-testid="task-card"][data-task-id="${taskId}"]`
  );
}

test.beforeAll(async ({ browser }) => {
  // A 429 retry honours the server's Retry-After (up to 65s) — give the hook
  // room for that plus the rest of its own setup work.
  test.setTimeout(120_000);

  context = await browser.newContext();
  // UI language from this context's own /auth/me, never the shared account's stored locale (see pinUiLocale).
  await pinUiLocale(context, "en");

  const { accessToken: token } = await loginWithRetry(
    context.request,
    process.env.E2E_USER_EMAIL!,
    process.env.E2E_USER_PASSWORD!
  );
  accessToken = token;
  api = rateLimitAware(context.request);

  const wsRes = await api.get("/api/v1/workspaces", { headers: authHeaders() });
  expect(wsRes.status(), "/api/v1/workspaces must accept the session").toBe(200);
  const workspaces = (await wsRes.json()) as Array<{ id: string; slug: string }>;
  const workspace = workspaces.find((w) => w.slug === SANDBOX_WS_SLUG);
  expect(
    workspace,
    `the E2E credential must be a member of ${SANDBOX_WS_SLUG} — see task-board-load.md`
  ).toBeTruthy();
  wsSlug = workspace!.slug;

  const projRes = await api.get(`/api/v1/workspaces/${workspace!.id}/projects`, {
    headers: authHeaders(),
  });
  expect(projRes.status(), "the sandbox project list must be readable").toBe(200);
  const projPayload = (await projRes.json()) as {
    items?: Array<{ id: string; slug: string }>;
  };
  const project = (projPayload.items ?? []).find((p) => p.slug === SANDBOX_PROJECT_SLUG);
  expect(project, `project "${SANDBOX_PROJECT_SLUG}" must exist in the sandbox`).toBeTruthy();
  projectId = project!.id;
  projectSlug = project!.slug;

  // Read the project's statuses live — the drag needs two non-closed columns
  // to mean anything, and this must not be assumed from a fixture file.
  const statusesRes = await api.get(`/api/v1/projects/${projectId}/statuses`, {
    headers: authHeaders(),
  });
  expect(statusesRes.status(), "reading project statuses must succeed").toBe(200);
  const statusesBody = (await statusesRes.json()) as
    | Array<{ id: string; position: number; category: string }>
    | { items: Array<{ id: string; position: number; category: string }> };
  const allStatuses = Array.isArray(statusesBody) ? statusesBody : statusesBody.items;
  const visibleStatuses = allStatuses
    .filter((s) => s.category !== "done" && s.category !== "cancelled")
    .sort((a, b) => a.position - b.position);
  expect(
    visibleStatuses.length,
    "board-drag-filter needs at least two non-closed statuses on the sandbox project"
  ).toBeGreaterThanOrEqual(2);
  sourceStatusId = visibleStatuses[0]!.id;
  targetStatusId = visibleStatuses[1]!.id;

  for (const title of [dragTaskTitle, controlTaskTitle]) {
    const createRes = await api.post(`/api/v1/projects/${projectId}/tasks`, {
      headers: authHeaders(),
      data: { title, status_id: sourceStatusId },
    });
    expect(createRes.status(), "creating an owned board fixture must succeed").toBe(201);
    const task = (await createRes.json()) as { id: string };
    // Track immediately so a later setup failure still cleans up this row.
    createdTaskIds.push(task.id);
  }
  dragTaskId = createdTaskIds[0]!;
  controlTaskId = createdTaskIds[1]!;

  page = await context.newPage();
  await page.addInitScript(() => {
    (window as unknown as Record<string, unknown>).__ceErrs = [];
    const orig = console.error.bind(console);
    console.error = (...args: unknown[]) => {
      ((window as unknown as Record<string, unknown[]>).__ceErrs).push(
        args.map(String).join(" ")
      );
      orig(...args);
    };
  });
  page.on("pageerror", (err) => pageErrors.push(err.message));
  page.on("response", (resp) => {
    const url = new URL(resp.url());
    if (!url.pathname.startsWith("/api/v1/")) return;
    // GET /me/ui-state/<scope> answers 404 until the user has stored state for
    // that scope: the documented "nothing saved yet" contract (the theme store
    // treats it as empty). Only this GET is tolerated, nothing else.
    if (
      resp.status() === 404 &&
      resp.request().method() === "GET" &&
      url.pathname.startsWith("/api/v1/me/ui-state/")
    ) {
      return;
    }
    if (resp.status() >= 400 && !url.pathname.endsWith("/auth/refresh")) {
      failedApiCalls.push(`${resp.status()} ${resp.request().method()} ${url.pathname}`);
    }
  });
});

test.afterAll(async () => {
  const cleanupFailures: string[] = [];
  try {
    if (savedViewId) {
      const deleted = await api.delete(`/api/v1/views/${savedViewId}`, { headers: authHeaders() });
      if (!deleted.ok()) cleanupFailures.push("owned view DELETE failed");
    }
    for (const taskId of createdTaskIds) {
      try {
        const delRes = await api.delete(`/api/v1/tasks/${taskId}`, { headers: authHeaders() });
        if (!delRes.ok()) cleanupFailures.push("owned task DELETE failed");
      } catch {
        cleanupFailures.push("owned task DELETE request failed");
      }
      // Verify every row independently, even when a DELETE failed.
      try {
        const getRes = await api.get(`/api/v1/tasks/${taskId}`, { headers: authHeaders() });
        if (getRes.status() !== 404) cleanupFailures.push("deleted owned task did not return 404");
      } catch {
        cleanupFailures.push("owned task verification request failed");
      }
    }
    expect(cleanupFailures, "all owned board fixtures must be deleted and verified").toEqual([]);
  } finally {
    await context?.close();
  }
});

test("dragging a card to another column moves it server-side, not just in the DOM", async () => {
  await page.goto(boardUrl(), { waitUntil: "networkidle" });
  await expect(taskCard(dragTaskId)).toBeVisible({ timeout: 15_000 });
  await expect(columnTaskLocator(sourceStatusId, dragTaskId)).toHaveCount(1);

  const cardBox = await taskCard(dragTaskId).boundingBox();
  expect(cardBox, "drag card has no bounding box").toBeTruthy();

  const targetColumnBox = await page.evaluate((statusId) => {
    const col = document.querySelector(`[data-testid="board-column"][data-status-id="${statusId}"]`);
    if (!col) return null;
    const r = col.getBoundingClientRect();
    return { x: r.x, y: r.y, width: r.width, height: r.height };
  }, targetStatusId);
  expect(targetColumnBox, "target column is not visible on the board").toBeTruthy();

  const startX = cardBox!.x + cardBox!.width / 2;
  const startY = cardBox!.y + cardBox!.height / 2;
  const endX = targetColumnBox!.x + targetColumnBox!.width / 2;
  const endY = targetColumnBox!.y + 30;

  // Same technique web/perf/counters.spec.ts's board.drag measurement already
  // proved reliable against this page's dnd-kit PointerSensor/closestCorners:
  // move past the 5px activationConstraint, then several intermediate steps
  // so collision detection sees the pointer pass over the target column
  // rather than jumping straight from card to endpoint.
  await page.mouse.move(startX, startY);
  await page.mouse.down();
  await page.mouse.move(startX + 10, startY, { steps: 2 });
  await page.mouse.move(endX, startY, { steps: 10 });
  await page.mouse.move(endX, endY, { steps: 10 });
  // The drop's own server round-trip, awaited as such. The board applies the
  // move only after POST /move answers (stores/task.ts), so a DOM assertion
  // with the default 5s expect timeout was really a 5s budget on live prod's
  // /move latency: on its slow tail the card was still in the source column
  // (jobs 155165, 160044, 177207 — dnd-kit had already announced the drop).
  // Wait for the response itself, name its status, and only then check what
  // the board and the server show.
  const moveResponse = page.waitForResponse(
    (r) =>
      r.request().method() === "POST" &&
      new URL(r.url()).pathname === `/api/v1/tasks/${dragTaskId}/move`,
    { timeout: 30_000 }
  );
  await page.mouse.up();
  const move = await moveResponse;
  expect(
    move.ok(),
    `the drop's POST /move must succeed: ${move.status()} ${await move.text()}`
  ).toBe(true);

  // DOM: gone from the source column, present exactly once in the target.
  await expect(columnTaskLocator(sourceStatusId, dragTaskId)).toHaveCount(0);
  await expect(columnTaskLocator(targetStatusId, dragTaskId)).toHaveCount(1);

  // SERVER: a fresh, independent GET — not the store's cached copy — must
  // report the TARGET status id exactly. "Not the source id" alone would
  // also pass for a drop into a third, unintended column.
  const persisted = await api.get(`/api/v1/tasks/${dragTaskId}`, { headers: authHeaders() });
  expect(persisted.status(), "reading the dragged task back must succeed").toBe(200);
  const persistedTask = (await persisted.json()) as { status_id: string };
  expect(
    persistedTask.status_id,
    "the drag must persist server-side to the TARGET status, not just repaint the column"
  ).toBe(targetStatusId);

  expect(failedApiCalls, "the drag made API calls that failed").toEqual([]);
  expect(pageErrors, "uncaught page errors during the drag").toEqual([]);
});

test("a saved text filter is visible, narrows to the matching card and clears", async () => {
  // Exercise a cold board with a slow task response, rather than inheriting
  // the drag test's loaded DOM. The precondition must wait for real cards.
  const tasksUrl = `**/api/v1/projects/${projectId}/tasks*`;
  const pendingTaskRoutes = new Set<Promise<void>>();
  await page.route(tasksUrl, async (route) => {
    const work = (async () => {
      const response = await route.fetch();
      await new Promise((resolve) => setTimeout(resolve, 1_000));
      await route.fulfill({ response });
    })();
    pendingTaskRoutes.add(work);
    try {
      await work;
    } finally {
      pendingTaskRoutes.delete(work);
    }
  });
  await page.goto(boardUrl(), { waitUntil: "domcontentloaded" });
  const cards = page.locator('[data-testid="task-card"]');
  await expect(taskCard(dragTaskId)).toBeVisible({ timeout: 15_000 });
  await expect(taskCard(controlTaskId)).toBeVisible({ timeout: 15_000 });
  await expect
    .poll(() => cards.count(), {
      message:
        "the board must show more than one card before filtering, or a search that returns everything could pass by accident",
      timeout: 15_000,
    })
    .toBeGreaterThan(1);
  await expect(taskCard(dragTaskId)).toBeVisible();
  const cardCountBefore = await cards.count();
  // Cards from one response can render while another delayed response is
  // still in flight. Removing interception then handles that route before
  // its callback can fulfil it. Drain callbacks before removing the route;
  // their errors must still fail the test.
  while (pendingTaskRoutes.size) await Promise.all([...pendingTaskRoutes]);
  await page.unroute(tasksUrl);

  // Old saved views still carry a text filter. There is only the global
  // header search now; restoring a view must expose a removable active chip.
  const viewName = `${SCRATCH_PREFIX} saved filter ${runTag}-${Date.now()}`;
  const createdView = await api.post(`/api/v1/projects/${projectId}/views`, {
    headers: authHeaders(), data: { name: viewName, view_type: "board", filters: { search: runTag } },
  });
  expect(createdView.status()).toBe(201);
  savedViewId = ((await createdView.json()) as { id: string }).id;
  try {
    const views = await api.get(`/api/v1/projects/${projectId}/views`, { headers: authHeaders() });
    expect(((await views.json()) as { views: Array<{ id: string; filters: { search?: string } }> }).views
      .find((view) => view.id === savedViewId)?.filters.search).toBe(runTag);
    await page.reload();
    await page.locator(".mesh-project-tabs button[aria-haspopup]").click();
    await page.getByText(viewName, { exact: true }).click();
    await page.keyboard.press("Escape");
    await expect(page.getByRole("combobox", { name: /search/i })).toHaveCount(1);
    await expect(page.getByRole("textbox", { name: "Search tasks..." })).toHaveCount(0);

    // BEHAVIOR assert: exactly one card left, and it is the right one — a
    // search box that (wrongly) always narrowed to "the first card" would
    // still pass a bare count-of-1 assertion, so name the id too.
    await expect(page.locator('[data-testid="task-card"]')).toHaveCount(1, { timeout: 10_000 });
    await expect(taskCard(dragTaskId)).toBeVisible();

    await expect(taskCard(controlTaskId)).toHaveCount(0);
    await page.getByRole("button", { name: `Clear search filter: ${runTag}` }).click();
    await expect(taskCard(dragTaskId)).toBeVisible();
    await expect(taskCard(controlTaskId)).toBeVisible();

    // Reversible: clearing the filter restores the exact pre-filter count, not
    // just "more than one" (which a filter stuck in a different broken state
    // could also satisfy).
    await expect(page.locator('[data-testid="task-card"]')).toHaveCount(cardCountBefore, {
      timeout: 10_000,
    });
  } finally {
    const viewIdToDelete = savedViewId;
    savedViewId = "";
    if (viewIdToDelete) {
      const deleted = await api.delete(`/api/v1/views/${viewIdToDelete}`, { headers: authHeaders() });
      expect(deleted.ok(), "owned saved view DELETE must succeed").toBe(true);
    }
  }

  expect(failedApiCalls, "filtering made API calls that failed").toEqual([]);
  expect(pageErrors, "uncaught page errors while filtering").toEqual([]);

  const consoleErrs = await page.evaluate(
    () => (window as unknown as Record<string, string[]>).__ceErrs ?? []
  );
  consoleErrors.push(...consoleErrs);
  expect(consoleErrors, "console.error calls detected (F1)").toEqual([]);

  const http5xx = await page.evaluate(() =>
    performance
      .getEntriesByType("resource")
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      .filter((r: any) => r.responseStatus >= 500)
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      .map((r: any) => `${r.responseStatus} ${r.name}`)
  );
  expect(http5xx, "HTTP 5xx responses detected (F1)").toEqual([]);
});

for (const locale of ["en", "ru"] as const) {
  for (const width of [1440, 393]) {
    test(`project search, recurring task and overflow navigation (${locale}, ${width})`, async () => {
      test.setTimeout(90_000);
      await pinUiLocale(page, locale);
      await page.setViewportSize({ width, height: width === 393 ? 852 : 900 });
      try {
        await page.goto(boardUrl());
        await expect(taskCard(dragTaskId)).toBeVisible();
        const search = page.locator('header input[name="mesh-task-search"]');
        await expect(search).toHaveCount(1);
        await expect(search).toBeVisible();
        await expect(page.locator('.mesh-mobile-board-toolbar input[type="text"]')).toHaveCount(0);
        for (const query of [dragTaskTitle, `#${dragTaskId.slice(0, 8)}`]) {
          await search.fill(query);
          await page.getByRole("option").filter({ hasText: dragTaskTitle }).click();
          await expect(page).toHaveURL(new RegExp(`/t/${dragTaskId}$`));
          await expect(page.getByRole("heading", { name: dragTaskTitle, exact: true })).toBeVisible();
          await page.locator('.mesh-project-tabs button[data-tab-id="board"]').click();
          await expect(page).toHaveURL(new RegExp(`${boardUrl()}$`));
        }

        await page.getByRole("button", { name: locale === "ru" ? "Создать повторяемую задачу" : "New recurring task", exact: true }).click();
        await expect(page.getByRole("dialog", { name: locale === "ru" ? "Новое расписание повторов" : "New Recurring Schedule" })).toBeVisible();
        await page.keyboard.press("Escape");

        const more = page.locator('.mesh-project-tabs button[aria-haspopup="menu"]');
        for (const [id, title, route] of [
          ["updates", locale === "ru" ? "Обновления" : "Updates", "updates"],
          ["stats", locale === "ru" ? "Статистика" : "Statistics", "stats"],
        ]) {
          await expect(page.locator(`.mesh-project-tabs button[data-tab-id="${id}"]`)).toHaveCount(0);
          await expect(page.getByRole("menuitem", { name: title, exact: true })).toHaveCount(0);
          await more.click();
          const fixed = await page.getByRole("menuitem").evaluateAll((els) => els.map((el) => (el as HTMLElement).dataset.tabId).filter((id) => id === "updates" || id === "stats"));
          expect(fixed).toEqual(["updates", "stats"]);
          await page.getByRole("menuitem", { name: title, exact: true }).click();
          await expect(page).toHaveURL(new RegExp(`/${route}$`));
          await expect(more).toHaveClass(/bg-muted/);
          await more.click();
          await expect(page.getByRole("menuitem", { name: title, exact: true })).toHaveAttribute("aria-current", "page");
          await page.keyboard.press("Escape");
          await page.goto(`${boardUrl()}/${route}`);
          await expect(more).toHaveClass(/bg-muted/);
          await page.locator('.mesh-project-tabs button[data-tab-id="board"]').click();
          await expect(page).toHaveURL(new RegExp(`${boardUrl()}$`));
        }
        await more.click();
        const calendar = page.getByRole("menuitem", { name: locale === "ru" ? "Календарь" : "Calendar", exact: true });
        if (await calendar.count()) await calendar.click();
        else {
          await page.keyboard.press("Escape");
          await page.locator('.mesh-project-tabs button[data-tab-id="calendar"]').click();
        }
        await expect(page).toHaveURL(/\/calendar$/);
        expect(pageErrors, "uncaught page errors during navigation").toEqual([]);
      } finally {
        await page.unroute("**/api/v1/auth/me");
        await page.setViewportSize({ width: 1280, height: 720 });
      }
    });
  }
}
