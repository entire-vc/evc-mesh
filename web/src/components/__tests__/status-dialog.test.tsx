import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { StatusDialog } from "../status-dialog";
import { useProjectStore } from "@/stores/project";
import type { TaskStatus } from "@/types";

const apiMock = vi.hoisted(() => vi.fn());
// mock: HTTP boundary; exercise the real dialog and project store together.
vi.mock("@/lib/api", () => ({ api: apiMock }));

const todo: TaskStatus = {
  id: "todo", project_id: "project", name: "Todo", slug: "todo", color: "#123456",
  category: "todo", position: 0, is_default: true, auto_transition: {},
};

beforeEach(() => {
  apiMock.mockReset();
  useProjectStore.setState({ statuses: [todo], error: null });
});

describe("StatusDialog default status", () => {
  it("keeps the form open with guidance when removing the current default is refused", async () => {
    apiMock.mockRejectedValueOnce({ details: { is_default: "Choose another default status" } });
    const onClose = vi.fn();
    render(<StatusDialog open onClose={onClose} projectId="project" status={todo} />);
    fireEvent.click(screen.getByRole("checkbox", { name: "Default status" }));
    fireEvent.click(screen.getByRole("button", { name: "Save Changes" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("To change the default, open another status");
    expect(onClose).not.toHaveBeenCalled();
    expect(useProjectStore.getState().statuses).toEqual([todo]);
    expect(screen.getByRole("button", { name: "Save Changes" })).toBeEnabled();
  });

  it("creates a default through the shared form and applies the saved server result", async () => {
    apiMock.mockResolvedValueOnce({ ...todo, id: "intake", name: "Intake", slug: "intake", category: "triage" });
    const onClose = vi.fn();
    render(<StatusDialog open onClose={onClose} projectId="project" />);
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Intake" } });
    fireEvent.change(screen.getByLabelText("Category"), { target: { value: "triage" } });
    fireEvent.click(screen.getByRole("checkbox", { name: "Default status" }));
    fireEvent.click(screen.getByRole("button", { name: "Create Status" }));
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce());
    expect(apiMock).toHaveBeenCalledWith("/api/v1/projects/project/statuses", {
      method: "POST", body: expect.objectContaining({ name: "Intake", slug: "intake", category: "triage", is_default: true }),
    });
    expect(useProjectStore.getState().statuses.filter(s => s.is_default).map(s => s.id)).toEqual(["intake"]);
  });
});
