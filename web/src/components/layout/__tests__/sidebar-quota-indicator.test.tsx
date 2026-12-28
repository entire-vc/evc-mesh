import { act, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { Sidebar } from "../sidebar";
import { useWorkspaceStore } from "@/stores/workspace";
import { useProjectStore } from "@/stores/project";
import { useAuthStore } from "@/stores/auth";

const wsOne = { id: "ws-quota-1", slug: "acme", name: "Acme" } as never;
const wsTwo = { id: "ws-quota-2", slug: "beta", name: "Beta" } as never;
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });

const limitsPayload = (agents: number, maxAgents: number | null, upgradeUrl = "https://example.com/pilot") => ({
  workspace_id: "ws-quota-1",
  plan_id: "demo",
  usage: {
    users: 1,
    pending_invites: 0,
    agents,
    active_projects: 1,
    total_projects: 1,
    storage_bytes: 1024,
    tasks: 10,
    docs: 1,
    memories: 2,
  },
  limits: {
    max_users: 3,
    max_agents: maxAgents,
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
  upgrade_url: upgradeUrl,
});

const renderSidebar = () =>
  render(
    <MemoryRouter initialEntries={["/w/acme"]}>
      <Routes>
        <Route path="/w/:wsSlug" element={<Sidebar collapsed={false} />} />
      </Routes>
    </MemoryRouter>,
  );

beforeEach(() => {
  useAuthStore.setState({ user: null });
  useWorkspaceStore.setState({ workspaces: [wsOne, wsTwo], currentWorkspace: wsOne, isLoading: false });
  useProjectStore.setState({ projects: [], currentProject: null, isLoading: false, error: null });
});

afterEach(async () => {
  vi.unstubAllGlobals();
  await act(async () => {
    await i18n.changeLanguage("en");
  });
});

describe("Sidebar — workspace quota indicator", () => {
  it("shows the highest >=80% quota and upgrade_url link", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url) => {
        if (String(url).endsWith("/workspaces/ws-quota-1/limits")) {
          return json(limitsPayload(8, 10));
        }
        return json({});
      }),
    );

    renderSidebar();

    const indicator = await screen.findByTestId("sidebar-quota-indicator");
    expect(indicator).toHaveTextContent("8/10 agents · Demo mode");
    const link = screen.getByTestId("sidebar-quota-upgrade-link");
    expect(link).toHaveAttribute("href", "https://example.com/pilot");
    expect(link).toHaveTextContent("Upgrade limits");
  });

  it("renders Russian labels when UI language is ru", async () => {
    await act(async () => {
      await i18n.changeLanguage("ru");
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url) => {
        if (String(url).endsWith("/workspaces/ws-quota-1/limits")) {
          return json(limitsPayload(8, 10));
        }
        return json({});
      }),
    );

    renderSidebar();

    const indicator = await screen.findByTestId("sidebar-quota-indicator");
    expect(indicator).toHaveTextContent("8/10 агентов · Демо-режим");
    expect(screen.getByTestId("sidebar-quota-upgrade-link")).toHaveTextContent("Расширить лимиты");
  });

  it("stays hidden when all limits are below 80% (70%)", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url) => {
        if (String(url).endsWith("/workspaces/ws-quota-1/limits")) {
          return json(limitsPayload(7, 10));
        }
        return json({});
      }),
    );

    renderSidebar();
    await waitFor(() =>
      expect(vi.mocked(fetch)).toHaveBeenCalledWith(
        expect.stringContaining("/workspaces/ws-quota-1/limits"),
        expect.anything(),
      ),
    );
    expect(screen.queryByTestId("sidebar-quota-indicator")).not.toBeInTheDocument();
  });

  it("stays hidden on limits API failure while keeping navigation usable", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url) => {
        if (String(url).endsWith("/workspaces/ws-quota-1/limits")) {
          return json({ error: "boom" }, 500);
        }
        return json({});
      }),
    );

    renderSidebar();
    await waitFor(() =>
      expect(vi.mocked(fetch)).toHaveBeenCalledWith(
        expect.stringContaining("/workspaces/ws-quota-1/limits"),
        expect.anything(),
      ),
    );
    expect(screen.queryByTestId("sidebar-quota-indicator")).not.toBeInTheDocument();
    expect(screen.getByText("Workspace Settings")).toBeInTheDocument();
  });

  it("clears the previous workspace indicator when switching workspaces", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url) => {
        if (String(url).endsWith("/workspaces/ws-quota-1/limits")) {
          return json(limitsPayload(9, 10));
        }
        if (String(url).endsWith("/workspaces/ws-quota-2/limits")) {
          return json(limitsPayload(2, 10));
        }
        return json({});
      }),
    );

    renderSidebar();
    expect(await screen.findByTestId("sidebar-quota-indicator")).toHaveTextContent("9/10 agents · Demo mode");

    act(() => {
      useWorkspaceStore.setState({ currentWorkspace: wsTwo });
    });

    await waitFor(() => expect(screen.queryByTestId("sidebar-quota-indicator")).not.toBeInTheDocument());
  });
});
