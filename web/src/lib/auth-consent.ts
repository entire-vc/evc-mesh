import i18n from "@/i18n";

// Bidi controls and zero-width/format characters let a name or host render as
// something it is not. Strip these before a client name goes on a trust screen.
// eslint-disable-next-line no-misleading-character-class
const INVISIBLE_CHARS = /[\u200B-\u200F\u202A-\u202E\u2060-\u2064\u2066-\u2069\uFEFF]/g;

/** A 401 that means "your session is gone", as opposed to a 401 the server
 *  sends for a bad request (e.g. an unknown client_id answers 401 invalid_client).
 *  api() marks the first kind itself: it only throws code=UNAUTHORIZED after
 *  its refresh attempt failed. */
export function isSessionExpired(err: unknown): boolean {
  const e = err as { status?: number; code?: string } | null;
  return e?.status === 401 && e?.code === "UNAUTHORIZED";
}

export function sanitizeDisplayText(text: string): string {
  return text.replace(INVISIBLE_CHARS, "").trim();
}

export function displayClientName(name: string): string {
  return sanitizeDisplayText(name) || i18n.t("integrations:oauthConsent.unnamedApp");
}
