import { useAnalyticsRead } from "@/core/agent-usage/data";
import type { QuotaPool } from "./types";

export function useCurrentQuota(enabled: boolean, autoRefresh: boolean) {
  return useAnalyticsRead<{ pools: QuotaPool[] }>(enabled ? "/quota/current" : null, false, autoRefresh);
}
