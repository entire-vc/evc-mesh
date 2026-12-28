import { type FormEvent, lazy, Suspense, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { Navigate, Outlet, useLocation, useNavigate, useParams } from "react-router";
import { useTranslation } from "react-i18next";
import { APP_NAMESPACES } from "@/i18n";
import { cn } from "@/lib/cn";
import { useAuthStore } from "@/stores/auth";
import { useWorkspaceStore } from "@/stores/workspace";
import { useProjectStore } from "@/stores/project";
import { useTaskStore } from "@/stores/task";
import { useMemberStore } from "@/stores/member";
import { useWebSocketStore } from "@/stores/websocket";
import { useInstallPrompt } from "@/hooks/use-install-prompt";
import { useDynamicFavicon } from "@/hooks/use-dynamic-favicon";
import { useColorMode, useWorkspaceTheme } from "@/hooks/use-workspace-theme";
import { prefetchNextRouteOnIdle } from "@/lib/prefetch-next-route";
import { InstallPromptBanner } from "@/components/install-prompt";
import { Sidebar } from "./sidebar";
import { Header } from "./header";
import { useQuotaExceededStore } from "@/stores/quota-exceeded";

const QuotaExceededDialog = lazy(() => import("@/components/quota-exceeded-dialog"));
import { Skeleton } from "@/components/ui/skeleton";
import { AuthLoadingSkeleton } from "@/components/layout/auth-loading-skeleton";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { apiErrorMessage } from "@/lib/api-error";
import { AlertTriangle } from "lucide-react";
import {
  Card,
  CardContent,
  CardDescription,
  CardFooter,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";

export function AppLayout() {
  // Suspends until every namespace of the current language is loaded, so no
  // screen below renders a raw key (login only needs the bundled `common`).
  useTranslation([...APP_NAMESPACES]);
  const { isAuthenticated, isLoading: authLoading } = useAuthStore();
  const { wsSlug, projectSlug } = useParams();
  const {
    workspaces,
    currentWorkspace,
    fetchWorkspaces,
    setCurrentWorkspaceBySlug,
  } = useWorkspaceStore();
  const { projects, fetchProjects, setCurrentProjectBySlug, currentProject } =
    useProjectStore();
  const wsConnect = useWebSocketStore((s) => s.connect);
  const wsDisconnect = useWebSocketStore((s) => s.disconnect);

  const installPrompt = useInstallPrompt();
  const quotaOpen = useQuotaExceededStore((s) => s.open);
  useDynamicFavicon();
  useWorkspaceTheme(wsSlug, isAuthenticated);
  useColorMode(isAuthenticated);
  const [sidebarCollapsed, setSidebarCollapsed] = useState(
    () => window.innerWidth < 768,
  );
  const [initialized, setInitialized] = useState(false);

  // Sidebar state the user had before Docs forced it to icons — see the Docs
  // effect below. null means "nothing to restore".
  const preDocsCollapsed = useRef<boolean | null>(null);

  const toggleSidebar = useCallback(() => {
    // A manual toggle is an explicit preference and outranks the automatic
    // restore on leaving Docs.
    preDocsCollapsed.current = null;
    setSidebarCollapsed((prev) => !prev);
  }, []);

  // Fetch workspaces on mount
  useEffect(() => {
    if (isAuthenticated && workspaces.length === 0) {
      fetchWorkspaces().then(() => setInitialized(true));
    } else if (isAuthenticated) {
      setInitialized(true);
    }
  }, [isAuthenticated, workspaces.length, fetchWorkspaces]);

  // Warm the dashboard/board chunks once the shell is on screen. The login
  // submit does this too, but a reload with a live session never goes through
  // it — see prefetch-next-route.ts. Idempotent, kill-switchable.
  useEffect(() => {
    if (isAuthenticated && initialized) prefetchNextRouteOnIdle();
  }, [isAuthenticated, initialized]);

  // Resolve workspace slug. A slug that doesn't match any live workspace —
  // deleted (soft-delete renames its slug away), never
  // existed, or belongs to a workspace this account can't see — must not be
  // allowed to silently keep whatever workspace was current before this
  // navigation: without the reset below, clicking a stale bookmark/deep-link
  // while already inside a DIFFERENT live workspace left `currentWorkspace`
  // pointing at that unrelated workspace, and every page under this layout
  // (there is no other place `:wsSlug` gets resolved — see workspaceNotFound
  // below) would render that workspace's data under the dead slug's URL,
  // which is worse than a blank page.
  useEffect(() => {
    if (wsSlug && workspaces.length > 0) {
      const found = setCurrentWorkspaceBySlug(wsSlug);
      if (!found && currentWorkspace) {
        useWorkspaceStore.setState({ currentWorkspace: null });
      }
    }
    // currentWorkspace deliberately excluded: it's read only to decide
    // whether a clear is needed, and including it would re-run this effect
    // every time it changes as a RESULT of this same effect.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [wsSlug, workspaces, setCurrentWorkspaceBySlug]);

  // Render-time (not effect-time) source of truth for "this URL names a
  // workspace slug that isn't in the live list" — computed directly from
  // wsSlug/workspaces rather than waiting on the effect above, so there is
  // no one-frame window where a stale currentWorkspace's page renders under
  // the new, mismatched URL before the effect catches up.
  const workspaceNotFound =
    !!wsSlug &&
    workspaces.length > 0 &&
    !workspaces.some((w) => w.slug === wsSlug);

  // Fetch projects when workspace changes
  useEffect(() => {
    if (currentWorkspace) {
      fetchProjects(currentWorkspace.id);
    }
  }, [currentWorkspace, fetchProjects]);

  // The role behind every permission check (Can, Draggable, InlineEdit).
  const currentWorkspaceId = currentWorkspace?.id;
  useEffect(() => {
    if (!currentWorkspaceId) return;
    // The previous workspace's role must not govern this one while its own loads.
    useMemberStore.setState({ myRole: null, myRoleError: null, myRoleLoaded: false });
    void useMemberStore.getState().fetchMyRole(currentWorkspaceId);
  }, [currentWorkspaceId]);

  // Resolve project slug (re-runs when projects finish loading)
  useEffect(() => {
    if (projectSlug && projects.length > 0) {
      const found = setCurrentProjectBySlug(projectSlug);
      // An unknown slug must not keep the previous project current: the
      // project pages read currentProject, not the URL, and would draw that
      // other project's tasks under this URL.
      if (!found && currentProject) {
        useProjectStore.setState({ currentProject: null });
      }
    } else if (!projectSlug && currentProject) {
      // Clear current project when navigating away from a project route
      useProjectStore.setState({ currentProject: null });
    }
  }, [projectSlug, projects, setCurrentProjectBySlug, currentProject]);

  // The task list and statuses in their stores belong to the project that was
  // current. Once the project guard releases for the new one, the page's first
  // render would still show them until its own fetch starts — drop them when the
  // current project changes.
  const currentProjectId = currentProject?.id;
  const shownProjectId = useRef<string | undefined>(undefined);
  useLayoutEffect(() => {
    if (currentProjectId && shownProjectId.current && shownProjectId.current !== currentProjectId) {
      useTaskStore.setState({ tasks: [], tasksByStatus: {}, total: 0, hasMore: false,
        listProjectId: null, listComplete: false, listError: null, closedSlices: {} });
      useProjectStore.setState({ statuses: [] });
    }
    if (currentProjectId) shownProjectId.current = currentProjectId;
  }, [currentProjectId]);

  // Render-time guard, same idea as workspaceNotFound: the project pages (board,
  // list, calendar, timeline) read `currentProject` from the store, not the URL.
  // After a navigation Lab -> Keep the store still holds Lab until the effect
  // above runs, so for that window (or for good, if the effect loses a race with
  // fetchProjects) the Keep URL rendered Lab's tasks. While the store disagrees
  // with the URL, show a loader instead of the page. For an unknown slug the
  // effect above clears currentProject, which ends the loader and lets the
  // pages say "not found" — never with the previous project's data.
  const urlWorkspace = workspaces.find((w) => w.slug === wsSlug);
  const projectPending =
    !!projectSlug &&
    !!currentProject &&
    (currentProject.slug !== projectSlug ||
      // slugs are unique per workspace only: same slug, other workspace
      // (resolved from the URL, not currentWorkspace, which lags by an effect)
      (!!urlWorkspace &&
        !!currentProject.workspace_id &&
        currentProject.workspace_id !== urlWorkspace.id));

  // Initialize WebSocket connection when workspace is available.
  useEffect(() => {
    if (isAuthenticated && currentWorkspace?.slug) {
      wsConnect(currentWorkspace.slug);
    }

    return () => {
      if (!isAuthenticated) {
        wsDisconnect();
      }
    };
  }, [isAuthenticated, currentWorkspace?.slug, wsConnect, wsDisconnect]);

  // Auto-collapse sidebar on mobile viewport resize
  const location = useLocation();
  useEffect(() => {
    const mq = window.matchMedia("(max-width: 767px)");
    const handler = () => { if (mq.matches) setSidebarCollapsed(true); };
    mq.addEventListener("change", handler);
    return () => mq.removeEventListener("change", handler);
  }, []);

  // Docs brings its own document-tree column, so the project sidebar collapses
  // to icons on entry to avoid three competing columns, and is restored on
  // exit. Only route transitions act; if the user toggles the sidebar while in
  // Docs, toggleSidebar clears the memo and their choice sticks on the way out.
  // The trailing segment is optional because /docs/:docId is Docs too: without
  // it, opening a document counted as leaving Docs and the sidebar sprang back
  // to three columns on the first click in the tree.
  const isDocsRoute = /\/w\/[^/]+\/p\/[^/]+\/docs(\/[^/]+)?\/?$/.test(
    location.pathname,
  );
  const wasDocsRoute = useRef(false);
  useEffect(() => {
    if (isDocsRoute === wasDocsRoute.current) return;
    wasDocsRoute.current = isDocsRoute;
    if (isDocsRoute) {
      preDocsCollapsed.current = sidebarCollapsed;
      setSidebarCollapsed(true);
    } else if (preDocsCollapsed.current !== null) {
      setSidebarCollapsed(preDocsCollapsed.current);
      preDocsCollapsed.current = null;
    }
  }, [isDocsRoute, sidebarCollapsed]);

  const isProjectDeepLinkRoute = location.pathname.startsWith("/p/");
  const isDeepLinkRoute =
    location.pathname === "/me" ||
    location.pathname.startsWith("/t/") ||
    location.pathname.startsWith("/tasks/") ||
    location.pathname.startsWith("/d/") ||
    // An artifact's own page: the id resolves its workspace server-side, so it
    // must not bounce to the default workspace home before it loads.
    location.pathname.startsWith("/a/") ||
    isProjectDeepLinkRoute;

  // Close sidebar on route change (mobile)
  useEffect(() => {
    if (window.innerWidth < 768) setSidebarCollapsed(true);
  }, [location.pathname]);

  if (authLoading) {
    return <AuthLoadingSkeleton />;
  }

  if (!isAuthenticated) {
    // Preserve the requested path (including query and hash, e.g. /me#api-tokens)
    // so login can bounce back after sign-in.
    const path = location.pathname + location.search + location.hash;
    const to =
      path && path !== "/" && !path.startsWith("/login")
        ? `/login?redirect=${encodeURIComponent(path)}`
        : "/login";
    return <Navigate to={to} replace />;
  }

  // Show loading while fetching workspaces
  if (!initialized) {
    return <AuthLoadingSkeleton />;
  }

  // Redirect to the first workspace's home dashboard. Skip deep-link routes.
  if (!wsSlug && workspaces.length > 0 && !isDeepLinkRoute) {
    return <Navigate to={`/w/${workspaces[0]!.slug}/dashboard`} replace />;
  }

  // The project resolver must show its access/not-found state even when this
  // account cannot see any workspaces.
  if (workspaces.length === 0 && !isProjectDeepLinkRoute) {
    return <NoWorkspacesScreen />;
  }

  // URL names a workspace slug that isn't live (deleted, never existed, or
  // not accessible to this account) — explicit dead-end, not a blank shell
  // or a page silently rendering a different, still-current workspace.
  if (workspaceNotFound) {
    return <WorkspaceNotFoundScreen slug={wsSlug!} fallbackSlug={workspaces[0]!.slug} />;
  }

  return (
    // Print (§11.6 «печать»): the shell stops being a one-screen box with its own scroller, so the page flows
    // onto as many sheets as it needs; the sidebar, header and install banner are screen chrome and stay off paper.
    <div className="flex h-screen bg-background print:block print:h-auto">
      {/* Mobile backdrop */}
      {!sidebarCollapsed && (
        <div
          className="fixed inset-0 z-30 bg-black/40 md:hidden print:hidden"
          onClick={toggleSidebar}
          aria-hidden="true"
        />
      )}

      {/* Sidebar — fixed overlay on mobile, inline on desktop */}
      <div
        data-testid="app-sidebar"
        className={cn(
          "shrink-0 transition-all duration-200 print:hidden",
          // Mobile: fixed overlay
          "fixed inset-y-0 left-0 z-40 md:relative md:z-auto",
          sidebarCollapsed
            ? "-translate-x-full md:translate-x-0 md:w-12"
            : "translate-x-0 w-60",
        )}
      >
        <Sidebar collapsed={sidebarCollapsed} onToggle={toggleSidebar} />
      </div>

      <div className="flex flex-1 flex-col overflow-hidden print:block print:overflow-visible">
        <div className="contents print:hidden">
          <Header
            onToggleSidebar={toggleSidebar}
            installable={installPrompt.showDesktopButton}
            onInstall={installPrompt.promptInstall}
          />
        </div>
        <main className="flex-1 overflow-y-auto p-3 md:p-6 print:overflow-visible print:p-0">
          {projectPending ? (
            <div data-testid="project-switching" className="space-y-3" aria-busy="true">
              <Skeleton className="h-8 w-48" />
              <Skeleton className="h-64 w-full" />
            </div>
          ) : (
            <Outlet />
          )}
        </main>
        {installPrompt.showBanner && (
          <div className="contents print:hidden">
            <InstallPromptBanner
              onInstall={installPrompt.promptInstall}
              onDismiss={installPrompt.dismiss}
            />
          </div>
        )}
      </div>
      {quotaOpen && (
        <Suspense fallback={null}>
          <QuotaExceededDialog />
        </Suspense>
      )}
    </div>
  );
}

function WorkspaceNotFoundScreen({
  slug,
  fallbackSlug,
}: {
  slug: string;
  fallbackSlug: string;
}) {
  const navigate = useNavigate();
  const { t } = useTranslation("shell");
  return (
    <div className="flex min-h-screen items-center justify-center bg-background px-4">
      <Card className="w-full max-w-md">
        <CardHeader className="text-center">
          <div className="mx-auto mb-4 flex h-12 w-12 items-center justify-center rounded-full bg-destructive/10 text-destructive">
            <AlertTriangle className="h-6 w-6" />
          </div>
          <CardTitle className="text-2xl">{t("workspaceNotFound.title")}</CardTitle>
          <CardDescription>
            {t("workspaceNotFound.description", { slug })}
          </CardDescription>
        </CardHeader>
        <CardFooter>
          <Button
            className="w-full"
            onClick={() => navigate(`/w/${fallbackSlug}/dashboard`, { replace: true })}
          >
            {t("workspaceNotFound.goToWorkspace")}
          </Button>
        </CardFooter>
      </Card>
    </div>
  );
}

function NoWorkspacesScreen() {
  const navigate = useNavigate();
  const { t } = useTranslation("shell");
  const { createWorkspace } = useWorkspaceStore();
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);

  const handleNameChange = useCallback((value: string) => {
    setName(value);
    // Auto-generate slug from name
    setSlug(
      value
        .toLowerCase()
        .replace(/[^a-z0-9]+/g, "-")
        .replace(/^-|-$/g, ""),
    );
  }, []);

  const handleSubmit = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      if (!name.trim() || !slug.trim()) return;
      setError(null);
      setCreating(true);
      try {
        const ws = await createWorkspace({ name: name.trim(), slug: slug.trim() });
        navigate(`/w/${ws.slug}`, { replace: true });
      } catch (err) {
        setError(apiErrorMessage(err, t("createWorkspace.failed")));
      } finally {
        setCreating(false);
      }
    },
    [name, slug, createWorkspace, navigate, t],
  );

  return (
    <div className="flex min-h-screen items-center justify-center bg-background px-4">
      <Card className="w-full max-w-md">
        <CardHeader className="text-center">
          <div className="mx-auto mb-4 flex h-12 w-12 items-center justify-center rounded-xl bg-primary text-lg font-bold text-primary-foreground">
            M
          </div>
          <CardTitle className="text-2xl">{t("noWorkspaces.title")}</CardTitle>
          <CardDescription>
            {t("noWorkspaces.description")}
          </CardDescription>
        </CardHeader>
        <form onSubmit={handleSubmit}>
          <CardContent className="space-y-4">
            {error && (
              <div className="rounded-lg bg-destructive/10 p-3 text-sm text-destructive">
                {error}
              </div>
            )}
            <div className="space-y-2">
              <label htmlFor="ws-name" className="text-sm font-medium">
                {t("noWorkspaces.name")}
              </label>
              <Input
                id="ws-name"
                placeholder={t("createWorkspace.namePlaceholder")}
                value={name}
                onChange={(e) => handleNameChange(e.target.value)}
                required
                autoFocus
              />
            </div>
            <div className="space-y-2">
              <label htmlFor="ws-slug" className="text-sm font-medium">
                {t("createWorkspace.slug")}
              </label>
              <Input
                id="ws-slug"
                placeholder={t("createWorkspace.slugPlaceholder")}
                value={slug}
                onChange={(e) => setSlug(e.target.value)}
                required
              />
              <p className="text-xs text-muted-foreground">
                {t("createWorkspace.slugHint", { slug: slug || "..." })}
              </p>
            </div>
          </CardContent>
          <CardFooter>
            <Button type="submit" className="w-full" disabled={creating}>
              {creating ? t("actions.creating") : t("noWorkspaces.submit")}
            </Button>
          </CardFooter>
        </form>
      </Card>
    </div>
  );
}
