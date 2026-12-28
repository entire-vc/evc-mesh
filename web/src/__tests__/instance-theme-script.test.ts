import { beforeEach, describe, expect, it, vi } from "vitest";
// Raw text of the static script (see index-html.test.ts for why ?raw).
import script from "../../public/instance-theme.js?raw";

const theme = (primary: string, dark = "dark-chrome") => ({
  hash: "h-" + primary,
  tokens_css: `:root{--primary:${primary};}`,
  brand: { theme_color: primary, theme_color_dark: dark },
});
const meta = () => document.querySelector('meta[name="theme-color"]') as HTMLMetaElement;
const style = () => document.getElementById("mesh-instance-theme");
const flush = () => new Promise((r) => setTimeout(r, 0));

function run(path: string, answer: unknown) {
  window.history.pushState({}, "", path);
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => {
      if (answer instanceof Error) throw answer;
      return new Response(JSON.stringify(answer), { status: 200 });
    }),
  );
  new Function(script)();
  return flush();
}

beforeEach(async () => {
  // Observers of earlier runs react to this class change; let them finish
  // before the head is reset.
  document.documentElement.className = "";
  await flush();
  document.head.innerHTML = '<meta name="theme-color" content="default-chrome" />';
  localStorage.clear();
  vi.unstubAllGlobals();
});

describe("public/instance-theme.js", () => {
  it("paints tokens and chrome colour on the sign-in screen, and caches the answer", async () => {
    await run("/login", theme("1 2% 3%"));
    expect(style()?.textContent).toContain("--primary:1 2% 3%");
    expect(meta().content).toBe("1 2% 3%");
    expect(JSON.parse(localStorage.getItem("mesh-instance-theme")!).hash).toBe("h-1 2% 3%");
  });

  it("applies the cached theme at once, before the answer", () => {
    localStorage.setItem("mesh-instance-theme", JSON.stringify(theme("cached")));
    window.history.pushState({}, "", "/login");
    vi.stubGlobal("fetch", vi.fn(() => new Promise(() => {})));
    new Function(script)();
    expect(meta().content).toBe("cached");
    expect(style()?.textContent).toContain("cached");
  });

  it("paints the instance tokens on the app's static shell too (no workspace cache yet)", async () => {
    await run("/board", theme("b"));
    expect(style()?.textContent).toContain("--primary:b");
    expect(meta().content).toBe("b");
  });

  it("inside /w/<slug>/ the cached workspace theme paints before the first frame and the instance tokens stay out", async () => {
    localStorage.setItem(
      "mesh-theme:acme",
      JSON.stringify({ hash: "w", tokens_css: ":root{--primary:ws;}", css: ".x{color:red}" }),
    );
    await run("/w/acme/dashboard", theme("inst"));
    expect(document.getElementById("mesh-theme-tokens")?.textContent).toContain("--primary:ws");
    expect(document.getElementById("mesh-theme-css")?.textContent).toMatch(/^@layer mesh-theme \{/);
    expect(style()).toBeNull();
    expect(meta().content).toBe("inst");
  });

  it("uses the dark chrome colour in dark mode", async () => {
    document.documentElement.classList.add("dark");
    await run("/login", theme("light-c", "dark-c"));
    expect(meta().content).toBe("dark-c");
  });

  it("keeps the default look when the request fails", async () => {
    await run("/login", new Error("offline"));
    expect(style()).toBeNull();
    expect(meta().content).toBe("default-chrome");
  });

  it("applies and caches branding (title, faviconUrl, appleTouchIconUrl) and defaultLocale from /config.json", async () => {
    document.head.innerHTML = [
      '<link rel="icon" type="image/svg+xml" href="/favicon.svg" />',
      '<link rel="icon" type="image/x-icon" href="/favicon.ico" sizes="any" />',
      '<link rel="apple-touch-icon" sizes="180x180" href="/apple-touch-icon.png" />',
      '<meta name="theme-color" content="default-chrome" />',
    ].join("");
    document.title = "EVC Mesh";

    window.history.pushState({}, "", "/login");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        if (String(input).endsWith("/config.json")) {
          return new Response(
            JSON.stringify({
              defaultLocale: "ru",
              branding: {
                title: "Acme Mesh",
                faviconUrl: "/brand/favicon.png",
                appleTouchIconUrl: "https://cdn.example.com/apple-touch.png",
                logoUrl: "/brand/logo.svg",
              },
            }),
            { status: 200 },
          );
        }
        return new Response(JSON.stringify(theme("1 2% 3%")), { status: 200 });
      }),
    );

    new Function(script)();
    await flush();

    expect(document.title).toBe("Acme Mesh");
    const icons = Array.from(document.querySelectorAll('link[rel="icon"]')) as HTMLLinkElement[];
    expect(icons).toHaveLength(1);
    expect(icons[0]?.getAttribute("href")).toBe("/brand/favicon.png");
    const touch = document.querySelector('link[rel="apple-touch-icon"]') as HTMLLinkElement;
    expect(touch.getAttribute("href")).toBe("https://cdn.example.com/apple-touch.png");
    expect(JSON.parse(localStorage.getItem("mesh-instance-branding")!).logoUrl).toBe("/brand/logo.svg");
    expect(localStorage.getItem("mesh-instance-default-locale")).toBe("ru");
  });

  it("applies cached branding synchronously before /config.json resolves and ignores unsafe URLs", () => {
    document.head.innerHTML = [
      '<link rel="icon" type="image/svg+xml" href="/favicon.svg" />',
      '<link rel="apple-touch-icon" href="/apple-touch-icon.png" />',
      '<meta name="theme-color" content="default-chrome" />',
    ].join("");
    document.title = "EVC Mesh";
    localStorage.setItem(
      "mesh-instance-branding",
      JSON.stringify({
        title: "Cached Brand",
        faviconUrl: "//evil.example.com/bad.ico",
        appleTouchIconUrl: "javascript:alert(1)",
      }),
    );
    window.history.pushState({}, "", "/login");
    vi.stubGlobal("fetch", vi.fn(() => new Promise(() => {})));

    new Function(script)();

    expect(document.title).toBe("Cached Brand");
    // Unsafe faviconUrl and appleTouchIconUrl must not replace defaults.
    const icon = document.querySelector('link[rel="icon"]') as HTMLLinkElement;
    expect(icon.getAttribute("href")).toBe("/favicon.svg");
    const touch = document.querySelector('link[rel="apple-touch-icon"]') as HTMLLinkElement;
    expect(touch.getAttribute("href")).toBe("/apple-touch-icon.png");
  });
});
