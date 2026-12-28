import { useEffect, useState } from "react";
import { api } from "@/lib/api";
import {
  DEFAULT_LANGUAGE,
  DEFAULT_LOCALE_STORAGE_KEY,
  normalizeLanguage,
  readCachedDefaultLocale,
  type LanguageCode,
} from "@/i18n/config";
import type { AuthConfig } from "@/types";

export type LocalizedLabel = string | { en?: string; ru?: string };

export interface QuotaCtaRuntimeConfig {
  pilotUrl?: string;
  pilotLabel?: LocalizedLabel;
  waitlistUrl?: string;
  waitlistLabel?: LocalizedLabel;
  pilot?: { url?: string; label?: LocalizedLabel };
  waitlist?: { url?: string; label?: LocalizedLabel };
}

export interface QuotaRuntimeConfig {
  pilotUrl: string | null;
  pilotLabel: LocalizedLabel | null;
  waitlistUrl: string | null;
  waitlistLabel: LocalizedLabel | null;
}

export interface BrandingRuntimeConfig {
  title?: string;
  faviconUrl?: string;
  appleTouchIconUrl?: string;
  logoUrl?: string;
}

export interface BrandingConfig {
  title: string | null;
  faviconUrl: string | null;
  appleTouchIconUrl: string | null;
  logoUrl: string | null;
}

export interface ProfilePortalRuntimeConfig {
  url: string;
  title: LocalizedLabel;
  description?: LocalizedLabel;
  ctaLabel?: LocalizedLabel;
  iconUrl?: string;
}

export interface ProfilePortalConfig {
  url: string;
  title: LocalizedLabel | null;
  description: LocalizedLabel | null;
  ctaLabel: LocalizedLabel | null;
  iconUrl: string | null;
}

export interface RawRuntimeConfig {
  defaultLocale?: string;
  branding?: BrandingRuntimeConfig;
  profilePortal?: ProfilePortalRuntimeConfig;
  quota?: QuotaCtaRuntimeConfig;
}

export interface RuntimeConfig {
  defaultLocale: LanguageCode | null;
  branding: BrandingConfig | null;
  profilePortal: ProfilePortalConfig | null;
  quota: QuotaRuntimeConfig;
}

declare global {
  interface Window {
    __MESH_QUOTA_CONFIG__?: QuotaCtaRuntimeConfig;
  }
}

const CTRL = /[\u0000-\u001f\u007f]/;
const str = (v: unknown) => (typeof v === "string" ? v.trim() : "");
const asObj = (v: unknown) => (v && typeof v === "object" ? (v as Record<string, unknown>) : null);

function parseUrl(raw: unknown, asset: boolean): string | null {
  const s = str(raw);
  if (!s || CTRL.test(s)) return null;
  if (asset && s.startsWith("/")) return s.startsWith("//") || s.startsWith("/\\") ? null : s;
  try {
    const u = new URL(s);
    return u.protocol === "https:" || (!asset && u.protocol === "http:") ? u.toString() : null;
  } catch {
    return null;
  }
}

/** Allows only http: / https: external URLs. */
export const sanitizeExternalUrl = (raw: unknown): string | null => parseUrl(raw, false);

/** Allows only safe root-relative paths (`/...`, not `//` or `/\`) or `https:` URLs. */
export const sanitizeAssetUrl = (raw: unknown): string | null => parseUrl(raw, true);

export function resolveLocalizedLabel(label: LocalizedLabel | null | undefined, lang = "en"): string | null {
  if (!label) return null;
  if (typeof label === "string") return str(label) || null;
  return str(lang.toLowerCase().startsWith("ru") ? (label.ru ?? label.en) : (label.en ?? label.ru)) || null;
}

function normLabel(raw: unknown): LocalizedLabel | null {
  if (typeof raw === "string") return str(raw) || null;
  const o = asObj(raw);
  if (!o) return null;
  const en = str(o.en);
  const ru = str(o.ru);
  return en || ru ? { ...(en && { en }), ...(ru && { ru }) } : null;
}

function normQuota(raw?: QuotaCtaRuntimeConfig, fb?: QuotaRuntimeConfig): QuotaRuntimeConfig {
  return {
    pilotUrl: sanitizeExternalUrl(raw?.pilotUrl ?? raw?.pilot?.url) ?? fb?.pilotUrl ?? null,
    pilotLabel: normLabel(raw?.pilotLabel ?? raw?.pilot?.label) ?? fb?.pilotLabel ?? null,
    waitlistUrl: sanitizeExternalUrl(raw?.waitlistUrl ?? raw?.waitlist?.url) ?? fb?.waitlistUrl ?? null,
    waitlistLabel: normLabel(raw?.waitlistLabel ?? raw?.waitlist?.label) ?? fb?.waitlistLabel ?? null,
  };
}

function normConfig(raw: unknown): RuntimeConfig {
  const o = asObj(raw) as RawRuntimeConfig | null;
  const b = asObj(o?.branding);
  const branding: BrandingConfig | null = b
    ? {
        title: str(b.title) || null,
        faviconUrl: sanitizeAssetUrl(b.faviconUrl),
        appleTouchIconUrl: sanitizeAssetUrl(b.appleTouchIconUrl),
        logoUrl: sanitizeAssetUrl(b.logoUrl),
      }
    : null;
  const p = asObj(o?.profilePortal);
  const url = p && sanitizeExternalUrl(p.url);
  return {
    defaultLocale: normalizeLanguage(o?.defaultLocale),
    branding: branding && Object.values(branding).some(Boolean) ? branding : null,
    profilePortal: url
      ? {
          url,
          title: normLabel(p.title),
          description: normLabel(p.description),
          ctaLabel: normLabel(p.ctaLabel),
          iconUrl: sanitizeAssetUrl(p.iconUrl),
        }
      : null,
    quota: normQuota(typeof window !== "undefined" ? window.__MESH_QUOTA_CONFIG__ : undefined, normQuota(o?.quota)),
  };
}

let cachedPromise: Promise<RuntimeConfig> | null = null;
let cached: RuntimeConfig = { ...normConfig(null), defaultLocale: readCachedDefaultLocale() };
let authLocale: LanguageCode | null = null;
let authPromise: Promise<unknown> | null = null;
const localeListeners = new Set<(l: LanguageCode | null) => void>();

const notifyLocale = () => {
  const v = cached.defaultLocale ?? authLocale;
  localeListeners.forEach((l) => l(v));
};

export function loadRuntimeConfig(): Promise<RuntimeConfig> {
  if (!cachedPromise) {
    cachedPromise = fetch("/config.json", { cache: "no-store" })
      .then(async (r) => (r.ok ? { ok: true, json: await r.json() } : { ok: false, json: null }))
      .catch(() => ({ ok: false, json: null }))
      .then(({ ok, json }) => {
        cached = normConfig(json);
        if (ok && typeof localStorage !== "undefined") {
          try {
            if (cached.defaultLocale) localStorage.setItem(DEFAULT_LOCALE_STORAGE_KEY, cached.defaultLocale);
            else localStorage.removeItem(DEFAULT_LOCALE_STORAGE_KEY);
          } catch {
            // ignore storage errors
          }
        }
        notifyLocale();
        return cached;
      });
  }
  return cachedPromise;
}

export function useRuntimeConfig(): RuntimeConfig {
  const [cfg, setCfg] = useState(cached);
  useEffect(() => {
    let active = true;
    void loadRuntimeConfig().then((c) => {
      if (active) setCfg(c);
    });
    return () => {
      active = false;
    };
  }, []);
  return cfg;
}

export function watchInstanceLocale(listener: (locale: LanguageCode | null) => void): () => void {
  localeListeners.add(listener);
  listener(cached.defaultLocale ?? authLocale);
  void loadRuntimeConfig().then((cfg) => {
    if (cfg.defaultLocale || authPromise) return;
    authPromise = api<AuthConfig>("/api/v1/auth/config", { noAuth: true })
      .then((c) => {
        const raw = normalizeLanguage(c?.default_locale);
        // Backend always sends "en" when MESH_DEFAULT_LOCALE is unset; only a
        // non-default auth/config locale overrides browserLanguages when
        // /config.json did not explicitly configure defaultLocale.
        const next = raw && raw !== DEFAULT_LANGUAGE ? raw : null;
        if (next !== authLocale) {
          authLocale = next;
          notifyLocale();
        }
      })
      .catch(() => undefined);
  });
  return () => localeListeners.delete(listener);
}

export function resetRuntimeConfigForTests(): void {
  cachedPromise = null;
  cached = normConfig(null);
  authLocale = null;
  authPromise = null;
  notifyLocale();
}
