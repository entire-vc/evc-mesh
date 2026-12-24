import type { KeyboardEvent, RefObject } from "react";
import {
  Bot,
  Clock,
  FolderKanban,
  Hourglass,
  Pencil,
  RefreshCw,
  User,
} from "lucide-react";
import { useTranslation } from "react-i18next";
import { EntityIcon } from "@/components/ui/entity-icon";
import { Input } from "@/components/ui/input";
import { Select } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import { DatePickerPopover } from "@/components/date-picker-popover";
import { DelegationLevelSelect } from "@/components/delegation-level-select";
import { RuntimeStateBadge } from "@/components/runtime-state-badge";
import { RuntimeConstraints } from "@/components/runtime-constraints";
import { VCSLinks } from "@/components/vcs-links";
import { CostQualityBlock } from "@/components/cost-quality-block";
import { TaskMemberSelectOptions } from "./task-member-options";
import {
  isEmptyPropertyValue,
  TaskCustomFieldsRows,
  TaskDodGatesSection,
  TaskHumanGateRow,
  TaskLabelsRow,
} from "./task-properties-extras";
import { readableRuntimeState } from "@/lib/runtime-state";
import {
  formatDate,
  formatRelative,
  priorityConfig,
  toDateTimeLocal,
} from "@/lib/utils";
import type { TaskCostSummary } from "@/lib/api";
import type {
  CustomFieldDefinition,
  DelegationLevel,
  DodGateConfig,
  Priority,
  Project,
  ProjectMemberWithUser,
  RecurringSchedule,
  Task,
  TaskStatus,
  TeamDirectory,
  User as AuthUser,
  Workspace,
} from "@/types";

const PRIORITIES: Priority[] = ["urgent", "high", "medium", "low", "none"];

export interface TaskPropertiesGridProps {
  mode: "create" | "edit";
  hideEmpty: boolean;
  onToggleHideEmpty: () => void;

  // Shared context
  projects: Project[];
  sortedStatuses: TaskStatus[];
  customFieldDefs: CustomFieldDefinition[];
  projectMembers: ProjectMemberWithUser[];
  user: AuthUser | null;
  currentWorkspace: Workspace | null;
  teamDirectory: TeamDirectory | null;

  // Feature toggles (preserve exact TaskPanel vs TaskSlideOver parity)
  showProject?: boolean;
  showReviewer?: boolean;
  showRuntimeState?: boolean;
  showHumanGate?: boolean;
  showRecurring?: boolean;
  dodGates?: DodGateConfig[];

  // Create mode state
  createProjectId?: string;
  createProject?: Project;
  draftStatusId?: string;
  onDraftStatusChange?: (statusId: string) => void;
  draftPriority?: Priority;
  onDraftPriorityChange?: (priority: Priority) => void;
  draftDelegationLevel?: DelegationLevel;
  onDraftDelegationChange?: (level: DelegationLevel) => void;
  draftAssigneeValue?: string;
  onDraftAssigneeChange?: (value: string) => void;
  draftReviewerValue?: string;
  onDraftReviewerChange?: (value: string) => void;
  draftDueDate?: string;
  onDraftDueDateChange?: (value: string) => void;
  draftLabels?: string[];
  onDraftRemoveLabel?: (label: string) => void;
  draftAddingLabel?: boolean;
  onDraftStartAddLabel?: () => void;
  draftLabelDraft?: string;
  onDraftLabelDraftChange?: (value: string) => void;
  onDraftAddLabel?: () => void;
  onDraftLabelKeyDown?: (e: KeyboardEvent<HTMLInputElement>) => void;
  draftLabelInputRef?: RefObject<HTMLInputElement | null>;
  draftEstimatedHours?: string;
  onDraftEstimatedHoursChange?: (value: string) => void;
  draftCustomFields?: Record<string, unknown>;
  onDraftCustomFieldChange?: (slug: string, val: unknown) => void;

  // Edit mode state & callbacks
  currentTask?: Task | null;
  currentStatus?: TaskStatus | null;
  schedules?: RecurringSchedule[];
  costSummary?: TaskCostSummary | null;
  clearingGate?: boolean;
  onClearHumanGate?: () => void;
  onProjectChange?: (projectId: string) => void;
  onStatusChange?: (statusId: string) => void;
  onPriorityChange?: (priority: Priority) => void;
  onDelegationChange?: (level: DelegationLevel) => void;
  onAssigneeChange?: (value: string) => void;
  onReviewerChange?: (value: string) => void;
  onDueDateChange?: (value: string) => void;
  onRemoveLabel?: (label: string) => void;
  addingLabel?: boolean;
  onStartAddLabel?: () => void;
  labelDraft?: string;
  onLabelDraftChange?: (value: string) => void;
  onAddLabel?: () => void;
  onCancelAddLabel?: () => void;
  labelInputRef?: RefObject<HTMLInputElement | null>;
  editingHours?: boolean;
  onStartEditHours?: () => void;
  hoursDraft?: string;
  onHoursDraftChange?: (value: string) => void;
  onHoursSave?: () => void;
  onHoursKeyDown?: (e: KeyboardEvent<HTMLInputElement>) => void;
  onCustomFieldChange?: (slug: string, val: unknown) => void;
  onOpenRecurringHistory?: () => void;
}

/**
 * Unified Properties panel grid shared across TaskPanel (create & edit modes)
 * and TaskSlideOver.
 */
export function TaskPropertiesGrid({
  mode,
  hideEmpty,
  onToggleHideEmpty,
  projects,
  sortedStatuses,
  customFieldDefs,
  projectMembers,
  user,
  currentWorkspace,
  teamDirectory,
  showProject = true,
  showReviewer = true,
  showRuntimeState = true,
  showHumanGate = true,
  showRecurring = true,
  dodGates = [],
  createProjectId,
  createProject,
  draftStatusId = "",
  onDraftStatusChange,
  draftPriority = "none",
  onDraftPriorityChange,
  draftDelegationLevel = "review",
  onDraftDelegationChange,
  draftAssigneeValue = "unassigned",
  onDraftAssigneeChange,
  draftReviewerValue = "unassigned",
  onDraftReviewerChange,
  draftDueDate = "",
  onDraftDueDateChange,
  draftLabels = [],
  onDraftRemoveLabel,
  draftAddingLabel = false,
  onDraftStartAddLabel,
  draftLabelDraft = "",
  onDraftLabelDraftChange,
  onDraftAddLabel,
  onDraftLabelKeyDown,
  draftLabelInputRef,
  draftEstimatedHours = "",
  onDraftEstimatedHoursChange,
  draftCustomFields = {},
  onDraftCustomFieldChange,
  currentTask,
  currentStatus,
  schedules = [],
  costSummary,
  clearingGate = false,
  onClearHumanGate,
  onProjectChange,
  onStatusChange,
  onPriorityChange,
  onDelegationChange,
  onAssigneeChange,
  onReviewerChange,
  onDueDateChange,
  onRemoveLabel,
  addingLabel = false,
  onStartAddLabel,
  labelDraft = "",
  onLabelDraftChange,
  onAddLabel,
  onCancelAddLabel,
  labelInputRef,
  editingHours = false,
  onStartEditHours,
  hoursDraft = "",
  onHoursDraftChange,
  onHoursSave,
  onHoursKeyDown,
  onCustomFieldChange,
  onOpenRecurringHistory,
}: TaskPropertiesGridProps) {
  const { t } = useTranslation("task");
  const isCreateMode = mode === "create";

  if (!isCreateMode && !currentTask) return null;

  const statusValue = isCreateMode ? draftStatusId : currentTask!.status_id;
  const statusDotColor = isCreateMode
    ? sortedStatuses.find((st) => st.id === draftStatusId)?.color
    : currentStatus?.color;

  const priorityValue = isCreateMode ? draftPriority : currentTask!.priority;
  const delegationValue = isCreateMode
    ? draftDelegationLevel
    : currentTask!.delegation_level;

  const assigneeValue = isCreateMode
    ? draftAssigneeValue
    : currentTask!.assignee_id
      ? `${currentTask!.assignee_type}:${currentTask!.assignee_id}`
      : "unassigned";

  const reviewerValue = isCreateMode
    ? draftReviewerValue
    : currentTask!.reviewer_id
      ? `${currentTask!.reviewer_type}:${currentTask!.reviewer_id}`
      : "unassigned";

  const showDueDate =
    !hideEmpty ||
    (isCreateMode
      ? !isEmptyPropertyValue(draftDueDate)
      : !isEmptyPropertyValue(currentTask!.due_date));
  const activeLabels = isCreateMode ? draftLabels : (currentTask!.labels ?? []);
  const showLabels = !hideEmpty || activeLabels.length > 0;
  const showHours =
    !hideEmpty ||
    (isCreateMode
      ? draftEstimatedHours.trim() !== ""
      : currentTask!.estimated_hours != null);
  const showVcsLinks = !hideEmpty || (currentTask?.vcs_link_count ?? 0) > 0;

  const projectIconValue = isCreateMode
    ? createProject?.icon
    : projects.find((p) => p.id === currentTask!.project_id)?.icon;

  const customFieldValues = isCreateMode
    ? draftCustomFields
    : (currentTask!.custom_fields ?? {});

  const runtimeState =
    !isCreateMode && showRuntimeState && currentTask?.runtime_state
      ? readableRuntimeState(currentTask)
      : null;

  const recurringSchedule =
    !isCreateMode && showRecurring && currentTask?.recurring_schedule_id
      ? schedules.find((s) => s.id === currentTask.recurring_schedule_id)
      : undefined;

  return (
    <div className="rounded-lg border border-border bg-muted/20 p-3">
      <div className="mb-2 flex items-center justify-between">
        <span className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
          {t("panel.props.title")}
        </span>
        <button
          type="button"
          className="text-[11px] text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
          onClick={onToggleHideEmpty}
        >
          {hideEmpty ? t("panel.props.showEmpty") : t("panel.props.hideEmpty")}
        </button>
      </div>

      <div className="grid grid-cols-1 items-start gap-y-2.5 sm:grid-cols-[auto_1fr] sm:gap-x-4">
        {/* Project */}
        {showProject && (
          <>
            <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
              <EntityIcon
                value={projectIconValue}
                fallback={FolderKanban}
                className="h-3 w-3"
              />
              {t("panel.props.project")}
            </label>
            {isCreateMode ? (
              <Select
                value={createProjectId ?? ""}
                disabled
                className="h-7 text-xs"
                onChange={() => {}}
              >
                {projects.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
                {createProjectId &&
                  !projects.some((p) => p.id === createProjectId) && (
                    <option value={createProjectId}>
                      {createProject?.name ?? createProjectId}
                    </option>
                  )}
              </Select>
            ) : (
              <Select
                value={currentTask!.project_id}
                onChange={(e) => onProjectChange?.(e.target.value)}
                className="h-7 text-xs"
              >
                {projects.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </Select>
            )}
          </>
        )}

        {/* Status */}
        <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
          {statusDotColor && (
            <span
              className="inline-block h-2 w-2 shrink-0 rounded-full"
              style={{ backgroundColor: statusDotColor }}
            />
          )}
          {t("panel.props.status")}
        </label>
        <Select
          value={statusValue}
          onChange={(e) =>
            isCreateMode
              ? onDraftStatusChange?.(e.target.value)
              : onStatusChange?.(e.target.value)
          }
          className="h-7 text-xs"
        >
          {isCreateMode && (
            <option value="">{t("panel.props.defaultStatus")}</option>
          )}
          {sortedStatuses.map((s) => (
            <option key={s.id} value={s.id}>
              {s.name}
            </option>
          ))}
        </Select>

        {/* Live work state — beside status, never replacing it */}
        {runtimeState && (
          <>
            <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
              {t("panel.props.now")}
            </label>
            <div
              className="flex min-w-0 flex-col gap-1.5 pt-0.5"
              data-testid="runtime-state-row"
            >
              <RuntimeStateBadge state={runtimeState} variant="line" />
              <RuntimeConstraints
                state={runtimeState}
                variant="full"
                hideBriefTarget
              />
            </div>
          </>
        )}

        {/* Human gate */}
        {!isCreateMode && showHumanGate && currentTask?.human_gate && (
          <TaskHumanGateRow
            currentTask={currentTask}
            user={user}
            clearingGate={clearingGate}
            onClearHumanGate={onClearHumanGate}
          />
        )}

        {/* Priority */}
        <label className="pt-1 text-xs text-muted-foreground">
          {t("panel.props.priority")}
        </label>
        <Select
          value={priorityValue}
          onChange={(e) => {
            const p = e.target.value as Priority;
            if (isCreateMode) onDraftPriorityChange?.(p);
            else onPriorityChange?.(p);
          }}
          className="h-7 text-xs"
        >
          {PRIORITIES.map((p) => (
            <option key={p} value={p}>
              {priorityConfig[p].label}
            </option>
          ))}
        </Select>

        {/* Delegation mode */}
        <label className="pt-1 text-xs text-muted-foreground">
          {t("panel.props.delegation")}
        </label>
        <DelegationLevelSelect
          value={delegationValue}
          onChange={(level) =>
            isCreateMode
              ? onDraftDelegationChange?.(level)
              : onDelegationChange?.(level)
          }
        />

        {/* Assignee */}
        <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
          {assigneeValue.startsWith("agent:") ? (
            <Bot className="h-3 w-3" />
          ) : (
            <User className="h-3 w-3" />
          )}
          {t("panel.props.assignee")}
        </label>
        <Select
          value={assigneeValue}
          onChange={(e) =>
            isCreateMode
              ? onDraftAssigneeChange?.(e.target.value)
              : onAssigneeChange?.(e.target.value)
          }
          className="h-7 text-xs"
        >
          <TaskMemberSelectOptions
            emptyLabel={t("panel.props.unassigned")}
            keyPrefix={isCreateMode ? "draft-assignee-" : ""}
            projectMembers={projectMembers}
            user={user}
            currentWorkspace={currentWorkspace}
            teamDirectory={teamDirectory}
            selectedId={isCreateMode ? null : currentTask?.assignee_id}
            selectedType={isCreateMode ? null : currentTask?.assignee_type}
            selectedName={isCreateMode ? null : currentTask?.assignee_name}
          />
        </Select>

        {/* Reviewer */}
        {showReviewer && (
          <>
            <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
              {reviewerValue.startsWith("agent:") ? (
                <Bot className="h-3 w-3" />
              ) : (
                <User className="h-3 w-3" />
              )}
              {t("panel.props.reviewer")}
            </label>
            <Select
              value={reviewerValue}
              onChange={(e) =>
                isCreateMode
                  ? onDraftReviewerChange?.(e.target.value)
                  : onReviewerChange?.(e.target.value)
              }
              className="h-7 text-xs"
            >
              <TaskMemberSelectOptions
                emptyLabel={t("panel.props.noReviewer")}
                keyPrefix={isCreateMode ? "draft-reviewer-" : "reviewer-"}
                projectMembers={projectMembers}
                user={user}
                currentWorkspace={currentWorkspace}
                teamDirectory={teamDirectory}
                selectedId={isCreateMode ? null : currentTask?.reviewer_id}
                selectedType={isCreateMode ? null : currentTask?.reviewer_type}
                selectedName={isCreateMode ? null : currentTask?.reviewer_name}
              />
            </Select>
          </>
        )}

        {/* Due Date */}
        {showDueDate && (
          <>
            <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
              {t("panel.props.dueDate")}
            </label>
            <DatePickerPopover
              value={
                isCreateMode
                  ? draftDueDate || null
                  : currentTask?.due_date
                    ? toDateTimeLocal(currentTask.due_date)
                    : null
              }
              onChange={(val) =>
                isCreateMode
                  ? onDraftDueDateChange?.(val ?? "")
                  : onDueDateChange?.(val ?? "")
              }
              includeTime={!isCreateMode}
              placeholder={t("panel.props.setDueDate")}
            />
          </>
        )}

        {/* Labels */}
        {showLabels && (
          <TaskLabelsRow
            labels={activeLabels}
            addingLabel={isCreateMode ? draftAddingLabel : addingLabel}
            labelDraft={isCreateMode ? draftLabelDraft : labelDraft}
            labelInputRef={isCreateMode ? draftLabelInputRef : labelInputRef}
            onRemoveLabel={isCreateMode ? onDraftRemoveLabel : onRemoveLabel}
            onStartAddLabel={
              isCreateMode ? onDraftStartAddLabel : onStartAddLabel
            }
            onLabelDraftChange={
              isCreateMode ? onDraftLabelDraftChange : onLabelDraftChange
            }
            onAddLabel={isCreateMode ? onDraftAddLabel : onAddLabel}
            onCancelAddLabel={
              isCreateMode
                ? () =>
                    onDraftLabelKeyDown?.({
                      key: "Escape",
                    } as KeyboardEvent<HTMLInputElement>)
                : onCancelAddLabel
            }
          />
        )}

        {/* Estimated hours */}
        {showHours && (
          <>
            <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
              <Hourglass className="h-3 w-3" />
              {t("panel.props.estimate")}
            </label>
            {isCreateMode ? (
              <Input
                type="number"
                value={draftEstimatedHours}
                onChange={(e) => onDraftEstimatedHoursChange?.(e.target.value)}
                min={0}
                step={0.5}
                placeholder={t("panel.props.estimatePlaceholder")}
                className="h-7 w-24 text-xs"
              />
            ) : editingHours ? (
              <Input
                type="number"
                value={hoursDraft}
                onChange={(e) => onHoursDraftChange?.(e.target.value)}
                onBlur={onHoursSave}
                onKeyDown={onHoursKeyDown}
                min={0}
                step={0.5}
                placeholder={t("panel.props.estimatePlaceholder")}
                className="h-7 w-24 text-xs"
              />
            ) : (
              <button
                type="button"
                className="flex items-center gap-1 text-left text-xs hover:text-primary"
                onClick={onStartEditHours}
              >
                {currentTask!.estimated_hours != null ? (
                  <span className="font-medium">
                    {t("panel.props.hoursValue", {
                      value: currentTask!.estimated_hours,
                    })}
                  </span>
                ) : (
                  <span className="text-muted-foreground">
                    {t("panel.props.setEstimate")}
                  </span>
                )}
                <Pencil className="h-2.5 w-2.5 text-muted-foreground" />
              </button>
            )}
          </>
        )}

        {/* Custom fields */}
        <TaskCustomFieldsRows
          customFieldDefs={customFieldDefs}
          customFieldValues={customFieldValues}
          hideEmpty={hideEmpty}
          onFieldChange={
            isCreateMode ? onDraftCustomFieldChange : onCustomFieldChange
          }
        />

        {/* Timestamps (edit mode only) */}
        {!isCreateMode && currentTask && (
          <>
            <div className="flex items-center justify-between gap-2 pt-1 sm:col-span-2">
              <label className="flex shrink-0 items-center gap-1 text-xs text-muted-foreground">
                <Clock className="h-3 w-3" />
                {t("panel.props.created")}
              </label>
              <span className="text-right text-xs">
                {formatDate(currentTask.created_at)}
              </span>
            </div>

            <div className="flex items-center justify-between gap-2 sm:col-span-2">
              <label className="shrink-0 text-xs text-muted-foreground">
                {t("panel.props.updated")}
              </label>
              <span className="text-right text-xs text-muted-foreground">
                {formatRelative(currentTask.updated_at)}
              </span>
            </div>
          </>
        )}

        {/* Recurring (TaskPanel edit mode when scheduled) */}
        {!isCreateMode && showRecurring && currentTask?.recurring_schedule_id && (
          <>
            <div className="my-1 sm:col-span-2">
              <Separator />
            </div>
            <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
              <RefreshCw className="h-3 w-3" />
              {t("panel.recurring.label")}
            </label>
            <div className="space-y-1">
              <p className="text-xs">
                {t("panel.recurring.run")}{" "}
                {currentTask.recurring_instance_number != null
                  ? `#${currentTask.recurring_instance_number}`
                  : ""}{" "}
                {recurringSchedule
                  ? t("panel.recurring.ofSchedule", {
                      title: recurringSchedule.title_template,
                    })
                  : t("panel.recurring.ofRecurring")}
              </p>
              <button
                type="button"
                className="rounded px-1.5 py-0.5 text-xs text-primary transition-colors hover:bg-primary/10"
                onClick={onOpenRecurringHistory}
              >
                {t("panel.recurring.viewHistory")}
              </button>
            </div>
          </>
        )}

        {/* VCS Links (edit mode only) */}
        {!isCreateMode && currentTask && showVcsLinks && (
          <>
            <div className="my-1 sm:col-span-2">
              <Separator />
            </div>
            <div className="sm:col-span-2">
              <VCSLinks taskId={currentTask.id} />
            </div>
          </>
        )}

        {/* Cost & Quality (edit mode only) */}
        {!isCreateMode && costSummary && costSummary.session_count > 0 && (
          <>
            <div className="my-1 sm:col-span-2">
              <Separator />
            </div>
            <div className="sm:col-span-2">
              <CostQualityBlock summary={costSummary} />
            </div>
          </>
        )}

        {/* Definition-of-Done gates */}
        <TaskDodGatesSection
          dodGates={dodGates}
          dodChecks={isCreateMode ? undefined : currentTask?.dod_checks}
        />
      </div>
    </div>
  );
}
