import { useEffect, useState } from "react";
import { api } from "@/lib/api";
import type { AuthConfig, SSOProvider } from "@/types";

export interface UseAuthConfigReturn {
  // Whether new users may currently self-register. Defaults to true while the
  // request is in flight or if it fails — fail-open on the UI so a transient
  // network hiccup never hides the register link on an instance that is
  // actually open. The backend is the real gate either way (POST
  // /auth/register enforces this independently of what the link shows).
  registrationEnabled: boolean;
  passwordAuthEnabled: boolean;
  // Fail-closed while loading, on error, or when omitted: only an explicit
  // `allow_workspace_create: true` from /api/v1/auth/config enables workspace
  // creation for non-InstanceAdmin users.
  allowWorkspaceCreate: boolean;
  allowWorkspaceDelete: boolean;
  ssoProviders: SSOProvider[];
  loading: boolean;
  error: Error | null;
}

interface AuthConfigState {
  config: AuthConfig | null;
  loading: boolean;
  error: Error | null;
}

const INITIAL_STATE: AuthConfigState = {
  config: null,
  loading: true,
  error: null,
};

export function useAuthConfig(param?: "next" | "invite", value?: string): UseAuthConfigReturn {
  const [state, setState] = useState<AuthConfigState>(INITIAL_STATE);

  useEffect(() => {
    let cancelled = false;
    setState(INITIAL_STATE);

    api<AuthConfig>("/api/v1/auth/config", { noAuth: true })
      .then(async (config) => {
        if (!Array.isArray(config.sso_providers)) return { ...config, sso_providers: [] };
        if (!config.sso_providers.length) return config;
        const { ssoLinks } = await import("./sso-links");
        return { ...config, sso_providers: ssoLinks(config.sso_providers, param, value) };
      })
      .then((result) => {
        if (!cancelled) {
          setState({ config: result, loading: false, error: null });
        }
      })
      .catch((err: unknown) => {
        if (!cancelled) {
          const error = err instanceof Error ? err : new Error(String(err));
          setState({ config: null, loading: false, error });
        }
      });

    return () => {
      cancelled = true;
    };
  }, [param, value]);

  const { config, loading, error } = state;

  return {
    registrationEnabled: config?.registration_enabled ?? true,
    passwordAuthEnabled: config?.password_auth_enabled ?? true,
    allowWorkspaceCreate: config?.allow_workspace_create === true,
    allowWorkspaceDelete: config?.allow_workspace_delete ?? true,
    ssoProviders: config?.sso_providers ?? [],
    loading,
    error,
  };
}
