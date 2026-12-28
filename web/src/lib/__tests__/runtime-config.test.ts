import { afterEach, describe, expect, it, vi } from "vitest";
import { DEFAULT_LOCALE_STORAGE_KEY, readCachedDefaultLocale } from "@/i18n/config";
import {
  loadRuntimeConfig,
  resetRuntimeConfigForTests,
  sanitizeAssetUrl,
  sanitizeExternalUrl,
} from "@/lib/runtime-config";

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  delete window.__MESH_QUOTA_CONFIG__;
  localStorage.clear();
  resetRuntimeConfigForTests();
});

describe("runtime-config URL sanitization", () => {
  it("sanitizeExternalUrl allows http/https and rejects unsafe schemes and control chars", () => {
    expect(sanitizeExternalUrl("https://portal.example.com/account")).toBe("https://portal.example.com/account");
    expect(sanitizeExternalUrl("http://localhost:3000/lk")).toBe("http://localhost:3000/lk");
    expect(sanitizeExternalUrl("javascript:alert(1)")).toBeNull();
    expect(sanitizeExternalUrl("data:text/html,<script>1</script>")).toBeNull();
    expect(sanitizeExternalUrl("/relative/path")).toBeNull();
    expect(sanitizeExternalUrl("https://example.com/\nfoo")).toBeNull();
  });

  it("sanitizeAssetUrl allows safe root-relative paths and https URLs only", () => {
    expect(sanitizeAssetUrl("/brand/favicon.png")).toBe("/brand/favicon.png");
    expect(sanitizeAssetUrl("/logo.svg")).toBe("/logo.svg");
    expect(sanitizeAssetUrl("https://cdn.example.com/assets/logo.png")).toBe(
      "https://cdn.example.com/assets/logo.png",
    );

    expect(sanitizeAssetUrl("//evil.example.com/logo.png")).toBeNull();
    expect(sanitizeAssetUrl("/\\evil.example.com/logo.png")).toBeNull();
    expect(sanitizeAssetUrl("http://insecure.example.com/logo.png")).toBeNull();
    expect(sanitizeAssetUrl("javascript:alert(1)")).toBeNull();
    expect(sanitizeAssetUrl("data:image/svg+xml,<svg/>")).toBeNull();
    expect(sanitizeAssetUrl("relative/without-slash.png")).toBeNull();
    expect(sanitizeAssetUrl("/bad\x00path.png")).toBeNull();
    expect(sanitizeAssetUrl("/bad\npath.png")).toBeNull();
  });
});

describe("loadRuntimeConfig", () => {
  it("returns empty OSS config when /config.json is 404", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("not found", { status: 404 })));
    const cfg = await loadRuntimeConfig();
    expect(cfg).toEqual({
      defaultLocale: null,
      branding: null,
      profilePortal: null,
      quota: { pilotUrl: null, pilotLabel: null, waitlistUrl: null, waitlistLabel: null },
    });
  });

  it("parses defaultLocale, branding, profilePortal and quota from /config.json", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          JSON.stringify({
            defaultLocale: "ru",
            branding: {
              title: "Acme Workspace",
              faviconUrl: "/brand/favicon.ico",
              appleTouchIconUrl: "https://cdn.example.com/apple-touch.png",
              logoUrl: "/brand/logo.svg",
            },
            profilePortal: {
              url: "https://portal.example.com/billing",
              title: { en: "Customer Portal", ru: "Личный кабинет" },
              description: { en: "Manage plan", ru: "Управление тарифом" },
              ctaLabel: { en: "Open", ru: "Открыть" },
              iconUrl: "/brand/portal.svg",
            },
            quota: {
              pilotUrl: "https://portal.example.com/pilot",
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      ),
    );

    const cfg = await loadRuntimeConfig();
    expect(cfg.defaultLocale).toBe("ru");
    expect(readCachedDefaultLocale()).toBe("ru");
    expect(localStorage.getItem(DEFAULT_LOCALE_STORAGE_KEY)).toBe("ru");
    expect(cfg.branding).toEqual({
      title: "Acme Workspace",
      faviconUrl: "/brand/favicon.ico",
      appleTouchIconUrl: "https://cdn.example.com/apple-touch.png",
      logoUrl: "/brand/logo.svg",
    });
    expect(cfg.profilePortal).toEqual({
      url: "https://portal.example.com/billing",
      title: { en: "Customer Portal", ru: "Личный кабинет" },
      description: { en: "Manage plan", ru: "Управление тарифом" },
      ctaLabel: { en: "Open", ru: "Открыть" },
      iconUrl: "/brand/portal.svg",
    });
    expect(cfg.quota.pilotUrl).toBe("https://portal.example.com/pilot");
  });

  it("drops unsafe branding assets and rejects profilePortal with invalid url", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          JSON.stringify({
            defaultLocale: "fr",
            branding: {
              faviconUrl: "//evil.com/f.ico",
              appleTouchIconUrl: "http://insecure.example.com/a.png",
              logoUrl: "javascript:alert(1)",
            },
            profilePortal: {
              url: "javascript:void(0)",
              title: "Portal",
            },
          }),
          { status: 200 },
        ),
      ),
    );

    const cfg = await loadRuntimeConfig();
    expect(cfg.defaultLocale).toBeNull();
    expect(cfg.branding).toBeNull();
    expect(cfg.profilePortal).toBeNull();
  });

  it("clears cached defaultLocale when /config.json removes it", async () => {
    localStorage.setItem(DEFAULT_LOCALE_STORAGE_KEY, "ru");
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({}), { status: 200 })));
    const cfg = await loadRuntimeConfig();
    expect(cfg.defaultLocale).toBeNull();
    expect(localStorage.getItem(DEFAULT_LOCALE_STORAGE_KEY)).toBeNull();
  });
});
