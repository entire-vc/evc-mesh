# Native result observer grants

This capability authorizes one native consumer to observe one exact named result
through its own receiver task. It does not grant source-task, artifact-list,
comment, project or mutation access. Existing project memberships and workspace
roles remain unchanged. No credential is issued.

## Routes and authorization

All paths below start with `/api/v1`. Requests present the existing native
workspace `X-Agent-Key`. The task in the path remains subject to ordinary
workspace and project guards. OAuth connectors, extensions, chat delegation,
human/PAT callers, project readers and workspace viewer keys cannot operate an
observer grant. A project member's role is not promoted or demoted by a grant.

| Method and path | Actor and effect |
| --- | --- |
| `POST /tasks/{source}/result-observer-grants` | Current native source assignee/publisher, with source project access; create exact binding. |
| `GET /tasks/{source}/result-observer-grants/{grant}` | Original publisher with current source access, or current native source assignee; audit receipt. |
| `GET /tasks/{receiver}/result-observer-grants/{grant}` | Exact native consumer, still assigned to receiver; recheck source and receiver authority; minimal receipt. |
| `DELETE /tasks/{source}/result-observer-grants/{grant}` | Original publisher with current source access, or current native source assignee; permanent, idempotent revoke. |

POST accepts exactly these fields (unknown keys and trailing JSON are refused):

```json
{
  "receiver_task_id": "<receiver UUID>",
  "consumer_agent_id": "<native receiver assignee UUID>",
  "result_name": "exact result name",
  "result_head_sha": "<full lowercase 40- or 64-digit hex>",
  "result_preview_ref": "https://preview.example/exact",
  "result_publisher_id": "<current native source assignee UUID>"
}
```

Source and receiver must be distinct live tasks in the same live workspace;
both identities must have current native workspace and explicit project access.
Names and preview references preserve exact characters, case and whitespace.
The preview may also be `artifact:<UUID>`. Name length is 1–500 characters and
preview length at most 2048. There is no wildcard matching.

The 201/200 receipt contains `id`, `target_task_id`, `receiver_task_id`,
`consumer_agent_id`, the four exact `result_*` binding fields, `created_at` and
`revoked_at` when revoked. Internal workspace/project pins, source content and
credentials are omitted. Responses use `Cache-Control: no-store`.

An identical POST returns the existing ID (201); it cannot reactivate a revoked
binding or repin a moved task. DELETE returns the same first revocation time on
retry. A new result revision/preview/name is a distinct grant. Unauthorized or
mismatched repository lookups return a generic 404, with no receipt. Credential
and route guards may refuse earlier with 403; malformed bodies return 400/422.

## Receiver protocol

1. The native consumer holds its ordinary receiver checkout and submits
   `POST /tasks/{receiver}/wait` with `on: "result"`, `target_task_id: source`,
   and all four remaining exact `result_*` binding fields. The server discovers
   the grant; a caller cannot supply an authorization ID. Without source read
   or an exact active grant this is refused without a wait/outcome/comment write.
2. Read `GET /tasks/{receiver}/wait?wait_id={wait}` (or the active wait endpoint).
   An active wait contains the existing authoritative `result_snapshot` protocol:
   revision, pending/approved/rejected/conflict outcome, and exact artifact proofs.
   The internal grant ID does not add a `result_*` field to this wire protocol.
3. Publisher submits its ordinary `data` artifact on the source task, with exact
   name and authenticated uploader and the immutable `mesh_named_result` envelope
   documented in [typed outcomes](typed-outcomes.md#named-result-source-and-rollout).
4. Persist the consumer intent, then use
   `POST /tasks/{receiver}/waits/{wait}/resolve` with `resolution: "met"` (or
   `"invalid"` for conflict), `cause`, and `result_claim` version 1. The claim
   includes an intent UUID, `expected_revision`, explicit `receiver_session_id`
   (including null for sessionless waits), and the complete `binding` object.
   A successful server seal is the delivery boundary. Plain met/cause is refused.

Only the exact native consumer can inspect or resolve grant-backed waits.
Runtime consumers use receiver/wait receipts; they must not list source artifacts
or fetch the source card. The ordinary full-source-read result protocol is kept.

Registration, active receipt scans and seal transactions take shared membership
gates, ordered source/receiver task locks, current project/workspace and identity
locks, and the grant row lock. They recheck exact identity, project pins,
workspace, assignment, native standing and revocation. Membership revocation and
workspace-role changes use the exclusive gate. Source or receiver reassignment,
movement, deletion or lost authority refuses a new observation/delivery.

Revoke serializes with seal under those locks and cancels unsealed grant waits,
clearing their receiver wait runtime reference. If revoke wins, seal cannot
commit; if seal wins, its historical manifest stays immutable. Repeating the
original sealed intent is recovery, including after revoke; a different intent
cannot claim that receipt. Reads never rescan an ended wait.

## Rollback and migration

Operational rollback uses the DELETE route as an authorized native source
actor for **every** outstanding grant. Verify each receipt's `revoked_at`, and
the corresponding receiver receipt: unsealed waits must be `cancelled` with no
manifest/snapshot; committed seals must retain their original manifest.
Stop new issuers while performing that rollback. Retain the API's observer
guards: a pre-grant binary cannot enforce exact-consumer access to historical
sealed receipts, even after every grant is revoked.

Operational request shapes, using an existing named credential carrier in the
caller process (never log the header):

```text
POST   {API_BASE}/api/v1/tasks/{SOURCE}/result-observer-grants  [body above]
GET    {API_BASE}/api/v1/tasks/{SOURCE}/result-observer-grants/{GRANT}
GET    {API_BASE}/api/v1/tasks/{RECEIVER}/result-observer-grants/{GRANT}
DELETE {API_BASE}/api/v1/tasks/{SOURCE}/result-observer-grants/{GRANT}
GET    {API_BASE}/api/v1/tasks/{RECEIVER}/wait?wait_id={WAIT}
```

Migration `20261204200_result_observer_grants.sql` is additive. An empty schema
supports the normal `goose -dir migrations down` / `up` roundtrip. Once any
receipt exists, Down deliberately refuses: retain the additive schema. Grant
and revoke records cannot be deleted or rewritten to force Down. The ordinary
previous-image rollback is supported only **before any observer receipt is
created**. After issuance, use authenticated revoke and retain this API or a
reviewed rollback image that preserves the observer receipt guards. Explicit
column lists alone do not make a pre-grant binary safe for historical receipts.

The installed-capability receipt must record the actual API SHA, previous image
and exact deployment/rollback commands, fixture outputs, persisted/idempotent
recovery, and installed Runner version/configuration compatibility. Repository
code or fixture emitters alone do not prove an installed Runner integration.
Production observer issuance is a separate security-gated operation.
