import { ListTree, Package } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Badge } from "@/components/ui/badge";
import { CommentList } from "@/components/comment-list";
import { ActivityLog } from "@/components/activity-log";
import { SubtaskList } from "@/components/subtask-list";
import { ArtifactList } from "@/components/artifact-list";
import { DependencyList } from "@/components/dependency-list";
import { DependencyBadge } from "@/components/dependency-badge";
import { SlotPanelBody } from "@/components/extensions/slots/slot-host";
import type { TaskDependenciesSource } from "@/hooks/use-task-dependencies";
import { cn } from "@/lib/cn";
import type { Project, Task } from "@/types";

export type SlideOverRightTabId =
  | "comments"
  | "subtasks"
  | "dependencies"
  | "artifacts"
  | "activity"
  | `slot:${string}`;

export interface PanelTabEntry {
  extensionId: string;
  name: string;
  external?: boolean;
}

export interface TaskSlideOverTabsProps {
  currentTask: Task;
  projects: Project[];
  currentProject: Project | null;
  rightTab: SlideOverRightTabId;
  onSelectTab: (tab: SlideOverRightTabId) => void;
  panelTabs: PanelTabEntry[];
  dependencies: TaskDependenciesSource;
  depRefreshKey: number;
  onOpenTask: (taskId: string) => void;
  onDocInsert: (markdown: string) => void;
}

/**
 * Right-hand tabbed panel for TaskSlideOver (Comments, Subtasks,
 * Dependencies, Artifacts, Activity, and extension slot tabs).
 */
export function TaskSlideOverTabs({
  currentTask,
  projects,
  currentProject,
  rightTab,
  onSelectTab,
  panelTabs,
  dependencies,
  depRefreshKey,
  onOpenTask,
  onDocInsert,
}: TaskSlideOverTabsProps) {
  const { t } = useTranslation("task");

  return (
    <div className="flex w-full shrink-0 flex-col overflow-hidden border-t border-border lg:w-2/5 lg:border-t-0">
      <div className="flex shrink-0 overflow-x-auto border-b border-border">
        <button
          type="button"
          className={cn(
            "flex shrink-0 items-center gap-1.5 border-b-2 px-3 py-2.5 text-xs font-medium transition-colors",
            rightTab === "comments"
              ? "border-primary text-foreground"
              : "border-transparent text-muted-foreground hover:border-border hover:text-foreground",
          )}
          onClick={() => onSelectTab("comments")}
        >
          {t("panel.tabs.comments")}
        </button>
        <button
          type="button"
          className={cn(
            "flex shrink-0 items-center gap-1.5 border-b-2 px-3 py-2.5 text-xs font-medium transition-colors",
            rightTab === "subtasks"
              ? "border-primary text-foreground"
              : "border-transparent text-muted-foreground hover:border-border hover:text-foreground",
          )}
          onClick={() => onSelectTab("subtasks")}
        >
          <ListTree className="h-3.5 w-3.5" />
          {t("panel.tabs.subtasks")}
          {currentTask.subtask_count != null && currentTask.subtask_count > 0 && (
            <Badge variant="secondary" className="text-[10px]">
              {currentTask.subtask_count}
            </Badge>
          )}
        </button>
        <button
          type="button"
          className={cn(
            "flex shrink-0 items-center gap-1.5 border-b-2 px-3 py-2.5 text-xs font-medium transition-colors",
            rightTab === "dependencies"
              ? "border-primary text-foreground"
              : "border-transparent text-muted-foreground hover:border-border hover:text-foreground",
          )}
          onClick={() => onSelectTab("dependencies")}
          aria-pressed={rightTab === "dependencies"}
        >
          {t("panel.tabs.dependencies")} <DependencyBadge source={dependencies} />
        </button>
        <button
          type="button"
          className={cn(
            "flex shrink-0 items-center gap-1.5 border-b-2 px-3 py-2.5 text-xs font-medium transition-colors",
            rightTab === "artifacts"
              ? "border-primary text-foreground"
              : "border-transparent text-muted-foreground hover:border-border hover:text-foreground",
          )}
          onClick={() => onSelectTab("artifacts")}
        >
          <Package className="h-3.5 w-3.5" />
          {t("panel.tabs.artifacts")}
          {currentTask.artifact_count != null && currentTask.artifact_count > 0 && (
            <Badge variant="secondary" className="text-[10px]">
              {currentTask.artifact_count}
            </Badge>
          )}
        </button>
        <button
          type="button"
          className={cn(
            "flex shrink-0 items-center gap-1.5 border-b-2 px-3 py-2.5 text-xs font-medium transition-colors",
            rightTab === "activity"
              ? "border-primary text-foreground"
              : "border-transparent text-muted-foreground hover:border-border hover:text-foreground",
          )}
          onClick={() => onSelectTab("activity")}
        >
          {t("panel.tabs.activity")}
        </button>
        {panelTabs.map((tab) => (
          <button
            key={tab.extensionId}
            type="button"
            className={cn(
              "flex shrink-0 items-center gap-1.5 border-b-2 px-3 py-2.5 text-xs font-medium transition-colors",
              rightTab === `slot:${tab.extensionId}`
                ? "border-primary text-foreground"
                : "border-transparent text-muted-foreground hover:border-border hover:text-foreground",
            )}
            onClick={() => onSelectTab(`slot:${tab.extensionId}`)}
            data-testid={`slot-tab-${tab.extensionId}`}
          >
            {tab.name}
          </button>
        ))}
      </div>

      {rightTab === "comments" && (
        <CommentList taskId={currentTask.id} projId={currentTask.project_id} />
      )}
      {rightTab === "subtasks" && (
        <div className="flex-1 overflow-y-auto p-3">
          <SubtaskList
            taskId={currentTask.id}
            onOpenSubtask={onOpenTask}
            refreshKey={depRefreshKey}
          />
        </div>
      )}
      {rightTab === "dependencies" && (
        <div className="flex-1 overflow-y-auto p-3">
          <DependencyList
            key={currentTask.id}
            taskId={currentTask.id}
            source={dependencies}
            onOpenTask={onOpenTask}
          />
        </div>
      )}
      {rightTab === "artifacts" && (
        <div className="flex-1 overflow-y-auto p-3">
          <ArtifactList
            taskId={currentTask.id}
            projId={currentTask.project_id}
            projectSettings={
              (projects.find((p) => p.id === currentTask.project_id) ??
                currentProject)?.settings
            }
            onDocInsert={onDocInsert}
          />
        </div>
      )}
      {rightTab === "activity" && (
        <div className="flex-1 overflow-y-auto p-4">
          <ActivityLog taskId={currentTask.id} />
        </div>
      )}
      {panelTabs.map(
        (tab) =>
          rightTab === `slot:${tab.extensionId}` && (
            <SlotPanelBody
              key={tab.extensionId}
              extensionId={tab.extensionId}
              name={tab.name}
              task={currentTask}
              external={tab.external}
            />
          ),
      )}
    </div>
  );
}
