import { useCallback, useEffect, useMemo, useState } from "react";
import { useLocation, useNavigate } from "react-router";
import { useTranslation } from "react-i18next";
import { useRecurringStore } from "@/stores/recurring";
import { CommentList } from "@/components/comment-list";
import { ActivityLog } from "@/components/activity-log";
import { SubtaskList } from "@/components/subtask-list";
import { ArtifactList } from "@/components/artifact-list";
import { SlotPanelBody } from "@/components/extensions/slots/slot-host";
import {
  PanelBlocksContext,
  TASK_VIEW_COMPONENTS,
  type PanelBlocks,
} from "@/components/task-panel-blocks";
import { useCan } from "@/core/primitives";
import { quickEditRequest } from "@/core/primitives/actions";
import { toStatusData, toTaskData } from "@/core/slots/board-data";
import {
  resolveSlotView,
  useSlotRegistryVersion,
  useThemeSettings,
  withSlotFallback,
} from "@/core/slots/registry";
import type {
  QuickEditPatch,
  SlotContext,
  TaskViewBlockId,
  TaskViewData,
  TaskViewSettings,
  TaskViewView,
} from "@/core/slots/types";
import { registerMeshDefaultTheme } from "@/themes/mesh-default";
import i18n from "@/i18n";
import { DependencyList } from "@/components/dependency-list";
import { DependencyBadge } from "@/components/dependency-badge";
import { RecurringHistoryPanel } from "@/components/recurring-history-panel";
import { cn } from "@/lib/cn";
import { apiErrorMessage } from "@/lib/api-error";
import { toast } from "@/components/ui/toast";
import { clearHumanGate, recordHumanGateDecision } from "@/lib/api";
import type { DodGateConfig, Task } from "@/types";
import { TaskCreateView } from "./task-detail/task-create-view";
import { TaskDescriptionSection } from "./task-detail/task-description-section";
import { TaskDetailHeader } from "./task-detail/task-detail-header";
import { TaskPropertiesGrid } from "./task-detail/task-properties-grid";
import { TaskTitleEditor } from "./task-detail/task-title-editor";
import { useTaskCreateDraft } from "./task-detail/use-task-create-draft";
import { useTaskDetailState } from "./task-detail/use-task-detail-state";

registerMeshDefaultTheme();

export interface TaskPanelProps {
  taskId: string | null;
  /** Default "view". "create" renders an editable draft form instead of fetching taskId. */
  mode?: "view" | "create";
  /** Required when mode === "create" — the project the new task will be created in. */
  createProjectId?: string;
  createDefaults?: { statusId?: string; dueDate?: string };
  /** Called after a successful create-mode submit, with the newly created task. */
  onCreated?: (task: Task) => void;
  onClose?: () => void;
  onBack?: () => void;
  backLabel?: string;
  onTaskUpdated?: () => void;
  className?: string;
  /** Where the panel is shown; a `task.view` view may change density. */
  presentation?: "page" | "slide-over";
}

export function TaskPanel({
  taskId,
  mode = "view",
  createProjectId,
  createDefaults,
  onCreated,
  onClose,
  onBack,
  backLabel,
  onTaskUpdated,
  className,
  presentation = "page",
}: TaskPanelProps) {
  const { t } = useTranslation("task");
  const navigate = useNavigate();
  const location = useLocation();
  const isCreateMode = mode === "create";

  const focusCommentId = useMemo(
    () => new URLSearchParams(location.search).get("comment"),
    [location.search],
  );
  const focusArtifactId = useMemo(
    () => new URLSearchParams(location.search).get("artifact"),
    [location.search],
  );

  const [requestedBlock, setRequestedBlock] =
    useState<TaskViewData["requestedBlock"]>(null);
  const requestBlock = useCallback(
    (block: TaskViewBlockId) =>
      setRequestedBlock((r) => ({ block, nonce: (r?.nonce ?? 0) + 1 })),
    [],
  );

  useEffect(() => {
    if (!isCreateMode && focusArtifactId) {
      requestBlock("artifacts");
      return;
    }
    if (focusCommentId) requestBlock("comments");
  }, [focusCommentId, focusArtifactId, isCreateMode, requestBlock]);

  const handleSubtaskPushed = useCallback(
    () => requestBlock("subtasks"),
    [requestBlock],
  );

  const state = useTaskDetailState({
    taskId: isCreateMode ? null : taskId,
    onTaskUpdated,
    initialHideEmpty: !isCreateMode,
    bornLoading: !isCreateMode,
    onSubtaskPushed: handleSubtaskPushed,
  });

  const draft = useTaskCreateDraft({
    isCreateMode,
    createProjectId,
    createDefaults,
    onCreated,
    onClose,
  });

  const { schedules, fetchSchedules } = useRecurringStore();
  const [recurringHistoryOpen, setRecurringHistoryOpen] = useState(false);
  const [clearingGate, setClearingGate] = useState(false);

  const { currentTask, effectiveTaskId, currentProject, projects, user } = state;

  useEffect(() => {
    if (currentTask?.recurring_schedule_id && currentTask.project_id) {
      void fetchSchedules(currentTask.project_id);
    }
  }, [currentTask?.recurring_schedule_id, currentTask?.project_id, fetchSchedules]);

  // Close on Escape key (drawer mode only — only when onClose is provided)
  useEffect(() => {
    if (!onClose) return;
    const handleKey = (e: globalThis.KeyboardEvent) => {
      if (e.key === "Escape") draft.requestClose();
    };
    document.addEventListener("keydown", handleKey);
    return () => document.removeEventListener("keydown", handleKey);
  }, [onClose, draft.requestClose]);

  const handleClearHumanGate = async () => {
    if (!currentTask || !user) return;
    const questionRef = currentTask.human_gate_info?.marker_comment_id;
    if (!window.confirm(t("panel.humanGate.clearConfirm"))) {
      return;
    }
    setClearingGate(true);
    try {
      if (questionRef) {
        await recordHumanGateDecision(currentTask.id, {
          question_ref: questionRef,
          decided_by: user.id,
          provenance: "direct",
          channel: "mesh",
        });
      } else {
        await clearHumanGate(currentTask.id);
      }
      if (taskId) await state.fetchTask(taskId);
      onTaskUpdated?.();
      toast.success(t("panel.humanGate.cleared"));
    } catch (err) {
      toast.error(apiErrorMessage(err, t("panel.humanGate.clearFailed")));
    } finally {
      setClearingGate(false);
    }
  };

  const handleProjectChange = async (targetProjectId: string) => {
    if (!currentTask || targetProjectId === currentTask.project_id) return;
    try {
      const updated = await state.moveToProject(currentTask.id, targetProjectId);
      onTaskUpdated?.();
      const targetProject = projects.find((p) => p.id === targetProjectId);
      if (targetProject && state.currentWorkspace && !onClose) {
        navigate(
          `/w/${state.currentWorkspace.slug}/p/${targetProject.slug}/t/${updated.id}`,
        );
      }
      toast.success(t("panel.toast.movedToProject"));
    } catch (err) {
      toast.error(apiErrorMessage(err, t("panel.toast.moveFailed")));
    }
  };

  const createProject = createProjectId
    ? projects.find((p) => p.id === createProjectId)
    : undefined;
  const panelProjectId = isCreateMode
    ? createProjectId
    : currentTask?.project_id;
  const panelProject =
    projects.find((p) => p.id === panelProjectId) ?? currentProject;
  const dodGates: DodGateConfig[] =
    (panelProject?.settings as { dod_gates?: DodGateConfig[] })?.dod_gates ?? [];

  const titleBlock = (
    <TaskTitleEditor
      isCreateMode={isCreateMode}
      draftTitle={draft.draftTitle}
      onDraftTitleChange={draft.setDraftTitle}
      title={currentTask?.title ?? ""}
      editingTitle={state.editingTitle}
      titleDraft={state.titleDraft}
      titleInputRef={state.titleInputRef}
      onStartEdit={() => state.setEditingTitle(true)}
      onTitleDraftChange={state.setTitleDraft}
      onTitleSave={() => void state.handleTitleSave()}
      onTitleKeyDown={state.handleTitleKeyDown}
    />
  );

  const propertiesGrid = (
    <TaskPropertiesGrid
      mode={isCreateMode ? "create" : "edit"}
      hideEmpty={state.hideEmpty}
      onToggleHideEmpty={() => state.setHideEmpty((v) => !v)}
      projects={projects}
      sortedStatuses={state.sortedStatuses}
      customFieldDefs={state.customFieldDefs}
      projectMembers={state.projectMembers}
      user={user}
      currentWorkspace={state.currentWorkspace}
      teamDirectory={state.teamDirectory}
      showProject
      showReviewer
      showRuntimeState
      showHumanGate
      showRecurring
      dodGates={dodGates}
      createProjectId={createProjectId}
      createProject={createProject}
      draftStatusId={draft.draftStatusId}
      onDraftStatusChange={draft.setDraftStatusId}
      draftPriority={draft.draftPriority}
      onDraftPriorityChange={draft.setDraftPriority}
      draftDelegationLevel={draft.draftDelegationLevel}
      onDraftDelegationChange={draft.setDraftDelegationLevel}
      draftAssigneeValue={draft.draftAssigneeValue}
      onDraftAssigneeChange={draft.setDraftAssigneeValue}
      draftReviewerValue={draft.draftReviewerValue}
      onDraftReviewerChange={draft.setDraftReviewerValue}
      draftDueDate={draft.draftDueDate}
      onDraftDueDateChange={draft.setDraftDueDate}
      draftLabels={draft.draftLabels}
      onDraftRemoveLabel={draft.handleDraftRemoveLabel}
      draftAddingLabel={draft.draftAddingLabel}
      onDraftStartAddLabel={() => draft.setDraftAddingLabel(true)}
      draftLabelDraft={draft.draftLabelDraft}
      onDraftLabelDraftChange={draft.setDraftLabelDraft}
      onDraftAddLabel={draft.handleDraftAddLabel}
      onDraftLabelKeyDown={draft.handleDraftLabelKeyDown}
      draftLabelInputRef={draft.draftLabelInputRef}
      draftEstimatedHours={draft.draftEstimatedHours}
      onDraftEstimatedHoursChange={draft.setDraftEstimatedHours}
      draftCustomFields={draft.draftCustomFields}
      onDraftCustomFieldChange={(slug, val) =>
        draft.setDraftCustomFields((prev) => ({ ...prev, [slug]: val }))
      }
      currentTask={currentTask}
      currentStatus={state.currentStatus}
      schedules={schedules}
      costSummary={state.costSummary}
      clearingGate={clearingGate}
      onClearHumanGate={() => void handleClearHumanGate()}
      onProjectChange={(id) => void handleProjectChange(id)}
      onStatusChange={(id) => void state.handleStatusChange(id)}
      onPriorityChange={(p) => void state.handlePriorityChange(p)}
      onDelegationChange={(lvl) => void state.handleDelegationLevelChange(lvl)}
      onAssigneeChange={(val) => void state.handleAssigneeChange(val)}
      onReviewerChange={(val) => void state.handleReviewerChange(val)}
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
      onOpenRecurringHistory={() => setRecurringHistoryOpen(true)}
    />
  );

  const descriptionPanel = (
    <TaskDescriptionSection
      isCreateMode={isCreateMode}
      projId={isCreateMode ? createProjectId : currentTask?.project_id}
      taskId={currentTask?.id}
      description={currentTask?.description}
      draftDescription={draft.draftDescription}
      onDraftDescriptionChange={draft.setDraftDescription}
      onPendingImage={(pending) => {
        draft.draftPendingImagesRef.current.push(pending);
      }}
      editingDescription={state.editingDescription}
      descDraft={state.descDraft}
      descSaving={state.descSaving}
      descSaved={state.descSaved}
      onDescDraftChange={state.setDescDraft}
      onStartEdit={() => state.setEditingDescription(true)}
      onDoneEdit={state.handleDoneDescription}
      onCancelEdit={state.handleCancelDescription}
    />
  );

  const renderTopBar = (openPanel: (extensionId: string) => void) => (
    <TaskDetailHeader
      currentTask={currentTask}
      currentProject={currentProject}
      createProject={createProject}
      isCreateMode={isCreateMode}
      taskIdStackLength={state.taskIdStack.length}
      backTaskTitle={state.backTask?.title}
      onPopTask={state.popTask}
      onBack={onBack}
      backLabel={backLabel}
      onClose={onClose ? draft.requestClose : undefined}
      onOpenSlotPanel={openPanel}
    />
  );

  const registryVersion = useSlotRegistryVersion();
  const themeSettings = useThemeSettings() as TaskViewSettings;
  const View = useMemo(
    () => withSlotFallback("task.view", resolveSlotView("task.view")) as TaskViewView,
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [registryVersion],
  );
  const isMobile =
    typeof window !== "undefined" && window.matchMedia("(max-width: 1023px)").matches;
  const colorMode = document.documentElement.classList.contains("dark")
    ? "dark"
    : "light";
  const slotCtx = useMemo<SlotContext>(
    () => ({
      slot: "task.view",
      contractVersion: "1.0.0",
      locale: i18n.language,
      mode: colorMode,
      isMobile,
      workspace: state.currentWorkspace
        ? {
            id: state.currentWorkspace.id,
            slug: state.currentWorkspace.slug,
            name: state.currentWorkspace.name,
          }
        : null,
    }),
    [colorMode, isMobile, state.currentWorkspace],
  );
  const canEdit = useCan("task.edit");
  const canMove = useCan("task.move");
  const statusCategory = state.currentStatus?.category;
  const taskData = useMemo(
    () =>
      currentTask
        ? {
            ...toTaskData(currentTask, statusCategory),
            descriptionMarkdown: currentTask.description ?? "",
          }
        : null,
    [currentTask, statusCategory],
  );
  const statusesData = useMemo(
    () => state.sortedStatuses.map(toStatusData),
    [state.sortedStatuses],
  );

  const panelBlocks: PanelBlocks = {
    elements: currentTask
      ? {
          header: titleBlock,
          properties: propertiesGrid,
          description: descriptionPanel,
          comments: (
            <CommentList
              taskId={currentTask.id}
              projId={currentTask.project_id}
              focusCommentId={focusCommentId}
            />
          ),
          subtasks: (
            <SubtaskList
              taskId={currentTask.id}
              onOpenSubtask={state.pushTask}
              refreshKey={state.depRefreshKey}
            />
          ),
          dependencies: (
            <DependencyList
              key={currentTask.id}
              taskId={currentTask.id}
              source={state.dependencies}
              onOpenTask={state.pushTask}
            />
          ),
          artifacts: (
            <ArtifactList
              taskId={currentTask.id}
              focusArtifactId={focusArtifactId}
              projId={currentTask.project_id}
              projectSettings={
                (projects.find((p) => p.id === currentTask.project_id) ??
                  currentProject)?.settings
              }
              onDocInsert={(markdown) => {
                state.setDescDraft((prev) => {
                  const sep = prev && !prev.endsWith("\n") ? "\n" : "";
                  return prev + sep + markdown + "\n";
                });
                state.setEditingDescription(true);
                requestBlock("description");
              }}
            />
          ),
          activity: <ActivityLog taskId={currentTask.id} />,
        }
      : {},
    topBar: renderTopBar,
    dependencyBadge: <DependencyBadge source={state.dependencies} />,
    extensionPanel: ({ extensionId, name, external }) =>
      currentTask ? (
        <SlotPanelBody
          extensionId={extensionId}
          name={name}
          task={currentTask}
          external={external}
        />
      ) : null,
  };

  const viewData: TaskViewData = {
    task: state.loading
      ? { state: "loading" }
      : taskData
        ? { state: "ready", value: taskData }
        : {
            state: "error",
            error: {
              code: "not_found",
              message: taskId ? t("panel.notFound") : "",
            },
            retry: () => {
              if (effectiveTaskId) void state.fetchTask(effectiveTaskId);
            },
          },
    status: state.currentStatus ? toStatusData(state.currentStatus) : null,
    statuses: statusesData,
    presentation,
    blocks: [
      "header",
      "properties",
      "description",
      "comments",
      "subtasks",
      "dependencies",
      "artifacts",
      "activity",
    ],
    components: TASK_VIEW_COMPONENTS,
    requestedBlock,
  };

  const viewActions = {
    close: onClose ? draft.requestClose : undefined,
    back:
      state.taskIdStack.length > 0
        ? state.popTask
        : onBack
          ? () => onBack()
          : undefined,
    quickEdit:
      canEdit && currentTask
        ? async (patch: QuickEditPatch) => {
            await state.updateTask(
              currentTask.id,
              quickEditRequest(patch.field, patch.value),
            );
            onTaskUpdated?.();
          }
        : undefined,
    changeStatus:
      canMove && currentTask
        ? async (statusId: string) => {
            await state.moveTask(currentTask.id, { status_id: statusId });
            onTaskUpdated?.();
          }
        : undefined,
    assign:
      canEdit && currentTask
        ? async (assignee: { id: string; type: "user" | "agent" } | null) => {
            await state.updateTask(
              currentTask.id,
              assignee
                ? { assignee_id: assignee.id, assignee_type: assignee.type }
                : { assignee_id: null },
            );
            onTaskUpdated?.();
          }
        : undefined,
    openTask: (id: string) => state.pushTask(id),
    retry: () => {
      if (effectiveTaskId) void state.fetchTask(effectiveTaskId);
    },
  };

  return (
    <div className={cn("flex flex-col", className)}>
      {isCreateMode ? (
        <TaskCreateView
          header={renderTopBar(() => {})}
          templates={draft.templates}
          onApplyTemplate={draft.applyTemplate}
          titleBlock={titleBlock}
          propertiesGrid={propertiesGrid}
          descriptionPanel={descriptionPanel}
          draftError={draft.draftError}
          draftSubmitting={draft.draftSubmitting}
          onClose={onClose ? draft.requestClose : undefined}
          onSubmit={() => void draft.handleCreateSubmit()}
        />
      ) : (
        <PanelBlocksContext.Provider value={panelBlocks}>
          <View
            data={viewData}
            actions={viewActions}
            themeSettings={themeSettings}
            ctx={slotCtx}
          />
        </PanelBlocksContext.Provider>
      )}

      {currentTask?.recurring_schedule_id &&
        (() => {
          const schedule = schedules.find(
            (s) => s.id === currentTask.recurring_schedule_id,
          );
          if (!schedule) return null;
          return (
            <RecurringHistoryPanel
              open={recurringHistoryOpen}
              onOpenChange={setRecurringHistoryOpen}
              schedule={schedule}
              currentInstanceNumber={currentTask.recurring_instance_number}
            />
          );
        })()}
    </div>
  );
}
