import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import i18n, { setLanguage } from "@/i18n";
import { resetRuntimeConfigForTests } from "@/lib/runtime-config";
import { useAuthStore } from "@/stores/auth";
import { useLanguageSync } from "@/i18n/use-language-sync";

afterEach(async () => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  localStorage.clear();
  useAuthStore.setState({ user: null, isLoading: false });
  resetRuntimeConfigForTests();
  await setLanguage("en");
});

it("falls back to the browser language after logout instead of keeping the account language", async () => {
  vi.spyOn(navigator, "languages", "get").mockReturnValue(["en-US"]);
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(JSON.stringify({}), { status: 200 })),
  );
  useAuthStore.setState({ user: { locale: "ru" } as never, isLoading: false });
  renderHook(() => useLanguageSync());
  await act(async () => {});
  expect(i18n.language).toBe("ru");

  await act(async () => {
    useAuthStore.setState({ user: null, isLoading: false });
  });
  expect(i18n.language).toBe("en");
});

it("prefers /config.json defaultLocale over browserLanguages before login, while user.locale wins after login", async () => {
  vi.spyOn(navigator, "languages", "get").mockReturnValue(["en-US"]);
  useAuthStore.setState({ user: null, isLoading: false });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      if (String(input).endsWith("/config.json")) {
        return new Response(JSON.stringify({ defaultLocale: "ru" }), { status: 200 });
      }
      return new Response(JSON.stringify({ registration_enabled: true }), { status: 200 });
    }),
  );

  renderHook(() => useLanguageSync());
  await waitFor(() => expect(i18n.language).toBe("ru"));

  await act(async () => {
    useAuthStore.setState({ user: { locale: "en" } as never, isLoading: false });
  });
  expect(i18n.language).toBe("en");

  await act(async () => {
    useAuthStore.setState({ user: null, isLoading: false });
  });
  expect(i18n.language).toBe("ru");
});

it("reads default_locale from /api/v1/auth/config when /config.json does not set defaultLocale", async () => {
  vi.spyOn(navigator, "languages", "get").mockReturnValue(["en-US"]);
  useAuthStore.setState({ user: null, isLoading: false });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/config.json")) {
        return new Response(JSON.stringify({}), { status: 200 });
      }
      if (url.endsWith("/api/v1/auth/config")) {
        return new Response(JSON.stringify({ registration_enabled: true, default_locale: "ru" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response("not found", { status: 404 });
    }),
  );

  renderHook(() => useLanguageSync());
  await waitFor(() => expect(i18n.language).toBe("ru"));
});

it("keeps browser language on OSS when /config.json omits defaultLocale and /api/v1/auth/config returns default en", async () => {
  await setLanguage("ru");
  vi.spyOn(navigator, "languages", "get").mockReturnValue(["ru-RU"]);
  useAuthStore.setState({ user: null, isLoading: false });
  const fetchSpy = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.endsWith("/config.json")) {
      return new Response(JSON.stringify({ prefetchNextRoute: true }), { status: 200 });
    }
    if (url.endsWith("/api/v1/auth/config")) {
      return new Response(JSON.stringify({ registration_enabled: false, default_locale: "en" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }
    return new Response("not found", { status: 404 });
  });
  vi.stubGlobal("fetch", fetchSpy);

  renderHook(() => useLanguageSync());
  await waitFor(() =>
    expect(fetchSpy).toHaveBeenCalledWith(expect.stringContaining("/api/v1/auth/config"), expect.anything()),
  );
  await act(async () => {});
  expect(i18n.language).toBe("ru");
});

it("does not switch language or fetch auth/config while auth bootstrap is still loading", async () => {
  await setLanguage("ru");
  vi.spyOn(navigator, "languages", "get").mockReturnValue(["ru-RU"]);
  useAuthStore.setState({ user: null, isLoading: true });
  const fetchSpy = vi.fn(async () => new Response(JSON.stringify({ defaultLocale: "en" }), { status: 200 }));
  vi.stubGlobal("fetch", fetchSpy);

  renderHook(() => useLanguageSync());
  await act(async () => {});
  expect(fetchSpy).not.toHaveBeenCalled();
  expect(i18n.language).toBe("ru");

  await act(async () => {
    useAuthStore.setState({ user: { locale: "ru" } as never, isLoading: false });
  });
  expect(fetchSpy).not.toHaveBeenCalled();
  expect(i18n.language).toBe("ru");
});
