import { defineConfig } from "@playwright/test";

const baseURL = process.env.STATUS_DEFAULT_BASE_URL;
if (!baseURL || !process.env.STATUS_DEFAULT_WORKSPACE_SLUG) {
  throw new Error("Set STATUS_DEFAULT_BASE_URL and STATUS_DEFAULT_WORKSPACE_SLUG to the dedicated test workspace");
}
if (!process.env.E2E_USER_EMAIL || !process.env.E2E_USER_PASSWORD) {
  throw new Error("A native test-user login is required");
}
export default defineConfig({
  testDir: "./e2e-local", testMatch: "default-status.spec.ts", workers: 1, retries: 0,
  timeout: 120_000, reporter: "list",
  use: { baseURL, trace: "off", screenshot: "off" },
});
