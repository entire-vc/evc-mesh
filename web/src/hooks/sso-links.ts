import type { SSOProvider } from "@/types";

function safeSSOURL(raw: string): string | null {
  const url = raw.trim();
  // A browser can strip control characters before resolving a relative URL.
  // eslint-disable-next-line no-control-regex
  if (url.startsWith("/") && !url.startsWith("//") && !/[\\\x00-\x1f\x7f]/.test(url)) {
    return url;
  }
  try {
    const parsed = new URL(url);
    return parsed.protocol === "https:" ? parsed.href : null;
  } catch {
    return null;
  }
}

export function ssoLinks(providers: SSOProvider[], param?: "next" | "invite", value?: string) {
  const links: SSOProvider[] = [];
  for (const provider of providers) {
    if (typeof provider?.login_url !== "string") continue;
    const url = safeSSOURL(provider.login_url);
    if (!url) continue;
    const sep = url.includes("?") ? "&" : "?";
    const login_url = param && value ? `${url}${sep}${param}=${encodeURIComponent(value)}` : url;
    links.push({ ...provider, login_url });
  }
  return links;
}
