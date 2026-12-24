# Project board controls and project menu

Automated coverage: `board-drag-filter.spec.ts` (saved text filtering, header
search by title and short ID, recurring dialog, Updates/Statistics/Calendar,
direct URLs and active menu state); component tests cover combined assignees,
legacy unions, keyboard focus and the stable TokenLedger ID.

Browser acceptance uses a real API and two real projects in the same workspace:
TokenLedger is enabled and bound in one, disabled in the control. Use distinct
owned tasks assigned to a user, an agent and nobody; add enough project members
to overflow the filter list, including a long display name. Run each step in
ru/en at 1440×900 and 393×852. Do not intercept task, member, saved-view or
extension responses. Capture the old and new UI at the same viewport and locale.

1. One visible task search lives in the header; the board toolbar has no text
   input. Enter a unique title, open the exact task, return and repeat with its
   short ID. Assert the destination task ID and rendered title.
2. Open the single Assignees button (inside Filters on mobile). Assert four
   type radios followed by a separator and specific-name checkboxes. ArrowDown
   from the trigger focuses the current type. Arrow keys change type and the
   exact task-ID set; Tab reaches names and Space toggles them.
3. Select a user and an agent: the result contains exactly their two tasks.
   Change type to Users and then Agents: each result contains its one matching
   task, with both names still selected. Type and names retain AND semantics.
   Unassigned combined with these IDs is empty. Clear restores all three tasks
   and clears both levels. Escape closes and returns focus to the trigger,
   including immediately after Clear or removing a legacy Unassigned selection.
4. Persist and re-read board views containing `assignee: "unassigned"`,
   `assignee_ids: [userId, "unassigned"]` and `search: uniqueTitle`.
   Apply each via the project menu and assert the exact resulting IDs.
   Unassigned appears once. The restored search has a visible clear chip;
   removing it restores the baseline card set. Reset filters clears both
   assignee levels and the saved text restriction.
5. At 393 px, long names truncate inside the panel with their full title;
   the panel stays inside the viewport. Scroll and keyboard-focus the last
   member. The member list scrolls without widening the page. Tab outside
   closes the panel; reopening retains selection.
6. The CalendarClock button has the localized name/tooltip New recurring task /
   Создать повторяемую задачу. Clicking opens the existing schedule dialog.
   Standard New Task remains adjacent.
7. With the project menu closed, Updates, Statistics and Token spend have no
   top buttons. Open it: they occur in that order. Each opens its original
   route (`/updates`, `/stats`, `/x/tokenledger`) and renders its screen. The
   selected menu item has `aria-current="page"`; the closed trigger indicates
   the active section. Reload each direct URL and repeat. Calendar uses its
   existing responsive top-button/menu placement and opens `/calendar`.
8. Open the control project: Token spend is absent, while Updates/Statistics
   remain available as positive controls. Return to the enabled project and
   verify Token spend and its real embedded screen are still available.

Attach 1440/393 before/after, open assignee filter and active menu screenshots;
record exact task sets and saved-view re-read results. After normal deployment,
A reviewer repeats the same matrix on `mesh.example.invalid`.
