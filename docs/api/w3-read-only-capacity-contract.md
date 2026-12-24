# W3 read-only capacity check

Use the separate W3 worker workspace grant with `X-Agent-Key`. Read the binding
first and require `w3_read_only_capacity_v1: true`, the expected
`binding.w3_inference` task and writer, and an admitted subscription profile.
The [W3 reservation contract](w3-inference-reservation-contract.md) defines how
the trusted checkout writer supplies its live checkout pins and consumed
reservation ID, and how the controller derives the catalog and pool pins.

```http
POST /api/v1/workspaces/{receiving_workspace_id}/runtime/bindings/{binding_ref}/reservations/check-capacity?resource_owner_workspace_id={owner_workspace_id}
Content-Type: application/json
```

All fields are required. The body is a strict JSON object. Use the same values
as in a fresh W3 acquire for the corresponding fields.

| Field | Type |
| --- | --- |
| `profile_id` | Exact admitted subscription profile ref |
| `task_id` | Configured eval task UUID |
| `checkout_generation` | Positive integer |
| `checkout_request_id` | Live checkout request UUID |
| `w3_writer_reservation_id` | Ordinary consumed writer reservation UUID |
| `worker_ref` | Exact controller-local worker ref |
| `expected_catalog_revision` | Positive integer |
| `expected_catalog_digest` | Binding catalog digest string |
| `expected_admission_revision` | Positive integer |
| `expected_profile_revision` | Projected profile revision string |
| `expected_pool_set_digest` | Lowercase hex SHA-256 of the sorted canonical pool IDs, including the binding pool when configured |

A `200` response is `{"available":true,"checked_at":"2026-12-18T16:45:00.123456Z"}`.
`checked_at` is the UTC PostgreSQL transaction timestamp for this observation.
The response carries `Cache-Control: no-store`. Mesh reads committed state in
a single read-only snapshot and checks the live checkout, consumed writer,
exact profile and applied controller. It applies the fresh-acquire occupancy
rules to all shared pools, the binding limit, the worker slot and the agent
cap. Expired unconsumed reservations are ignored without a sweep. A consumed
reservation continues to occupy capacity after its run lease lapses until it
is released.

The observation is valid for the sampled state only. It has no lease or
reusable admission receipt, and capacity or authority can change immediately.
Treat a missing capability, transport failure or non-200 response as no
positive capacity result. Mesh quota observations and Runner's normal
inference admission remain separate checks. Starting work still requires the
ordinary atomic acquire and consume.

| HTTP | `details` when present | Meaning |
| --- | --- | --- |
| 400 | Request validation | Missing, unexpected, malformed or invalid fields, or missing/invalid workspace ID query |
| 401/403 | Authentication or workspace denial | Agent key missing, invalid, or outside this workspace/binding |
| 403 | `w3_inference_grant_required` | Caller has the worker identity but did not authenticate with the binding's exact W3 grant |
| 403 | `w3_inference_binding_required`, `w3_inference_task_mismatch`, `profile_not_admitted` | Binding, configured task or admitted profile does not match |
| 404 | Scoped lookup | Binding or task missing or hidden |
| 409 | `stale_revision` | Catalog, admission, profile or pool pins differ |
| 409 | `writer_lease_mismatch` | Live checkout missing or its writer, request, or generation differs |
| 409 | `w3_inference_writer_unavailable` | Exact writer reservation is missing, ineligible or past its consumed run lease |
| 409 | `pool_exhausted`, `worker_active`, `identity_cap_reached` | Shared or binding pool, worker slot, or agent concurrency is full |
| 409 | `ordinary_review_scope_required` | Existing review policy requires an ordinary scoped review |
| 423 | `runtime_disabled`, `controller_paused`, `controller_unavailable`, `identity_cap_unset` | Admission is disabled, controller is paused or not current, or agent cap is unset |

A refusal exposes neither the occupants nor their reservations. The route
creates, modifies and extends no reservation or claim, including on refusal.
