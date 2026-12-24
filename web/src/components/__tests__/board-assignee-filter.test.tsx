import { useState } from "react";
import { describe, it, expect } from "vitest";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { BoardAssigneeFilter } from "@/components/board-assignee-filter";

function Harness({ type = "all", ids = [] }: { type?: string; ids?: string[] }) {
  const [typeFilter, onTypeChange] = useState(type);
  const [selectedIds, onChange] = useState(ids);
  return <>
    <BoardAssigneeFilter {...{ typeFilter, onTypeChange, selectedIds, onChange }} candidates={[
      { id: "alice", name: "Alice with a very long project member name", type: "user" },
      { id: "bob", name: "Bob", type: "user" },
    ]} />
    <output>{JSON.stringify({ typeFilter, selectedIds })}</output>
    <button>Outside</button>
  </>;
}

describe("unified assignee filter", () => {
  it("selects and deselects names through their label text without closing the multiple selection", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: "Assignees" }));
    await user.click(screen.getByText("Alice with a very long project member name"));
    expect(screen.getByRole("dialog")).toBeVisible();
    expect(screen.getByRole("checkbox", { name: /Alice/ })).toBeChecked();
    await user.click(screen.getByText("Bob"));
    expect(screen.getByRole("status")).toHaveTextContent('{"typeFilter":"all","selectedIds":["alice","bob"]}');
    await user.click(screen.getByText("Alice with a very long project member name"));
    await user.click(screen.getByText("Users", { selector: "label span" }));
    expect(screen.getByRole("status")).toHaveTextContent('{"typeFilter":"user","selectedIds":["bob"]}');
    expect(screen.getByRole("dialog")).toBeVisible();
    await user.tab();
    expect(screen.getByRole("checkbox", { name: /Alice/ })).toHaveFocus();
    await user.tab();
    expect(screen.getByRole("checkbox", { name: "Bob" })).toHaveFocus();
    await user.tab();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByRole("button", { name: "Outside" })).toHaveFocus();
  });

  it("separates types from names, keeps multiple ids when changing type, and clears both levels", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: "Assignees" }));
    const dialog = screen.getByRole("dialog", { name: "Filter by Assignee" });
    expect(within(dialog).getByRole("radiogroup")).toBeVisible();
    expect(within(dialog).getByRole("separator")).toBeVisible();
    expect(within(dialog).getAllByRole("radio").map((el) => el.getAttribute("value"))).toEqual(["all", "user", "agent", "unassigned"]);
    await user.click(screen.getByRole("checkbox", { name: /Alice/ }));
    await user.click(screen.getByRole("checkbox", { name: "Bob" }));
    await user.click(screen.getByRole("radio", { name: "Users" }));
    expect(screen.getByRole("status")).toHaveTextContent('{"typeFilter":"user","selectedIds":["alice","bob"]}');
    expect(screen.getByRole("button", { name: /Assignees.*Users.*2/ })).toHaveAttribute("aria-expanded", "true");
    await user.click(screen.getByRole("button", { name: "Clear" }));
    expect(screen.getByRole("status")).toHaveTextContent('{"typeFilter":"all","selectedIds":[]}');
    expect(screen.getAllByRole("checkbox").every((el) => !(el as HTMLInputElement).checked)).toBe(true);
    expect(screen.getByRole("radio", { name: "All" })).toHaveFocus();
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByRole("button", { name: "Assignees" })).toHaveFocus();
  });

  it("restores legacy unassigned unions without changing their meaning or duplicating the option", async () => {
    const user = userEvent.setup();
    render(<Harness ids={["unassigned", "bob"]} />);
    await user.click(screen.getByRole("button", { name: /Assignees/ }));
    expect(screen.getByRole("radio", { name: "All" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "Bob" })).toBeChecked();
    expect(screen.getAllByText("Unassigned")).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Remove unassigned from saved selection" }));
    expect(screen.getByRole("status")).toHaveTextContent('{"typeFilter":"all","selectedIds":["bob"]}');
    expect(screen.getByRole("radio", { name: "Unassigned" })).toHaveFocus();
    await user.click(screen.getByRole("radio", { name: "Unassigned" }));
    expect(screen.getByRole("status")).toHaveTextContent('{"typeFilter":"unassigned","selectedIds":["bob"]}');
  });

  it("opens from the keyboard, navigates types and names, closes with Escape and returns focus", async () => {
    const user = userEvent.setup();
    render(<Harness type="user" ids={["alice"]} />);
    const trigger = screen.getByRole("button", { name: /Assignees/ });
    trigger.focus();
    await user.keyboard("{ArrowDown}");
    expect(screen.getByRole("radio", { name: "Users" })).toHaveFocus();
    await user.keyboard("{ArrowDown}");
    expect(screen.getByRole("radio", { name: "Agents" })).toBeChecked();
    await user.tab();
    expect(screen.getByRole("checkbox", { name: /Alice/ })).toHaveFocus();
    await user.keyboard(" ");
    expect(screen.getByRole("checkbox", { name: /Alice/ })).not.toBeChecked();
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(trigger).toHaveFocus();
    await user.keyboard("{Enter}");
    await user.click(screen.getByRole("button", { name: "Outside" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});
