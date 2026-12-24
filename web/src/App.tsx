import { Component, lazy, Suspense, type ReactNode, type ErrorInfo } from "react";
import {
  createBrowserRouter,
  createRoutesFromElements,
  Navigate,
  Route,
  RouterProvider,
  useLocation,
  useParams,
} from "react-router";
import { AppLayout } from "@/components/layout/app-layout";
import { LegacyPageRedirect } from "@/components/layout/legacy-page-redirect";
import { LoginPage } from "@/pages/login";
import { RegisterPage } from "@/pages/register";
import { PageSkeleton } from "@/components/page-skeleton";
import { AuthLoadingSkeleton } from "@/components/layout/auth-loading-skeleton";
import { useTranslation } from "react-i18next";
import { useLanguageSync } from "@/i18n/use-language-sync";
import { miscT } from "@/lib/misc-t";
import { useWorkspaceStore } from "@/stores/workspace";

// Everything below is route-split: none of it should ship in the JS that
// /login or /register load before first paint (perf·Б1, fleet-epic
// See web/perf/budget.json for the gated ceiling). Named
// exports need the `.then(m => ({ default: m.X }))` wrapper because
// React.lazy only resolves a default export.
const AcceptInvitePage = lazy(() =>
  import("@/pages/accept-invite").then((m) => ({ default: m.AcceptInvitePage })),
);
const DeviceConnectPage = lazy(() =>
  import("@/pages/device-connect").then((m) => ({ default: m.DeviceConnectPage })),
);
const OAuthConsentPage = lazy(() =>
  import("@/pages/oauth-consent").then((m) => ({ default: m.OAuthConsentPage })),
);
const ProfilePage = lazy(() =>
  import("@/pages/profile").then((m) => ({ default: m.ProfilePage })),
);
const MyRunnerPage = lazy(() =>
  import("@/pages/my-runner").then((m) => ({ default: m.MyRunnerPage })),
);
const DashboardPage = lazy(() =>
  import("@/pages/dashboard").then((m) => ({ default: m.DashboardPage })),
);
const OrgChartPage = lazy(() =>
  import("@/pages/org-chart").then((m) => ({ default: m.OrgChartPage })),
);
const TeamMemberPage = lazy(() =>
  import("@/pages/team-member").then((m) => ({ default: m.TeamMemberPage })),
);
const MemoryBrowserPage = lazy(() =>
  import("@/pages/memory-browser").then((m) => ({ default: m.MemoryBrowserPage })),
);
const SparkPage = lazy(() =>
  import("@/pages/spark").then((m) => ({ default: m.SparkPage })),
);
const ExtensionConnectPage = lazy(() =>
  import("@/pages/extension-connect").then((m) => ({ default: m.ExtensionConnectPage })),
);
const ExtensionDetailPage = lazy(() =>
  import("@/pages/extension-detail").then((m) => ({ default: m.ExtensionDetailPage })),
);
const ExtensionScreenPage = lazy(() =>
  import("@/pages/extension-screen").then((m) => ({ default: m.ExtensionScreenPage })),
);
const ExtensionsPage = lazy(() =>
  import("@/pages/extensions").then((m) => ({ default: m.ExtensionsPage })),
);
const InstanceAdminPage = lazy(() =>
  import("@/pages/instance-admin").then((m) => ({ default: m.InstanceAdminPage })),
);
const InstanceAdminRedirect = lazy(() =>
  import("@/pages/instance-admin").then((m) => ({ default: m.InstanceAdminRedirect })),
);
const IntegrationsRedirect = lazy(() =>
  import("@/pages/extensions").then((m) => ({ default: m.IntegrationsRedirect })),
);
const DashboardsAllPage = lazy(() =>
  import("@/pages/dashboards-all").then((m) => ({ default: m.DashboardsAllPage })),
);
const InitiativesPage = lazy(() =>
  import("@/pages/initiatives").then((m) => ({ default: m.InitiativesPage })),
);
// BoardPage is the one route perf/*.spec.ts and the post-login prefetch
// (main.tsx) both name directly — keep this import path if renaming the
// chunk-producing module.
const BoardPage = lazy(() =>
  import("@/pages/board").then((m) => ({ default: m.BoardPage })),
);
const ListViewPage = lazy(() =>
  import("@/pages/list-view").then((m) => ({ default: m.ListViewPage })),
);
const TimelinePage = lazy(() =>
  import("@/pages/timeline").then((m) => ({ default: m.TimelinePage })),
);
const CalendarPage = lazy(() =>
  import("@/pages/calendar").then((m) => ({ default: m.CalendarPage })),
);
const ChatPage = lazy(() =>
  import("@/pages/chat").then((m) => ({ default: m.ChatPage })),
);
const DocsPage = lazy(() =>
  import("@/pages/docs").then((m) => ({ default: m.DocsPage })),
);
const ProjectUpdatesPage = lazy(() =>
  import("@/pages/project-updates").then((m) => ({
    default: m.ProjectUpdatesPage,
  })),
);
const TaskCreatePage = lazy(() =>
  import("@/pages/task-create").then((m) => ({ default: m.TaskCreatePage })),
);
const TaskDetailPage = lazy(() =>
  import("@/pages/task-detail").then((m) => ({ default: m.TaskDetailPage })),
);
const WorkspaceSettingsPage = lazy(() =>
  import("@/pages/workspace-settings").then((m) => ({
    default: m.WorkspaceSettingsPage,
  })),
);
const ProjectStatsPage = lazy(() =>
  import("@/pages/project-stats").then((m) => ({
    default: m.ProjectStatsPage,
  })),
);
const AgentStatsPage = lazy(() =>
  import("@/pages/agent-stats").then((m) => ({
    default: m.AgentStatsPage,
  })),
);
const NotificationSettingsPage = lazy(
  () => import("@/pages/notification-settings"),
);
const ProjectSettingsPage = lazy(() =>
  import("@/pages/project-settings").then((m) => ({
    default: m.ProjectSettingsPage,
  })),
);
const TaskDeepLinkResolver = lazy(() =>
  import("@/pages/entity-deep-links").then((m) => ({
    default: m.TaskDeepLinkResolver,
  })),
);
const ArtifactViewPage = lazy(() =>
  import("@/pages/artifact-view").then((m) => ({
    default: m.ArtifactViewPage,
  })),
);
const DocumentDeepLinkResolver = lazy(() =>
  import("@/pages/entity-deep-links").then((m) => ({
    default: m.DocumentDeepLinkResolver,
  })),
);
const ProjectDeepLinkResolver = lazy(() =>
  import("@/pages/entity-deep-links").then((m) => ({
    default: m.ProjectDeepLinkResolver,
  })),
);

/** Wraps a lazy page element in the shared Suspense boundary. AppLayout's
 * <Outlet/> sits inside a flex-1 region whose height comes from the flex
 * layout, not from its content, so swapping the skeleton for the real page
 * never changes that region's height — no CLS from the swap itself. */
// Old /connected-apps links (e.g. from the OAuth consent text) land on the
// "App access" section of the profile.
export function ConnectedAppsRedirect() {
  const { wsSlug } = useParams();
  return <Navigate to={`/w/${wsSlug}/me#app-access`} replace />;
}

export function MeRedirect() {
  const location = useLocation();
  const currentSlug = useWorkspaceStore((s) => s.currentWorkspace?.slug);
  const firstSlug = useWorkspaceStore((s) => s.workspaces[0]?.slug);
  const slug = currentSlug ?? firstSlug;
  if (!slug) return <Navigate to="/" replace />;
  return <Navigate to={`/w/${slug}/me${location.hash}`} replace />;
}

function LazyPage({ children }: { children: ReactNode }) {
  return <Suspense fallback={<PageSkeleton />}>{children}</Suspense>;
}

class ErrorBoundary extends Component<
  { children: ReactNode },
  { error: Error | null }
> {
  state: { error: Error | null } = { error: null };

  static getDerivedStateFromError(error: Error) {
    return { error };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("React ErrorBoundary caught:", error, info.componentStack);
  }

  render() {
    if (this.state.error) {
      return (
        <div style={{ padding: 40, fontFamily: "monospace" }}>
          <h1 style={{ color: "red" }}>{miscT("errorBoundary.title", "Application Error")}</h1>
          <pre style={{ whiteSpace: "pre-wrap", marginTop: 16 }}>
            {this.state.error.message}
          </pre>
          <pre
            style={{ whiteSpace: "pre-wrap", marginTop: 8, color: "var(--fallback-text-muted)" }}
          >
            {this.state.error.stack}
          </pre>
          <button
            onClick={() => {
              this.setState({ error: null });
              window.location.href = "/";
            }}
            style={{ marginTop: 16, padding: "8px 16px", cursor: "pointer" }}
          >
            {miscT("errorBoundary.reload", "Reload")}
          </button>
        </div>
      );
    }
    return this.props.children;
  }
}

// Data router: required so useBlocker (react-router) can intercept in-app
// navigation away from a dirty draft — useBlocker throws
// outside a data router context. Built once at module scope, not inside
// App(), so remounts don't tear down router state/history.
const router = createBrowserRouter(
  createRoutesFromElements(
    <>
      <Route path="/login" element={<LoginPage />} />
      <Route path="/register" element={<RegisterPage />} />
      <Route
        path="/accept-invite/:token"
        element={
          <LazyPage>
            <AcceptInvitePage />
          </LazyPage>
        }
      />
      {/* Device Authorization Flow (/connect) and OAuth consent (/connect/consent).
          Outside AppLayout on purpose: standalone decision pages (no sidebar, no
          workspace context) that guard their own sign-in. NOT under /oauth/* —
          that prefix is routed to the API, past this SPA. */}
      <Route
        path="/connect"
        element={
          <LazyPage>
            <DeviceConnectPage />
          </LazyPage>
        }
      />
      <Route
        path="/connect/consent"
        element={
          <LazyPage>
            <OAuthConsentPage />
          </LazyPage>
        }
      />
      <Route element={<AppLayout />}>
        {/* Index route is handled by AppLayout redirects — no element needed */}
        <Route index element={null} />
        <Route path="w/:wsSlug" element={<Navigate to="dashboard" replace />} />
        <Route
          path="w/:wsSlug/d/:docId"
          element={
            <LazyPage>
              <DashboardPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/dashboard"
          element={
            <LazyPage>
              <DashboardPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/org-chart"
          element={
            <LazyPage>
              <OrgChartPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/org-chart/grid"
          element={
            <LazyPage>
              <OrgChartPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/team/:kind/:memberSlug"
          element={
            <LazyPage>
              <TeamMemberPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/memories"
          element={
            <LazyPage>
              <MemoryBrowserPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/sessions"
          element={
            <LegacyPageRedirect page="sessions" />
          }
        />
        <Route
          path="w/:wsSlug/spark"
          element={
            <LazyPage>
              <SparkPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/events"
          element={
            <LegacyPageRedirect page="events" />
          }
        />
        <Route
          path="w/:wsSlug/analytics"
          element={
            <LegacyPageRedirect page="analytics" />
          }
        />
        <Route
          path="w/:wsSlug/stats"
          element={
            <LazyPage>
              <AgentStatsPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/extensions"
          element={
            <LazyPage>
              <ExtensionsPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/x/:extId/*"
          element={
            <LazyPage>
              <ExtensionScreenPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/extensions/:extId/connect"
          element={
            <LazyPage>
              <ExtensionConnectPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/extensions/:extId"
          element={
            <LazyPage>
              <ExtensionDetailPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/instance"
          element={
            <LazyPage>
              <InstanceAdminPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/instance/extensions"
          element={
            <LazyPage>
              <InstanceAdminRedirect tab="extensions" />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/instance/themes"
          element={
            <LazyPage>
              <InstanceAdminRedirect tab="themes" />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/integrations"
          element={
            <LazyPage>
              <IntegrationsRedirect />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/dashboards"
          element={
            <LazyPage>
              <DashboardsAllPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/initiatives/*"
          element={
            <LazyPage>
              <InitiativesPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/triage"
          element={
            <LegacyPageRedirect page="triage" />
          }
        />
        <Route
          path="w/:wsSlug/activity"
          element={
            <LegacyPageRedirect page="activity" />
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug"
          element={
            <LazyPage>
              <BoardPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/list"
          element={
            <LazyPage>
              <ListViewPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/x/:extId/*"
          element={
            <LazyPage>
              <ExtensionScreenPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/timeline"
          element={
            <LazyPage>
              <TimelinePage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/calendar"
          element={
            <LazyPage>
              <CalendarPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/chat"
          element={
            <LazyPage>
              <ChatPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/chat/:threadId"
          element={
            <LazyPage>
              <ChatPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/docs"
          element={
            <LazyPage>
              <DocsPage />
            </LazyPage>
          }
        />
        {/* A selected document is its own URL so it can be linked and
            reloaded. It must be registered here: the catch-all below
            redirects anything unrouted to "/" without a word. */}
        <Route
          path="w/:wsSlug/p/:projectSlug/docs/:docId"
          element={
            <LazyPage>
              <DocsPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/updates"
          element={
            <LazyPage>
              <ProjectUpdatesPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/stats"
          element={
            <LazyPage>
              <ProjectStatsPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/new"
          element={
            <LazyPage>
              <TaskCreatePage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/t/:taskId"
          element={
            <LazyPage>
              <TaskDetailPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/settings"
          element={
            <LazyPage>
              <WorkspaceSettingsPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/notifications"
          element={
            <LazyPage>
              <NotificationSettingsPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/me"
          element={
            <LazyPage>
              <ProfilePage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/runner"
          element={
            <LazyPage>
              <MyRunnerPage />
            </LazyPage>
          }
        />
        <Route
          path="w/:wsSlug/connected-apps"
          element={<ConnectedAppsRedirect />}
        />
        <Route
          path="w/:wsSlug/p/:projectSlug/settings"
          element={
            <LazyPage>
              <ProjectSettingsPage />
            </LazyPage>
          }
        />
        <Route path="me" element={<MeRedirect />} />
        <Route
          path="t/:taskId"
          element={
            <LazyPage>
              <TaskDeepLinkResolver />
            </LazyPage>
          }
        />
        {/* An artifact's permanent page. Not nested under the workspace routes:
            the id resolves its own workspace server-side (like t/:taskId), so
            the link works from anywhere and survives workspace moves. */}
        <Route
          path="a/:artifactId"
          element={
            <LazyPage>
              <ArtifactViewPage />
            </LazyPage>
          }
        />
        <Route
          path="tasks/:taskId"
          element={
            <LazyPage>
              <TaskDeepLinkResolver />
            </LazyPage>
          }
        />
        <Route
          path="p/:projectId"
          element={
            <LazyPage>
              <ProjectDeepLinkResolver />
            </LazyPage>
          }
        />
        <Route
          path="d/:docId"
          element={
            <LazyPage>
              <DocumentDeepLinkResolver />
            </LazyPage>
          }
        />
      </Route>
      <Route path="*" element={<Navigate to="/" replace />} />
    </>,
  ),
);

export function App() {
  useLanguageSync();
  // Date/number formatters read the language at call time; remounting the
  // tree on a switch makes every already-rendered value re-format.
  const { i18n } = useTranslation();
  return (
    <ErrorBoundary>
      {/* AppLayout suspends while the locale chunks of the language load */}
      <Suspense fallback={<AuthLoadingSkeleton />}>
        <RouterProvider key={i18n.language} router={router} />
      </Suspense>
    </ErrorBoundary>
  );
}
