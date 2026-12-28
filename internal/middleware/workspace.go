package middleware

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// ContextKeyWorkspaceRole stores the workspace-level role of the current actor.
const ContextKeyWorkspaceRole = "workspace_role"

const liveWorkspaceRoleSQL = `SELECT m.role FROM workspaces w
 CROSS JOIN LATERAL mesh_workspace_member_role(w.id, $2) AS m(role)
 WHERE w.id = $1 AND w.deleted_at IS NULL AND m.role IS NOT NULL`

// ContextKeyWorkspaceOwnerWithoutMembership is set (true) by RequireWorkspaceMember
// when it admits a user through the owner fallback: the user owns the workspace
// (workspaces.owner_id) but has no workspace_members row, so ContextKeyWorkspaceRole
// stays empty. Readers that grant the owner's reach (the dashboard task query)
// check it next to the role; RBAC does not, so permissions keep their behaviour.
const ContextKeyWorkspaceOwnerWithoutMembership = "workspace_owner_without_membership"

// ContextKeyWorkspaceSource records how WorkspaceRLS arrived at the workspace it
// put in ContextKeyWorkspaceID. The distinction is what makes the group-level
// guard safe: a workspace named by the request (a path parameter) is a claim by
// the caller and has to be checked, while a workspace taken from the caller's own
// credentials is already theirs and checking it would only be tautological.
const ContextKeyWorkspaceSource = "workspace_id_source"

// Values stored under ContextKeyWorkspaceSource.
const (
	// WorkspaceSourceParam — resolved from a route parameter (see WorkspaceScopedParams).
	WorkspaceSourceParam = "param"
	// WorkspaceSourceAuth — taken from the caller's credentials (agent key auth).
	WorkspaceSourceAuth = "auth"
)

// ContextKeyWorkspaceParamMismatch is set by WorkspaceRLS when the request named
// more than one tenant, or named an object no tenant owns. See the "every
// parameter, not any parameter" note on workspaceParamResolvers.
const ContextKeyWorkspaceParamMismatch = "workspace_id_param_mismatch"

// ContextKeyWorkspaceNotFoundResource is set by WorkspaceRLS when the request's
// only workspace-scoping parameter names an object that does not exist —
// distinct from ContextKeyWorkspaceParamMismatch, which means the path is
// unresolvable for a reason a caller should not be told apart from "denied".
// See the notFoundResource field on workspaceParamResolver for which
// parameters this applies to and why.
const ContextKeyWorkspaceNotFoundResource = "workspace_id_not_found_resource"

// WorkspaceScopedParams is the set of route parameters that name tenant-owned
// data. It is the contract between the resolvers below and
// RequireWorkspaceMemberScoped: a route carrying any of them names another
// tenant's data, so the guard must run on it.
//
// It is derived, never written out by hand, so a lookup added to either table
// cannot be left unguarded. TestWorkspaceScopedParams_CoversEveryResolver holds
// the derivation in place and fails if WorkspaceRLS grows an ad-hoc c.Param read
// outside the tables — that read would widen the reach of the API without
// widening the guard, which is the exact shape of the bug this file exists to fix.
var WorkspaceScopedParams = scopedParamNames()

func scopedParamNames() []string {
	params := make([]string, 0, len(workspaceParamResolvers)+len(workspaceScopedPairParams))
	for _, r := range workspaceParamResolvers {
		params = append(params, r.param)
	}
	for _, p := range workspaceScopedPairParams {
		params = append(params, p.param)
	}
	return params
}

// workspaceParamResolver maps a route parameter to the workspace whose data the
// object it names belongs to. resolve reports false when the parameter names
// nothing this database owns — which is a refusal, not a fall-through.
type workspaceParamResolver struct {
	param   string
	resolve func(ctx context.Context, db *sqlx.DB, projectRepo repository.ProjectRepository, raw string) (uuid.UUID, bool)

	// notFoundResource, when non-empty, marks a resolve failure on this
	// parameter as meaning "the object itself does not exist" rather than
	// "wrong tenant" — see the 404-vs-403 note above RequireWorkspaceMemberScoped.
	// Value is the resource name passed to apierror.NotFound. Only set for
	// resolvers backed by a real existence query (task_id, artifact_id) where
	// revealing non-existence costs nothing an attacker doesn't already have:
	// they supplied the id. ws_id is deliberately excluded — its resolver has
	// no existence check at all (see its own comment), so a resolve failure
	// there is a malformed request, not a lookup miss.
	notFoundResource string
}

// workspaceParamResolvers is the whole of what a request path can say about which
// tenant it is addressing. WorkspaceRLS runs EVERY entry whose parameter the route
// carries and requires them all to name the same workspace.
//
// "Every, not any" is the fix for the composite routes. The previous version
// stopped at the first parameter that resolved, which on a two-id route was always
// the parent: /projects/:proj_id/statuses/:status_id resolved :proj_id, the guard
// checked the caller against their OWN project, and :status_id — the id that says
// which row actually gets written — was never looked at. So a member of any
// workspace could pass their own :proj_id together with a stranger's :status_id and
// rename another tenant's workflow status, and get 200 for it. The same shape let
// them delete another tenant's auto-transition rule, delete a dependency edge out
// of another tenant's task graph, and revoke or re-send another tenant's pending
// invite (the last one also mails a stranger's invitee on demand).
//
// The parent id resolving correctly is what made this invisible: every one of
// those routes satisfied "at least one parameter resolves", so both the guard and
// TestEveryIdentifiedRouteIsWorkspaceScoped were happy while the write went
// through. Requiring unanimity is what makes a composite route safe by
// construction rather than by somebody remembering to check the second id in the
// handler — which is exactly what auto_transition_handler.Update remembered and
// auto_transition_handler.Delete, four lines away, did not.
//
// Order matters only for which workspace becomes the RLS session value: the first
// entry that resolves wins, and the rest must agree with it.
var workspaceParamResolvers = []workspaceParamResolver{
	// The workspace names itself. There is no existence check here on purpose:
	// RequireWorkspaceMember does it by failing to find the caller in it.
	{param: "ws_id", resolve: func(_ context.Context, _ *sqlx.DB, _ repository.ProjectRepository, raw string) (uuid.UUID, bool) {
		id, err := uuid.Parse(raw)
		return id, err == nil
	}},
	{param: "proj_id", resolve: resolveProjectWorkspace},
	// project_id is the same thing under the spelling some older routes use.
	{param: "project_id", resolve: resolveProjectWorkspace},
	// A full uuid or a 6-12 hex character prefix of one: every /tasks/:task_id
	// route accepts both, so the prefix form has to resolve here too, or the guard
	// would refuse a member their own task whenever they addressed it the short way.
	{param: "task_id", resolve: func(ctx context.Context, db *sqlx.DB, _ repository.ProjectRepository, raw string) (uuid.UUID, bool) {
		if taskID, err := uuid.Parse(raw); err == nil {
			return queryWorkspace(ctx, db,
				`SELECT p.workspace_id
				   FROM tasks t
				   JOIN projects p ON t.project_id = p.id
				  WHERE t.id = $1 AND t.deleted_at IS NULL`, taskID)
		}
		return resolveWorkspaceByTaskPrefix(ctx, db, raw)
	}, notFoundResource: "Task"},
	{param: "artifact_id", resolve: uuidResolver(`SELECT p.workspace_id
	                                FROM artifacts a
	                                JOIN tasks t ON a.task_id = t.id AND t.deleted_at IS NULL
	                                JOIN projects p ON t.project_id = p.id
	                               WHERE a.id = $1`), notFoundResource: "Artifact"},
	{param: "agent_id", resolve: uuidResolver(`SELECT workspace_id FROM agents WHERE id = $1 AND deleted_at IS NULL`)},
	// grant_id (task U3, DELETE /workspaces/:ws_id/agent-grants/:grant_id) — a
	// connection row belongs to exactly one workspace (agent_workspace_grants.workspace_id),
	// same shape as task_id/artifact_id above: a real existence query, so a
	// resolve failure means the grant itself doesn't exist, not "wrong tenant".
	{param: "grant_id", resolve: uuidResolver(`SELECT workspace_id FROM agent_workspace_grants WHERE id = $1`), notFoundResource: "AgentWorkspaceGrant"},
	{param: "field_id", resolve: uuidResolver(`SELECT p.workspace_id
	                             FROM custom_field_definitions cf
	                             JOIN projects p ON cf.project_id = p.id
	                            WHERE cf.id = $1`)},
	{param: "init_id", resolve: uuidResolver(`SELECT workspace_id FROM initiatives WHERE id = $1`)},

	// The "flat" object routes. The API is full of routes — /events/:event_id,
	// /webhooks/:webhook_id, /rules/:rule_id — that name an object directly instead
	// of hanging off /workspaces/:ws_id or /projects/:proj_id. Nothing in the
	// request path told the guard which tenant they belonged to, so
	// RequireWorkspaceMemberScoped had nothing to check and let them through: GET
	// /events/:event_id returned another tenant's task titles to any logged-in
	// stranger, PATCH /integrations/:int_id echoed back their integration
	// credentials, POST /recurring/:id/trigger created a task in their project.
	//
	// rbac() was not a second line of defence: on an agent key it short-circuits to
	// a static capability map and never looks at the target object's workspace at
	// all, and for a user JWT it can only read a workspace that a route parameter
	// had already resolved — which on these routes was none.
	{param: "event_id", resolve: uuidResolver(`SELECT workspace_id FROM event_bus_messages WHERE id = $1`)},
	// A secret names its tenant directly. /secrets/:secret_id is a flat route
	// in exactly the sense described above — nothing else in its path says
	// which workspace it addresses — and it is the one route class where an
	// unguarded flat id would be worst: rotating another tenant's secret
	// replaces a credential they still rely on. rbac(PermManageSecrets) is
	// not the guard here; on a user JWT it can only read a workspace some
	// resolver already produced, which without this entry would be none.
	//
	// No notFoundResource: the handler's own GetByID scopes by workspace and
	// answers NotFound for a foreign row anyway, so both layers give a
	// stranger the same answer for "no such secret" and "not yours".
	{param: "secret_id", resolve: uuidResolver(`SELECT workspace_id FROM secret_refs WHERE id = $1`)},
	{param: "comment_id", resolve: uuidResolver(`SELECT p.workspace_id
	                               FROM comments c
	                               JOIN tasks t ON c.task_id = t.id AND t.deleted_at IS NULL
	                               JOIN projects p ON t.project_id = p.id
	                              WHERE c.id = $1`)},
	// A human_gate_decision names its tenant through its task, same shape as
	// comment_id above. POST /human-gate-decisions/:decision_id/revoke is the
	// only route naming this object directly — without this
	// resolver a caller could revoke another tenant's decision by guessing or
	// enumerating its id, re-freezing a task they have no access to.
	{param: "decision_id", resolve: uuidResolver(`SELECT p.workspace_id
	                                FROM human_gate_decisions hgd
	                                JOIN tasks t ON hgd.task_id = t.id AND t.deleted_at IS NULL
	                                JOIN projects p ON t.project_id = p.id
	                               WHERE hgd.id = $1`), notFoundResource: "HumanGateDecision"},
	// A decision_request (typed outcomes: a question one agent asks another)
	// names its tenant through the card it was asked on.
	// POST /decision-requests/:decision_request_id/answer is the route.
	// No notFoundResource, for the :att_id reason below: the route-coverage
	// suite has no real request to hand it, so an unknown id and another
	// tenant's id must both answer 403.
	{param: "decision_request_id", resolve: uuidResolver(`SELECT p.workspace_id
	                                FROM decision_requests dr
	                                JOIN tasks t ON dr.task_id = t.id AND t.deleted_at IS NULL
	                                JOIN projects p ON t.project_id = p.id
	                               WHERE dr.id = $1`)},
	// Observer receipts retain their original workspace even after task movement.
	{param: "observer_grant_id", resolve: uuidResolver(`SELECT workspace_id FROM result_observer_grants WHERE id=$1`)},
	// A task wait (typed outcomes) names its tenant through its card.
	// POST /tasks/:task_id/waits/:wait_id/resolve is the route; the handler
	// also refuses a wait of another card. No notFoundResource, for the
	// :att_id reason below.
	{param: "wait_id", resolve: uuidResolver(`SELECT p.workspace_id
	                        FROM task_waits w
	                        JOIN tasks t ON w.task_id = t.id AND t.deleted_at IS NULL
	                        JOIN projects p ON t.project_id = p.id
	                       WHERE w.id = $1`)},
	{param: "view_id", resolve: uuidResolver(`SELECT p.workspace_id
	                            FROM saved_views v
	                            JOIN projects p ON v.project_id = p.id
	                           WHERE v.id = $1`)},
	// A document names its tenant through its project. Soft-deleted documents
	// still resolve here: the guard's question is "whose is this", and a deleted
	// document is still that tenant's. The repository's deleted_at filter is what
	// turns the read into a 404 — for its owner and a stranger alike, so the two
	// answers stay indistinguishable.
	{param: "doc_id", resolve: uuidResolver(`SELECT p.workspace_id
	                           FROM documents d
	                           JOIN projects p ON d.project_id = p.id
	                          WHERE d.id = $1`)},
	// An attachment names its tenant through its document, which names it through
	// its project — one join hop further than :doc_id, and the reason a document
	// attachment is its own table rather than an artifact: artifacts hang off a
	// task, and a document has none, so there would be nothing to join through.
	//
	// Soft-deleted rows still resolve here, for the same reason they do above: the
	// guard's question is "whose is this", and a deleted attachment is still that
	// tenant's. The repository's deleted_at filters are what turn the read into a
	// 404 — for its owner and a stranger alike, so the two answers stay
	// indistinguishable.
	//
	// This entry is what makes /document-attachments/:att_id a guarded route at
	// all: nothing else in its path names a tenant, so without a resolver
	// RequireWorkspaceMemberScoped would see a route with nothing to check and wave
	// it through, exactly as it did for /events/:event_id.
	//
	// No notFoundResource, deliberately — this follows :doc_id rather than
	// :artifact_id, and the two differ for a reason. notFoundResource turns "this
	// id resolves to nothing" into a 404 instead of the 403 a wrong-tenant id
	// gets, which makes those two answers distinguishable. :artifact_id can afford
	// that because newVictimFixture hands the route-coverage suite a REAL artifact,
	// so the distinction is never exercised against a guessed id. Giving :att_id
	// the same treatment would need the same fixture — a document plus an upload —
	// and that fixture has no object-storage skip path, so it would turn
	// TestCrossTenant_NonMemberIsRefusedOnEveryScopedRoute from a
	// storage-independent gate into one that fails wherever MinIO is absent.
	// (Measured: with notFoundResource set, that test fails on both
	// /document-attachments routes with 404 where it requires 403.) Omitting it
	// makes an unknown attachment id and another tenant's attachment id both
	// answer 403 — the stronger of the two behaviours anyway.
	{param: "att_id", resolve: uuidResolver(`SELECT p.workspace_id
	                           FROM document_attachments a
	                           JOIN documents d ON a.document_id = d.id
	                           JOIN projects p ON d.project_id = p.id
	                          WHERE a.id = $1`)},
	// An inline comment on a document names its tenant exactly the way an
	// attachment does — through its document, which names it through its project.
	//
	// Spelled :dcom_id, not :comment_id, and the rename is load-bearing for the
	// same reason :atr_id is: resolvers are keyed on the parameter name alone, and
	// :comment_id above reads the `comments` table, which holds task comments and
	// knows nothing about these. One name over two tables would send every
	// document comment id to the wrong lookup and refuse every legitimate request
	// — the bug /projects/:proj_id/auto-transition-rules/:rule_id was one step
	// away from. TestScopedParamNamesAreUnambiguous is what keeps it from coming
	// back, and it is why this id must stay under exactly one collection segment
	// (/document-comments/:dcom_id) and never also be mounted at
	// /documents/:doc_id/comments/:dcom_id.
	//
	// Soft-deleted rows still resolve here, as they do for :doc_id and :att_id:
	// the guard's question is "whose is this", and a deleted comment is still that
	// tenant's. The repository's deleted_at filters are what turn the read into a
	// 404 — for its owner and a stranger alike, so the two answers stay
	// indistinguishable.
	//
	// No notFoundResource, following :att_id rather than :artifact_id. That field
	// turns "this id resolves to nothing" into a 404 instead of the 403 a
	// wrong-tenant id gets, which is only safe where the route-coverage fixture
	// supplies a REAL object so the distinction is never exercised against a
	// guessed id. There is no document-comment fixture in newVictimFixture, so
	// setting it would make TestCrossTenant_NonMemberIsRefusedOnEveryScopedRoute
	// see 404 where it requires 403. Omitting it answers 403 to an unknown id and
	// another tenant's id alike — the stronger behaviour anyway.
	{param: "dcom_id", resolve: uuidResolver(`SELECT p.workspace_id
	                            FROM document_comments dc
	                            JOIN documents d ON dc.document_id = d.id
	                            JOIN projects p ON d.project_id = p.id
	                           WHERE dc.id = $1`)},
	{param: "webhook_id", resolve: uuidResolver(`SELECT workspace_id FROM webhook_configs WHERE id = $1`)},
	{param: "int_id", resolve: uuidResolver(`SELECT workspace_id FROM integration_configs WHERE id = $1`)},
	// An extension event subscription belongs to the workspace of the connection
	// (integration_configs row) it hangs off.
	{param: "sub_id", resolve: uuidResolver(`SELECT ic.workspace_id
	                            FROM extension_event_subscriptions es
	                            JOIN integration_configs ic ON es.connection_id = ic.id
	                           WHERE es.id = $1`)},
	{param: "tmpl_id", resolve: uuidResolver(`SELECT p.workspace_id
	                            FROM task_templates tt
	                            JOIN projects p ON tt.project_id = p.id
	                           WHERE tt.id = $1`)},
	{param: "rule_id", resolve: uuidResolver(`SELECT workspace_id FROM rules WHERE id = $1`)},
	{param: "link_id", resolve: uuidResolver(`SELECT p.workspace_id
	                            FROM vcs_links v
	                            JOIN tasks t ON v.task_id = t.id AND t.deleted_at IS NULL
	                            JOIN projects p ON t.project_id = p.id
	                           WHERE v.id = $1`)},
	{param: "recurring_id", resolve: uuidResolver(`SELECT workspace_id FROM recurring_schedules WHERE id = $1`)},
	{param: "intent_id", resolve: uuidResolver(`SELECT p.workspace_id
	                            FROM task_acceptance_intents i
	                            JOIN tasks t ON i.task_id = t.id AND t.deleted_at IS NULL
	                            JOIN projects p ON t.project_id = p.id
	                           WHERE i.id = $1`)},

	// The child half of the composite routes. Before these existed the parent id
	// alone satisfied the guard and these ids addressed any tenant's row.
	{param: "status_id", resolve: uuidResolver(`SELECT p.workspace_id
	                              FROM task_statuses s
	                              JOIN projects p ON s.project_id = p.id
	                             WHERE s.id = $1`)},
	// Spelled :atr_id, not :rule_id, and the rename is load-bearing: the route is
	// /projects/:proj_id/auto-transition-rules/:rule_id but the row lives in
	// auto_transition_rules, while :rule_id above reads the unrelated rules table.
	// Two route families sharing one parameter name would have sent this id to the
	// wrong table and refused every legitimate request.
	// TestScopedParamNamesAreUnambiguous keeps that collision from coming back.
	{param: "atr_id", resolve: uuidResolver(`SELECT p.workspace_id
	                           FROM auto_transition_rules r
	                           JOIN projects p ON r.project_id = p.id
	                          WHERE r.id = $1`)},
	{param: "dep_id", resolve: uuidResolver(`SELECT p.workspace_id
	                           FROM task_dependencies d
	                           JOIN tasks t ON d.task_id = t.id AND t.deleted_at IS NULL
	                           JOIN projects p ON t.project_id = p.id
	                          WHERE d.id = $1`)},
	// The same edge seen from its blocker: /tasks/:task_id/dependents/:dependent_edge_id
	// names the blocker in :task_id, so this id resolves through
	// depends_on_task_id. A cross-workspace card wait (task_dependencies.wait_agent_id)
	// is the one edge whose two ends live in different workspaces; read through
	// :dep_id its workspace is the waiter's and the blocker's key never agrees.
	{param: "dependent_edge_id", resolve: uuidResolver(`SELECT p.workspace_id
	                           FROM task_dependencies d
	                           JOIN tasks t ON d.depends_on_task_id = t.id AND t.deleted_at IS NULL
	                           JOIN projects p ON t.project_id = p.id
	                          WHERE d.id = $1`)},
	// A binding proposal belongs to an edge of a task; the workspace is the one of
	// that task's project, exactly as for :dep_id.
	{param: "proposal_id", resolve: uuidResolver(`SELECT p.workspace_id
	                           FROM dependency_binding_proposals bp
	                           JOIN task_dependencies d ON d.id = bp.edge_id
	                           JOIN tasks t ON d.task_id = t.id AND t.deleted_at IS NULL
	                           JOIN projects p ON t.project_id = p.id
	                          WHERE bp.id = $1`)},
	{param: "invite_id", resolve: uuidResolver(`SELECT ws FROM mesh_invite_workspace($1, NULL) AS i(ws) WHERE ws IS NOT NULL`)},
	// A project's agent members are always agents of the project's own workspace —
	// projectMemberService.AddAgentMember refuses anything else — so the agent's
	// own workspace is the right thing to compare the path's :proj_id against.
	{param: "member_agent_id", resolve: uuidResolver(`SELECT workspace_id FROM agents WHERE id = $1 AND deleted_at IS NULL`)},

	// GET /tasks/by-short-id/:short takes a 6-12 hex character prefix of a task
	// uuid, matched with LIKE across every tenant's tasks. It carried no guard at
	// all, which made it both a cross-tenant read and an enumeration oracle — a
	// 6-character prefix is 16.7M values and the handler distinguishes "no such
	// task" from "several tasks match".
	{param: "short", resolve: func(ctx context.Context, db *sqlx.DB, _ repository.ProjectRepository, raw string) (uuid.UUID, bool) {
		return resolveWorkspaceByTaskPrefix(ctx, db, raw)
	}},
}

// workspaceScopedPairParams covers the ids that name something a workspace does
// not own outright, so no query can map them to one workspace. A user belongs to
// as many workspaces as they were invited to; asking "which workspace is this user
// in" has no answer. What can be checked is containment: does this id belong to
// the tenant the rest of the path resolved to.
//
// Each query takes the resolved workspace as $1 and the parameter's uuid as $2 and
// returns at least one row when the id is part of that tenant.
//
// The handlers behind /workspaces/:ws_id/members/:user_id and
// /projects/:proj_id/members/:user_id happen to be safe already — both address the
// membership row by its compound key and answer 404 when there is none, so a
// foreign :user_id changes nothing. This runs anyway, because "safe because the
// handler remembered" is the property that failed on the four routes above.
var workspaceScopedPairParams = []struct{ param, query string }{
	{"user_id", `SELECT 1 WHERE mesh_workspace_member_role($1, $2) IS NOT NULL
	              UNION ALL
	             SELECT 1 FROM workspaces WHERE id = $1 AND owner_id = $2
	              UNION ALL
	             SELECT 1
	               FROM project_members pm
	               JOIN projects p ON pm.project_id = p.id
	              WHERE p.workspace_id = $1 AND pm.user_id = $2
	              LIMIT 1`},
	// DELETE /agents/:agent_id/keys/:key_id — an additional agent key belongs to
	// the tenant of its agent. "primary" (the original key) is not a uuid and is
	// skipped here; the service resolves it from :agent_id alone.
	{"key_id", `SELECT 1 FROM agent_api_keys WHERE workspace_id = $1 AND id = $2 LIMIT 1`},
	// /workspaces/:ws_id/dashboards/:dashboard_id/... — a dashboard belongs to
	// one workspace. "default" (the caller's default dashboard, possibly still
	// virtual) is not a uuid and is skipped; the handler resolves it per caller.
	{"dashboard_id", `SELECT 1 FROM ext_dashboards_dashboards WHERE workspace_id = $1 AND id = $2 LIMIT 1`},
}

// uuidResolver turns a "give me this object's workspace_id" query into a resolver.
// The query takes the parameter's uuid as $1 and returns exactly one workspace_id,
// or no rows if the object does not exist.
func uuidResolver(query string) func(context.Context, *sqlx.DB, repository.ProjectRepository, string) (uuid.UUID, bool) {
	return func(ctx context.Context, db *sqlx.DB, _ repository.ProjectRepository, raw string) (uuid.UUID, bool) {
		id, err := uuid.Parse(raw)
		if err != nil {
			return uuid.Nil, false
		}
		return queryWorkspace(ctx, db, query, id)
	}
}

func queryWorkspace(ctx context.Context, db *sqlx.DB, query string, arg uuid.UUID) (uuid.UUID, bool) {
	if db == nil {
		return uuid.Nil, false
	}
	var wsID uuid.UUID
	if err := db.QueryRowContext(ctx, query, arg).Scan(&wsID); err != nil {
		return uuid.Nil, false
	}
	return wsID, true
}

func resolveProjectWorkspace(ctx context.Context, _ *sqlx.DB, projectRepo repository.ProjectRepository, raw string) (uuid.UUID, bool) {
	projID, err := uuid.Parse(raw)
	if err != nil || projectRepo == nil {
		return uuid.Nil, false
	}
	proj, err := projectRepo.GetByID(ctx, projID)
	if err != nil {
		return uuid.Nil, false
	}
	if proj != nil {
		return proj.WorkspaceID, true
	}

	// A user request to a project-ID route starts without a workspace. When
	// FORCE RLS hides the project, resolve only within that user's workspaces.
	if _, scoped := repository.WorkspaceIDFromContext(ctx); scoped {
		return uuid.Nil, false
	}
	actorID, actorType := actorctx.FromContext(ctx)
	resolver, ok := projectRepo.(interface {
		ResolveProjectWorkspaceForUser(context.Context, uuid.UUID, uuid.UUID) (uuid.UUID, error)
	})
	if !ok || actorID == uuid.Nil || actorType != domain.ActorTypeUser {
		return uuid.Nil, false
	}
	workspaceID, err := resolver.ResolveProjectWorkspaceForUser(ctx, projID, actorID)
	return workspaceID, err == nil && workspaceID != uuid.Nil
}

// workspaceScopeHandlerCheckedRoutes lists routes that name a tenant-owned object
// by its own id but are checked inside the handler instead of by this guard.
//
// TestEveryIdentifiedRouteIsWorkspaceScoped refuses any other route whose path
// carries a parameter the guard cannot resolve a workspace from, so an entry here
// is a deliberate, reviewed exception — not a place to park a new route.
//
// /memories/:id predates this guard and already does the right thing:
// MemoryHandler.workspaceAllowed checks the caller against the memory's own
// workspace and answers 404 rather than 403 so the id is not confirmed to exist.
// Its parameter is spelled :id, which several unrelated routes would also match if
// it were resolved centrally.
//
// /notifications/preferences/:pref_id cancels a subscription, and the row it names
// belongs to a person rather than to a workspace: the DELETE carries the caller's
// own user_id in its WHERE clause, so somebody else's preference id removes
// nothing and answers 404. That is a stricter test than workspace membership, and
// it has to be — the whole point of the route is that a subscriber who was never
// in the workspace can still get themselves out of it, which a membership guard
// would forbid.
//
// /memories/:id/revisions returns the prior CONTENT of a memory, so it is if
// anything more sensitive than /memories/:id and is checked the same way and in
// the same place: MemoryHandler.Revisions resolves the memory first and answers
// 404 unless the caller belongs to its workspace, before the history is read at
// all. It is listed here for the same reason as its sibling — the parameter is
// spelled :id, which unrelated routes would also match if it were resolved
// centrally — and the handler-side check is covered by a test that goes red
// when the check is removed.
//
// /oauth/grants/:oauth_grant_id (task MCP-OAuth 1/5) is the same shape as
// /notifications/preferences/:pref_id above: an oauth_grants row belongs to
// a USER (it can span any workspace they've consented a client into), not to
// a single workspace this guard could resolve from the path. oauthService.
// RevokeMyGrant fetches the grant and 404s unless g.UserID == the caller,
// before anything is revoked — a stricter check than workspace membership,
// same reasoning as the preferences route.
// /workspaces/:ws_id/runtime/... (agent runtime integration) names a binding or
// controller by a catalog ref, not by a database id: :binding_id and
// :controller_ref are strings inside the resource-owner workspace's versioned
// catalog, so there is no row to resolve a workspace from. RuntimeRepo checks
// them itself: Binding/Admit/SetBindingPolicy/Preview and the reservation routes resolve the ref
// in the owner catalog (a :reservation_id is looked up only inside that
// connection, binding and receiving workspace) and
// require the exact agent+workspace grant for the presented caller
// (runtimeBoundCaller), Report and Desired require the owner-workspace key of that
// controller. A ref from another catalog or another grant answers not found.
// /me/ui-state/:scope names a row by a scope string ("docs.tree:<project_id>"),
// not by a database id, and the row belongs to a person: it is keyed on the
// session's own user_id, so there is no other user's row to pair with. The
// tenant-owned part (the project inside the scope) is checked by
// UserUIStateHandler against project_members / workspace owner-admin before
// anything is read or written, and the handler refuses every non-user principal.
// /extensions/:ext_id/instance-settings is INSTANCE-level, not tenant-owned:
// :ext_id is an extension's manifest id (a string such as "gitlab"), and the
// row it names belongs to the whole deployment, so there is no workspace to
// resolve it from. ExtensionInstanceSettingsHandler refuses agents and
// connectors and answers 403 unless the caller is an owner/admin of the
// instance's owner workspace (InstanceAdminChecker), before anything is read
// or written.
// /workspaces/:ws_id/extensions/:ext_id... name an extension by its registry id (a
// string from the extension's manifest, not a row). The workspace comes from
// :ws_id, which this guard checks; every query the handler runs is keyed by
// that workspace, so there is no child row of another tenant to pair with.
//
// /projects/:proj_id/extensions/:ext_id... (and /actions/:action) name an extension by
// its registry id and one of its actions by a name from the handler's own table, neither
// a row. The tenant is :proj_id, checked by projAccess; every query is keyed by that
// project, so there is no child row of another tenant to pair with.
//
// /extensions/:ext_id/update and /extensions/:ext_id/rollback name an extension by
// its manifest id in the instance-level catalog (installed_extensions), which no
// workspace owns, so there is no tenant to resolve. Both are 501 stubs for now;
// the instance-admin check arrives with the real handlers (W2.9, W4.1).
// PUT /extensions/:ext_id/allowed is the same instance-level shape: :ext_id is a
// manifest id, the allow-list row belongs to the whole deployment, and
// ExtensionInstanceAdminHandler answers 403 unless the caller is an instance
// admin before it writes anything.
var workspaceScopeHandlerCheckedRoutes = map[string]bool{
	// These immutable exports and disclosure grants use dedicated storage, not
	// ordinary artifacts. SharedResultRepo checks the native key's workspace,
	// exact receiver or provisioned disclosure authority and every binding under
	// transaction locks. Source project membership is intentionally not granted.
	"/api/v1/result-exports/:export_id/preview":                             true,
	"/api/v1/result-exports/:export_id/preview-content/:export_artifact_id": true,
	"/api/v1/result-exports/:export_id/disclosures":                         true,
	"/api/v1/result-disclosures/:disclosure_id/activate":                    true,
	"/api/v1/result-disclosures/:disclosure_id/revoke":                      true,
	"/api/v1/result-disclosures/:disclosure_id":                             true,
	"/api/v1/result-disclosures/:disclosure_id/content/:export_artifact_id": true,
	"/api/v1/uploads/:upload_id/confirm":                                    true, // UploadSessionRepo.GetOwned matches the upload id, the declaring actor id and its type in one SELECT, then the handler requires the agent key's workspace (or the user's current role) in the upload's workspace; anyone else gets the same 404 upload_not_found
	"/api/v1/native-review/receipts/:receipt_id":                            true, // NativeReviewRepo.ReadReceipt answers only the issuer, publisher, consumer, authority issuer or enrolling operator named by the enrollment, and anyone else gets the same receipt_not_found; an enrollment belongs to one workspace
	"/api/v1/native-review/authorities/:authority_id/revoke":                true, // NativeReviewRepo.RevokeAuthority requires the caller to be the enrollment's authority issuer after taking the enrollment and guard locks; an enrollment belongs to one workspace
	"/api/v1/native-review/authorities/:authority_id/reservation":           true, // NativeReviewRepo.GetReservation answers only the enrolled consumer; an enrollment belongs to one workspace
	"/api/v1/ext/me/events/:delivery_id/redeliver":                          true, // extension-actor only: RedeliverExtensionEvent loads the delivery's subscription and answers 404 unless it belongs to the calling actor's own connection, and a connection belongs to one workspace
	// ACP's chat gate derives scope from the project and checks its agent allowlist.
	// Looking up the agent's home workspace would reject a configured guest agent.
	"/api/v1/projects/:proj_id/chat/acp/:acp_agent_id": true,
	// :thread_id belongs to one user, not to a workspace: every AgentChatRepo query carries workspace_id, project_id and user_id = caller, so another user's, a deleted and a missing thread are the same 404 thread_not_found
	"/api/v1/projects/:proj_id/chat/threads/:thread_id/messages":                                           true,
	"/api/v1/projects/:proj_id/chat/threads/:thread_id/stop":                                               true,
	"/api/v1/projects/:proj_id/chat/threads/:thread_id/runtime":                                            true,
	"/api/v1/projects/:proj_id/chat/runners/:runner_id/sessions":                                           true, // :runner_id is a runner's self-chosen id, not a row: AgentControllerRepo.RunnerChatSnapshots joins agents with workspace_id = the project's workspace, and entries list only the caller's own threads of :proj_id
	"/api/v1/runner/chat/runners/:runner_id":                                                               true, // ChatRunnerRepo.RevokeRunner matches the runner id and the calling agent in one UPDATE (404 otherwise), and an agent belongs to one workspace
	"/api/v1/host-local-qa/v1/deliveries/:delivery_id":                                                     true, // HostLocalQARepo.Get matches the delivery id, the key's workspace and the sending agent in one SELECT, and answers anyone else with 404
	"/api/v1/runner/host-local-qa/v1/deliveries/:delivery_id/ack":                                          true, // HostLocalQARepo.Ack matches the delivery to the key's workspace, agent and verified runner bearer in SQL, then every binding field of the body; every mismatch is the same 403
	"/api/v1/runner/host-local-qa/v1/deliveries/:delivery_id/check":                                        true, // HostLocalQARepo.Check matches the delivery to the key's workspace, agent and verified runner bearer in SQL, then every binding field of the body; every mismatch is the same 403
	"/api/v1/runner/host-local-qa/v1/receivers/:receiver_id":                                               true, // HostLocalQARepo.Revoke matches the receiver id, workspace, agent and verified runner in one UPDATE (404 otherwise)
	"/api/v1/existing-session/deliveries/:delivery_id":                                                     true, // ExistingSessionRepo.Get matches the delivery id, the key's workspace and the sending agent in one SELECT, and answers anyone else with 404
	"/api/v1/runner/existing-session/deliveries/:delivery_id/ack":                                          true, // ExistingSessionRepo.Ack matches the delivery to the key's workspace, agent and verified runner bearer in SQL, then host, session and revision; every mismatch is the same 403
	"/api/v1/runner/existing-session/receivers/:receiver_id":                                               true, // ExistingSessionRepo.Revoke matches the receiver id, workspace, agent and verified runner in one UPDATE (404 otherwise)
	"/api/v1/runner/chat/commands/:command_id/ack":                                                         true, // ChatRunnerRepo.AckCommand compares the command's agent_id with the calling agent (403 otherwise), and an agent belongs to one workspace
	"/api/v1/runner/chat/threads/:thread_id/history":                                                       true, // ChatRunnerRepo.History only answers the runner of the thread's own agent that holds an active turn of it
	"/api/v1/runner/chat/turns/:id/start":                                                                  true, // runner-only: ChatRunnerRepo.StartTurn pins the turn to the key's workspace and agent in SQL, and answers an unknown or foreign turn with the same 404
	"/api/v1/runner/chat/turns/:id/session-token":                                                          true, // runner-only: ChatRunnerRepo.SessionContext pins the turn to the key's workspace and agent in SQL, and answers an unknown or foreign turn with the same 404
	"/api/v1/runner/chat/turns/:id/lease":                                                                  true, // runner-only: ChatRunnerRepo.RenewLease pins the turn to the key's workspace and agent in SQL, and answers an unknown or foreign turn with the same 404
	"/api/v1/runner/chat/turns/:id/attachments/:attachment_id/download-url":                                true, // runner-only: ChatRunnerRepo.HeldTurnAttachment pins the turn to the key's workspace and agent and the holding runner id in SQL (an unknown or foreign turn is the same 404), and the attachment to that turn's own message
	"/api/v1/runner/chat/turns/:id/events":                                                                 true, // runner-only: ChatTurnEventsRepo.ApplyEvents serves only a turn of the key's own agent (ServesAgent), held by the calling runner id with the current claim_token, and answers an unknown or foreign turn with the same 404
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id":                                    true, // :ws_id is checked by WorkspaceRLS/RequireWorkspaceMemberScoped; RunnerPrivateAdmissionRepo enforces policy workspace_id and exact agent role UUID, and queries WHERE id = :admission_id AND workspace_id = :ws_id
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id/revoke":                             true, // same workspace-bound policy and SQL workspace_id check
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id/preflight":                          true, // same workspace-bound policy and SQL workspace_id check
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id/operations":                         true, // same workspace-bound policy and SQL workspace_id check
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id":           true, // same workspace-bound policy and SQL workspace_id + admission_id check
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id/reconcile": true, // same workspace-bound policy and SQL workspace_id + admission_id check
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id/operations/:operation_id/rollback":  true, // same workspace-bound policy and SQL workspace_id + admission_id check
	"/api/v1/workspaces/:ws_id/runner-private-admissions/:admission_id/receipts/:receipt_id":               true, // same workspace-bound policy and SQL workspace_id + admission_id check
	"/api/v1/workspaces/:ws_id/chat/audit/threads/:thread_id":                                              true, // ChatAuditRepo.ThreadAudit keys the thread by workspace_id = :ws_id in SQL after the owner/admin check on that same workspace, and answers a thread of another workspace with 404
	"/api/v1/workspaces/:ws_id/chat/audit/threads/:thread_id/events":                                       true, // ChatAuditRepo.ThreadEvents keys the thread by workspace_id = :ws_id in SQL after the owner/admin check on that same workspace, and answers a thread of another workspace with 404
	"/api/v1/ext/:ext_id/ui-context":                                                                       true, // :ext_id is a registry id, not tenant data; the workspace is in the body (bodyWS) and the handler checks membership, task and project against it
	"/api/v1/extensions/:ext_id/instance-settings":                                                         true,
	"/api/v1/extensions/:ext_id/catalog-card":                                                              true,
	"/api/v1/extensions/:ext_id/allowed":                                                                   true,
	"/api/v1/extensions/:ext_id":                                                                           true, // DELETE uninstalls: :ext_id is a manifest id in the instance-level installed_extensions, which no workspace owns; ExtensionInstanceAdminHandler.Uninstall answers 403 unless the caller is an instance admin before anything is read or written
	"/api/v1/extensions/:ext_id/update":                                                                    true,
	"/api/v1/extensions/:ext_id/rollback":                                                                  true,
	"/api/v1/extensions/:ext_id/move-to-catalog":                                                           true, // :ext_id is a manifest id in the instance-level installed_extensions, which no workspace owns; ExtensionRepoInstallHandler answers 403 unless the caller is an instance admin before anything is read or written
	"/api/v1/extensions/:ext_id/move-to-catalog/plan":                                                      true, // same instance-level shape and instance-admin check as move-to-catalog
	"/api/v1/extensions/:ext_id/repin":                                                                     true, // same instance-level shape and instance-admin check as move-to-catalog
	"/api/v1/extensions/:ext_id/repin/plan":                                                                true, // same instance-level shape and instance-admin check as move-to-catalog
	"/api/v1/instance/themes/:id":                                                                          true, // :id is an installed theme's manifest id in the instance-level catalog (installed_extensions), which no workspace owns; ThemeHandler.Delete answers 403 unless the caller is an instance admin before anything is touched
	"/api/v1/memories/:id":                                                                                 true,
	"/api/v1/projects/:proj_id/chat/threads/:thread_id":                                                    true, // ChatThreadDeleteRepo selects the thread by id AND project_id AND the caller's user_id; anything else is a 404 thread_not_found
	"/api/v1/me/ui-state/:scope":                                                                           true,
	"/api/v1/projects/:proj_id/extensions/:ext_id":                                                         true,
	"/api/v1/projects/:proj_id/extensions/:ext_id/actions":                                                 true,
	"/api/v1/projects/:proj_id/extensions/:ext_id/repos":                                                   true,
	"/api/v1/projects/:proj_id/extensions/:ext_id/actions/:action":                                         true,
	"/api/v1/projects/:proj_id/chat/attachments/:attachment_id/download":                                   true, // the repo resolves the attachment through its thread with project_id = :proj_id and user_id = caller; anyone else gets 404
	"/api/v1/memories/:id/related":                                                                         true,
	"/api/v1/memories/:id/revisions":                                                                       true,
	"/api/v1/memories/:id/archive":                                                                         true, // MemoryHandler.setArchived resolves the memory and answers 404 unless the caller belongs to its workspace, before anything is written
	"/api/v1/memories/:id/unarchive":                                                                       true, // same handler and check as /archive
	"/api/v1/notifications/preferences/:pref_id":                                                           true,
	"/api/v1/oauth/grants/:oauth_grant_id":                                                                 true,
	"/api/v1/me/tokens/:token_id":                                                                          true, // a personal API token belongs to a USER: UserAPITokenRepo.Revoke matches the token id AND user_id = caller in one UPDATE (404 otherwise), and the route is RequireUserAuth (interactive only)
	"/api/v1/workspaces/:ws_id/extensions/:ext_id":                                                         true,
	"/api/v1/workspaces/:ws_id/extensions/:ext_id/connect":                                                 true,
	"/api/v1/workspaces/:ws_id/extensions/:ext_id/consent":                                                 true,
	"/api/v1/workspaces/:ws_id/extensions/:ext_id/settings":                                                true,
	"/api/v1/workspaces/:ws_id/extensions/:ext_id/enable":                                                  true,
	"/api/v1/workspaces/:ws_id/extensions/:ext_id/disable":                                                 true,
	"/api/v1/workspaces/:ws_id/extensions/:ext_id/test":                                                    true,
	"/api/v1/workspaces/:ws_id/extensions/:ext_id/project-scope":                                           true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id":                                               true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/admission":                                     true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/task-admission":                                true, // runtimeTargetFromConnection checks the binding's receiving workspace and runtimeBoundCaller checks the caller and active grant
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/policy":                                        true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservation-limit":                             true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/preview":                                       true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/google-stage-receipt":                          true, // googleStageTarget resolves the binding in the owner catalog for the receiving workspace and checks the caller's exact grant
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/ops-prechange-assignments":                     true, // AssignOpsPrechange checks the source owner and resolves the reviewer binding in :ws_id via runtimeTargetFromConnection.
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations":                                  true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/check-capacity":                   true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id":                  true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/consume":          true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/renew":            true,
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/release":          true,
	"/api/v1/workspaces/:ws_id/runtime/artifacts/:provenance_artifact_id/provenance":                       true,
	"/api/v1/workspaces/:ws_id/runtime/controllers/:controller_ref/report":                                 true,
	"/api/v1/workspaces/:ws_id/runtime/controllers/:controller_ref/desired":                                true,
	"/api/v1/workspaces/:ws_id/runtime/controllers/:controller_ref/quota-observations":                     true,
	"/api/v1/workspaces/:ws_id/runtime/controllers/:controller_ref/execution-instances":                    true,
	"/api/v1/workspaces/:ws_id/runtime/controllers/:controller_ref/execution-reports":                      true,

	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/ops-prechange-ship":              true, // Exact native reviewer grant in the receiving workspace.
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/ops-prechange-completion":        true, // Exact protected writer grant in the receiving workspace.
	"/api/v1/workspaces/:ws_id/runtime/bindings/:binding_id/reservations/:reservation_id/ops-prechange-completion/verify": true, // Exact source owner or reviewer with project access.
}

// workspaceScopeExemptRoutes lists routes that carry one of WorkspaceScopedParams
// in their path but whose parameter is not an identifier in this database, so no
// workspace can be resolved from it and requiring one would simply break them.
//
// Keys are Echo route paths (c.Path()), so an entry cannot silently match more
// than the one route it names.
//
// Spark's :agent_id is a catalog id in the external Spark marketplace, not an
// agents.id here. GET returns a public catalog manifest. POST .../install does
// touch a local workspace, but it takes it from the request body, so the guard
// could not see it either way — SparkHandler.Install checks membership and the
// register-agent permission itself.
var workspaceScopeExemptRoutes = map[string]bool{
	"/api/v1/spark/agents/:agent_id":         true,
	"/api/v1/spark/agents/:agent_id/install": true,
}

// WorkspaceRLS resolves the active workspace ID and role into Echo context
// for downstream application-level workspace isolation and RBAC checks.
//
// Resolution order:
//  1. every route parameter in workspaceParamResolvers that the path carries —
//     all of them, and they must agree (see that table for why "all")
//  2. workspace_id from auth context (agent key auth sets this)
//
// In Wave 0, tenant isolation is enforced at the application layer via Echo
// context and RBAC middleware; no autocommit set_config query is issued here
// because pooled queries outside explicit transactions immediately discard
// transaction-local GUCs.
func WorkspaceRLS(db *sqlx.DB, projectRepo repository.ProjectRepository) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			var wsID uuid.UUID
			var resolved bool
			// Everything the resolver table reads is a route parameter, so
			// anything it resolves is a workspace the request named; the auth
			// fallback below overrides this.
			source := WorkspaceSourceParam

			// 1. Resolve every workspace-scoping parameter the path carries.
			//
			// The first one that resolves becomes the RLS session value; the rest
			// have to agree with it. A parameter that resolves to a different
			// workspace, or to none at all, sets the mismatch flag and
			// RequireWorkspaceMemberScoped refuses the request — a path that names
			// two tenants must not be checked against whichever of them is more
			// convenient. Not resolving is the safe outcome either way: the guard
			// refuses a scoped route that produced no workspace.
			mismatch := false
			var notFoundResource string
			paramsPresent := 0
			ctx := c.Request().Context()
			for _, r := range workspaceParamResolvers {
				raw := c.Param(r.param)
				if raw == "" {
					continue
				}
				paramsPresent++
				got, ok := r.resolve(ctx, db, projectRepo, raw)
				if !ok {
					if r.notFoundResource != "" {
						notFoundResource = r.notFoundResource
					} else {
						mismatch = true
					}
					continue
				}
				if !resolved {
					wsID, resolved = got, true
					continue
				}
				if got != wsID {
					mismatch = true
				}
			}
			// A resolve failure on the request's ONLY scoped parameter has
			// nothing else in the path to disagree with — it just means the
			// object that parameter names does not exist, which is safe to say
			// (the caller supplied the id; 404 tells them nothing new) and is
			// exactly what RequireWorkspaceMemberScoped turns into a 404 below.
			// With more than one scoped parameter present, fall back to the
			// existing mismatch handling instead: a path naming a real object
			// alongside a fake one must get the same refusal as any other
			// cross-tenant mismatch, or the fake id becomes a tell.
			if paramsPresent > 1 && notFoundResource != "" {
				mismatch = true
				notFoundResource = ""
			}
			if mismatch {
				c.Set(ContextKeyWorkspaceParamMismatch, true)
			}
			if notFoundResource != "" {
				c.Set(ContextKeyWorkspaceNotFoundResource, notFoundResource)
			}

			// 2. Try workspace_id from auth context (set by agent key auth).
			if !resolved {
				if ctxWsID, err := GetWorkspaceID(c); err == nil {
					wsID = ctxWsID
					resolved = true
					source = WorkspaceSourceAuth
				}
			}

			// Store the resolved workspace in Echo context so RBAC middleware and
			// handlers enforce application-level workspace isolation, and propagate
			// it into the request Go context for downstream WithWorkspaceTx calls.
			if resolved {
				c.Set(ContextKeyWorkspaceID, wsID)
				c.Set(ContextKeyWorkspaceSource, source)
				c.SetRequest(c.Request().WithContext(repository.WithWorkspaceID(c.Request().Context(), wsID)))

				// Resolve workspace role for the current actor so downstream middleware
				// (e.g., RequireProjectMember) can check it without a second DB query.
				if !IsAgent(c) {
					if userID, err := GetUserID(c); err == nil {
						var role string
						// Joined to workspaces so a member of a soft-deleted
						// workspace resolves no role — see
						// WorkspaceMemberRepo.GetRole for why this check lives
						// wherever a role is read, not just there.
						err := db.QueryRowContext(c.Request().Context(),
							liveWorkspaceRoleSQL,
							wsID, userID,
						).Scan(&role)
						if err == nil {
							c.Set(ContextKeyWorkspaceRole, role)
						}
					}
				}
			}

			return next(c)
		}
	}
}

// RequireWorkspaceMember returns middleware that enforces workspace membership.
//
// For users: reads workspace_role from Echo context (populated by WorkspaceRLS with no
// extra DB query) — non-empty role means the user is a member.
//
// For agents: requires the PRESENTED KEY to have authenticated into wsID —
// GetAgentAuthWorkspaceID(c) (see ContextKeyAgentAuthWorkspaceID), not merely
// "is this agent a member of wsID via SOME grant". Those are different
// questions for a multi-workspace agent: membership in wsID is necessary but
// not sufficient — the credential in THIS request also has to be the one
// scoped to it, or a guest key issued for workspace A authenticates the
// caller into A and then, on any route naming a DIFFERENT workspace B the
// same agent happens to also hold a grant in, reads B's directory too
// (measured live: a guest-workspace key returned the home
// workspace's full agent roster with key prefixes). No DB query needed: the
// equality check IS the proof — agentService.Authenticate already read
// agent_workspace_grants (or the legacy home row) to produce that value, and
// a revoked/expired grant never reaches it in the first place.
//
// That proof depends on Authenticate having actually run against live data
// for THIS request — which cachedAgentAuth's cache hit path does not do by
// itself. See cachedAuthStillValid (agent_auth_cache.go) for the freshness
// re-check that keeps this guard's zero-DB-query design honest without
// reintroducing a query here (a soft-deleted workspace's guest key
// kept passing this equality check for the rest of the cache TTL before that
// existed).
//
// Must run after DualAuth and WorkspaceRLS.
func RequireWorkspaceMember(db *sqlx.DB) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			wsID, err := GetWorkspaceID(c)
			if err != nil {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
			}

			if IsAgent(c) {
				authWsID, err := GetAgentAuthWorkspaceID(c)
				if err != nil || authWsID != wsID {
					return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
				}
				return next(c)
			}

			// Extension actors: the token is scoped to one workspace, set once by
			// ExtensionAuth. The workspace this request is ABOUT must be that one;
			// there is no membership table to consult, the token is the proof.
			if IsExtension(c) {
				extWsID, ok := c.Get(ContextKeyExtensionWorkspaceID).(uuid.UUID)
				if !ok || extWsID != wsID {
					return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
				}
				return next(c)
			}

			// Users: WorkspaceRLS sets workspace_role only when the user is a member.
			role, ok := c.Get(ContextKeyWorkspaceRole).(string)
			if ok && role != "" {
				return next(c)
			}

			// Fallback: the workspace owner whose workspace_members row is missing.
			//
			// The owner membership row is inserted best-effort after the workspace
			// itself is created (workspaceService.Create, auth.Service.Register), so a
			// partial failure leaves a workspace whose owner is not one of its members.
			// Such rows exist in the wild — without this branch, turning the guard on
			// would lock those owners out of their own workspace, turning a read-leak
			// fix into a data-loss-shaped outage. One extra query, only on the path
			// that was about to 403 anyway.
			userID, idErr := GetUserID(c)
			if idErr != nil || !UserOwnsWorkspace(c.Request().Context(), db, wsID, userID) {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
			}
			c.Set(ContextKeyWorkspaceOwnerWithoutMembership, true)
			return next(c)
		}
	}
}

// shortTaskID matches the 6-12 hex character task id prefix the API accepts in
// place of a full uuid. Validating the shape here also keeps the LIKE pattern
// below free of wildcards the caller could have supplied themselves.
var shortTaskID = regexp.MustCompile(`^[0-9a-fA-F]{6,12}$`)

// resolveWorkspaceByTaskPrefix maps a short task id to the workspace of the one
// task it names, if it names exactly one.
//
// It reports failure for an ambiguous prefix rather than picking a task: a prefix
// shared by two tenants has no single workspace to check membership of, and
// answering from either one would be the leak this exists to close.
func resolveWorkspaceByTaskPrefix(ctx context.Context, db *sqlx.DB, short string) (uuid.UUID, bool) {
	if db == nil || !shortTaskID.MatchString(short) {
		return uuid.Nil, false
	}
	rows, err := db.QueryContext(ctx,
		`SELECT p.workspace_id
		   FROM tasks t
		   JOIN projects p ON t.project_id = p.id
		  WHERE t.id::text LIKE $1 AND t.deleted_at IS NULL
		  LIMIT 2`,
		strings.ToLower(short)+"%",
	)
	if err != nil {
		return uuid.Nil, false
	}
	defer func() { _ = rows.Close() }()

	var wsID uuid.UUID
	if !rows.Next() {
		return uuid.Nil, false
	}
	if err := rows.Scan(&wsID); err != nil {
		return uuid.Nil, false
	}
	if rows.Next() {
		return uuid.Nil, false // ambiguous prefix
	}
	return wsID, rows.Err() == nil
}

// UserOwnsWorkspace reports whether userID is the recorded owner of wsID.
//
// It exists as the owner-fallback half of the membership rule (see
// RequireWorkspaceMember) in a form that callers outside the Echo middleware
// chain — the WebSocket endpoint — can use, so the rule is written once.
func UserOwnsWorkspace(ctx context.Context, db *sqlx.DB, wsID, userID uuid.UUID) bool {
	if db == nil {
		return false
	}
	var ownerID uuid.UUID
	if err := db.QueryRowContext(ctx,
		"SELECT owner_id FROM workspaces WHERE id = $1 AND deleted_at IS NULL",
		wsID,
	).Scan(&ownerID); err != nil {
		return false
	}
	return ownerID == userID
}

// UserIsWorkspaceMember reports whether userID may act inside wsID: a
// workspace_members row, or the owner fallback for the workspaces whose owner row
// was never written (see RequireWorkspaceMember for why those exist).
//
// RequireWorkspaceMember does not call this directly because WorkspaceRLS has
// already done the workspace_members lookup for it and stores the result in the
// Echo context; this is the same rule for callers that have no Echo context —
// today, the WebSocket handshake.
func UserIsWorkspaceMember(ctx context.Context, db *sqlx.DB, wsID, userID uuid.UUID) bool {
	return UserWorkspaceRole(ctx, db, wsID, userID) != ""
}

// UserWorkspaceRole returns the user's role in wsID: the workspace_members role,
// domain.RoleOwner for the owner whose membership row was never written (the
// fallback of UserIsWorkspaceMember), or "" when the user is not a member or the
// lookup failed. It is the role half of the project access rule for callers
// outside the Echo chain (the WebSocket hub), feeding UserMayAccessProject.
func UserWorkspaceRole(ctx context.Context, db *sqlx.DB, wsID, userID uuid.UUID) string {
	if db == nil {
		return ""
	}
	var role string
	if err := db.QueryRowContext(ctx,
		liveWorkspaceRoleSQL,
		wsID, userID,
	).Scan(&role); err == nil && role != "" {
		return role
	}
	if UserOwnsWorkspace(ctx, db, wsID, userID) {
		return domain.RoleOwner
	}
	return ""
}

// AgentIsInWorkspace reports whether the agent belongs to wsID — either as its
// HOME workspace (agents.workspace_id) or via an ACTIVE connection (task U3,
// agent_workspace_grants, revoked_at IS NULL).
//
// The grant branch was missing until task U3: this function backs
// RequireWorkspaceMember/RequireWorkspaceMemberScoped, which run globally on
// nearly every :ws_id route (see that function's own doc — only 2 of 46
// :ws_id routes ever had a route-local guard). Before this fix, an agent that
// authenticated into a GUEST workspace via U2's grant-based Authenticate()
// path got a context correctly carrying the guest workspace_id, and then was
// 403'd by this check on the very next route, because it only ever looked at
// the agent's HOME row — the entire U1-U3 multi-workspace feature produced
// working keys that could authenticate but not actually reach the workspace
// they were invited into. Caught live while verifying U3's own AC1
// ("сходить им — 200"): the invite call succeeded, the guest key
// authenticated, and GET /workspaces/:ws_id/members on the JUST-INVITED
// workspace still came back 403 — same class as the events-cross-tenant
// "check resolvers first" lesson, but the missing side here is home vs.
// grant, not missing vs. present.
func AgentIsInWorkspace(ctx context.Context, db *sqlx.DB, wsID, agentID uuid.UUID) bool {
	if db == nil {
		return false
	}
	const q = `
		SELECT 1 FROM agents a
		 JOIN workspaces w ON w.id = a.workspace_id
		 WHERE a.id = $1 AND a.workspace_id = $2 AND a.deleted_at IS NULL AND w.deleted_at IS NULL
		UNION ALL
		SELECT 1 FROM agent_workspace_grants g
		 JOIN workspaces w ON w.id = g.workspace_id
		 WHERE g.agent_id = $1 AND g.workspace_id = $2 AND g.revoked_at IS NULL AND w.deleted_at IS NULL
		LIMIT 1
	`
	var found int
	if err := db.QueryRowContext(ctx, q, agentID, wsID).Scan(&found); err != nil {
		return false
	}
	return true
}

// RequireWorkspaceMemberScoped enforces workspace membership on every route whose
// path names another tenant's data — that is, every route carrying one of
// WorkspaceScopedParams — and does nothing on routes that carry none.
//
// It exists because the per-route form could be — and was — forgotten. Only 2 of
// the 46 :ws_id routes actually had the guard attached, which left any logged-in
// stranger able to read another tenant's member emails, team directory, analytics
// and full YAML config export, and — via PATCH /workspaces/:ws_id, which had
// neither this guard nor an RBAC check — to rename another tenant's workspace or
// change its slug, breaking every /w/<slug>/... link that team had.
//
// The first version of this guard keyed on the literal :ws_id parameter, which
// left the same hole one indirection further out: WorkspaceRLS resolves the tenant
// from :proj_id, :task_id, :artifact_id, :agent_id, :field_id and :init_id too, and
// those routes went unchecked. A stranger could read any agent by id and — via
// POST /agents/:agent_id/activity, which had no RBAC bar either — write a forged
// entry into another tenant's agent activity log. So the guard now keys on the
// workspace WorkspaceRLS actually resolved, not on the spelling of one parameter.
//
// The third round closed the rest of the same class: routes naming an object by
// its own id with no workspace or project anywhere in the path
// (/events/:event_id, /comments/:comment_id, /views/:view_id,
// /webhooks/:webhook_id, /integrations/:int_id, /templates/:tmpl_id,
// /rules/:rule_id, /vcs-links/:link_id, /recurring/:recurring_id,
// /tasks/by-short-id/:short). WorkspaceRLS could resolve nothing from them, so
// this guard had nothing to check — see workspaceParamResolvers. The fix is a
// resolver per object rather than a membership check per handler, so that the
// invariant stays "the router names a tenant, the guard checks it" and
// TestEveryIdentifiedRouteIsWorkspaceScoped can hold the whole class shut.
//
// The fourth round closed the composite routes, where the guard was running and
// still let a write through. /projects/:proj_id/statuses/:status_id resolved
// :proj_id — the caller's own project — and never looked at :status_id, so any
// member of any workspace could rename another tenant's workflow status and get
// 200 for it; likewise deleting their auto-transition rules, their dependency
// edges and their pending invites. Requiring one parameter to resolve was never
// the invariant; requiring all of them to resolve to the SAME tenant is.
//
// Five cases, in order:
//
//  1. No workspace-scoping parameter in the path (/auth/me, /notifications,
//     /memories/:id): nothing to check, pass through.
//  2. The path named more than one tenant, or named an object no tenant owns
//     alongside another parameter that DID resolve: refuse with 403. This is
//     the composite-route case above — a path naming a real object and a fake
//     one must get the same refusal as any other cross-tenant mismatch, or the
//     fake id becomes a tell.
//  3. The path's ONLY scoped parameter is one WorkspaceRLS could not resolve,
//     and that parameter is backed by a real existence query (task_id,
//     artifact_id — see notFoundResource on workspaceParamResolver): answer 404.
//     There is nothing else in the path to disagree with, so "this task
//     does not exist" is the honest answer, and it costs nothing an attacker
//     doesn't already have — they supplied the id. Soft-deleted and never-
//     existed are deliberately the same answer; the deleted_at filter that
//     makes them indistinguishable is correct and untouched, only the status
//     code changed. Until 2026-07 this case fell through to case 4 (a 403
//     that told a caller nothing except "denied", conflating "does not exist"
//     with "exists but is not yours" — see an internal ticket for the investigations
//     that cost).
//  4. A parameter is present and WorkspaceRLS resolved a workspace *from it*:
//     require membership of that workspace, then require every containment
//     parameter (:user_id) to name somebody inside it.
//  5. A parameter is present and no workspace came out of it, and case 3 does
//     not apply (either the parameter has no notFoundResource — e.g. a
//     malformed :ws_id, which never claims existence is knowable — or more
//     than one scoped parameter was present): refuse with 403. The workspace
//     in context, if any, is the caller's own (agent key auth), which says
//     nothing about the object they asked for — treating that as permission
//     is how case 4 gets bypassed.
//
// Registered once on the authenticated API group, it covers every current and
// future workspace-scoped route by construction, so a new route cannot silently
// ship unguarded. Must run after DualAuth and WorkspaceRLS.
func RequireWorkspaceMemberScoped(db *sqlx.DB) echo.MiddlewareFunc {
	guard := RequireWorkspaceMember(db)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		guarded := guard(requireScopedPairParams(db)(next))
		return func(c echo.Context) error {
			if !routeIsWorkspaceScoped(c) {
				return next(c)
			}
			if workspaceScopeExemptRoutes[c.Path()] {
				return next(c)
			}
			if mismatch, _ := c.Get(ContextKeyWorkspaceParamMismatch).(bool); mismatch {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
			}
			if resource, _ := c.Get(ContextKeyWorkspaceNotFoundResource).(string); resource != "" {
				return c.JSON(http.StatusNotFound, apierror.NotFound(resource))
			}
			if src, _ := c.Get(ContextKeyWorkspaceSource).(string); src != WorkspaceSourceParam {
				return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
			}
			return guarded(c)
		}
	}
}

// requireScopedPairParams enforces workspaceScopedPairParams: an id that names
// something no single workspace owns has to at least be shown to belong to the
// tenant the rest of the path resolved to.
//
// It runs after RequireWorkspaceMember, so the workspace in context is one the
// caller is already a member of; what is left to establish is that the other id in
// the path is part of the same tenant and not somebody else's.
//
// A parameter that is not a uuid is left alone — /workspaces/:ws_id/members/me is
// a different registered route, and anything else that shape is the handler's 400
// to give, not a cross-tenant reach.
func requireScopedPairParams(db *sqlx.DB) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			for _, p := range workspaceScopedPairParams {
				raw := c.Param(p.param)
				if raw == "" {
					continue
				}
				id, err := uuid.Parse(raw)
				if err != nil {
					continue
				}
				wsID, err := GetWorkspaceID(c)
				if err != nil || db == nil {
					return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
				}
				var found int
				if err := db.QueryRowContext(c.Request().Context(), p.query, wsID, id).Scan(&found); err != nil {
					return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
				}
			}
			return next(c)
		}
	}
}

// routeIsWorkspaceScoped reports whether the request names a tenant-owned object
// through one of the parameters WorkspaceRLS resolves a workspace from.
func routeIsWorkspaceScoped(c echo.Context) bool {
	for _, name := range WorkspaceScopedParams {
		if c.Param(name) != "" {
			return true
		}
	}
	return false
}
