import { useEffect, useRef, useState } from "react";
import { api } from "@/lib/api";

interface TeamRelayIntegration {
  type: string;
  enabled: boolean;
}

export function useProjectTrIntegration(projId: string | undefined) {
  const [enabled, setEnabled] = useState(false);
  const [isLoading, setIsLoading] = useState(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (!projId) {
      setEnabled(false);
      return;
    }
    setIsLoading(true);
    // The collection represents an unconfigured integration with an empty
    // list. Probing the optional singleton produces a browser console 404.
    api<{ integrations: TeamRelayIntegration[] }>(`/api/v1/projects/${projId}/integrations`)
      .then((data) => {
        if (mountedRef.current) {
          setEnabled(data.integrations.some((integration) => integration.type === "team_relay" && integration.enabled));
        }
      })
      .catch(() => {
        if (mountedRef.current) setEnabled(false);
      })
      .finally(() => {
        if (mountedRef.current) setIsLoading(false);
      });
  }, [projId]);

  return { enabled, isLoading };
}
