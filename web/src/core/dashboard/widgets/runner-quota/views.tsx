import { useContext, useEffect } from "react";
import { Gauge } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { formatDate, formatNumber, formatTime } from "@/i18n/format";
import { ApiRequestError } from "@/lib/api";
import { widgetTitle } from "../../config";
import type { WidgetViewProps } from "../../types";
import { WidgetEmpty, WidgetError, WidgetSkeleton } from "../legacy/parts";
import { RunnerQuotaAccess } from "../../runner-quota-access";
import { useCurrentQuota } from "./data";
import { RUNNER_QUOTA_WIDGET } from "./id";
import type { QuotaPool, QuotaWindow } from "./types";

function Timestamp({ value }: { value: string }) {
  const time = formatTime(value, { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });
  return <time dateTime={value} title={value} className="text-foreground">{formatDate(value)} {time}</time>;
}

function remaining(window: QuotaWindow) {
  const unit = window.unit.toLowerCase();
  if (unit === "fraction" || unit === "percent" || unit === "percentage") {
    return window.used_fraction === null ? null : formatNumber(1 - window.used_fraction, {
      style: "percent", maximumFractionDigits: 2,
    });
  }
  if (window.remaining === null) return null;
  if (/^[a-z]{3}$/.test(unit)) {
    return formatNumber(window.remaining, {
      style: "currency", currency: unit.toUpperCase(), currencyDisplay: "code", maximumFractionDigits: 6,
    });
  }
  return formatNumber(window.remaining, { maximumFractionDigits: 6 });
}

function WindowRow({ window }: { window: QuotaWindow }) {
  const { t } = useTranslation("dashboardEdit", { keyPrefix: "runnerQuota" });
  const value = remaining(window);
  const number = value !== null && window.unit.toLowerCase() === "credits" ? t("credits", { value }) : value;
  const isError = window.status === "auth_error" || window.status === "network_error";
  return (
    <li className="grid min-w-0 gap-1.5 py-2 @min-[40rem]:grid-cols-[minmax(0,1.3fr)_minmax(0,1fr)_minmax(0,1fr)] @min-[40rem]:items-start @min-[40rem]:gap-3" data-quota-window={window.window}>
      <div className="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1">
        <span className="break-all text-xs text-muted-foreground">{window.window}</span>
        <span className="min-w-0 break-words font-semibold tabular-nums">
          <span className="sr-only">{t("remaining")} </span>{number ?? t("missingValue")}
        </span>
        <Badge variant={isError || window.status === "exhausted" ? "destructive" : "secondary"}>
          {t(`status.${window.status}`, { defaultValue: t("status.unknown") })}
        </Badge>
        {window.stale && <Badge variant="outline" className="border-warning text-warning">{t("stale")}</Badge>}
        {window.error_kind && (
          <span className="min-w-0 break-all text-xs text-muted-foreground">
            {t("errorKind", { kind: window.error_kind })}
          </span>
        )}
      </div>
      <span className="text-xs tabular-nums text-muted-foreground">{t("observed")} <Timestamp value={window.observed_at} /></span>
      {window.reset_at && <span className="text-xs tabular-nums text-muted-foreground">{t("reset")} <Timestamp value={window.reset_at} /></span>}
    </li>
  );
}

function PoolRow({ pool, now }: { pool: QuotaPool; now: number }) {
  const { t } = useTranslation("dashboardEdit", { keyPrefix: "runnerQuota" });
  let nextReset = null;
  let nextTime = Infinity;
  for (const window of pool.windows) {
    if (!window.reset_at) continue;
    const time = Date.parse(window.reset_at);
    if (time > now && time < nextTime) {
      nextTime = time;
      nextReset = window.reset_at;
    }
  }
  return (
    <li className="min-w-0 py-2.5" data-quota-pool={pool.pool}>
      <div className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <h4 className="min-w-0 break-all text-sm font-semibold">{pool.pool}</h4>
        {nextReset && <p className="text-xs tabular-nums text-muted-foreground">{t("nextReset")} <Timestamp value={nextReset} /></p>}
      </div>
      {pool.windows.length === 0 ? (
        <p className="mt-1 text-xs text-muted-foreground">{t("poolEmpty")}</p>
      ) : (
        <ul className="mt-0.5 divide-y divide-border/60">
          {pool.windows.map((window) => <WindowRow key={window.window} window={window} />)}
        </ul>
      )}
    </li>
  );
}

function RunnerQuotaWidget({ settings }: WidgetViewProps<Record<string, unknown>>) {
  const { t } = useTranslation("dashboardEdit", { keyPrefix: "runnerQuota" });
  const { allowed, deny } = useContext(RunnerQuotaAccess);
  const result = useCurrentQuota(allowed, settings?.auto_refresh !== false);
  const denied = result.state === "error" && result.error instanceof ApiRequestError && result.error.status === 403;
  useEffect(() => {
    if (denied) deny();
  }, [denied, deny]);
  if (!allowed || denied) return null;

  const now = Date.now();
  return (
    <Card className="min-w-0" data-testid="runner-quota-widget">
      <CardHeader className="px-4 pb-0 pt-3">
        <CardTitle className="text-base">{widgetTitle(settings ?? {}, t("title"))}</CardTitle>
      </CardHeader>
      <CardContent className="@container min-w-0 px-4 pb-3 pt-1.5">
        {result.state === "loading" && <WidgetSkeleton />}
        {result.state === "error" && <WidgetError error={new Error(t("loadError"))} retry={result.retry} />}
        {result.state === "ready" && (result.value.pools.length ? (
          <ul className="divide-y divide-border" aria-label={t("title")}>
            {result.value.pools.map((pool) => <PoolRow key={pool.pool} pool={pool} now={now} />)}
          </ul>
        ) : <WidgetEmpty icon={Gauge} message={t("empty")} />)}
      </CardContent>
    </Card>
  );
}

export const views = { [RUNNER_QUOTA_WIDGET]: RunnerQuotaWidget };
