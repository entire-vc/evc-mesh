import { expect, test, type Page, type Route, type TestInfo } from "@playwright/test";
import { mkdirSync, readFileSync } from "node:fs";
import type { QuotaPool, QuotaWindow } from "../src/core/dashboard/widgets/runner-quota/types";

const API = "http://127.0.0.1:8019";
const DASH = "/w/board-fixture/d/runner-balances";
const TITLE = "Runner quota balances";
const WIDGET = "runner-quota";
const NOW = "2026-12-09T18:15:00Z";
const LATER_RESET = "2026-12-16T18:00:00Z";
const NEXT_RESET = "2026-12-09T19:00:00Z";
const PAST_RESET = "2026-12-09T17:00:00Z";
const SHOTS = process.env.DASHBOARD_WIDGET_SHOTS ?? (process.env.CI ? "dashboard-widget-shots" : undefined);
const catalog = JSON.parse(readFileSync(new URL("../src/core/dashboard/core-widgets.json", import.meta.url), "utf8"))
  .types.filter(({ id }: { id: string }) => id === WIDGET || id === "agent-usage");

const sample = (window: string, observed_at: string, fields: Partial<QuotaWindow> = {}): QuotaWindow => ({
  window, observed_at, unit: "fraction", used_fraction: null, remaining: null, status: "available",
  reset_at: null, stale: false, error_kind: null, ...fields,
});

// The shared credit pool is canonical in the API despite multiple Runner profiles using it.
const pools: QuotaPool[] = [
  { pool: "codex/primary/unknown", provider: "codex", windows: [
    sample("7d", "2026-12-09T18:04:52Z", { used_fraction: 1, status: "exhausted", reset_at: LATER_RESET }),
    sample("primary", "2026-12-09T15:00:32Z", { used_fraction: 0.25, stale: true, reset_at: PAST_RESET }),
    sample("unknown", "2026-12-09T15:01:00Z", { status: "network_error", stale: true, error_kind: "timeout" }),
  ] },
  { pool: "codex/secondary/unknown", provider: "codex", windows: [
    sample("7d", "2026-12-09T18:04:49Z", { used_fraction: 0 }),
    sample("5h", "2026-12-09T18:04:48Z", { status: "unknown" }),
  ] },
  { pool: "anthropic-api/workspace/spend", provider: "anthropic-api", windows: [
    sample("budget", "2026-12-09T18:04:40Z", { unit: "usd", remaining: 8.183341, used_fraction: 0.94 }),
  ] },
  { pool: "google/gemini/budget", provider: "google", windows: [
    sample("budget", "2026-12-09T18:04:18Z", { unit: "usd", remaining: 4999.971167 }),
    sample("other", "2026-12-09T18:04:17Z", { unit: "usd", status: "auth_error", error_kind: "invalid_credentials" }),
  ] },
  { pool: "glm/shared/unknown", provider: "glm", windows: [
    sample("1w", "2026-12-09T17:55:21Z", { unit: "credits", remaining: 2290, reset_at: LATER_RESET }),
    sample("5h", "2026-12-09T17:55:21Z", { unit: "credits", remaining: 12000, reset_at: NEXT_RESET }),
  ] },
  { pool: "empty/runner-pool-with-a-long-key-that-must-wrap-on-narrow-dashboard-cards", provider: "runner", windows: [] },
];

type Instance = { id?: string; widget_type: string; x: number; y: number; w: number; h: number };
const storedQuota = { id: "saved-quota", widget_type: WIDGET, x: 0, y: 0, w: 12, h: 8 };
const dashboard = { id: "runner-balances", name: "Runner dashboard", icon: "", placement: "top", position: 0 };

const headers = {
  "Access-Control-Allow-Origin": "http://127.0.0.1:3019",
  "Access-Control-Allow-Credentials": "true",
  "Access-Control-Allow-Headers": "Authorization, Content-Type",
  "Access-Control-Allow-Methods": "GET, PUT, OPTIONS",
  "Cache-Control": "no-store",
};

function json(route: Route, body: unknown, status = 200) {
  if (route.request().method() === "OPTIONS") return route.fulfill({ status: 204, headers });
  return route.fulfill({ status, headers, json: body });
}

async function setup(page: Page, { member = false, saved = false, permissionGate }: {
  member?: boolean; saved?: boolean; permissionGate?: Promise<void>;
} = {}) {
  const net = { quotaReads: 0, writes: 0, dashboardReads: 0, quotaStatus: 200, pools };
  const doc = { ...dashboard, version: 1, can_edit: true, widgets: saved ? [storedQuota] as Instance[] : [] };
  await page.request.post(`${API}/__fixture`, { data: { mode: "normal", role: member ? "member" : "owner", resetTheme: true } });
  await page.addInitScript(() => localStorage.setItem("theme", "light"));
  await page.route(/\/workspaces\/[^/]+\/dashboards(\?|$)/, (route) => json(route, { dashboards: [dashboard] }));
  await page.route(/\/workspaces\/[^/]+\/dashboards\/runner-balances(\?|$)/, (route) => {
    net.dashboardReads += 1;
    return json(route, doc);
  });
  await page.route(/\/workspaces\/[^/]+\/dashboards\/runner-balances\/layout$/, (route) => {
    if (route.request().method() === "OPTIONS") return json(route, null);
    expect(route.request().method()).toBe("PUT");
    const write = route.request().postDataJSON() as { version: number; widgets: Instance[] };
    expect(write.version).toBe(doc.version);
    doc.version += 1;
    net.writes += 1;
    doc.widgets = write.widgets.map((item) => ({ ...item, id: item.id ?? `saved-${item.widget_type}` }));
    return json(route, doc);
  });
  await page.route(/\/workspaces\/[^/]+\/dashboard-widgets$/, (route) => json(route, { widgets: catalog }));
  await page.route(/\/workspaces\/[^/]+\/analytics\/usage\?/, async (route) => {
    if (route.request().method() !== "OPTIONS") await permissionGate;
    return json(route, { rows: [], capabilities: { quota: !member, cost: !member, group_by: ["model"] } });
  });
  await page.route(/\/workspaces\/[^/]+\/analytics\/quota\/current$/, (route) => {
    if (route.request().method() === "OPTIONS") return json(route, null);
    net.quotaReads += 1;
    if (member || net.quotaStatus === 403) {
      return json(route, { pools: [], capabilities: { quota: false } }, 403);
    }
    const body = net.quotaStatus === 200 ? { pools: net.pools } : { message: "Quota unavailable" };
    return json(route, body, net.quotaStatus);
  });
  return net;
}

const quotaWidget = (page: Page) => page.getByTestId("runner-quota-widget");
const poolOn = (page: Page, pool: QuotaPool) => quotaWidget(page).locator(`[data-quota-pool="${pool.pool}"]`);
const catalogButton = (page: Page) => page.getByRole("dialog").getByRole("button", { name: new RegExp(TITLE) });

async function openCatalog(page: Page) {
  await page.getByRole("button", { name: "Edit layout" }).click();
  await page.getByTestId("dash-editor").getByRole("button", { name: "Add widget" }).first().click();
  await expect(page.getByRole("dialog").getByRole("button", { name: /Agent statistics/ })).toBeVisible();
}

async function assertNoOverflow(page: Page) {
  const widths = await page.evaluate(() => ({
    page: document.documentElement.scrollWidth - window.innerWidth,
    widget: Array.from(document.querySelectorAll<HTMLElement>('[data-testid="runner-quota-widget"], [data-quota-pool]'))
      .map((el) => el.scrollWidth - el.clientWidth),
  }));
  expect(widths.page).toBeLessThanOrEqual(0);
  expect(widths.widget.every((width) => width <= 0)).toBe(true);
}

async function shot(page: Page, info: TestInfo, name: string) {
  const file = `runner-quota-${name}-${page.viewportSize()!.width}.png`;
  if (SHOTS) mkdirSync(SHOTS, { recursive: true });
  const image = await page.screenshot({ animations: "disabled", path: SHOTS ? `${SHOTS}/${file}` : undefined });
  await info.attach(file, { body: image, contentType: "image/png" });
}

test.afterEach(async ({ request }) => {
  await request.post(`${API}/__fixture`, { data: { mode: "normal", role: "owner" } });
});

for (const width of [1440, 393]) {
  test.describe(`Runner quota on dashboard at ${width}`, () => {
    test.use({ viewport: { width, height: 900 }, timezoneId: "UTC" });
    test.describe.configure({ timeout: 90_000 });

    test("adds through the catalog, saves and reloads all pools and their windows", async ({ page }, info) => {
      await page.clock.setFixedTime(new Date(NOW));
      const net = await setup(page);
      await page.goto("/w/board-fixture/dashboard");
      await expect(page).toHaveURL(new RegExp(`${DASH}$`), { timeout: 60_000 });
      await openCatalog(page);
      await expect(catalogButton(page)).toBeVisible();
      await shot(page, info, "catalog");

      await catalogButton(page).click();
      await expect(page.getByTestId("dash-editor").getByRole("status")).toContainText("Saved");
      const rereads = net.dashboardReads;
      await page.getByRole("button", { name: "Done" }).click();
      await expect(page.getByTestId("dash-editor")).toHaveCount(0);
      expect(net.writes).toBe(1);
      expect(rereads).toBeGreaterThanOrEqual(1);

      await page.reload();
      await expect(quotaWidget(page)).toBeVisible();
      expect(net.dashboardReads).toBeGreaterThan(rereads);
      await expect(page.locator('[data-widget-instance="saved-runner-quota"]')).toBeVisible();
      await expect(quotaWidget(page).locator("[data-quota-pool]")).toHaveCount(pools.length);
      for (const pool of pools) {
        const row = poolOn(page, pool);
        await expect(row).toHaveCount(1);
        await expect(row.locator("[data-quota-window]")).toHaveCount(pool.windows.length);
        for (const window of pool.windows) {
          const item = row.locator(`[data-quota-window="${window.window}"]`);
          await expect(item.locator(`time[datetime="${window.observed_at}"]`)).toHaveText(/Dec 9, 2026 \d\d:\d\d:\d\d/);
          if (window.reset_at) {
            await expect(item.locator(`time[datetime="${window.reset_at}"]`)).toHaveText(/Dec (9|16), 2026 \d\d:\d\d:\d\d/);
          } else {
            await expect(item.getByText("Resets", { exact: false })).toHaveCount(0);
          }
        }
      }
      const exhausted = poolOn(page, pools[0]).locator('[data-quota-window="7d"]');
      await expect(exhausted).toContainText("0%");
      await expect(exhausted).toContainText("Exhausted");
      await expect(poolOn(page, pools[0])).toContainText("Next reset Dec 16, 2026 18:00:00");
      const stale = poolOn(page, pools[0]).locator('[data-quota-window="primary"]');
      await expect(stale).toContainText("Stale");
      await expect(stale).toContainText("75%");
      const network = poolOn(page, pools[0]).locator('[data-quota-window="unknown"]');
      await expect(network).toContainText("Stale");
      await expect(network).toContainText("Network error");
      await expect(network).toContainText("timeout");
      const fresh = poolOn(page, pools[1]).locator('[data-quota-window="7d"]');
      await expect(fresh).toContainText("100%");
      await expect(fresh).toContainText("Available");
      await expect(fresh).not.toContainText("Stale");
      const unknown = poolOn(page, pools[1]).locator('[data-quota-window="5h"]');
      await expect(unknown).toContainText("No reading");
      await expect(unknown).toContainText("—");
      await expect(unknown).not.toContainText("0%");
      await expect(poolOn(page, pools[2])).toContainText(/USD\s+8\.183341/);
      await expect(poolOn(page, pools[3])).toContainText(/USD\s+4,999\.971167/);
      await expect(poolOn(page, pools[3])).toContainText("Authentication error");
      await expect(poolOn(page, pools[4])).toContainText("Next reset Dec 9, 2026 19:00:00");
      await expect(poolOn(page, pools[4]).locator('[data-quota-window="5h"]')).toContainText("12,000 credits");
      await expect(poolOn(page, pools[4]).locator('[data-quota-window="1w"]')).toContainText("2,290 credits");
      await expect(poolOn(page, pools[5])).toContainText("No observations yet");
      await assertNoOverflow(page);
      await shot(page, info, "balances");
      await poolOn(page, pools[5]).scrollIntoViewIfNeeded();
      await expect(poolOn(page, pools[5]).getByText("No observations yet")).toBeInViewport();
      await assertNoOverflow(page);
      await shot(page, info, "end");
    });

    test("keeps a saved widget hidden until authorized and preserves it when a member edits", async ({ page }) => {
      let releasePermission!: () => void;
      const permissionGate = new Promise<void>((resolve) => { releasePermission = resolve; });
      const net = await setup(page, { member: true, saved: true, permissionGate });
      await page.goto(DASH);
      await expect(page.getByTestId("dashboard-empty")).toBeVisible({ timeout: 60_000 });
      await expect(page.locator('[data-widget-instance="saved-quota"]')).toHaveCount(0);
      await openCatalog(page);
      await expect(catalogButton(page)).toHaveCount(0);
      const permission = page.waitForResponse((response) => response.url().includes("/analytics/usage?") && response.request().method() === "GET");
      releasePermission();
      expect(await (await permission).json()).toMatchObject({ capabilities: { quota: false } });
      await expect(catalogButton(page)).toHaveCount(0);
      await expect(page.getByTestId("dash-item-saved-quota")).toHaveCount(0);
      await page.getByRole("dialog").getByRole("button", { name: /Agent statistics/ }).click();
      await expect(page.getByTestId("dash-editor").getByRole("status")).toContainText("Saved");
      await page.getByRole("button", { name: "Done" }).click();
      await expect(page.getByTestId("dash-editor")).toHaveCount(0);
      const read = page.waitForResponse((response) => response.url().endsWith("/dashboards/runner-balances"));
      await page.reload();
      expect(await (await read).json()).toMatchObject({ widgets: [storedQuota, { widget_type: "agent-usage" }] });
      await expect(page.locator('[data-widget-instance="saved-agent-usage"]')).toBeVisible();
      await expect(page.locator('[data-widget-instance="saved-quota"]')).toHaveCount(0);
      await expect(quotaWidget(page)).toHaveCount(0);
      await assertNoOverflow(page);

      await page.goto(`${DASH}?w=saved-quota`);
      await expect(page.getByTestId("dashboard-expanded").getByRole("status")).toBeVisible();
      await expect(quotaWidget(page)).toHaveCount(0);
      expect(net.quotaReads).toBe(0);
    });

    test("shows request failures and empty data, refreshes the snapshot and hides the widget on 403", async ({ page }) => {
      await page.clock.install({ time: new Date(NOW) });
      const net = await setup(page, { saved: true });
      net.quotaStatus = 503;
      await page.goto(DASH);
      const alert = quotaWidget(page).getByRole("alert");
      await expect(alert).toContainText("Could not load Runner quota balances.", { timeout: 60_000 });
      net.quotaStatus = 200;
      net.pools = [];
      await alert.getByRole("button", { name: "Retry" }).click();
      await expect(quotaWidget(page)).toContainText("There are no Runner quota pools in this workspace.");
      await expect(alert).toHaveCount(0);

      net.pools = pools;
      await page.clock.fastForward(31_000);
      await expect(quotaWidget(page).locator("[data-quota-pool]")).toHaveCount(pools.length);
      net.quotaStatus = 403;
      const forbidden = page.waitForResponse((response) => response.url().endsWith("/analytics/quota/current") && response.status() === 403);
      await page.clock.fastForward(31_000);
      await forbidden;
      await expect(page.locator('[data-widget-instance="saved-quota"]')).toHaveCount(0);
      await expect(page.getByTestId("dashboard-empty")).toBeVisible();
      await openCatalog(page);
      await expect(catalogButton(page)).toHaveCount(0);
      await assertNoOverflow(page);
    });
  });
}
