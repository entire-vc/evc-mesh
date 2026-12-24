import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Skeleton } from "@/components/ui/skeleton";
import { usePanelTabs } from "@/components/extensions/slots/slot-host";
import { resolveSlotTab } from "@/lib/extension-slots";
import { cn } from "@/lib/cn";
import { TaskDescriptionSection } from "./task-detail/task-description-section";
import { TaskDetailHeader } from "./task-detail/task-detail-header";
import { TaskPropertiesGrid } from "./task-detail/task-properties-grid";
import {
  TaskSlideOverTabs,
  type SlideOverRightTabId,
} from "./task-detail/task-slide-over-tabs";
import { TaskTitleEditor } from "./task-detail/task-title-editor";
import { useTaskDetailState } from "./task-detail/use-task-detail-state";

export interface TaskSlideOverProps {
  taskId: string | null;
  onClose: () => void;
  onTaskUpdated?: () => void;
}

export function TaskSlideOver({
  taskId,
  onClose,
  onTaskUpdated,
}: TaskSlideOverProps) {
  const { t } = useTranslation("task");
  const [selectedRightTab, setRightTab] =
    useState<SlideOverRightTabId>("comments");
  const panelTabs = usePanelTabs();
  const rightTab = resolveSlotTab<SlideOverRightTabId>(
    selectedRightTab,
    panelTabs.map((tab) => tab.extensionId),
    "comments",
  );

  const handleSubtaskPushed = useCallback(
    () => setRightTab("subtasks"),
    [],
  );

  const state = useTaskDetailState({
    taskId,
    onTaskUpdated,
    initialHideEmpty: true,
    bornLoading: false,
    onSubtaskPushed: handleSubtaskPushed,
  });

  // Close on Escape key
  useEffect(() => {
    const handleKey = (e: globalThis.KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    document.addEventListener("keydown", handleKey);
    return () => document.removeEventListener("keydown", handleKey);
  }, [onClose]);

  const open = taskId !== null;
  const { currentTask } = state;

  return (
    <>
      {/* Backdrop */}
      <div
        className={cn(
          "fixed inset-0 z-40 bg-black/30 transition-opacity duration-200",
          open ? "opacity-100" : "pointer-events-none opacity-0",
        )}
        onClick={onClose}
        aria-hidden="true"
      />

      {/* Panel */}
      <div
        role="dialog"
        aria-modal="true"
        aria-label={t("panel.header.taskDetail")}
        className={cn(
          "fixed right-0 top-0 z-50 flex h-full w-full flex-col bg-background shadow-2xl transition-transform duration-300 ease-in-out sm:w-[90vw] lg:w-[72vw] xl:w-[65vw]",
          open ? "translate-x-0" : "translate-x-full",
        )}
      >
        <TaskDetailHeader
          currentTask={currentTask}
          currentProject={state.currentProject}
          taskIdStackLength={state.taskIdStack.length}
          backTaskTitle={state.backTask?.title}
          onPopTask={state.popTask}
          onClose={onClose}
          onDuplicate={() => void state.handleDuplicate()}
          onOpenSlotPanel={(id) => setRightTab(`slot:${id}`)}
          stickyOnMobile={false}
        />

        {state.loading && (
          <div className="flex-1 overflow-auto p-5">
            <Skeleton className="mb-4 h-8 w-3/4" />
            <div className="grid grid-cols-5 gap-4">
              <div className="col-span-3 space-y-4">
                <Skeleton className="h-4 w-1/3" />
                <Skeleton className="h-24 w-full" />
                <Skeleton className="h-4 w-1/4" />
                <Skeleton className="h-32 w-full" />
              </div>
              <div className="col-span-2 space-y-3">
                <Skeleton className="h-48 w-full" />
              </div>
            </div>
          </div>
        )}

        {!state.loading && currentTask && (
          <div className="flex min-h-0 flex-1 flex-col overflow-hidden lg:flex-row">
            {/* LEFT PANEL */}
            <div className="flex min-w-0 flex-1 flex-col overflow-y-auto lg:border-r lg:border-border">
              <div className="flex-1 space-y-5 px-5 py-4">
                <TaskTitleEditor
                  title={currentTask.title}
                  editingTitle={state.editingTitle}
                  titleDraft={state.titleDraft}
                  titleInputRef={state.titleInputRef}
                  onStartEdit={() => state.setEditingTitle(true)}
                  onTitleDraftChange={state.setTitleDraft}
                  onTitleSave={() => void state.handleTitleSave()}
                  onTitleKeyDown={state.handleTitleKeyDown}
                />

                <TaskPropertiesGrid
                  mode="edit"
                  hideEmpty={state.hideEmpty}
                  onToggleHideEmpty={() => state.setHideEmpty((v) => !v)}
                  projects={state.projects}
                  sortedStatuses={state.sortedStatuses}
                  customFieldDefs={state.customFieldDefs}
                  projectMembers={state.projectMembers}
                  user={state.user}
                  currentWorkspace={state.currentWorkspace}
                  teamDirectory={state.teamDirectory}
                  showProject={false}
                  showReviewer={false}
                  showRuntimeState={false}
                  showHumanGate={false}
                  showRecurring={false}
                  dodGates={[]}
                  currentTask={currentTask}
                  currentStatus={state.currentStatus}
                  costSummary={state.costSummary}
                  onStatusChange={(id) => void state.handleStatusChange(id)}
                  onPriorityChange={(p) => void state.handlePriorityChange(p)}
                  onDelegationChange={(lvl) =>
                    void state.handleDelegationLevelChange(lvl)
                  }
                  onAssigneeChange={(val) => void state.handleAssigneeChange(val)}
                  onDueDateChange={(val) => void state.handleDueDateChange(val)}
                  onRemoveLabel={(lbl) => void state.handleRemoveLabel(lbl)}
                  addingLabel={state.addingLabel}
                  onStartAddLabel={() => state.setAddingLabel(true)}
                  labelDraft={state.labelDraft}
                  onLabelDraftChange={state.setLabelDraft}
                  onAddLabel={() => void state.handleAddLabel()}
                  onCancelAddLabel={() => {
                    state.setAddingLabel(false);
                    state.setLabelDraft("");
                  }}
                  labelInputRef={state.labelInputRef}
                  editingHours={state.editingHours}
                  onStartEditHours={() => state.setEditingHours(true)}
                  hoursDraft={state.hoursDraft}
                  onHoursDraftChange={state.setHoursDraft}
                  onHoursSave={() => void state.handleHoursSave()}
                  onHoursKeyDown={state.handleHoursKeyDown}
                  onCustomFieldChange={(slug, val) =>
                    void state.handleCustomFieldChange(slug, val)
                  }
                />

                <TaskDescriptionSection
                  projId={currentTask.project_id}
                  taskId={currentTask.id}
                  description={currentTask.description}
                  editingDescription={state.editingDescription}
                  descDraft={state.descDraft}
                  descSaving={state.descSaving}
                  descSaved={state.descSaved}
                  onDescDraftChange={state.setDescDraft}
                  onStartEdit={() => state.setEditingDescription(true)}
                  onDoneEdit={state.handleDoneDescription}
                  onCancelEdit={state.handleCancelDescription}
                />
              </div>
            </div>

            {/* RIGHT PANEL */}
            <TaskSlideOverTabs
              currentTask={currentTask}
              projects={state.projects}
              currentProject={state.currentProject}
              rightTab={rightTab}
              onSelectTab={setRightTab}
              panelTabs={panelTabs}
              dependencies={state.dependencies}
              depRefreshKey={state.depRefreshKey}
              onOpenTask={state.pushTask}
              onDocInsert={(markdown) => {
                state.setDescDraft((prev) => {
                  const sep = prev && !prev.endsWith("\n") ? "\n" : "";
                  return prev + sep + markdown + "\n";
                });
                state.setEditingDescription(true);
              }}
            />
          </div>
        )}

        {!state.loading && !currentTask && taskId && (
          <div className="flex flex-1 items-center justify-center text-muted-foreground">
            <p className="text-sm">{t("panel.notFound")}</p>
          </div>
        )}
      </div>
    </>
  );
}
