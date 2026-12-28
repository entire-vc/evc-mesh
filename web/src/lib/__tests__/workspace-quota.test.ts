import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  formatQuotaBytes,
  loadQuotaRuntimeConfig,
  parseQuotaExceededContext,
  resetQuotaRuntimeConfigForTests,
  sanitizeExternalUrl,
  selectHighestQuotaWarning,
  type WorkspaceLimitsSnapshot,
} from "../workspace-quota";

function makeSnapshot(overrides?: Partial<WorkspaceLimitsSnapshot>): WorkspaceLimitsSnapshot {
  return {
    workspace_id: "ws-1",
    plan_id: "demo",
    usage: {
      users: 1,
      pending_invites: 0,
      agents: 2,
      active_projects: 1,
      total_projects: 1,
      storage_bytes: 1024,
      tasks: 10,
      docs: 2,
      memories: 5,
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
    upgrade_url: "https://example.com/mesh/#pilot",
    ...overrides,
  };
}

describe("selectHighestQuotaWarning", () => {
  it("returns null when all finite limits are below 80%", () => {
    const snap = makeSnapshot();
    snap.usage.agents = 7; // 70%
    expect(selectHighestQuotaWarning(snap)).toBeNull();
  });

  it("returns the resource at exact 80% threshold", () => {
    const snap = makeSnapshot();
    snap.usage.agents = 8; // 80%
    const res = selectHighestQuotaWarning(snap);
    expect(res).toEqual({
      resource: "agents",
      current: 8,
      limit: 10,
      ratio: 0.8,
      planId: "demo",
      upgradeUrl: "https://example.com/mesh/#pilot",
    });
  });

  it("picks the highest ratio across finite resources", () => {
    const snap = makeSnapshot();
    snap.usage.agents = 8; // 80%
    snap.usage.tasks = 4750; // 95%
    const res = selectHighestQuotaWarning(snap);
    expect(res?.resource).toBe("tasks");
    expect(res?.current).toBe(4750);
    expect(res?.limit).toBe(5000);
  });

  it("preserves deterministic resource order on exact ties", () => {
    const snap = makeSnapshot();
    snap.usage.agents = 8; // 80%
    snap.usage.tasks = 4000; // 80%
    const res = selectHighestQuotaWarning(snap);
    expect(res?.resource).toBe("agents");
  });

  it("includes pending_invites in users quota calculation", () => {
    const snap = makeSnapshot();
    snap.usage.users = 2;
    snap.usage.pending_invites = 1; // 3/3 = 100%
    const res = selectHighestQuotaWarning(snap);
    expect(res?.resource).toBe("users");
    expect(res?.current).toBe(3);
    expect(res?.limit).toBe(3);
  });

  it("ignores null and zero (unlimited) limits", () => {
    const snap = makeSnapshot({
      limits: {
        max_users: null,
        max_agents: 0,
        max_projects: null,
        max_total_projects: null,
        max_storage_bytes: null,
        max_tasks: null,
        max_docs: null,
        max_memories: null,
      },
    });
    snap.usage.agents = 999;
    expect(selectHighestQuotaWarning(snap)).toBeNull();
  });

  it("drops unsafe upgrade_url schemes", () => {
    const snap = makeSnapshot({ upgrade_url: "javascript:alert(1)" });
    snap.usage.agents = 9;
    expect(selectHighestQuotaWarning(snap)?.upgradeUrl).toBeNull();
  });
});

describe("parseQuotaExceededContext and helpers", () => {
  it("parses structured 402 quota_exceeded context", () => {
    expect(
      parseQuotaExceededContext({
        resource: "agents",
        current: 10,
        limit: 10,
        plan_id: "demo",
        upgrade_url: "https://example.com/upgrade",
      }),
    ).toEqual({
      resource: "agents",
      current: 10,
      limit: 10,
      planId: "demo",
      upgradeUrl: "https://example.com/upgrade",
    });
  });

  it("returns null for empty or non-object context", () => {
    expect(parseQuotaExceededContext(null)).toBeNull();
    expect(parseQuotaExceededContext({})).toBeNull();
  });

  it("sanitizes external URLs", () => {
    expect(sanitizeExternalUrl("https://example.com/pilot")).toBe("https://example.com/pilot");
    expect(sanitizeExternalUrl("http://localhost:8080/waitlist")).toBe("http://localhost:8080/waitlist");
    expect(sanitizeExternalUrl("javascript:void(0)")).toBeNull();
    expect(sanitizeExternalUrl("not-a-url")).toBeNull();
  });

  it("formats storage bytes with default and custom unit labels", () => {
    expect(formatQuotaBytes(1073741824)).toBe("1 GB");
    expect(formatQuotaBytes(891289600, ["B", "KiB", "MiB", "GiB", "TiB"])).toBe("850 MiB");
  });
});

describe("loadQuotaRuntimeConfig", () => {
  beforeEach(() => {
    resetQuotaRuntimeConfigForTests();
    delete window.__MESH_QUOTA_CONFIG__;
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    delete window.__MESH_QUOTA_CONFIG__;
    resetQuotaRuntimeConfigForTests();
  });

  it("reads configurable CTAs from /config.json without hardcoding any vendor", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(
          JSON.stringify({
            quota: {
              pilotUrl: "https://example.org/pilot",
              pilotLabel: { en: "Book pilot", ru: "Запросить пилот" },
              waitlistUrl: "https://example.org/waitlist",
              waitlistLabel: "Team Waitlist",
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      ),
    );
    const cfg = await loadQuotaRuntimeConfig();
    expect(cfg).toEqual({
      pilotUrl: "https://example.org/pilot",
      pilotLabel: { en: "Book pilot", ru: "Запросить пилот" },
      waitlistUrl: "https://example.org/waitlist",
      waitlistLabel: "Team Waitlist",
    });
  });

  it("returns empty config on 404 or network failure", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("not found", { status: 404 })));
    const cfg = await loadQuotaRuntimeConfig();
    expect(cfg).toEqual({
      pilotUrl: null,
      pilotLabel: null,
      waitlistUrl: null,
      waitlistLabel: null,
    });
  });

  it("rejects unsafe URLs from /config.json and lets window override win", async () => {
    window.__MESH_QUOTA_CONFIG__ = {
      pilotUrl: "https://override.example/pilot",
    };
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(
          JSON.stringify({
            quota: {
              pilotUrl: "https://file.example/pilot",
              waitlistUrl: "javascript:alert(1)",
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      ),
    );
    const cfg = await loadQuotaRuntimeConfig();
    expect(cfg.pilotUrl).toBe("https://override.example/pilot");
    expect(cfg.waitlistUrl).toBeNull();
  });
});
