# Agent runtime integration — schema and API v2

Status: implementation contract. Routes below are planned until the accompanying
backend implementation is merged and deployed. This document grants no launch
permission. Runtime adapters and handoff remain external controller responsibilities.

The integration provider is `agent_runtime`. It uses the existing workspace
`integration_configs` connection and existing `agent_workspace_grants`. One
connection contains several controller instances; it is not one controller per
workspace. Project integrations keep their existing meaning. Agent bindings add a
second binding type; they never duplicate agent identity or Mesh key material.

## Connection and resource ownership

`docs/api/agent-runtime.schema.json` specifies the desired catalog. It is strict:
unknown fields are rejected, including credentials, arbitrary settings and client
claims of launch/QA authorization. Credentials are opaque references to controller
storage, never secret values or host file contents. A catalog belongs to its resource
owner workspace. Resource ownership and receiving-workspace admission are checked
separately. Receiving membership alone never authorizes editing or spending a
foreign resource. Owner administration requires a human workspace owner/admin.

Controllers have independent IDs, host/version/capabilities and an explicitly bound
reporter grant. One physical controller may have connections to several workspaces;
it authenticates each using that workspace's grant. Accounts identify provider
resources, not emails. Each execution mode maps an account to all applicable pools.
Pool identity is canonical `(owner workspace, provider, resource_ref)` across
controllers/connections; aliases resolve to that identity before admission or
reservation. Multiple credentials or hosts do not increase capacity. Numerical
thresholds are explicit verified adapter settings, never invented defaults.

Each binding contains the exact `agent_id`, `workspace_id`, `grant_id`, permitted
profile IDs and routing policy. Grant existence, matching identities, revocation,
receiving-workspace admission and resource-owner permission are freshly checked.
No home-key fallback is allowed. Revoking one grant blocks its new admissions while
leaving another valid grant independent. Resource summaries returned to a receiver
contain only its permitted profiles and availability, never foreign tasks or keys.
Receiver admission is separately persisted and defaults to denied, including
rotation/reinvitation of a stable grant ID. Its internal grant-key fingerprint
never appears in API output. Catalog content changes also require renewed
receiving approval for every binding whose content changed: the binding itself,
its permitted profiles, their accounts, pools and controller host. A save that
leaves all of that unchanged carries the admission to the new digest in the same
transaction (same grant and key only; the admission revision stays), so editing
one binding never denies the others. Disabling without changing content retains approval while
denying every new admission. A resource owner's catalog cannot grant
itself receiving-workspace approval. Effective profiles intersect owner bindings
and the receiver's admitted profile set. Receiver policy never rewrites the
global preferences of a foreign agent identity.

## Versioned routes

All paths below are under `/api/v1`. Workspace and object scopes must also be
checked inside the service/repository; middleware is not the only tenant boundary.
Binding routes require the query parameter `resource_owner_workspace_id` to
identify the owner connection explicitly. Binding references are connection-local,
and the service does not search foreign catalogs by a name supplied by the caller.

| Method/path | Request / response | Authority |
| --- | --- | --- |
| GET `/workspaces/:ws_id/runtime` | desired revision/catalog, bounded controller apply status, inventory | owner workspace admin; receivers use the binding route |
| PUT `/workspaces/:ws_id/runtime` | `{if_revision, enabled, config}` → new desired revision/digest; an existing account sent with an empty or missing `credential_ref` keeps the reference stored in the current revision, so the redacted `GET` catalog can be edited and sent back. Receiving admissions of bindings whose approved content (binding, permitted profiles, their accounts, pools, controller host) is unchanged move to the new digest in the same transaction; the others need renewed approval | resource owner admin; atomic CAS; stale writer gets 409 |
| GET `/workspaces/:ws_id/runtime/revisions` (`?limit=` 1..200, default 50) | `{managed, revisions: [{revision, digest, enabled, author_id, author_name, created_at}]}` newest first; `managed` is false (and the list empty) when the workspace has no runner connection | owner workspace admin |
| POST `/workspaces/:ws_id/runtime/controllers/:controller_ref/report` | versioned apply/heartbeat/capabilities/pool observations | exact configured reporter grant in this workspace; no generic user/client claims |
| GET `/workspaces/:ws_id/runtime/controllers/:controller_ref/desired` | `{revision, digest, enabled, drain_requested, controller_ref, controller, catalog:{accounts, pools, profiles, bindings}}`: only this controller's profiles, their accounts (with `credential_ref`, a reference, never a secret value), the pools those accounts use and bindings permitting one of its profiles (permitted profiles, primary profiles, quota edges and preferred accounts narrowed to this controller). `ETag` is a hash of the whole response body (revision, enabled and slice); a matching `If-None-Match` gives 304 | exact configured reporter grant of this controller; another key 403, unknown ref 404; read-only |
| POST `/workspaces/:ws_id/runtime/controllers/:controller_ref/quota-observations` | `{schema_version:1, observations:[{pool, provider, window, unit, used_fraction?, remaining?, reset_at?, observed_at, source, confidence, max_age_seconds, status, error_kind?}]}` → `{recorded, launch_authorized:false}`. Additive to `report`; informational, never an admission decision. Unknown measurements are **omitted** (the strict decoder rejects JSON `null`) and are stored and returned as `null`, never `0`. `used_fraction` is 0..1, `remaining` ≥ 0, `observed_at` must not be in the future, statuses without data (`unknown`, `auth_error`, `network_error`) carry no numbers; the whole batch is validated and stored atomically (≤256); the latest observation per controller/pool/window wins and an older one never overwrites a newer one; pool aliases resolve to the canonical pool | exact configured reporter grant of this controller; a pool outside the controller's accounts 403, provider mismatch / duplicate window / invalid value 400, unknown controller 404 |
| GET `/workspaces/:ws_id/runtime/controllers/:controller_ref/quota-observations` | `{controller_ref, observations:[…, received_at, stale]}`; `stale` is computed at read time from `max_age_seconds`, unknown values are `null` | owner workspace human admin or the controller's reporter grant; workers, connectors and anonymous 403 |
| GET `/workspaces/:ws_id/runtime/bindings/:binding_id` | desired/actual profile, preferred account, availability and reasons | exact bound agent grant or authorized receiving admin |
| PUT `/workspaces/:ws_id/runtime/bindings/:binding_id/admission` | `{if_revision, permitted_profiles, enabled}` | receiving workspace admin; independent CAS; initially denied |
| GET `/workspaces/:ws_id/runtime/bindings/:binding_id/task-admission` | `?task_id=<uuid>&profile_id=<urlencoded ref>` → exact scope and reservation expectations | receiving workspace admin or exact bound agent grant for its stored scope |
| PUT `/workspaces/:ws_id/runtime/bindings/:binding_id/task-admission` | `{if_revision, if_catalog_revision, agent_id, task_id, profile_id, model, enabled}` → updated scope | receiving workspace human owner/admin; independent CAS |
| PUT `/workspaces/:ws_id/runtime/bindings/:binding_id/policy` (`?resource_owner_workspace_id=`) | `{if_revision, permitted_profiles?, policy}` (strict, unknown fields 400; `policy` is the whole routing block of the schema) → the binding view of `GET .../bindings/:id` with the new catalog `revision` and `digest` | resource owner workspace admin (human; agent keys and connectors 403); the server edits only this binding inside the stored catalog, so `credential_ref` and every other entry stay untouched and the client never resends the redacted catalog; same validation as `PUT /runtime` (profiles within permitted, known accounts, explicit API-reserve opt-in); atomic CAS on the catalog revision, stale writer gets 409 `stale_revision`; every save is a new immutable revision. Like any catalog save it changes the digest; the edited binding's admission moves to it (a policy edit only reorders profiles the receiver admitted), other bindings follow the `PUT /runtime` rule |
| POST `/workspaces/:ws_id/runtime/bindings/:binding_id/preview` | purpose, source profile, required capabilities, optional artifact reference | freshly authorized binding; server resolves observations and provenance |
| PUT `/workspaces/:ws_id/runtime/bindings/:binding_id/reservation-limit` (`?resource_owner_workspace_id=`) | `{if_revision, profile_ref, max_concurrency, dry_run?}` → binding readback. Set a limit from 1 to 10000, or remove it with 0. `dry_run:true` validates the revision and proposed change and returns the current binding without creating a revision. | resource owner admin; atomic CAS; stale revision returns 409 `stale_revision` |
| POST `/workspaces/:ws_id/runtime/bindings/:binding_id/google-stage-receipt` | [Gemini API StageReceipt](runtime-google-stage-receipt.md) for an exact task and admission fence | exact bound agent grant |
| POST `/workspaces/:ws_id/runtime/bindings/:binding_id/ops-prechange-assignments` | `{task_id, reviewer_id, profile_id, request_id}` → [independent review permit](#independent-ops-pre-change-review-reservation) | current agent assignee of the source ops task |
| POST `/workspaces/:ws_id/runtime/bindings/:binding_id/reservations` (+ `/:reservation_id`, `/consume`, `/renew`, `/release`) | atomic execution admission, see "Execution admission" | exact bound agent grant |
| GET `/workspaces/:ws_id/runtime/capacity` (`?agent_id=` optional) | derived execution-state projection per agent identity, see "Capacity projection" | human member of `:ws_id` or an agent key presented for `:ws_id`; no OAuth connectors |
| POST `/workspaces/:ws_id/runtime/artifacts/:provenance_artifact_id/provenance` | `controller_ref`, exact `artifact_revision`, `complete`, authors (agent id, optional `author_class`, model developer, model family); authors merge, never shrink, never lose a known model | trusted reporting controller, bound execution scope and persisted attestation |

A binding can register a per-profile reservation limit in
`reservation_limits[profile_ref] = {"max_concurrency":1}`. The profile must be
permitted by that binding. Owner inventory, controller desired, and binding
readback show the applicable limits. Configure or reverse one limit with the
scoped CAS above. The routing policy, profile permissions, and receiving
admissions are preserved. Controllers apply and report the new revision through
the normal desired flow.

The admitted profile in `policy_projection.profiles[]` includes
`reservation_pools` when a logical limit applies. This sorted list contains the
physical pool IDs and one logical ID of the form
`binding:<owner workspace UUID>:<binding ref>:<profile ref>`, with colons within
refs encoded as `%3A`. When the field is absent, use the physical pool IDs from
the profile account's `quota_pools_by_mode`. Use the physical account pool IDs
for quota evidence in both cases. The logical pool has no quota observations.
Use the full sorted list for `expected_pool_set_digest`. Acquire checks and
claims every pool in one transaction. Release frees every claim. A live
reservation issued before the limit was configured counts toward the limit
until its physical claim is released or expires.

Schema v2 is independent of monotonically increasing desired revision. Every save,
including rollback, creates a new immutable revision. `if_revision=0` creates only
when absent. Controller apply reports contain the exact revision and digest:
future, mismatched and stale reports cannot mark the current revision applied.
A report may carry the controller's own build `version` (optional, at most 64
characters of `0-9A-Za-z.+_-`); the Runner screen shows it in place of the
catalog entry's `version` and marks a catalog entry that says otherwise.
While the `agent-runner` extension is installed, every read of the catalog
(inventory, save response, desired) gives each controller the Installed
version of that extension as its `version`: Update moves it, so the catalog
never lags behind an update. The stored entry's `version` is kept only for
an instance without the extension and in revision history. Saving
a catalog without a binding disables that binding's receiving admission.
Heartbeat is separate from apply success. Controller rejection/capability mismatch
and stale heartbeat remain visible. Local emergency pause survives synchronization.
Disabling the integration denies new admissions and requests drain of existing
executions; it never falls back to environment. Absence of a connection preserves
direct mode and existing agent APIs, with unknown runtime facts.

## Routing, preferred accounts and shared pools

The generated policy projection matches bob's `runtime-routing-policy-v2`:
`schema_version`, exact `binding`, `accounts` with `quota_pools_by_mode`, `profiles`
with string revision, `primary_profiles`, `quota_edges`, `preferred_accounts`,
`api_reserve_providers`, `max_attempts`, `evidence_max_age_seconds`. The projection
is advisory; `launch_authorized` is always false. Catalog fields are mapped to this
single contract, not a competing runtime configuration. Native probes/atomic
reservation/fencing/handoff are coordinated with the existing controller protocol.

Preference is soft `agent + provider → preferred_account_ref` within permitted
binding profiles. Select an authorized compatible preferred account while every
applicable pool has fresh verified availability, even when another account has
more headroom. Several agents may share the preference; capacity remains global.
Only confirmed quota exhaustion, a verified configured threshold or a switched-off
node opens quota reserve edges. A switched-off node is a profile whose own or whose
controller's `enabled` is false, traced `profile_disabled`: the operator took it off
the route. It is passed over wherever it stands (first primary, later primary, edge
target) and spends an attempt like a blocked node; the remaining primary groups
still come before its edges. It is no `quota_reserve` source trigger and never
counts as spent quota for the strict QA fallback. A first primary the server has
not proven unusable (unknown evidence outside review, not admitted, capability
missing) opens nothing and stays passthrough, `primary_has_no_sole_quota_trigger`.
Unknown/auth/network/manual pause/grant denial never masquerade as quota events. Exhausted pool aliases exclude all profiles sharing that pool.
A report pool observation may carry optional `error_kind`: absent, `""` or
`credential_stale` (anything else rejects the whole report with 400 `invalid pool
observation error_kind`). Only a fresh `state=unknown, verified=false,
error_kind=credential_stale` fact means the reporting credential carrier expired.
A profile whose every unresolved window is such a fact (no `auth_error`, other
unknown, quota or threshold) is traced `credential_stale`. It is never selected and
never a quota trigger as a primary or a `quota_reserve` source; only when it was
reached through a quota edge of an already open fallback does the walk continue
into its own `quota_edges` (spending an attempt). A later primary is inspected as
a primary even when it is also some edge's target, so it stays closed. Hosts that disagree on the cause
merge to plain unknown.
Independent API pools on the same account may be eligible: account inequality is
not the resource-independence check. API must be an explicit primary or an opted-in
reserve for this agent and provider. No task/project/workspace token quota or
mandatory local API budget is introduced. Reset affects new selections; a running
reserve execution is never forcibly returned to the preferred account.

A binding may name the model it runs a permitted profile with:
`policy.profile_models` maps a profile ref from `permitted_profiles` to a model
token (`^[a-zA-Z0-9][a-zA-Z0-9._:+-]{0,99}$`). It overrides `profiles[ref].model`
for that binding only (a subscription profile often carries a placeholder, the
lane sets the real model) and is what the execution view shows as
`configured.routes[].model` with `model_source: "binding"`. The field is optional;
a key outside `permitted_profiles` fails `bindings.<name>.policy.profile_models`
with `not_permitted`, a bad token with `invalid`. It is not part of the policy
projection and changes no admission.

Explain responses contain a stable reason per excluded profile, selected and
preferred/actual account references, observation freshness and policy revision.
Preview performs no launch, reservation, task status update or account switching.
Concurrent capacity reservation is an authority boundary, not a side effect of GET
or preview. Before a controller starts work it must atomically obtain/fence the
existing exact-grant execution authority and all canonical resource pools.

### Native review with `qa=prefer`

A binding read with `ordinary_review_scope_v1: true` supports the native review
protocol. For a complete exact-head provenance report, the controller can
include `ordinary_review: {agent_id, gitlab_user_id, merge_request_url}` after
verifying the native reviewer identity. Use the Mesh task UUID as the artifact
ID and the full GitLab merge request head SHA as the artifact revision.

Run exact `new_launch` Preview with the required capabilities before checkout
to see which profile is eligible. An eligible different model family takes
priority. If the sibling walk stops with unknown evidence, the server can
select an already verified profile for the native reviewer with reason
`ordinary_review_prefer_fallback`. The unknown pool stays in the trace and
remains ineligible for a quota edge. The server verifies native assignment and
current HEAD in GitLab and Mesh, distinct authorship, and GitLab read access
to every repository tied to the task's own PR links. The attestation must
follow entry into the current review. PRE-CHANGE ops reviews use their own
admission path.

Repeat Preview after taking checkout. When it returns `ordinary_review_digest`,
pass `ordinary_review` in Acquire with `artifact_id`, `artifact_revision`, the
same `required_capabilities` array, and `preview_digest` from the checked-out
Preview. Acquire and Consume recompute the decision against current evidence.
The marked reviewer and exact revision require scope
(`ordinary_review_scope_required`). Scope drift returns
`ordinary_review_scope_changed`. Start after a successful Consume receipt.
The protocol is limited to ordinary `qa=prefer`.

If the binding also reports `ordinary_review_legacy_access_v1: true`, the
authorized controller can report its loaded repository policy as
`ordinary_review.legacy_access: {observed_at, config_digest, repositories}`.
The server uses this fresh evidence only when Mesh has no typed policy. It
still requires live GitLab read access for all linked repositories.
A scoped Preview also returns `ordinary_review_legacy_policy_digest`. An
empty value selects the Mesh policy. For a nonempty value, compare it with
the fingerprint of the controller's current loaded policy after checkout
and before Acquire.

## Execution admission: reservation, consume, release

Status: implementation contract (R3). This is the only execution authority of the
runtime integration; preview and policy projection stay advisory. Direct mode
(no `agent_runtime` connection, or an agent without a binding) does not use
these routes and is unaffected.

All four routes live under `/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id`
and require `?resource_owner_workspace_id=<owner ws>`. `:ws_id` is the receiving
workspace of the binding.

| Method/path | Body → response | Caller |
| --- | --- | --- |
| POST `/reservations` | `AcquireRequest` → `201 Reservation` (replay: `200`, same body) | exact bound agent key (agent + receiving workspace + active binding grant) |
| POST `/reservations/:reservation_id/consume` | `ConsumeRequest` → `200 Reservation` with `consume_receipt` | same bound agent key |
| POST `/reservations/:reservation_id/renew` | `RenewRequest {fence, checkout_request_id, checkout_generation, run_lease_seconds}` → `200 Reservation`; extends the run lease of a consumed (or lapsed, `reconcile`) reservation, never shortens it; a heartbeat, safe to repeat (each call only moves the horizon to `now + run_lease_seconds` for the live writer, so a retry after a lost response cannot harm) | same bound agent key, exact original writer that still holds its live checkout and grant |
| POST `/reservations/:reservation_id/release` | `ReleaseRequest` → `200 Reservation` with `release_receipt` | bound agent key (grant revocation does not block release) or receiving workspace owner/admin |
| GET `/reservations` | optional `?task_id=<uuid>` → `200 {"items": [Reservation, ...]}` (active and `reconcile` reservations ordered by `created_at ASC`; `released`/`expired` excluded) | bound agent key (grant revocation does not block listing own reservations) or receiving workspace owner/admin |
| GET `/reservations/:reservation_id` | → `200 Reservation` | bound agent key or receiving workspace owner/admin |

Request bodies are strict JSON (unknown/duplicate fields → 400). Listed fields
are required unless marked optional. `checkout_request_id` may be `null`.

```
AcquireRequest {
  idempotency_key: string        // attempt key, ^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,199}$
  profile_id: string             // must be admitted for the binding or this exact task
  task_id: uuid                  // task in the receiving workspace
  checkout_generation: int64     // tasks.checkout_generation of the caller's live checkout
  checkout_request_id: uuid|null // tasks.checkout_request_id of that checkout (writer request)
  worker_ref: string             // controller-local worker slot, same pattern as idempotency_key
  expected_catalog_revision: int64, expected_catalog_digest: string   // binding revision + digest
  expected_admission_revision: int64                                  // binding or task admission revision
  expected_profile_revision: string                                   // projection profiles[].revision
  expected_pool_set_digest: string
  ttl_seconds: int               // 10..900, lifetime of the UNCONSUMED reservation
  ordinary_review?: {artifact_id: uuid, artifact_revision: string,
                     required_capabilities: [string], preview_digest: string}
}
ConsumeRequest { fence: int64, checkout_generation: int64, run_lease_seconds: int /* 60..86400 */ }
ReleaseRequest {
  fence: int64, checkout_request_id: uuid|null, checkout_generation: int64,
  stopped: bool,
  proof: { kind: "no_child" | "stopped_process_birth_proof" | "not_started",
           evidence_ref: string /* required for stopped_process_birth_proof, "" otherwise */ }
}
Reservation {
  reservation_id: uuid, fence: int64,
  state: "reserved" | "consumed" | "reconcile" | "released" | "expired",
  resource_owner_workspace_id, binding_ref, agent_id, workspace_id, grant_id,
  task_id, checkout_generation, checkout_request_id, worker_ref, controller_ref, profile_id,
  catalog_revision, catalog_digest, admission_revision, profile_revision,
  pools: [canonical pool id], pool_set_digest,
  expires_at, created_at,
  consume_receipt: null | { receipt_id: uuid, consumed_at, run_lease_expires_at },
  release_receipt: null | { release_id: uuid, released_at, proof_kind }
}
```

The response never contains API keys, grant-key fingerprints, credential
references, the idempotency key or any other agent's tasks.

**Pools are server-derived.** The client never names a pool. For the profile the
server takes `accounts[profile.account_ref].quota_pools_by_mode[profile.execution_mode]`,
resolves aliases, maps each to the canonical id
`<owner workspace id>:<provider>:<resource_ref>` (the same ids as the policy
projection), de-duplicates and sorts them. `pool_set_digest` = lowercase hex
SHA-256 of those ids joined with `\n`. The client only sends the digest it
expects; a mismatch is a stale-revision conflict.

**Acquire** runs in one transaction and either reserves everything or nothing:
1. Caller is the exact bound agent key; the binding grant is active and its key
   unchanged (else 403). Same `idempotency_key` for this agent → the stored
   reservation is returned unchanged (`200`), whatever its state, provided the
   whole request scope is identical; a different scope → 409 `idempotency_scope_mismatch`.
2. Connection enabled, binding enabled, receiving admission enabled, profile and its
   controller enabled (else 423 `runtime_disabled`); profile admitted (else 403).
3. Catalog revision+digest, admission revision, profile revision and pool-set
   digest equal the expected values (else 409 `stale_revision`).
4. Task belongs to the receiving workspace and is checked out by this agent with
   a live lease, the given generation and writer request (else 409 `writer_lease_mismatch`).
5. Identity cap: `agents.max_concurrent_tasks` counts the agent's reserved +
   consumed + reconcile reservations across all workspaces, bindings and
   controllers. `0` (unset) → 423 `identity_cap_unset` (no invented default);
   reached → 409 `identity_cap_reached`.
6. One active reservation per task (409 `task_writer_active`) and per
   `(owner connection, controller, worker_ref)` (409 `worker_active`).
7. Every canonical pool has fewer active claims than its `max_concurrency`
   (else 409 `pool_exhausted`).
8. A new monotonically increasing `fence` is issued; state `reserved`,
   `expires_at = now + ttl_seconds`.

**Consume** is the durable start-consumed CAS, executed after the controller
re-checks STOP/pause/gates/dependencies and its own writer lease, right before
spawn. It succeeds only if the fence and checkout generation match, the
reservation is `reserved` and unexpired, and at commit time the catalog
revision/digest, admission revision, profile revision, grant (active, same key)
and the task's live checkout (agent, generation, writer request) are still the
ones bound at acquire. It writes `consume_receipt`; `expires_at` becomes
`run_lease_expires_at`. A replay on a consumed reservation with the same fence
and generation returns the same receipt (also while `reconcile`); once the
reservation is `released` or `expired`, consume answers 410 so a late replay can
never authorize a start. A lost consume response is reconciled
by `GET` or by replaying the acquire with the original `idempotency_key`; never
by a new reservation.

**TTL and reconcile.** Only an unconsumed reservation expires (`expired`, all
claims freed). A consumed reservation past `run_lease_expires_at` is reported as
`reconcile` and stays occupied: timeout, missing PID or controller restart never
free capacity. Lowering `max_concurrent_tasks` or `max_concurrency` never revokes
an active reservation; it only refuses new acquires.

**Release** frees the claims only with the exact `reservation_id`, `fence`,
`checkout_request_id` and `checkout_generation` of the original writer (else 409
`writer_mismatch`), `stopped: true` and a positive proof: `no_child` or
`stopped_process_birth_proof` (with `evidence_ref`); `not_started` is accepted
only while the reservation is still `reserved`. `stopped: false`, a missing or
unsupported proof → 409 `release_unproven`, the reservation stays occupied.
Release replay with the same writer returns the same `release_receipt`; it never
touches a newer reservation of the same task or worker. Releasing an already
`expired` reservation returns it unchanged.

**Errors** use the standard body `{code, message, details}`; `details` carries
the stable reason: 400 invalid request; 403 not the bound caller, revoked/rotated
grant, profile not admitted; 404 unknown binding/reservation/task (also for a
foreign one); 409 `idempotency_scope_mismatch`, `stale_revision`,
`writer_lease_mismatch`, `identity_cap_reached`, `task_writer_active`,
`worker_active`, `pool_exhausted`, `fence_mismatch`, `writer_mismatch`,
`release_unproven`, `not_consumed` (renew before consume); 410
`reservation_expired` / `reservation_released` (consume or renew too late); 423
`runtime_disabled`, `identity_cap_unset`, `controller_paused` (the profile's
controller reported `emergency_paused`), `controller_unavailable` (its latest
report is missing, stale, rejected, for another revision or grant). New
acquire needs a current controller; an idempotent replay of an existing
reservation does not. Disabling the
connection or revoking the grant denies new acquire and consume; existing
reservations stay occupied until released or (if unconsumed) expired.

## W3 inference worker reservation

See the [W3 inference reservation contract](w3-inference-reservation-contract.md)
for the dedicated worker binding, live writer authority, and recovery rules.

## Independent ops pre-change review reservation

A binding read with `ops_prechange_reservation_v1: true` supports a separate
capacity permit for independent review of an active `kind:ops` task. All
routes use the reviewer binding base
`/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id` and
`?resource_owner_workspace_id=<runtime owner workspace UUID>`.

1. The source task's current agent assignee calls
   `POST /ops-prechange-assignments` with its own receiving-workspace agent key
   and `{task_id, reviewer_id, profile_id, request_id}`. The request ID is a
   new UUID for this review attempt. The chosen agent must be independent and
   match the configured reviewer binding and an admitted profile. The source
   must be in `todo` or `in_progress`, without a hold label or completion
   signal. The endpoint returns `200` with
   `{task_id, owner_id, reviewer_id, profile_id, request_id, generation, expires_at}`.
   An identical retry returns the same integer generation and expiry. The
   permit allows a start during the next 15 minutes. Its request UUID cannot
   equal the source checkout request UUID.
2. The reviewer calls `POST /reservations` with its own bound agent key, the
   normal revision, profile, worker and TTL fields, and
   `ops_prechange: true`. Put the permit's request UUID and integer generation
   into `checkout_request_id` and `checkout_generation`. These fields carry
   the review fence in this mode. Acquire still accounts for the shared
   identity, controller worker and pool limits. There is one live review
   reservation per source task, independent of the source writer's slot.
   The receipt includes `ops_prechange_owner_id` and the existing task,
   reviewer, profile, request and generation fields.
3. Before launch, the reviewer calls
   `POST /reservations/:reservation_id/consume` with
   `{fence, checkout_request_id, checkout_generation, run_lease_seconds}`.
   All three fence fields are required for an independent review. Start only
   on a `consumed` response with a `consume_receipt`. Use the same fence
   fields and `run_lease_seconds` with `/renew` to extend the lease.
4. Call `POST /reservations/:reservation_id/release` with the same fence and
   the existing stopped process proof. The reviewer or receiving-workspace
   administrator can release with positive proof even after expiry or source
   drift. Read the stored receipt with `GET /reservations/:reservation_id`.
   Once used, a permit cannot acquire a second reservation. Replay the original
   acquire key to recover the existing receipt and inspect its state.

The source's assignee, status, human gate and input revision are checked on
acquire, consume and renew. Assignment, reservation and release leave the source
task untouched and confer no task writer rights. A mismatched reviewer, profile,
request or generation receives `403 ops_prechange_assignment_mismatch` at
acquire if it passed the ordinary binding and profile gates. Source drift is
`409 ops_prechange_source_changed` or `ops_prechange_source_unavailable`.
An expired start permit returns `410 ops_prechange_assignment_expired`.
A lapsed consumed review returns `410 ops_prechange_run_lease_expired` from
consume and renew. It remains occupied until release.

### Protected ops PRE-CHANGE SHIP publication

`POST /api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/ops-prechange-ship?resource_owner_workspace_id=:owner_ws_id`
requires the reserved reviewer's agent key, the exact active receiving-workspace
grant and its reservation fingerprint, and access to the source project. The
reservation must be native, consumed and terminally released. Copy the
completion fields below except `ship_comment_id`, `gate_end_succeeded` and
`ship_body_sha256`. Include `release_id` and the exact SHIP string as `body`.
The server stores a public, top-level comment authored by the authenticated
reviewer.

The response carries `schema: "ops-prechange-ship/v1"`, `reservation_id`,
`ship_comment_id` and `replayed`. HTTP 201 creates the comment and its receipt
in one transaction. With the same route, actor and exact field values, HTTP 200
returns the original UUID with `replayed: true`, including after a lost response
or a later edit or deletion. JSON object order is immaterial. Compare the
decoded body byte for byte. `Idempotency-Key` has no effect on this operation.
Use the returned UUID when writing completion.

The transaction serializes writes for the source task and reviewer. An existing
comment by that reviewer with identical text causes
`409 ops_prechange_ship_duplicate`, including a keyed or unkeyed ordinary
comment, reply or internal comment. An ordinary write of the same text also
receives this conflict if the protected publication committed first. Other
ordinary comments retain their behavior. A different publication for the same
reservation or a reused native request ID in the workspace returns
`409 ops_prechange_ship_conflict`. Stop on conflict. Recovery only repeats the
same protected POST. It never uses an ordinary POST or adopts a matching
comment from history.

Invalid fields and SHIP formatting return HTTP 400. Authentication and grant
failures return 401 or 403. An inaccessible or missing task or reservation
returns 404. Wrong task, permit request, reviewer or release pins, a non-native
reservation and a missing terminal release return 409 with the completion
details below.

### Protected ops PRE-CHANGE completion

This contract uses the reviewer binding base above, with the same resource
owner query. The two routes share
`/reservations/:reservation_id/ops-prechange-completion`:

| Request | Authentication | Result |
|---|---|---|
| `PUT` | Exact active receiving-workspace agent grant configured in `MESH_RUNTIME_OPS_PRECHANGE_COMPLETION_WRITER_GRANT_ID`. Its agent must be independent of both source owner and reviewer. | Store one completion after successful native `gate(end)`, release and SHIP publication. An identical retry returns the original timestamp. |
| `POST …/verify` | Original source-owner agent key or exact reviewer reservation grant. | Compare independently supplied pins and read back the stored completion. |

Both require source project access. The writer configuration defaults to off.
On Mini, only the protected supervisor may hold the dedicated write key and
the state used to establish successful native completion. Provision the key
outside the UID 501 write boundary and keep it out of the reviewer process and
its environment. The supervisor must observe successful `gate(end)` and
`RELEASE_CONFIRMED=1` for the same attempt, and verify the native result before
attesting. A lane-writable SQLite row cannot supply the attestation, including
during recovery. The UID 0 consumer uses the read route with a source-owner or
reviewer key. It checks the response schema and pins before consuming the
receipt. The write key is unnecessary for that operation.

The exact verify body fields are:

| Field | Value |
|---|---|
| `task_id` | Source task UUID |
| `request_id` | Runner native request ID, the lowercase 64-hex digest of the canonical unit |
| `permit_request_id` | UUID in the reservation's `checkout_request_id` |
| `subject` | `{commit, base_commit?, diff_sha256, files}`. Commit and explicit base are lowercase 40-hex. Omit base for commit-show mode. `files` maps each relative path to its lowercase 64-hex SHA-256. The host repository path stays local. |
| `criteria_sha256` | Runner's lowercase SHA-256 of its canonical JSON criteria string |
| `reviewer_id` | Selected reviewer agent UUID |
| `native_session_id` | Actual native harness session UUID |
| `ship_comment_id` | Mesh UUID of the published SHIP |

The writer submits those same fields plus `gate_end_succeeded: true`,
`release_id` from the Mesh release receipt, and `ship_body_sha256` (SHA-256 of
the exact UTF-8 comment body bytes). Mesh checks the consumed reservation's
terminal release and the protected SHIP publication for the same reservation,
pins and exact UUID. It locks the current comment through the completion write
and checks its exact stored body, source task, reviewer, public visibility and
top-level placement. The comment body must match the pinned
SHIP header, native request and session, file pins, criteria digest, and the
base and diff line for an explicit base. In commit-show mode the protected
worker attests the diff digest, which the legacy comment format omits. Editing
or deleting the published SHIP causes completion and verification to fail with
`409 ops_prechange_completion_ship_unlinked`. Verification of completions
recorded before the atomic publication migration uses the historical checks.

Both endpoints return HTTP 200 with all write fields plus
`schema: "ops-prechange-completion/v1"`, `reservation_id`,
`checkout_generation`, `consume_receipt_id`, `released_at` and `recorded_at`.
Consumers require this response from Mesh over their configured HTTPS
connection. An ordinary comment, release without an attestation, or a Runner
local receipt alone provides no completion.

HTTP 409 details use the prefix `ops_prechange_completion_` followed by
`request_mismatch`, `subject_mismatch`, `criteria_mismatch`,
`reviewer_mismatch`, `session_mismatch`, `task_mismatch` or `ship_mismatch`
for the respective expected pin. Other refusal details include
`terminal_release_required`, `release_mismatch`, `ship_unlinked`,
`missing`, and `conflict`. A lane key cannot write this receipt. Legacy
reservation endpoints and the synthetic native-review contract do not require
this setting or this receipt.

To roll back atomic SHIP, disable the dependent Runner flow and restore the
previous Mesh build. Retain the additive migration
`20261223030_runtime_ops_prechange_ship.sql` to preserve publication UUIDs.
Rolling that migration down also removes the ordinary-write collision guard
and drops the publication receipts. If rolling back past protected completion
itself, disable its writer grant before restoring the older Mesh build.

## Single-reservation task admission

The receiving workspace can approve an API profile for one task in that
workspace. The profile must exist in the owner catalog. For a profile owned
by another workspace, the catalog must also offer it to the binding.
The ordinary receiving admission must be enabled and exclude this profile.
A binding-wide approval and an enabled task scope cannot overlap for the same
profile. The ordinary routing projection continues to use the binding admission.

Use the same binding URL prefix and resource owner query as for reservations.
Read `GET /task-admission` with the exact `task_id` and `profile_id` query
parameters. The readback includes `binding_ref`, `agent_id`, `lane`, `task_id`,
`profile_id`, `model`, and the catalog controller's `host`. A receiving workspace
owner or admin sees `revision: 0` for an eligible pair without a stored scope.
To apply, send `PUT /task-admission` with `enabled: true`, the same `agent_id`,
`task_id`, `profile_id` and `model`, and the readback revisions as `if_revision`
and `if_catalog_revision`. A stale revision yields HTTP 409. The scope is bound
to the approved catalog revision and active workspace grant.

The exact bound worker reads the scope on its task route. For Acquire, map the
readback's `catalog_revision`, `catalog_digest`, `profile_revision`, and
`pool_set_digest` to the corresponding `expected_*` fields. Use the scope's
`revision` for `expected_admission_revision`. `available` means the scope is
current, enabled, and unused. Acquire still checks controller liveness, task
lease, and capacity. The first successful Acquire atomically records
`reservation_id`. Replaying its idempotency key returns the same reservation.
Expiry or release does not rearm the scope. Consume requires the same active
scope, revision, reservation and writer lease.

To roll back, re-read the scope and PUT the same agent, task, profile and model
with current revisions and `enabled: false`. Read it back at the incremented
revision. This blocks new Acquire and pending Consume. A committed Consume
receipt and its occupancy still follow ordinary renew and release rules.

## Capacity projection (read-only)

`GET /workspaces/:ws_id/runtime/capacity` answers, for every agent identity of
the workspace (home agents and agents with an active grant; `?agent_id=` narrows
to one, unknown → 404), how much execution capacity is configured, occupied and
ready. It is derived from durable state in one read-only snapshot and admits
nothing: only `POST /reservations` grants execution. Direct mode (no runtime
connection) uses the same projection; its occupancy is the held checkouts.

```
RuntimeCapacity { workspace_id, observed_at, source: "durable_state", agents: [AgentCapacity] }
AgentCapacity {
  agent_id, name,
  configured,     // agents.max_concurrent_tasks (0 = unset)
  effective,      // configured, or 0 when unset (no invented default)
  reserved,       // unconsumed, unexpired reservations
  running,        // consumed reservations inside their run lease
  reconcile,      // consumed reservations past their run lease (unknown)
  writers,        // held, live task checkouts without an active reservation
  stale_writers,  // checkouts still held past their lease expiry (unknown)
  unknown,        // reconcile + stale_writers
  occupied,       // reserved + running + reconcile + writers + stale_writers
  ready,          // max(0, effective - occupied); 0 while no controller of the agent is current
  reason,         // "available" | "at_capacity" | "identity_cap_unset" | "controller_unavailable"
  controllers,    // [{controller_ref, state: "current"|"paused"|"stale"|"unreported"}] behind the agent's bindings in this workspace; empty in direct mode
  tasks: { ready, waiting, waiting_by: { human_gate, triage, parked_wait, dependencies, start_after } }
}
```

Capacity fields are global to the agent identity across all workspaces, like the
reservation cap; `tasks` counts only this workspace and carries no task ids.
Rules:

- Occupancy comes only from reservations and held checkouts, never from display
  status, Todo/In Progress or `current_tasks`. A reservation or checkout counts
  regardless of the task's status, triage stage or `human_gate`.
- Unknown is occupied: a consumed reservation past its run lease and a checkout
  past its lease expiry stay in `occupied` (and in `unknown`) until released.
- Waiting is derived, not a flag: an open (triage/todo/in_progress) task assigned
  to the agent, without a checkout or active reservation, is `waiting` when it has
  an armed `human_gate`, sits in a `triage`-category status, has an unreleased
  registered parked wait, an open `blocks` dependency or a future `start_after`;
  otherwise it is `ready`. A waiting task stops consuming capacity only after its
  reservation is released and its checkout is released (quiesced).
- Backlog and review tasks are not schedulable and are not counted in `tasks`.

## QA for an exact artifact revision

QA policy supports `off`, `prefer`, `strict`; `quota_fallback` defaults to false.
Reviewer identity must differ from every author identity in every mode. Author
identities and actual model developer/family come from persisted trusted execution
attestations linked to the exact artifact SHA, not current Team preferences or
client `qa_allowed`, author-model, quota or exhausted flags. Another transport or
billing account does not establish model independence. Unknown/incomplete
provenance cannot satisfy strict. New artifact SHA needs a new decision.

### Author class

Each attested author may carry `author_class`:

| `author_class` | Who | `model_developer` / `model_family` |
|---|---|---|
| absent or `""` | a lane under a runtime controller | both required |
| `off_host` | a lane outside any controller | both, or neither (model unknown) |
| `human` | a person | both, or neither (model unknown) |

An external author (`off_host`, `human`) names its model only from a verified
receipt; half a pair, an unknown class, or a controller lane without a model is
refused with 400 `invalid provenance attestation`. An agent bound to any controller
in the catalog is a controller lane: attested as `off_host`/`human` it is refused
with 400, and such a stored author voids provenance in preview
(`exact_sha_provenance_unavailable`).

Authors merge per `(agent_id, author_class, model_developer, model_family)`, so
every model of a multi-model receipt is kept. A later modeled attestation (the
receipt arrived) replaces the same agent's unmodeled external entry; a later
unmodeled attestation never hides a model already known for that agent.

Preview with an external author whose model is unknown:

- every mode: an author identical to the reviewing binding's agent is refused
  (`reviewer_is_author_or_identity_unknown`);
- `strict`: refused, `quota_fallback` included (`exact_sha_provenance_unavailable`);
- `prefer`: a reviewer is still chosen, preferring one independent of the authors
  whose model is known; the result is `reason=profile_available`, `qa_mode=prefer`,
  `qa_compromise=true` (never `independent_reviewer_available`, since the external
  author's model is not confirmed);
- `off`: chosen as usual, `qa_compromise=false`.

An external author with a receipt model is reviewed like any other author
(`independent_reviewer_available`, `qa_compromise=false` on a cross-family pick).

In strict mode inspect every configured, authorized, compatible independent
alternative. Use one if available. Strict→prefer is permitted only when explicitly
enabled, at least one independent alternative exists and all such alternatives
are blocked exclusively by fresh confirmed provider quota. No independent
alternative, unsupported capabilities, stale/unknown/auth/network evidence,
revocation, STOP and API denial block this relaxation. The decision records exact
SHA, original/effective policy, excluded candidates, chosen actual model and quota
evidence. It is labeled a compromise, never strict acceptance. Recovery restores
strict for new reviews without restarting a running review. A requiring-strict
artifact still requires an independent recheck.

## Acceptance commands and rollout

Actual PostgreSQL/HTTP tests must prove two-grant isolation, owner/receiver RBAC,
revocation, concurrent desired/apply CAS, all-pool aliases, direct mode, disabled
drain and no secret fields. Routing tests cover shared preferred groups,
fallback/reset/no ping-pong, explicit API modes, unknown/error evidence and QA
exact-SHA quota-only fallback with positive and negative controls. Test additive
migration upgrade and downgrade. Full local gate and MR CI precede independent
review and Gary acceptance. New launch behavior remains on an isolated canary
until the cross-controller R4 acceptance; deploying read-only inventory is not
evidence that controller launch/handoff is enabled.

REST responses (`GET`/`PUT /runtime`) return the catalog with every account `credential_ref` blanked: references stay with the controller and are write-only through the API.

## Provider name: `runner`

The runtime catalog is the builtin extension `runner`. Until the rename
migration of `integration_configs.provider` has run, rows carry the legacy name
`agent_runtime`; the API and the repository read both names and the legacy name
stays accepted as a synonym for one release. The generic integrations endpoints
still refuse to write or delete the runtime connection (`400`, "use the
versioned runtime API"); the Runner extension reports status through
`GET /workspaces/{ws}/extensions` without the resource inventory.
