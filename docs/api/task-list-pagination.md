# Consistent task-list pagination

Start a project task walk with
`GET /api/v1/projects/:project_id/tasks?snapshot=true&page_size=20`.
The response contains `next_cursor` when more rows remain. Send that value as
`cursor` on the next request, keeping the project, filters, sort and page size
unchanged. Omit the cursor to start a new walk.

The snapshot fixes membership, order and task payloads at the first query.
Updates, insertions and deletions during the walk do not invalidate it or
change its remaining rows. Snapshots live in PostgreSQL for 15 minutes and
survive an API restart. A cursor is scoped to the requesting principal and
query. An expired or mismatched cursor returns `410 task_list_snapshot_expired`;
malformed cursors return `400`. Restart a walk without a cursor after expiry.

Each snapshot is limited to 10,000 cards and 64 MiB of serialized task data.
A larger query returns `422 task_list_snapshot_too_large`; narrow its filters.
Expired snapshots are removed in bounded batches when new walks start.

`snapshot_cursor` identifies the start of the returned page. Compact consumers
that show fewer rows can continue at that snapshot ID plus the number of rows
actually shown, retaining the original page size. The MCP tool handles this
automatically and starts snapshot walks by default for project-scoped calls.

Existing `page` and `list_revision` requests retain their legacy behavior.
Workspace search does not support snapshot cursors.
