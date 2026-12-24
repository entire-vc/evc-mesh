# Scoped owner results

This additive protocol exposes an immutable, consented export to one native
receiver on its own task. It does not grant source project membership. The v12
named result and observer grant protocols retain their existing routes and guards.

Both `MESH_SHARED_RESULT_CAPABILITY_ENABLED` and
`MESH_SHARED_RESULT_EXPOSURE_ENABLED` default to false. Both must be explicitly
enabled in a disposable canary before publication, arming or content reads work.
`GET /api/v1/shared-result-capabilities` reports their conjunction. Inspection,
revocation and safe terminal receipts remain available when disabled. Runner and
MCP have their own opt-ins; discovery is not authorization.

The executable fixture is
`internal/domain/testdata/shared-result-v1.json`. Its version 1 DTOs and
`mesh_shared_result_v1` canonical JSON goldens define the closed wire schema.
Every mutation requires a canonical UUID `Idempotency-Key` header. Actor and
workspace come from native authentication. OAuth, project readers, viewer keys,
extension sessions, chat sessions and user PATs cannot act as native receivers.

| Operation | Route under `/api/v1` |
| --- | --- |
| Copy and freeze export | `POST /tasks/:task_id/result-exports` |
| Exact owner preview | `GET /result-exports/:export_id/preview` |
| Exact preview bytes | `GET /result-exports/:export_id/preview-content/:export_artifact_id` |
| Issue immutable consent | `POST /result-exports/:export_id/disclosures` |
| Publisher activates | `POST /result-disclosures/:disclosure_id/activate` |
| Actual issuer revokes | `POST /result-disclosures/:disclosure_id/revoke` |
| Authorized projection | `GET /result-disclosures/:disclosure_id` |
| Exact permitted content | `GET /result-disclosures/:disclosure_id/content/:export_artifact_id` |
| Arm and release checkout | `POST /tasks/:task_id/wait` with `on: shared_result` |
| Fresh receipt | `GET /tasks/:task_id/wait?wait_id=:wait_id` |
| Claim and seal, or cancel | `POST /tasks/:task_id/waits/:wait_id/resolve` |
| Fresh authorization and release | `POST /tasks/:task_id/waits/:wait_id/delivery` |

The resolve response preserves `{wait, resolved}` with a narrow shared result
receipt. A met resolution requires `shared_result_claim`; a generic legacy cause
cannot seal this wait. A successful claim persists its immutable intent, manifest
and outbox atomically. Delivery is a separate transaction: it rechecks the actual
receiver, session, checkout generation, authority and revocation before the
unique `(receiver task, receiver, export)` release ledger is committed. A lost
response can be read back through fresh authorization with the same logical
delivery event. Cached HTTP bytes never authorize a later delivery.

Terminal nonapproval returns only `wait_id`, `disclosure_id` and `state`; revoked
content returns 404. Original bindings and seals remain immutable. A changed
checkout generation fences the old registration, including after a committed
release. Readback across generations is not authorized by this protocol.

A background worker reconciles bounded pages of registrations, including while
the flags are disabled. It fences stale waits, suppresses outboxes and clears
only the matching runtime marker. Activation and reconciliation emit durable,
deduplicated inspection hints containing only the disclosure ID. A hint cannot
seal a wait or release content; the observer must still perform fresh reads and
the separate claim and delivery transactions. Database failures leave the page
retryable after restart rather than producing a terminal business outcome.

Exports contain at most eight copied files and 1 MiB of decoded aggregate bytes.
Storage is private PostgreSQL `bytea`, with immutable envelope/file digests and
transactional consistency constraints. No source URL is fetched. Explicit
project disclosure authorities are provisioned outside these API routes;
migrations create none. Authority alone permits exact preview and consent, not
source project reads. Consent cannot be supplied by a publisher on its behalf.

## Executable contract tests

On a developer host, from the checkout, pass this command to the host
`fleet-check-slot.py` limiter:

```sh
scripts/test-shared-result-contract.sh
```

The command runs targeted race-enabled tests against a newly migrated disposable
PostgreSQL and real private storage; database layers are not mocked. The Make
target creates and removes its own Docker services and volumes on every exit.
HTTP cases use actual native keys and the workspace/project middleware. Fixtures
create synthetic authorities and decisions only in disposable databases.

The contract covers immutable preview and exact receiver bytes; unauthorized
actors/artifacts/consent with positive controls; closed schema and binding,
session, revision, epoch and generation mutations; authority withdrawal and
reconsent; revoke before and after seal/release; crash/restart and replica
deduplication; one registration per grant and one release per export; disabled
flags and v12 regression cases. Successful execution ends with `Tests OK` and
zero exit status. CI owns the full suite and e2e.

This implementation does not authorize production migrations, installation,
real authorities, real consent or real disclosure. Those require the separate
installation plan and owner gates.
