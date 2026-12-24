import { createContext, useCallback, useContext, useEffect, useState } from "react";
import { useAuthStore } from "@/stores/auth";
import { useWorkspaceStore } from "@/stores/workspace";
import { RUNNER_QUOTA_WIDGET } from "./widgets/runner-quota/id";

export const RunnerQuotaAccess = createContext({ allowed: false, deny: () => {} });

export function useRunnerQuotaAccess(enabled: boolean) {
  const viewer = useAuthStore((s) => s.user?.id);
  const workspace = useWorkspaceStore((s) => s.currentWorkspace?.id);
  const key = `${viewer ?? ""}@${workspace ?? ""}`;
  const [deniedKey, setDeniedKey] = useState<string>();
  const [grantedKey, setGrantedKey] = useState<string>();
  useEffect(() => {
    setGrantedKey(undefined);
    if (!enabled || !viewer || !workspace) return;
    let active = true;
    void import("@/core/agent-usage/data")
      .then(({ readWorkspaceQuotaCapability }) => active && readWorkspaceQuotaCapability(workspace, viewer))
      .then(
        (allowed) => { if (active && allowed) setGrantedKey(key); },
        () => {}, // The capability stays hidden when discovery fails.
      );
    return () => { active = false; };
  }, [enabled, key, viewer, workspace]);
  const deny = useCallback(() => setDeniedKey(key), [key]);
  return {
    allowed: enabled && deniedKey !== key && grantedKey === key,
    deny,
  };
}

export function useWidgetVisibility() {
  const { allowed } = useContext(RunnerQuotaAccess);
  return useCallback((type: string) => type !== RUNNER_QUOTA_WIDGET || allowed, [allowed]);
}
