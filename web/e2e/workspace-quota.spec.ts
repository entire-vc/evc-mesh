import { test, expect, type Page } from "@playwright/test";
import { loginWithRetry, pinUiLocale } from "./auth-helper";

const SANDBOX_WS_SLUG = "e2e-ci-sandbox";

test.describe.serial("Workspace quota indicator and 402 modal", () => {
  let page: Page;

  test.beforeAll(async ({ browser }) => {
    test.setTimeout(120_000);
    const context = await browser.newContext({ serviceWorkers: "block" });
    await pinUiLocale(context, "en");
    await loginWithRetry(context.request, process.env.E2E_USER_EMAIL!, process.env.E2E_USER_PASSWORD!);
    page = await context.newPage();

    await page.route("**/config.json", async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          quota: {
            pilotUrl: "https://example.com/pilot",
            waitlistUrl: "https://example.com/team-waitlist",
          },
        }),
      });
    });

    await page.route("**/api/v1/workspaces/*/limits", async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          workspace_id: "00000000-0000-0000-0000-000000000001",
          plan_id: "demo",
          usage: {
            users: 1,
            pending_invites: 0,
            agents: 8,
            active_projects: 1,
            total_projects: 1,
            storage_bytes: 1024,
            tasks: 12,
            docs: 1,
            memories: 2,
          },
          limits: {
            max_users: 3,
            max_agents: 10,
            max_projects: 100,
            max_total_projects: 200,
            max_storage_bytes: 1073741824,
            max_tasks: 5000,
            max_docs: 500,
            max_memories: 2000,
          },
          read_only_mode: false,
          read_only_reason: null,
          expires_at: null,
          last_activity_at: null,
          upgrade_url: "https://example.com/upgrade",
        }),
      });
    });
  });

  test.afterAll(async () => {
    await page?.context().close();
  });

  test("desktop 1440: shows >=80% sidebar indicator and opens 402 quota_exceeded modal with 2 CTAs", async () => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto(`/w/${SANDBOX_WS_SLUG}/dashboard`, { waitUntil: "domcontentloaded" });

    const indicator = page.getByTestId("sidebar-quota-indicator");
    await expect(indicator).toBeVisible({ timeout: 30_000 });
    await expect(indicator).toContainText("8/10 agents · Demo mode");
    await expect(page.getByTestId("sidebar-quota-upgrade-link")).toHaveAttribute(
      "href",
      "https://example.com/upgrade",
    );

    // Intercept project creation with 402 quota_exceeded.
    await page.route("**/api/v1/workspaces/*/projects", async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      await route.fulfill({
        status: 402,
        contentType: "application/json",
        body: JSON.stringify({
          code: 402,
          error_code: "quota_exceeded",
          message: "quota exceeded for projects (100/100)",
          context: {
            resource: "projects",
            current: 100,
            limit: 100,
            plan_id: "demo",
            upgrade_url: "https://example.com/upgrade",
          },
        }),
      });
    });

    await page.getByRole("button", { name: "New project" }).click();
    const createDlg = page.locator('[role="dialog"]').first();
    await expect(createDlg).toBeVisible();
    await createDlg.locator("input").first().fill("Quota Test Project");
    await createDlg.locator('button[type="submit"]').click();

    const dialog = page.getByTestId("quota-exceeded-dialog");
    await expect(dialog).toBeVisible({ timeout: 15_000 });
    await expect(dialog).toContainText("100/100");
    await expect(page.getByTestId("quota-cta-pilot")).toHaveAttribute("href", "https://example.com/pilot");
    await expect(page.getByTestId("quota-cta-waitlist")).toHaveAttribute("href", "https://example.com/team-waitlist");

    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
  });
});
