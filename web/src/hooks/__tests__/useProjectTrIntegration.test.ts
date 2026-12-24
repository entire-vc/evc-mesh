import { cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { useProjectTrIntegration } from "../useProjectTrIntegration";

// HTTP boundary: keep the real api client so the requested resource and
// response shape are exercised together with the hook.
function respond(integrations: { type: string; enabled: boolean }[], status = 200) {
  const fetchMock = vi.fn(async () => new Response(
    JSON.stringify({ integrations }),
    { status, headers: { "Content-Type": "application/json" } },
  ));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("useProjectTrIntegration optional configuration", () => {
  it.each([
    { name: "unconfigured", integrations: [], enabled: false },
    { name: "another integration enabled", integrations: [{ type: "other", enabled: true }], enabled: false },
    { name: "Team Relay disabled", integrations: [{ type: "team_relay", enabled: false }], enabled: false },
    { name: "Team Relay enabled", integrations: [{ type: "other", enabled: false }, { type: "team_relay", enabled: true }], enabled: true },
  ])("uses the collection without probing a missing resource: $name", async ({ integrations, enabled }) => {
    const fetchMock = respond(integrations);
    const { result } = renderHook(() => useProjectTrIntegration("project-1"));
    await waitFor(() => expect(result.current.isLoading).toBe(false));
    expect(result.current.enabled).toBe(enabled);
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith(
      "/api/v1/projects/project-1/integrations",
      expect.objectContaining({ method: "GET" }),
    );
  });

  it("disables document integration actions when the request fails", async () => {
    respond([], 500);
    const { result } = renderHook(() => useProjectTrIntegration("project-1"));
    await waitFor(() => expect(result.current.isLoading).toBe(false));
    expect(result.current.enabled).toBe(false);
  });

  it("makes no request without a project", () => {
    const fetchMock = respond([]);
    const { result } = renderHook(() => useProjectTrIntegration(undefined));
    expect(result.current).toEqual({ enabled: false, isLoading: false });
    expect(fetchMock).not.toHaveBeenCalled();
  });
});
