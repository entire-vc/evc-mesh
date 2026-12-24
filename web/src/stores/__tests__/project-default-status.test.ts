import { beforeEach, describe, expect, it, vi } from "vitest";
import type { TaskStatus } from "@/types";

const apiMock = vi.hoisted(() => vi.fn());
// mock: HTTP boundary — assert how the real store applies the server's saved status.
vi.mock("@/lib/api", () => ({ api: apiMock }));

import { useProjectStore } from "../project";

const status = (id: string, is_default: boolean): TaskStatus => ({
  id, project_id: "project", name: id, slug: id, category: "triage",
  color: "#123456", position: 0, is_default, auto_transition: {},
});

beforeEach(() => {
  apiMock.mockReset();
  useProjectStore.setState({ statuses: [status("todo", true), status("inbox", false)], error: null });
});

describe("project status default", () => {
  it("moves both badges from the server result and keeps one after reloading", async () => {
    apiMock.mockResolvedValueOnce(status("inbox", true));
    await useProjectStore.getState().updateStatus("project", "inbox", { is_default: true });
    expect(useProjectStore.getState().statuses.filter(s => s.is_default).map(s => s.id)).toEqual(["inbox"]);
    expect(apiMock).toHaveBeenCalledWith("/api/v1/projects/project/statuses/inbox", { method: "PATCH", body: { is_default: true } });
    apiMock.mockResolvedValueOnce([status("todo", false), status("inbox", true)]);
    await useProjectStore.getState().fetchStatuses("project");
    expect(useProjectStore.getState().statuses.filter(s => s.is_default).map(s => s.id)).toEqual(["inbox"]);
  });

  it("uses saved default rather than optimistically trusting the request", async () => {
    apiMock.mockResolvedValueOnce(status("inbox", false));
    await useProjectStore.getState().updateStatus("project", "inbox", { is_default: true });
    expect(useProjectStore.getState().statuses.filter(s => s.is_default).map(s => s.id)).toEqual(["todo"]);
  });

  it("leaves both rows intact when saving fails", async () => {
    const before = useProjectStore.getState().statuses;
    apiMock.mockRejectedValueOnce(new Error("Choose another default status"));
    await expect(useProjectStore.getState().updateStatus("project", "todo", { is_default: false })).rejects.toThrow("Choose another");
    expect(useProjectStore.getState().statuses).toEqual(before);
  });

  it("creating a default clears the previous badge from the saved result", async () => {
    apiMock.mockResolvedValueOnce(status("intake", true));
    await useProjectStore.getState().createStatus("project", { name: "Intake", slug: "intake", color: "#123456", category: "triage", is_default: true });
    expect(useProjectStore.getState().statuses.filter(s => s.is_default).map(s => s.id)).toEqual(["intake"]);
  });
});
