import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return { ...actual, api: vi.fn() };
});

import { api } from "@/lib/api";
import {
  DeviceConnectPage,
  formatUserCode,
  isCompleteUserCode,
} from "@/pages/device-connect";
import { useAuthStore } from "@/stores/auth";
import type { DeviceAuthInfo, User } from "@/types";

const mockApi = api as unknown as ReturnType<typeof vi.fn>;

const USER: User = {
  id: "u1",
  email: "ada@example.com",
  name: "Ada",
  username: "ada",
  avatar_url: "",
  is_active: true,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
};

const INFO: DeviceAuthInfo = {
  user_code: "ABCD-EFGH",
  client_name: "BB Plugin",
  device_label: "MacBook Pro",
  scopes: ["read", "write", "human_gate:answer"],
  expires_at: "2026-11-26T16:10:00Z",
  workspaces: [
    {
      id: "11111111-1111-1111-1111-111111111111",
      name: "Acme",
      slug: "acme",
      role: "owner",
    },
    {
      id: "22222222-2222-2222-2222-222222222222",
      name: "Side project",
      slug: "side",
      role: "member",
    },
  ],
};

function LocationProbe() {
  const loc = useLocation();
  return <div data-testid="loc">{loc.pathname + loc.search}</div>;
}

function renderConnect(initialEntry = "/connect?code=ABCD-EFGH") {
  return render(
    <MemoryRouter initialEntries={[initialEntry]}>
      <Routes>
        <Route path="/connect" element={<DeviceConnectPage />} />
        <Route path="/login" element={<LocationProbe />} />
        <Route path="/w/:wsSlug/me" element={<LocationProbe />} />
      </Routes>
    </MemoryRouter>,
  );
}

const assign = vi.fn();

beforeEach(() => {
  mockApi.mockReset();
  assign.mockReset();
  useAuthStore.setState({ user: USER, isAuthenticated: true, isLoading: false });
  Object.defineProperty(window, "location", {
    configurable: true,
    value: { ...window.location, assign },
  });
});

afterEach(() => vi.restoreAllMocks());

describe("formatUserCode & isCompleteUserCode", () => {
  it("normalizes input into uppercase XXXX-XXXX and validates completeness", () => {
    expect(formatUserCode("abcdefgh")).toBe("ABCD-EFGH");
    expect(formatUserCode("ab cd - ef gh 99")).toBe("ABCD-EFGH");
    expect(formatUserCode("abc")).toBe("ABC");
    expect(formatUserCode("abcde")).toBe("ABCD-E");
    expect(isCompleteUserCode("ABCD-EFGH")).toBe(true);
    expect(isCompleteUserCode("ABCD-EFG")).toBe(false);
    expect(isCompleteUserCode("ABCDEFGH")).toBe(false);
  });
});

describe("DeviceConnectPage", () => {
  it("redirects an unauthenticated user to /login preserving /connect?code=...", async () => {
    useAuthStore.setState({ user: null, isAuthenticated: false, isLoading: false });
    renderConnect("/connect?code=ABCD-EFGH");

    const loc = (await screen.findByTestId("loc")).textContent!;
    expect(loc.startsWith("/login?redirect=")).toBe(true);
    const back = new URLSearchParams(loc.split("?")[1]).get("redirect");
    expect(back).toBe("/connect?code=ABCD-EFGH");
    expect(mockApi).not.toHaveBeenCalled();
  });

  it("shows manual code entry without query param, auto-formats XXXX-XXXX, and loads info on submit", async () => {
    mockApi.mockResolvedValueOnce(INFO);
    renderConnect("/connect");

    const input = screen.getByLabelText("Device code");
    const submitBtn = screen.getByRole("button", { name: "Continue" });
    expect(submitBtn).toBeDisabled();

    fireEvent.change(input, { target: { value: "abcd efgh" } });
    expect((input as HTMLInputElement).value).toBe("ABCD-EFGH");
    expect(submitBtn).toBeEnabled();

    fireEvent.click(submitBtn);

    expect(await screen.findByRole("heading", { name: "BB Plugin" })).toBeInTheDocument();
    expect(mockApi).toHaveBeenCalledWith("/api/v1/auth/device/info", {
      params: { code: "ABCD-EFGH" },
    });
  });

  it("loads device info, sanitizes client_name, displays code, device_label, and scopes", async () => {
    mockApi.mockResolvedValueOnce({
      ...INFO,
      client_name: "BB\u202E Plugin\u200B",
      device_label: "Owner's Laptop\u200B",
    });
    renderConnect("/connect?code=abcd-efgh");

    expect(await screen.findByRole("heading", { name: "BB Plugin" })).toBeInTheDocument();
    expect(screen.getByTestId("device-user-code")).toHaveTextContent("ABCD-EFGH");
    expect(screen.getByText(/Owner's Laptop/)).toBeInTheDocument();
    expect(screen.getByText("Read access")).toBeInTheDocument();
    expect(screen.getByText("Write access")).toBeInTheDocument();
    expect(screen.getByText("Answer human gates")).toBeInTheDocument();
    expect(screen.getByText("human_gate:answer")).toBeInTheDocument();
    expect(screen.getByLabelText("Workspace")).toBeInTheDocument();
  });

  it("auto-selects a single workspace without showing a dropdown", async () => {
    mockApi.mockResolvedValueOnce({
      ...INFO,
      workspaces: [INFO.workspaces[0]!],
    });
    renderConnect();

    expect(await screen.findByTestId("selected-workspace")).toHaveTextContent("Acme");
    expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  });

  it("disables Approve when user has no workspaces while keeping Deny enabled", async () => {
    mockApi.mockResolvedValueOnce({ ...INFO, workspaces: [] });
    renderConnect();

    expect(await screen.findByText(/not a member of any workspace/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Deny" })).toBeEnabled();
  });

  it("approves with chosen workspace and shows confirmation with /me#api-tokens link", async () => {
    mockApi.mockResolvedValueOnce(INFO);
    mockApi.mockResolvedValueOnce({
      status: "approved",
      workspace_id: INFO.workspaces[1]!.id,
      workspace_name: "Side project",
      token_prefix: "mpat_a1b2c3d4",
    });
    renderConnect();

    const select = await screen.findByLabelText("Workspace");
    fireEvent.change(select, { target: { value: INFO.workspaces[1]!.id } });
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));

    expect(
      await screen.findByRole("heading", {
        name: /Connection approved — you can return to BB Plugin/,
      }),
    ).toBeInTheDocument();
    expect(screen.getByText(/Workspace: Side project/)).toBeInTheDocument();
    expect(screen.getByText(/mpat_a1b2c3d4/)).toBeInTheDocument();

    const link = screen.getByRole("link", { name: "Manage API Tokens" });
    expect(link).toHaveAttribute("href", "/w/side/me#api-tokens");

    expect(mockApi).toHaveBeenNthCalledWith(2, "/api/v1/auth/device/approve", {
      method: "POST",
      body: {
        user_code: "ABCD-EFGH",
        workspace_id: INFO.workspaces[1]!.id,
        scopes: ["read", "write", "human_gate:answer"],
        label: "MacBook Pro",
      },
    });
  });

  it("disables actions while Approve is in flight to prevent double submission", async () => {
    mockApi.mockResolvedValueOnce(INFO);
    let resolveApprove!: (v: unknown) => void;
    mockApi.mockReturnValueOnce(new Promise((r) => (resolveApprove = r)));
    renderConnect();

    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    fireEvent.click(screen.getByRole("button", { name: "Approving…" }));

    expect(screen.getByRole("button", { name: "Approving…" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Deny" })).toBeDisabled();
    expect(mockApi).toHaveBeenCalledTimes(2);

    resolveApprove({
      status: "approved",
      workspace_id: INFO.workspaces[0]!.id,
      workspace_name: "Acme",
      token_prefix: "mpat_12345678",
    });
    expect(await screen.findByText(/Connection approved/)).toBeInTheDocument();
  });

  it("denies the request and shows the denied confirmation screen", async () => {
    mockApi.mockResolvedValueOnce(INFO);
    mockApi.mockResolvedValueOnce({ status: "denied" });
    renderConnect();

    fireEvent.click(await screen.findByRole("button", { name: "Deny" }));

    expect(await screen.findByRole("heading", { name: "Connection denied" })).toBeInTheDocument();
    expect(screen.getByText(/Nothing was shared with BB Plugin/)).toBeInTheDocument();
    expect(mockApi).toHaveBeenNthCalledWith(2, "/api/v1/auth/device/deny", {
      method: "POST",
      body: { user_code: "ABCD-EFGH" },
    });
  });

  it("shows expired error screen on 410 expired_token and allows entering another code", async () => {
    mockApi.mockRejectedValueOnce(
      Object.assign(new Error("expired_token"), {
        status: 410,
        code: "expired_token",
        errorCode: "expired_token",
      }),
    );
    renderConnect();

    expect(await screen.findByRole("heading", { name: "Can't connect this device" })).toBeInTheDocument();
    expect(screen.getByText(/code has expired/i)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Try again" })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Enter another code" }));
    expect(await screen.findByLabelText("Device code")).toBeInTheDocument();
  });

  it("shows not-found error on 404 and retryable error on 503", async () => {
    mockApi.mockRejectedValueOnce(Object.assign(new Error("not found"), { status: 404, code: "NOT_FOUND" }));
    const first = renderConnect();
    expect(await screen.findByText(/code was not found/i)).toBeInTheDocument();
    first.unmount();

    mockApi.mockRejectedValueOnce(Object.assign(new Error("down"), { status: 503, code: "SERVER_ERROR" }));
    mockApi.mockResolvedValueOnce(INFO);
    renderConnect();

    expect(await screen.findByText(/Could not load this request/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "BB Plugin" })).toBeInTheDocument();
  });

  it("bounces to /login carrying the code when session expires mid-way (401 UNAUTHORIZED)", async () => {
    mockApi.mockRejectedValueOnce(
      Object.assign(new Error("Session expired"), { status: 401, code: "UNAUTHORIZED" }),
    );
    renderConnect("/connect?code=ABCD-EFGH");

    await waitFor(() => expect(assign).toHaveBeenCalledTimes(1));
    const target = assign.mock.calls[0]![0] as string;
    expect(target.startsWith("/login?redirect=")).toBe(true);
    expect(new URLSearchParams(target.split("?")[1]).get("redirect")).toBe("/connect?code=ABCD-EFGH");
  });

  it("shows role-forbidden error on 403 Approve and keeps buttons usable", async () => {
    mockApi.mockResolvedValueOnce(INFO);
    mockApi.mockRejectedValueOnce(Object.assign(new Error("forbidden"), { status: 403, code: "FORBIDDEN" }));
    renderConnect();

    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));

    expect(await screen.findByText(/role in this workspace does not allow/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  });
});
