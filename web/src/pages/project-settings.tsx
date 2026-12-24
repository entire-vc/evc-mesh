import { useEffect, useState } from "react";
import { GitBranch, Settings, Zap } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useParams, useSearchParams } from "react-router";
import { useProjectStore } from "@/stores/project";
import { useCustomFieldStore } from "@/stores/custom-field";
import { useMemberStore } from "@/stores/member";
import { useWorkspaceStore } from "@/stores/workspace";
import { useRulesStore } from "@/stores/rules";
import { useAgentStore } from "@/stores/agent";
import { useAgentWorkspaceGrantStore } from "@/stores/agent-workspace-grant";
import { useRecurringStore } from "@/stores/recurring";
import { useTemplateStore } from "@/stores/template";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { ProjectExtensionsTab } from "@/components/extensions/project-extensions-tab";
import { cn } from "@/lib/cn";
import { projectSettingsTab } from "@/lib/entity-deep-links";
import type { AssignmentRulesConfig, WorkflowRulesConfig } from "@/types";
import { ProjectAssignmentRulesSection } from "./project-settings/assignment-rules-section";
import { ProjectCustomFieldsTab } from "./project-settings/custom-fields-tab";
import { ProjectGeneralTab } from "./project-settings/general-tab";
import { ProjectMembersTab } from "./project-settings/members-tab";
import { ProjectRecurringTab } from "./project-settings/recurring-tab";
import { ProjectStatusesTab } from "./project-settings/statuses-tab";
import { ProjectTemplatesTab } from "./project-settings/templates-tab";
import { WorkflowRulesSection } from "./project-settings/workflow-rules-section";

export function ProjectSettingsPage() {
  const { t } = useTranslation("settings");
  const { wsSlug, projectSlug } = useParams();
  const { currentProject, statuses, fetchStatuses } = useProjectStore();
  const { fields: customFields, fetchFields } = useCustomFieldStore();
  const { currentWorkspace } = useWorkspaceStore();
  const { workspaceMembers, fetchWorkspaceMembers, fetchProjectMembers } =
    useMemberStore();
  const {
    workflowRules,
    isWorkflowLoading,
    fetchWorkflowRules,
    saveWorkflowRules,
    effectiveAssignmentRules,
    isProjRulesLoading,
    fetchEffectiveAssignmentRules,
    saveProjectAssignmentRules,
  } = useRulesStore();
  const { agents, fetchAgents } = useAgentStore();
  const { fetchWorkspaceAgentGrants } = useAgentWorkspaceGrantStore();
  const { fetchSchedules: fetchRecurringSchedules } = useRecurringStore();
  const { fetchTemplates } = useTemplateStore();

  const [isSavingWorkflow, setIsSavingWorkflow] = useState(false);
  const [isSavingAssignment, setIsSavingAssignment] = useState(false);

  const [searchParams, setSearchParams] = useSearchParams();
  const activeTab = projectSettingsTab(searchParams);
  const focusScheduleId = searchParams.get("schedule");
  const setActiveTab = (tab: string) => {
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.set("tab", tab);
      if (tab !== "recurring") next.delete("schedule");
      return next;
    });
  };

  const PROJECT_TABS = [
    { id: "general", label: t("project.tabs.general") },
    { id: "statuses", label: t("project.tabs.statuses") },
    { id: "custom-fields", label: t("project.tabs.custom-fields") },
    { id: "members", label: t("project.tabs.members") },
    { id: "workflow", label: t("project.tabs.workflow") },
    { id: "assignment", label: t("project.tabs.assignment") },
    { id: "recurring", label: t("project.tabs.recurring") },
    { id: "templates", label: t("project.tabs.templates") },
    { id: "integrations", label: t("project.tabs.integrations") },
  ];

  // Fetch statuses, custom fields, members, rules, and templates on mount
  useEffect(() => {
    if (currentProject) {
      fetchStatuses(currentProject.id);
      fetchFields(currentProject.id);
      fetchProjectMembers(currentProject.id);
      void fetchWorkflowRules(currentProject.id);
      void fetchEffectiveAssignmentRules(currentProject.id);
      void fetchTemplates(currentProject.id);
    }
  }, [
    currentProject,
    fetchStatuses,
    fetchFields,
    fetchProjectMembers,
    fetchWorkflowRules,
    fetchEffectiveAssignmentRules,
    fetchTemplates,
  ]);

  useEffect(() => {
    if (currentProject?.id) {
      void fetchRecurringSchedules(currentProject.id, focusScheduleId);
    }
  }, [currentProject?.id, focusScheduleId, fetchRecurringSchedules]);

  useEffect(() => {
    if (currentWorkspace?.id) {
      void fetchAgents(currentWorkspace.id);
    }
  }, [currentWorkspace?.id, fetchAgents]);

  useEffect(() => {
    if (currentWorkspace?.id) {
      void fetchWorkspaceAgentGrants(currentWorkspace.id);
    }
  }, [currentWorkspace?.id, fetchWorkspaceAgentGrants]);

  useEffect(() => {
    if (currentWorkspace?.id) {
      fetchWorkspaceMembers(currentWorkspace.id);
    }
  }, [currentWorkspace?.id, fetchWorkspaceMembers]);

  const handleSaveWorkflow = async (config: WorkflowRulesConfig) => {
    if (!currentProject) return;
    setIsSavingWorkflow(true);
    try {
      await saveWorkflowRules(currentProject.id, config);
      await fetchWorkflowRules(currentProject.id);
    } finally {
      setIsSavingWorkflow(false);
    }
  };

  const handleSaveAssignment = async (config: AssignmentRulesConfig) => {
    if (!currentProject) return;
    setIsSavingAssignment(true);
    try {
      await saveProjectAssignmentRules(currentProject.id, config);
      await fetchEffectiveAssignmentRules(currentProject.id);
    } finally {
      setIsSavingAssignment(false);
    }
  };

  const sortedStatuses = [...statuses].sort((a, b) => a.position - b.position);
  const sortedFields = [...customFields].sort(
    (a, b) => a.position - b.position,
  );

  if (!currentProject) {
    return (
      <div className="mx-auto max-w-2xl space-y-6">
        <div className="flex items-center gap-3">
          <Settings className="h-5 w-5 text-muted-foreground" />
          <h1 className="text-2xl font-bold tracking-tight">
            {t("project.title")}
          </h1>
        </div>
        <Card>
          <CardContent className="py-12 text-center text-muted-foreground">
            {t("project.notFound", { slug: projectSlug })}
          </CardContent>
        </Card>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      {/* Tab navigation */}
      <div className="flex gap-1 border-b border-border">
        {PROJECT_TABS.map((tab) => (
          <button
            key={tab.id}
            type="button"
            onClick={() => setActiveTab(tab.id)}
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
        {activeTab === "general" && (
          <ProjectGeneralTab currentProject={currentProject} wsSlug={wsSlug} />
        )}

        {activeTab === "statuses" && (
          <ProjectStatusesTab
            projectId={currentProject.id}
            sortedStatuses={sortedStatuses}
          />
        )}

        {activeTab === "custom-fields" && (
          <ProjectCustomFieldsTab
            projectId={currentProject.id}
            sortedFields={sortedFields}
          />
        )}

        {activeTab === "workflow" && (
          <Card>
            <CardHeader>
              <div className="flex items-center gap-2">
                <GitBranch className="h-4 w-4 text-muted-foreground" />
                <div className="space-y-1.5">
                  <CardTitle>{t("project.tabs.workflow")}</CardTitle>
                  <CardDescription>{t("project.workflow.desc")}</CardDescription>
                </div>
              </div>
            </CardHeader>
            <CardContent>
              <WorkflowRulesSection
                workflowRules={workflowRules}
                isLoading={isWorkflowLoading}
                onSave={handleSaveWorkflow}
                isSaving={isSavingWorkflow}
                statuses={statuses}
                agents={agents}
                members={workspaceMembers}
              />
            </CardContent>
          </Card>
        )}

        {activeTab === "assignment" && (
          <Card>
            <CardHeader>
              <div className="flex items-center gap-2">
                <Zap className="h-4 w-4 text-muted-foreground" />
                <div className="space-y-1.5">
                  <CardTitle>{t("project.tabs.assignment")}</CardTitle>
                  <CardDescription>{t("project.assign.desc")}</CardDescription>
                </div>
              </div>
            </CardHeader>
            <CardContent>
              <ProjectAssignmentRulesSection
                effectiveRules={effectiveAssignmentRules}
                isLoading={isProjRulesLoading}
                onSave={handleSaveAssignment}
                isSaving={isSavingAssignment}
                agents={agents}
                members={workspaceMembers}
              />
            </CardContent>
          </Card>
        )}

        {activeTab === "members" && (
          <ProjectMembersTab projectId={currentProject.id} />
        )}

        {activeTab === "recurring" && (
          <ProjectRecurringTab
            projectId={currentProject.id}
            wsSlug={wsSlug}
            projectSlug={projectSlug}
            focusScheduleId={focusScheduleId}
          />
        )}

        {activeTab === "templates" && (
          <ProjectTemplatesTab projectId={currentProject.id} />
        )}

        {activeTab === "integrations" && currentProject?.id && (
          <ProjectExtensionsTab projectId={currentProject.id} />
        )}
      </div>
    </div>
  );
}
