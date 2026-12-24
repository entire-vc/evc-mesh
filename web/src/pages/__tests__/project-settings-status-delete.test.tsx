import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { ProjectSettingsPage } from "@/pages/project-settings";
import { useProjectStore } from "@/stores/project";
import { api, ApiRequestError } from "@/lib/api";
import i18n from "i18next";
import apiErrors from "@/locales/en/apiErrors.json";
import type { Project, TaskStatus } from "@/types";

// HTTP is the external boundary. Keep the actual page, dialog and project store
// so the regression checks both error placement and removal after success.
vi.mock("@/lib/api", async () => ({ ...await vi.importActual("@/lib/api"), api: vi.fn() }));
const backlog = { id: "backlog", project_id: "project-1", name: "Backlog", slug: "backlog", category: "backlog", color: "#64748b", position: 0, is_default: false } as TaskStatus;
function show() {
  return render(<MemoryRouter initialEntries={["/settings?tab=statuses"]}><ProjectSettingsPage /></MemoryRouter>);
}
function openDelete() {
  fireEvent.click(screen.getByTitle("Delete status"));
  return screen.getByRole("dialog");
}
describe("status deletion", () => {
  beforeEach(() => {
    i18n.addResourceBundle("en", "apiErrors", apiErrors, true, true);
    vi.mocked(api).mockReset();
    vi.mocked(api).mockImplementation(async path => path.endsWith("/statuses") ? [backlog] : path.endsWith("/custom-fields") ? [] : { items: [], has_more: false });
    useProjectStore.setState({ statuses: [backlog], currentProject: { id: "project-1", slug: "project", name: "Project", settings: {} } as Project });
  });
  it("keeps the dialog open and the row intact, with the refusal next to the action", async () => {
    vi.mocked(api).mockImplementation(async (path, options) => {
      if (options?.method === "DELETE") throw new ApiRequestError("cannot delete status that is still used by tasks", "400", 400, undefined, "task_status_in_use");
      return path.endsWith("/statuses") ? [backlog] : [];
    });
    show();
    const dialog = openDelete();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete Status" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("Move the tasks out of this status before deleting it.");
    expect(screen.getByRole("dialog")).toBeVisible();
    expect(useProjectStore.getState().statuses).toEqual([backlog]);
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(within(openDelete()).queryByRole("alert")).not.toBeInTheDocument();
  });
  it("waits for the server and removes the row and dialog after success", async () => {
    let complete!: () => void;
    vi.mocked(api).mockImplementation((path, options) => options?.method === "DELETE"
      ? new Promise<void>(resolve => { complete = resolve; })
      : Promise.resolve(path.endsWith("/statuses") ? [backlog] : []));
    show();
    const dialog = openDelete();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete Status" }));
    expect(within(dialog).getByRole("button", { name: /Processing/ })).toBeDisabled();
    expect(useProjectStore.getState().statuses).toEqual([backlog]);
    complete();
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(useProjectStore.getState().statuses).toEqual([]);
    expect(screen.queryByText("Backlog")).not.toBeInTheDocument();
    expect(api).toHaveBeenCalledWith("/api/v1/projects/project-1/statuses/backlog", { method: "DELETE" });
  });
});
