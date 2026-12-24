import { useEffect, useState } from "react";
import { AlertTriangle, Settings } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useNavigate, useParams } from "react-router";
import { useWorkspaceStore } from "@/stores/workspace";
import { useMemberStore } from "@/stores/member";
import { useAgentStore } from "@/stores/agent";
import { useAgentWorkspaceGrantStore } from "@/stores/agent-workspace-grant";
import { useRulesStore } from "@/stores/rules";
import { Card, CardContent } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/cn";
import { WorkspaceAssignmentTab } from "./workspace-settings/assignment-tab";
import { WorkspaceConfigTab } from "./workspace-settings/config-tab";
import { WorkspaceGeneralTab } from "./workspace-settings/general-tab";
import { WorkspaceMembersTab } from "./workspace-settings/members-tab";
import { WorkspaceThemeTab } from "./workspace-settings/theme-tab";
import { WorkspaceViolationsTab } from "./workspace-settings/violations-tab";
import { WorkspaceWorkflowTemplatesTab } from "./workspace-settings/workflow-templates-tab";

export function WorkspaceSettingsPage() {
  const { wsSlug } = useParams<{ wsSlug: string }>();
  const navigate = useNavigate();
  const { t } = useTranslation("settings");
  const { currentWorkspace } = useWorkspaceStore();
  const {
    myRole,
    myRoleError,
    fetchWorkspaceMembers,
    fetchMyRole,
    fetchWorkspaceInvites,
  } = useMemberStore();
  const { fetchAgents } = useAgentStore();
  const { fetchWorkspaceAgentGrants } = useAgentWorkspaceGrantStore();
  const {
    fetchTeamDirectory,
    fetchWsAssignmentRules,
    fetchViolations,
    fetchWorkflowTemplates,
  } = useRulesStore();

  const [activeTab, setActiveTab] = useState("general");

  const WS_TABS = [
    { id: "profile", label: t("workspace.tabs.profile") },
    { id: "general", label: t("workspace.tabs.general") },
    { id: "theme", label: t("workspace.tabs.theme") },
    { id: "members", label: t("workspace.tabs.members") },
    { id: "assignment", label: t("workspace.tabs.assignment") },
    { id: "violations", label: t("workspace.tabs.violations") },
    { id: "workflow-templates", label: t("workspace.tabs.workflowTemplates") },
    { id: "config", label: t("workspace.tabs.config") },
  ];

  // Fetch workspace members, directory, rules, violations, templates, invites, and grants on mount
  useEffect(() => {
    if (currentWorkspace?.id) {
      void fetchWorkspaceMembers(currentWorkspace.id);
      void fetchMyRole(currentWorkspace.id);
      void fetchTeamDirectory(currentWorkspace.id);
      void fetchWsAssignmentRules(currentWorkspace.id);
      void fetchViolations(currentWorkspace.id);
      void fetchWorkflowTemplates(currentWorkspace.id);
      void fetchWorkspaceInvites(currentWorkspace.id);
      void fetchAgents(currentWorkspace.id);
      void fetchWorkspaceAgentGrants(currentWorkspace.id);
    }
  }, [
    currentWorkspace?.id,
    fetchWorkspaceMembers,
    fetchMyRole,
    fetchTeamDirectory,
    fetchWsAssignmentRules,
    fetchViolations,
    fetchWorkflowTemplates,
    fetchWorkspaceInvites,
    fetchAgents,
    fetchWorkspaceAgentGrants,
  ]);

  const canManageMembers = myRole === "owner" || myRole === "admin";
  const canManageRules = myRole === "owner" || myRole === "admin";
  const canDeleteWorkspace = myRole === "owner" || myRole === "admin";

  if (!currentWorkspace) {
    return (
      <div className="mx-auto max-w-2xl space-y-6">
        <div className="flex items-center gap-3">
          <Settings className="h-5 w-5 text-muted-foreground" />
          <h1 className="text-2xl font-bold tracking-tight">
            {t("workspace.title")}
          </h1>
        </div>
        <Card>
          <CardContent className="py-12 text-center text-muted-foreground">
            {t("workspace.notFound", { slug: wsSlug })}
          </CardContent>
        </Card>
      </div>
    );
  }

  return (
    <div className="mesh-mobile-settings space-y-6">
      {/* Tab navigation */}
      <div className="flex flex-wrap gap-1 border-b border-border md:flex-nowrap">
        {WS_TABS.map((tab) => (
          <button
            key={tab.id}
            type="button"
            onClick={() =>
              tab.id === "profile"
                ? navigate(`/w/${wsSlug}/me`)
                : setActiveTab(tab.id)
            }
            className={cn(
              "px-3 py-2 text-sm font-medium border-b-2 -mb-px transition-colors whitespace-nowrap",
              activeTab === tab.id
                ? "border-primary text-foreground"
                : "border-transparent text-muted-foreground hover:text-foreground",
            )}
          >
            {tab.label}
          </button>
        ))}
      </div>

      <div className="mx-auto max-w-2xl space-y-6">
        {myRoleError && (
          <div className="flex items-start gap-3 rounded-lg border border-destructive/50 bg-destructive/5 p-4">
            <AlertTriangle className="h-4 w-4 text-destructive shrink-0 mt-0.5" />
            <div className="flex-1 min-w-0 space-y-1">
              <p className="text-sm font-medium text-destructive">
                {t("workspace.roleError.title")}
              </p>
              <p className="text-sm text-muted-foreground">
                {t("workspace.roleError.detail", { error: myRoleError })}
              </p>
            </div>
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() =>
                currentWorkspace && void fetchMyRole(currentWorkspace.id)
              }
            >
              {t("workspace.roleError.retry")}
            </Button>
          </div>
        )}

        {activeTab === "general" && (
          <WorkspaceGeneralTab
            currentWorkspace={currentWorkspace}
            canDeleteWorkspace={canDeleteWorkspace}
          />
        )}

        {activeTab === "theme" && (
          <WorkspaceThemeTab currentWorkspace={currentWorkspace} />
        )}

        {activeTab === "members" && (
          <WorkspaceMembersTab
            workspaceId={currentWorkspace.id}
            canManageMembers={canManageMembers}
          />
        )}

        {activeTab === "assignment" && (
          <WorkspaceAssignmentTab
            workspaceId={currentWorkspace.id}
            canManageRules={canManageRules}
          />
        )}

        {activeTab === "violations" && <WorkspaceViolationsTab />}

        {activeTab === "workflow-templates" && (
          <WorkspaceWorkflowTemplatesTab
            workspaceId={currentWorkspace.id}
            canManageRules={canManageRules}
          />
        )}

        {activeTab === "config" && (
          <WorkspaceConfigTab
            currentWorkspace={currentWorkspace}
            canManageRules={canManageRules}
          />
        )}
      </div>
    </div>
  );
}
