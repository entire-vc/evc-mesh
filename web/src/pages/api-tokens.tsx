import { type FormEvent, useCallback, useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { AlertTriangle, Check, Copy, KeyRound, Plus } from "lucide-react";
import * as i18nFmt from "@/i18n/format";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Select } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { toast } from "@/components/ui/toast";
import { api } from "@/lib/api";
import { apiErrorMessage } from "@/lib/api-error";
import { cn } from "@/lib/cn";
import { useWorkspaceStore } from "@/stores/workspace";
import type {
  CreateUserAPITokenRequest,
  IssuedUserAPIToken,
  UserAPIToken,
  UserTokenScope,
} from "@/types";

const ALL_SCOPES: readonly { value: UserTokenScope; key: string }[] = [
  { value: "read", key: "read" },
  { value: "write", key: "write" },
  { value: "human_gate:answer", key: "human_gate_answer" },
];
const DEFAULT_EXPIRES_IN_DAYS = 90;
const MIN_EXPIRES_IN_DAYS = 1;
const MAX_EXPIRES_IN_DAYS = 365;

function formatDate(iso: string): string {
  return i18nFmt.formatDate(iso, {
    year: "numeric",
    month: "short",
    day: "numeric",
  });
}

function isTokenExpired(token: UserAPIToken): boolean {
  const ts = Date.parse(token.expires_at);
  return !Number.isNaN(ts) && ts <= Date.now();
}

/** Personal API Tokens (`mpat_...`) section in the signed-in user's profile
 *  (`/w/:wsSlug/me#api-tokens`). Lists active and revoked tokens, supports
 *  revocation with confirmation, and provides manual token creation with a
 *  one-time secret reveal dialog. */
export function ApiTokensSection() {
  const { t } = useTranslation("integrations");
  const workspaces = useWorkspaceStore((s) => s.workspaces);
  const currentWorkspace = useWorkspaceStore((s) => s.currentWorkspace);

  const [tokens, setTokens] = useState<UserAPIToken[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [pendingRevoke, setPendingRevoke] = useState<UserAPIToken | null>(null);
  const [revoking, setRevoking] = useState(false);
  const [createOpen, setCreateOpen] = useState(false);

  const workspaceNames = useMemo(() => {
    const map = new Map<string, string>();
    for (const ws of workspaces) map.set(ws.id, ws.name);
    return map;
  }, [workspaces]);

  const resolveWorkspaceName = useCallback(
    (token: Pick<UserAPIToken, "workspace_id" | "workspace_name">) =>
      token.workspace_name || workspaceNames.get(token.workspace_id) || token.workspace_id,
    [workspaceNames],
  );

  const load = useCallback(() => {
    setLoadError(null);
    api<{ tokens?: UserAPIToken[] | null }>("/api/v1/me/tokens")
      .then((res) => setTokens(res.tokens ?? []))
      .catch((err) => setLoadError(apiErrorMessage(err, t("apiTokens.loadError"))));
  }, [t]);

  useEffect(load, [load]);

  const confirmRevoke = async () => {
    if (!pendingRevoke) return;
    setRevoking(true);
    const target = pendingRevoke;
    try {
      await api(`/api/v1/me/tokens/${target.id}`, { method: "DELETE" });
      setPendingRevoke(null);
      const revokedAt = new Date().toISOString();
      setTokens((list) =>
        (list ?? []).map((item) =>
          item.id === target.id ? { ...item, revoked_at: revokedAt } : item,
        ),
      );
      toast.success(
        t("apiTokens.revokedToast", {
          name: target.label || target.token_prefix,
        }),
      );
      load();
    } catch (err) {
      toast.error(apiErrorMessage(err, t("apiTokens.revokeError")));
    } finally {
      setRevoking(false);
    }
  };

  const handleCreated = useCallback(
    (issued: IssuedUserAPIToken) => {
      // Drop the raw secret before inserting into list state.
      const { token: _raw, ...meta } = issued;
      setTokens((list) => [meta, ...(list ?? []).filter((item) => item.id !== meta.id)]);
      load();
    },
    [load],
  );

  const active = (tokens ?? []).filter((item) => !item.revoked_at);
  const revoked = (tokens ?? []).filter((item) => Boolean(item.revoked_at));

  return (
    <section id="api-tokens" aria-labelledby="api-tokens-title" className="scroll-mt-4 space-y-4">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div className="min-w-0 space-y-1">
          <h2 id="api-tokens-title" className="text-lg font-semibold">
            {t("apiTokens.title")}
          </h2>
          <p className="text-sm text-muted-foreground">{t("apiTokens.description")}</p>
        </div>
        <Button
          type="button"
          size="sm"
          onClick={() => setCreateOpen(true)}
          className="shrink-0 self-start"
        >
          <Plus className="h-4 w-4" aria-hidden="true" />
          {t("apiTokens.createButton")}
        </Button>
      </div>

      {loadError && (
        <div role="alert" className="flex flex-wrap items-center gap-3 text-sm text-destructive">
          <span>{loadError}</span>
          <Button type="button" variant="outline" size="sm" onClick={load}>
            {t("apiTokens.retry")}
          </Button>
        </div>
      )}

      {tokens === null && !loadError && <Skeleton className="h-24 w-full" />}

      {tokens !== null && active.length === 0 && (
        <Card>
          <CardContent className="flex items-center gap-3 p-6 text-sm text-muted-foreground">
            <KeyRound className="h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{t("apiTokens.empty")}</span>
          </CardContent>
        </Card>
      )}

      {active.length > 0 && (
        <div className="space-y-3">
          {active.map((item) => (
            <TokenRow
              key={item.id}
              token={item}
              workspaceName={resolveWorkspaceName(item)}
              onRevoke={() => setPendingRevoke(item)}
            />
          ))}
        </div>
      )}

      {revoked.length > 0 && (
        <div className="space-y-3">
          <h3 className="text-sm font-medium text-muted-foreground">
            {t("apiTokens.revokedHeading")}
          </h3>
          {revoked.map((item) => (
            <TokenRow
              key={item.id}
              token={item}
              workspaceName={resolveWorkspaceName(item)}
            />
          ))}
        </div>
      )}

      <ConfirmDialog
        open={pendingRevoke !== null}
        onClose={() => setPendingRevoke(null)}
        onConfirm={() => void confirmRevoke()}
        title={t("apiTokens.confirmTitle")}
        description={
          pendingRevoke
            ? t("apiTokens.confirmDescription", {
                name: pendingRevoke.label || t("apiTokens.untitled"),
                prefix: pendingRevoke.token_prefix,
                workspace: resolveWorkspaceName(pendingRevoke),
              })
            : ""
        }
        confirmText={t("apiTokens.confirmRevoke")}
        variant="destructive"
        isLoading={revoking}
      />

      <CreateTokenDialog
        open={createOpen}
        onOpenChange={setCreateOpen}
        workspaces={workspaces}
        defaultWorkspaceId={currentWorkspace?.id ?? workspaces[0]?.id ?? ""}
        onCreated={handleCreated}
      />
    </section>
  );
}

function TokenRow({
  token,
  workspaceName,
  onRevoke,
}: {
  token: UserAPIToken;
  workspaceName: string;
  onRevoke?: () => void;
}) {
  const { t } = useTranslation("integrations");
  const isRevoked = Boolean(token.revoked_at);
  const expired = !isRevoked && isTokenExpired(token);

  return (
    <Card className={isRevoked ? "opacity-60" : undefined}>
      <CardContent className="flex flex-col gap-3 p-4 sm:flex-row sm:items-start sm:justify-between">
        <div className="min-w-0 space-y-2">
          <div className="flex flex-wrap items-center gap-2">
            <p className="break-words font-medium">
              {token.label || t("apiTokens.untitled")}
            </p>
            <code className="break-all rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
              {token.token_prefix}
            </code>
            {isRevoked && <Badge variant="outline">{t("apiTokens.revokedBadge")}</Badge>}
            {expired && <Badge variant="warning">{t("apiTokens.expiredBadge")}</Badge>}
          </div>

          <p className="break-words text-sm text-muted-foreground">
            {t("apiTokens.workspace", { workspace: workspaceName })}
          </p>

          {token.scopes.length > 0 && (
            <div className="flex flex-wrap gap-1.5">
              {token.scopes.map((scope) => (
                <Badge key={scope} variant="secondary" className="font-mono text-xs">
                  {scope}
                </Badge>
              ))}
            </div>
          )}

          <p className="text-xs text-muted-foreground">
            {t("apiTokens.createdOn", { date: formatDate(token.created_at) })}
            {" · "}
            {token.last_used_at
              ? t("apiTokens.lastUsed", { date: formatDate(token.last_used_at) })
              : t("apiTokens.neverUsed")}
            {" · "}
            {isRevoked
              ? t("apiTokens.revokedOn", { date: formatDate(token.revoked_at as string) })
              : expired
                ? t("apiTokens.expiredOn", { date: formatDate(token.expires_at) })
                : t("apiTokens.expiresOn", { date: formatDate(token.expires_at) })}
          </p>
        </div>

        {!isRevoked && onRevoke && (
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={onRevoke}
            className="shrink-0 self-start"
          >
            {t("apiTokens.revoke")}
          </Button>
        )}
      </CardContent>
    </Card>
  );
}

function CreateTokenDialog({
  open,
  onOpenChange,
  workspaces,
  defaultWorkspaceId,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  workspaces: { id: string; name: string }[];
  defaultWorkspaceId: string;
  onCreated: (issued: IssuedUserAPIToken) => void;
}) {
  const { t } = useTranslation("integrations");
  const [label, setLabel] = useState("");
  const [workspaceId, setWorkspaceId] = useState(defaultWorkspaceId);
  const [scopes, setScopes] = useState<UserTokenScope[]>(["read"]);
  const [expiresInDays, setExpiresInDays] = useState(String(DEFAULT_EXPIRES_IN_DAYS));
  const [submitting, setSubmitting] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const [issuedSecret, setIssuedSecret] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    if (open && !issuedSecret) {
      setWorkspaceId((prev) => prev || defaultWorkspaceId);
    }
  }, [open, defaultWorkspaceId, issuedSecret]);

  const resetAndClose = () => {
    setLabel("");
    setWorkspaceId(defaultWorkspaceId);
    setScopes(["read"]);
    setExpiresInDays(String(DEFAULT_EXPIRES_IN_DAYS));
    setFormError(null);
    setIssuedSecret(null);
    setCopied(false);
    setSubmitting(false);
    onOpenChange(false);
  };

  const toggleScope = (scope: UserTokenScope) => {
    setScopes((prev) =>
      prev.includes(scope) ? prev.filter((s) => s !== scope) : [...prev, scope],
    );
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    const trimmedLabel = label.trim();
    if (!trimmedLabel) {
      setFormError(t("apiTokens.create.labelRequired"));
      return;
    }
    if (!workspaceId) {
      setFormError(t("apiTokens.create.noWorkspaces"));
      return;
    }
    if (scopes.length === 0) {
      setFormError(t("apiTokens.create.scopesRequired"));
      return;
    }
    const days = Number.parseInt(expiresInDays, 10);
    if (
      !Number.isInteger(days) ||
      days < MIN_EXPIRES_IN_DAYS ||
      days > MAX_EXPIRES_IN_DAYS
    ) {
      setFormError(t("apiTokens.create.expiresInvalid"));
      return;
    }

    setFormError(null);
    setSubmitting(true);
    const body: CreateUserAPITokenRequest = {
      label: trimmedLabel,
      workspace_id: workspaceId,
      scopes,
      expires_in_days: days,
    };

    try {
      const issued = await api<IssuedUserAPIToken>("/api/v1/me/tokens", {
        method: "POST",
        body,
      });
      setIssuedSecret(issued.token);
      onCreated(issued);
    } catch (err) {
      setFormError(apiErrorMessage(err, t("apiTokens.create.error")));
    } finally {
      setSubmitting(false);
    }
  };

  const handleCopy = async () => {
    if (!issuedSecret) return;
    try {
      await navigator.clipboard.writeText(issuedSecret);
      setCopied(true);
    } catch {
      const textarea = document.createElement("textarea");
      textarea.value = issuedSecret;
      document.body.appendChild(textarea);
      textarea.select();
      document.execCommand("copy");
      document.body.removeChild(textarea);
      setCopied(true);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) resetAndClose();
      }}
      closeOnEscape={!submitting}
    >
      <DialogContent
        onClose={submitting ? undefined : resetAndClose}
        closeLabel={t("apiTokens.create.close")}
        className="max-h-[90vh] overflow-y-auto"
      >
        {issuedSecret ? (
          <>
            <DialogHeader>
              <DialogTitle>{t("apiTokens.create.revealTitle")}</DialogTitle>
              <DialogDescription>{t("apiTokens.create.revealDescription")}</DialogDescription>
            </DialogHeader>

            <div className="mt-4 space-y-4">
              <div className="rounded-lg border border-border bg-muted p-4">
                <p className="mb-2 text-xs font-medium text-muted-foreground">
                  {t("apiTokens.create.revealLabel")}
                </p>
                <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
                  <code
                    data-testid="created-token-secret"
                    className="min-w-0 flex-1 break-all font-mono text-sm"
                  >
                    {issuedSecret}
                  </code>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void handleCopy()}
                    className="shrink-0 self-start sm:self-center"
                  >
                    {copied ? (
                      <>
                        <Check className="h-4 w-4 text-tone-success-500" aria-hidden="true" />
                        {t("apiTokens.create.copied")}
                      </>
                    ) : (
                      <>
                        <Copy className="h-4 w-4" aria-hidden="true" />
                        {t("apiTokens.create.copy")}
                      </>
                    )}
                  </Button>
                </div>
              </div>

              <div
                className={cn(
                  "flex items-start gap-2 rounded-lg border border-tone-attention-200 bg-tone-attention-50 p-3",
                  "dark:border-tone-attention-900 dark:bg-tone-attention-950",
                )}
              >
                <AlertTriangle
                  className="mt-0.5 h-4 w-4 shrink-0 text-tone-attention-600"
                  aria-hidden="true"
                />
                <p className="text-sm text-tone-attention-800 dark:text-tone-attention-200">
                  {t("apiTokens.create.revealWarning")}
                </p>
              </div>
            </div>

            <DialogFooter>
              <Button type="button" onClick={resetAndClose}>
                {copied ? t("apiTokens.create.done") : t("apiTokens.create.close")}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <form onSubmit={(e) => void handleSubmit(e)}>
            <DialogHeader>
              <DialogTitle>{t("apiTokens.create.title")}</DialogTitle>
              <DialogDescription>{t("apiTokens.create.description")}</DialogDescription>
            </DialogHeader>

            <div className="mt-4 space-y-4">
              <div className="space-y-1.5">
                <label htmlFor="api-token-label" className="text-sm font-medium">
                  {t("apiTokens.create.label")} <span className="text-destructive">*</span>
                </label>
                <Input
                  id="api-token-label"
                  value={label}
                  onChange={(e) => setLabel(e.target.value)}
                  placeholder={t("apiTokens.create.labelPlaceholder")}
                  maxLength={128}
                  disabled={submitting}
                />
              </div>

              <div className="space-y-1.5">
                <label htmlFor="api-token-workspace" className="text-sm font-medium">
                  {t("apiTokens.create.workspace")}
                </label>
                {workspaces.length > 0 ? (
                  <Select
                    id="api-token-workspace"
                    value={workspaceId}
                    onChange={(e) => setWorkspaceId(e.target.value)}
                    disabled={submitting}
                  >
                    {workspaces.map((ws) => (
                      <option key={ws.id} value={ws.id}>
                        {ws.name}
                      </option>
                    ))}
                  </Select>
                ) : (
                  <p className="text-sm text-muted-foreground">
                    {t("apiTokens.create.noWorkspaces")}
                  </p>
                )}
              </div>

              <fieldset className="space-y-2">
                <legend className="text-sm font-medium">{t("apiTokens.create.scopes")}</legend>
                <div className="space-y-2">
                  {ALL_SCOPES.map(({ value: scope, key: scopeKey }) => (
                    <label
                      key={scope}
                      className="flex cursor-pointer items-start gap-2.5 rounded-lg border border-border p-2.5 text-sm"
                    >
                      <input
                        type="checkbox"
                        checked={scopes.includes(scope)}
                        onChange={() => toggleScope(scope)}
                        disabled={submitting}
                        className="mt-0.5 h-4 w-4 shrink-0 accent-primary"
                      />
                      <span className="min-w-0 space-y-0.5">
                        <span className="flex flex-wrap items-center gap-1.5">
                          <span className="font-medium">
                            {t(`deviceConnect.scopes.${scopeKey}.title`)}
                          </span>
                          <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                            {scope}
                          </code>
                        </span>
                        <span className="block text-xs text-muted-foreground">
                          {t(`deviceConnect.scopes.${scopeKey}.description`)}
                        </span>
                      </span>
                    </label>
                  ))}
                </div>
              </fieldset>

              <div className="space-y-1.5">
                <label htmlFor="api-token-expires" className="text-sm font-medium">
                  {t("apiTokens.create.expiresInDays")}
                </label>
                <Input
                  id="api-token-expires"
                  type="number"
                  min={MIN_EXPIRES_IN_DAYS}
                  max={MAX_EXPIRES_IN_DAYS}
                  value={expiresInDays}
                  onChange={(e) => setExpiresInDays(e.target.value)}
                  disabled={submitting}
                />
                <p className="text-xs text-muted-foreground">
                  {t("apiTokens.create.expiresHint")}
                </p>
              </div>

              {formError && (
                <p role="alert" className="text-sm text-destructive">
                  {formError}
                </p>
              )}
            </div>

            <DialogFooter className="gap-2 sm:gap-0">
              <Button
                type="button"
                variant="outline"
                onClick={resetAndClose}
                disabled={submitting}
              >
                {t("apiTokens.create.cancel")}
              </Button>
              <Button
                type="submit"
                disabled={submitting || workspaces.length === 0}
              >
                {submitting ? t("apiTokens.create.creating") : t("apiTokens.create.submit")}
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}
