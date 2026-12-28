import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";

vi.mock("@/lib/api", () => ({
  api: vi.fn().mockResolvedValue({ items: [] }),
  getAccessToken: vi.fn(() => null),
}));
vi.mock("@/lib/mentions/inbox", () => ({
  fetchUnseenMentionCount: vi.fn().mockResolvedValue(0),
}));

import { Header } from "@/components/layout/header";
import { useAuthStore } from "@/stores/auth";
import { useWorkspaceStore } from "@/stores/workspace";
import { useProjectStore } from "@/stores/project";

function renderHeaderAt(initialPath: string) {
  const router = createMemoryRouter(
    [
      { path: "/w/:wsSlug/p/:projectSlug/*", element: <Header onToggleSidebar={vi.fn()} /> },
      { path: "/d/:docId", element: <Header onToggleSidebar={vi.fn()} /> },
    ],
    { initialEntries: [initialPath] },
  );
  return render(<RouterProvider router={router} />);
}

describe("Header mobile task search compaction on document view", () => {
  beforeEach(() => {
    useAuthStore.setState({
      user: { id: "u1", name: "Alice", email: "alice@example.com" } as never,
      isAuthenticated: true,
    });
    useWorkspaceStore.setState({
      currentWorkspace: { id: "ws1", slug: "acme", name: "Acme" } as never,
      workspaces: [],
      isLoading: false,
    });
    useProjectStore.setState({
      currentProject: { id: "p1", slug: "mesh", name: "Mesh" } as never,
      projects: [],
      isLoading: false,
      error: null,
    });
  });

  afterEach(cleanup);

  it("collapses task search to an icon toggle on mobile when viewing a document, and expands/collapses on interaction", () => {
    renderHeaderAt("/w/acme/p/mesh/docs/doc-123");

    const toggle = screen.getByTestId("mobile-search-toggle");
    expect(toggle.className).toContain("md:hidden");

    const input = screen.getByRole("combobox", { name: "Search tasks..." });
    expect(input.closest("div")!.className).toContain("hidden");
    expect(input.closest("div")!.className).toContain("md:block");

    // Expand on tap
    fireEvent.click(toggle);
    expect(screen.queryByTestId("mobile-search-toggle")).toBeNull();
    expect(input.closest("div")!.className).not.toContain("hidden");
    const closeBtn = screen.getByTestId("mobile-search-close");
    expect(closeBtn.className).toContain("md:hidden");

    // Collapse via Escape
    fireEvent.keyDown(input, { key: "Escape" });
    expect(screen.getByTestId("mobile-search-toggle")).toBeInTheDocument();

    // Expand again and collapse via close button
    fireEvent.click(screen.getByTestId("mobile-search-toggle"));
    fireEvent.click(screen.getByTestId("mobile-search-close"));
    expect(screen.getByTestId("mobile-search-toggle")).toBeInTheDocument();
  });

  it("also collapses task search on short /d/:docId deep links", () => {
    renderHeaderAt("/d/doc-123");
    expect(screen.getByTestId("mobile-search-toggle")).toBeInTheDocument();
  });

  it("keeps task search expanded directly on non-document routes (board and docs root)", () => {
    renderHeaderAt("/w/acme/p/mesh");
    expect(screen.queryByTestId("mobile-search-toggle")).toBeNull();
    const boardInput = screen.getByRole("combobox", { name: "Search tasks..." });
    expect(boardInput.closest("div")!.className).not.toContain("hidden");

    cleanup();
    renderHeaderAt("/w/acme/p/mesh/docs");
    expect(screen.queryByTestId("mobile-search-toggle")).toBeNull();
    const docsRootInput = screen.getByRole("combobox", { name: "Search tasks..." });
    expect(docsRootInput.closest("div")!.className).not.toContain("hidden");
  });
});
