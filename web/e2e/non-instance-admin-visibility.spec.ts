import { test, expect, type Page } from "@playwright/test";
import { loginWithRetry, pinUiLocale } from "./auth-helper";

const SANDBOX_WS_SLUG = "e2e-ci-sandbox";

const MOCK_EXTENSIONS = [
  {
    id: "gitlab",
    name: "GitLab",
    version: "1.0.0",
    kind: "integration",
    runtime: "builtin",
    publisher: "Entire VC",
    description: "GitLab integration",
    category: "development",
    source: "builtin",
    trust_level: "builtin",
    blocked: false,
    blocked_reason: "",
    allowed: true,
    levels: { instance: true, workspace: true, project: true },
    manifest: { levels: { instance: true, workspace: true, project: true } },
  },
  {
    id: "disallowed-ext",
    name: "Disallowed Ext",
    version: "1.0.0",
    kind: "integration",
    runtime: "builtin",
    publisher: "Community",
    description: "Not allowed on instance",
    category: "development",
    source: "builtin",
    trust_level: "community",
    blocked: false,
    blocked_reason: "",
    allowed: false,
    levels: { instance: true, workspace: true, project: false },
    manifest: { levels: { instance: true, workspace: true, project: false } },
  },
  {
    id: "instance-only-ext",
    name: "Instance Only Ext",
    version: "1.0.0",
    kind: "plugin",
    runtime: "builtin",
    publisher: "Entire VC",
    description: "Instance-level only",
    category: "security",
    source: "builtin",
    trust_level: "builtin",
    blocked: false,
    blocked_reason: "",
    allowed: true,
    levels: { instance: true, workspace: false, project: false },
    manifest: { levels: { instance: true, workspace: false, project: false } },
  },
  {
    id: "agent-runner",
    name: "Agent Runner",
    version: "1.0.0",
    kind: "plugin",
    runtime: "external",
    publisher: "Entire VC",
    description: "Runner program",
    category: "agents",
    source: "catalog",
    trust_level: "official",
    blocked: false,
    blocked_reason: "",
    allowed: false,
    levels: { instance: true, workspace: true, project: false },
    manifest: { levels: { instance: true, workspace: true, project: false } },
  },
  {
    id: "mesh-default",
    name: "Mesh",
    version: "1.0.0",
    kind: "theme",
    runtime: "builtin",
    publisher: "Entire VC",
    description: "Default Mesh theme",
    category: "appearance",
    source: "builtin",
    trust_level: "builtin",
    blocked: false,
    blocked_reason: "",
    allowed: true,
    levels: { instance: true, workspace: true, project: false },
    manifest: { levels: { instance: true, workspace: true, project: false } },
  },
];

const MOCK_CATALOG_EXTRAS = [
  {
    id: "uninstalled-spark-ext",
    name: "Uninstalled Spark Ext",
    version: "1.0.0",
    kind: "plugin",
    runtime: "external",
    publisher: "Spark",
    description: "Not installed on instance",
    category: "development",
    source: "catalog",
    trust_level: "verified",
    blocked: false,
    blocked_reason: "",
    allowed: true,
    levels: { instance: true, workspace: true, project: false },
    manifest: { levels: { instance: true, workspace: true, project: false } },
  },
];

async function installVisibilityMocks(page: Page, isInstanceAdmin: boolean) {
  const overviewCalls: string[] = [];

  await page.route("**/api/v1/auth/me", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    const res = await route.fetch();
    const body = await res.json();
    await route.fulfill({
      status: res.status(),
      contentType: "application/json",
      body: JSON.stringify({ ...body, is_instance_admin: isInstanceAdmin }),
    });
  });

  await page.route("**/api/v1/auth/config", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        registration_enabled: false,
        password_auth_enabled: true,
        allow_workspace_create: false,
        allow_workspace_delete: false,
        sso_providers: [],
      }),
    });
  });

  await page.route("**/api/v1/extensions/instance/overview", async (route) => {
    overviewCalls.push(route.request().url());
    if (!isInstanceAdmin) {
      await route.fulfill({ status: 403, contentType: "application/json", body: JSON.stringify({ error: "forbidden" }) });
      return;
    }
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ auto_update: false, items: [] }) });
  });

  await page.route("**/api/v1/extensions", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ extensions: MOCK_EXTENSIONS }) });
  });

  await page.route("**/api/v1/extensions/catalog", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ extensions: MOCK_CATALOG_EXTRAS }) });
  });

  await page.route("**/api/v1/workspaces/*/members/me", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ role: "owner" }),
    });
  });

  await page.route("**/api/v1/workspaces/*/extensions", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        extensions: [
          { id: "gitlab", name: "GitLab", version: "1.0.0", kind: "integration", category: "development", manifest: { levels: { workspace: true } }, status: { enabled: true, source: "workspace" } },
          { id: "runner", name: "Runner", version: "1.0.0", kind: "plugin", category: "agents", hidden: true, status: { enabled: false, source: "none", not_allowed: true } },
        ],
      }),
    });
  });

  return overviewCalls;
}

test.describe.serial("Non-InstanceAdmin visibility matrix", () => {
  test("is_instance_admin=false: zero 403 on instance/overview, hides Updates/Themes/Delete WS/Runner/unconnectable extensions", async ({ browser }) => {
    test.setTimeout(120_000);
    const context = await browser.newContext({ serviceWorkers: "block" });
    await pinUiLocale(context, "en");
    await loginWithRetry(context.request, process.env.E2E_USER_EMAIL!, process.env.E2E_USER_PASSWORD!);
    const page = await context.newPage();
    await page.setViewportSize({ width: 1440, height: 900 });

    const overviewCalls = await installVisibilityMocks(page, false);

    // Direct ?tab=updates redirects to catalog; Updates tab hidden; only connectable extensions shown; Themes filter hidden.
    await page.goto(`/w/${SANDBOX_WS_SLUG}/extensions?tab=updates`, { waitUntil: "domcontentloaded" });
    await expect(page.getByRole("tab", { name: "Catalog" })).toBeVisible({ timeout: 30_000 });
    await expect(page).not.toHaveURL(/tab=updates/);
    await expect(page.getByRole("tab", { name: "Updates" })).toBeHidden();
    await expect(page.getByRole("link", { name: /GitLab/ })).toBeVisible();
    await expect(page.getByRole("link", { name: /Disallowed Ext/ })).toBeHidden();
    await expect(page.getByRole("link", { name: /Instance Only Ext/ })).toBeHidden();
    await expect(page.getByRole("link", { name: /Uninstalled Spark Ext/ })).toBeHidden();
    await expect(page.getByRole("checkbox", { name: "Themes" })).toBeHidden();
    await expect(page.getByTestId("app-sidebar").getByRole("link", { name: "Runner" })).toBeHidden();

    // Workspace Settings: Theme tab hidden (<= 1 theme), icon upload in General, Danger Zone hidden (allow_workspace_delete=false).
    await page.goto(`/w/${SANDBOX_WS_SLUG}/settings`, { waitUntil: "domcontentloaded" });
    await expect(page.getByTestId("workspace-icon-card")).toBeVisible({ timeout: 30_000 });
    await expect(page.getByRole("button", { name: "Theme" })).toBeHidden();
    await expect(page.getByText("Danger Zone")).toBeHidden();

    expect(overviewCalls).toEqual([]);
    await context.close();
  });

  test("is_instance_admin=true: no regressions (Updates, Themes, Delete WS, Runner, full catalog visible)", async ({ browser }) => {
    test.setTimeout(120_000);
    const context = await browser.newContext({ serviceWorkers: "block" });
    await pinUiLocale(context, "en");
    await loginWithRetry(context.request, process.env.E2E_USER_EMAIL!, process.env.E2E_USER_PASSWORD!);
    const page = await context.newPage();
    await page.setViewportSize({ width: 1440, height: 900 });

    await installVisibilityMocks(page, true);

    await page.goto(`/w/${SANDBOX_WS_SLUG}/extensions`, { waitUntil: "domcontentloaded" });
    await expect(page.getByRole("tab", { name: "Updates" })).toBeVisible({ timeout: 30_000 });
    await expect(page.getByRole("link", { name: /Uninstalled Spark Ext/ })).toBeVisible();
    await expect(page.getByRole("checkbox", { name: "Themes" })).toBeVisible();
    await expect(page.getByTestId("app-sidebar").getByRole("link", { name: "Runner" })).toBeVisible();

    await page.goto(`/w/${SANDBOX_WS_SLUG}/settings`, { waitUntil: "domcontentloaded" });
    await expect(page.getByRole("button", { name: "Theme" })).toBeVisible({ timeout: 30_000 });
    await expect(page.getByText("Danger Zone")).toBeVisible();

    await context.close();
  });
});
