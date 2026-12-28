import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Sidebar } from "../sidebar";
import { useWorkspaceStore } from "@/stores/workspace";
import { useProjectStore } from "@/stores/project";
import { useAuthStore } from "@/stores/auth";

const workspace = { id: "ws-loading", slug: "acme", name: "Acme" } as never;
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

beforeEach(() => {
  useAuthStore.setState({ user: null });
  useWorkspaceStore.setState({ workspaces: [workspace], currentWorkspace: workspace, isLoading: false });
  useProjectStore.setState({ projects: [], currentProject: null, isLoading: false, error: null });
  // HTTP boundary only; the real store, api wrapper and sidebar run unchanged.
  vi.stubGlobal("fetch", vi.fn(async () => json({})));
});
afterEach(() => vi.unstubAllGlobals());
const renderSidebar = (collapsed = false) => render(
  <MemoryRouter initialEntries={[useWorkspaceStore.getState().currentWorkspace ? "/w/acme" : "/t/missing"]}>
    <Routes>
      <Route path="/w/:wsSlug" element={<Sidebar collapsed={collapsed} />} />
      <Route path="/t/:taskId" element={<Sidebar collapsed={collapsed} />} />
    </Routes>
  </MemoryRouter>,
);

describe("Sidebar — workspace creation disabled", () => {
  it.each([false, true])("uses user.is_instance_admin=%s without calling instance/overview", async (isInstanceAdmin) => {
    const user = userEvent.setup();
    const overview = vi.fn(() => json({}, 403));
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: isInstanceAdmin, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/auth/config")) return json({ allow_workspace_create: false });
      if (String(url).endsWith("/extensions/instance/overview")) return overview();
      return json({});
    });
    renderSidebar();
    await user.click(screen.getByRole("button", { name: /Acme/ }));
    await screen.findByRole("menuitem", { name: /Acme/ });
    if (isInstanceAdmin) {
      expect(await screen.findByText("New Workspace")).toBeInTheDocument();
    } else {
      expect(screen.queryByText("New Workspace")).not.toBeInTheDocument();
    }
    expect(overview).not.toHaveBeenCalled();
  });

  it("hides New Workspace for an ordinary user while /api/v1/auth/config is pending", async () => {
    const user = userEvent.setup();
    let resolveAuthConfig!: (response: Response) => void;
    const authConfigPending = new Promise<Response>((resolve) => {
      resolveAuthConfig = resolve;
    });
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: false, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/auth/config")) return authConfigPending;
      return json({});
    });
    renderSidebar();
    await user.click(screen.getByRole("button", { name: /Acme/ }));
    await screen.findByRole("menuitem", { name: /Acme/ });
    expect(screen.queryByText("New Workspace")).not.toBeInTheDocument();

    await act(async () => {
      resolveAuthConfig(json({ allow_workspace_create: false }));
    });
    expect(screen.queryByText("New Workspace")).not.toBeInTheDocument();
  });

  it("hides New Workspace for an ordinary user when /api/v1/auth/config fails", async () => {
    const user = userEvent.setup();
    let authConfigCalls = 0;
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: false, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/auth/config")) {
        authConfigCalls += 1;
        return json({ error: "unavailable" }, 503);
      }
      return json({});
    });
    renderSidebar();
    await waitFor(() => expect(authConfigCalls).toBe(1));
    await user.click(screen.getByRole("button", { name: /Acme/ }));
    await screen.findByRole("menuitem", { name: /Acme/ });
    expect(screen.queryByText("New Workspace")).not.toBeInTheDocument();
  });

  it("positive control: shows New Workspace for an ordinary user after /api/v1/auth/config returns allow_workspace_create=true", async () => {
    const user = userEvent.setup();
    let resolveAuthConfig!: (response: Response) => void;
    const authConfigPending = new Promise<Response>((resolve) => {
      resolveAuthConfig = resolve;
    });
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: false, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/auth/config")) return authConfigPending;
      return json({});
    });
    renderSidebar();
    await user.click(screen.getByRole("button", { name: /Acme/ }));
    await screen.findByRole("menuitem", { name: /Acme/ });
    expect(screen.queryByText("New Workspace")).not.toBeInTheDocument();

    await act(async () => {
      resolveAuthConfig(json({ allow_workspace_create: true }));
    });
    expect(await screen.findByText("New Workspace")).toBeInTheDocument();
  });

  it.each(["pending", "error"] as const)("positive control: shows New Workspace for InstanceAdmin when /api/v1/auth/config is %s", async (mode) => {
    const user = userEvent.setup();
    const pending = new Promise<Response>(() => {});
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: true, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/auth/config")) {
        return mode === "pending" ? pending : json({ error: "unavailable" }, 503);
      }
      return json({});
    });
    renderSidebar();
    await user.click(screen.getByRole("button", { name: /Acme/ }));
    await screen.findByRole("menuitem", { name: /Acme/ });
    expect(await screen.findByText("New Workspace")).toBeInTheDocument();
  });
});

describe("Sidebar — Runner visibility by instance policy", () => {
  it("hides Runner for non-InstanceAdmin when agent-runner is disallowed in /api/v1/extensions", async () => {
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: false, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/api/v1/extensions")) {
        return json({ extensions: [{ id: "agent-runner", allowed: false, blocked: false }] });
      }
      return json({});
    });
    renderSidebar();
    await waitFor(() => expect(screen.queryByRole("link", { name: "Runner" })).not.toBeInTheDocument());
  });

  it("hides Runner for non-InstanceAdmin when runner is marked not_allowed in workspace extensions", async () => {
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: false, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/workspaces/ws-loading/extensions")) {
        return json({ extensions: [{ id: "runner", status: { not_allowed: true } }] });
      }
      return json({});
    });
    renderSidebar();
    await waitFor(() => expect(screen.queryByRole("link", { name: "Runner" })).not.toBeInTheDocument());
  });

  it("keeps Runner visible for non-InstanceAdmin when agent-runner is allowed", async () => {
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: false, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/api/v1/extensions")) {
        return json({ extensions: [{ id: "agent-runner", allowed: true, blocked: false }] });
      }
      return json({});
    });
    renderSidebar();
    expect(await screen.findByRole("link", { name: "Runner" })).toHaveAttribute("href", "/w/acme/runner");
  });

  it("keeps Runner visible for InstanceAdmin even when disallowed by policy", async () => {
    useAuthStore.setState({
      user: { id: "u1", email: "u@e.com", name: "U", avatar_url: "", is_active: true, is_instance_admin: true, created_at: "", updated_at: "" },
    });
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).endsWith("/api/v1/extensions")) {
        return json({ extensions: [{ id: "agent-runner", allowed: false, blocked: false }] });
      }
      return json({});
    });
    renderSidebar();
    expect(await screen.findByRole("link", { name: "Runner" })).toHaveAttribute("href", "/w/acme/runner");
  });
});

describe("Sidebar — pending navigation is not an empty project list", () => {
  it("uses a skeleton before a workspace is selected on a cold deep link", () => {
    useWorkspaceStore.setState({ currentWorkspace: null, isLoading: true });
    renderSidebar();
    expect(screen.queryByText("No projects yet")).not.toBeInTheDocument();
    expect(screen.getByTestId("sidebar-projects-loading")).toHaveAttribute("aria-busy", "true");
  });

  it.each([false, true])("leaves projects blank after loading without a workspace (collapsed=%s)", (collapsed) => {
    useWorkspaceStore.setState({ currentWorkspace: null });
    renderSidebar(collapsed);
    expect(screen.queryByTestId("sidebar-projects-loading")).not.toBeInTheDocument();
    expect(screen.queryByText("No projects yet")).not.toBeInTheDocument();
  });

  it("replaces pending projects with the actual response", async () => {
    let finish!: (response: Response) => void;
    const response = new Promise<Response>((resolve) => { finish = resolve; });
    vi.mocked(fetch).mockImplementation(async (url) => String(url).endsWith("/projects") ? response : json({}));
    const pending = useProjectStore.getState().fetchProjects("ws-loading");
    renderSidebar();
    expect(screen.queryByText("No projects yet")).not.toBeInTheDocument();
    expect(screen.getByTestId("sidebar-projects-loading")).toBeInTheDocument();
    await act(async () => {
      finish(json({ items: [{ id: "project", workspace_id: "ws-loading", name: "Loaded project", slug: "loaded" }] }));
      await pending;
    });
    expect(screen.getByText("Loaded project").closest("a")).toHaveAttribute("href", "/w/acme/p/loaded");
    expect(screen.queryByTestId("sidebar-projects-loading")).not.toBeInTheDocument();
  });

  it("positive control: shows the empty state after a successful empty response", async () => {
    vi.mocked(fetch).mockResolvedValue(json({ items: [] }));
    await useProjectStore.getState().fetchProjects("ws-loading");
    renderSidebar();
    expect(screen.getByText("No projects yet")).toBeInTheDocument();
    expect(screen.queryByTestId("sidebar-projects-loading")).not.toBeInTheDocument();
  });

  it("does not call a failed request an empty project list", async () => {
    vi.mocked(fetch).mockResolvedValue(json({ error: "Cannot load projects" }, 500));
    await useProjectStore.getState().fetchProjects("ws-loading");
    renderSidebar();
    expect(screen.queryByText("No projects yet")).not.toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("Request failed");
  });

  it("shows pending navigation in the collapsed mobile rail", () => {
    useWorkspaceStore.setState({ currentWorkspace: null, isLoading: true });
    renderSidebar(true);
    expect(screen.getByTestId("sidebar-projects-loading")).toHaveAttribute("aria-busy", "true");
    expect(screen.queryByText("No projects yet")).not.toBeInTheDocument();
  });

  it("shows a project request failure in the collapsed mobile rail", async () => {
    vi.mocked(fetch).mockResolvedValue(json({ error: "Cannot load projects" }, 500));
    await useProjectStore.getState().fetchProjects("ws-loading");
    renderSidebar(true);
    expect(screen.getByRole("alert")).toHaveAccessibleName("Request failed");
    expect(screen.queryByTestId("sidebar-projects-loading")).not.toBeInTheDocument();
  });
});
