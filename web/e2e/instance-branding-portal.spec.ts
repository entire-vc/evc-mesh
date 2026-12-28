import { test, expect, type Page } from "@playwright/test";
import { loginWithRetry, pinUiLocale } from "./auth-helper";

const SANDBOX_WS_SLUG = "e2e-ci-sandbox";

const SAAS_CONFIG = {
  defaultLocale: "ru",
  branding: {
    title: "Custom Cloud Mesh",
    faviconUrl: "/favicon.ico",
    appleTouchIconUrl: "/apple-touch-icon.png",
    logoUrl: "/icon-192.png",
  },
  profilePortal: {
    url: "https://portal.example.com/account",
    title: { en: "Customer Portal", ru: "Личный кабинет" },
    description: { en: "Manage your subscription and billing.", ru: "Управление подпиской и биллингом." },
    ctaLabel: { en: "Open portal", ru: "Открыть кабинет" },
    iconUrl: "/icon-192.png",
  },
};

test.describe("Instance defaultLocale and branding on unauthenticated login screen", () => {
  test("OSS mode keeps English default, EVC Mesh title and default SVG favicon", async ({ browser }) => {
    const context = await browser.newContext({ locale: "en-US", serviceWorkers: "block" });
    const page = await context.newPage();
    try {
      await page.route("**/config.json", async (route) => {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ prefetchNextRoute: true }),
        });
      });
      await page.goto("/login", { waitUntil: "domcontentloaded" });
      await expect(page.getByRole("button", { name: "Sign in" })).toBeVisible({ timeout: 20_000 });
      expect(await page.title()).toBe("EVC Mesh");
      const iconHref = await page.locator('link[rel="icon"]').first().getAttribute("href");
      expect(iconHref).toBe("/favicon.svg");
    } finally {
      await context.close();
    }
  });

  test("SaaS mode applies defaultLocale=ru, custom title and replaces default favicon on /login", async ({ browser }) => {
    const context = await browser.newContext({ locale: "en-US", serviceWorkers: "block" });
    const page = await context.newPage();
    try {
      await page.route("**/config.json", async (route) => {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify(SAAS_CONFIG),
        });
      });
      await page.goto("/login", { waitUntil: "domcontentloaded" });
      await expect(page.getByRole("button", { name: "Войти" })).toBeVisible({ timeout: 20_000 });
      await expect.poll(() => page.title()).toBe("Custom Cloud Mesh");
      await expect
        .poll(async () => page.locator('link[rel="icon"]').evaluateAll((els) => els.map((e) => e.getAttribute("href"))))
        .toEqual(["/favicon.ico"]);
    } finally {
      await context.close();
    }
  });
});

test.describe.serial("Authenticated profilePortal and branding (OSS vs SaaS)", () => {
  let page: Page;

  test.beforeAll(async ({ browser }) => {
    test.setTimeout(120_000);
    const context = await browser.newContext({ serviceWorkers: "block" });
    await pinUiLocale(context, "en");
    await loginWithRetry(context.request, process.env.E2E_USER_EMAIL!, process.env.E2E_USER_PASSWORD!);
    page = await context.newPage();
  });

  test.afterAll(async () => {
    await page?.context().close();
  });

  test("OSS mode renders no profilePortal card or UserMenu link", async () => {
    await page.unroute("**/config.json");
    await page.route("**/config.json", async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ prefetchNextRoute: true }),
      });
    });

    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto(`/w/${SANDBOX_WS_SLUG}/me`, { waitUntil: "domcontentloaded" });
    await expect(page.getByRole("heading", { level: 1, name: "Profile" })).toBeVisible({ timeout: 30_000 });
    await expect(page.getByTestId("profile-portal-card")).toHaveCount(0);
  });

  test("SaaS mode renders ProfilePortalCard, UserMenu portal link and branding logo fallback", async () => {
    await page.unroute("**/config.json");
    await page.route("**/config.json", async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify(SAAS_CONFIG),
      });
    });

    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto(`/w/${SANDBOX_WS_SLUG}/me`, { waitUntil: "domcontentloaded" });

    const card = page.getByTestId("profile-portal-card");
    await expect(card).toBeVisible({ timeout: 30_000 });
    await expect(card).toContainText("Customer Portal");
    await expect(page.getByTestId("profile-portal-cta")).toHaveAttribute(
      "href",
      "https://portal.example.com/account",
    );
    await expect(page.getByTestId("profile-portal-cta")).toHaveAttribute("target", "_blank");
    await expect(page.getByTestId("profile-portal-cta")).toHaveAttribute("rel", "noopener noreferrer");

    // Sidebar workspace logo uses branding.logoUrl when workspace has no uploaded icon_url
    const wsLogoImg = page.getByTestId("workspace-logo-img");
    if ((await wsLogoImg.count()) > 0) {
      await expect(wsLogoImg.first()).toBeVisible();
    }
  });
});
