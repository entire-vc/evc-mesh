import { describe, it, expect, vi } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import { BoardToolbar, type BoardToolbarProps } from "@/components/board-toolbar";

function baseProps(overrides: Partial<BoardToolbarProps> = {}): BoardToolbarProps {
  return {
    groupBy: "status",
    onGroupByChange: vi.fn(),
    sortBy: "manual",
    onSortByChange: vi.fn(),
    showClosed: false,
    onShowClosedChange: vi.fn(),
    humanGateOnly: false,
    onHumanGateOnlyChange: vi.fn(),
    showSubtasks: false,
    onShowSubtasksChange: vi.fn(),
    searchQuery: "",
    onSearchQueryChange: vi.fn(),
    priorityFilter: "all",
    onPriorityFilterChange: vi.fn(),
    assigneeFilter: "all",
    onAssigneeFilterChange: vi.fn(),
    assigneeCandidates: [],
    assigneeIdsFilter: [],
    onAssigneeIdsFilterChange: vi.fn(),
    allTags: [],
    selectedTags: [],
    onTagsChange: vi.fn(),
    cfFilters: {},
    onCFFiltersChange: vi.fn(),
    filterableFields: [],
    customFieldFilters: {},
    onCustomFieldFiltersChange: vi.fn(),
    onNewTask: vi.fn(),
    ...overrides,
  };
}

describe("BoardToolbar dropdown triggers", () => {
  it("keeps restored text filters visible and individually clearable without a second search input", () => {
    const onSearchQueryChange = vi.fn();
    render(<BoardToolbar {...baseProps({ searchQuery: "saved needle", onSearchQueryChange })} />);
    expect(screen.queryByRole("textbox")).toBeNull();
    expect(screen.getByText("Search: saved needle")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Clear search filter: saved needle" }));
    expect(onSearchQueryChange).toHaveBeenCalledWith("");
  });

  it("opens the existing recurring action with a localized accessible name and calendar-clock icon", () => {
    const onNewRecurring = vi.fn();
    render(<BoardToolbar {...baseProps({ onNewRecurring })} />);
    const button = screen.getByRole("button", { name: "New recurring task" });
    expect(button).toHaveAttribute("title", "New recurring task");
    expect(button.querySelector(".lucide-calendar-clock")).not.toBeNull();
    fireEvent.click(button);
    expect(onNewRecurring).toHaveBeenCalledOnce();
    expect(screen.getByRole("button", { name: "New Task" })).toBeVisible();
  });

  it("nests no <button> inside another <button> (Group / Sort triggers)", () => {
    render(<BoardToolbar {...baseProps()} />);
    expect(document.querySelectorAll("button button")).toHaveLength(0);
  });

  it("Group by dropdown opens and selecting an option calls onGroupByChange", () => {
    const onGroupByChange = vi.fn();
    render(<BoardToolbar {...baseProps({ onGroupByChange })} />);

    fireEvent.click(screen.getByRole("button", { name: /Group:\s*Status/i }));
    fireEvent.click(screen.getByText("Priority"));

    expect(onGroupByChange).toHaveBeenCalledWith("priority");
  });

  it("Sort dropdown opens and selecting an option calls onSortByChange", () => {
    const onSortByChange = vi.fn();
    render(<BoardToolbar {...baseProps({ onSortByChange })} />);

    const sortTrigger = screen.getAllByRole("button", { name: /Manual/i })[0];
    if (!sortTrigger) throw new Error("sort trigger not found");
    fireEvent.click(sortTrigger);
    const sortOption = screen.getAllByText("Last Updated")[0];
    if (!sortOption) throw new Error("sort option not found");
    fireEvent.click(sortOption);

    expect(onSortByChange).toHaveBeenCalledWith("updated");
  });

  it("Waiting on me toggle calls onHumanGateOnlyChange with the flipped value", () => {
    const onHumanGateOnlyChange = vi.fn();
    render(<BoardToolbar {...baseProps({ humanGateOnly: false, onHumanGateOnlyChange })} />);

    fireEvent.click(screen.getByRole("button", { name: /Waiting on me/i }));

    expect(onHumanGateOnlyChange).toHaveBeenCalledWith(true);
  });
});

describe("BoardToolbar working-only filter", () => {
  it("is hidden without a handler and toggles when wired", () => {
    const { rerender } = render(<BoardToolbar {...baseProps()} />);
    expect(screen.queryAllByText("Actually working")).toHaveLength(0);
    const onWorkingOnlyChange = vi.fn();
    rerender(<BoardToolbar {...baseProps({ workingOnly: false, onWorkingOnlyChange })} />);
    fireEvent.click(screen.getAllByText("Actually working")[0]!);
    expect(onWorkingOnlyChange).toHaveBeenCalledWith(true);
  });
});
