import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return { ...actual, api: vi.fn().mockResolvedValue({ grants: [] }) };
});

import { ProfilePage } from "@/pages/profile";
import { setLanguage } from "@/i18n";
import { resetRuntimeConfigForTests } from "@/lib/runtime-config";
import { useAuthStore } from "@/stores/auth";
import { useModeStore } from "@/core/themes/mode";
import type { User } from "@/types";

const USER: User = {
  id: "u1",
  email: "owner@example.com",
  name: "Owner",
  avatar_url: "",
  is_active: true,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
  locale: "en",
};

const renderPage = () =>
  render(
    <MemoryRouter initialEntries={["/w/acme/me"]}>
      <Routes>
        <Route path="w/:wsSlug/me" element={<ProfilePage />} />
      </Routes>
    </MemoryRouter>,
  );

beforeEach(() => {
  localStorage.clear();
  document.documentElement.classList.remove("dark");
  useModeStore.setState({ chosen: "system", forced: null });
  useAuthStore.setState({ user: USER, isAuthenticated: true, isLoading: false });
  resetRuntimeConfigForTests();
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({}), { status: 200 })));
});

afterEach(async () => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  resetRuntimeConfigForTests();
  await setLanguage("en");
});

describe("ProfilePage", () => {
  it("shows every section, including the My agents placeholder, API Tokens, and App access empty states", async () => {
    renderPage();
    for (const title of ["Appearance", "Language", "My agents", "API Tokens", "App access"]) {
      expect(await screen.findByRole("heading", { name: title })).toBeInTheDocument();
    }
    expect(screen.getByText("Coming soon.")).toBeInTheDocument();
    expect(await screen.findByText(/No active API tokens yet/)).toBeInTheDocument();
    expect(await screen.findByText(/No external apps have access yet/)).toBeInTheDocument();
  });

  it("switching the theme applies the dark class and persists it for the next load", () => {
    renderPage();
    expect(screen.getByRole("radio", { name: "System" })).toHaveAttribute("aria-checked", "true");

    fireEvent.click(screen.getByRole("radio", { name: "Dark" }));

    expect(document.documentElement.classList.contains("dark")).toBe(true);
    expect(localStorage.getItem("theme")).toBe("dark");
    expect(screen.getByRole("radio", { name: "Dark" })).toHaveAttribute("aria-checked", "true");
  });

  it("says so when the theme forces one mode", () => {
    useModeStore.setState({ forced: "light" });
    renderPage();
    expect(screen.getByRole("status")).toHaveTextContent(/only has a light mode/);
  });

  it("changing the language calls setLocale('ru')", async () => {
    const setLocale = vi.fn().mockResolvedValue(undefined);
    useAuthStore.setState({ setLocale });
    renderPage();

    fireEvent.change(screen.getByLabelText("Language"), { target: { value: "ru" } });
    expect(setLocale).toHaveBeenCalledWith("ru");
  });

  it("links to the notification settings of the current workspace", () => {
    renderPage();
    const link = screen.getByRole("link", { name: /Notifications/ });
    expect(link).toHaveAttribute("href", "/w/acme/notifications");
  });

  it("renders nothing for profilePortal in clean OSS mode", async () => {
    renderPage();
    expect(await screen.findByRole("heading", { name: "Appearance" })).toBeInTheDocument();
    expect(screen.queryByTestId("profile-portal-card")).not.toBeInTheDocument();
  });

  it("renders localized ProfilePortalCard with external link when profilePortal is configured", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          JSON.stringify({
            profilePortal: {
              url: "https://portal.example.com/account",
              title: { en: "Cloud Account", ru: "Личный кабинет" },
              description: { en: "Billing and subscriptions", ru: "Биллинг и подписки" },
              ctaLabel: { en: "Open account", ru: "Открыть кабинет" },
              iconUrl: "/brand/portal.svg",
            },
          }),
          { status: 200 },
        ),
      ),
    );

    renderPage();
    const card = await screen.findByTestId("profile-portal-card");
    expect(card).toHaveTextContent("Cloud Account");
    expect(card).toHaveTextContent("Billing and subscriptions");
    const cta = screen.getByTestId("profile-portal-cta");
    expect(cta).toHaveAttribute("href", "https://portal.example.com/account");
    expect(cta).toHaveAttribute("target", "_blank");
    expect(cta).toHaveAttribute("rel", "noopener noreferrer");
    expect(cta).toHaveTextContent("Open account");

    await setLanguage("ru");
    expect(card).toHaveTextContent("Личный кабинет");
    expect(card).toHaveTextContent("Биллинг и подписки");
    expect(cta).toHaveTextContent("Открыть кабинет");
  });
});
