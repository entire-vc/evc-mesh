import { useTranslation } from "react-i18next";
import { BoardAssigneeFilter } from "@/components/board-assignee-filter";
/**
 * BoardToolbar — ClickUp-style controls for the Board page.
 *
 * Layout:
 *   [Group: Status ▾]  [Subtasks]  [Sort ▾]  [Filter ▾]  [Closed]  [Assignees ▾]    [Recurring] [+ New Task]
 *
 * The toolbar only owns its own UI — filtering/grouping state lives in the
 * parent (BoardPage) so the board columns can react to it.
 */

import { useState } from "react";
import { ChevronDown, ChevronUp, ArrowUpDown, Plus, CalendarClock, Filter, Lock, Play, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Select } from "@/components/ui/select";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { cn } from "@/lib/cn";
import {
  TagFilterDropdown,
  CustomFieldFilterDialog,
  type CFFilters,
} from "@/components/view-filters";
import type { CustomFieldDefinition } from "@/types";

// ---------------------------------------------------------------------------
// Assignee candidate — a project member (or a task's legacy assignee) that
// can be picked in the specific-assignee filter.
// ---------------------------------------------------------------------------

export interface AssigneeCandidate {
  id: string;
  name: string;
  type: "user" | "agent";
}

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

export type GroupBy = "status" | "priority" | "assignee";
export type SortBy = "manual" | "updated" | "priority" | "due_date" | "created" | "title";

export interface BoardToolbarProps {
  // GroupBy
  groupBy: GroupBy;
  onGroupByChange: (v: GroupBy) => void;

  // Sort
  sortBy: SortBy;
  onSortByChange: (v: SortBy) => void;

  // Closed toggle
  showClosed: boolean;
  onShowClosedChange: (v: boolean) => void;

  // "Waiting on me" (human_gate=true) toggle
  humanGateOnly: boolean;
  onHumanGateOnlyChange: (v: boolean) => void;

  // "Actually being worked" (runtime_state.kind=working) toggle
  workingOnly?: boolean;
  onWorkingOnlyChange?: (v: boolean) => void;

  // Subtasks toggle
  showSubtasks: boolean;
  onShowSubtasksChange: (v: boolean) => void;

  // Search
  searchQuery: string;
  onSearchQueryChange: (v: string) => void;

  // Priority filter
  priorityFilter: string;
  onPriorityFilterChange: (v: string) => void;

  // Assignee filter
  assigneeFilter: string;
  onAssigneeFilterChange: (v: string) => void;

  // Specific-assignee filter (one or several people/agents)
  assigneeCandidates: AssigneeCandidate[];
  assigneeIdsFilter: string[];
  onAssigneeIdsFilterChange: (ids: string[]) => void;

  // Tag filters
  allTags: string[];
  selectedTags: string[];
  onTagsChange: (tags: string[]) => void;

  // Custom field filters (new CFFilters shape)
  cfFilters: CFFilters;
  onCFFiltersChange: (v: CFFilters) => void;
  filterableFields: CustomFieldDefinition[];

  // Legacy custom field filters (kept for SavedViews compatibility)
  customFieldFilters: Record<string, unknown>;
  onCustomFieldFiltersChange: (v: Record<string, unknown>) => void;

  // New task action
  onNewTask: () => void;
  // Recurring task action (optional)
  onNewRecurring?: () => void;
}

// i18n keys (namespace "board"), resolved at render time.
const GROUP_BY_LABELS: Record<GroupBy, string> = {
  status: "toolbar.group.status",
  priority: "toolbar.group.priority",
  assignee: "toolbar.group.assignee",
};

const SORT_BY_LABELS: Record<SortBy, string> = {
  manual: "toolbar.sort.manual",
  updated: "toolbar.sort.updated",
  priority: "toolbar.sort.priority",
  due_date: "toolbar.sort.dueDate",
  created: "toolbar.sort.created",
  title: "toolbar.sort.title",
};

// ---------------------------------------------------------------------------
// Small toggle button used for Closed / Subtasks
// ---------------------------------------------------------------------------

function ToggleButton({
  active,
  onClick,
  children,
}: {
  active: boolean;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={cn(
        "flex h-8 items-center gap-1.5 rounded-md border px-2.5 text-xs font-medium transition-colors",
        active
          ? "border-primary/50 bg-primary/10 text-primary"
          : "border-border bg-transparent text-muted-foreground hover:bg-muted/60 hover:text-foreground",
      )}
    >
      {children}
    </button>
  );
}

// ---------------------------------------------------------------------------
// Component
// ---------------------------------------------------------------------------

export function BoardToolbar({
  groupBy,
  onGroupByChange,
  sortBy,
  onSortByChange,
  showClosed,
  onShowClosedChange,
  humanGateOnly,
  onHumanGateOnlyChange,
  workingOnly = false,
  onWorkingOnlyChange,
  showSubtasks,
  onShowSubtasksChange,
  searchQuery,
  onSearchQueryChange,
  priorityFilter,
  onPriorityFilterChange,
  assigneeFilter,
  onAssigneeFilterChange,
  assigneeCandidates,
  assigneeIdsFilter,
  onAssigneeIdsFilterChange,
  allTags,
  selectedTags,
  onTagsChange,
  cfFilters,
  onCFFiltersChange,
  filterableFields,
  customFieldFilters: _customFieldFilters,
  onCustomFieldFiltersChange: _onCustomFieldFiltersChange,
  onNewTask,
  onNewRecurring,
}: BoardToolbarProps) {
  const { t } = useTranslation("board");
  const [filtersOpen, setFiltersOpen] = useState(false);

  return (
    <div className="w-full min-w-0 space-y-2">
      {/* Primary row — always visible */}
      <div className="flex flex-wrap items-center gap-2">
        {/* Group By dropdown */}
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="outline" size="sm" className="h-8 gap-1.5 px-2.5 text-xs">
              <span className="text-muted-foreground">{t("toolbar.group.label")}</span>
              {t(GROUP_BY_LABELS[groupBy])}
              <ChevronDown className="h-3 w-3 opacity-60" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="w-40">
            <DropdownMenuLabel className="text-xs">{t("toolbar.group.menuLabel")}</DropdownMenuLabel>
            <DropdownMenuSeparator />
            {(["status", "priority", "assignee"] as GroupBy[]).map((g) => (
              <DropdownMenuItem
                key={g}
                onClick={() => onGroupByChange(g)}
                className={cn("text-sm", groupBy === g && "font-medium text-primary")}
              >
                {t(GROUP_BY_LABELS[g])}
              </DropdownMenuItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>

        {/* Subtasks toggle */}
        <ToggleButton active={showSubtasks} onClick={() => onShowSubtasksChange(!showSubtasks)}>
          {t("toolbar.subtasks")}
        </ToggleButton>

        {/* Sort + secondary filters — hidden on mobile, shown inline on desktop */}
        <div className="hidden md:contents">
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="outline" size="sm" className="h-8 gap-1.5 px-2.5 text-xs">
                <ArrowUpDown className="h-3.5 w-3.5 text-muted-foreground" />
                {t(SORT_BY_LABELS[sortBy])}
                <ChevronDown className="h-3 w-3 opacity-60" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="w-44">
              <DropdownMenuLabel className="text-xs">{t("toolbar.sort.menuLabel")}</DropdownMenuLabel>
              <DropdownMenuSeparator />
              {(["manual", "updated", "priority", "due_date", "created", "title"] as SortBy[]).map((s) => (
                <DropdownMenuItem
                  key={s}
                  onClick={() => onSortByChange(s)}
                  className={cn("text-sm", sortBy === s && "font-medium text-primary")}
                >
                  {t(SORT_BY_LABELS[s])}
                </DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>

          <Select value={priorityFilter} onChange={(e) => onPriorityFilterChange(e.target.value)} className="h-8 w-auto min-w-36 max-w-52 text-xs">
            <option value="all">{t("toolbar.priority.all")}</option>
            <option value="urgent">{t("priority.urgent")}</option>
            <option value="high">{t("priority.high")}</option>
            <option value="medium">{t("priority.medium")}</option>
            <option value="low">{t("priority.low")}</option>
            <option value="none">{t("priority.none")}</option>
          </Select>

          <TagFilterDropdown allTags={allTags} selectedTags={selectedTags} onChange={onTagsChange} />
          <CustomFieldFilterDialog fields={filterableFields} filters={cfFilters} onChange={onCFFiltersChange} />

          <ToggleButton active={showClosed} onClick={() => onShowClosedChange(!showClosed)}>
            {t("toolbar.closed")}
          </ToggleButton>

          <ToggleButton active={humanGateOnly} onClick={() => onHumanGateOnlyChange(!humanGateOnly)}>
            <Lock className="h-3 w-3" aria-hidden="true" />
            {t("toolbar.waitingOnMe")}
          </ToggleButton>

          {onWorkingOnlyChange && (
            <ToggleButton active={workingOnly} onClick={() => onWorkingOnlyChange(!workingOnly)}>
              <Play className="h-3 w-3" aria-hidden="true" />
              {t("filter.reallyWorking")}
            </ToggleButton>
          )}

          <BoardAssigneeFilter
            typeFilter={assigneeFilter}
            onTypeChange={onAssigneeFilterChange}
            candidates={assigneeCandidates}
            selectedIds={assigneeIdsFilter}
            onChange={onAssigneeIdsFilterChange}
          />
        </div>

        {/* Mobile filter toggle */}
        <Button
          variant="outline"
          size="sm"
          className="h-8 gap-1.5 px-2.5 text-xs md:hidden"
          onClick={() => setFiltersOpen(!filtersOpen)}
        >
          <Filter className="h-3.5 w-3.5" />
          {t("toolbar.filters")}
          {filtersOpen ? <ChevronUp className="h-3 w-3" /> : <ChevronDown className="h-3 w-3" />}
        </Button>

        {/* Spacer — only on desktop */}
        <div className="hidden sm:flex sm:flex-1" />

        <div className="flex shrink-0 items-center gap-2">
          {onNewRecurring && (
            <Button size="sm" variant="outline" className="h-8 w-8 p-0" onClick={onNewRecurring} title={t("toolbar.newRecurring")} aria-label={t("toolbar.newRecurring")}>
              <CalendarClock className="h-4 w-4" aria-hidden="true" />
            </Button>
          )}
          <Button size="sm" className="h-8 w-8 p-0" onClick={onNewTask} title={t("toolbar.newTask")} aria-label={t("toolbar.newTask")}>
            <Plus className="h-4 w-4" aria-hidden="true" />
          </Button>
        </div>
      </div>

      {searchQuery && (
        <div className="flex min-w-0 items-center gap-2" aria-label={t("toolbar.activeFilters")}>
          <button
            type="button"
            onClick={() => onSearchQueryChange("")}
            title={t("toolbar.clearSearch", { query: searchQuery })}
            aria-label={t("toolbar.clearSearch", { query: searchQuery })}
            className="flex min-w-0 max-w-full items-center gap-1.5 rounded-md border border-primary/50 bg-primary/10 px-2 py-1 text-xs text-primary"
          >
            <span className="truncate">{t("toolbar.activeSearch", { query: searchQuery })}</span>
            <X className="h-3 w-3 shrink-0" aria-hidden="true" />
          </button>
        </div>
      )}

      {/* Mobile expanded filters */}
      {filtersOpen && (
        <div className="flex flex-wrap items-center gap-2 md:hidden">
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="outline" size="sm" className="h-8 gap-1.5 px-2.5 text-xs">
                <ArrowUpDown className="h-3.5 w-3.5 text-muted-foreground" />
                {t(SORT_BY_LABELS[sortBy])}
                <ChevronDown className="h-3 w-3 opacity-60" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" className="w-44">
              <DropdownMenuLabel className="text-xs">{t("toolbar.sort.menuLabel")}</DropdownMenuLabel>
              <DropdownMenuSeparator />
              {(["manual", "updated", "priority", "due_date", "created", "title"] as SortBy[]).map((s) => (
                <DropdownMenuItem
                  key={s}
                  onClick={() => onSortByChange(s)}
                  className={cn("text-sm", sortBy === s && "font-medium text-primary")}
                >
                  {t(SORT_BY_LABELS[s])}
                </DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>

          <Select value={priorityFilter} onChange={(e) => onPriorityFilterChange(e.target.value)} className="h-8 w-auto min-w-32 max-w-52 text-xs">
            <option value="all">{t("toolbar.priority.all")}</option>
            <option value="urgent">{t("priority.urgent")}</option>
            <option value="high">{t("priority.high")}</option>
            <option value="medium">{t("priority.medium")}</option>
            <option value="low">{t("priority.low")}</option>
            <option value="none">{t("priority.none")}</option>
          </Select>

          <TagFilterDropdown allTags={allTags} selectedTags={selectedTags} onChange={onTagsChange} />
          <CustomFieldFilterDialog fields={filterableFields} filters={cfFilters} onChange={onCFFiltersChange} />

          <ToggleButton active={showClosed} onClick={() => onShowClosedChange(!showClosed)}>
            {t("toolbar.closed")}
          </ToggleButton>

          <ToggleButton active={humanGateOnly} onClick={() => onHumanGateOnlyChange(!humanGateOnly)}>
            <Lock className="h-3 w-3" aria-hidden="true" />
            {t("toolbar.waitingOnMe")}
          </ToggleButton>

          {onWorkingOnlyChange && (
            <ToggleButton active={workingOnly} onClick={() => onWorkingOnlyChange(!workingOnly)}>
              <Play className="h-3 w-3" aria-hidden="true" />
              {t("filter.reallyWorking")}
            </ToggleButton>
          )}

          <BoardAssigneeFilter
            typeFilter={assigneeFilter}
            onTypeChange={onAssigneeFilterChange}
            candidates={assigneeCandidates}
            selectedIds={assigneeIdsFilter}
            onChange={onAssigneeIdsFilterChange}
          />
        </div>
      )}
    </div>
  );
}
