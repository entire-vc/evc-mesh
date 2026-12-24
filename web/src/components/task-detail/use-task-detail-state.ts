import { type KeyboardEvent, useCallback, useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "@/components/ui/toast";
import { useTaskStore } from "@/stores/task";
import { useProjectStore } from "@/stores/project";
import { useCustomFieldStore } from "@/stores/custom-field";
import { useMemberStore } from "@/stores/member";
import { useAuthStore } from "@/stores/auth";
import { useWorkspaceStore } from "@/stores/workspace";
import { useRulesStore } from "@/stores/rules";
import { useTaskDependencies } from "@/hooks/use-task-dependencies";
import { apiErrorMessage } from "@/lib/api-error";
import { fromDateTimeLocal } from "@/lib/utils";
import { getTaskCostSummary, type TaskCostSummary } from "@/lib/api";
import type { AssigneeType, DelegationLevel, Priority } from "@/types";

export interface UseTaskDetailStateOptions {
  taskId: string | null;
  onTaskUpdated?: () => void;
  initialHideEmpty?: boolean;
  bornLoading?: boolean;
  onSubtaskPushed?: () => void;
}

/**
 * Shared state, loading effects, inline-editing drafts, and mutation handlers
 * for viewing/editing an existing task in TaskPanel and TaskSlideOver.
 */
export function useTaskDetailState({
  taskId,
  onTaskUpdated,
  initialHideEmpty = true,
  bornLoading = false,
  onSubtaskPushed,
}: UseTaskDetailStateOptions) {
  const { t } = useTranslation("task");

  // Task navigation stack — must be declared before selectors that depend on it
  const [taskIdStack, setTaskIdStack] = useState<string[]>([]);
  const effectiveTaskId =
    taskIdStack.length > 0 ? taskIdStack[taskIdStack.length - 1] : taskId;
  const backTaskId =
    taskIdStack.length > 0
      ? taskIdStack.length >= 2
        ? taskIdStack[taskIdStack.length - 2]
        : taskId
      : null;

  const currentTask = useTaskStore((state) =>
    effectiveTaskId ? (state.tasksById[effectiveTaskId] ?? null) : null,
  );
  const backTask = useTaskStore((state) =>
    backTaskId ? (state.tasksById[backTaskId] ?? null) : null,
  );
  const { fetchTask, updateTask, moveTask, moveToProject, duplicateTask } =
    useTaskStore();
  const { statuses, fetchStatuses, currentProject, projects } =
    useProjectStore();
  const { fields: customFieldDefs, fetchFields: fetchCustomFields } =
    useCustomFieldStore();
  const { projectMembers, fetchProjectMembers } = useMemberStore();
  const { user } = useAuthStore();
  const { currentWorkspace } = useWorkspaceStore();
  const { teamDirectory, fetchTeamDirectory } = useRulesStore();

  const [loadingFlag, setLoadingFlag] = useState(
    bornLoading ? Boolean(effectiveTaskId) : false,
  );
  const [settledTaskId, setSettledTaskId] = useState<string | null>(null);
  const loading = bornLoading
    ? loadingFlag || (Boolean(effectiveTaskId) && settledTaskId !== effectiveTaskId)
    : loadingFlag;

  const [hideEmpty, setHideEmpty] = useState(initialHideEmpty);
  const [costSummary, setCostSummary] = useState<TaskCostSummary | null>(null);
  const dependencies = useTaskDependencies(effectiveTaskId ?? null);
  const depRefreshKey = dependencies.revision;

  // Inline title editing
  const [editingTitle, setEditingTitle] = useState(false);
  const [titleDraft, setTitleDraft] = useState("");
  const titleInputRef = useRef<HTMLInputElement>(null);

  // Inline description editing
  const [editingDescription, setEditingDescription] = useState(false);
  const [descDraft, setDescDraft] = useState("");

  // Inline estimated hours editing
  const [editingHours, setEditingHours] = useState(false);
  const [hoursDraft, setHoursDraft] = useState("");

  // Description autosave state
  const [descSaving, setDescSaving] = useState(false);
  const [descSaved, setDescSaved] = useState(false);
  const descTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  // Label adding
  const [addingLabel, setAddingLabel] = useState(false);
  const [labelDraft, setLabelDraft] = useState("");
  const labelInputRef = useRef<HTMLInputElement>(null);

  // Reset navigation stack when the root task changes
  useEffect(() => {
    setTaskIdStack([]);
  }, [taskId]);

  // Load task, statuses, and custom fields
  useEffect(() => {
    if (!effectiveTaskId) return;
    let cancelled = false;

    async function load() {
      setLoadingFlag(true);
      setEditingTitle(false);
      setEditingDescription(false);
      setEditingHours(false);
      try {
        const task = await fetchTask(effectiveTaskId!);
        if (cancelled) return;
        if (
          statuses.length === 0 ||
          statuses[0]?.project_id !== task.project_id
        ) {
          await fetchStatuses(task.project_id);
        }
        fetchCustomFields(task.project_id).catch(() => {
          // non-fatal
        });
      } catch {
        // error handled by store
      } finally {
        if (!cancelled) {
          if (bornLoading) setSettledTaskId(effectiveTaskId!);
          setLoadingFlag(false);
        }
      }
    }

    void load();
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [effectiveTaskId]);

  // Fetch project members for assignee dropdown
  useEffect(() => {
    if (currentProject) {
      void fetchProjectMembers(currentProject.id);
    }
  }, [currentProject, fetchProjectMembers]);

  // Fetch team directory for assignee name resolution (lazy — only if not cached)
  useEffect(() => {
    if (currentWorkspace && !teamDirectory) {
      void fetchTeamDirectory(currentWorkspace.id);
    }
  }, [currentWorkspace, teamDirectory, fetchTeamDirectory]);

  // Sync local drafts when task changes
  useEffect(() => {
    if (currentTask) {
      setTitleDraft(currentTask.title);
      setDescDraft(currentTask.description ?? "");
      setHoursDraft(
        currentTask.estimated_hours != null
          ? String(currentTask.estimated_hours)
          : "",
      );
    }
  }, [currentTask]);

  // Focus title input when editing starts
  useEffect(() => {
    if (editingTitle) {
      titleInputRef.current?.focus();
      titleInputRef.current?.select();
    }
  }, [editingTitle]);

  // Focus label input when adding
  useEffect(() => {
    if (addingLabel) {
      setTimeout(() => labelInputRef.current?.focus(), 0);
    }
  }, [addingLabel]);

  // Lazy-fetch cost/quality summary when task opens (silent fail — block is hidden on error)
  useEffect(() => {
    if (!effectiveTaskId) {
      setCostSummary(null);
      return;
    }
    let cancelled = false;
    getTaskCostSummary(effectiveTaskId)
      .then((data) => {
        if (!cancelled) setCostSummary(data);
      })
      .catch(() => {
        if (!cancelled) setCostSummary(null);
      });
    return () => {
      cancelled = true;
    };
  }, [effectiveTaskId]);

  // Subtask stack navigation
  const pushTask = useCallback(
    (id: string) => {
      setTaskIdStack((s) => [...s, id]);
      onSubtaskPushed?.();
    },
    [onSubtaskPushed],
  );

  const popTask = useCallback(() => {
    setTaskIdStack((s) => s.slice(0, -1));
  }, []);

  // Inline editors and task field mutation handlers
  const handleTitleSave = useCallback(async () => {
    setEditingTitle(false);
    if (!currentTask || titleDraft.trim() === currentTask.title) return;
    if (!titleDraft.trim()) {
      setTitleDraft(currentTask.title);
      return;
    }
    try {
      await updateTask(currentTask.id, { title: titleDraft.trim() });
      onTaskUpdated?.();
    } catch (err) {
      toast.error(apiErrorMessage(err, t("panel.toast.updateTitleFailed")));
    }
  }, [currentTask, titleDraft, updateTask, onTaskUpdated, t]);

  const handleTitleKeyDown = useCallback(
    (e: KeyboardEvent<HTMLInputElement>) => {
      if (e.key === "Enter") void handleTitleSave();
      if (e.key === "Escape") {
        setEditingTitle(false);
        if (currentTask) setTitleDraft(currentTask.title);
      }
    },
    [handleTitleSave, currentTask],
  );

  const flushDescription = useCallback(async () => {
    if (!currentTask) return;
    const trimmed = descDraft.trim();
    if (trimmed === (currentTask.description ?? "")) return;
    setDescSaving(true);
    try {
      await updateTask(currentTask.id, { description: trimmed || undefined });
      onTaskUpdated?.();
      setDescSaved(true);
      setTimeout(() => setDescSaved(false), 1500);
    } catch (err) {
      toast.error(
        apiErrorMessage(err, t("panel.toast.saveDescriptionFailed")),
      );
    } finally {
      setDescSaving(false);
    }
  }, [currentTask, descDraft, updateTask, onTaskUpdated, t]);

  // Debounced autosave for description (2s after last keystroke)
  useEffect(() => {
    if (!editingDescription) return;
    if (descTimerRef.current) clearTimeout(descTimerRef.current);
    descTimerRef.current = setTimeout(() => {
      void flushDescription();
    }, 2000);
    return () => {
      if (descTimerRef.current) clearTimeout(descTimerRef.current);
    };
  }, [descDraft, editingDescription, flushDescription]);

  const handleDoneDescription = useCallback(() => {
    if (descTimerRef.current) clearTimeout(descTimerRef.current);
    void flushDescription().then(() => setEditingDescription(false));
  }, [flushDescription]);

  const handleCancelDescription = useCallback(() => {
    if (descTimerRef.current) clearTimeout(descTimerRef.current);
    if (currentTask) setDescDraft(currentTask.description ?? "");
    setEditingDescription(false);
  }, [currentTask]);

  const handleStatusChange = useCallback(
    async (statusId: string) => {
      if (!currentTask || statusId === currentTask.status_id) return;
      try {
        await moveTask(currentTask.id, { status_id: statusId });
        if (taskId) await fetchTask(taskId);
        onTaskUpdated?.();
      } catch (err) {
        toast.error(apiErrorMessage(err, t("panel.toast.changeStatusFailed")));
      }
    },
    [currentTask, moveTask, taskId, fetchTask, onTaskUpdated, t],
  );

  const handlePriorityChange = useCallback(
    async (priority: Priority) => {
      if (!currentTask || priority === currentTask.priority) return;
      try {
        await updateTask(currentTask.id, { priority });
        onTaskUpdated?.();
      } catch (err) {
        toast.error(
          apiErrorMessage(err, t("panel.toast.changePriorityFailed")),
        );
      }
    },
    [currentTask, updateTask, onTaskUpdated, t],
  );

  const handleDelegationLevelChange = useCallback(
    async (level: DelegationLevel) => {
      if (!currentTask || level === (currentTask.delegation_level ?? "review")) return;
      try {
        await updateTask(currentTask.id, { delegation_level: level });
        onTaskUpdated?.();
      } catch (err) {
        toast.error(
          apiErrorMessage(err, t("panel.toast.changeDelegationFailed")),
        );
      }
    },
    [currentTask, updateTask, onTaskUpdated, t],
  );

  const handleAssigneeChange = useCallback(
    async (value: string) => {
      if (!currentTask) return;
      try {
        if (value === "unassigned") {
          await updateTask(currentTask.id, {
            assignee_id: null,
            assignee_type: "unassigned",
          });
        } else {
          const [type, id] = value.split(":");
          await updateTask(currentTask.id, {
            assignee_id: id,
            assignee_type: type as AssigneeType,
          });
        }
        onTaskUpdated?.();
      } catch (err) {
        toast.error(
          apiErrorMessage(err, t("panel.toast.changeAssigneeFailed")),
        );
      }
    },
    [currentTask, updateTask, onTaskUpdated, t],
  );

  const handleReviewerChange = useCallback(
    async (value: string) => {
      if (!currentTask) return;
      try {
        if (value === "unassigned") {
          await updateTask(currentTask.id, { clear_reviewer: true });
        } else {
          const [type, id] = value.split(":");
          await updateTask(currentTask.id, {
            reviewer_id: id,
            reviewer_type: type as AssigneeType,
          });
        }
        onTaskUpdated?.();
      } catch (err) {
        toast.error(
          apiErrorMessage(err, t("panel.toast.changeReviewerFailed")),
        );
      }
    },
    [currentTask, updateTask, onTaskUpdated, t],
  );

  const handleDueDateChange = useCallback(
    async (value: string) => {
      if (!currentTask) return;
      try {
        await updateTask(currentTask.id, {
          due_date: value ? fromDateTimeLocal(value) : null,
        });
        onTaskUpdated?.();
      } catch (err) {
        toast.error(
          apiErrorMessage(err, t("panel.toast.changeDueDateFailed")),
        );
      }
    },
    [currentTask, updateTask, onTaskUpdated, t],
  );

  const handleHoursSave = useCallback(async () => {
    setEditingHours(false);
    if (!currentTask) return;
    const num = hoursDraft.trim() === "" ? null : Number(hoursDraft);
    if (num === currentTask.estimated_hours) return;
    try {
      await updateTask(currentTask.id, { estimated_hours: num });
      onTaskUpdated?.();
    } catch (err) {
      toast.error(
        apiErrorMessage(err, t("panel.toast.updateEstimateFailed")),
      );
    }
  }, [currentTask, hoursDraft, updateTask, onTaskUpdated, t]);

  const handleHoursKeyDown = useCallback(
    (e: KeyboardEvent<HTMLInputElement>) => {
      if (e.key === "Enter") void handleHoursSave();
      if (e.key === "Escape") {
        setEditingHours(false);
        setHoursDraft(
          currentTask?.estimated_hours != null
            ? String(currentTask.estimated_hours)
            : "",
        );
      }
    },
    [handleHoursSave, currentTask],
  );

  const handleAddLabel = useCallback(async () => {
    if (!currentTask || !labelDraft.trim()) {
      setAddingLabel(false);
      setLabelDraft("");
      return;
    }
    const newLabel = labelDraft.trim();
    const labels = [...(currentTask.labels ?? []), newLabel];
    setAddingLabel(false);
    setLabelDraft("");
    try {
      await updateTask(currentTask.id, { labels });
      onTaskUpdated?.();
    } catch (err) {
      toast.error(apiErrorMessage(err, t("panel.toast.addLabelFailed")));
    }
  }, [currentTask, labelDraft, updateTask, onTaskUpdated, t]);

  const handleRemoveLabel = useCallback(
    async (label: string) => {
      if (!currentTask) return;
      const labels = (currentTask.labels ?? []).filter((l) => l !== label);
      try {
        await updateTask(currentTask.id, { labels });
        onTaskUpdated?.();
      } catch (err) {
        toast.error(
          apiErrorMessage(err, t("panel.toast.removeLabelFailed")),
        );
      }
    },
    [currentTask, updateTask, onTaskUpdated, t],
  );

  const handleCustomFieldChange = useCallback(
    async (slug: string, newValue: unknown) => {
      if (!currentTask) return;
      try {
        await updateTask(currentTask.id, {
          custom_fields: {
            ...(currentTask.custom_fields ?? {}),
            [slug]: newValue,
          },
        });
        onTaskUpdated?.();
      } catch (err) {
        toast.error(
          apiErrorMessage(err, t("panel.toast.updateFieldFailed")),
        );
      }
    },
    [currentTask, updateTask, onTaskUpdated, t],
  );

  const handleDuplicate = useCallback(async () => {
    if (!currentTask) return;
    try {
      const newTask = await duplicateTask(currentTask);
      onTaskUpdated?.();
      toast.success(t("panel.toast.duplicated"));
      if (newTask?.id) {
        await fetchTask(newTask.id);
      }
    } catch (err) {
      toast.error(apiErrorMessage(err, t("panel.toast.duplicateFailed")));
    }
  }, [currentTask, duplicateTask, fetchTask, onTaskUpdated, t]);

  const currentStatus = currentTask
    ? statuses.find((s) => s.id === currentTask.status_id)
    : null;
  const sortedStatuses = [...statuses].sort((a, b) => a.position - b.position);

  return {
    taskIdStack,
    effectiveTaskId,
    backTask,
    currentTask,
    loading,
    hideEmpty,
    setHideEmpty,
    costSummary,
    dependencies,
    depRefreshKey,
    statuses,
    sortedStatuses,
    currentStatus,
    currentProject,
    projects,
    customFieldDefs,
    projectMembers,
    user,
    currentWorkspace,
    teamDirectory,
    fetchTask,
    updateTask,
    moveTask,
    moveToProject,
    pushTask,
    popTask,
    // Title
    editingTitle,
    setEditingTitle,
    titleDraft,
    setTitleDraft,
    titleInputRef,
    handleTitleSave,
    handleTitleKeyDown,
    // Description
    editingDescription,
    setEditingDescription,
    descDraft,
    setDescDraft,
    descSaving,
    descSaved,
    handleDoneDescription,
    handleCancelDescription,
    // Hours
    editingHours,
    setEditingHours,
    hoursDraft,
    setHoursDraft,
    handleHoursSave,
    handleHoursKeyDown,
    // Labels
    addingLabel,
    setAddingLabel,
    labelDraft,
    setLabelDraft,
    labelInputRef,
    handleAddLabel,
    handleRemoveLabel,
    // Field mutations
    handleStatusChange,
    handlePriorityChange,
    handleDelegationLevelChange,
    handleAssigneeChange,
    handleReviewerChange,
    handleDueDateChange,
    handleCustomFieldChange,
    handleDuplicate,
  };
}
