import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { QuotaExceededDialog } from "../quota-exceeded-dialog";
import { api } from "@/lib/api";
import { resetQuotaRuntimeConfigForTests } from "@/lib/workspace-quota";
import { useQuotaExceededStore } from "@/stores/quota-exceeded";

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });

beforeEach(() => {
  resetQuotaRuntimeConfigForTests();
  delete window.__MESH_QUOTA_CONFIG__;
  useQuotaExceededStore.getState().close();
});

afterEach(() => {
  vi.unstubAllGlobals();
  delete window.__MESH_QUOTA_CONFIG__;
  resetQuotaRuntimeConfigForTests();
  useQuotaExceededStore.getState().close();
});

describe("QuotaExceededDialog — 402 quota_exceeded handling", () => {
  it("opens on 402 quota_exceeded with 2 configurable CTAs from /config.json", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url) => {
        if (String(url).endsWith("/config.json")) {
          return json({
            quota: {
              pilotUrl: "https://example.com/pilot",
              waitlistUrl: "https://example.com/team-waitlist",
            },
          });
        }
        return json(
          {
            code: 402,
            error_code: "quota_exceeded",
            message: "quota exceeded for agents (10/10)",
            context: {
              resource: "agents",
              current: 10,
              limit: 10,
              plan_id: "demo",
              upgrade_url: "https://example.com/fallback-upgrade",
            },
          },
          402,
        );
      }),
    );

    render(<QuotaExceededDialog />);

    await expect(api("/api/v1/workspaces/ws-1/agents", { method: "POST", body: {} })).rejects.toMatchObject({
      status: 402,
      errorCode: "quota_exceeded",
    });

    const dialog = await screen.findByTestId("quota-exceeded-dialog");
    expect(dialog).toHaveTextContent("10/10");
    expect(dialog).toHaveTextContent("agents");
    expect(dialog).toHaveTextContent("Demo mode");

    const pilot = await screen.findByTestId("quota-cta-pilot");
    expect(pilot).toHaveAttribute("href", "https://example.com/pilot");
    const waitlist = await screen.findByTestId("quota-cta-waitlist");
    expect(waitlist).toHaveAttribute("href", "https://example.com/team-waitlist");
  });

  it("negative case: 402 payment_required does NOT open the quota modal", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        json(
          {
            code: 402,
            error_code: "payment_required",
            message: "payment required",
          },
          402,
        ),
      ),
    );

    render(<QuotaExceededDialog />);

    await expect(api("/api/v1/workspaces/ws-1/tasks", { method: "POST", body: {} })).rejects.toMatchObject({
      status: 402,
      errorCode: "payment_required",
    });

    expect(screen.queryByTestId("quota-exceeded-dialog")).not.toBeInTheDocument();
  });

  it("falls back primary CTA to context.upgrade_url when /config.json is absent", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url) => {
        if (String(url).endsWith("/config.json")) return new Response("not found", { status: 404 });
        return json(
          {
            code: 402,
            error_code: "quota_exceeded",
            message: "quota exceeded",
            context: {
              resource: "projects",
              current: 100,
              limit: 100,
              plan_id: "demo",
              upgrade_url: "https://example.com/upgrade",
            },
          },
          402,
        );
      }),
    );

    render(<QuotaExceededDialog />);
    await expect(api("/api/v1/workspaces/ws-1/projects", { method: "POST", body: {} })).rejects.toThrow();

    const pilot = await screen.findByTestId("quota-cta-pilot");
    expect(pilot).toHaveAttribute("href", "https://example.com/upgrade");
    expect(screen.queryByTestId("quota-cta-waitlist")).not.toBeInTheDocument();
  });

  it("closes on Escape and restores focus to the trigger control", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("fetch", vi.fn(async () => new Response("not found", { status: 404 })));

    render(
      <>
        <button type="button" data-testid="form-submit">
          Submit
        </button>
        <QuotaExceededDialog />
      </>,
    );

    const trigger = screen.getByTestId("form-submit");
    trigger.focus();
    expect(document.activeElement).toBe(trigger);

    act(() => {
      useQuotaExceededStore.getState().show({
        context: {
          resource: "agents",
          current: 10,
          limit: 10,
          planId: "demo",
          upgradeUrl: "https://example.com/upgrade",
        },
      });
    });

    await screen.findByTestId("quota-exceeded-dialog");
    await user.keyboard("{Escape}");

    await waitFor(() => expect(screen.queryByTestId("quota-exceeded-dialog")).not.toBeInTheDocument());
    expect(document.activeElement).toBe(trigger);
  });
});
