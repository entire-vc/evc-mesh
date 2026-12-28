import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { setLanguage } from "@/i18n";
import { resetRuntimeConfigForTests } from "@/lib/runtime-config";
import { MeshDefaultNavSidebar } from "@/core/slots/nav-sidebar/mesh-default-view";
import type { NavSidebarActions, NavSidebarData } from "@/core/slots/nav-sidebar/types";
import { Header } from "@/components/layout/header";
import { Sidebar } from "@/components/layout/sidebar";
import { useAuthStore } from "@/stores/auth";
import { useProjectStore } from "@/stores/project";
import { useWorkspaceStore } from "@/stores/workspace";

const mockNavData = (overrides: Partial<NavSidebarData> = {}): NavSidebarData => ({
  collapsed: false,
  isMobile: false,
  workspaceResolved: true,
  archivedProjects: [],
  archivedError: null,
  workspace: {
    id: "w1",
    name: "A very long workspace name that should truncate instead of overlapping the chevron",
    slug: "acme",
    logoUrl: undefined,
  },
  workspaces: [
    { id: "w1", name: "Acme", slug: "acme", logoUrl: undefined, href: "/w/acme/dashboard", current: true },
  ],
  items: [],
  projects: { state: "ready", value: [] },
  dashboardsState: "ready",
  allDashboardsHref: undefined,
  quotaWarning: null,
  ...overrides,
});

const mockNavActions: NavSidebarActions = {
  toggleCollapsed: vi.fn(),
  switchWorkspace: vi.fn(),
};

const mockSlotProps = (overrides: Partial<NavSidebarData> = {}) => ({
  data: mockNavData(overrides),
  actions: mockNavActions,
  themeSettings: {},
  ctx: {} as never,
});

beforeEach(() => {
  resetRuntimeConfigForTests();
  useAuthStore.setState({
    user: {
      id: "u1",
      email: "owner@example.com",
      name: "Owner",
      avatar_url: "",
      is_active: true,
      locale: "en",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    },
    isAuthenticated: true,
    isLoading: false,
  });
  useWorkspaceStore.setState({
    workspaces: [
      {
        id: "w1",
        name: "Acme",
        slug: "acme",
        owner_id: "u1",
        settings: {},
        billing_plan_id: "free",
        billing_customer_id: "",
        icon_url: null,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
    ],
    currentWorkspace: {
      id: "w1",
      name: "Acme",
      slug: "acme",
      owner_id: "u1",
      settings: {},
      billing_plan_id: "free",
      billing_customer_id: "",
      icon_url: null,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    },
    isLoading: false,
  });
  useProjectStore.setState({ projects: [], currentProject: null, isLoading: false, error: null });
});

afterEach(async () => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  resetRuntimeConfigForTests();
  await setLanguage("en");
});

describe("Sidebar WorkspaceLogo branding fallback and header truncation", () => {
  it("uses branding.logoUrl when workspace has no icon_url and falls back to MeshIcon on error", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation(async (url) => {
        if (String(url) === "/config.json") {
          return new Response(JSON.stringify({ branding: { logoUrl: "/brand/logo.svg" } }), { status: 200 });
        }
        return new Response(JSON.stringify({}), { status: 200 });
      }),
    );

    render(
      <MemoryRouter initialEntries={["/w/acme/dashboard"]}>
        <Routes>
          <Route path="w/:wsSlug/dashboard" element={<Sidebar collapsed={false} />} />
        </Routes>
      </MemoryRouter>,
    );

    const img = await screen.findByTestId("workspace-logo-img");
    expect(img).toHaveAttribute("src", "/brand/logo.svg");

    fireEvent.load(img);
    expect(screen.getByTestId("workspace-logo")).toHaveAttribute("data-status", "loaded");

    fireEvent.error(img);
    expect(screen.getByTestId("workspace-logo")).toHaveAttribute("data-status", "error");
    expect(screen.getByTestId("workspace-logo").querySelector("svg")).not.toBeNull();
  });

  it("keeps MeshIcon with status=none in clean OSS mode and applies min-w-0 overflow-hidden on workspace trigger", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation(() => Promise.resolve(new Response(JSON.stringify({}), { status: 200 }))),
    );

    render(
      <MemoryRouter initialEntries={["/w/acme/dashboard"]}>
        <MeshDefaultNavSidebar {...mockSlotProps()} />
      </MemoryRouter>,
    );

    await waitFor(() => expect(screen.getByTestId("workspace-logo")).toHaveAttribute("data-status", "none"));
    expect(screen.queryByTestId("workspace-logo-img")).not.toBeInTheDocument();

    const trigger = screen.getByRole("button", { name: /A very long workspace name/ });
    expect(trigger.className).toContain("min-w-0");
    expect(trigger.className).toContain("overflow-hidden");
  });
});

describe("UserMenu profilePortal item", () => {
  it("does not render portal item in clean OSS mode", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation(() => Promise.resolve(new Response(JSON.stringify({}), { status: 200 }))),
    );

    render(
      <MemoryRouter initialEntries={["/w/acme/dashboard"]}>
        <Routes>
          <Route path="w/:wsSlug/dashboard" element={<Header onToggleSidebar={vi.fn()} />} />
        </Routes>
      </MemoryRouter>,
    );

    const triggers = screen.getAllByRole("button");
    const avatarTrigger = triggers[triggers.length - 1];
    expect(avatarTrigger).toBeDefined();
    fireEvent.click(avatarTrigger!);

    expect(await screen.findByText("Log out")).toBeInTheDocument();
    expect(screen.queryByTestId("user-menu-profile-portal")).not.toBeInTheDocument();
  });

  it("renders localized portal link above Log out when profilePortal is configured", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation(() =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              profilePortal: {
                url: "https://portal.example.com/lk",
                title: { en: "Personal Account", ru: "Личный кабинет" },
              },
            }),
            { status: 200 },
          ),
        ),
      ),
    );

    render(
      <MemoryRouter initialEntries={["/w/acme/dashboard"]}>
        <Routes>
          <Route path="w/:wsSlug/dashboard" element={<Header onToggleSidebar={vi.fn()} />} />
        </Routes>
      </MemoryRouter>,
    );

    const triggers = screen.getAllByRole("button");
    const avatarTrigger = triggers[triggers.length - 1];
    expect(avatarTrigger).toBeDefined();
    fireEvent.click(avatarTrigger!);

    const link = await screen.findByTestId("user-menu-profile-portal");
    expect(link).toHaveAttribute("href", "https://portal.example.com/lk");
    expect(link).toHaveAttribute("target", "_blank");
    expect(link).toHaveAttribute("rel", "noopener noreferrer");
    expect(link).toHaveTextContent("Personal Account");

    await setLanguage("ru");
    expect(link).toHaveTextContent("Личный кабинет");
  });
});
