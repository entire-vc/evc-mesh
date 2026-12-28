package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/entire-vc/evc-mesh/internal/apisource"
)

// MCP-OAuth sec. RequirePermission clamps an OAuth connector (mot_
// token) to its consenting user's workspace role, but only on routes registered
// behind rbac(). Every other route under agent-auth ran the connector with no
// role check at all — including PATCH /projects/:id, the status routes and the
// memory writes — so a viewer, who holds no write permission, could consent once
// and then write through a connector.
//
// This test is what keeps that from coming back. It reads the real route
// registrations out of main.go (an AST walk, not a grep: a guard that is renamed,
// reordered, or mentioned only in a comment does not count) and fails when a
// route that can change state is neither behind a role guard nor in the reviewed
// allow-list below.
//
// Read routes (GET/HEAD) are out of scope on purpose: what a role may READ is
// the same for a viewer connector as for that viewer in the web app, and the
// tenant boundary on them is enforced group-wide by WorkspaceRLS and
// RequireWorkspaceMemberScoped (see tenancy_wiring_test.go).

// auditGuardCalls are the middleware constructors that put a role bar (or a
// human-only bar) on a route. Keys are the callee as written in main.go.
var auditGuardCalls = map[string]string{
	"rbac":                                "rbac",
	"connectorRBAC":                       "connector-clamp",
	"connectorSelfOrRBAC":                 "connector-clamp",
	"mw.RequirePermission":                "rbac",
	"mw.RequireSelfOrPermission":          "rbac",
	"mw.RequireSelfUserOrPermission":      "rbac",
	"mw.RequireConnectorPermission":       "connector-clamp",
	"mw.RequireConnectorSelfOrPermission": "connector-clamp",
	"mw.RequireUserAuth":                  "human-only",
}

// auditAllowList holds the state-changing routes that carry no role guard, each
// with the reason that is safe for a connector whose user is a viewer. An entry
// is a claim a reviewer can check against the handler, not a waiver: if the
// reason stops being true, the entry has to go and the route needs a guard.
var auditAllowList = map[string]string{
	"POST /result-exports/:export_id/disclosures":                                                        "SharedResultHandler requires a plain native non-reader, non-viewer identity; SharedResultRepo.Authorize locks the exact immutable export and checks the caller's explicit current disclosure authority and owner decision, never source membership or a connector role; both capability flags default OFF",
	"POST /result-disclosures/:disclosure_id/activate":                                                   "SharedResultHandler refuses OAuth, user PAT, extension/chat, reader and viewer principals; SharedResultRepo.Activate requires the actual pinned publisher with current source write access and assignee generation under locks, plus live explicit consent authority; both capability flags default OFF",
	"POST /result-disclosures/:disclosure_id/revoke":                                                     "SharedResultHandler requires a plain native non-reader, non-viewer identity; SharedResultRepo.Revoke only accepts the actual immutable consent issuer with a current explicit disclosure authority under locks, including while disabled; it grants no source membership or new disclosure",
	"POST /native-review/receipts":                                                                       "a plain agent credential is only honoured when it equals the exact identity named by the operator-written enrollment (NativeReviewRepo, issuer); the handler refuses unauthenticated callers, OAuth-connector and viewer users are not enrolled identities and get refusal with zero rows written, and the default OFF clock denies every reservation",
	"POST /native-review/authorities":                                                                    "a plain agent credential is only honoured when it equals the exact identity named by the operator-written enrollment (NativeReviewRepo, authority issuer); the handler refuses unauthenticated callers, OAuth-connector and viewer users are not enrolled identities and get refusal with zero rows written, and the default OFF clock denies every reservation",
	"POST /native-review/authorities/:authority_id/revoke":                                               "a plain agent credential is only honoured when it equals the exact identity named by the operator-written enrollment (NativeReviewRepo, authority issuer); the handler refuses unauthenticated callers, OAuth-connector and viewer users are not enrolled identities and get refusal with zero rows written, and the default OFF clock denies every reservation",
	"POST /native-review/deliveries":                                                                     "a plain agent credential is only honoured when it equals the exact identity named by the operator-written enrollment (NativeReviewRepo, publisher); the handler refuses unauthenticated callers, OAuth-connector and viewer users are not enrolled identities and get refusal with zero rows written, and the default OFF clock denies every reservation",
	"POST /native-review/reservations":                                                                   "a plain agent credential is only honoured when it equals the exact identity named by the operator-written enrollment (NativeReviewRepo, consumer); the handler refuses unauthenticated callers, OAuth-connector and viewer users are not enrolled identities and get refusal with zero rows written, and the default OFF clock denies every reservation",
	"POST /runner/chat/runners":                                                                          "ChatRunnerRepo.RegisterRunner refuses callers that are not agents (403) and only adds a runner under the calling agent itself; the bearer is shown once and never readable again, and an OAuth connector carries no agent identity",
	"POST /runner/existing-session/receivers":                                                            "ExistingSessionHandler.receiverCaller needs a plain agent key plus that agent's own runner bearer (403 otherwise); registration only declares the caller's own session and who may send to it; OAuth connectors are refused",
	"DELETE /runner/existing-session/receivers/:receiver_id":                                             "needs a plain agent key and the runner bearer; ExistingSessionRepo.Revoke matches receiver, agent and runner in one UPDATE and only withdraws the caller's own registration; OAuth connectors are refused",
	"POST /runner/existing-session/deliveries/:delivery_id/ack":                                          "needs a plain agent key and the runner bearer; ExistingSessionRepo.Ack only serves the exact registered runner, host, session and revision (403 otherwise); OAuth connectors are refused",
	"POST /existing-session/deliveries":                                                                  "plain agent key only (OAuth connectors and chat-session tokens are refused); ExistingSessionRepo.Enqueue admits only a sender the receiver itself listed, for an exactly registered target, and never grants rights by workspace membership",
	"POST /runner/host-local-qa/v1/receivers":                                                            "HostLocalQAHandler.receiver needs a plain agent key plus that agent's own runner bearer; the body target must equal the authenticated workspace, agent and runner and the one fixed policy (403 otherwise); default OFF; OAuth connectors are refused",
	"DELETE /runner/host-local-qa/v1/receivers/:receiver_id":                                             "needs a plain agent key and the runner bearer; HostLocalQARepo.Revoke matches receiver, agent and runner in one UPDATE and only withdraws the caller's own admission; OAuth connectors are refused",
	"POST /runner/host-local-qa/v1/deliveries/:delivery_id/ack":                                          "needs a plain agent key and the runner bearer; HostLocalQARepo.Ack only serves the exact registered runner and requires the body to repeat every binding id, hash and identity of the delivery (403 otherwise); default OFF; OAuth connectors are refused",
	"POST /runner/host-local-qa/v1/deliveries/:delivery_id/check":                                        "needs a plain agent key and the runner bearer; HostLocalQARepo.Check is read-only and answers only the exact registered runner for an active, unexpired, unrevoked assignment (403 otherwise); default OFF; OAuth connectors are refused",
	"POST /host-local-qa/v1/deliveries":                                                                  "plain agent key only (OAuth connectors and chat-session tokens are refused); HostLocalQAHandler admits only a sender the fixed policy and the receiver both list, for the one fixed policy target of the key's workspace; default OFF; never grants rights by workspace membership",
	"DELETE /runner/chat/runners/:runner_id":                                                             "ChatRunnerRepo.RevokeRunner matches the runner id and the calling agent in one UPDATE (404 for anyone else's runner) and only withdraws a credential; an OAuth connector carries no agent identity",
	"POST /runner/chat/commands/:command_id/ack":                                                         "ChatRunnerRepo.AckCommand refuses callers that are not agents and commands of any other agent (403); it only closes an order addressed to the calling agent's own runner, and one addressed to a specific runner only for the holder of that runner's credential, and an OAuth connector carries no agent identity",
	"POST /runner/chat/turns/:id/start":                                                                  "handler refuses OAuth connectors and chat-session tokens and requires the presented agent key; ChatRunnerRepo.StartTurn pins the turn to that key's workspace and agent, the runner id and the current claim_token, and only moves a turn the caller already holds from claimed to streaming, so it grants no task or project write",
	"POST /runner/chat/turns/:id/session-token":                                                          "handler refuses OAuth connectors and chat-session tokens and requires the presented agent key; ChatRunnerRepo.SessionContext pins the turn to that key's workspace and agent, the runner id, the current claim_token, a streaming turn with a live lease and the current epoch, and takes user and project from the turn's own thread; the cst_ it mints is clamped to the user's live role, so it grants no task or project write by itself",
	"POST /runner/chat/turns/:id/lease":                                                                  "handler refuses OAuth connectors and chat-session tokens and requires the presented agent key; ChatRunnerRepo.RenewLease pins the turn to that key's workspace and agent, the runner id and the current claim_token, and only extends the lease of a turn the caller already holds, so it grants no task or project write",
	"POST /runner/chat/turns/:id/events":                                                                 "handler refuses OAuth connectors and chat-session tokens and requires the presented agent key; the repository serves only a turn of that key's own agent, held by the calling runner id, and checks the current claim_token against live state, so it grants no task or project write and only publishes to the thread owner's channel",
	"POST /projects/:proj_id/chat/attachments":                                                           "ChatAttachmentRepo.Create refuses agents and OAuth connectors (user_only) and only records a pending row in a thread the signed-in caller owns (thread_not_found for anyone else), within the workspace size limit; the project role is the chat extension's allowed_roles, not a task-write permission",
	"POST /projects/:proj_id/chat/acp/:acp_agent_id":                                                     "requires a scoped personal API token with read and write; project membership and Agent Chat Gate are checked, and session operations use only the caller-owned ACP read-only thread for the agent in the path",
	"POST /projects/:proj_id/chat/threads":                                                               "AgentChatRepo.Gate refuses OAuth connectors and agent keys (403 user_only) before any write; a thread is resolved by the caller's own user id in SQL, so no role or connector can touch someone else's thread",
	"PATCH /projects/:proj_id/chat/threads/:thread_id":                                                   "AgentChatRepo.Gate refuses OAuth connectors and agent keys (403 user_only) before any write; a thread is resolved by the caller's own user id in SQL, so no role or connector can touch someone else's thread",
	"POST /projects/:proj_id/chat/threads/:thread_id/messages":                                           "AgentChatRepo.Gate refuses OAuth connectors and agent keys (403 user_only) before any write; a thread is resolved by the caller's own user id in SQL, so no role or connector can touch someone else's thread",
	"POST /projects/:proj_id/chat/threads/:thread_id/stop":                                               "AgentChatRepo.Gate refuses OAuth connectors and agent keys (403 user_only) before any write; a thread is resolved by the caller's own user id in SQL, so no role or connector can touch someone else's thread",
	"POST /projects/:proj_id/rules/handoff/decide":                                                       "read-only computation behind projAccess: reads the project workflow and assignment rules, persists nothing and mutates no task; POST only because the runner sends per-card facts in the body",
	"POST /workspaces/:ws_id/runner-private-admissions":                                                  "RunnerPrivateAdmissionHandler refuses users, PATs, extension/chat tokens and OAuth connectors, requiring a plain agent key matching the default-OFF operator policy issuer_id for the single configured workspace_id",
	"POST /workspaces/:ws_id/runner-private-admissions/:admission_id/revoke":                             "RunnerPrivateAdmissionHandler refuses users, PATs, extension/chat tokens and OAuth connectors, requiring a plain agent key matching the default-OFF operator policy issuer_id for the single configured workspace_id",
	"POST /workspaces/:ws_id/runner-private-admissions/:admission_id/preflight":                          "read-only check; RunnerPrivateAdmissionHandler refuses users, PATs, extension/chat tokens and OAuth connectors, requiring a plain agent key matching the default-OFF operator policy installer_id for the single configured workspace_id",
	"POST /workspaces/:ws_id/runner-private-admissions/:admission_id/operations":                         "RunnerPrivateAdmissionHandler refuses users, PATs, extension/chat tokens and OAuth connectors, requiring a plain agent key matching the default-OFF operator policy installer_id for the single configured workspace_id",
	"POST /workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id/reconcile": "RunnerPrivateAdmissionHandler refuses users, PATs, extension/chat tokens and OAuth connectors, requiring a plain agent key matching the default-OFF operator policy installer_id for the single configured workspace_id",
	"POST /workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id/rollback":  "RunnerPrivateAdmissionHandler refuses users, PATs, extension/chat tokens and OAuth connectors, requiring a plain agent key matching the default-OFF operator policy installer_id or recovery_operator_id for the single configured workspace_id",
	"POST /workspaces/:ws_id/runtime/controllers/:controller_ref/quota-observations":                     "handler/repository refuses users and OAuth connectors, requires the presented owner-workspace agent key and freshly checks the controller's exact active reporter grant; it only stores informational quota observations for that controller's own pools and cannot mutate the desired catalog, receiver admission or launch work",
	"POST /workspaces/:ws_id/runtime/controllers/:controller_ref/execution-instances":                    "handler/repository refuses users and OAuth connectors, requires the presented owner-workspace agent key and freshly checks the controller's exact active reporter grant and, per row, the admitted binding, project membership and Runner project enablement; it only stores read-only execution telemetry and cannot mutate the desired catalog, receiver admission, leases or launch work",
	"POST /workspaces/:ws_id/runtime/controllers/:controller_ref/execution-reports":                      "handler/repository refuses users and OAuth connectors, requires the presented owner-workspace agent key and freshly checks the controller's exact active reporter grant and, per row, the admitted binding, project membership and Runner project enablement; it only stores read-only execution telemetry and cannot mutate the desired catalog, receiver admission, leases or launch work",
	"POST /workspaces/:ws_id/runtime/controllers/:controller_ref/report":                                 "handler/repository refuses users and OAuth connectors, requires the presented owner-workspace agent key and freshly checks the controller's exact active reporter grant; it cannot mutate desired catalog, receiver admission or launch work",
	"POST /workspaces/:ws_id/runtime/artifacts/:provenance_artifact_id/provenance":                       "handler/repository refuses users and OAuth connectors and requires the presented owner-workspace agent key with a fresh exact reporter grant check; it only records authorship facts for an artifact revision and cannot mutate the catalog, admission or launch work",
	"PUT /workspaces/:ws_id/runtime/bindings/:binding_id/policy":                                         "authorizes the resource OWNER workspace (query resource_owner_workspace_id), not the receiving :ws_id, so a receiver-side role guard would wrongly reject owner admins; RuntimeRepo.SetBindingPolicy requires a human owner/admin of the owner workspace in the transaction and refuses agents and OAuth connectors",
	"PUT /workspaces/:ws_id/runtime/bindings/:binding_id/reservation-limit":                              "shares the policy endpoint's transaction guard; the resource owner's human admin can edit the limit without receiver membership, and agent keys and OAuth connectors are refused",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/google-stage-receipt":                          "read-only route with a plain agent key, the exact bound agent, MayAccessTask, current task assignment and exact catalog and admission fences. Returns no launch authority",
	"PUT /workspaces/:ws_id/runtime/google-stage/native-attestation":                                     "an exact configured native-reporter owner-workspace agent grant writes only its observation for the canonical Gemini API profile",
	"PUT /workspaces/:ws_id/runtime/google-stage/spend-attestation":                                      "a separate configured spend-policy owner-workspace agent grant writes only its decision for a currently admitted binding and task",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/preview":                                       "read-only advisory computation behind the same exact-grant binding check as GET binding (runtimeBoundCaller); persists nothing and always answers launch_authorized=false",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/ops-prechange-assignments":                     "MayAccessTask and the exact authenticated source owner agent in the receiving workspace are required; the independent reviewer and profile must belong to the configured binding",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/reservations":                                  "RuntimeRepo refuses OAuth connectors and every caller except the exact bound agent key (runtimeReservationWriter + runtimeBoundCaller); no role grants execution admission",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/reservations/check-capacity":                   "RuntimeRepo checks the W3 binding, exact bound agent grant and current writer authority before reading capacity",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/consume":          "RuntimeRepo refuses OAuth connectors and every caller except the bound agent key that owns the reservation",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/renew":            "RuntimeRepo refuses OAuth connectors and every caller except the bound agent key that owns the reservation, with the exact writer fence and live checkout or independent review assignment",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/release":          "RuntimeRepo refuses OAuth connectors; only the reservation's own agent key or a receiving-workspace owner/admin with the exact writer fence and a stop proof",
	"PUT /workspaces/:ws_id/runtime":                                                                     "runtimeCatalogRBAC applies rbac(PermManageWebhooks) to people and OAuth connectors unchanged; an X-Agent-Key agent reaches RuntimeRepo.runtimeCatalogEditor, which in the transaction requires a live runtime_manager grant from the agent's own operator, that operator owning or administering :ws_id, and the agent connected to :ws_id (home workspace or live workspace grant), and records the agent as author_agent_id",
	"POST /workspaces/:ws_id/runtime/restore":                                                            "runtimeCatalogRBAC applies rbac(PermManageWebhooks) to people and OAuth connectors unchanged; an X-Agent-Key agent reaches RuntimeRepo.runtimeCatalogEditor, which in the transaction requires a live runtime_manager grant from the agent's own operator, that operator owning or administering :ws_id, and the agent connected to :ws_id (home workspace or live workspace grant), and records the agent as author_agent_id",
	"PUT /agents/me/operator-runtime":                                                                    "UserRuntimeRepo.SaveAsManager refuses OAuth connectors and users, and requires the presented agent key to hold a live runtime_manager assignment from its own operator; it edits only that operator's runtime document",
	"PUT /agents/me/operator-runtime/agents/:agent_id/limits":                                            "UserRuntimeRepo.SetLimitsAsManager refuses OAuth connectors and users, requires a live runtime_manager assignment, and touches only agents whose operator is the assigning user",
	"PUT /agents/:agent_id/repository-access":                                                            "AgentRepositoryAccessRepo.authorize, inside the compare-and-swap transaction: OAuth connectors refused; a person must be the agent's operator or an owner/admin of its workspace; an agent key only with a live runtime_manager grant from the target's own operator and never for itself",
	"PATCH /auth/me":    "handler resolves the caller with GetUserID; an agent has no user identity and gets 401",
	"POST /auth/logout": "handler resolves the caller with GetUserID; an agent has no user identity",
	"POST /workspaces":  "handler refuses agents outright (403 \"agents cannot create workspaces\")",

	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/ops-prechange-ship":              "requires the exact native reviewer workspace agent grant, source project access and a linked released native review",
	"PUT /workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/ops-prechange-completion":         "requires an exact protected workspace agent grant independent of both participants, source project access and a linked released native review",
	"POST /workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/ops-prechange-completion/verify": "read-only check of the protected receipt for the original source owner or exact reviewer grant with source project access",

	"POST /documents/:doc_id/resolve-anchor": "read-only computation: resolves a text anchor against the markdown and writes nothing",
	"PUT /documents/:doc_id/watch":           "the caller's own watch subscription on a document it can already read; no shared state",
	"DELETE /documents/:doc_id/watch":        "the caller's own watch subscription; removing it affects nobody else",

	"PATCH /agents/me":                "acts on the caller's own agent record only (route has no id); the handler refuses a callback_url from a connector (server-side request to a caller-chosen address), the rest is cosmetic self-description",
	"POST /agents/me/controller":      "the caller's own controller lease, keyed by the agent key; route has no id and cannot name another agent",
	"POST /agents/me/sessions/report": "the caller's own usage telemetry; route has no id and cannot name another agent",
	"POST /agents/heartbeat":          "the caller's own presence; route has no id and cannot name another agent",

	"POST /projects/:proj_id/views": "saved_views.created_by is NOT NULL REFERENCES users(id) and an agent's caller id is the nil UUID, so an agent cannot create one",
	"PATCH /views/:view_id":         "service refuses unless view.CreatedBy == caller; an agent's caller id is the nil UUID and matches no view",
	"DELETE /views/:view_id":        "service refuses unless view.CreatedBy == caller; an agent's caller id is the nil UUID and matches no view",

	"POST /rules/evaluate": "dry-run: returns the violations a change would raise and applies nothing",

	"POST /notifications/mark-read":              "keyed on the caller's user_id, which an agent does not have; touches no one else's notifications",
	"PUT /notifications/preferences":             "keyed on the caller's user_id, which an agent does not have",
	"DELETE /notifications/preferences/:pref_id": "keyed on the caller's user_id, which an agent does not have",
	"POST /me/push-subscriptions":                "keyed on the caller's user_id, which an agent does not have",
	"DELETE /me/push-subscriptions":              "keyed on the caller's user_id, which an agent does not have",
	"POST /me/mentions/:comment_id/seen":         "marks the caller's own mention row as seen; another actor's rows are not addressable",
	"POST /me/document-mentions/:dcom_id/seen":   "marks the caller's own mention row as seen; another actor's rows are not addressable",
	"PUT /me/ui-state/:scope":                    "keyed on the session user's own id; handler refuses every non-user principal and checks project membership for the scope",
	"DELETE /me/tokens/self":                     "handler requires mw.GetUserPAT (403 for JWT, agent key, and OAuth connectors) and revokes strictly the authenticating token itself",

	"POST /ext/me/token/rotate":                  "handler refuses every principal except an extension actor (403) and acts on that actor's own connection only; route has no id, and the capability guard requires api:ext_token:self_rotate",
	"DELETE /ext/me/token/previous":              "handler refuses every principal except an extension actor (403) and acts on that actor's own connection only; route has no id, and the capability guard requires api:ext_token:self_rotate",
	"POST /ext/me/events/:delivery_id/redeliver": "handler refuses every principal except an extension actor (403); the delivery must belong to a subscription of that actor's own connection (404 otherwise) and be an event it still consents to, and the call only resends the stored event to that subscription's own target",
	"POST /ext/me/authorize":                     "read-only check despite POST: handler refuses every principal except an extension actor (403), writes nothing, answers only about its own workspace (404 outside it) from current membership rows; the capability guard requires api:members:authorize",

	"POST /spark/agents/:agent_id/install": "handler calls requireRegisterAgent for the target workspace; PermRegisterAgent is absent from agentPerms, so no agent identity passes",
	"POST /extensions/catalog/sync-runner": "handler requires a verified X-Agent-Key for one configured agent UUID, denies everyone when unset, and can only verify a fixed agent-runner release against the signed catalog without invoking install or policy enforcement",
}

// auditConnectorGuards pins WHICH guard each connector-clamped route carries.
// The presence check above cannot tell connectorRBAC(PermManageProject) from
// connectorRBAC(PermAddComment); swapping a bar for a weaker one would pass it.
// Changing an entry here is the review moment for that decision.
var auditConnectorGuards = map[string]string{
	"PATCH /projects/:proj_id":                     "connectorRBAC(mw.PermManageProject)",
	"POST /uploads/:upload_id/confirm":             "connectorRBAC(mw.PermUploadArtifact)",
	"POST /projects/:proj_id/statuses":             "connectorRBAC(mw.PermManageProject)",
	"PATCH /projects/:proj_id/statuses/:status_id": "connectorRBAC(mw.PermManageProject)",
	"PUT /projects/:proj_id/statuses/reorder":      "connectorRBAC(mw.PermManageProject)",
	"POST /tasks/:task_id/checkout":                "connectorRBAC(mw.PermUpdateTask)",
	"DELETE /tasks/:task_id/checkout":              "connectorRBAC(mw.PermUpdateTask)",
	"PATCH /tasks/:task_id/checkout":               "connectorRBAC(mw.PermUpdateTask)",
	"POST /projects/:proj_id/updates":              "connectorRBAC(mw.PermAddComment)",
	"POST /projects/:proj_id/knowledge":            "connectorRBAC(mw.PermWriteMemory)",
	"POST /memories":                               "connectorRBAC(mw.PermWriteMemory)",
	"POST /memories/import":                        "connectorRBAC(mw.PermWriteMemory)",
	"DELETE /memories/:id":                         "connectorRBAC(mw.PermWriteMemory)",
	"POST /memories/:id/archive":                   "connectorRBAC(mw.PermWriteMemory)",
	"POST /memories/:id/unarchive":                 "connectorRBAC(mw.PermWriteMemory)",
	// /memories/reindex, /backfill-chunks, /rechunk-stale, /backfill-doc-index
	// moved to rbac(mw.PermMemoryIndex) (task 440358b6): connectorRBAC left a
	// plain human JWT, including a viewer, untouched on these routes.
	"POST /agents/:agent_id/activity": "connectorSelfOrRBAC(\"agent_id\", mw.PermDeleteAgent)",
}

// auditPublicWrites are the state-changing routes registered OUTSIDE the
// agent-auth group `api`. None of them runs behind DualAuth, so a connector token
// is not what authenticates them; the list exists so that a new write route added
// to `e`, `v1` or a sub-group cannot go unnoticed just because the walk only
// looks at `api`. Key: "<receiver> <METHOD> <path literal>".
var auditPublicWrites = map[string]string{
	"registerGroup POST /register":                      "public sign-up: creates a new user, no existing identity involved",
	"loginGroup POST /login":                            "public login: authenticated by the credentials in the body",
	"refreshGroup POST /refresh":                        "public: authenticated by the refresh token itself",
	"v1 POST /auth/device/start":                        "public RFC 8628 device flow initiation: rate-limited, creates a short-lived pending code carrying no privileges until an interactive user approves it",
	"v1 POST /auth/device/poll":                         "public RFC 8628 device flow poll: rate-limited and per-code slow_down throttled, authenticated by the 256-bit device_code (keyed digest lookup) and strictly one-shot consumed on approval",
	"invitePublicGroup POST /:token/accept":             "public: authenticated by the single-use invite token in the path",
	"e POST /webhooks/github":                           "authenticated by the GitHub HMAC signature, not a session",
	"v1 POST /gate-intake":                              "authenticated only by an mgi_ gate-intake token (mw.GateIntakeGuard, Echo-level, + RequireGateIntakePrincipal; any other credential is 401); creates one card at the destination bound to the principal on the server, never one the caller names (docs/gate-intake.md)",
	"v1 POST /lead-accept-registry/attestations":        "authenticated only by an mlp_ lead-accept publisher token (mw.LeadAcceptGuard, Echo-level, + RequireLeadAcceptPrincipal(publisher); any other credential is 401/403); appends one registry observation row under an advisory lock, changes no card, approval or merge (docs/lead-accept-context.md)",
	"e POST /api/v1/integrations/github/webhook":        "authenticated by the GitHub HMAC signature, not a session",
	"e POST /webhooks/gitlab":                           "authenticated by the GitLab secret token header, not a session",
	"e POST /internal/secrets/materialize":              "DirectOnly plus SpawnerAuth: an allowlisted spawner agent key (MESH_SPAWNER_AGENT_IDS), never a bearer token",
	"e POST /internal/chat-sessions/tokens":             "DirectOnly plus ChatControllerAuth: reachable only by the chat runner's controller credential; ChatSessionService re-checks user, agent and project against live state",
	"e POST /internal/chat-sessions/:session_id/renew":  "DirectOnly plus ChatControllerAuth: runner-only; renewal copies the stored binding and re-checks it",
	"e POST /internal/chat-sessions/:session_id/revoke": "DirectOnly plus ChatControllerAuth: runner-only; revokes every token of one chat session",
	"adminGroup PUT /workspaces/:ws_id/limits":          "gated by quotaHandler.AdminAuth (constant-time MESH_ADMIN_API_TOKEN or verified human InstanceAdmin; fails closed when unset and refuses agent keys and non-admin JWTs)",
}

// auditRoute is one api.<METHOD>("<path>", handler, middleware...) registration.
type auditRoute struct {
	method string
	path   string
	// guard is "" when the route has no role guard, otherwise the kind of guard
	// (rbac, connector-clamp, human-only).
	guard string
	// mws are the middleware arguments as written, for the printed table.
	mws []string
}

func (r auditRoute) key() string { return r.method + " " + r.path }

func calleeName(e ast.Expr) string {
	switch f := e.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok {
			return x.Name + "." + f.Sel.Name
		}
	}
	return ""
}

// parseAuditRoutes returns every registration on the agent-auth group `api`.
// It fails the test if main.go registers routes on that group in a form this
// walk cannot read (Any, Add, Match, Group, Static, File): such a route would be
// invisible to the guard below, which is worse than a failing test.
func parseAuditRoutes(t *testing.T) []auditRoute {
	t.Helper()

	fset := token.NewFileSet()
	file, err := apisource.Parse(fset, ".", 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}

	var routes []auditRoute
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || recv.Name != "api" {
			return true
		}
		switch sel.Sel.Name {
		case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD":
		case "Any", "Add", "Match", "Group", "Static", "File", "RouteNotFound", "CONNECT", "OPTIONS", "TRACE", "PROPFIND", "REPORT":
			t.Errorf("main.go:%d registers a route on the agent-auth group with api.%s(...), which the RBAC route audit cannot read; "+
				"use api.GET/POST/PUT/PATCH/DELETE or extend parseAuditRoutes",
				fset.Position(call.Pos()).Line, sel.Sel.Name)
			return true
		default:
			return true
		}
		if len(call.Args) < 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			t.Errorf("main.go:%d: api.%s path is not a string literal; the RBAC route audit cannot read it",
				fset.Position(call.Pos()).Line, sel.Sel.Name)
			return true
		}
		path, uerr := strconv.Unquote(lit.Value)
		if uerr != nil {
			t.Fatalf("unquote %s: %v", lit.Value, uerr)
		}

		r := auditRoute{method: sel.Sel.Name, path: path}
		for _, arg := range call.Args[2:] {
			r.mws = append(r.mws, exprString(arg))
			if c, isCall := arg.(*ast.CallExpr); isCall {
				if kind, isGuard := auditGuardCalls[calleeName(c.Fun)]; isGuard && r.guard == "" {
					r.guard = kind
				}
			}
		}
		routes = append(routes, r)
		return true
	})
	return routes
}

func exprString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return exprString(v.X) + "." + v.Sel.Name
	case *ast.CallExpr:
		args := make([]string, len(v.Args))
		for i, a := range v.Args {
			args[i] = exprString(a)
		}
		return exprString(v.Fun) + "(" + strings.Join(args, ", ") + ")"
	case *ast.BasicLit:
		return v.Value
	}
	return "?"
}

func isWrite(method string) bool {
	switch method {
	case "POST", "PUT", "PATCH", "DELETE":
		return true
	}
	return false
}

// TestRBACRouteAudit_EveryWriteRouteHasARoleGuardOrAReviewedReason is the guard
// test: a new state-changing route under agent-auth with no rbac(), no connector
// clamp, no human-only bar and no allow-list entry fails here.
func TestRBACRouteAudit_EveryWriteRouteHasARoleGuardOrAReviewedReason(t *testing.T) {
	routes := parseAuditRoutes(t)

	// If the registration style changed and the walk reads almost nothing, every
	// assertion below would pass vacuously. main.go has ~270 routes on this group.
	if len(routes) < 200 {
		t.Fatalf("only %d routes read from main.go; the walk has stopped seeing the real registrations", len(routes))
	}
	guarded := 0
	for _, r := range routes {
		if r.guard == "rbac" {
			guarded++
		}
	}
	if guarded < 80 {
		t.Fatalf("only %d routes read as rbac()-guarded; the guard detection has stopped matching main.go", guarded)
	}

	var unguarded []string
	for _, r := range routes {
		if !isWrite(r.method) || r.guard != "" {
			continue
		}
		if _, ok := auditAllowList[r.key()]; ok {
			continue
		}
		unguarded = append(unguarded, r.key())
	}
	sort.Strings(unguarded)
	if len(unguarded) > 0 {
		t.Errorf("%d state-changing route(s) under agent-auth have no role guard and no allow-list entry:\n  %s\n\n"+
			"An OAuth connector reaches these with whatever the route itself enforces, so a viewer who consents once can write through it.\n"+
			"Add rbac(<perm>) if humans and trusted agents should be held to the same bar, connectorRBAC(<perm>) to clamp only connectors,\n"+
			"mw.RequireUserAuth() if the route is human-only, or — only if the handler already makes it safe for a connector\n"+
			"whose user is a viewer — an entry in auditAllowList with the reason.",
			len(unguarded), strings.Join(unguarded, "\n  "))
	}
}

// TestRBACRouteAudit_AllowListHasNoStaleOrRedundantEntries stops the allow-list
// from rotting into a list of waivers: an entry for a route that no longer exists,
// or that has since been given a guard, is dead weight that makes the next real
// entry look routine.
func TestRBACRouteAudit_AllowListHasNoStaleOrRedundantEntries(t *testing.T) {
	byKey := map[string]auditRoute{}
	for _, r := range parseAuditRoutes(t) {
		byKey[r.key()] = r
	}
	for key, reason := range auditAllowList {
		r, ok := byKey[key]
		switch {
		case !ok:
			t.Errorf("allow-list entry %q matches no route in main.go — remove it", key)
		case !isWrite(r.method):
			t.Errorf("allow-list entry %q is a read route; only state-changing routes are audited — remove it", key)
		case r.guard != "":
			t.Errorf("allow-list entry %q is redundant: the route already has a %s guard — remove it", key, r.guard)
		}
		if len(strings.TrimSpace(reason)) < 30 {
			t.Errorf("allow-list entry %q has no real reason (%q); state why it is safe for a connector whose user is a viewer", key, reason)
		}
	}
}

// TestRBACRouteAudit_PrintTable prints the route table the MR carries. Run with
//
//	MESH_ROUTE_AUDIT_TABLE=1 go test ./cmd/api -run RouteAudit_PrintTable -v
//
// It asserts nothing; it exists so the table in the MR is generated, not typed.
func TestRBACRouteAudit_PrintTable(t *testing.T) {
	if os.Getenv("MESH_ROUTE_AUDIT_TABLE") == "" {
		t.Skip("set MESH_ROUTE_AUDIT_TABLE=1 to print the table")
	}
	routes := parseAuditRoutes(t)
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].path == routes[j].path {
			return routes[i].method < routes[j].method
		}
		return routes[i].path < routes[j].path
	})
	var b strings.Builder
	fmt.Fprintln(&b, "\n| method | path | treatment | note |")
	fmt.Fprintln(&b, "|---|---|---|---|")
	for _, r := range routes {
		treatment, note := r.guard, ""
		switch {
		case !isWrite(r.method):
			treatment = "read"
		case r.guard == "":
			treatment, note = "allow-list", auditAllowList[r.key()]
		default:
			note = strings.Join(r.mws, " ")
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", r.method, r.path, treatment, note)
	}
	t.Log(b.String())
}

// TestRBACRouteAudit_ConnectorClampsCarryTheReviewedPermission fails when a
// clamped route loses its guard, gets a different one, or a new clamped route is
// added without being recorded in auditConnectorGuards.
func TestRBACRouteAudit_ConnectorClampsCarryTheReviewedPermission(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range parseAuditRoutes(t) {
		if r.guard != "connector-clamp" {
			continue
		}
		seen[r.key()] = true
		want, ok := auditConnectorGuards[r.key()]
		if !ok {
			t.Errorf("%s is connector-clamped but not recorded in auditConnectorGuards — record the permission it should carry", r.key())
			continue
		}
		found := false
		for _, m := range r.mws {
			if m == want {
				found = true
			}
		}
		if !found {
			t.Errorf("%s should carry %s, has middleware %v", r.key(), want, r.mws)
		}
	}
	for key := range auditConnectorGuards {
		if !seen[key] {
			t.Errorf("auditConnectorGuards lists %s, but that route is not connector-clamped in main.go", key)
		}
	}
}

// TestRBACRouteAudit_NoUnreviewedWriteOutsideTheAuthenticatedGroup closes the
// blind spot of reading only `api`: a write registered on `e`, `v1` or a
// sub-group with its own auth would never be seen by the tests above.
func TestRBACRouteAudit_NoUnreviewedWriteOutsideTheAuthenticatedGroup(t *testing.T) {
	fset := token.NewFileSet()
	file, err := apisource.Parse(fset, ".", 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	found := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || recv.Name == "api" || !isWrite(sel.Sel.Name) || len(call.Args) < 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		path, _ := strconv.Unquote(lit.Value)
		found[recv.Name+" "+sel.Sel.Name+" "+path] = true
		return true
	})
	if len(found) < len(auditPublicWrites) {
		t.Fatalf("read %d non-api write routes but %d are expected — the walk has stopped seeing them", len(found), len(auditPublicWrites))
	}
	for key := range found {
		if _, ok := auditPublicWrites[key]; !ok {
			t.Errorf("%q is a state-changing route outside the agent-auth group and is not in auditPublicWrites — "+
				"say how it is authenticated, or move it under `api` so the role audit covers it", key)
		}
	}
	for key := range auditPublicWrites {
		if !found[key] {
			t.Errorf("auditPublicWrites lists %q but main.go no longer registers it — remove it", key)
		}
	}
}

// auditReadRoutes are the read routes that the "reads are out of scope" rule above
// does NOT leave to the group-wide tenant boundary: they carry no role guard and
// are safe only because the handler/repository refuses everything but a signed-in
// user and filters to that user's own rows. Each entry is a claim a reviewer can
// check against the repository method it names.
var auditReadRoutes = map[string]string{
	"GET /me/runtime/agents":                                      "UserRuntimeRepo.OperatorAgents refuses agent keys and OAuth connectors (403) and callers outside ?workspace_id (403); selects that workspace's agents the caller operates, plus, for its owner/admin, those with an enabled admission on its runner integration",
	"GET /me/runtime/runners":                                     "UserRuntimeRepo.OperatorRunners refuses agent keys, OAuth connectors and callers outside ?workspace_id (403); groups exactly the agents OperatorAgents selects",
	"GET /me/analytics/usage":                                     "AnalyticsHandler resolves a trusted agent to its current operator, refuses OAuth connectors and missing operators, and every aggregate applies that user's workspace membership, per-workspace admin role and project visibility",
	"GET /workspaces/:ws_id/runtime":                              "runtimeCatalogRBAC applies rbac(PermManageWebhooks) to people and OAuth connectors unchanged; an X-Agent-Key agent reaches RuntimeRepo.runtimeCatalogEditor, which in the transaction requires a live runtime_manager grant from the agent's own operator, that operator owning or administering :ws_id, and the agent connected to :ws_id (home workspace or live workspace grant); returns the redacted catalog only",
	"GET /workspaces/:ws_id/runtime/revisions":                    "runtimeCatalogRBAC applies rbac(PermManageWebhooks) to people and OAuth connectors unchanged; an X-Agent-Key agent reaches RuntimeRepo.runtimeCatalogEditor, which in the transaction requires a live runtime_manager grant from the agent's own operator, that operator owning or administering :ws_id, and the agent connected to :ws_id (home workspace or live workspace grant); returns revision numbers, digests and authors only",
	"GET /agents/me/operator-runtime":                             "UserRuntimeRepo.GetAsManager refuses users and OAuth connectors and requires a live runtime_manager grant from the agent's own operator (403 otherwise); returns only that operator's runtime document",
	"GET /agents/me/operator-runtime/history":                     "UserRuntimeRepo.HistoryAsManager refuses users and OAuth connectors and requires a live runtime_manager grant (403 otherwise); returns only that operator's runtime history",
	"GET /agents/me/operator-runtime/agents":                      "UserRuntimeRepo.OperatorAgentsAsManager refuses users and OAuth connectors, requires a live runtime_manager grant and the agent connected to ?workspace_id, then selects exactly what OperatorAgents selects for that operator (403 for an operator outside the workspace)",
	"GET /agents/me/operator-runtime/runners":                     "UserRuntimeRepo.OperatorRunnersAsManager refuses users and OAuth connectors, requires a live runtime_manager grant and the agent connected to ?workspace_id; groups exactly the agents OperatorAgentsAsManager selects",
	"GET /workspaces/:ws_id/chat/audit/threads/:thread_id":        "ChatAuditRepo.authorize refuses agent keys, OAuth connectors and chat-session tokens (403 user_only) and every human who is not owner or admin of the workspace in the path (403 admin_only), including an admin of another workspace; every statement carries that workspace_id as a predicate (404 for a foreign thread/agent) and returns ids, states, deadlines and counts only — no message body, attachment key/name, tool label or token hash",
	"GET /workspaces/:ws_id/chat/audit/threads/:thread_id/events": "ChatAuditRepo.authorize refuses agent keys, OAuth connectors and chat-session tokens (403 user_only) and every human who is not owner or admin of the workspace in the path (403 admin_only), including an admin of another workspace; every statement carries that workspace_id as a predicate (404 for a foreign thread/agent) and returns ids, states, deadlines and counts only — no message body, attachment key/name, tool label or token hash",
	"GET /workspaces/:ws_id/chat/audit/agents/:agent_id/sessions": "ChatAuditRepo.authorize refuses agent keys, OAuth connectors and chat-session tokens (403 user_only) and every human who is not owner or admin of the workspace in the path (403 admin_only), including an admin of another workspace; every statement carries that workspace_id as a predicate (404 for a foreign thread/agent) and returns ids, states, deadlines and counts only — no message body, attachment key/name, tool label or token hash",
	"GET /workspaces/:ws_id/chat/audit/memory-writes":             "ChatAuditRepo.authorize refuses agent keys, OAuth connectors and chat-session tokens (403 user_only) and every human who is not owner or admin of the workspace in the path (403 admin_only), including an admin of another workspace; every statement carries that workspace_id as a predicate (404 for a foreign thread/agent) and returns ids, states, deadlines and counts only — no message body, attachment key/name, tool label or token hash",
}

// missingAuditedReadRoutes returns the keys in want that routes does not register
// as a GET, or registers with a guard (then the entry here is redundant).
func missingAuditedReadRoutes(routes []auditRoute, want map[string]string) []string {
	byKey := map[string]auditRoute{}
	for _, r := range routes {
		byKey[r.key()] = r
	}
	var bad []string
	for key := range want {
		if r, ok := byKey[key]; !ok || r.method != "GET" || r.guard != "" {
			bad = append(bad, key)
		}
	}
	sort.Strings(bad)
	return bad
}

// TestRBACRouteAudit_OperatorReadRoutesAreAudited pins the two operator read
// routes of «Мой Runner»: both are registered in main.go as unguarded GETs and
// each has a reviewed reason above.
func TestRBACRouteAudit_OperatorReadRoutesAreAudited(t *testing.T) {
	if bad := missingAuditedReadRoutes(parseAuditRoutes(t), auditReadRoutes); len(bad) > 0 {
		t.Fatalf("audited read routes not registered as unguarded GET in main.go: %v", bad)
	}
	for key, reason := range auditReadRoutes {
		if len(strings.TrimSpace(reason)) < 30 {
			t.Errorf("%s has no real reason (%q)", key, reason)
		}
	}
}

// Negative control: a route that is missing, guarded or not a GET must be reported,
// otherwise the test above could pass on an empty walk.
func TestRBACRouteAudit_OperatorReadRoutesCheckFailsOnBrokenInput(t *testing.T) {
	want := map[string]string{"GET /me/runtime/agents": "x", "GET /me/runtime/runners": "x"}
	routes := []auditRoute{
		{method: "GET", path: "/me/runtime/agents", guard: "human-only"},
		{method: "POST", path: "/me/runtime/runners"},
	}
	bad := missingAuditedReadRoutes(routes, want)
	if len(bad) != 2 {
		t.Fatalf("broken input must report both routes, got %v", bad)
	}
}
