# Conditional rule assignment

`POST /tasks/{id}/assign` accepts an optional `assignment_deadline`. Supplying it
requires `source: "rule"` and a nonzero `assignee_id`. Use a UTC RFC 3339 timestamp
with `Z` or `+00:00` and up to six fractional digits. Omission selects ordinary
assignment. JSON null, an invalid timestamp or an incompatible assignment returns
HTTP 400. The normal permission, principal and human pin checks apply.

```json
{
  "source": "rule",
  "assignee_type": "agent",
  "assignee_id": "a1025062-1043-4114-bfd9-6ade79a25f80",
  "expected_version": 42,
  "expected_updated_at": "2026-12-26T09:00:00.123456Z",
  "assignment_deadline": "2026-12-26T09:01:00Z"
}
```

Use the task snapshot for the optional compare-and-set fields. Both must match
when supplied. Under the workspace completion graph lock and the task row lock,
Mesh checks the snapshot, active `blocks` conditions and the stored runtime state.
A PUT to `/tasks/{id}/runtime-state` can change that state without changing either
CAS field. A stored `kind: "waiting"` returns `assignment_blocked` until the state
changes or is cleared. As in Board's `declared_wait`, the computed `stale` flag
does not release the hold. The reviewer handoff is allowed in status category
`review` when both `ref` and `until` are absent and `reason` is exactly
`Ожидает назначения независимого ревьюера`. The usual dependency and deadline
checks still apply.

PostgreSQL evaluates `clock_timestamp() < assignment_deadline` in the assignment
update. A retry with the same principal, type and source checks the guard
without writing another assignment or sending notifications.

| HTTP | Response |
| --- | --- |
| 200 | Current task |
| 409 | `{"code":"assignment_blocked","error_code":"assignment_blocked"}` |
| 409 | `{"code":"assignment_expired","error_code":"assignment_expired"}` |
| 409 | Existing `cas_conflict` with current task values |
| 422 | Existing `assignment_pinned` for a human pin |

For a valid rule, a stale snapshot takes precedence over a hold, and a hold
takes precedence over expiry. On conflict, refresh the snapshot and obtain
a new admission decision before retrying.
