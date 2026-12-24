import { test, expect, type Locator } from "@playwright/test";
import { loginWithRetry, pinUiLocale } from "../e2e/auth-helper";
import { rateLimitAware } from "../e2e/api-retry";

// Real API and browser, no intercepted writes. Each run creates a dedicated project
// in the explicitly selected scratch workspace; existing project statuses are untouched.
test("default transfers, reloads and drives ordinary Create Task", async ({ page, context }, testInfo) => {
  const errors: string[] = [];
  page.on("pageerror", e => errors.push(e.message));
  page.on("console", m => { if (m.type() === "error" && !m.text().includes("400 (Bad Request)")) errors.push(m.text()); });
  page.on("response", r => { if (r.status() >= 500) errors.push(`${r.status()} ${r.url()}`); });
  const api = rateLimitAware(context.request);
  const { accessToken } = await loginWithRetry(context.request, process.env.E2E_USER_EMAIL!, process.env.E2E_USER_PASSWORD!);
  const headers = { Authorization: `Bearer ${accessToken}` };
  const workspaces = await (await api.get("/api/v1/workspaces", { headers })).json();
  const ws = workspaces.find((w: { slug: string }) => w.slug === process.env.STATUS_DEFAULT_WORKSPACE_SLUG);
  expect(ws, "explicit scratch workspace exists").toBeTruthy();
  const made = await api.post(`/api/v1/workspaces/${ws.id}/projects`, {
    headers, data: { name: `Default status regression ${Date.now()}` },
  });
  expect(made.status()).toBe(201);
  const project = await made.json();
  const base = `/api/v1/projects/${project.id}`;
  const list = async () => (await (await api.get(`${base}/statuses`, { headers })).json()) as Array<{ id: string; name: string; category: string; is_default: boolean; auto_transition: unknown }>;
  const statuses = await list();
  const todo = statuses.find(s => s.is_default)!;
  const inbox = statuses.find(s => s.category === "triage")!;
  const transitions = inbox.auto_transition;
  const rules = await (await api.get(`${base}/auto-transition-rules`, { headers })).json();
  const existing = await api.post(`${base}/tasks`, { headers, data: { title: "Existing task must keep Todo" } });
  expect(existing.status()).toBe(201);
  const oldTask = await existing.json();
  await pinUiLocale(context, "en");
  // Keep screenshots independent of this shared test account's saved colour mode.
  await context.route("**/api/v1/me/ui-state/appearance", async route => {
    if (route.request().method() !== "GET") return route.fallback();
    const response = await route.fetch();
    if (response.status() !== 200) return route.fulfill({ response });
    const body = await response.json();
    return route.fulfill({ response, json: { ...body, state: { ...body.state, mode: "system" } } });
  });
  const path = `/w/${ws.slug}/p/${project.slug}`;
  const row = (name: string) => page.locator("div.rounded-lg.border").filter({ has: page.locator("span.flex-1").and(page.getByText(name, { exact: true })) }).filter({ has: page.getByTitle("Edit status", { exact: true }) });
  const badge = () => page.getByText("Default", { exact: true });
  const assertDefault = async (id: string, name: string) => {
    expect((await list()).filter(s => s.is_default).map(s => s.id)).toEqual([id]);
    await expect(badge()).toHaveCount(1);
    await expect(row(name).getByText("Default", { exact: true })).toBeVisible();
  };
  const transfer = async (target: Locator) => {
    await target.getByTitle("Edit status", { exact: true }).click();
    await page.getByRole("checkbox", { name: "Default status", exact: true }).check();
    await page.getByRole("button", { name: "Save Changes", exact: true }).click();
    await expect(page.getByRole("dialog")).toHaveCount(0);
  };
  await page.goto(`${path}/settings?tab=statuses`);
  await assertDefault(todo.id, todo.name);
  await transfer(row(inbox.name));
  await assertDefault(inbox.id, inbox.name);
  await page.reload();
  await assertDefault(inbox.id, inbox.name);
  await row(inbox.name).getByTitle("Edit status", { exact: true }).click();
  await page.getByRole("checkbox", { name: "Default status", exact: true }).uncheck();
  await page.getByRole("button", { name: "Save Changes", exact: true }).click();
  await expect(page.getByRole("alert")).toContainText("To change the default, open another status");
  await expect(page.getByRole("dialog")).toBeVisible();
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await assertDefault(inbox.id, inbox.name);

  await page.goto(`${path}/new`);
  await page.getByPlaceholder("Task title *", { exact: true }).fill("Created with project default");
  const saved = page.waitForResponse(r => r.url().endsWith(`${base}/tasks`) && r.request().method() === "POST");
  await page.getByRole("button", { name: "Create Task", exact: true }).click();
  const response = await saved;
  expect(response.status()).toBe(201);
  const task = await response.json();
  expect(task.status_id).toBe(inbox.id);
  expect(await (await api.get(`/api/v1/tasks/${task.id}`, { headers })).json()).toMatchObject({ status_id: inbox.id });

  await page.goto(`${path}/settings?tab=statuses`);
  await transfer(row(todo.name));
  await assertDefault(todo.id, todo.name);
  await page.reload();
  await assertDefault(todo.id, todo.name);
  expect(await (await api.get(`/api/v1/tasks/${oldTask.id}`, { headers })).json()).toMatchObject({ status_id: todo.id });
  expect(await (await api.get(`/api/v1/tasks/${task.id}`, { headers })).json()).toMatchObject({ status_id: inbox.id });
  expect((await list()).find(s => s.id === inbox.id)?.auto_transition).toEqual(transitions);
  expect(await (await api.get(`${base}/auto-transition-rules`, { headers })).json()).toEqual(rules);

  await page.getByRole("button", { name: "Add Status", exact: true }).click();
  await page.getByLabel(/^Name/).fill("Intake");
  await page.getByLabel("Category", { exact: true }).selectOption("triage");
  await page.getByRole("checkbox", { name: "Default status", exact: true }).check();
  await page.getByRole("button", { name: "Create Status", exact: true }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  const intake = (await list()).find(s => s.name === "Intake")!;
  await assertDefault(intake.id, intake.name);
  for (const width of [1440, 393]) {
    await page.setViewportSize({ width, height: 900 });
    await page.reload();
    await assertDefault(intake.id, intake.name);
    for (const scheme of ["light", "dark"] as const) {
      await page.emulateMedia({ colorScheme: scheme });
      await expect(page.locator("html")).toHaveClass(scheme === "dark" ? /\bdark\b/ : /^(?!.*\bdark\b).*$/);
      await testInfo.attach(`default-status-${width}-${scheme}`, { body: await page.screenshot({ animations: "disabled" }), contentType: "image/png" });
    }
  }
  expect(errors).toEqual([]);
  console.log(`PASS project=${project.id}: transfer, reload, validation, ordinary Create Task, reverse, existing tasks and Triage transitions`);
});
