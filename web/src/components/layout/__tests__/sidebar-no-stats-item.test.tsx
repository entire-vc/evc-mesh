/**
 * Agent statistics lives as the agent-usage widget (dashboards, project and agent pages), not as a sidebar item:
 * the sidebar has no link to /w/:ws/stats, while the page itself still opens by a direct (shared) link.
 */
import fs from "node:fs";
import path from "node:path";
import { render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Sidebar } from "../sidebar";
import { AgentStatsPage } from "@/pages/agent-stats";
import { resetSlotRegistryForTests } from "@/lib/extension-slots";
import { setLanguage } from "@/i18n";
import { useWorkspaceStore } from "@/stores/workspace";
import { useProjectStore } from "@/stores/project";
import { useAuthStore } from "@/stores/auth";
import { useRulesStore } from "@/stores/rules";

const workspace = { id: "ws1", slug: "acme", name: "Acme" } as never;

beforeEach(async () => {
  resetSlotRegistryForTests();
  await setLanguage("en");
  useAuthStore.setState({ user: null });
  useWorkspaceStore.setState({ workspaces: [workspace], currentWorkspace: workspace, isLoading: false });
  useProjectStore.setState({ projects: [], currentProject: null, isLoading: false, error: null });
  // mock: external boundary — Mesh HTTP API; real sidebar, router and stats page.
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } })));
});
afterEach(() => vi.unstubAllGlobals());

const renderSidebar = (at: string, collapsed: boolean) =>
  render(
    <MemoryRouter initialEntries={[at]}>
      <Routes>
        <Route path="/w/:wsSlug/*" element={<Sidebar collapsed={collapsed} />} />
      </Routes>
    </MemoryRouter>,
  );

describe("Sidebar — no Agent statistics item", () => {
  for (const collapsed of [false, true]) {
    for (const at of ["/w/acme/dashboard", "/w/acme/stats"]) {
      it(`has no link to /stats at ${at} (collapsed=${collapsed})`, () => {
        const { container } = renderSidebar(at, collapsed);
        // Positive control: the neighbouring tools items are rendered.
        expect(screen.getByRole("link", { name: "Memory" })).toHaveAttribute("href", "/w/acme/memories");
        expect(container.querySelector('a[href="/w/acme/stats"]')).toBeNull();
        expect(container.querySelector('a[href^="/w/acme/stats?"]')).toBeNull();
        expect(screen.queryByRole("link", { name: /agent statistics/i })).toBeNull();
      });
    }
  }

  it("does not list it in Russian either", async () => {
    await setLanguage("ru");
    renderSidebar("/w/acme/dashboard", false);
    expect(screen.getByRole("link", { name: "Память" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /статистика агентов/i })).toBeNull();
  });
});

describe("/w/:ws/stats — still opens by a direct link", () => {
  it("keeps the route to AgentStatsPage in App", () => {
    const app = fs.readFileSync(path.resolve(__dirname, "../../../App.tsx"), "utf8");
    expect(app).toMatch(/path="w\/:wsSlug\/stats"\s*element=\{\s*<LazyPage>\s*<AgentStatsPage \/>/);
  });

  it("renders the statistics page at /w/acme/stats", async () => {
    // The org chart the page reads row links from: an empty tree, as a fresh workspace has.
    useRulesStore.setState({ orgChart: { agent_tree: [] } as never });
    render(
      <MemoryRouter initialEntries={["/w/acme/stats"]}>
        <Routes>
          <Route path="/w/:wsSlug/stats" element={<AgentStatsPage />} />
        </Routes>
      </MemoryRouter>,
    );
    expect(await screen.findByRole("heading", { level: 1, name: "Agent statistics" })).toBeInTheDocument();
    expect(screen.getByTestId("copy-link")).toBeInTheDocument();
  });
});
