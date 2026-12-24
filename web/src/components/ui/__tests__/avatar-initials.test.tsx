import { describe, expect, it } from "vitest";
import { render } from "@testing-library/react";
import { Avatar } from "@/components/ui/avatar";

/**
 * Initials used to be the first character of every space-separated word, so a
 * display name like "Hugh (QA Mesh)" rendered as "H(". Only letters and digits
 * may become initials, in any script.
 */
describe("Avatar initials", () => {
  function initialsOf(name: string) {
    const { container } = render(<Avatar name={name} />);
    return container.textContent;
  }

  it.each([
    ["Hugh (QA Mesh)", "HQ"],
    ["  Bob  ", "B"],
    ["(x)", "X"],
    ["Алиса С", "АС"],
    ["ada lovelace", "AL"],
    ["agent-7 #2", "A2"],
  ])("%j -> %j", (name, expected) => {
    expect(initialsOf(name)).toBe(expected);
  });

  it("never renders punctuation", () => {
    for (const name of ["(x)", "- dash", "« quoted »", "Hugh (QA Mesh)"]) {
      expect(initialsOf(name)).toMatch(/^[\p{L}\p{N}]+$/u);
    }
  });
});
