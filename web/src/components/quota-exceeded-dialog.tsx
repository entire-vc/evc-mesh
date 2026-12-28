import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { AlertTriangle, ExternalLink } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { cn } from "@/lib/cn";
import {
  formatQuotaBytes,
  loadQuotaRuntimeConfig,
  parseQuotaExceededContext,
  resolveLocalizedLabel,
  type QuotaRuntimeConfig,
  type QuotaWarningSummary,
} from "@/lib/workspace-quota";
export { selectHighestQuotaWarning } from "@/lib/workspace-quota";
import { useQuotaExceededStore } from "@/stores/quota-exceeded";

const EMPTY_CFG: QuotaRuntimeConfig = {
  pilotUrl: null,
  pilotLabel: null,
  waitlistUrl: null,
  waitlistLabel: null,
};

const CTA_BASE =
  "inline-flex min-h-9 w-full items-center justify-center gap-1.5 rounded-md px-3.5 py-2 text-center text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring sm:w-auto sm:whitespace-nowrap";

function planText(planId: string | undefined, t: (k: string) => string): string {
  const id = planId?.trim() ?? "";
  const low = id.toLowerCase();
  return low === "demo" ? t("quota.plans.demo") : low === "team" ? t("quota.plans.team") : id;
}

export function SidebarQuotaIndicator({ warning }: { warning: QuotaWarningSummary }) {
  const { t, i18n } = useTranslation("shell");
  const rk = `quota.resources.${warning.resource}`;
  const res = i18n.exists(`shell:${rk}`) ? t(rk) : warning.resource;
  const units = t("quota.bytes", { returnObjects: true }) as string[];
  const usage =
    warning.resource === "storage_bytes"
      ? `${formatQuotaBytes(warning.current, units)} / ${formatQuotaBytes(warning.limit, units)} ${res}`
      : `${warning.current}/${warning.limit} ${res}`;
  const plan = planText(warning.planId, t);
  const summary = plan ? `${usage} · ${plan}` : usage;
  const atLimit = warning.ratio >= 1;

  return (
    <div
      data-testid="sidebar-quota-indicator"
      role="status"
      className={cn(
        "mt-2 rounded-lg border px-2.5 py-2 text-xs",
        atLimit ? "border-destructive/40 bg-destructive/5" : "border-sidebar-border bg-sidebar-accent/40",
      )}
    >
      <p className={cn("truncate font-medium", atLimit ? "text-destructive" : "text-sidebar-foreground")} title={summary}>
        {summary}
      </p>
      <div className="mt-1.5 h-1 w-full overflow-hidden rounded-full bg-sidebar-border" aria-hidden="true">
        <div
          className={cn("h-full rounded-full transition-all", atLimit ? "bg-destructive" : "bg-primary")}
          style={{ width: `${Math.min(100, Math.round(warning.ratio * 100))}%` }}
        />
      </div>
      {warning.upgradeUrl && (
        <a
          href={warning.upgradeUrl}
          target="_blank"
          rel="noopener noreferrer"
          data-testid="sidebar-quota-upgrade-link"
          className="mt-1.5 inline-flex items-center gap-1 text-xs font-medium text-primary hover:underline"
        >
          <span>{t("quota.sidebar.upgradeLink")}</span>
          <ExternalLink className="h-3 w-3 shrink-0" aria-hidden="true" />
        </a>
      )}
    </div>
  );
}

export function QuotaExceededDialog() {
  const { t, i18n } = useTranslation("shell");
  const open = useQuotaExceededStore((s) => s.open);
  const storedCtx = useQuotaExceededStore((s) => s.context);
  const rawCtx = useQuotaExceededStore((s) => s.rawContext);
  const close = useQuotaExceededStore((s) => s.close);
  const [config, setConfig] = useState<QuotaRuntimeConfig>(EMPTY_CFG);

  useEffect(() => {
    if (!open) return;
    let active = true;
    void loadQuotaRuntimeConfig().then((c) => active && setConfig(c));
    return () => {
      active = false;
    };
  }, [open]);

  const ctx = storedCtx ?? parseQuotaExceededContext(rawCtx);
  const rk = ctx?.resource ? `quota.resources.${ctx.resource}` : "";
  const resource = rk && i18n.exists(`shell:${rk}`) ? t(rk) : ctx?.resource || t("quota.resources.default");
  const units = t("quota.bytes", { returnObjects: true }) as string[];
  const usage =
    ctx?.current != null && ctx?.limit != null
      ? ctx.resource === "storage_bytes"
        ? `${formatQuotaBytes(ctx.current, units)} / ${formatQuotaBytes(ctx.limit, units)}`
        : `${ctx.current}/${ctx.limit}`
      : null;
  const plan = planText(ctx?.planId, t);

  const pilotUrl = config.pilotUrl ?? ctx?.upgradeUrl ?? null;
  const pilotLabel = resolveLocalizedLabel(config.pilotLabel, i18n.language) ?? t("quota.modal.pilotCta");
  const waitlistUrl = config.waitlistUrl;
  const waitlistLabel = resolveLocalizedLabel(config.waitlistLabel, i18n.language) ?? t("quota.modal.waitlistCta");

  return (
    <Dialog open={open} onOpenChange={(next) => !next && close()} className="max-w-2xl" closeOnBackdrop>
      <DialogContent data-testid="quota-exceeded-dialog">
        <DialogHeader>
          <div className="flex items-center gap-2">
            <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-destructive/10 text-destructive">
              <AlertTriangle className="h-4 w-4" aria-hidden="true" />
            </span>
            <DialogTitle>{t("quota.modal.title")}</DialogTitle>
          </div>
          <DialogDescription className="pt-1">
            {usage
              ? t("quota.modal.descriptionWithUsage", {
                  resource,
                  usage,
                  planSuffix: plan ? t("quota.modal.planSuffix", { plan }) : "",
                })
              : t("quota.modal.descriptionFallback")}
          </DialogDescription>
        </DialogHeader>

        <p className="text-sm text-muted-foreground">{t("quota.modal.nextStep")}</p>

        <DialogFooter className="flex flex-col-reverse gap-2 pt-2 sm:flex-row sm:flex-wrap sm:items-center sm:justify-between">
          <Button type="button" variant="ghost" size="sm" className="w-full sm:w-auto" onClick={close}>
            {t("quota.modal.close")}
          </Button>
          <div className="flex flex-col-reverse gap-2 sm:flex-row sm:items-center">
            {waitlistUrl && (
              <a
                href={waitlistUrl}
                target="_blank"
                rel="noopener noreferrer"
                data-testid="quota-cta-waitlist"
                className={cn(CTA_BASE, "border border-input bg-background text-foreground hover:bg-accent hover:text-accent-foreground")}
              >
                <span>{waitlistLabel}</span>
                <ExternalLink className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              </a>
            )}
            {pilotUrl && (
              <a
                href={pilotUrl}
                target="_blank"
                rel="noopener noreferrer"
                data-testid="quota-cta-pilot"
                className={cn(CTA_BASE, "bg-primary text-primary-foreground hover:bg-primary/90")}
              >
                <span>{pilotLabel}</span>
                <ExternalLink className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              </a>
            )}
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export default QuotaExceededDialog;
