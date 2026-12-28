import { useAuthStore } from "@/stores/auth";

/** The instance administrator is not the workspace admin: read from GET /api/v1/auth/me. */
export function useIsInstanceAdmin(): boolean {
  return useAuthStore((s) => s.user?.is_instance_admin === true);
}
