# Gemini API StageReceipt

`POST /api/v1/workspaces/{receiver}/runtime/bindings/{lane}/google-stage-receipt?resource_owner_workspace_id={owner}`

Use the receiving binding's authenticated `X-Agent-Key` and send a StageQuery as JSON. The route reads one repeatable PostgreSQL snapshot and, for QA, checks the current MR through the configured GitLab reader. Responses use `Cache-Control: private, no-store`. The receipt gives the Runner evidence for the route decision. Checkout, reservation, consumption and inference all run through their own entry points.

## Request

| Field | Required value |
| --- | --- |
| `lane`, `agent_id` | Exact binding ref in the path and its authenticated agent UUID |
| `task_id` | UUID of the card currently assigned to the caller in the receiver workspace |
| `artifact_id`, `artifact_revision` | Both omitted for a work card. For ordinary QA, the reviewed card UUID and the 40-character lowercase GitLab MR HEAD SHA |
| `profile_id` | `google/gemini/api`, backed by logical account `google/gemini` with provider `google` and mode `api` |
| `fence` | Object with `catalog_revision`, `catalog_digest`, and `admission_revision` from current Runtime reservation expectations. Use the task-admission revision for a task-scoped grant |
| `profile_revision`, `pool_set_digest` | Current reservation expectations for this binding and profile. The digest includes the virtual binding limit pool when configured |

## Response and authority

| Fields | Authority and interpretation |
| --- | --- |
| `query` | Every request field echoed after Mesh verifies the binding and active grant, `MayAccessTask`, current assignment and admissible task state. For QA, existing ordinary-review provenance and live GitLab establish the exact recipient, MR and SHA |
| `admission_status` | `allowed` after Mesh checks current binding or task-scoped admission and the full reservation fence. A task admission already attached to a reservation cannot produce this pre-reservation receipt |
| `api_profile_pools` | `[["google/gemini/api", ["<canonical-pool-id>", "..."]]]`. Mesh includes every physical API pool from the admitted profile, with owner-qualified canonical IDs. The virtual binding limit pool belongs to the reservation fence |
| `exact_account_ready`, `auth_status`, `external_account_ref`, `native_source_ref` | Current native report under the dedicated operator-configured grant owned by the native observer. A usable report has ready=true, auth=verified and the configured native account (`MESH_RUNTIME_GEMINI_NATIVE_ACCOUNT`, default `google-native`) |
| `pool_evidence`, `api_stage_complete` | Per-pool `pool_id`, `status`, and `observed_at` from the native observer's batch. Complete means every listed pool has a current `available` or `quota_exhausted` observation. Missing or unknown observations leave the stage incomplete |
| `spend_status`, `spend_source_ref` | Current spend decision for the exact query from a different grant. The workspace owner owns the payment policy. A designated operator owns the publisher for the dedicated `spend-policy-issuer` principal. Missing, unmatched, expired or unusable evidence yields `unknown`. Explicit `exhausted` identifies a confirmed spend-policy denial |
| `source_ref`, `observed_at`, `valid_until` | Mesh source ref and aggregate Unix-second observation window. Mesh uses the older upstream observation and the earliest expiry across both reports, binding freshness and QA proof. If the combined window cannot be established, the timestamps are zero |
| `decision`, `reason`, `launch_authorized` | `available` requires all gates and pools available. `quota_exhausted` requires all gates, known spend availability and a complete pool set with an exhausted required pool. All other evidence outcomes are `hold`. `launch_authorized` is always false |

On HTTP errors or an unreachable source the adapter must hold. An adapter for `runtime_google_stage.py` compares the returned `query` to its original StageQuery before constructing StageEvidence. It maps the receipt window and evidence fields directly, and builds PoolEvidence using the canonical IDs, Unix timestamps and `provider_quota` evidence kind. It sets QA allowed for the exact verified pair when present and retains the Runner's ordinary QA model independence and launch checks. Only complete verified quota exhaustion can advance the Google quota stage. Spend exhaustion, auth failures, incomplete evidence and stale evidence hold.

## Reporting endpoints

Set `MESH_RUNTIME_STAGE_NATIVE_GRANT_ID` and `MESH_RUNTIME_STAGE_SPEND_GRANT_ID` to distinct agent workspace grant UUIDs owned by the resource workspace. Route auth resolves each presenter's grant and matches it to its configured role. The requester is a third, bound agent. The report endpoints are default off until both grants are configured. A revoked or rotated reporting grant invalidates its previous evidence.

| Endpoint under `/api/v1/workspaces/{owner}/runtime/google-stage/` | JSON body |
| --- | --- |
| `PUT native-attestation` | `source_ref`, `observed_at`, `valid_until`, `catalog_revision`, `catalog_digest`, `profile_id`, `external_account_ref`, `exact_account_ready`, `auth_status` (`verified` or `unverified`), and `pools` (object mapping canonical physical pool IDs to `available`, `quota_exhausted` or `unknown`) |
| `PUT spend-attestation` | `source_ref`, `observed_at`, `valid_until`, `query` (the full StageQuery), and `spend_status` (`available`, `exhausted` or `unknown`) |

Publisher timestamps are integer Unix seconds. Publish current observations that expire within 120 seconds of `observed_at`. Each native report is a batch with a common observation time. Use a short opaque nonsecret source ref, with up to 256 letters, numbers or `._:/-` characters and no URL query or fragment. Native account IDs other than the configured `MESH_RUNTIME_GEMINI_NATIVE_ACCOUNT` (default `google-native`) receive an HTTP 400. A reporter that loses verified readiness publishes a newer unverified observation for the canonical account. Success is HTTP 204. A newer observation supersedes the older one for its subject. An identical retry is accepted and a conflicting or older observation receives HTTP 409.

The spend policy decision is recorded in #ee375374 and its publisher is tracked in #dc84497f. Runner integration and lane activation are tracked in #82073ee5 and #b4c7ec49.

## Stand check

Run from the Mesh checkout. The command provisions an isolated, migrated PostgreSQL instance and runs real HTTP authentication with separate worker, native and spend principals and a read-only GitLab HTTP fixture.

```sh
make test-pkg PKG=./internal/handler \
  'GO_TEST_P_FLAG=-run TestRuntimeGoogleStageReceiptHTTP -v'
```

The check requires a fresh available QA receipt, then changes the requester, task, artifact, MR HEAD, fence, native account, publisher credentials, freshness and pool/spend observations. It verifies the complete exhaustion and hold cases and compares the task, admission, reservations and claims before and after repeated receipt reads. The fixture accepts only GitLab reads and the response exposes no credential material.
