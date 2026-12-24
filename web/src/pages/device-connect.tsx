import { type FormEvent, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Link, Navigate, useLocation, useSearchParams } from "react-router";
import {
  CheckCircle2,
  KeyRound,
  Laptop,
  ShieldCheck,
  XCircle,
} from "lucide-react";
import * as i18nFmt from "@/i18n/format";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { api } from "@/lib/api";
import {
  displayClientName,
  isSessionExpired,
  sanitizeDisplayText,
} from "@/lib/auth-consent";
import { useAuthStore } from "@/stores/auth";
import type {
  DeviceAuthApproveRequest,
  DeviceAuthApproveResponse,
  DeviceAuthDenyResponse,
  DeviceAuthInfo,
} from "@/types";

const KNOWN_SCOPE_KEYS: Readonly<Record<string, string>> = {
  read: "read",
  write: "write",
  "human_gate:answer": "human_gate_answer",
};

const KNOWN_ROLES = new Set(["owner", "admin", "member", "viewer"]);

/** Formats user input into the RFC 8628 `XXXX-XXXX` pattern: uppercase
 *  alphanumerics only, max 8 chars, dash inserted after the 4th character. */
export function formatUserCode(raw: string): string {
  const cleaned = raw.toUpperCase().replace(/[^A-Z0-9]/g, "").slice(0, 8);
  if (cleaned.length <= 4) return cleaned;
  return `${cleaned.slice(0, 4)}-${cleaned.slice(4)}`;
}

export function isCompleteUserCode(code: string): boolean {
  return /^[A-Z0-9]{4}-[A-Z0-9]{4}$/.test(code);
}

function isExpiredError(err: unknown): boolean {
  const e = err as { status?: number; code?: string; errorCode?: string } | null;
  return (
    e?.status === 410 ||
    e?.errorCode === "expired_token" ||
    e?.code === "expired_token"
  );
}

type Phase =
  | { kind: "manual" }
  | { kind: "loading" }
  | { kind: "error"; message: string; retryable: boolean }
  | { kind: "ready"; info: DeviceAuthInfo }
  | {
      kind: "approved";
      clientName: string;
      workspaceName: string;
      workspaceSlug?: string;
      tokenPrefix: string;
    }
  | { kind: "denied"; clientName: string };

export function DeviceConnectPage() {
  const { t } = useTranslation("integrations");
  const { isAuthenticated, isLoading: authLoading, user } = useAuthStore();
  const location = useLocation();
  const [searchParams, setSearchParams] = useSearchParams();

  const rawQueryCode = searchParams.get("code") ?? "";
  const queryCode = formatUserCode(rawQueryCode);

  const [manualInput, setManualInput] = useState(() => queryCode);
  const [phase, setPhase] = useState<Phase>(() =>
    queryCode ? { kind: "loading" } : { kind: "manual" },
  );
  const [workspaceId, setWorkspaceId] = useState("");
  const [submitting, setSubmitting] = useState<"approve" | "deny" | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [reloadKey, setReloadKey] = useState(0);

  // A page restored from the back/forward cache could show an obsolete
  // decision state; start fresh on bfcache restore.
  useEffect(() => {
    const onShow = (e: PageTransitionEvent) => {
      if (e.persisted) window.location.reload();
    };
    window.addEventListener("pageshow", onShow);
    return () => window.removeEventListener("pageshow", onShow);
  }, []);

  const toLogin = () => {
    window.location.assign(
      `/login?redirect=${encodeURIComponent(`${location.pathname}${location.search}`)}`,
    );
  };

  useEffect(() => {
    if (!isAuthenticated) return;
    if (!queryCode) {
      setPhase({ kind: "manual" });
      setActionError(null);
      setSubmitting(null);
      return;
    }

    let cancelled = false;
    setPhase({ kind: "loading" });
    setActionError(null);
    setSubmitting(null);

    api<DeviceAuthInfo>("/api/v1/auth/device/info", {
      params: { code: queryCode },
    })
      .then((info) => {
        if (cancelled) return;
        setWorkspaceId(info.workspaces[0]?.id ?? "");
        setPhase({ kind: "ready", info });
      })
      .catch((err) => {
        if (cancelled) return;
        if (isSessionExpired(err)) return toLogin();
        const status = (err as { status?: number } | null)?.status;
        if (isExpiredError(err)) {
          setPhase({
            kind: "error",
            retryable: false,
            message: t("deviceConnect.errorExpired"),
          });
          return;
        }
        if (status === 404) {
          setPhase({
            kind: "error",
            retryable: false,
            message: t("deviceConnect.errorNotFound"),
          });
          return;
        }
        const invalid = status !== undefined && status >= 400 && status < 500;
        setPhase({
          kind: "error",
          retryable: !invalid,
          message: invalid
            ? t("deviceConnect.errorInvalid")
            : t("deviceConnect.errorLoad"),
        });
      });

    return () => {
      cancelled = true;
    };
  }, [isAuthenticated, queryCode, reloadKey, t]);

  if (authLoading) {
    return (
      <Shell>
        <Skeleton className="h-64 w-full" />
      </Shell>
    );
  }

  if (!isAuthenticated) {
    const back = `${location.pathname}${location.search}`;
    return <Navigate to={`/login?redirect=${encodeURIComponent(back)}`} replace />;
  }

  const resetToManual = () => {
    setManualInput("");
    setActionError(null);
    setSubmitting(null);
    setSearchParams({}, { replace: true });
  };

  const handleManualSubmit = (e: FormEvent) => {
    e.preventDefault();
    const formatted = formatUserCode(manualInput);
    if (!isCompleteUserCode(formatted)) return;
    setSearchParams({ code: formatted });
  };

  const handleApprove = async () => {
    if (phase.kind !== "ready" || !workspaceId) return;
    setSubmitting("approve");
    setActionError(null);
    const { info } = phase;
    const sanitizedClient = displayClientName(info.client_name);
    const sanitizedDeviceLabel = info.device_label
      ? sanitizeDisplayText(info.device_label)
      : "";
    const selectedWs = info.workspaces.find((ws) => ws.id === workspaceId);

    const body: DeviceAuthApproveRequest = {
      user_code: info.user_code,
      workspace_id: workspaceId,
      scopes: info.scopes,
      ...(sanitizedDeviceLabel ? { label: sanitizedDeviceLabel } : {}),
    };

    try {
      const res = await api<DeviceAuthApproveResponse>("/api/v1/auth/device/approve", {
        method: "POST",
        body,
      });
      setPhase({
        kind: "approved",
        clientName: sanitizedClient,
        workspaceName: res.workspace_name || selectedWs?.name || "",
        workspaceSlug: selectedWs?.slug,
        tokenPrefix: res.token_prefix,
      });
    } catch (err) {
      if (isSessionExpired(err)) return toLogin();
      if (isExpiredError(err)) {
        setPhase({
          kind: "error",
          retryable: false,
          message: t("deviceConnect.errorExpired"),
        });
        return;
      }
      const status = (err as { status?: number } | null)?.status;
      setActionError(
        status === 403
          ? t("deviceConnect.errorForbidden")
          : t("deviceConnect.errorAction"),
      );
      setSubmitting(null);
    }
  };

  const handleDeny = async () => {
    if (phase.kind !== "ready") return;
    setSubmitting("deny");
    setActionError(null);
    const { info } = phase;
    const sanitizedClient = displayClientName(info.client_name);

    try {
      await api<DeviceAuthDenyResponse>("/api/v1/auth/device/deny", {
        method: "POST",
        body: { user_code: info.user_code },
      });
      setPhase({ kind: "denied", clientName: sanitizedClient });
    } catch (err) {
      if (isSessionExpired(err)) return toLogin();
      if (isExpiredError(err)) {
        setPhase({
          kind: "error",
          retryable: false,
          message: t("deviceConnect.errorExpired"),
        });
        return;
      }
      setActionError(t("deviceConnect.errorAction"));
      setSubmitting(null);
    }
  };

  const signedInAs = user?.email ? (
    <p className="text-xs text-muted-foreground">
      {t("deviceConnect.signedInAs", { email: user.email })}
    </p>
  ) : null;

  const formatRole = (role: string) =>
    KNOWN_ROLES.has(role) ? t(`deviceConnect.roles.${role}`) : role;

  if (phase.kind === "loading") {
    return (
      <Shell>
        <div className="space-y-4" aria-busy="true">
          <Skeleton className="h-7 w-48" />
          <Skeleton className="h-24 w-full" />
          <Skeleton className="h-12 w-full" />
          <Skeleton className="h-20 w-full" />
        </div>
      </Shell>
    );
  }

  if (phase.kind === "manual") {
    const canSubmit = isCompleteUserCode(manualInput);
    return (
      <Shell>
        <div className="space-y-6">
          <div className="space-y-1.5">
            <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-primary/10 text-primary">
              <KeyRound className="h-5 w-5" aria-hidden="true" />
            </div>
            <h1 className="pt-2 text-2xl font-bold">{t("deviceConnect.manualTitle")}</h1>
            <p className="text-sm text-muted-foreground">
              {t("deviceConnect.manualSubtitle")}
            </p>
          </div>

          <form onSubmit={handleManualSubmit} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="device-code-input" className="text-sm font-medium">
                {t("deviceConnect.codeLabel")}
              </label>
              <Input
                id="device-code-input"
                value={manualInput}
                onChange={(e) => setManualInput(formatUserCode(e.target.value))}
                placeholder={t("deviceConnect.codePlaceholder")}
                autoComplete="off"
                autoCapitalize="characters"
                spellCheck={false}
                maxLength={9}
                className="h-12 text-center font-mono text-xl tracking-[0.2em] uppercase"
                autoFocus
              />
              <p className="text-xs text-muted-foreground">{t("deviceConnect.codeHint")}</p>
            </div>
            <Button type="submit" className="w-full" disabled={!canSubmit}>
              {t("deviceConnect.continue")}
            </Button>
          </form>

          {signedInAs}
        </div>
      </Shell>
    );
  }

  if (phase.kind === "error") {
    return (
      <Shell>
        <div className="space-y-4 text-center" role="alert">
          <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-full bg-destructive/10 text-destructive">
            <XCircle className="h-6 w-6" aria-hidden="true" />
          </div>
          <div className="space-y-1.5">
            <h1 className="text-xl font-semibold">{t("deviceConnect.errorTitle")}</h1>
            <p className="text-sm text-muted-foreground">{phase.message}</p>
          </div>
          <div className="flex flex-col-reverse gap-2 pt-2 sm:flex-row sm:justify-center">
            <Button variant="outline" onClick={resetToManual}>
              {t("deviceConnect.enterAnotherCode")}
            </Button>
            {phase.retryable && (
              <Button onClick={() => setReloadKey((k) => k + 1)}>
                {t("deviceConnect.tryAgain")}
              </Button>
            )}
          </div>
        </div>
      </Shell>
    );
  }

  if (phase.kind === "approved") {
    const tokensLink = phase.workspaceSlug
      ? `/w/${phase.workspaceSlug}/me#api-tokens`
      : "/me#api-tokens";
    return (
      <Shell>
        <div className="space-y-5 text-center" role="status">
          <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-full bg-success/10 text-success">
            <CheckCircle2 className="h-6 w-6" aria-hidden="true" />
          </div>
          <div className="space-y-1.5">
            <h1 className="break-words text-xl font-semibold">
              {t("deviceConnect.approvedTitle", {
                client: phase.clientName || t("deviceConnect.approvedFallbackClient"),
              })}
            </h1>
            {phase.workspaceName && (
              <p className="text-sm text-muted-foreground">
                {t("deviceConnect.approvedWorkspace", { workspace: phase.workspaceName })}
              </p>
            )}
            {phase.tokenPrefix && (
              <p className="text-xs text-muted-foreground">
                {t("deviceConnect.approvedTokenPrefix", { prefix: phase.tokenPrefix })}
              </p>
            )}
          </div>
          <div className="flex flex-col gap-2 pt-1">
            <Link
              to={tokensLink}
              className="inline-flex h-9 items-center justify-center rounded-lg border border-border bg-background px-4 text-sm font-medium text-foreground transition-colors hover:bg-accent hover:text-accent-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              {t("deviceConnect.manageTokens")}
            </Link>
          </div>
        </div>
      </Shell>
    );
  }

  if (phase.kind === "denied") {
    return (
      <Shell>
        <div className="space-y-5 text-center" role="status">
          <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-full bg-muted text-muted-foreground">
            <XCircle className="h-6 w-6" aria-hidden="true" />
          </div>
          <div className="space-y-1.5">
            <h1 className="text-xl font-semibold">{t("deviceConnect.deniedTitle")}</h1>
            <p className="break-words text-sm text-muted-foreground">
              {t("deviceConnect.deniedBody", { client: phase.clientName })}
            </p>
          </div>
          <div className="flex flex-col-reverse gap-2 pt-1 sm:flex-row sm:justify-center">
            <Button variant="outline" onClick={resetToManual}>
              {t("deviceConnect.enterAnotherCode")}
            </Button>
            <Link
              to="/"
              className="inline-flex h-9 items-center justify-center rounded-lg bg-primary px-4 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              {t("deviceConnect.backToMesh")}
            </Link>
          </div>
        </div>
      </Shell>
    );
  }

  const { info } = phase;
  const clientName = displayClientName(info.client_name);
  const deviceLabel = info.device_label ? sanitizeDisplayText(info.device_label) : "";
  const hasWorkspaces = info.workspaces.length > 0;
  const singleWorkspace = info.workspaces.length === 1 ? info.workspaces[0] : null;
  const formattedCode = formatUserCode(info.user_code) || info.user_code;
  const scopes = info.scopes ?? [];

  return (
    <Shell>
      <div className="space-y-6">
        <div className="space-y-1">
          <p className="text-sm text-muted-foreground">{t("deviceConnect.intro")}</p>
          <h1 className="break-words text-2xl font-bold">{clientName}</h1>
          {deviceLabel && (
            <p className="flex items-center gap-1.5 text-sm text-muted-foreground">
              <Laptop className="h-4 w-4 shrink-0" aria-hidden="true" />
              <span className="break-words">
                {t("deviceConnect.deviceLabel", { label: deviceLabel })}
              </span>
            </p>
          )}
        </div>

        <div className="rounded-lg border border-border bg-muted/40 p-4 text-center">
          <p className="text-xs uppercase tracking-wide text-muted-foreground">
            {t("deviceConnect.verifyCodeLabel")}
          </p>
          <p
            data-testid="device-user-code"
            className="mt-1 break-all font-mono text-2xl font-bold tracking-[0.2em] text-foreground sm:text-3xl"
          >
            {formattedCode}
          </p>
          <p className="mt-2 text-xs text-muted-foreground">
            {t("deviceConnect.verifyCodeHint", { name: clientName })}
          </p>
          {info.expires_at && (
            <p className="mt-1 text-xs text-muted-foreground">
              {t("deviceConnect.expiresAt", { time: i18nFmt.formatTime(info.expires_at) })}
            </p>
          )}
        </div>

        <div className="space-y-1.5">
          <label htmlFor="device-workspace" className="text-sm font-medium">
            {t("deviceConnect.workspace")}
          </label>
          {singleWorkspace ? (
            <div
              id="device-workspace"
              data-testid="selected-workspace"
              className="flex items-center justify-between gap-2 rounded-lg border border-border bg-muted/30 px-3 py-2 text-sm"
            >
              <span className="min-w-0 break-words font-medium">{singleWorkspace.name}</span>
              <Badge variant="secondary" className="shrink-0">
                {formatRole(singleWorkspace.role)}
              </Badge>
            </div>
          ) : hasWorkspaces ? (
            <Select
              id="device-workspace"
              value={workspaceId}
              onChange={(e) => setWorkspaceId(e.target.value)}
              disabled={submitting !== null}
            >
              {info.workspaces.map((ws) => (
                <option key={ws.id} value={ws.id}>
                  {t("deviceConnect.workspaceOption", {
                    name: ws.name,
                    role: formatRole(ws.role),
                  })}
                </option>
              ))}
            </Select>
          ) : (
            <p className="text-sm text-muted-foreground">{t("deviceConnect.noWorkspaces")}</p>
          )}
        </div>

        <div className="space-y-2">
          <p className="flex items-center gap-1.5 text-sm font-medium">
            <ShieldCheck className="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            {t("deviceConnect.permissionsTitle")}
          </p>
          <ul className="space-y-2">
            {scopes.map((scope) => {
              const scopeKey = KNOWN_SCOPE_KEYS[scope];
              return (
                <li
                  key={scope}
                  className="rounded-lg border border-border bg-muted/20 px-3 py-2 text-sm"
                >
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-medium text-foreground">
                      {scopeKey ? t(`deviceConnect.scopes.${scopeKey}.title`) : scope}
                    </span>
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                      {scope}
                    </code>
                  </div>
                  {scopeKey && (
                    <p className="mt-0.5 text-xs text-muted-foreground">
                      {t(`deviceConnect.scopes.${scopeKey}.description`)}
                    </p>
                  )}
                </li>
              );
            })}
          </ul>
          <p className="text-xs text-muted-foreground">{t("deviceConnect.revokeNote")}</p>
        </div>

        {actionError && (
          <p className="text-sm text-destructive" role="alert">
            {actionError}
          </p>
        )}

        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button
            variant="outline"
            onClick={() => void handleDeny()}
            disabled={submitting !== null}
          >
            {submitting === "deny" ? t("deviceConnect.denying") : t("deviceConnect.deny")}
          </Button>
          <Button
            onClick={() => void handleApprove()}
            disabled={submitting !== null || !hasWorkspaces || !workspaceId}
          >
            {submitting === "approve"
              ? t("deviceConnect.approving")
              : t("deviceConnect.approve")}
          </Button>
        </div>

        {signedInAs}
      </div>
    </Shell>
  );
}

function Shell({ children }: { children: React.ReactNode }) {
  return (
    <div className="flex min-h-screen items-center justify-center bg-background p-4">
      <div className="w-full max-w-md rounded-xl border border-border bg-card p-5 text-card-foreground shadow-sm sm:p-8">
        {children}
      </div>
    </div>
  );
}
