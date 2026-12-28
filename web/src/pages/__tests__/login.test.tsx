import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import i18n, { setLanguage } from "@/i18n";
import { LoginPage } from "@/pages/login";
import { useAuthStore } from "@/stores/auth";
import { api } from "@/lib/api";

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return { ...actual, api: vi.fn() };
});

const mockApi = vi.mocked(api);

function LocationProbe() {
  const loc = useLocation();
  return <div data-testid="loc">{loc.pathname + loc.search + loc.hash}</div>;
}

function renderLogin(initialEntry = "/login") {
  return render(
    <MemoryRouter initialEntries={[initialEntry]}>
      <Routes>
        <Route path="/login" element={<LoginPage />} />
        <Route path="*" element={<LocationProbe />} />
      </Routes>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  mockApi.mockReset();
  useAuthStore.setState({ user: null, isAuthenticated: false, isLoading: false });
});

afterEach(async () => {
  await i18n.changeLanguage("en");
});

describe("LoginPage — registration link visibility", () => {
  it("shows the Register link when the instance reports registration_enabled: true", async () => {
    mockApi.mockResolvedValueOnce({ registration_enabled: true });
    renderLogin();

    await waitFor(() =>
      expect(screen.getByRole("link", { name: "Register" })).toBeInTheDocument(),
    );
  });

  it("hides the Register link when the instance reports registration_enabled: false", async () => {
    mockApi.mockResolvedValueOnce({ registration_enabled: false });
    renderLogin();

    await waitFor(() => expect(mockApi).toHaveBeenCalledWith("/api/v1/auth/config", { noAuth: true }));
    await waitFor(() =>
      expect(screen.queryByRole("link", { name: "Register" })).not.toBeInTheDocument(),
    );
  });

  it("fails open (shows the link) if the config request errors", async () => {
    mockApi.mockRejectedValueOnce(new Error("network error"));
    renderLogin();

    await waitFor(() =>
      expect(screen.getByRole("link", { name: "Register" })).toBeInTheDocument(),
    );
  });
});

describe("LoginPage — redirect after sign-in", () => {
  it("returns to /connect?code=... after sign-in when redirect query param is set", async () => {
    mockApi.mockResolvedValueOnce({ registration_enabled: false });
    const login = vi.fn().mockImplementation(async () => {
      useAuthStore.setState({ isAuthenticated: true });
    });
    useAuthStore.setState({ login });

    renderLogin("/login?redirect=%2Fconnect%3Fcode%3DABCD-EFGH");

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "secret" } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));

    expect(await screen.findByTestId("loc")).toHaveTextContent("/connect?code=ABCD-EFGH");
  });

  it("returns to /me#api-tokens preserving the hash after sign-in", async () => {
    mockApi.mockResolvedValueOnce({ registration_enabled: false });
    const login = vi.fn().mockImplementation(async () => {
      useAuthStore.setState({ isAuthenticated: true });
    });
    useAuthStore.setState({ login });

    renderLogin("/login?redirect=%2Fme%23api-tokens");

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "secret" } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));

    expect(await screen.findByTestId("loc")).toHaveTextContent("/me#api-tokens");
  });

  it("ignores protocol-relative redirects like //evil.example", async () => {
    mockApi.mockResolvedValueOnce({ registration_enabled: false });
    useAuthStore.setState({ isAuthenticated: true });
    renderLogin("/login?redirect=%2F%2Fevil.example%2Fphish");

    expect(await screen.findByTestId("loc")).toHaveTextContent("/");
  });
});

describe("LoginPage — SSO providers and password toggle", () => {
  it("rejects unsafe provider links and displays the callback error", async () => {
    mockApi.mockResolvedValueOnce({
      registration_enabled: false,
      password_auth_enabled: false,
      sso_providers: [
        { id: "bad", name: "Unsafe", login_url: "/\t/evil.example" },
        { id: "oidc", name: "Corp SSO", login_url: "/api/v1/auth/oidc/login" },
      ],
    });
    renderLogin("/login?error=sso_invalid_state");

    await screen.findByRole("link", { name: "Sign in with Corp SSO" });
    expect(screen.queryByRole("link", { name: "Sign in with Unsafe" })).not.toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("Your sign-in session expired.");
  });

  it("renders SSO button and hides password form when password_auth_enabled is false", async () => {
    mockApi.mockResolvedValueOnce({
      registration_enabled: false,
      password_auth_enabled: false,
      allow_workspace_create: false,
      sso_providers: [{ id: "oidc", name: "Corp SSO", login_url: "/api/v1/auth/oidc/login" }],
    });
    renderLogin("/login?redirect=%2Fprojects%2F1");

    const link = await screen.findByRole("link", { name: "Sign in with Corp SSO" });
    expect(link).toHaveAttribute("href", "/api/v1/auth/oidc/login?next=%2Fprojects%2F1");
    expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();
  });

  it("keeps password form visible if SSO providers are empty even when password_auth_enabled is false", async () => {
    mockApi.mockResolvedValueOnce({
      registration_enabled: false,
      password_auth_enabled: false,
      sso_providers: [],
    });
    renderLogin();

    await waitFor(() => expect(screen.getByLabelText("Password")).toBeInTheDocument());
  });

  it("displays localized sso_owner_not_allowed guidance in EN and reactively in RU", async () => {
    mockApi.mockResolvedValue({
      registration_enabled: false,
      password_auth_enabled: false,
      sso_providers: [{ id: "oidc", name: "Corp SSO", login_url: "/api/v1/auth/oidc/login" }],
    });
    renderLogin("/login?error=sso_owner_not_allowed");

    await waitFor(() =>
      expect(screen.getByRole("alert")).toHaveTextContent(
        "Signing in with a service or admin account (for example, built-in) is disabled here.",
      ),
    );

    await act(async () => {
      await setLanguage("ru");
    });

    await waitFor(() =>
      expect(screen.getByRole("alert")).toHaveTextContent(
        "Вход под служебной учётной записью (например, built-in) здесь отключён.",
      ),
    );
  });

  it("localizes SSO button label in RU and switches reactively from EN", async () => {
    mockApi.mockResolvedValueOnce({
      registration_enabled: false,
      password_auth_enabled: false,
      sso_providers: [{ id: "oidc", name: "Corp SSO", login_url: "/api/v1/auth/oidc/login" }],
    });
    renderLogin("/login");

    expect(await screen.findByRole("link", { name: "Sign in with Corp SSO" })).toBeInTheDocument();

    await act(async () => {
      await setLanguage("ru");
    });

    const ruLink = await screen.findByRole("link", { name: "Войти через Corp SSO" });
    expect(ruLink).toHaveAttribute("href", "/api/v1/auth/oidc/login");
    expect(screen.queryByRole("link", { name: "Sign in with Corp SSO" })).not.toBeInTheDocument();
  });
});
