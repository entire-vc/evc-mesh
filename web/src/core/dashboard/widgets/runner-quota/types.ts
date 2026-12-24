export interface QuotaWindow {
  window: string;
  unit: string;
  used_fraction: number | null;
  remaining: number | null;
  status: "available" | "exhausted" | "unknown" | "auth_error" | "network_error";
  observed_at: string;
  reset_at: string | null;
  stale: boolean;
  error_kind: string | null;
}

export interface QuotaPool {
  pool: string;
  provider: string;
  windows: QuotaWindow[];
}
