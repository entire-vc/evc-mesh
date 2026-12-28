import { useEffect } from "react";
import { useAuthStore } from "@/stores/auth";
import { readCachedDefaultLocale, resolveLanguage, type LanguageCode } from "./config";
import { browserLanguages, setLanguage } from "./index";

/**
 * Keeps the UI language equal to users.locale once the person is known; with
 * no user (before login, after logout) the instance default locale wins over
 * the browser language. Switching is live: no reload.
 */
export function useLanguageSync(): void {
  const locale = useAuthStore((s) => s.user?.locale);
  const isLoading = useAuthStore((s) => s.isLoading);

  useEffect(() => {
    if (isLoading && !locale) return;
    const apply = (inst?: LanguageCode | null) =>
      void setLanguage(resolveLanguage(locale, browserLanguages(), inst));
    if (locale) {
      apply();
      return;
    }
    apply(readCachedDefaultLocale());
    let active = true;
    let unsub: (() => void) | undefined;
    void import("@/lib/runtime-config").then((m) => {
      if (active) unsub = m.watchInstanceLocale(apply);
    });
    return () => {
      active = false;
      unsub?.();
    };
  }, [isLoading, locale]);
}
