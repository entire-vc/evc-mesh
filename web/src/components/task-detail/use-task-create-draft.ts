import { type KeyboardEvent, useCallback, useEffect, useRef, useState } from "react";
import { useBlocker } from "react-router";
import { useTranslation } from "react-i18next";
import { useTaskStore } from "@/stores/task";
import { useProjectStore } from "@/stores/project";
import { useCustomFieldStore } from "@/stores/custom-field";
import { useMemberStore } from "@/stores/member";
import { useTemplateStore } from "@/stores/template";
import { apiErrorMessage } from "@/lib/api-error";
import { type PendingImage } from "@/lib/task-artifacts";
import { uploadPendingImages } from "@/lib/pending-images";
import type {
  AssigneeType,
  CreateTaskRequest,
  DelegationLevel,
  Priority,
  Task,
  TaskTemplate,
} from "@/types";

export interface UseTaskCreateDraftOptions {
  isCreateMode: boolean;
  createProjectId?: string;
  createDefaults?: { statusId?: string; dueDate?: string };
  onCreated?: (task: Task) => void;
  onClose?: () => void;
}

/**
 * Manages create-mode draft state, template application, dirty-draft navigation
 * blocking (`beforeunload`, `useBlocker`, `requestClose`), and task creation submit.
 */
export function useTaskCreateDraft({
  isCreateMode,
  createProjectId,
  createDefaults,
  onCreated,
  onClose,
}: UseTaskCreateDraftOptions) {
  const { t } = useTranslation("task");
  const { createTask, updateTask } = useTaskStore();
  const { statuses, fetchStatuses } = useProjectStore();
  const { fetchFields: fetchCustomFields } = useCustomFieldStore();
  const { fetchProjectMembers } = useMemberStore();
  const { templates, fetchTemplates } = useTemplateStore();

  const [draftTitle, setDraftTitle] = useState("");
  const [draftDescription, setDraftDescription] = useState("");
  const [draftPriority, setDraftPriority] = useState<Priority>("none");
  const [draftDelegationLevel, setDraftDelegationLevel] =
    useState<DelegationLevel>("review");
  const [draftLabels, setDraftLabels] = useState<string[]>([]);
  const [draftAddingLabel, setDraftAddingLabel] = useState(false);
  const [draftLabelDraft, setDraftLabelDraft] = useState("");
  const draftLabelInputRef = useRef<HTMLInputElement>(null);
  const [draftStatusId, setDraftStatusId] = useState(
    createDefaults?.statusId ?? "",
  );
  const [draftDueDate, setDraftDueDate] = useState(createDefaults?.dueDate ?? "");
  // "unassigned" | "user:{id}" | "agent:{id}"
  const [draftAssigneeValue, setDraftAssigneeValue] = useState("unassigned");
  const [draftReviewerValue, setDraftReviewerValue] = useState("unassigned");
  const [draftEstimatedHours, setDraftEstimatedHours] = useState("");
  const [draftCustomFields, setDraftCustomFields] = useState<
    Record<string, unknown>
  >({});
  const draftPendingImagesRef = useRef<PendingImage[]>([]);
  const [draftSubmitting, setDraftSubmitting] = useState(false);
  const [draftError, setDraftError] = useState<string | null>(null);

  // Snapshot of what the draft looked like on mount (createDefaults baked in)
  // so pre-filled defaults do not count as a dirty draft.
  const draftInitialRef = useRef({
    statusId: createDefaults?.statusId ?? "",
    dueDate: createDefaults?.dueDate ?? "",
  });

  const isDraftDirty =
    isCreateMode &&
    (draftTitle.trim() !== "" ||
      draftDescription.trim() !== "" ||
      draftPriority !== "none" ||
      draftDelegationLevel !== "review" ||
      draftLabels.length > 0 ||
      draftStatusId !== draftInitialRef.current.statusId ||
      draftDueDate !== draftInitialRef.current.dueDate ||
      draftAssigneeValue !== "unassigned" ||
      draftReviewerValue !== "unassigned" ||
      draftEstimatedHours.trim() !== "" ||
      Object.keys(draftCustomFields).length > 0);

  // Warn on tab close/reload with an unsaved draft.
  useEffect(() => {
    if (!isDraftDirty) return;
    const handler = (e: BeforeUnloadEvent) => {
      e.preventDefault();
      e.returnValue = "";
    };
    window.addEventListener("beforeunload", handler);
    return () => window.removeEventListener("beforeunload", handler);
  }, [isDraftDirty]);

  // Set right before the post-submit redirect in handleCreateSubmit so that
  // navigation isn't caught as discarding the draft.
  const suppressNavBlockRef = useRef(false);

  const blocker = useBlocker(
    useCallback(
      ({ currentLocation, nextLocation }) =>
        isDraftDirty &&
        !suppressNavBlockRef.current &&
        currentLocation.pathname !== nextLocation.pathname,
      [isDraftDirty],
    ),
  );

  useEffect(() => {
    if (blocker.state !== "blocked") return;
    if (window.confirm(t("form.discardConfirm"))) {
      blocker.proceed();
    } else {
      blocker.reset();
    }
  }, [blocker, t]);

  const requestClose = useCallback(() => {
    if (isDraftDirty && !window.confirm(t("form.discardConfirm"))) {
      return;
    }
    onClose?.();
  }, [isDraftDirty, onClose, t]);

  // Create mode: fetch project members, statuses, custom fields, and templates
  useEffect(() => {
    if (!isCreateMode || !createProjectId) return;
    void fetchProjectMembers(createProjectId);
    if (statuses.length === 0 || statuses[0]?.project_id !== createProjectId) {
      void fetchStatuses(createProjectId);
    }
    fetchCustomFields(createProjectId).catch(() => {});
    fetchTemplates(createProjectId).catch(() => {});
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isCreateMode, createProjectId, fetchProjectMembers, fetchStatuses]);

  // Focus draft label input when adding
  useEffect(() => {
    if (draftAddingLabel) {
      setTimeout(() => draftLabelInputRef.current?.focus(), 0);
    }
  }, [draftAddingLabel]);

  const handleDraftAddLabel = useCallback(() => {
    const newLabel = draftLabelDraft.trim();
    setDraftAddingLabel(false);
    setDraftLabelDraft("");
    if (!newLabel) return;
    if (draftLabels.some((l) => l.toLowerCase() === newLabel.toLowerCase())) return;
    setDraftLabels((prev) => [...prev, newLabel]);
  }, [draftLabelDraft, draftLabels]);

  const handleDraftRemoveLabel = useCallback((label: string) => {
    setDraftLabels((prev) => prev.filter((l) => l !== label));
  }, []);

  const handleDraftLabelKeyDown = useCallback(
    (e: KeyboardEvent<HTMLInputElement>) => {
      if (e.key === "Enter") {
        e.preventDefault();
        handleDraftAddLabel();
      }
      if (e.key === "Escape") {
        setDraftAddingLabel(false);
        setDraftLabelDraft("");
      }
    },
    [handleDraftAddLabel],
  );

  const applyTemplate = useCallback((tmpl: TaskTemplate) => {
    if (tmpl.title_template) setDraftTitle(tmpl.title_template);
    if (tmpl.description_template)
      setDraftDescription(tmpl.description_template);
    if (tmpl.priority) setDraftPriority(tmpl.priority as Priority);
    if (tmpl.labels && tmpl.labels.length > 0) setDraftLabels(tmpl.labels);
    if (tmpl.status_id) setDraftStatusId(tmpl.status_id);
    if (tmpl.estimated_hours != null)
      setDraftEstimatedHours(String(tmpl.estimated_hours));
    if (tmpl.custom_fields) setDraftCustomFields(tmpl.custom_fields);
    if (tmpl.assignee_id && tmpl.assignee_type)
      setDraftAssigneeValue(`${tmpl.assignee_type}:${tmpl.assignee_id}`);
  }, []);

  const handleCreateSubmit = useCallback(async () => {
    if (!createProjectId) return;
    if (!draftTitle.trim()) {
      setDraftError(t("form.titleRequired"));
      return;
    }

    setDraftSubmitting(true);
    setDraftError(null);

    try {
      let assigneeId: string | undefined;
      let assigneeType: AssigneeType | undefined;
      if (draftAssigneeValue !== "unassigned") {
        const [type, id] = draftAssigneeValue.split(":");
        assigneeId = id;
        assigneeType = type as AssigneeType;
      }

      let reviewerId: string | undefined;
      let reviewerType: AssigneeType | undefined;
      if (draftReviewerValue !== "unassigned") {
        const [type, id] = draftReviewerValue.split(":");
        reviewerId = id;
        reviewerType = type as AssigneeType;
      }

      const req: CreateTaskRequest = {
        title: draftTitle.trim(),
        description: draftDescription.trim() || undefined,
        priority: draftPriority,
        delegation_level: draftDelegationLevel,
        labels: draftLabels.length > 0 ? draftLabels : undefined,
        assignee_id: assigneeId,
        assignee_type: assigneeType,
        reviewer_id: reviewerId,
        reviewer_type: reviewerType,
        due_date: draftDueDate ? `${draftDueDate}T00:00:00Z` : undefined,
        status_id: draftStatusId || undefined,
        estimated_hours:
          draftEstimatedHours.trim() === ""
            ? undefined
            : Number(draftEstimatedHours),
        custom_fields:
          Object.keys(draftCustomFields).length > 0
            ? draftCustomFields
            : undefined,
      };

      const createdTask = await createTask(createProjectId, req);

      if (draftPendingImagesRef.current.length > 0 && createdTask?.id) {
        const updatedDescription = await uploadPendingImages(
          createdTask.id,
          draftPendingImagesRef.current,
          draftDescription.trim(),
        );
        if (updatedDescription !== draftDescription.trim()) {
          try {
            await updateTask(createdTask.id, { description: updatedDescription });
          } catch {
            // non-fatal: task is created, images are uploaded, link is cosmetic
          }
        }
      }

      suppressNavBlockRef.current = true;
      onCreated?.(createdTask);
    } catch (err) {
      setDraftError(apiErrorMessage(err, t("form.createFailed")));
    } finally {
      setDraftSubmitting(false);
    }
  }, [
    createProjectId,
    draftTitle,
    draftDescription,
    draftPriority,
    draftDelegationLevel,
    draftLabels,
    draftAssigneeValue,
    draftReviewerValue,
    draftDueDate,
    draftStatusId,
    draftEstimatedHours,
    draftCustomFields,
    createTask,
    updateTask,
    onCreated,
    t,
  ]);

  return {
    templates,
    draftTitle,
    setDraftTitle,
    draftDescription,
    setDraftDescription,
    draftPriority,
    setDraftPriority,
    draftDelegationLevel,
    setDraftDelegationLevel,
    draftLabels,
    draftAddingLabel,
    setDraftAddingLabel,
    draftLabelDraft,
    setDraftLabelDraft,
    draftLabelInputRef,
    draftStatusId,
    setDraftStatusId,
    draftDueDate,
    setDraftDueDate,
    draftAssigneeValue,
    setDraftAssigneeValue,
    draftReviewerValue,
    setDraftReviewerValue,
    draftEstimatedHours,
    setDraftEstimatedHours,
    draftCustomFields,
    setDraftCustomFields,
    draftPendingImagesRef,
    draftSubmitting,
    draftError,
    requestClose,
    handleDraftAddLabel,
    handleDraftRemoveLabel,
    handleDraftLabelKeyDown,
    applyTemplate,
    handleCreateSubmit,
  };
}
