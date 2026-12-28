import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { useAuthConfig } from "../use-auth-config";

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("useAuthConfig", () => {
  it("separates loading, error, and explicit false while keeping registration/password fail-open", async () => {
    let resolveFetch!: (res: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      resolveFetch = resolve;
    });
    vi.stubGlobal("fetch", vi.fn(() => pending));

    const { result } = renderHook(() => useAuthConfig());

    // Loading state: fail-closed for allowWorkspaceCreate, fail-open for registration/password.
    expect(result.current.loading).toBe(true);
    expect(result.current.error).toBeNull();
    expect(result.current.allowWorkspaceCreate).toBe(false);
    expect(result.current.registrationEnabled).toBe(true);
    expect(result.current.passwordAuthEnabled).toBe(true);

    await act(async () => {
      resolveFetch(
        json({
          registration_enabled: false,
          password_auth_enabled: false,
          allow_workspace_create: false,
          allow_workspace_delete: false,
        }),
      );
    });

    expect(result.current.loading).toBe(false);
    expect(result.current.error).toBeNull();
    expect(result.current.allowWorkspaceCreate).toBe(false);
    expect(result.current.allowWorkspaceDelete).toBe(false);
    expect(result.current.registrationEnabled).toBe(false);
    expect(result.current.passwordAuthEnabled).toBe(false);
  });

  it("reports error state and fails closed on allowWorkspaceCreate while keeping registration/password fail-open", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ error: "unavailable" }, 503)));

    const { result } = renderHook(() => useAuthConfig());

    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.error).toBeInstanceOf(Error);
    expect(result.current.allowWorkspaceCreate).toBe(false);
    expect(result.current.registrationEnabled).toBe(true);
    expect(result.current.passwordAuthEnabled).toBe(true);
  });

  it("enables allowWorkspaceCreate only on explicit true", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        json({
          registration_enabled: true,
          password_auth_enabled: true,
          allow_workspace_create: true,
        }),
      ),
    );

    const { result } = renderHook(() => useAuthConfig());

    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.error).toBeNull();
    expect(result.current.allowWorkspaceCreate).toBe(true);
  });
});
