import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return { ...actual, api: vi.fn() };
});
vi.mock("@/components/ui/toast", () => ({
  toast: Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn() }),
}));

import { api } from "@/lib/api";
import { toast } from "@/components/ui/toast";
import { ApiTokensSection } from "@/pages/api-tokens";
import { useWorkspaceStore } from "@/stores/workspace";
import type { UserAPIToken, Workspace } from "@/types";

const mockApi = api as unknown as ReturnType<typeof vi.fn>;

const WORKSPACES: Workspace[] = [
  {
    id: "w1",
    name: "Acme",
    slug: "acme",
    owner_id: "u1",
    settings: {},
    billing_plan_id: "",
    billing_customer_id: "",
    icon_url: null,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  },
  {
    id: "w2",
    name: "Lab",
    slug: "lab",
    owner_id: "u1",
    settings: {},
    billing_plan_id: "",
    billing_customer_id: "",
    icon_url: null,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  },
];

const LIVE_RECORD: UserAPIToken = {
  id: "t1",
  user_id: "u1",
  workspace_id: "w1",
  token_prefix: "mpat_a1b2c3d4",
  label: "BB Plugin on MacBook",
  scopes: ["read", "write", "human_gate:answer"],
  expires_at: "2027-02-20T00:00:00Z",
  last_used_at: "2026-11-25T10:00:00Z",
  created_at: "2026-11-01T10:00:00Z",
};

const REVOKED_RECORD: UserAPIToken = {
  id: "t2",
  user_id: "u1",
  workspace_id: "w2",
  workspace_name: "Lab Remote",
  token_prefix: "mpat_deadbeef",
  label: "Old CLI",
  scopes: ["read"],
  expires_at: "2027-01-01T00:00:00Z",
  last_used_at: null,
  revoked_at: "2026-11-20T12:00:00Z",
  created_at: "2026-10-01T10:00:00Z",
};

const renderSection = () =>
  render(
    <MemoryRouter>
      <ApiTokensSection />
    </MemoryRouter>,
  );

beforeEach(() => {
  mockApi.mockReset();
  vi.mocked(toast.success).mockReset();
  vi.mocked(toast.error).mockReset();
  useWorkspaceStore.setState({
    workspaces: WORKSPACES,
    currentWorkspace: WORKSPACES[0]!,
    isLoading: false,
    error: null,
  });
});

describe("ApiTokensSection", () => {
  it("lists active and revoked tokens with workspace fallback, prefix, scopes, and dates", async () => {
    mockApi.mockResolvedValueOnce({ tokens: [LIVE_RECORD, REVOKED_RECORD] });
    renderSection();

    expect(await screen.findByText("BB Plugin on MacBook")).toBeInTheDocument();
    expect(screen.getByText("mpat_a1b2c3d4")).toBeInTheDocument();
    // LIVE_RECORD omits workspace_name -> falls back to workspace store ("Acme")
    expect(screen.getByText("Workspace: Acme")).toBeInTheDocument();
    expect(screen.getByText("human_gate:answer")).toBeInTheDocument();

    // REVOKED_RECORD uses explicit workspace_name and has no Revoke button
    expect(screen.getByText("Old CLI")).toBeInTheDocument();
    expect(screen.getByText("Workspace: Lab Remote")).toBeInTheDocument();
    expect(screen.getByText(/Never used/)).toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: "Revoke" })).toHaveLength(1);
    expect(screen.getByText("Revoked", { selector: "span" })).toBeInTheDocument();
  });

  it("shows empty state when API returns no tokens (null-safe)", async () => {
    mockApi.mockResolvedValueOnce({ tokens: null });
    renderSection();
    expect(await screen.findByText(/No active API tokens yet/)).toBeInTheDocument();
  });

  it("shows load error with retry that reloads the list", async () => {
    mockApi.mockRejectedValueOnce(new Error("network down"));
    mockApi.mockResolvedValueOnce({ tokens: [LIVE_RECORD] });
    renderSection();

    expect(await screen.findByRole("alert")).toHaveTextContent(/network down/);
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("BB Plugin on MacBook")).toBeInTheDocument();
  });

  it("creates a token, shows the raw secret once with Copy, and displays the token in the list after save", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.assign(navigator, { clipboard: { writeText } });

    const issuedOnceValue = ["mpat", "99887766", "fixtureOnceValue"].join("_");
    const createdMeta: UserAPIToken = {
      id: "t-new",
      user_id: "u1",
      workspace_id: "w2",
      token_prefix: "mpat_99887766",
      label: "CI Script",
      scopes: ["read", "write", "human_gate:answer"],
      expires_at: "2027-01-25T00:00:00Z",
      created_at: "2026-11-26T15:00:00Z",
    };

    mockApi.mockResolvedValueOnce({ tokens: [] }); // initial list
    mockApi.mockResolvedValueOnce({
      ...createdMeta,
      token: issuedOnceValue,
    }); // POST /me/tokens
    mockApi.mockResolvedValueOnce({ tokens: [createdMeta] }); // reload after save

    renderSection();
    await screen.findByText(/No active API tokens yet/);

    fireEvent.click(screen.getByRole("button", { name: "Create token" }));
    expect(screen.getByRole("dialog")).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(/Label/), { target: { value: "CI Script" } });
    fireEvent.change(screen.getByLabelText("Workspace"), { target: { value: "w2" } });
    fireEvent.click(screen.getByLabelText(/Write access/));
    fireEvent.click(screen.getByLabelText(/Answer human gates/));
    fireEvent.change(screen.getByLabelText("Expiration (days)"), { target: { value: "60" } });

    fireEvent.click(screen.getAllByRole("button", { name: "Create token" }).slice(-1)[0]!);

    expect(await screen.findByTestId("created-token-secret")).toHaveTextContent(issuedOnceValue);
    expect(screen.getByText(/shown only once/i)).toBeInTheDocument();
    expect(mockApi).toHaveBeenNthCalledWith(2, "/api/v1/me/tokens", {
      method: "POST",
      body: {
        label: "CI Script",
        workspace_id: "w2",
        scopes: ["read", "write", "human_gate:answer"],
        expires_in_days: 60,
      },
    });

    fireEvent.click(screen.getByRole("button", { name: "Copy" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(issuedOnceValue));
    expect(await screen.findByRole("button", { name: "Done" })).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    await waitFor(() => expect(screen.queryByText(issuedOnceValue)).not.toBeInTheDocument());
    // Token metadata is re-read and visible in the list without the raw secret
    expect(await screen.findByText("CI Script")).toBeInTheDocument();
    expect(screen.getByText("mpat_99887766")).toBeInTheDocument();
    expect(screen.getByText("Workspace: Lab")).toBeInTheDocument();
  });

  it("validates label, scopes, and expires_in_days before calling POST /api/v1/me/tokens", async () => {
    mockApi.mockResolvedValueOnce({ tokens: [] });
    renderSection();
    await screen.findByText(/No active API tokens yet/);

    fireEvent.click(screen.getByRole("button", { name: "Create token" }));
    const submitBtn = () => screen.getAllByRole("button", { name: "Create token" }).slice(-1)[0]!;

    // Empty label
    fireEvent.click(submitBtn());
    expect(await screen.findByText(/Enter a label/i)).toBeInTheDocument();
    expect(mockApi).toHaveBeenCalledTimes(1);

    // Zero scopes
    fireEvent.change(screen.getByLabelText(/Label/), { target: { value: "My Token" } });
    fireEvent.click(screen.getByLabelText(/Read access/));
    fireEvent.click(submitBtn());
    expect(await screen.findByText(/Select at least one permission/i)).toBeInTheDocument();
    expect(mockApi).toHaveBeenCalledTimes(1);

    // Invalid expiration (> 365)
    fireEvent.click(screen.getByLabelText(/Read access/));
    fireEvent.change(screen.getByLabelText("Expiration (days)"), { target: { value: "400" } });
    fireEvent.submit(screen.getByLabelText("Expiration (days)").closest("form")!);
    expect(await screen.findByRole("alert")).toHaveTextContent(/Enter a number between 1 and 365/i);
    expect(mockApi).toHaveBeenCalledTimes(1);
  });

  it("revokes a token only after confirmation, shows toast, and reloads the list", async () => {
    mockApi.mockResolvedValueOnce({ tokens: [LIVE_RECORD] });
    mockApi.mockResolvedValueOnce(undefined); // DELETE 204
    mockApi.mockResolvedValueOnce({
      tokens: [{ ...LIVE_RECORD, revoked_at: "2026-11-26T15:30:00Z" }],
    });
    renderSection();

    fireEvent.click(await screen.findByRole("button", { name: "Revoke" }));
    expect(mockApi).toHaveBeenCalledTimes(1); // nothing deleted before confirm
    expect(await screen.findByText(/will stop working immediately/i)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Revoke token" }));

    await waitFor(() =>
      expect(mockApi).toHaveBeenCalledWith("/api/v1/me/tokens/t1", { method: "DELETE" }),
    );
    await waitFor(() =>
      expect(screen.getByText(/No active API tokens yet/)).toBeInTheDocument(),
    );
    expect(toast.success).toHaveBeenCalled();
  });

  it("Cancel on revoke confirmation sends nothing", async () => {
    mockApi.mockResolvedValueOnce({ tokens: [LIVE_RECORD] });
    renderSection();

    fireEvent.click(await screen.findByRole("button", { name: "Revoke" }));
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));

    expect(mockApi).toHaveBeenCalledTimes(1);
    expect(screen.getAllByRole("button", { name: "Revoke" })).toHaveLength(1);
  });

  it("reports revoke error via toast and keeps token active", async () => {
    mockApi.mockResolvedValueOnce({ tokens: [LIVE_RECORD] });
    mockApi.mockRejectedValueOnce(new Error("boom"));
    renderSection();

    fireEvent.click(await screen.findByRole("button", { name: "Revoke" }));
    fireEvent.click(await screen.findByRole("button", { name: "Revoke token" }));

    await waitFor(() => expect(toast.error).toHaveBeenCalled());
    expect(screen.getByText("BB Plugin on MacBook")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Revoke" })).toBeInTheDocument();
  });
});
