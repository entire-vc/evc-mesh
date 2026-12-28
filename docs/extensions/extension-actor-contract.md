# External extension contract

What an external extension (`runtime: external`) can rely on: the calls Mesh
makes to the service, the routes the extension actor reaches with its `ext_`
token, and the event bodies. The reference implementation is
[`examples/external-extension`](../../examples/external-extension); Mesh's tests
drive it with the real senders, so the reference and this page cannot drift
apart silently.

```
go test ./internal/... -run 'Contract|RefExt'
```

## Calls Mesh makes to the service

The install, token and event calls are `POST` with JSON, `X-Mesh-Timestamp`
(Unix seconds) and `X-Mesh-Signature` = hex HMAC-SHA256 of
`"{timestamp}.{body}"` with the workspace signing secret. The health probe is
a bodyless `GET`.

| Call | Body | Answer Mesh expects | Pinned by |
|---|---|---|---|
| install (`install_path`) | `extension_id`, `version`, `workspace_id`, `signing_secret`, `events`, `events_path`, `install_code`?, `signature_version`?, `settings`? — signed with the secret it carries; see [Workspace settings](#workspace-settings) | 2xx | `internal/extensions/external/refext_contract_test.go` |
| token (`token_path`) | `extension_id`, `workspace_id`, `extension_token`; each delivery has a strictly newer timestamp | 200 `{"ok":true}`; anything else keeps the previous token | same |
| event (`events_path`) | the event body plus `workspace_id`; headers `X-Mesh-Event` (public name) and `X-Mesh-Delivery` (same on every retry of one delivery) | 2xx; otherwise retried after 1, 5, 25 s | `internal/service/refext_delivery_contract_test.go` |
| health (`health_path`) | `GET`, no body | 200 | `refext_contract_test.go` |

### Workspace settings

`settings` is an object with the workspace's current values of the fields the
manifest declares under `settings.workspace` (inline or a `#/schemas/<name>`
ref), for example `{"service_url": "https://…", "approvals_via_mesh": false}`.

- **When.** On every install call: at connect, after
  `PATCH /workspaces/{ws}/extensions/{id}/settings` (and enable), on a re-key and
  when a health check repeats an install that did not get through. A changed
  setting is therefore always followed by an install carrying it; treat the
  latest accepted install as the current settings and replace the stored ones
  with it (a field that is not in `settings` is not set).
- **Never secrets.** A field marked `x-secret` is never sent, neither its key
  nor its value; keys the manifest does not declare are not sent either.
- **Empty object** `"settings": {}` when the manifest declares
  `settings.workspace` (even with no properties) but none of its fields is set
  (never saved, or reset to defaults), from
  extension API 1.1 (`mesh_api` `>=1.1`). Treat it as "every setting at its
  default"; replace what you stored.
- **Absent** only when the manifest does not declare `settings.workspace`: such a
  body is exactly the one earlier Mesh versions sent. A Mesh older than 1.1
  also omits the key when no setting is set, so an extension that must tell a
  reset from an old Mesh declares `"mesh_api": ">=1.1 <2"`.
- **Unknown keys.** A service must ignore keys it does not know in `settings`
  and in the body itself, as for every call on this page.
- **Repeat with the same secret.** The install that carries changed settings is
  signed with the workspace secret the service already holds; accept it
  without an install code (the reference service does).

Pinned by `internal/extensions/external/settings_test.go`,
`internal/service/extension_external_settings_test.go` and
`refext_contract_test.go`.

A status move is delivered as `task.moved` (internally `task.status_changed`).
Screens get the context token described in [ui-iframe.md](./ui-iframe.md),
pinned by `internal/extensions/uictx/refext_contract_test.go`.

## Event bodies

| Event | Keys |
|---|---|
| `task.created` | `task_id`, `project_id`, `title`, `priority`, `assignee_id`, `status_id` |
| `task.updated` | `task_id`, `project_id`, `changes` |
| `task.moved` | `task_id`, `project_id`, `old_status_id`, `new_status_id` |
| `task.assigned` | `task_id`, `project_id`, `assignee_id`, `assignee_type` |
| `project.created`, `project.updated` | `workspace_id`, `project_id`, `slug`, `name`, `is_archived` |
| `project.member.added`, `project.member.updated`, `project.member.removed` | `workspace_id`, `project_id`, `user_id`, `role` |
| `workspace.member.added`, `workspace.member.updated`, `workspace.member.removed` | `workspace_id`, `user_id`, `role` |

Membership events identify a user. An update carries the saved role, and a
removal carries the role of the deleted membership. Project-bound connections
receive project membership events for their bound projects. Workspace
membership events go to workspace-scoped connections. Deliveries follow the
signing contract in [webhooks.md](../webhooks.md). Consumers can reconcile
their membership state with [the hierarchy export](./api.md#hierarchy-export).

Pinned by `internal/service/public_event_payload_contract_test.go` and
`internal/service/webhook_extension_delivery_test.go`. The full
list of public event names is `internal/extensions/events.go`.

## Extension actor routes

Authenticated with `Authorization: Bearer ext_…`.

| Route | Pinned |
|---|---|
| `GET /ext/me` | `actor` (`ext:<id>@<workspace>`), `actor_id`, `extension_id`, `connection_id`, `workspace_id`, `capabilities` (consented and declared by the installed manifest, grouped by kind), `violations.{count,last_at,last}`; the token is never echoed; 403 for any other principal |
| `POST /ext/me/token/rotate` | `extension_token`, `token_prefix`, `token_length`, `actor`, `actor_id`, `connection_id`, `workspace_id`, `previous_valid_for`, `previous_valid_until`; `Cache-Control: no-store` |
| `DELETE /ext/me/token/previous` | 204 |

Pinned by `internal/handler/extension_actor_contract_test.go`.

Every other route an extension reaches is listed, with the capability it
needs, in `extensionRouteCapabilities` (`internal/middleware/extension_auth.go`).
A route outside the list, or one whose capability was not consented, answers
403 and counts as a violation. The list as published is pinned by
`internal/middleware/extension_routes_contract_test.go`, together with the
routes that stay closed to extensions by design (deciding a human gate,
checkout, workspace administration).

A project's statuses are read with `GET /projects/:proj_id/statuses`
(`projects:read`): the status array of the project, ordered by position, also
for a project that has no tasks yet. `GET /tasks/:task_id/statuses`
(`tasks:read`) answers the same for the project of a task. Creating, editing
and reordering statuses (`POST /projects/:proj_id/statuses`, `PATCH
/projects/:proj_id/statuses/:status_id`, `PUT
/projects/:proj_id/statuses/reorder`) stay closed to extensions: 403. A
project-bound connection reads only the statuses of its bound projects.

## Rights after a manifest update

The rights of an `ext_` token are the extension actor's capability snapshot
narrowed to what the installed manifest declares, on every request:

- an instance update that **adds** rights changes nothing for the token, the
  install handshake (`events`) or event delivery until the workspace consents
  to that release (`POST /workspaces/{ws}/extensions/{id}/consent`, see
  [api.md](./api.md#re-consent-to-a-newer-manifest)). The consent replaces the
  snapshot in the same transaction as the consent record; the token, actor id
  and connection stay, and the same token has the added rights on its next
  request;
- an update that **drops** rights takes them away at once; a later rollback
  does not bring them back unless the workspace consents to them again;
- after the consent Mesh repeats the install call with the consented events;
  if it fails, the consent stands and the next health check retries it.

`GET /ext/me` `capabilities` is this effective set, so a service that wants to
know whether its new rights are active reads it there (for example after the
install call arrives with new `events`) instead of assuming them from its own
manifest. Pinned by `internal/service/extension_reconsent_db_test.go` and
`internal/extensions/external/reconsent_test.go`.

## What is a breaking change

Breaking, and raises `ExtensionsAPIVersion` (see [api-version.md](./api-version.md)):

- a field removed or renamed in a call Mesh makes, or a header renamed;
- a different signature scheme, or `X-Mesh-Delivery` changing between retries;
- a key removed or renamed in an event body, or an event renamed;
- a route removed from the extension list or moved to another capability;
- a key removed or renamed in the `/ext/me*` answers, or a status code changed.

Not breaking: new keys, new events, new routes for extensions. Receivers must
ignore unknown keys.

A contract test that turns red is the signal: either the change is a
regression, or it is breaking and needs the ADR and version bump. Never edit a
pinned table to match without one of the two.
