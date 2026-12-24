# w3-inference-reservation-contract

W3 admits an inference-only worker alongside an existing task writer. A W3
reservation has its own ID, fence, and capacity claims. It grants no checkout
or task writer rights. The ordinary task writer remains exclusive.

## Authorization and authority pins

All binding routes below use `/api/v1/workspaces/{receiving_workspace_id}/runtime/bindings/{binding_ref}`
with `resource_owner_workspace_id={runtime_owner_workspace_id}` as a query
parameter. Use `X-Agent-Key` over HTTPS through the trusted Runner host. The
worker uses a dedicated agent and the exact active receiving-workspace grant
named by `binding.{agent_id,workspace_id,grant_id}`. A receiving-workspace human
owner/admin may read and release reservations. Acquire, consume, and renew
require the worker's grant.

The runtime owner configures `bindings.{binding_ref}.w3_inference` as
`{"task_id":"<eval task UUID>","writer_agent_id":"<writer agent UUID>"}` in
the Agent Runtime catalog. The worker and writer identities are distinct. The
receiver enables binding admission for the permitted subscription profiles. The
W3 binding accepts only W3 acquires, and its policy cannot opt into API reserve.
Read `GET` on the binding base before building the request. Require
`w3_inference_reservation_v1: true`, matching `binding.w3_inference`, and enabled
runtime and admission. A missing capability stops this path.

Obtain the pins through the trusted writer-side Runner handling the live eval
checkout. Use the holder, `checkout_request_id`, `checkout_generation`, and
expiry from the live checkout (`GET /api/v1/tasks/{task_id}` with authorized
access). Read the exact ordinary reservation with
`GET /reservations/{reservation_id}` on the writer binding, using the writer's
credential or receiving-workspace admin. The row must belong to the configured
writer, have the same task and checkout pins, and be `consumed` within its run
lease. Pass the ordinary `reservation_id` to the worker as
`w3_writer_reservation_id`. The checkout token and writer credential stay with
the writer. Acquire, consume, and renew compare these pins with the live Mesh
rows, in the same transaction as the worker operation. A replacement writer
reservation gives a different pin even on the same checkout.

## Profile and capacity pins

Use the approved subscription profile for the requested model from the current
applied catalog. For Spark Eval W3 the approved models are `gpt-6.2-sol` with
medium effort, `gemini-4-neon-medium`, `glm-5.3`, and `k3.1-pro`. Use the selected
profile's catalog ref as `profile_id`. Require membership in both
`binding.permitted_profiles` and `admission.permitted_profiles`. Read the
top-level `revision` and `digest`, `admission.revision`, and the selected
`policy_projection.profiles[]` entry's `revision` and `execution_mode`.

Use `reservation_pools` from that entry when present. Otherwise use the
canonical `policy_projection.accounts[account_ref].quota_pools_by_mode.subscription`
pool IDs. `expected_pool_set_digest` is lowercase hex SHA-256 of the unique
canonical IDs sorted lexicographically and joined by one newline, without a
trailing newline. The server verifies the exact profile, revision, admission,
pool set, and applied controller. It claims the same shared pools used by
ordinary admission, including any binding-specific limit. Worker-slot and
agent-concurrency limits also apply. Runner still requires fresh subscription
quota observations for the physical account pools before dispatch. Capacity
admission does not authorize an API fallback.

## Read-only capacity

A W3 binding that advertises `w3_read_only_capacity_v1` supports a
[capacity check](w3-read-only-capacity-contract.md) using the same profile,
checkout, writer and worker pins as a fresh acquire. Use it to observe current
capacity before a later acquire.

## Acquire, consume, read, and release

1. `POST /reservations` with the following strict JSON body. Values shown as
   strings in angle brackets are supplied by Runner. Serialize the revision and
   checkout generation fields as integers.

   ```json
   {
     "idempotency_key": "<stable-attempt-key>",
     "profile_id": "<admitted subscription profile ref>",
     "task_id": "<eval task UUID>",
     "checkout_generation": 17,
     "checkout_request_id": "<live checkout request UUID>",
     "w3_writer_reservation_id": "<consumed writer reservation UUID>",
     "worker_ref": "<controller-local worker slot>",
     "expected_catalog_revision": 213,
     "expected_catalog_digest": "<binding view digest>",
     "expected_admission_revision": 4,
     "expected_profile_revision": "<projected profile revision>",
     "expected_pool_set_digest": "<canonical pool set digest>",
     "ttl_seconds": 120
   }
   ```

   Acquire TTL is 10–900 seconds. Send neither `ops_prechange` nor
   `ordinary_review`. `201` means a new reservation. `200` means replay of the
   same reservation, with its current state. Persist the child `reservation_id`,
   `fence`, `checkout_request_id`, `checkout_generation`, and writer pin.
2. Before starting inference, `POST /reservations/{child_id}/consume` with
   `{fence, checkout_request_id, checkout_generation, run_lease_seconds}`.
   Send the child fence and its exact checkout pins. The run lease is
   60–86400 seconds. Start only after `200` with `state: "consumed"` and a
   `consume_receipt`, matching the expected child ID, fence, task, and writer
   pin, and while the run lease is live. A retry while authority is valid
   returns the same receipt. `POST /reservations/{child_id}/renew` uses the
   same fields while the run lease and writer authority remain live.
3. `GET /reservations/{child_id}` reads the stored current state and receipts.
   `GET /reservations` with `task_id={eval_task_uuid}` lists active child rows
   visible to the caller, including `reconcile`. Use the stored child ID to
   inspect terminal rows. The worker cannot read or release the writer's row.
4. `POST /reservations/{child_id}/release` with
   `{fence, checkout_request_id, checkout_generation, stopped: true, proof}`.
   `proof` is `{kind: "not_started", evidence_ref: ""}` for a still-reserved
   row, `{kind: "no_child", evidence_ref: ""}` when absence is established, or
   `{kind: "stopped_process_birth_proof", evidence_ref: "<evidence ref>"}`
   for a started process proved stopped. `200` returns the released reservation
   and `release_receipt`, or the existing terminal row on replay. A proved
   release frees only the child's claims and succeeds after checkout loss.

Persist the exact acquire payload before sending it. After timeout, transport
failure, or unknown commit outcome, retry the same request with the same key
and scope. Never change key to resolve an unknown outcome. Reusing the key
with different scope returns `409 idempotency_scope_mismatch`. Recover a lost
consume response using child read-back and retry the same consume fence before
any launch. Read-back and acquire replay can return an old receipt after writer
authority changes. Neither gives fresh permission to start. Launch once per
child using Runner's durable dispatch ownership. If launch or stop is unknown,
retain capacity until process absence is established. An unconsumed row can
expire and free its claims. A lapsed consumed row is `reconcile` and remains
occupied. Recover a lost release by reading the child and retrying the same
proved release if necessary.

## Refusals

The following reason strings appear in `details` where shown. For a fresh
attempt after a conflict, first establish the disposition of the original
attempt and re-read any stale inputs.

| Status | Reason | Condition |
| --- | --- | --- |
| 400 | request validation | Invalid JSON, missing fields, invalid pins or lease bounds, or mixed reservation modes. An older API rejects the unknown W3 field. |
| 401/403 | authentication or binding denial, `w3_inference_grant_required`, `grant_changed` | Missing or untrusted credential, wrong grant, or grant changed between operations. |
| 403 | `w3_inference_binding_required`, `w3_inference_task_mismatch`, `profile_not_admitted` | Wrong mode for the binding, task outside the configured scope, or profile outside receiving admission. |
| 404 | task or reservation lookup | Object absent or hidden from the caller. |
| 409 | `writer_lease_mismatch`, `w3_inference_writer_unavailable` | Checkout is foreign, stale, or gone, or the exact writer row is absent, ineligible, or past its consumed run lease. |
| 409 | `task_writer_active` | Another ordinary acquire conflicts with the active writer. Repeating a refused ordinary acquire still conflicts while that writer holds authority. |
| 409 | `pool_exhausted`, `identity_cap_reached`, `worker_active` | Shared or binding pool, agent concurrency, or worker slot has no capacity. |
| 409 | `stale_revision`, `idempotency_scope_mismatch`, `fence_mismatch`, `writer_mismatch`, `release_unproven` | Catalog pins, replay scope, action fence, or release proof failed. |
| 423 | `runtime_disabled`, `identity_cap_unset`, `controller_unavailable`, `controller_paused` | Runtime admission is disabled or lacks a configured cap or current controller. |
| 410 | `reservation_expired`, `reservation_released`, `w3_inference_run_lease_expired` | A terminal or lapsed child cannot authorize a start. |
