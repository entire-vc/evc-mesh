import type { ApiError, RefreshResponse } from "@/types";
import { miscT } from "@/lib/misc-t";
import { currentLanguage } from "@/i18n";
import { useQuotaExceededStore } from "@/stores/quota-exceeded";

const BASE_URL = import.meta.env.VITE_API_URL || "";

// The access token lives ONLY here — a module-scoped variable, gone the
// instant the tab reloads or closes. It is never written to localStorage,
// sessionStorage, or a cookie: an XSS payload or a malicious extension can
// still read process memory, but it can no longer walk out with a token that
// survives the page it stole it from.
let accessToken: string | null = null;
let refreshPromise: Promise<string> | null = null;

// One-time migration: earlier versions of this app kept both tokens in
// localStorage. Strip them unconditionally on every load so an upgraded
// browser doesn't keep sitting on exactly the value this rewrite exists to
// stop exposing — this runs regardless of whether the user is logged in.
try {
  localStorage.removeItem("access_token");
  localStorage.removeItem("refresh_token");
} catch {
  // localStorage can throw in locked-down contexts (private browsing in some
  // older engines, disabled storage). Nothing to clean up if it's unusable.
}

export function setAccessToken(access: string) {
  accessToken = access;
}

export function clearAccessToken() {
  accessToken = null;
}

// Best-effort clear of any non-httpOnly session cookies left by a previous
// Mesh/Casdoor instance. Cannot touch httpOnly cookies — those expire naturally.
// (The current refresh_token cookie IS httpOnly and is not, and cannot be,
// touched here — only the server can clear it, via POST /auth/logout.)
export function clearSessionCookies() {
  const cookiesToClear = ["mesh_session", "casdoor_session", "session"];
  for (const name of cookiesToClear) {
    document.cookie = `${name}=; max-age=0; path=/; SameSite=Lax`;
    document.cookie = `${name}=; max-age=0; path=/; domain=${location.hostname}; SameSite=Lax`;
  }
}

export function getAccessToken(): string | null {
  return accessToken;
}

// The refresh endpoint reads the token from an httpOnly cookie the browser
// attaches automatically — nothing to send here but the request itself.
// credentials: "include" is what makes the browser both attach that cookie
// and store the rotated one the response sets.
//
// A 5xx or a dropped connection is retried, a 4xx never is. The server may
// have revoked the presented token before failing to mint its successor
// (prod 27.10: a rotation's writes ran past their 5s deadline and answered
// 500), and the cookie the browser still holds is exactly that revoked one.
// The server forgives that replay inside its grace window (10s by default),
// so two retries half a second apart stay well inside it; giving up on the
// first 5xx turned a transient DB stall into a logout.
async function refreshOnce(retries = 2): Promise<string> {
  const res = await fetch(`${BASE_URL}/api/v1/auth/refresh`, {
    method: "POST",
    credentials: "include",
  }).catch((err: unknown) => {
    if (!retries) throw err;
  });
  if (retries && !(res && res.status < 500)) {
    await new Promise(resolve => setTimeout(resolve, 500));
    return refreshOnce(retries - 1);
  }

  if (!res?.ok) {
    accessToken = null;
    throw new ApiRequestError(miscT("errors.sessionExpired", "Session expired"), "UNAUTHORIZED", 401);
  }

  const data = (await res.json()) as RefreshResponse;
  accessToken = data.tokens.access_token;
  return accessToken;
}

// Refresh tokens rotate one-shot: the server revokes the presented token the
// instant it issues a new one, and reuse of a revoked token kills every
// session for the user. With the access token now living only in tab memory,
// every tab hits this on load — open two tabs at once and both would race to
// present the SAME cookie-borne token before either's response updates it,
// tripping that theft detector on ordinary use, not an attack.
//
// navigator.locks serializes the actual network call across every tab of
// this origin (it is a browser-wide lock manager, not a per-tab one): only
// one tab is ever mid-refresh at a time, so by the time a waiting tab's
// fetch goes out, the cookie the browser attaches is already the winner's
// rotated one, not the stale value another tab is mid-rotating. Browsers
// without the Web Locks API (very old Safari/Firefox) fall back to an
// unserialized call — rarer race, not a security hole, since the theft
// detector still just costs the pair of tabs a re-login rather than silently
// misbehaving.
async function refreshAccessToken(): Promise<string> {
  if (typeof navigator !== "undefined" && navigator.locks) {
    return navigator.locks.request("mesh-auth-refresh", () => refreshOnce());
  }
  return refreshOnce();
}

// Called once at app startup (see useAuthStore.initialize) to silently trade
// the httpOnly refresh cookie for an access token, before the app knows
// whether the visitor is logged in at all. A missing/expired/absent cookie
// throws the same UNAUTHORIZED as any other failed refresh — the caller
// treats that as "not logged in", not as an error to surface.
export async function bootstrapSession(): Promise<string> {
  return refreshAccessToken();
}

export class ApiRequestError extends Error {
  code: string;
  status: number;
  details?: Record<string, string>;
  // Stable machine-readable error identifier (server catalog,
  // pkg/apierror/catalog.go); the interface translates by it.
  errorCode?: string;
  context?: Record<string, unknown>;

  constructor(
    message: string,
    code: string,
    status: number,
    details?: Record<string, string>,
    errorCode?: string,
    context?: Record<string, unknown>,
  ) {
    super(message);
    this.name = "ApiRequestError";
    this.code = code;
    this.status = status;
    this.details = details;
    this.errorCode = errorCode;
    this.context = context;
  }
}

// The stable code of an error body: `error_code` (apierror), else a string
// `code` (ad-hoc responses such as cas_conflict), else a snake_case `error`
// (list_revision_stale). A numeric `code` is just the HTTP status.
export function serverErrorCode(body: ApiError): string | undefined {
  if (typeof body.error_code === "string" && body.error_code) return body.error_code;
  if (typeof body.code === "string" && /^[a-z][a-z0-9_]*$/.test(body.code)) return body.code;
  if (typeof body.error === "string" && /^[a-z][a-z0-9_]*$/.test(body.error)) return body.error;
  return undefined;
}

interface RequestOptions {
  signal?: AbortSignal;
  method?: string;
  body?: unknown;
  params?: Record<string, string | number | undefined>;
  noAuth?: boolean;
  // Send/receive cookies on an otherwise-noAuth request — needed by the
  // endpoints that set or must present the httpOnly refresh cookie (login,
  // register, invite-accept) while still not sending a Bearer token.
  withCredentials?: boolean;
  // fetch's HTTP-cache mode. "no-cache" makes the browser revalidate even an
  // entry it still holds as fresh — for reads a live event or a write just
  // made stale (e.g. unseen mention counts after a mention frame or a seen).
  cache?: RequestCache;
}

// api() always owns JSON-encoding the body. A caller that pre-stringifies (as
// notification.ts once did) would otherwise get double-encoded: this guards
// against that recurring, since a pre-stringified body silently becomes a
// JSON string of a JSON string that the server can't bind into a struct.
//
// FormData is the one exception, and it is the reason file uploads used to be
// written as a raw fetch alongside this helper instead of through it: a
// multipart body must reach fetch untouched, and its Content-Type must be left
// for the browser to generate — it carries the boundary, which only the browser
// knows. Handling that here rather than in each uploader is what lets an upload
// inherit the 401 refresh-and-replay below. A raw fetch cannot, which made an
// upload the one action in the app that a lapsed 15-minute access token killed
// outright while everything else silently recovered.
function serializeBody(body: unknown): BodyInit | undefined {
  if (body === undefined) return undefined;
  if (body instanceof FormData) return body;
  return typeof body === "string" ? body : JSON.stringify(body);
}

export async function api<T>(
  path: string,
  options: RequestOptions = {},
): Promise<T> {
  const { method = "GET", body, params, noAuth = false, withCredentials = false, signal, cache } = options;

  let url = `${BASE_URL}${path}`;
  if (params) {
    const searchParams = new URLSearchParams();
    for (const [key, value] of Object.entries(params)) {
      if (value !== undefined) {
        searchParams.set(key, String(value));
      }
    }
    const qs = searchParams.toString();
    if (qs) url += `?${qs}`;
  }

  // The server localizes manifest text by the UI language, not the browser's.
  const headers: Record<string, string> = { "Accept-Language": currentLanguage() };
  if (!(body instanceof FormData)) {
    headers["Content-Type"] = "application/json";
  }

  if (!noAuth && accessToken) {
    headers["Authorization"] = `Bearer ${accessToken}`;
  }

  // Plain noAuth requests (e.g. GET /auth/config, GET /invites/:token) must
  // not send session cookies — stale cookies from a previous instance can
  // cause the server to reject the request with a non-JSON error body (e.g.
  // 431 Too Large), which then surfaces as "An unexpected error occurred"
  // instead of a clean login form. withCredentials opts a specific noAuth
  // request back in when it needs to set/read the refresh cookie.
  const credentials: RequestCredentials = withCredentials
    ? "include"
    : noAuth
      ? "omit"
      : "same-origin";

  let res = await fetch(url, {
    ...(signal ? { signal } : {}),
    ...(cache ? { cache } : {}),
    method,
    headers,
    body: serializeBody(body),
    credentials,
  });

  // Auto-refresh on 401
  if (res.status === 401 && !noAuth) {
    if (!refreshPromise) {
      refreshPromise = refreshAccessToken().finally(() => {
        refreshPromise = null;
      });
    }

    try {
      const newToken = await refreshPromise;
      signal?.throwIfAborted();
      headers["Authorization"] = `Bearer ${newToken}`;
      res = await fetch(url, {
        ...(signal ? { signal } : {}),
        ...(cache ? { cache } : {}),
        method,
        headers,
        body: serializeBody(body),
        credentials: "same-origin",
      });
    } catch (err) {
      if (signal?.aborted) throw err;
      accessToken = null;
      window.location.href = "/login";
      throw new ApiRequestError(miscT("errors.sessionExpired", "Session expired"), "UNAUTHORIZED", 401);
    }
  }

  if (res.status === 204) {
    return undefined as T;
  }

  // Guard against non-JSON error bodies (e.g. Caddy/Go 431, plain-text 500).
  // Without this, res.json() throws a SyntaxError which is not an
  // ApiRequestError and surfaces as "An unexpected error occurred".
  let data: unknown;
  try {
    data = await res.json();
  } catch {
    throw new ApiRequestError(
      res.status === 431
        ? miscT(
            "errors.sessionTooLarge",
            "Your browser is sending a large saved session that was rejected. Please clear this site's cookies and try again.",
          )
        : miscT("errors.serverError", "Server error ({{status}})", { status: res.status }),
      "SERVER_ERROR",
      res.status,
    );
  }

  if (!res.ok) {
    const err = data as ApiError;
    const errorCode = serverErrorCode(err);
    const message = err.message || err.error || miscT("errors.requestFailed", "Request failed");
    if (res.status === 402 && errorCode === "quota_exceeded") {
      useQuotaExceededStore.getState().show({ rawContext: err.context, message });
    }
    throw new ApiRequestError(
      message,
      String(err.code || "UNKNOWN"),
      res.status,
      err.validation || err.details,
      errorCode,
      err.context,
    );
  }

  return data as T;
}

// apiBlob fetches a same-origin BINARY response — currently the document
// export endpoint, the first in this app to stream bytes directly from our
// own backend rather than handing back a presigned URL for an unauthenticated
// follow-up fetch (see handleDownload in artifact-list.tsx for that other
// shape). api<T>() can't be reused as-is: it unconditionally calls
// res.json(), which would throw on a PDF/DOCX/zip body. This mirrors api()'s
// auth header and 401-refresh-and-replay instead of dropping them — the same
// reasoning serializeBody's own comment gives for why file uploads needed
// the same treatment rather than a bare, unauthenticated fetch.
export async function apiBlob(
  path: string,
  params?: Record<string, string | number | undefined>,
): Promise<{ blob: Blob; filename: string }> {
  let url = `${BASE_URL}${path}`;
  if (params) {
    const searchParams = new URLSearchParams();
    for (const [key, value] of Object.entries(params)) {
      if (value !== undefined) {
        searchParams.set(key, String(value));
      }
    }
    const qs = searchParams.toString();
    if (qs) url += `?${qs}`;
  }

  const doFetch = (token: string | null) => {
    const headers: Record<string, string> = {};
    if (token) headers["Authorization"] = `Bearer ${token}`;
    return fetch(url, { headers, credentials: "same-origin" });
  };

  let res = await doFetch(accessToken);

  if (res.status === 401) {
    if (!refreshPromise) {
      refreshPromise = refreshAccessToken().finally(() => {
        refreshPromise = null;
      });
    }
    try {
      const newToken = await refreshPromise;
      res = await doFetch(newToken);
    } catch {
      accessToken = null;
      window.location.href = "/login";
      throw new ApiRequestError(miscT("errors.sessionExpired", "Session expired"), "UNAUTHORIZED", 401);
    }
  }

  if (!res.ok) {
    // The export endpoint's error responses are JSON (apierror), same shape
    // api()'s own error handling above already expects.
    let data: unknown;
    try {
      data = await res.json();
    } catch {
      throw new ApiRequestError(
        miscT("errors.serverError", "Server error ({{status}})", { status: res.status }),
        "SERVER_ERROR",
        res.status,
      );
    }
    const err = data as ApiError;
    throw new ApiRequestError(
      err.message || err.error || miscT("errors.requestFailed", "Request failed"),
      String(err.code || "UNKNOWN"),
      res.status,
      err.validation || err.details,
      serverErrorCode(err),
    );
  }

  // The server always sets this (document_export_handler.go) with a quoted
  // filename — parsed here rather than trusting the caller to separately
  // reconstruct it, so the downloaded file's name can never drift from what
  // the server actually decided (slug + date, per format-specific extension).
  const disposition = res.headers.get("Content-Disposition") || "";
  const match = /filename="([^"]+)"/.exec(disposition);
  const filename = match?.[1] ?? "download";

  return { blob: await res.blob(), filename };
}

export async function getMentionables(
  workspaceId: string,
  query: string,
): Promise<import("@/types").Mentionable[]> {
  return api<import("@/types").Mentionable[]>(
    `/api/v1/workspaces/${workspaceId}/mentionables`,
    { params: { q: query, limit: 20 } },
  );
}

// total_cost / tokens_in / tokens_out are the sum of the KNOWN figures: null when no session
// has a known figure (never 0). *_incomplete is true when some session's figure is unknown.
export interface TaskCostSummary {
  total_cost: number | null;
  tokens_in: number | null;
  tokens_out: number | null;
  cost_incomplete?: boolean;
  tokens_in_incomplete?: boolean;
  tokens_out_incomplete?: boolean;
  session_count: number;
  rework_count: number;
  quality_flag: "golden" | "rework" | "multi-turn" | "unknown";
}

export async function getTaskCostSummary(
  taskId: string,
): Promise<TaskCostSummary> {
  return api<TaskCostSummary>(`/api/v1/tasks/${taskId}/cost-summary`);
}

// --- human_gate decisions ---------------------------------------------

/**
 * Body for POST /api/v1/tasks/:task_id/human-gate-decisions. Mirrors
 * internal/handler/human_gate_decision_handler.go's recordDecisionRequest —
 * this is the ONLY legitimate way to clear human_gate from the web app; a
 * raw PATCH {human_gate:false} 403s for every caller (task #295), by design.
 */
export interface RecordHumanGateDecisionRequest {
  /** The live marker comment this decision answers. Required unless
   * canonical_key is set (server-side XOR — see validateDecisionInput). */
  question_ref?: string;
  canonical_key?: string;
  /** Must equal the authenticated user's own id when provenance="direct" —
   * the handler 403s otherwise (provenance=direct is unforgeable by
   * construction: it requires the caller's own authenticated user id). */
  decided_by: string;
  provenance: "direct" | "bridged" | "attested";
  channel: "mesh" | "telegram" | "chat" | "voice" | "in-person";
  quote?: string;
}

export interface HumanGateDecision {
  id: string;
  task_id: string;
  question_ref?: string | null;
  canonical_key?: string | null;
  decided_by: string;
  provenance?: string | null;
  channel?: string | null;
  quote?: string | null;
  recorded_by?: string | null;
  created_at: string;
}

export async function recordHumanGateDecision(
  taskId: string,
  body: RecordHumanGateDecisionRequest,
): Promise<HumanGateDecision> {
  return api<HumanGateDecision>(`/api/v1/tasks/${taskId}/human-gate-decisions`, {
    method: "POST",
    body,
  });
}

/**
 * DELETE /api/v1/tasks/:task_id/human-gate — the release door for a gate that
 * carries no marker comment (armed via POST /human-gate, so there is no
 * question_ref for recordHumanGateDecision to point at). The server reports
 * this door as human_gate_info.clear_path === "clear_endpoint". Users may
 * always clear; the handler (ClearHumanGate) is what enforces who else may.
 */
export async function clearHumanGate(taskId: string): Promise<unknown> {
  return api<unknown>(`/api/v1/tasks/${taskId}/human-gate`, {
    method: "DELETE",
  });
}
