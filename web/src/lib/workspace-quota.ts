export type QuotaResource =
  | "workspaces"
  | "users"
  | "agents"
  | "projects"
  | "total_projects"
  | "storage_bytes"
  | "tasks"
  | "docs"
  | "memories";

export interface WorkspaceQuotaUsage {
  users: number;
  pending_invites: number;
  agents: number;
  active_projects: number;
  total_projects: number;
  storage_bytes: number;
  tasks: number;
  docs: number;
  memories: number;
}

export interface WorkspaceQuotaLimits {
  max_users: number | null;
  max_agents: number | null;
  max_projects: number | null;
  max_total_projects: number | null;
  max_storage_bytes: number | null;
  max_tasks: number | null;
  max_docs: number | null;
  max_memories: number | null;
}

export interface WorkspaceLimitsSnapshot {
  workspace_id: string;
  plan_id: string;
  usage: WorkspaceQuotaUsage;
  limits: WorkspaceQuotaLimits;
  read_only_mode?: boolean;
  read_only_reason?: string | null;
  expires_at?: string | null;
  last_activity_at?: string | null;
  upgrade_url?: string;
}

export interface QuotaWarningSummary {
  resource: Exclude<QuotaResource, "workspaces">;
  current: number;
  limit: number;
  ratio: number;
  planId: string;
  upgradeUrl: string | null;
}

export interface QuotaExceededContext {
  resource: QuotaResource | string;
  current: number | null;
  limit: number | null;
  planId: string;
  upgradeUrl: string | null;
}

import {
  loadRuntimeConfig,
  resetRuntimeConfigForTests,
  resolveLocalizedLabel,
  sanitizeExternalUrl,
  type LocalizedLabel,
  type QuotaCtaRuntimeConfig,
  type QuotaRuntimeConfig,
} from "@/lib/runtime-config";

export { resolveLocalizedLabel, sanitizeExternalUrl };
export type { LocalizedLabel, QuotaCtaRuntimeConfig, QuotaRuntimeConfig };

export const QUOTA_WARNING_THRESHOLD = 0.8;

const str = (v: unknown) => (typeof v === "string" ? v.trim() : "");
const num = (v: unknown) => (typeof v === "number" && Number.isFinite(v) ? v : null);

export function selectHighestQuotaWarning(
  snapshot: WorkspaceLimitsSnapshot | null | undefined,
): QuotaWarningSummary | null {
  const u = snapshot?.usage;
  const l = snapshot?.limits;
  if (!u || !l) return null;

  const items: [Exclude<QuotaResource, "workspaces">, number, number | null | undefined][] = [
    ["agents", u.agents, l.max_agents],
    ["users", (u.users ?? 0) + (u.pending_invites ?? 0), l.max_users],
    ["projects", u.active_projects, l.max_projects],
    ["total_projects", u.total_projects, l.max_total_projects],
    ["storage_bytes", u.storage_bytes, l.max_storage_bytes],
    ["tasks", u.tasks, l.max_tasks],
    ["docs", u.docs, l.max_docs],
    ["memories", u.memories, l.max_memories],
  ];

  let best: QuotaWarningSummary | null = null;
  const planId = str(snapshot.plan_id);
  const upgradeUrl = sanitizeExternalUrl(snapshot.upgrade_url);

  for (const [resource, rawCur, rawLim] of items) {
    const limit = num(rawLim);
    if (!limit || limit <= 0) continue;
    const current = Math.max(0, num(rawCur) ?? 0);
    const ratio = current / limit;
    if (ratio >= QUOTA_WARNING_THRESHOLD && (!best || ratio > best.ratio)) {
      best = { resource, current, limit, ratio, planId, upgradeUrl };
    }
  }
  return best;
}

export function parseQuotaExceededContext(raw: unknown): QuotaExceededContext | null {
  if (!raw || typeof raw !== "object") return null;
  const o = raw as Record<string, unknown>;
  const resource = str(o.resource);
  const current = num(o.current);
  const limit = num(o.limit);
  const planId = str(o.plan_id);
  const upgradeUrl = sanitizeExternalUrl(o.upgrade_url);
  return !resource && current === null && limit === null && !planId && !upgradeUrl
    ? null
    : { resource, current, limit, planId, upgradeUrl };
}

const DEFAULT_UNITS = ["B", "KB", "MB", "GB", "TB"];

export function formatQuotaBytes(bytes: number, units: readonly string[] = DEFAULT_UNITS): string {
  const list = units.length ? units : DEFAULT_UNITS;
  let v = Math.max(0, bytes);
  let i = 0;
  while (v >= 1024 && i < list.length - 1) {
    v /= 1024;
    i += 1;
  }
  return `${i === 0 || v >= 10 ? Math.round(v) : Math.round(v * 10) / 10} ${list[i]}`;
}

export function loadQuotaRuntimeConfig(): Promise<QuotaRuntimeConfig> {
  return loadRuntimeConfig().then((cfg) => cfg.quota);
}

export function resetQuotaRuntimeConfigForTests(): void {
  resetRuntimeConfigForTests();
}
